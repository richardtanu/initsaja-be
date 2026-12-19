// Package agent runs the Claude analysis agent. The tools here are plain Go
// functions over one tenant's data; the model never touches the database.
// Every call runs in db.WithTenant with the scope fixed by our code, so the
// model cannot widen what it reads (design doc: "Guardrails").
package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/richardtanu/initsaja-be/internal/db"
	"github.com/richardtanu/initsaja-be/internal/ingest"
	"github.com/richardtanu/initsaja-be/internal/store"
)

const maxQueryRows = 200

// Tools is the data surface the agent sees for one run.
type Tools struct {
	Pool  *pgxpool.Pool
	Scope db.Scope
	RunID uuid.UUID
	// Findings saved during this run, for logging and tests.
	Saved []store.Finding
}

func (t *Tools) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	return db.WithTenant(ctx, t.Pool, t.Scope.TenantID, fn)
}

// ---- list_datasets ----

type ListDatasetsInput struct {
	Department string `json:"department,omitempty" jsonschema:"enum=pos,enum=operations,enum=hr,enum=finance,enum=marketing,description=Only list datasets from this department. Omit for all departments you can see."`
}

type DatasetSummary struct {
	ID         uuid.UUID       `json:"id"`
	Name       string          `json:"name"`
	Department string          `json:"department"`
	RowCount   int             `json:"row_count"`
	UploadedAt string          `json:"uploaded_at"`
	Columns    []ingest.Column `json:"columns"`
}

func (t *Tools) ListDatasets(ctx context.Context, in ListDatasetsInput) ([]DatasetSummary, error) {
	var out []DatasetSummary
	err := t.tx(ctx, func(tx pgx.Tx) error {
		ds, err := store.ListDatasets(ctx, tx, t.Scope, in.Department, 100)
		for _, d := range ds {
			out = append(out, DatasetSummary{d.ID, d.Name, d.Department, d.RowCount, d.CreatedAt.Format("2006-01-02"), d.Columns})
		}
		return err
	})
	return out, err
}

// ---- describe_dataset ----

type DescribeDatasetInput struct {
	DatasetID string `json:"dataset_id" jsonschema:"required,description=Dataset id from list_datasets."`
}

type ColumnProfile struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	NonEmpty int64    `json:"non_empty"`
	Min      any      `json:"min,omitempty"`
	Max      any      `json:"max,omitempty"`
	Sum      *float64 `json:"sum,omitempty"`
	Avg      *float64 `json:"avg,omitempty"`
	Distinct *int64   `json:"distinct,omitempty"`
	Top      []TopVal `json:"top_values,omitempty"`
}

type TopVal struct {
	Value string `json:"value"`
	Count int64  `json:"count"`
}

type DatasetProfile struct {
	DatasetSummary
	Profile []ColumnProfile  `json:"profile"`
	Sample  []map[string]any `json:"sample_rows"`
}

func (t *Tools) dataset(ctx context.Context, tx pgx.Tx, id string) (store.Dataset, error) {
	uid, err := uuid.Parse(id)
	if err != nil {
		return store.Dataset{}, fmt.Errorf("dataset_id %q is not a valid id", id)
	}
	d, err := store.GetDataset(ctx, tx, t.Scope, uid)
	if errors.Is(err, store.ErrNotFound) {
		return d, fmt.Errorf("dataset %s not found or not visible", id)
	}
	return d, err
}

func (t *Tools) DescribeDataset(ctx context.Context, in DescribeDatasetInput) (DatasetProfile, error) {
	var out DatasetProfile
	err := t.tx(ctx, func(tx pgx.Tx) error {
		d, err := t.dataset(ctx, tx, in.DatasetID)
		if err != nil {
			return err
		}
		out.DatasetSummary = DatasetSummary{d.ID, d.Name, d.Department, d.RowCount, d.CreatedAt.Format("2006-01-02"), d.Columns}
		cols := d.Columns
		if len(cols) > 60 {
			cols = cols[:60]
		}
		for _, c := range cols {
			p := ColumnProfile{Name: c.Name, Type: c.Type}
			switch c.Type {
			case ingest.TypeNumber:
				var mn, mx, sum, avg *float64
				err = tx.QueryRow(ctx, `SELECT count(v), min(v), max(v), sum(v), avg(v) FROM (
					SELECT CASE WHEN jsonb_typeof(data->$2) = 'number' THEN (data->>$2)::float8 END AS v
					FROM dataset_rows WHERE dataset_id = $1) s`, d.ID, c.Name).Scan(&p.NonEmpty, &mn, &mx, &sum, &avg)
				if mn != nil {
					p.Min, p.Max = *mn, *mx
				}
				p.Sum, p.Avg = sum, avg
			case ingest.TypeDate:
				var mn, mx *string
				err = tx.QueryRow(ctx, `SELECT count(data->>$2), min(data->>$2), max(data->>$2) FROM dataset_rows WHERE dataset_id = $1`, d.ID, c.Name).Scan(&p.NonEmpty, &mn, &mx)
				if mn != nil {
					p.Min, p.Max = *mn, *mx
				}
			default:
				var distinct int64
				err = tx.QueryRow(ctx, `SELECT count(data->>$2), count(DISTINCT data->>$2) FROM dataset_rows WHERE dataset_id = $1`, d.ID, c.Name).Scan(&p.NonEmpty, &distinct)
				if err == nil {
					p.Distinct = &distinct
					rows, qerr := tx.Query(ctx, `SELECT data->>$2 AS v, count(*) FROM dataset_rows
						WHERE dataset_id = $1 AND data->>$2 IS NOT NULL GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT 5`, d.ID, c.Name)
					if qerr != nil {
						return qerr
					}
					p.Top, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (TopVal, error) {
						var tv TopVal
						return tv, r.Scan(&tv.Value, &tv.Count)
					})
				}
			}
			if err != nil {
				return fmt.Errorf("profile %s: %w", c.Name, err)
			}
			out.Profile = append(out.Profile, p)
		}
		out.Sample, err = store.DatasetRows(ctx, tx, d.ID, 5, 0)
		return err
	})
	return out, err
}

// ---- query_dataset ----

type Metric struct {
	Column string `json:"column,omitempty" jsonschema:"description=Number column to aggregate. Omit for agg=count."`
	Agg    string `json:"agg" jsonschema:"required,enum=sum,enum=avg,enum=min,enum=max,enum=count"`
}

type Filter struct {
	Column string `json:"column" jsonschema:"required"`
	Op     string `json:"op" jsonschema:"required,enum=eq,enum=neq,enum=gt,enum=gte,enum=lt,enum=lte,enum=contains"`
	Value  string `json:"value" jsonschema:"required,description=Compared as a number for number columns and as YYYY-MM-DD for date columns."`
}

type QueryInput struct {
	DatasetID  string   `json:"dataset_id" jsonschema:"required"`
	Metrics    []Metric `json:"metrics" jsonschema:"required,minItems=1"`
	GroupBy    []string `json:"group_by,omitempty" jsonschema:"description=Columns to group by."`
	DateColumn string   `json:"date_column,omitempty" jsonschema:"description=Date column to bucket by; adds a 'period' group."`
	DateBucket string   `json:"date_bucket,omitempty" jsonschema:"enum=day,enum=week,enum=month,enum=quarter,enum=year"`
	Filters    []Filter `json:"filters,omitempty"`
	OrderBy    string   `json:"order_by,omitempty" jsonschema:"description=An output column name (e.g. sum_revenue or period). Defaults to period ascending, else the first metric descending."`
	Descending *bool    `json:"descending,omitempty"`
	Limit      int      `json:"limit,omitempty" jsonschema:"description=Max rows, up to 200. Default 50."`
}

type QueryResult struct {
	Columns   []string         `json:"columns"`
	Rows      []map[string]any `json:"rows"`
	Truncated bool             `json:"truncated"`
	SQL       string           `json:"sql_for_reference"`
}

var reISODate = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

type queryBuilder struct {
	args []any
}

func (q *queryBuilder) arg(v any) string {
	q.args = append(q.args, v)
	return fmt.Sprintf("$%d", len(q.args))
}

func colTypes(d store.Dataset) map[string]string {
	m := make(map[string]string, len(d.Columns))
	for _, c := range d.Columns {
		m[c.Name] = c.Type
	}
	return m
}

func quoteIdent(s string) string { return pgx.Identifier{s}.Sanitize() }

func (q *queryBuilder) numExpr(col string) string {
	p := q.arg(col)
	return fmt.Sprintf("(CASE WHEN jsonb_typeof(data->%s) = 'number' THEN (data->>%s)::numeric END)", p, p)
}

// buildFilters turns filters into a SQL predicate using only bound parameters
// for column names and values.
func (q *queryBuilder) buildFilters(types map[string]string, filters []Filter) (string, error) {
	var parts []string
	ops := map[string]string{"eq": "=", "neq": "<>", "gt": ">", "gte": ">=", "lt": "<", "lte": "<="}
	for _, f := range filters {
		typ, ok := types[f.Column]
		if !ok {
			return "", fmt.Errorf("unknown column %q", f.Column)
		}
		if f.Op == "contains" {
			parts = append(parts, fmt.Sprintf("data->>%s ILIKE '%%' || %s || '%%'", q.arg(f.Column), q.arg(f.Value)))
			continue
		}
		op, ok := ops[f.Op]
		if !ok {
			return "", fmt.Errorf("unknown op %q", f.Op)
		}
		switch typ {
		case ingest.TypeNumber:
			n, ok := ingest.ParseNumber(f.Value)
			if !ok {
				return "", fmt.Errorf("filter on %q needs a number, got %q", f.Column, f.Value)
			}
			parts = append(parts, fmt.Sprintf("%s %s %s", q.numExpr(f.Column), op, q.arg(n)))
		case ingest.TypeDate:
			if !reISODate.MatchString(f.Value) {
				return "", fmt.Errorf("filter on %q needs YYYY-MM-DD, got %q", f.Column, f.Value)
			}
			parts = append(parts, fmt.Sprintf("data->>%s %s %s", q.arg(f.Column), op, q.arg(f.Value)))
		default:
			parts = append(parts, fmt.Sprintf("data->>%s %s %s", q.arg(f.Column), op, q.arg(f.Value)))
		}
	}
	if len(parts) == 0 {
		return "TRUE", nil
	}
	return strings.Join(parts, " AND "), nil
}

func (q *queryBuilder) aggExpr(types map[string]string, m Metric) (expr, alias string, err error) {
	if m.Agg == "count" {
		if m.Column == "" {
			return "count(*)", "count", nil
		}
		if _, ok := types[m.Column]; !ok {
			return "", "", fmt.Errorf("unknown column %q", m.Column)
		}
		return fmt.Sprintf("count(data->>%s)", q.arg(m.Column)), "count_" + m.Column, nil
	}
	switch m.Agg {
	case "sum", "avg", "min", "max":
	default:
		return "", "", fmt.Errorf("unknown agg %q", m.Agg)
	}
	typ, ok := types[m.Column]
	if !ok {
		return "", "", fmt.Errorf("unknown column %q", m.Column)
	}
	if typ != ingest.TypeNumber {
		return "", "", fmt.Errorf("column %q is %s; %s needs a number column", m.Column, typ, m.Agg)
	}
	return fmt.Sprintf("round(%s(%s), 4)", m.Agg, q.numExpr(m.Column)), m.Agg + "_" + m.Column, nil
}

func (t *Tools) QueryDataset(ctx context.Context, in QueryInput) (QueryResult, error) {
	var out QueryResult
	err := t.tx(ctx, func(tx pgx.Tx) error {
		d, err := t.dataset(ctx, tx, in.DatasetID)
		if err != nil {
			return err
		}
		types := colTypes(d)
		q := &queryBuilder{}
		q.arg(d.ID) // $1

		var selects, groups []string
		if in.DateColumn != "" {
			if types[in.DateColumn] != ingest.TypeDate {
				return fmt.Errorf("date_column %q is not a date column", in.DateColumn)
			}
			bucket := in.DateBucket
			if bucket == "" {
				bucket = "month"
			}
			switch bucket {
			case "day", "week", "month", "quarter", "year":
			default:
				return fmt.Errorf("unknown date_bucket %q", bucket)
			}
			expr := fmt.Sprintf("to_char(date_trunc('%s', (data->>%s)::date), 'YYYY-MM-DD')", bucket, q.arg(in.DateColumn))
			selects = append(selects, expr+" AS period")
			groups = append(groups, "1")
			out.Columns = append(out.Columns, "period")
		}
		for _, g := range in.GroupBy {
			if _, ok := types[g]; !ok {
				return fmt.Errorf("unknown group_by column %q", g)
			}
			selects = append(selects, fmt.Sprintf("data->>%s AS %s", q.arg(g), quoteIdent(g)))
			groups = append(groups, fmt.Sprint(len(selects)))
			out.Columns = append(out.Columns, g)
		}
		if len(in.Metrics) == 0 {
			return errors.New("at least one metric is required")
		}
		for _, m := range in.Metrics {
			expr, alias, err := q.aggExpr(types, m)
			if err != nil {
				return err
			}
			selects = append(selects, expr+" AS "+quoteIdent(alias))
			out.Columns = append(out.Columns, alias)
		}
		where, err := q.buildFilters(types, in.Filters)
		if err != nil {
			return err
		}

		order := ""
		desc := true
		if in.Descending != nil {
			desc = *in.Descending
		}
		switch {
		case in.OrderBy != "":
			found := false
			for _, c := range out.Columns {
				if c == in.OrderBy {
					found = true
				}
			}
			if !found {
				return fmt.Errorf("order_by %q is not an output column (%s)", in.OrderBy, strings.Join(out.Columns, ", "))
			}
			order = quoteIdent(in.OrderBy)
		case in.DateColumn != "":
			order, desc = "period", false
			if in.Descending != nil {
				desc = *in.Descending
			}
		case len(groups) > 0:
			order = quoteIdent(out.Columns[len(out.Columns)-len(in.Metrics)])
		}
		if order != "" {
			if desc {
				order = " ORDER BY " + order + " DESC NULLS LAST"
			} else {
				order = " ORDER BY " + order + " ASC NULLS LAST"
			}
		}

		limit := in.Limit
		if limit <= 0 {
			limit = 50
		}
		if limit > maxQueryRows {
			limit = maxQueryRows
		}
		sql := "SELECT " + strings.Join(selects, ", ") + " FROM dataset_rows WHERE dataset_id = $1 AND " + where
		if len(groups) > 0 {
			sql += " GROUP BY " + strings.Join(groups, ", ")
		}
		sql += order + fmt.Sprintf(" LIMIT %d", limit+1)
		out.SQL = sql

		rows, err := tx.Query(ctx, sql, q.args...)
		if err != nil {
			return fmt.Errorf("query failed: %w", err)
		}
		maps, err := pgx.CollectRows(rows, pgx.RowToMap)
		if err != nil {
			return fmt.Errorf("query failed: %w", err)
		}
		if len(maps) > limit {
			maps, out.Truncated = maps[:limit], true
		}
		for _, m := range maps {
			for k, v := range m {
				m[k] = plain(v)
			}
		}
		out.Rows = maps
		return nil
	})
	return out, err
}

// plain converts pgtype numerics into float64 so results marshal cleanly.
func plain(v any) any {
	switch x := v.(type) {
	case nil, string, float64, int64, int32, bool:
		return x
	}
	if n, ok := v.(interface {
		MarshalJSON() ([]byte, error)
	}); ok {
		b, err := n.MarshalJSON()
		if err == nil {
			var f float64
			if _, err := fmt.Sscan(string(b), &f); err == nil {
				return f
			}
			return strings.Trim(string(b), `"`)
		}
	}
	return fmt.Sprint(v)
}

// ---- compare_periods ----

type Period struct {
	From string `json:"from" jsonschema:"required,description=Inclusive start date YYYY-MM-DD"`
	To   string `json:"to" jsonschema:"required,description=Inclusive end date YYYY-MM-DD"`
}

type ComparePeriodsInput struct {
	DatasetID  string   `json:"dataset_id" jsonschema:"required"`
	DateColumn string   `json:"date_column" jsonschema:"required"`
	Metric     Metric   `json:"metric" jsonschema:"required"`
	Current    Period   `json:"current" jsonschema:"required"`
	Previous   Period   `json:"previous" jsonschema:"required"`
	Filters    []Filter `json:"filters,omitempty"`
}

type ComparePeriodsResult struct {
	Metric        string   `json:"metric"`
	Current       *float64 `json:"current"`
	Previous      *float64 `json:"previous"`
	Change        *float64 `json:"change"`
	ChangePercent *float64 `json:"change_percent"`
}

func (t *Tools) ComparePeriods(ctx context.Context, in ComparePeriodsInput) (ComparePeriodsResult, error) {
	var res ComparePeriodsResult
	for _, p := range []Period{in.Current, in.Previous} {
		if !reISODate.MatchString(p.From) || !reISODate.MatchString(p.To) {
			return res, errors.New("period dates must be YYYY-MM-DD")
		}
	}
	run := func(p Period) (*float64, string, error) {
		filters := append([]Filter{
			{Column: in.DateColumn, Op: "gte", Value: p.From},
			{Column: in.DateColumn, Op: "lte", Value: p.To},
		}, in.Filters...)
		r, err := t.QueryDataset(ctx, QueryInput{DatasetID: in.DatasetID, Metrics: []Metric{in.Metric}, Filters: filters})
		if err != nil {
			return nil, "", err
		}
		if len(r.Rows) == 0 {
			return nil, r.Columns[0], nil
		}
		alias := r.Columns[0]
		if f, ok := r.Rows[0][alias].(float64); ok {
			return &f, alias, nil
		}
		if i, ok := r.Rows[0][alias].(int64); ok {
			f := float64(i)
			return &f, alias, nil
		}
		return nil, alias, nil
	}
	cur, alias, err := run(in.Current)
	if err != nil {
		return res, err
	}
	prev, _, err := run(in.Previous)
	if err != nil {
		return res, err
	}
	res.Metric, res.Current, res.Previous = alias, cur, prev
	if cur != nil && prev != nil {
		ch := *cur - *prev
		res.Change = &ch
		if *prev != 0 {
			pct := ch / *prev * 100
			res.ChangePercent = &pct
		}
	}
	return res, nil
}

// ---- save_finding ----

type SaveFindingInput struct {
	Title           string         `json:"title" jsonschema:"required,description=One line a business owner understands."`
	Severity        string         `json:"severity" jsonschema:"required,enum=info,enum=warning,enum=critical,description=critical: needs action this week (losses, cash risk). warning: worth a look. info: useful context or good news."`
	Departments     []string       `json:"departments" jsonschema:"required,minItems=1,description=Departments the finding is about (pos, operations, hr, finance, marketing). Several when it links them."`
	Summary         string         `json:"summary" jsonschema:"required,description=What happened and why it matters, with the numbers, in two to four sentences."`
	Evidence        store.Evidence `json:"evidence" jsonschema:"required"`
	SuggestedAction string         `json:"suggested_action" jsonschema:"required,description=One concrete next step."`
}

func (t *Tools) SaveFinding(ctx context.Context, in SaveFindingInput) (store.Finding, error) {
	if !store.ValidSeverity(in.Severity) {
		return store.Finding{}, fmt.Errorf("severity must be one of %v", store.Severities)
	}
	if len(in.Departments) == 0 {
		return store.Finding{}, errors.New("at least one department is required")
	}
	for _, d := range in.Departments {
		if !store.ValidDepartment(d) || !t.Scope.Allows(d) {
			return store.Finding{}, fmt.Errorf("department %q is not valid here", d)
		}
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Summary) == "" {
		return store.Finding{}, errors.New("title and summary are required")
	}
	var action *string
	if a := strings.TrimSpace(in.SuggestedAction); a != "" {
		action = &a
	}
	var f store.Finding
	err := t.tx(ctx, func(tx pgx.Tx) error {
		var err error
		f, err = store.InsertFinding(ctx, tx, t.Scope.TenantID, store.Finding{
			RunID: t.RunID, Departments: in.Departments, Severity: in.Severity, Title: in.Title,
			Summary: in.Summary, Evidence: in.Evidence, SuggestedAction: action,
		})
		return err
	})
	if err == nil {
		t.Saved = append(t.Saved, f)
	}
	return f, err
}

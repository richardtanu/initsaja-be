package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/richardtanu/initsaja-be/internal/db"
	"github.com/richardtanu/initsaja-be/internal/ingest"
)

var ErrEmailTaken = errors.New("email already registered")

func isUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// ---- tenants and users ----

// CreateTenantWithOwner signs up a new company and its first user.
func CreateTenantWithOwner(ctx context.Context, pool *pgxpool.Pool, company string, owner User) (Tenant, User, error) {
	t := Tenant{ID: uuid.New(), Name: company}
	err := db.WithTenant(ctx, pool, t.ID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO tenants (id, name) VALUES ($1, $2) RETURNING created_at`, t.ID, t.Name).Scan(&t.CreatedAt); err != nil {
			return err
		}
		owner.TenantID = t.ID
		owner.Role = RoleOwner
		u, err := InsertUser(ctx, tx, owner)
		owner = u
		return err
	})
	return t, owner, err
}

const userCols = `id, tenant_id, email, name, role, departments, created_at, password_hash`

func scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.ID, &u.TenantID, &u.Email, &u.Name, &u.Role, &u.Departments, &u.CreatedAt, &u.PasswordHash)
	return u, notFound(err)
}

func InsertUser(ctx context.Context, tx pgx.Tx, u User) (User, error) {
	if u.Departments == nil {
		u.Departments = []string{}
	}
	out, err := scanUser(tx.QueryRow(ctx, `
		INSERT INTO users (tenant_id, email, name, password_hash, role, departments)
		VALUES ($1, lower($2), $3, $4, $5, $6) RETURNING `+userCols,
		u.TenantID, strings.TrimSpace(u.Email), u.Name, u.PasswordHash, u.Role, u.Departments))
	if isUniqueViolation(err) {
		return User{}, ErrEmailTaken
	}
	return out, err
}

// UserByEmailForLogin looks across tenants, so it runs outside RLS on the
// owner connection. It is the only cross-tenant read in the API.
func UserByEmailForLogin(ctx context.Context, pool *pgxpool.Pool, email string) (User, error) {
	return scanUser(pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE lower(email) = lower($1)`, strings.TrimSpace(email)))
}

func GetUser(ctx context.Context, tx pgx.Tx, id uuid.UUID) (User, error) {
	return scanUser(tx.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id = $1`, id))
}

func ListUsers(ctx context.Context, tx pgx.Tx) ([]User, error) {
	rows, err := tx.Query(ctx, `SELECT `+userCols+` FROM users ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (User, error) { return scanUser(r) })
}

func GetTenant(ctx context.Context, tx pgx.Tx, id uuid.UUID) (Tenant, error) {
	var t Tenant
	err := tx.QueryRow(ctx, `SELECT id, name, created_at FROM tenants WHERE id = $1`, id).Scan(&t.ID, &t.Name, &t.CreatedAt)
	return t, notFound(err)
}

// ---- uploads ----

const uploadCols = `id, tenant_id, user_id, department, filename, content_type, size_bytes, object_key, status, error, created_at, updated_at,
	COALESCE((SELECT array_agg(d.id ORDER BY d.created_at) FROM datasets d WHERE d.upload_id = uploads.id), '{}')`

func scanUpload(row pgx.Row) (Upload, error) {
	var u Upload
	err := row.Scan(&u.ID, &u.TenantID, &u.UserID, &u.Department, &u.Filename, &u.ContentType, &u.SizeBytes, &u.ObjectKey, &u.Status, &u.Error, &u.CreatedAt, &u.UpdatedAt, &u.DatasetIDs)
	return u, notFound(err)
}

func InsertUpload(ctx context.Context, tx pgx.Tx, u Upload) (Upload, error) {
	return scanUpload(tx.QueryRow(ctx, `
		INSERT INTO uploads (id, tenant_id, user_id, department, filename, content_type, size_bytes, object_key)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING `+uploadCols,
		u.ID, u.TenantID, u.UserID, u.Department, u.Filename, u.ContentType, u.SizeBytes, u.ObjectKey))
}

func GetUpload(ctx context.Context, tx pgx.Tx, id uuid.UUID) (Upload, error) {
	return scanUpload(tx.QueryRow(ctx, `SELECT `+uploadCols+` FROM uploads WHERE id = $1`, id))
}

func ListUploads(ctx context.Context, tx pgx.Tx, scope db.Scope, department string, limit int) ([]Upload, error) {
	rows, err := tx.Query(ctx, `SELECT `+uploadCols+` FROM uploads
		WHERE ($1::text[] IS NULL OR department = ANY($1))
		  AND ($2 = '' OR department = $2)
		ORDER BY created_at DESC LIMIT $3`, deptFilter(scope), department, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Upload, error) { return scanUpload(r) })
}

func SetUploadStatus(ctx context.Context, tx pgx.Tx, id uuid.UUID, status string, errMsg *string) error {
	_, err := tx.Exec(ctx, `UPDATE uploads SET status = $2, error = $3, updated_at = now() WHERE id = $1`, id, status, errMsg)
	return err
}

// ---- datasets ----

func deptFilter(scope db.Scope) []string {
	if scope.AllDepartments() {
		return nil
	}
	return scope.Departments
}

const datasetCols = `id, upload_id, department, name, columns, row_count, created_at`

func scanDataset(row pgx.Row) (Dataset, error) {
	var d Dataset
	var cols []byte
	err := row.Scan(&d.ID, &d.UploadID, &d.Department, &d.Name, &cols, &d.RowCount, &d.CreatedAt)
	if err != nil {
		return d, notFound(err)
	}
	return d, json.Unmarshal(cols, &d.Columns)
}

// InsertDataset stores a parsed table and its rows (via COPY).
func InsertDataset(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, uploadID *uuid.UUID, dept string, t ingest.Table) (Dataset, error) {
	cols, err := json.Marshal(t.Columns)
	if err != nil {
		return Dataset{}, err
	}
	d, err := scanDataset(tx.QueryRow(ctx, `
		INSERT INTO datasets (tenant_id, upload_id, department, name, columns, row_count)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+datasetCols,
		tenantID, uploadID, dept, t.Name, cols, len(t.Rows)))
	if err != nil {
		return Dataset{}, err
	}
	// COPY is not allowed under row-level security, so rows go in batches
	// through unnest.
	const batch = 5000
	for start := 0; start < len(t.Rows); start += batch {
		end := min(start+batch, len(t.Rows))
		nums := make([]int32, 0, end-start)
		docs := make([][]byte, 0, end-start)
		for i := start; i < end; i++ {
			obj := make(map[string]any, len(t.Columns))
			for ci, c := range t.Columns {
				obj[c.Name] = t.Rows[i][ci]
			}
			b, err := json.Marshal(obj)
			if err != nil {
				return Dataset{}, err
			}
			nums = append(nums, int32(i+1))
			docs = append(docs, b)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO dataset_rows (tenant_id, dataset_id, row_num, data)
			SELECT $1, $2, n, d::jsonb FROM unnest($3::int[], $4::text[]) AS t(n, d)`,
			tenantID, d.ID, nums, bytesToStrings(docs)); err != nil {
			return Dataset{}, fmt.Errorf("insert rows: %w", err)
		}
	}
	return d, nil
}

// GetDataset returns ErrNotFound when the dataset is outside the scope.
func GetDataset(ctx context.Context, tx pgx.Tx, scope db.Scope, id uuid.UUID) (Dataset, error) {
	d, err := scanDataset(tx.QueryRow(ctx, `SELECT `+datasetCols+` FROM datasets WHERE id = $1`, id))
	if err != nil {
		return d, err
	}
	if !scope.Allows(d.Department) {
		return Dataset{}, ErrNotFound
	}
	return d, nil
}

func ListDatasets(ctx context.Context, tx pgx.Tx, scope db.Scope, department string, limit int) ([]Dataset, error) {
	rows, err := tx.Query(ctx, `SELECT `+datasetCols+` FROM datasets
		WHERE ($1::text[] IS NULL OR department = ANY($1))
		  AND ($2 = '' OR department = $2)
		ORDER BY created_at DESC LIMIT $3`, deptFilter(scope), department, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Dataset, error) { return scanDataset(r) })
}

func DatasetsByUpload(ctx context.Context, tx pgx.Tx, uploadID uuid.UUID) ([]Dataset, error) {
	rows, err := tx.Query(ctx, `SELECT `+datasetCols+` FROM datasets WHERE upload_id = $1 ORDER BY created_at`, uploadID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Dataset, error) { return scanDataset(r) })
}

func DatasetRows(ctx context.Context, tx pgx.Tx, datasetID uuid.UUID, limit, offset int) ([]map[string]any, error) {
	rows, err := tx.Query(ctx, `SELECT data FROM dataset_rows WHERE dataset_id = $1 ORDER BY row_num LIMIT $2 OFFSET $3`, datasetID, limit, offset)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (map[string]any, error) {
		var m map[string]any
		err := r.Scan(&m)
		return m, err
	})
}

// ---- agent runs and findings ----

const runCols = `id, requested_by, trigger, title, question, department, dataset_ids, allowed_departments, status, report, model, input_tokens, output_tokens, error, created_at, started_at, finished_at,
	COALESCE((SELECT array_agg(f.id ORDER BY f.created_at) FROM findings f WHERE f.run_id = agent_runs.id), '{}')`

func scanRun(row pgx.Row) (AgentRun, error) {
	var a AgentRun
	err := row.Scan(&a.ID, &a.RequestedBy, &a.Trigger, &a.Title, &a.Question, &a.Department, &a.DatasetIDs, &a.AllowedDepartments, &a.Status, &a.Report, &a.Model, &a.InputTokens, &a.OutputTokens, &a.Error, &a.CreatedAt, &a.StartedAt, &a.FinishedAt, &a.FindingIDs)
	return a, notFound(err)
}

func InsertRun(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, a AgentRun) (AgentRun, error) {
	if a.DatasetIDs == nil {
		a.DatasetIDs = []uuid.UUID{}
	}
	if a.AllowedDepartments == nil {
		a.AllowedDepartments = []string{}
	}
	return scanRun(tx.QueryRow(ctx, `
		INSERT INTO agent_runs (tenant_id, requested_by, trigger, title, question, department, dataset_ids, allowed_departments)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING `+runCols,
		tenantID, a.RequestedBy, a.Trigger, a.Title, a.Question, a.Department, a.DatasetIDs, a.AllowedDepartments))
}

func GetRun(ctx context.Context, tx pgx.Tx, id uuid.UUID) (AgentRun, error) {
	return scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM agent_runs WHERE id = $1`, id))
}

// RunVisible reports whether a restricted caller may see a run: they asked
// for it, or every department it could read is one of theirs.
func RunVisible(scope db.Scope, userID uuid.UUID, a AgentRun) bool {
	if scope.AllDepartments() || (a.RequestedBy != nil && *a.RequestedBy == userID) {
		return true
	}
	if len(a.AllowedDepartments) == 0 {
		return false
	}
	for _, d := range a.AllowedDepartments {
		if !scope.Allows(d) {
			return false
		}
	}
	return true
}

func ListRuns(ctx context.Context, tx pgx.Tx, scope db.Scope, userID uuid.UUID, limit int) ([]AgentRun, error) {
	rows, err := tx.Query(ctx, `SELECT `+runCols+` FROM agent_runs
		WHERE $1::text[] IS NULL OR requested_by = $2
		   OR (cardinality(allowed_departments) > 0 AND allowed_departments <@ $1)
		ORDER BY created_at DESC LIMIT $3`, deptFilter(scope), userID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (AgentRun, error) { return scanRun(r) })
}

// LatestSucceededRun returns the newest finished run any department can see,
// for the dashboard summary.
func LatestSucceededRun(ctx context.Context, tx pgx.Tx, scope db.Scope) (AgentRun, error) {
	return scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM agent_runs
		WHERE status = 'succeeded'
		  AND ($1::text[] IS NULL OR (cardinality(allowed_departments) > 0 AND allowed_departments <@ $1))
		ORDER BY finished_at DESC LIMIT 1`, deptFilter(scope)))
}

func StartRun(ctx context.Context, tx pgx.Tx, id uuid.UUID, model string) error {
	_, err := tx.Exec(ctx, `UPDATE agent_runs SET status = 'running', started_at = now(), model = $2, error = NULL WHERE id = $1`, id, model)
	return err
}

func FinishRun(ctx context.Context, tx pgx.Tx, id uuid.UUID, report string, inTok, outTok int64) error {
	_, err := tx.Exec(ctx, `UPDATE agent_runs SET status = 'succeeded', report = $2, input_tokens = $3, output_tokens = $4, finished_at = now() WHERE id = $1`, id, report, inTok, outTok)
	return err
}

func FailRun(ctx context.Context, tx pgx.Tx, id uuid.UUID, msg string, inTok, outTok int64) error {
	_, err := tx.Exec(ctx, `UPDATE agent_runs SET status = 'failed', error = $2, input_tokens = $3, output_tokens = $4, finished_at = now() WHERE id = $1`, id, msg, inTok, outTok)
	return err
}

const findingCols = `id, run_id, departments, severity, title, summary, evidence, suggested_action, status, created_at, updated_at`

func scanFinding(row pgx.Row) (Finding, error) {
	var f Finding
	err := row.Scan(&f.ID, &f.RunID, &f.Departments, &f.Severity, &f.Title, &f.Summary, &f.Evidence, &f.SuggestedAction, &f.Status, &f.CreatedAt, &f.UpdatedAt)
	if f.Evidence.Numbers == nil {
		f.Evidence.Numbers = []EvidenceNumber{}
	}
	return f, notFound(err)
}

func InsertFinding(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, f Finding) (Finding, error) {
	if f.Evidence.Numbers == nil {
		f.Evidence.Numbers = []EvidenceNumber{}
	}
	return scanFinding(tx.QueryRow(ctx, `
		INSERT INTO findings (tenant_id, run_id, departments, severity, title, summary, evidence, suggested_action)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING `+findingCols,
		tenantID, f.RunID, f.Departments, f.Severity, f.Title, f.Summary, f.Evidence, f.SuggestedAction))
}

type FindingFilter struct {
	RunID      *uuid.UUID
	Department string
	Severity   string
	Status     string
	Limit      int
}

// findingScopeSQL: a restricted caller sees a finding only when all of its
// departments are theirs.
const findingScopeSQL = `($1::text[] IS NULL OR departments <@ $1)`

func ListFindings(ctx context.Context, tx pgx.Tx, scope db.Scope, f FindingFilter) ([]Finding, error) {
	if f.Limit <= 0 {
		f.Limit = 100
	}
	rows, err := tx.Query(ctx, `SELECT `+findingCols+` FROM findings
		WHERE `+findingScopeSQL+`
		  AND ($2::uuid IS NULL OR run_id = $2)
		  AND ($3 = '' OR $3 = ANY(departments))
		  AND ($4 = '' OR severity = $4)
		  AND ($5 = '' OR status = $5)
		ORDER BY created_at DESC LIMIT $6`, deptFilter(scope), f.RunID, f.Department, f.Severity, f.Status, f.Limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Finding, error) { return scanFinding(r) })
}

func SetFindingStatus(ctx context.Context, tx pgx.Tx, scope db.Scope, id uuid.UUID, status string) (Finding, error) {
	return scanFinding(tx.QueryRow(ctx, `UPDATE findings SET status = $3, updated_at = now()
		WHERE `+findingScopeSQL+` AND id = $2 RETURNING `+findingCols, deptFilter(scope), id, status))
}

// DepartmentStats is the generic per-department summary used by the
// dashboard until sheet columns are mapped to business metrics.
type DepartmentStats struct {
	Department    string
	Datasets      int64
	Rows          int64
	OpenAlerts    int64 // open warning or critical findings
	OpenCritical  int64
	LastDataAt    *time.Time
	LatestFinding *string
}

func DepartmentStatsFor(ctx context.Context, tx pgx.Tx, dept string) (DepartmentStats, error) {
	s := DepartmentStats{Department: dept}
	err := tx.QueryRow(ctx, `SELECT count(*), COALESCE(sum(row_count), 0), max(created_at) FROM datasets WHERE department = $1`, dept).
		Scan(&s.Datasets, &s.Rows, &s.LastDataAt)
	if err != nil {
		return s, err
	}
	err = tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE severity <> 'info'), count(*) FILTER (WHERE severity = 'critical'),
		(SELECT title FROM findings WHERE status = 'open' AND $1 = ANY(departments) ORDER BY
			CASE severity WHEN 'critical' THEN 0 WHEN 'warning' THEN 1 ELSE 2 END, created_at DESC LIMIT 1)
		FROM findings WHERE status = 'open' AND $1 = ANY(departments)`, dept).Scan(&s.OpenAlerts, &s.OpenCritical, &s.LatestFinding)
	return s, err
}

// UploadDailyRows counts rows uploaded per day over the last N days.
// GUESS: placeholder trend until sheet columns are mapped to metrics.
func UploadDailyRows(ctx context.Context, tx pgx.Tx, dept string, days int) (map[string]int64, error) {
	rows, err := tx.Query(ctx, `SELECT to_char(created_at::date, 'YYYY-MM-DD'), sum(row_count)
		FROM datasets WHERE department = $1 AND created_at > now() - make_interval(days => $2)
		GROUP BY 1`, dept, days)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var d string
		var n int64
		if err := rows.Scan(&d, &n); err != nil {
			return nil, err
		}
		out[d] = n
	}
	return out, rows.Err()
}

// ---- connectors ----

// ListConnectors returns the live-source connectors with their status. Rows
// that were never configured are reported with a default status.
func ListConnectors(ctx context.Context, tx pgx.Tx) ([]Connector, error) {
	out := []Connector{
		{Kind: "mille_pos", Department: DeptPOS, Status: "waiting_for_api_docs", Note: "Mille POS API list requested from Mille support; until then upload POS exports as sheets."},
		{Kind: "operations_db", Department: DeptOperations, Status: "not_configured", Note: "Database type not known yet; until then upload Operations exports as sheets."},
	}
	rows, err := tx.Query(ctx, `SELECT kind, status, last_sync_at FROM connectors`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c Connector
		if err := rows.Scan(&c.Kind, &c.Status, &c.LastSyncAt); err != nil {
			return nil, err
		}
		for i := range out {
			if out[i].Kind == c.Kind {
				out[i].Status, out[i].LastSyncAt = c.Status, c.LastSyncAt
			}
		}
	}
	return out, rows.Err()
}

// CountOpenAlerts counts open warning and critical findings in scope.
func CountOpenAlerts(ctx context.Context, tx pgx.Tx, scope db.Scope) (int64, error) {
	var n int64
	err := tx.QueryRow(ctx, `SELECT count(*) FROM findings WHERE `+findingScopeSQL+` AND status = 'open' AND severity <> 'info'`, deptFilter(scope)).Scan(&n)
	return n, err
}

func bytesToStrings(b [][]byte) []string {
	out := make([]string, len(b))
	for i, x := range b {
		out[i] = string(x)
	}
	return out
}

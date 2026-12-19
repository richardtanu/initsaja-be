package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/richardtanu/initsaja-be/internal/db"
	"github.com/richardtanu/initsaja-be/internal/store"
)

// Dashboard shapes follow the web app's types (src/api/types.ts).
// GUESS: metrics are generic (datasets, rows, open alerts) until sheet
// columns are mapped to business metrics such as revenue or headcount.

type metric struct {
	Key       string   `json:"key"`
	Label     string   `json:"label"`
	Value     float64  `json:"value"`
	Unit      string   `json:"unit,omitempty"`
	ChangePct *float64 `json:"changePct,omitempty"`
}

type departmentSummary struct {
	Department string     `json:"department"`
	Status     string     `json:"status"` // ok | attention | no_data
	Headline   string     `json:"headline"`
	Metrics    []metric   `json:"metrics"`
	LastDataAt *time.Time `json:"lastDataAt,omitempty"`
}

type dashboardSummary struct {
	GeneratedAt time.Time           `json:"generatedAt"`
	AISummary   string              `json:"aiSummary"`
	LatestRunID *string             `json:"latestRunId,omitempty"`
	Departments []departmentSummary `json:"departments"`
	OpenAlerts  int64               `json:"openAlerts"`
}

type seriesPoint struct {
	Date  string  `json:"date"`
	Value float64 `json:"value"`
}

type series struct {
	Key    string        `json:"key"`
	Label  string        `json:"label"`
	Unit   string        `json:"unit,omitempty"`
	Points []seriesPoint `json:"points"`
}

type departmentDetail struct {
	Department string   `json:"department"`
	Metrics    []metric `json:"metrics"`
	Series     series   `json:"series"`
}

func summarize(st store.DepartmentStats) departmentSummary {
	ds := departmentSummary{
		Department: st.Department,
		LastDataAt: st.LastDataAt,
		Metrics:    genericMetrics(st),
	}
	switch {
	case st.Datasets == 0:
		ds.Status, ds.Headline = "no_data", "No data yet. Upload a sheet to start."
	case st.OpenAlerts > 0:
		ds.Status = "attention"
		ds.Headline = fmt.Sprintf("%d open alert(s)", st.OpenAlerts)
		if st.LatestFinding != nil {
			ds.Headline = *st.LatestFinding
		}
	default:
		ds.Status = "ok"
		ds.Headline = fmt.Sprintf("%d dataset(s), %d rows, no open alerts", st.Datasets, st.Rows)
	}
	return ds
}

func genericMetrics(st store.DepartmentStats) []metric {
	return []metric{
		{Key: "datasets", Label: "Datasets", Value: float64(st.Datasets), Unit: "count"},
		{Key: "rows", Label: "Rows", Value: float64(st.Rows), Unit: "count"},
		{Key: "open_alerts", Label: "Open alerts", Value: float64(st.OpenAlerts), Unit: "count"},
	}
}

// reportSummary takes the paragraph(s) after the report's title.
func reportSummary(report string) string {
	var paras []string
	for _, p := range strings.Split(report, "\n\n") {
		p = strings.TrimSpace(p)
		if p == "" || strings.HasPrefix(p, "#") {
			if len(paras) > 0 && strings.HasPrefix(p, "#") {
				break
			}
			continue
		}
		paras = append(paras, p)
		if len(paras) == 2 {
			break
		}
	}
	return strings.Join(paras, "\n\n")
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	scope := id.Scope()
	out := dashboardSummary{GeneratedAt: time.Now().UTC(), AISummary: "No analysis yet. Upload a sheet and the first report will appear here.", Departments: []departmentSummary{}}
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		for _, d := range store.Departments {
			if !scope.Allows(d.ID) {
				continue
			}
			st, err := store.DepartmentStatsFor(r.Context(), tx, d.ID)
			if err != nil {
				return err
			}
			out.Departments = append(out.Departments, summarize(st))
		}
		run, err := store.LatestSucceededRun(r.Context(), tx, scope)
		switch {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return err
		default:
			if run.Report != nil {
				out.AISummary = reportSummary(*run.Report)
			}
			rid := run.ID.String()
			out.LatestRunID = &rid
		}
		out.OpenAlerts, err = store.CountOpenAlerts(r.Context(), tx, scope)
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) listDepartments(w http.ResponseWriter, r *http.Request) {
	scope := identity(r).Scope()
	out := []store.Department{}
	for _, d := range store.Departments {
		if scope.Allows(d.ID) {
			out = append(out, d)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) departmentDetail(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	dept := chi.URLParam(r, "dept")
	if !store.ValidDepartment(dept) || !id.Scope().Allows(dept) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	const days = 30
	out := departmentDetail{Department: dept}
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		st, err := store.DepartmentStatsFor(r.Context(), tx, dept)
		if err != nil {
			return err
		}
		out.Metrics = genericMetrics(st)
		daily, err := store.UploadDailyRows(r.Context(), tx, dept, days)
		if err != nil {
			return err
		}
		out.Series = series{Key: "rows_uploaded", Label: "Rows uploaded per day", Unit: "count", Points: make([]seriesPoint, 0, days)}
		today := time.Now().UTC()
		for i := days - 1; i >= 0; i-- {
			d := today.AddDate(0, 0, -i).Format("2006-01-02")
			out.Series.Points = append(out.Series.Points, seriesPoint{Date: d, Value: float64(daily[d])})
		}
		return nil
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

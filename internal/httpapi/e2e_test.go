package httpapi_test

// End-to-end test of the first slice against a real Postgres:
// signup -> signed upload -> complete -> worker parses the sheet -> agent run
// (fake analyzer that drives the real tools) -> report and findings via API.
// Also checks that row-level security keeps tenants apart.
//
// Run with: TEST_DATABASE_URL=postgres://... go test ./...

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/richardtanu/initsaja-be/internal/agent"
	"github.com/richardtanu/initsaja-be/internal/auth"
	"github.com/richardtanu/initsaja-be/internal/db"
	"github.com/richardtanu/initsaja-be/internal/httpapi"
	"github.com/richardtanu/initsaja-be/internal/jobs"
	"github.com/richardtanu/initsaja-be/internal/storage"
	"github.com/richardtanu/initsaja-be/internal/store"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

// queue records jobs the API enqueues so the test can work them in order.
type queue struct {
	mu   sync.Mutex
	jobs []river.JobArgs
}

func (q *queue) enqueue(_ context.Context, _ pgx.Tx, a river.JobArgs) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.jobs = append(q.jobs, a)
	return nil
}

func (q *queue) pop() river.JobArgs {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.jobs) == 0 {
		return nil
	}
	j := q.jobs[0]
	q.jobs = q.jobs[1:]
	return j
}

// fakeAnalyzer drives the real tools the way Claude would.
type fakeAnalyzer struct{ t *testing.T }

func (fakeAnalyzer) Model() string { return "fake-model" }

func (f fakeAnalyzer) Analyze(ctx context.Context, tools *agent.Tools, req agent.Request) (agent.Result, error) {
	ds, err := tools.ListDatasets(ctx, agent.ListDatasetsInput{})
	if err != nil || len(ds) == 0 {
		return agent.Result{}, fmt.Errorf("list datasets: %v (%d)", err, len(ds))
	}
	id := req.Focus[0].ID.String()
	prof, err := tools.DescribeDataset(ctx, agent.DescribeDatasetInput{DatasetID: id})
	if err != nil {
		return agent.Result{}, err
	}
	if len(prof.Profile) != 3 || len(prof.Sample) == 0 {
		return agent.Result{}, fmt.Errorf("unexpected profile %+v", prof)
	}
	q, err := tools.QueryDataset(ctx, agent.QueryInput{
		DatasetID: id,
		Metrics:   []agent.Metric{{Column: "Penjualan", Agg: "sum"}},
		GroupBy:   []string{"Outlet"},
	})
	if err != nil {
		return agent.Result{}, err
	}
	if len(q.Rows) != 2 || q.Rows[0]["Outlet"] != "Jakarta" || q.Rows[0]["sum_Penjualan"] != 5000000.0 {
		return agent.Result{}, fmt.Errorf("unexpected query result %+v", q.Rows)
	}
	cmp, err := tools.ComparePeriods(ctx, agent.ComparePeriodsInput{
		DatasetID: id, DateColumn: "Tanggal", Metric: agent.Metric{Column: "Penjualan", Agg: "sum"},
		Current:  agent.Period{From: "2026-11-02", To: "2026-11-02"},
		Previous: agent.Period{From: "2026-11-01", To: "2026-11-01"},
	})
	if err != nil {
		return agent.Result{}, err
	}
	if cmp.ChangePercent == nil {
		return agent.Result{}, fmt.Errorf("no change percent: %+v", cmp)
	}
	monthly, err := tools.QueryDataset(ctx, agent.QueryInput{DatasetID: id, Metrics: []agent.Metric{{Agg: "count"}}, DateColumn: "Tanggal", DateBucket: "month"})
	if err != nil || len(monthly.Rows) != 1 || monthly.Rows[0]["period"] != "2026-11-01" {
		return agent.Result{}, fmt.Errorf("monthly: %v %+v", err, monthly.Rows)
	}
	// Bad input must come back as an error the model can read.
	if _, err := tools.QueryDataset(ctx, agent.QueryInput{DatasetID: id, Metrics: []agent.Metric{{Column: "Outlet", Agg: "sum"}}}); err == nil {
		return agent.Result{}, fmt.Errorf("sum over a text column should fail")
	}
	if _, err := tools.SaveFinding(ctx, agent.SaveFindingInput{
		Title: "Jakarta sells 2x Bandung", Severity: "warning", Departments: []string{"pos"},
		Summary: "Jakarta Rp 5.000.000 vs Bandung Rp 2.500.000.", SuggestedAction: "Check Bandung staffing.",
		Evidence: store.Evidence{Query: q.SQL, Numbers: []store.EvidenceNumber{{Label: "Jakarta", Value: "Rp 5.000.000"}}},
	}); err != nil {
		return agent.Result{}, err
	}
	return agent.Result{Report: "# POS check\n\nJakarta leads Bandung two to one.\n\n## Details\n\n...", InputTokens: 100, OutputTokens: 50}, nil
}

type client struct {
	t     *testing.T
	base  string
	token string
}

func (c *client) do(method, path string, body any, out any) int {
	c.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, r)
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(data, out); err != nil {
			c.t.Fatalf("%s %s: decode %s: %v", method, path, data, err)
		}
	}
	if resp.StatusCode >= 300 {
		c.t.Logf("%s %s -> %d %s", method, path, resp.StatusCode, data)
	}
	return resp.StatusCode
}

type authResp struct {
	Token string     `json:"token"`
	User  store.User `json:"user"`
}

func TestEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	mem := storage.NewMemory()
	q := &queue{}
	srv := &httpapi.Server{
		Pool: pool, Storage: mem, Issuer: auth.NewIssuer(strings.Repeat("s", 32), time.Hour),
		Enqueue: q.enqueue, MaxUploadBytes: 50 << 20, UploadURLTTL: time.Minute,
		CORSOrigins: []string{"http://localhost:5173"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	proc := &jobs.Processor{Pool: pool, Storage: mem, Analyzer: fakeAnalyzer{t}, MaxRowsPerSheet: 1000, AutoAnalyze: true}

	suffix := uuid.NewString()[:8]
	a := &client{t: t, base: ts.URL + "/api/v1"}
	var signup authResp
	if code := a.do("POST", "/auth/signup", map[string]string{"companyName": "Warung A", "name": "Blitz", "email": "owner-" + suffix + "@a.test", "password": "secret123"}, &signup); code != 201 {
		t.Fatalf("signup: %d", code)
	}
	if signup.User.Tenant == nil || signup.User.Role != "owner" {
		t.Fatalf("signup user: %+v", signup.User)
	}
	a.token = signup.Token

	// Login works and wrong passwords do not.
	var login authResp
	if code := a.do("POST", "/auth/login", map[string]string{"email": "OWNER-" + suffix + "@a.test", "password": "secret123"}, &login); code != 200 || login.Token == "" {
		t.Fatalf("login: %d", code)
	}
	if code := a.do("POST", "/auth/login", map[string]string{"email": "owner-" + suffix + "@a.test", "password": "nope-nope"}, nil); code != 401 {
		t.Fatalf("bad login: %d", code)
	}
	if code := (&client{t: t, base: a.base}).do("GET", "/me", nil, nil); code != 401 {
		t.Fatalf("unauthenticated /me: %d", code)
	}

	// Signed upload.
	csv := []byte("Tanggal,Outlet,Penjualan\n01/11/2026,Bandung,Rp 1.500.000\n01/11/2026,Jakarta,Rp 2.000.000\n02/11/2026,Bandung,Rp 1.000.000\n02/11/2026,Jakarta,Rp 3.000.000\n")
	var signed struct {
		Upload store.Upload `json:"upload"`
		URL    string       `json:"url"`
		Method string       `json:"method"`
	}
	if code := a.do("POST", "/uploads", map[string]any{"department": "pos", "filename": "penjualan nov.csv", "contentType": "text/csv", "size": len(csv)}, &signed); code != 201 {
		t.Fatalf("create upload: %d", code)
	}
	if signed.Method != "PUT" || signed.Upload.Status != "pending" {
		t.Fatalf("signed: %+v", signed)
	}
	// Completing before the file is in storage is refused.
	if code := a.do("POST", "/uploads/"+signed.Upload.ID.String()+"/complete", nil, nil); code != 409 {
		t.Fatalf("early complete: %d", code)
	}
	mem.Put(strings.TrimPrefix(signed.URL, "memory://"), csv)
	var completed store.Upload
	if code := a.do("POST", "/uploads/"+signed.Upload.ID.String()+"/complete", nil, &completed); code != 200 || completed.Status != "uploaded" {
		t.Fatalf("complete: %d %+v", code, completed)
	}

	// Worker: ingest, then the agent run it queued.
	ing, ok := q.pop().(jobs.IngestUploadArgs)
	if !ok {
		t.Fatal("no ingest job queued")
	}
	if err := proc.IngestUpload(ctx, ing.TenantID, ing.UploadID, q.enqueue, false); err != nil {
		t.Fatal(err)
	}
	run, ok := q.pop().(jobs.AgentRunArgs)
	if !ok {
		t.Fatal("no agent run queued after ingest")
	}
	if err := proc.RunAgent(ctx, run.TenantID, run.RunID, true); err != nil {
		t.Fatal(err)
	}

	var up store.Upload
	a.do("GET", "/uploads/"+signed.Upload.ID.String(), nil, &up)
	if up.Status != "parsed" || len(up.DatasetIDs) != 1 {
		t.Fatalf("upload after ingest: %+v", up)
	}
	var rows struct {
		Rows []map[string]any `json:"rows"`
	}
	a.do("GET", "/datasets/"+up.DatasetIDs[0].String()+"/rows?limit=2", nil, &rows)
	if len(rows.Rows) != 2 || rows.Rows[0]["Penjualan"] != 1500000.0 {
		t.Fatalf("rows: %+v", rows.Rows)
	}

	var got store.AgentRun
	a.do("GET", "/agent/runs/"+run.RunID.String(), nil, &got)
	if got.Status != "succeeded" || got.Report == nil || len(got.FindingIDs) != 1 || got.Trigger != "new_data" {
		t.Fatalf("run: %+v", got)
	}
	var findings []store.Finding
	a.do("GET", "/findings?severity=warning&department=pos", nil, &findings)
	if len(findings) != 1 || findings[0].Evidence.Numbers[0].Label != "Jakarta" || findings[0].Status != "open" {
		t.Fatalf("findings: %+v", findings)
	}
	var patched store.Finding
	if code := a.do("PATCH", "/findings/"+findings[0].ID.String(), map[string]string{"status": "acknowledged"}, &patched); code != 200 || patched.Status != "acknowledged" {
		t.Fatalf("patch finding: %d %+v", code, patched)
	}

	var dash struct {
		AISummary   string `json:"aiSummary"`
		Departments []struct {
			Department string `json:"department"`
			Status     string `json:"status"`
		} `json:"departments"`
	}
	a.do("GET", "/dashboard", nil, &dash)
	if dash.AISummary != "Jakarta leads Bandung two to one." || len(dash.Departments) != 5 || dash.Departments[0].Status != "ok" {
		t.Fatalf("dashboard: %+v", dash)
	}
	var detail struct {
		Series struct {
			Points []struct{ Value float64 } `json:"points"`
		} `json:"series"`
	}
	a.do("GET", "/departments/pos", nil, &detail)
	if n := len(detail.Series.Points); n != 30 || detail.Series.Points[29].Value != 4 {
		t.Fatalf("department detail: %+v", detail)
	}

	// On-demand run is queued.
	var onDemand store.AgentRun
	if code := a.do("POST", "/agent/runs", map[string]any{"trigger": "on_demand", "question": "Kenapa penjualan Bandung turun?", "department": "pos"}, &onDemand); code != 202 || onDemand.Status != "queued" {
		t.Fatalf("create run: %d %+v", code, onDemand)
	}
	if _, ok := q.pop().(jobs.AgentRunArgs); !ok {
		t.Fatal("on-demand run not queued")
	}

	// A department head for HR cannot see POS data.
	var hr store.User
	if code := a.do("POST", "/users", map[string]any{"name": "HR Head", "email": "hr-" + suffix + "@a.test", "password": "secret123", "role": "department_head", "departments": []string{"hr"}}, &hr); code != 201 {
		t.Fatalf("create user: %d", code)
	}
	h := &client{t: t, base: a.base}
	var hrLogin authResp
	h.do("POST", "/auth/login", map[string]string{"email": "hr-" + suffix + "@a.test", "password": "secret123"}, &hrLogin)
	h.token = hrLogin.Token
	var hrDatasets []store.Dataset
	h.do("GET", "/datasets", nil, &hrDatasets)
	if len(hrDatasets) != 0 {
		t.Fatalf("HR head sees POS datasets: %+v", hrDatasets)
	}
	if code := h.do("GET", "/datasets/"+up.DatasetIDs[0].String(), nil, nil); code != 404 {
		t.Fatalf("HR head reading POS dataset: %d", code)
	}
	if code := h.do("POST", "/uploads", map[string]any{"department": "pos", "filename": "x.csv", "contentType": "text/csv", "size": 10}, nil); code != 400 {
		t.Fatalf("HR head uploading to POS: %d", code)
	}

	// Another tenant sees nothing of tenant A, through the API or the database.
	b := &client{t: t, base: a.base}
	var bSignup authResp
	b.do("POST", "/auth/signup", map[string]string{"companyName": "Toko B", "name": "B", "email": "owner-" + suffix + "@b.test", "password": "secret123"}, &bSignup)
	b.token = bSignup.Token
	if code := b.do("GET", "/datasets/"+up.DatasetIDs[0].String(), nil, nil); code != 404 {
		t.Fatalf("tenant B reading tenant A dataset: %d", code)
	}
	var bFindings []store.Finding
	b.do("GET", "/findings", nil, &bFindings)
	if len(bFindings) != 0 {
		t.Fatalf("tenant B sees findings: %+v", bFindings)
	}
	// RLS: an unfiltered query in tenant B's transaction returns no A rows.
	var n int
	err := db.WithTenant(ctx, pool, bSignup.User.Tenant.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM dataset_rows WHERE dataset_id = $1`, up.DatasetIDs[0]).Scan(&n)
	})
	if err != nil || n != 0 {
		t.Fatalf("RLS leak: n=%d err=%v", n, err)
	}
	// And writing a row for another tenant is rejected.
	err = db.WithTenant(ctx, pool, bSignup.User.Tenant.ID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO findings (tenant_id, run_id, departments, severity, title, summary) VALUES ($1, $2, '{pos}', 'info', 'x', 'y')`, signup.User.Tenant.ID, run.RunID)
		return err
	})
	if err == nil {
		t.Fatal("cross-tenant insert should fail")
	}
}

func TestBadSpreadsheetMarksUploadFailed(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	mem := storage.NewMemory()
	tenant, owner, err := store.CreateTenantWithOwner(ctx, pool, "Bad Co", store.User{Email: "bad-" + uuid.NewString()[:8] + "@x.test", Name: "x", PasswordHash: "x"})
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	key := "k/" + id.String()
	mem.Put(key, []byte("\n\n\n"))
	err = db.WithTenant(ctx, pool, tenant.ID, func(tx pgx.Tx) error {
		if _, err := store.InsertUpload(ctx, tx, store.Upload{ID: id, TenantID: tenant.ID, UserID: owner.ID, Department: "hr", Filename: "empty.csv", ContentType: "text/csv", SizeBytes: 3, ObjectKey: key}); err != nil {
			return err
		}
		return store.SetUploadStatus(ctx, tx, id, store.UploadUploaded, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	proc := &jobs.Processor{Pool: pool, Storage: mem, MaxRowsPerSheet: 10}
	if err := proc.IngestUpload(ctx, tenant.ID, id, nil, false); err != nil {
		t.Fatal(err)
	}
	var up store.Upload
	_ = db.WithTenant(ctx, pool, tenant.ID, func(tx pgx.Tx) error {
		up, err = store.GetUpload(ctx, tx, id)
		return err
	})
	if up.Status != "failed" || up.Error == nil {
		t.Fatalf("upload: %+v", up)
	}
}

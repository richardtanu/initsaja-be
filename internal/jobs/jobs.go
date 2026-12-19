// Package jobs runs background work on a Postgres-backed queue (River):
// parsing uploads, running the agent, scheduled reports, and connector syncs.
// The API only enqueues jobs, inside the same transaction as its writes.
package jobs

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/richardtanu/initsaja-be/internal/agent"
	"github.com/richardtanu/initsaja-be/internal/connectors/millepos"
	"github.com/richardtanu/initsaja-be/internal/storage"
)

const (
	QueueDefault = river.QueueDefault
	// QueueAgent is separate so its worker count caps concurrent Claude calls.
	QueueAgent = "agent"
)

// ---- job args ----

type IngestUploadArgs struct {
	TenantID uuid.UUID `json:"tenant_id"`
	UploadID uuid.UUID `json:"upload_id"`
}

func (IngestUploadArgs) Kind() string { return "ingest_upload" }

type AgentRunArgs struct {
	TenantID uuid.UUID `json:"tenant_id"`
	RunID    uuid.UUID `json:"run_id"`
}

func (AgentRunArgs) Kind() string { return "agent_run" }

func (AgentRunArgs) InsertOpts() river.InsertOpts {
	// Each attempt costs Claude tokens, so retry once only.
	return river.InsertOpts{Queue: QueueAgent, MaxAttempts: 2}
}

type ScheduleReportsArgs struct{}

func (ScheduleReportsArgs) Kind() string { return "schedule_reports" }

type POSSyncArgs struct {
	TenantID uuid.UUID `json:"tenant_id"`
}

func (POSSyncArgs) Kind() string { return "pos_sync" }

// Client is the River client type used across the app.
type Client = river.Client[pgx.Tx]

// Enqueue inserts a job inside an existing transaction (usually a tenant tx).
type Enqueue func(ctx context.Context, tx pgx.Tx, args river.JobArgs) error

// NewInsertOnlyClient is for the API process: it inserts jobs but works none.
func NewInsertOnlyClient(pool *pgxpool.Pool) (*Client, error) {
	return river.NewClient(riverpgxv5.New(pool), &river.Config{})
}

type WorkerConfig struct {
	AgentConcurrency int
	// DailyReportHourUTC schedules a report per active tenant each day at
	// this hour. Negative disables it (default), since each run costs tokens.
	DailyReportHourUTC int
}

// NewWorkerClient builds the River client that works jobs.
func NewWorkerClient(pool *pgxpool.Pool, p *Processor, cfg WorkerConfig) (*Client, error) {
	workers := river.NewWorkers()
	river.AddWorker(workers, &ingestWorker{p: p})
	river.AddWorker(workers, &agentWorker{p: p})
	river.AddWorker(workers, &scheduleWorker{p: p})
	river.AddWorker(workers, &posSyncWorker{p: p})

	if cfg.AgentConcurrency <= 0 {
		cfg.AgentConcurrency = 4
	}
	rc := &river.Config{
		Queues: map[string]river.QueueConfig{
			QueueDefault: {MaxWorkers: 10},
			QueueAgent:   {MaxWorkers: cfg.AgentConcurrency},
		},
		Workers: workers,
		Logger:  slog.Default(),
	}
	if cfg.DailyReportHourUTC >= 0 && cfg.DailyReportHourUTC < 24 {
		rc.PeriodicJobs = []*river.PeriodicJob{
			river.NewPeriodicJob(dailyAt(cfg.DailyReportHourUTC), func() (river.JobArgs, *river.InsertOpts) {
				return ScheduleReportsArgs{}, nil
			}, &river.PeriodicJobOpts{ID: "daily_reports"}),
		}
	}
	return river.NewClient(riverpgxv5.New(pool), rc)
}

type dailyAt int

func (h dailyAt) Next(now time.Time) time.Time {
	now = now.UTC()
	next := time.Date(now.Year(), now.Month(), now.Day(), int(h), 0, 0, 0, time.UTC)
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	return next
}

// RiverEnqueue returns an Enqueue backed by a River client.
func RiverEnqueue(c *Client) Enqueue {
	return func(ctx context.Context, tx pgx.Tx, args river.JobArgs) error {
		_, err := c.InsertTx(ctx, tx, args, nil)
		return err
	}
}

// ---- workers: thin wrappers around Processor ----

type ingestWorker struct {
	river.WorkerDefaults[IngestUploadArgs]
	p *Processor
}

func (w *ingestWorker) Timeout(*river.Job[IngestUploadArgs]) time.Duration { return 10 * time.Minute }

func (w *ingestWorker) Work(ctx context.Context, job *river.Job[IngestUploadArgs]) error {
	enqueue := RiverEnqueue(river.ClientFromContext[pgx.Tx](ctx))
	final := job.Attempt >= job.MaxAttempts
	return w.p.IngestUpload(ctx, job.Args.TenantID, job.Args.UploadID, enqueue, final)
}

type agentWorker struct {
	river.WorkerDefaults[AgentRunArgs]
	p *Processor
}

func (w *agentWorker) Timeout(*river.Job[AgentRunArgs]) time.Duration { return 20 * time.Minute }

func (w *agentWorker) Work(ctx context.Context, job *river.Job[AgentRunArgs]) error {
	final := job.Attempt >= job.MaxAttempts
	return w.p.RunAgent(ctx, job.Args.TenantID, job.Args.RunID, final)
}

type scheduleWorker struct {
	river.WorkerDefaults[ScheduleReportsArgs]
	p *Processor
}

func (w *scheduleWorker) Work(ctx context.Context, job *river.Job[ScheduleReportsArgs]) error {
	return w.p.ScheduleReports(ctx, RiverEnqueue(river.ClientFromContext[pgx.Tx](ctx)))
}

type posSyncWorker struct {
	river.WorkerDefaults[POSSyncArgs]
	p *Processor
}

func (w *posSyncWorker) Work(ctx context.Context, job *river.Job[POSSyncArgs]) error {
	err := w.p.POS.Sync(ctx, job.Args.TenantID)
	if errors.Is(err, millepos.ErrNotAvailable) {
		return river.JobCancel(err) // nothing to retry until the API exists
	}
	return err
}

// Processor holds the dependencies jobs need. Its methods are callable
// without River, which keeps them easy to test.
type Processor struct {
	Pool            *pgxpool.Pool
	Storage         storage.Store
	Analyzer        agent.Analyzer
	POS             millepos.Client
	MaxRowsPerSheet int
	AutoAnalyze     bool
	Log             *slog.Logger
}

func (p *Processor) log() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

func errText(err error) *string {
	s := err.Error()
	if len(s) > 500 {
		s = s[:500]
	}
	return &s
}

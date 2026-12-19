package jobs

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/richardtanu/initsaja-be/internal/agent"
	"github.com/richardtanu/initsaja-be/internal/db"
	"github.com/richardtanu/initsaja-be/internal/ingest"
	"github.com/richardtanu/initsaja-be/internal/store"
)

func isImage(u store.Upload) bool {
	if strings.HasPrefix(u.ContentType, "image/") {
		return true
	}
	switch strings.ToLower(filepath.Ext(u.Filename)) {
	case ".png", ".jpg", ".jpeg", ".webp":
		return true
	}
	return false
}

// IngestUpload parses an uploaded file into datasets and, when AutoAnalyze is
// on, queues a new_data agent run in the same transaction. final is true on
// the last retry, when a transient failure should also mark the upload failed.
func (p *Processor) IngestUpload(ctx context.Context, tenantID, uploadID uuid.UUID, enqueue Enqueue, final bool) error {
	var up store.Upload
	skip := false
	err := db.WithTenant(ctx, p.Pool, tenantID, func(tx pgx.Tx) error {
		var err error
		up, err = store.GetUpload(ctx, tx, uploadID)
		if err != nil {
			return err
		}
		if up.Status != store.UploadUploaded && up.Status != store.UploadProcessing {
			skip = true // already handled (job retried after success)
			return nil
		}
		return store.SetUploadStatus(ctx, tx, uploadID, store.UploadProcessing, nil)
	})
	if err != nil || skip {
		return err
	}
	log := p.log().With("tenant", tenantID, "upload", uploadID)

	fail := func(err error) error {
		msg := errText(err)
		if uerr := db.WithTenant(ctx, p.Pool, tenantID, func(tx pgx.Tx) error {
			return store.SetUploadStatus(ctx, tx, uploadID, store.UploadFailed, msg)
		}); uerr != nil {
			return uerr
		}
		log.Warn("upload failed", "err", err)
		return nil
	}

	if isImage(up) {
		// STUB: Marketing screenshots. The design calls for Claude vision to
		// read the numbers into a table for a person to confirm. Not built
		// in this slice, so the upload waits for review.
		note := "Screenshot saved. Automatic number extraction is not built yet."
		return db.WithTenant(ctx, p.Pool, tenantID, func(tx pgx.Tx) error {
			return store.SetUploadStatus(ctx, tx, uploadID, store.UploadNeedsReview, &note)
		})
	}

	rc, err := p.Storage.Open(ctx, up.ObjectKey)
	if err != nil {
		if final {
			return fail(fmt.Errorf("could not read the file from storage: %w", err))
		}
		return err
	}
	tables, err := ingest.Parse(up.Filename, rc, p.MaxRowsPerSheet)
	rc.Close()
	if err != nil {
		return fail(err) // bad file: retrying will not help
	}

	var total int
	err = db.WithTenant(ctx, p.Pool, tenantID, func(tx pgx.Tx) error {
		var ids []uuid.UUID
		for _, t := range tables {
			if len(tables) > 1 {
				t.Name = strings.TrimSuffix(up.Filename, filepath.Ext(up.Filename)) + " / " + t.Name
			}
			d, err := store.InsertDataset(ctx, tx, tenantID, &up.ID, up.Department, t)
			if err != nil {
				return err
			}
			ids = append(ids, d.ID)
			total += d.RowCount
		}
		if err := store.SetUploadStatus(ctx, tx, uploadID, store.UploadParsed, nil); err != nil {
			return err
		}
		if !p.AutoAnalyze || enqueue == nil {
			return nil
		}
		dept := up.Department
		run, err := store.InsertRun(ctx, tx, tenantID, store.AgentRun{
			RequestedBy: &up.UserID,
			Trigger:     store.TriggerNewData,
			Title:       "New data: " + up.Filename,
			Department:  &dept,
			DatasetIDs:  ids,
		})
		if err != nil {
			return err
		}
		return enqueue(ctx, tx, AgentRunArgs{TenantID: tenantID, RunID: run.ID})
	})
	if err != nil {
		if final {
			return fail(err)
		}
		return err
	}
	log.Info("upload parsed", "sheets", len(tables), "rows", total)
	return nil
}

// RunAgent executes one agent run and stores the report.
func (p *Processor) RunAgent(ctx context.Context, tenantID, runID uuid.UUID, final bool) error {
	var run store.AgentRun
	var focus []agent.DatasetSummary
	skip := false
	err := db.WithTenant(ctx, p.Pool, tenantID, func(tx pgx.Tx) error {
		var err error
		run, err = store.GetRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if run.Status == "succeeded" {
			skip = true
			return nil
		}
		scope := db.Scope{TenantID: tenantID, Departments: run.AllowedDepartments}
		for _, id := range run.DatasetIDs {
			d, err := store.GetDataset(ctx, tx, scope, id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			focus = append(focus, agent.DatasetSummary{ID: d.ID, Name: d.Name, Department: d.Department, RowCount: d.RowCount, UploadedAt: d.CreatedAt.Format("2006-01-02"), Columns: d.Columns})
		}
		return store.StartRun(ctx, tx, runID, p.Analyzer.Model())
	})
	if err != nil || skip {
		return err
	}
	log := p.log().With("tenant", tenantID, "run", runID)

	tools := &agent.Tools{
		Pool:  p.Pool,
		Scope: db.Scope{TenantID: tenantID, Departments: run.AllowedDepartments},
		RunID: runID,
	}
	start := time.Now()
	res, err := p.Analyzer.Analyze(ctx, tools, agent.Request{Run: run, Focus: focus})
	if err != nil {
		log.Warn("agent run failed", "err", err, "final", final)
		if final {
			return db.WithTenant(ctx, p.Pool, tenantID, func(tx pgx.Tx) error {
				return store.FailRun(ctx, tx, runID, *errText(err), res.InputTokens, res.OutputTokens)
			})
		}
		return err
	}
	log.Info("agent run finished", "findings", len(tools.Saved), "input_tokens", res.InputTokens, "output_tokens", res.OutputTokens, "took", time.Since(start).Round(time.Second))
	return db.WithTenant(ctx, p.Pool, tenantID, func(tx pgx.Tx) error {
		return store.FinishRun(ctx, tx, runID, res.Report, res.InputTokens, res.OutputTokens)
	})
}

// ScheduleReports queues a scheduled run for every tenant with data. It reads
// the tenant list on the owner connection (cross-tenant by design).
func (p *Processor) ScheduleReports(ctx context.Context, enqueue Enqueue) error {
	rows, err := p.Pool.Query(ctx, `SELECT DISTINCT tenant_id FROM datasets`)
	if err != nil {
		return err
	}
	tenants, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	title := "Daily report " + time.Now().UTC().Format("2006-01-02")
	for _, tid := range tenants {
		err := db.WithTenant(ctx, p.Pool, tid, func(tx pgx.Tx) error {
			run, err := store.InsertRun(ctx, tx, tid, store.AgentRun{Trigger: store.TriggerScheduled, Title: title})
			if err != nil {
				return err
			}
			return enqueue(ctx, tx, AgentRunArgs{TenantID: tid, RunID: run.ID})
		})
		if err != nil {
			return err
		}
	}
	p.log().Info("scheduled reports queued", "tenants", len(tenants))
	return nil
}

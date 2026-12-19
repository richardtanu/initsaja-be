// Command initsaja runs the backend. One binary, three modes:
//
//	initsaja migrate   apply database migrations (app schema + River queue)
//	initsaja api       serve the REST API
//	initsaja worker    work background jobs (upload parsing, agent runs)
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/richardtanu/initsaja-be/internal/agent"
	"github.com/richardtanu/initsaja-be/internal/auth"
	"github.com/richardtanu/initsaja-be/internal/config"
	"github.com/richardtanu/initsaja-be/internal/connectors/millepos"
	"github.com/richardtanu/initsaja-be/internal/db"
	"github.com/richardtanu/initsaja-be/internal/httpapi"
	"github.com/richardtanu/initsaja-be/internal/jobs"
	"github.com/richardtanu/initsaja-be/internal/storage"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)

	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: initsaja migrate|api|worker")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err == nil {
		switch os.Args[1] {
		case "migrate":
			err = runMigrate(ctx, cfg)
		case "api":
			err = runAPI(ctx, cfg, log)
		case "worker":
			err = runWorker(ctx, cfg, log)
		default:
			err = fmt.Errorf("unknown command %q", os.Args[1])
		}
	}
	if err != nil {
		log.Error("exit", "err", err)
		os.Exit(1)
	}
}

func s3From(cfg config.Config) *storage.S3 {
	return storage.NewS3(storage.S3Config{
		Endpoint: cfg.S3Endpoint, PublicEndpoint: cfg.S3PublicEndpoint, Region: cfg.S3Region,
		Bucket: cfg.S3Bucket, AccessKey: cfg.S3AccessKey, SecretKey: cfg.S3SecretKey, UsePathStyle: cfg.S3UsePathStyle,
	})
}

func runMigrate(ctx context.Context, cfg config.Config) error {
	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}
	slog.Info("migrations applied")
	if cfg.S3SetupBucket {
		if err := s3From(cfg).SetupBucket(ctx, cfg.CORSOrigins); err != nil {
			return err
		}
		slog.Info("bucket ready", "bucket", cfg.S3Bucket)
	}
	return nil
}

func runAPI(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	if err := cfg.RequireAPI(); err != nil {
		return err
	}
	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	rc, err := jobs.NewInsertOnlyClient(pool)
	if err != nil {
		return err
	}
	srv := &httpapi.Server{
		Pool:           pool,
		Storage:        s3From(cfg),
		Issuer:         auth.NewIssuer(cfg.JWTSecret, cfg.JWTTTL),
		Enqueue:        jobs.RiverEnqueue(rc),
		MaxUploadBytes: cfg.MaxUploadBytes,
		UploadURLTTL:   cfg.UploadURLTTL,
		CORSOrigins:    cfg.CORSOrigins,
		Log:            log,
	}
	hs := &http.Server{Addr: cfg.HTTPAddr, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	log.Info("api listening", "addr", cfg.HTTPAddr)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := hs.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func runWorker(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	if os.Getenv("ANTHROPIC_API_KEY") == "" {
		log.Warn("ANTHROPIC_API_KEY is not set; agent runs will fail")
	}
	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	p := &jobs.Processor{
		Pool:    pool,
		Storage: s3From(cfg),
		Analyzer: agent.NewClaudeAnalyzer(agent.ClaudeConfig{
			Model: cfg.ClaudeModel, Effort: cfg.ClaudeEffort, ReportLanguage: cfg.ReportLanguage,
		}),
		POS:             millepos.Stub{},
		MaxRowsPerSheet: cfg.MaxRowsPerSheet,
		AutoAnalyze:     cfg.AutoAnalyze,
		Log:             log,
	}
	rc, err := jobs.NewWorkerClient(pool, p, jobs.WorkerConfig{AgentConcurrency: cfg.AnalysisConcurrency, DailyReportHourUTC: cfg.DailyReportHourUTC})
	if err != nil {
		return err
	}
	if err := rc.Start(ctx); err != nil {
		return err
	}
	log.Info("worker started", "agent_concurrency", cfg.AnalysisConcurrency, "model", cfg.ClaudeModel)
	<-ctx.Done()
	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return rc.Stop(stopCtx)
}

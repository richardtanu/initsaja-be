// Package config reads settings from environment variables.
package config

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	DatabaseURL string
	HTTPAddr    string
	JWTSecret   string
	JWTTTL      time.Duration
	CORSOrigins []string

	S3Endpoint       string // used by the API and worker to reach storage
	S3PublicEndpoint string // used in signed URLs handed to browsers
	S3Region         string
	S3Bucket         string
	S3AccessKey      string
	S3SecretKey      string
	S3UsePathStyle   bool
	S3SetupBucket    bool // migrate creates the bucket and sets CORS

	MaxUploadBytes  int64
	UploadURLTTL    time.Duration
	MaxRowsPerSheet int
	AutoAnalyze     bool // run an analysis after each successful upload

	ClaudeModel         string
	ClaudeEffort        string
	AnalysisConcurrency int
	ReportLanguage      string
	// Hour (UTC) for the daily report per tenant; -1 disables it.
	DailyReportHourUTC int
}

func Load() (Config, error) {
	c := Config{
		DatabaseURL: env("DATABASE_URL", "postgres://initsaja:initsaja@localhost:5432/initsaja?sslmode=disable"),
		HTTPAddr:    env("HTTP_ADDR", ":8080"),
		JWTSecret:   os.Getenv("JWT_SECRET"),
		JWTTTL:      envDuration("JWT_TTL", 24*time.Hour),
		CORSOrigins: envList("CORS_ORIGINS", []string{"http://localhost:5173", "http://localhost:3000"}),

		S3Endpoint:       env("S3_ENDPOINT", ""),
		S3PublicEndpoint: env("S3_PUBLIC_ENDPOINT", ""),
		S3Region:         env("S3_REGION", "us-east-1"),
		S3Bucket:         env("S3_BUCKET", "initsaja-uploads"),
		S3AccessKey:      os.Getenv("S3_ACCESS_KEY"),
		S3SecretKey:      os.Getenv("S3_SECRET_KEY"),
		S3UsePathStyle:   envBool("S3_USE_PATH_STYLE", true),
		S3SetupBucket:    envBool("S3_SETUP_BUCKET", false),

		MaxUploadBytes:  int64(envInt("MAX_UPLOAD_BYTES", 50<<20)),
		UploadURLTTL:    envDuration("UPLOAD_URL_TTL", 15*time.Minute),
		MaxRowsPerSheet: envInt("MAX_ROWS_PER_SHEET", 200_000),
		AutoAnalyze:     envBool("AUTO_ANALYZE_ON_UPLOAD", true),

		ClaudeModel:         env("CLAUDE_MODEL", "claude-opus-5-5"),
		ClaudeEffort:        env("CLAUDE_EFFORT", "high"),
		AnalysisConcurrency: envInt("ANALYSIS_CONCURRENCY", 4),
		ReportLanguage:      env("REPORT_LANGUAGE", "English"),
		DailyReportHourUTC:  envInt("DAILY_REPORT_HOUR_UTC", -1),
	}
	if c.S3PublicEndpoint == "" {
		c.S3PublicEndpoint = c.S3Endpoint
	}
	return c, nil
}

// RequireAPI checks settings the HTTP server cannot run without.
func (c Config) RequireAPI() error {
	if len(c.JWTSecret) < 32 {
		return errors.New("JWT_SECRET must be set to at least 32 characters")
	}
	return nil
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	if v, err := strconv.ParseBool(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

func envList(key string, def []string) []string {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

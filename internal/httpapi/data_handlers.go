package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/richardtanu/initsaja-be/internal/db"
	"github.com/richardtanu/initsaja-be/internal/ingest"
	"github.com/richardtanu/initsaja-be/internal/jobs"
	"github.com/richardtanu/initsaja-be/internal/storage"
	"github.com/richardtanu/initsaja-be/internal/store"
)

func pathID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "not found")
		return uuid.Nil, false
	}
	return id, true
}

func queryInt(r *http.Request, key string, def, max int) int {
	n, err := strconv.Atoi(r.URL.Query().Get(key))
	if err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// ---- uploads ----

var reUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func safeName(name string) string {
	base := reUnsafe.ReplaceAllString(filepath.Base(name), "_")
	if len(base) > 120 {
		base = base[len(base)-120:]
	}
	return base
}

func isImageName(name, contentType string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".webp":
		return true
	}
	return strings.HasPrefix(contentType, "image/")
}

type signUploadResponse struct {
	Upload    store.Upload      `json:"upload"`
	URL       string            `json:"url"`
	Method    string            `json:"method"`
	Headers   map[string]string `json:"headers"`
	ExpiresAt time.Time         `json:"expiresAt"`
}

func (s *Server) createUpload(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	if !id.CanWrite() {
		writeError(w, http.StatusForbidden, "viewers cannot upload")
		return
	}
	var in struct {
		Department  string `json:"department"`
		Filename    string `json:"filename"`
		ContentType string `json:"contentType"`
		Size        int64  `json:"size"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !store.ValidDepartment(in.Department) || !id.Scope().Allows(in.Department) {
		writeError(w, http.StatusBadRequest, "unknown or not permitted department")
		return
	}
	if in.Filename == "" || !utf8.ValidString(in.Filename) || len(in.Filename) > 255 {
		writeError(w, http.StatusBadRequest, "filename is required")
		return
	}
	if in.Size <= 0 || in.Size > s.MaxUploadBytes {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("size must be between 1 byte and %d MB", s.MaxUploadBytes>>20))
		return
	}
	// Sheets for every department; screenshots only make sense for Marketing.
	image := isImageName(in.Filename, in.ContentType)
	if !ingest.IsSpreadsheet(in.Filename) && !(image && in.Department == store.DeptMarketing) {
		writeError(w, http.StatusBadRequest, "upload a .csv or .xlsx file (Marketing also accepts .png, .jpg, .webp screenshots)")
		return
	}
	if in.ContentType == "" {
		in.ContentType = "application/octet-stream"
	}

	uploadID := uuid.New()
	key := fmt.Sprintf("tenants/%s/uploads/%s/%s", id.TenantID, uploadID, safeName(in.Filename))
	signed, err := s.Storage.PresignPut(r.Context(), key, in.ContentType, in.Size, s.UploadURLTTL)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	var up store.Upload
	err = db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		var err error
		up, err = store.InsertUpload(r.Context(), tx, store.Upload{
			ID: uploadID, TenantID: id.TenantID, UserID: id.UserID, Department: in.Department,
			Filename: in.Filename, ContentType: in.ContentType, SizeBytes: in.Size, ObjectKey: key,
		})
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, signUploadResponse{Upload: up, URL: signed.URL, Method: signed.Method, Headers: signed.Headers, ExpiresAt: signed.ExpiresAt})
}

func (s *Server) completeUpload(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	uploadID, ok := pathID(w, r)
	if !ok {
		return
	}
	var up store.Upload
	var status int
	var msg string
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		var err error
		up, err = store.GetUpload(r.Context(), tx, uploadID)
		if err != nil {
			return err
		}
		if !id.Scope().Allows(up.Department) || !id.CanWrite() {
			return store.ErrNotFound
		}
		if up.Status != store.UploadPending {
			return nil // already completed; return it unchanged
		}
		size, err := s.Storage.Size(r.Context(), up.ObjectKey)
		if errors.Is(err, storage.ErrNotFound) {
			status, msg = http.StatusConflict, "the file has not reached storage yet; PUT it to the signed URL first"
			return nil
		}
		if err != nil {
			return err
		}
		if size != up.SizeBytes {
			status, msg = http.StatusConflict, fmt.Sprintf("stored file is %d bytes but %d were declared", size, up.SizeBytes)
			return nil
		}
		if err := store.SetUploadStatus(r.Context(), tx, uploadID, store.UploadUploaded, nil); err != nil {
			return err
		}
		if err := s.Enqueue(r.Context(), tx, jobs.IngestUploadArgs{TenantID: id.TenantID, UploadID: uploadID}); err != nil {
			return err
		}
		up, err = store.GetUpload(r.Context(), tx, uploadID)
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if status != 0 {
		writeError(w, status, msg)
		return
	}
	writeJSON(w, http.StatusOK, up)
}

func (s *Server) listUploads(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	var out []store.Upload
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		var err error
		out, err = store.ListUploads(r.Context(), tx, id.Scope(), r.URL.Query().Get("department"), queryInt(r, "limit", 100, 500))
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, nonNil(out))
}

func (s *Server) getUpload(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	uploadID, ok := pathID(w, r)
	if !ok {
		return
	}
	var up store.Upload
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		var err error
		up, err = store.GetUpload(r.Context(), tx, uploadID)
		if err == nil && !id.Scope().Allows(up.Department) {
			err = store.ErrNotFound
		}
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, up)
}

// ---- datasets ----

func (s *Server) listDatasets(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	var out []store.Dataset
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		var err error
		out, err = store.ListDatasets(r.Context(), tx, id.Scope(), r.URL.Query().Get("department"), queryInt(r, "limit", 100, 500))
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, nonNil(out))
}

func (s *Server) getDataset(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	dsID, ok := pathID(w, r)
	if !ok {
		return
	}
	var d store.Dataset
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		var err error
		d, err = store.GetDataset(r.Context(), tx, id.Scope(), dsID)
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) datasetRows(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	dsID, ok := pathID(w, r)
	if !ok {
		return
	}
	limit, offset := queryInt(r, "limit", 100, 1000), queryInt(r, "offset", 0, 1<<30)
	var rows []map[string]any
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		if _, err := store.GetDataset(r.Context(), tx, id.Scope(), dsID); err != nil {
			return err
		}
		var err error
		rows, err = store.DatasetRows(r.Context(), tx, dsID, limit, offset)
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": nonNil(rows), "limit": limit, "offset": offset})
}

// ---- findings ----

func (s *Server) listFindings(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	q := r.URL.Query()
	f := store.FindingFilter{Department: q.Get("department"), Severity: q.Get("severity"), Status: q.Get("status"), Limit: queryInt(r, "limit", 100, 500)}
	if v := q.Get("runId"); v != "" {
		rid, err := uuid.Parse(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "runId is not a valid id")
			return
		}
		f.RunID = &rid
	}
	var out []store.Finding
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		var err error
		out, err = store.ListFindings(r.Context(), tx, id.Scope(), f)
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, nonNil(out))
}

func (s *Server) updateFinding(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	if !id.CanWrite() {
		writeError(w, http.StatusForbidden, "viewers cannot update findings")
		return
	}
	fid, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Status string `json:"status"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !store.ValidFindingStatus(in.Status) {
		writeError(w, http.StatusBadRequest, "status must be open, acknowledged or resolved")
		return
	}
	var f store.Finding
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		var err error
		f, err = store.SetFindingStatus(r.Context(), tx, id.Scope(), fid, in.Status)
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, f)
}

// ---- agent runs ----

func (s *Server) createRun(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	if !id.CanWrite() {
		writeError(w, http.StatusForbidden, "viewers cannot start analyses")
		return
	}
	var in struct {
		Trigger    string      `json:"trigger"`
		Question   string      `json:"question"`
		Department string      `json:"department"`
		DatasetIDs []uuid.UUID `json:"datasetIds"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Trigger != "" && in.Trigger != store.TriggerOnDemand {
		writeError(w, http.StatusBadRequest, "trigger must be on_demand")
		return
	}
	scope := id.Scope()
	run := store.AgentRun{RequestedBy: &id.UserID, Trigger: store.TriggerOnDemand, DatasetIDs: in.DatasetIDs, AllowedDepartments: scope.Departments}
	if in.Department != "" {
		if !store.ValidDepartment(in.Department) || !scope.Allows(in.Department) {
			writeError(w, http.StatusBadRequest, "unknown or not permitted department")
			return
		}
		run.Department = &in.Department
	}
	q := strings.TrimSpace(in.Question)
	if utf8.RuneCountInString(q) > 2000 {
		writeError(w, http.StatusBadRequest, "question is too long (2000 characters max)")
		return
	}
	switch {
	case q != "":
		run.Question = &q
		run.Title = truncate(q, 80)
	case in.Department != "":
		run.Title = "Analysis: " + in.Department
	default:
		run.Title = "Cross-department analysis"
	}
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		for _, dsID := range in.DatasetIDs {
			if _, err := store.GetDataset(r.Context(), tx, scope, dsID); err != nil {
				return err
			}
		}
		var err error
		run, err = store.InsertRun(r.Context(), tx, id.TenantID, run)
		if err != nil {
			return err
		}
		return s.Enqueue(r.Context(), tx, jobs.AgentRunArgs{TenantID: id.TenantID, RunID: run.ID})
	})
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusBadRequest, "one of datasetIds was not found")
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, run)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	var out []store.AgentRun
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		var err error
		out, err = store.ListRuns(r.Context(), tx, id.Scope(), id.UserID, queryInt(r, "limit", 50, 200))
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	// The list omits reports to keep it small; GET /agent/runs/{id} has them.
	for i := range out {
		out[i].Report = nil
	}
	writeJSON(w, http.StatusOK, nonNil(out))
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	runID, ok := pathID(w, r)
	if !ok {
		return
	}
	var run store.AgentRun
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		var err error
		run, err = store.GetRun(r.Context(), tx, runID)
		if err == nil && !store.RunVisible(id.Scope(), id.UserID, run) {
			err = store.ErrNotFound
		}
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (s *Server) listConnectors(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	var out []store.Connector
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		var err error
		out, err = store.ListConnectors(r.Context(), tx)
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// nonNil makes empty lists encode as [] rather than null.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

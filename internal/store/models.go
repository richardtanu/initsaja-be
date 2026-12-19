// Package store holds the data access code. Tenant-scoped functions take a
// pgx.Tx from db.WithTenant, so row-level security applies to every query.
// JSON field names follow the web app's contract (docs/api.md): camelCase.
package store

import (
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/richardtanu/initsaja-be/internal/ingest"
)

var ErrNotFound = errors.New("not found")

// Departments from the product sketch.
const (
	DeptPOS        = "pos"
	DeptOperations = "operations"
	DeptHR         = "hr"
	DeptFinance    = "finance"
	DeptMarketing  = "marketing"
)

type Department struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Source string `json:"source"`
}

var Departments = []Department{
	{DeptPOS, "POS", "Mille POS API (pending API list); sheet upload for now"},
	{DeptOperations, "Operations", "Database sync (database type unknown); sheet upload for now"},
	{DeptHR, "HR", "Sheet upload (.xlsx, .csv)"},
	{DeptFinance, "Finance", "Sheet upload (.xlsx, .csv)"},
	{DeptMarketing, "Marketing", "Screenshot upload (extraction not built yet); sheet upload works"},
}

func ValidDepartment(d string) bool {
	for _, x := range Departments {
		if x.ID == d {
			return true
		}
	}
	return false
}

// Roles. Owner and admin see every department and manage users.
// GUESS: department_head can upload and run analyses for their departments;
// viewer is read-only for their departments.
const (
	RoleOwner          = "owner"
	RoleAdmin          = "admin"
	RoleDepartmentHead = "department_head"
	RoleViewer         = "viewer"
)

func ValidRole(r string) bool {
	switch r {
	case RoleOwner, RoleAdmin, RoleDepartmentHead, RoleViewer:
		return true
	}
	return false
}

type Tenant struct {
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
}

type User struct {
	ID           uuid.UUID `json:"id"`
	TenantID     uuid.UUID `json:"-"`
	Email        string    `json:"email"`
	Name         string    `json:"name"`
	Role         string    `json:"role"`
	Departments  []string  `json:"departments"`
	CreatedAt    time.Time `json:"createdAt"`
	PasswordHash string    `json:"-"`
	Tenant       *Tenant   `json:"tenant,omitempty"`
}

// Upload statuses: pending -> uploaded -> processing -> parsed | needs_review | failed.
const (
	UploadPending     = "pending"
	UploadUploaded    = "uploaded"
	UploadProcessing  = "processing"
	UploadParsed      = "parsed"
	UploadNeedsReview = "needs_review"
	UploadFailed      = "failed"
)

type Upload struct {
	ID          uuid.UUID   `json:"id"`
	TenantID    uuid.UUID   `json:"-"`
	UserID      uuid.UUID   `json:"userId"`
	Department  string      `json:"department"`
	Filename    string      `json:"filename"`
	ContentType string      `json:"contentType"`
	SizeBytes   int64       `json:"size"`
	ObjectKey   string      `json:"-"`
	Status      string      `json:"status"`
	Error       *string     `json:"error,omitempty"`
	CreatedAt   time.Time   `json:"createdAt"`
	UpdatedAt   time.Time   `json:"updatedAt"`
	DatasetIDs  []uuid.UUID `json:"datasetIds"`
}

type Dataset struct {
	ID         uuid.UUID       `json:"id"`
	UploadID   *uuid.UUID      `json:"uploadId"`
	Department string          `json:"department"`
	Name       string          `json:"name"`
	Columns    []ingest.Column `json:"columns"`
	RowCount   int             `json:"rowCount"`
	CreatedAt  time.Time       `json:"createdAt"`
}

const (
	TriggerScheduled = "scheduled"
	TriggerNewData   = "new_data"
	TriggerOnDemand  = "on_demand"
)

type AgentRun struct {
	ID                 uuid.UUID   `json:"id"`
	RequestedBy        *uuid.UUID  `json:"requestedBy"`
	Trigger            string      `json:"trigger"`
	Title              string      `json:"title"`
	Question           *string     `json:"question,omitempty"`
	Department         *string     `json:"department,omitempty"`
	DatasetIDs         []uuid.UUID `json:"datasetIds"`
	AllowedDepartments []string    `json:"-"`
	Status             string      `json:"status"`
	Report             *string     `json:"report,omitempty"`
	Model              *string     `json:"model,omitempty"`
	InputTokens        int64       `json:"inputTokens"`
	OutputTokens       int64       `json:"outputTokens"`
	Error              *string     `json:"error,omitempty"`
	CreatedAt          time.Time   `json:"createdAt"`
	StartedAt          *time.Time  `json:"startedAt"`
	FinishedAt         *time.Time  `json:"finishedAt"`
	FindingIDs         []uuid.UUID `json:"findingIds"`
}

type EvidenceNumber struct {
	Label string `json:"label" jsonschema:"required"`
	Value string `json:"value" jsonschema:"required"`
}

type Evidence struct {
	Query   string           `json:"query" jsonschema:"required,description=The tool call and parameters (dataset, columns, filters) behind the finding, so a person can rerun it."`
	Numbers []EvidenceNumber `json:"numbers" jsonschema:"required,description=The key figures, e.g. {label: 'Revenue Nov', value: 'Rp 120.500.000'}."`
}

type Finding struct {
	ID              uuid.UUID `json:"id"`
	RunID           uuid.UUID `json:"runId"`
	Departments     []string  `json:"departments"`
	Severity        string    `json:"severity"`
	Title           string    `json:"title"`
	Summary         string    `json:"summary"`
	Evidence        Evidence  `json:"evidence"`
	SuggestedAction *string   `json:"suggestedAction,omitempty"`
	Status          string    `json:"status"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

var Severities = []string{"info", "warning", "critical"}

func ValidSeverity(s string) bool { return oneOf(s, Severities) }

var FindingStatuses = []string{"open", "acknowledged", "resolved"}

func ValidFindingStatus(s string) bool { return oneOf(s, FindingStatuses) }

func oneOf(s string, set []string) bool {
	for _, x := range set {
		if x == s {
			return true
		}
	}
	return false
}

type Connector struct {
	Kind       string     `json:"kind"`
	Department string     `json:"department"`
	Status     string     `json:"status"`
	Note       string     `json:"note"`
	LastSyncAt *time.Time `json:"lastSyncAt"`
}

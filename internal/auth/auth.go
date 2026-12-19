// Package auth handles passwords, JWT access tokens and the request identity.
package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/richardtanu/initsaja-be/internal/db"
)

const (
	RoleOwner          = "owner"
	RoleAdmin          = "admin"
	RoleDepartmentHead = "department_head"
	RoleViewer         = "viewer"
)

// Identity is the authenticated caller, taken from a verified token.
type Identity struct {
	UserID      uuid.UUID
	TenantID    uuid.UUID
	Role        string
	Departments []string
}

// IsAdmin reports whether the caller can manage users and see every department.
func (i Identity) IsAdmin() bool { return i.Role == RoleOwner || i.Role == RoleAdmin }

// CanWrite reports whether the caller may upload, start runs and update
// findings. Viewers are read-only.
func (i Identity) CanWrite() bool { return i.Role != RoleViewer }

// Scope is the data scope this caller may read.
func (i Identity) Scope() db.Scope {
	if i.IsAdmin() {
		return db.Scope{TenantID: i.TenantID}
	}
	// A restricted user with no departments gets a scope that matches nothing.
	depts := i.Departments
	if len(depts) == 0 {
		depts = []string{"__none__"}
	}
	return db.Scope{TenantID: i.TenantID, Departments: depts}
}

func HashPassword(pw string) (string, error) {
	if len(pw) < 8 {
		return "", errors.New("password must be at least 8 characters")
	}
	b, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	return string(b), err
}

func CheckPassword(hash, pw string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}

type claims struct {
	TenantID    string   `json:"tid"`
	Role        string   `json:"role"`
	Departments []string `json:"depts,omitempty"`
	jwt.RegisteredClaims
}

// Departments live in the token, so a change to a user's departments takes
// effect at their next login. GUESS: fine for a first version; load them per
// request if roles start changing often.

// Issuer signs and verifies HS256 access tokens.
type Issuer struct {
	secret []byte
	ttl    time.Duration
}

func NewIssuer(secret string, ttl time.Duration) *Issuer {
	return &Issuer{secret: []byte(secret), ttl: ttl}
}

func (is *Issuer) Issue(id Identity) (token string, expires time.Time, err error) {
	now := time.Now()
	expires = now.Add(is.ttl)
	c := claims{
		TenantID:    id.TenantID.String(),
		Role:        id.Role,
		Departments: id.Departments,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   id.UserID.String(),
			Issuer:    "initsaja",
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expires),
		},
	}
	token, err = jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(is.secret)
	return token, expires, err
}

func (is *Issuer) Verify(token string) (Identity, error) {
	var c claims
	_, err := jwt.ParseWithClaims(token, &c, func(t *jwt.Token) (any, error) {
		return is.secret, nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer("initsaja"), jwt.WithExpirationRequired())
	if err != nil {
		return Identity{}, err
	}
	uid, err := uuid.Parse(c.Subject)
	if err != nil {
		return Identity{}, fmt.Errorf("bad subject: %w", err)
	}
	tid, err := uuid.Parse(c.TenantID)
	if err != nil {
		return Identity{}, fmt.Errorf("bad tenant: %w", err)
	}
	return Identity{UserID: uid, TenantID: tid, Role: c.Role, Departments: c.Departments}, nil
}

type ctxKey struct{}

func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

func FromContext(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(ctxKey{}).(Identity)
	return id, ok
}

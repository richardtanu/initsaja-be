package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/richardtanu/initsaja-be/internal/auth"
	"github.com/richardtanu/initsaja-be/internal/db"
	"github.com/richardtanu/initsaja-be/internal/store"
)

type authResponse struct {
	Token     string     `json:"token"`
	ExpiresAt string     `json:"expiresAt"`
	User      store.User `json:"user"`
}

func (s *Server) issue(w http.ResponseWriter, status int, u store.User, t store.Tenant) {
	token, exp, err := s.Issuer.Issue(auth.Identity{UserID: u.ID, TenantID: u.TenantID, Role: u.Role, Departments: u.Departments})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not issue token")
		return
	}
	u.Tenant = &t
	writeJSON(w, status, authResponse{Token: token, ExpiresAt: exp.UTC().Format("2006-01-02T15:04:05Z"), User: u})
}

var (
	dummyOnce sync.Once
	dummy     string
)

func dummyHash() string {
	dummyOnce.Do(func() { dummy, _ = auth.HashPassword("not-a-real-password") })
	return dummy
}

func validEmail(e string) bool {
	e = strings.TrimSpace(e)
	at := strings.Index(e, "@")
	return at > 0 && at < len(e)-3 && strings.Contains(e[at:], ".") && !strings.ContainsAny(e, " \t")
}

func (s *Server) signup(w http.ResponseWriter, r *http.Request) {
	var in struct {
		CompanyName string `json:"companyName"`
		Name        string `json:"name"`
		Email       string `json:"email"`
		Password    string `json:"password"`
	}
	if !decode(w, r, &in) {
		return
	}
	in.CompanyName, in.Name = strings.TrimSpace(in.CompanyName), strings.TrimSpace(in.Name)
	if in.CompanyName == "" || in.Name == "" || !validEmail(in.Email) {
		writeError(w, http.StatusBadRequest, "companyName, name and a valid email are required")
		return
	}
	hash, err := auth.HashPassword(in.Password)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	t, u, err := store.CreateTenantWithOwner(r.Context(), s.Pool, in.CompanyName, store.User{Email: in.Email, Name: in.Name, PasswordHash: hash})
	if errors.Is(err, store.ErrEmailTaken) {
		writeError(w, http.StatusConflict, "an account with this email already exists")
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	s.issue(w, http.StatusCreated, u, t)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !decode(w, r, &in) {
		return
	}
	u, err := store.UserByEmailForLogin(r.Context(), s.Pool, in.Email)
	if errors.Is(err, store.ErrNotFound) {
		auth.CheckPassword(dummyHash(), in.Password) // same work as a real check, so timing does not reveal accounts
		writeError(w, http.StatusUnauthorized, "wrong email or password")
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if !auth.CheckPassword(u.PasswordHash, in.Password) {
		writeError(w, http.StatusUnauthorized, "wrong email or password")
		return
	}
	var t store.Tenant
	if err := db.WithTenant(r.Context(), s.Pool, u.TenantID, func(tx pgx.Tx) error {
		t, err = store.GetTenant(r.Context(), tx, u.TenantID)
		return err
	}); err != nil {
		s.internalError(w, r, err)
		return
	}
	s.issue(w, http.StatusOK, u, t)
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	var u store.User
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		var err error
		if u, err = store.GetUser(r.Context(), tx, id.UserID); err != nil {
			return err
		}
		t, err := store.GetTenant(r.Context(), tx, id.TenantID)
		u.Tenant = &t
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, u)
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	if !id.IsAdmin() {
		writeError(w, http.StatusForbidden, "only owners and admins can list users")
		return
	}
	var users []store.User
	err := db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		var err error
		users, err = store.ListUsers(r.Context(), tx)
		return err
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, users)
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request) {
	id := identity(r)
	if !id.IsAdmin() {
		writeError(w, http.StatusForbidden, "only owners and admins can add users")
		return
	}
	var in struct {
		Name        string   `json:"name"`
		Email       string   `json:"email"`
		Password    string   `json:"password"`
		Role        string   `json:"role"`
		Departments []string `json:"departments"`
	}
	if !decode(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Name) == "" || !validEmail(in.Email) {
		writeError(w, http.StatusBadRequest, "name and a valid email are required")
		return
	}
	if !store.ValidRole(in.Role) || in.Role == store.RoleOwner {
		writeError(w, http.StatusBadRequest, "role must be admin, department_head or viewer")
		return
	}
	for _, d := range in.Departments {
		if !store.ValidDepartment(d) {
			writeError(w, http.StatusBadRequest, "unknown department "+d)
			return
		}
	}
	hash, err := auth.HashPassword(in.Password)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var u store.User
	err = db.WithTenant(r.Context(), s.Pool, id.TenantID, func(tx pgx.Tx) error {
		var err error
		u, err = store.InsertUser(r.Context(), tx, store.User{TenantID: id.TenantID, Email: in.Email, Name: strings.TrimSpace(in.Name), PasswordHash: hash, Role: in.Role, Departments: in.Departments})
		return err
	})
	if errors.Is(err, store.ErrEmailTaken) {
		writeError(w, http.StatusConflict, "an account with this email already exists")
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, u)
}

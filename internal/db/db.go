// Package db owns the Postgres connection pool, schema migrations and the
// tenant-scoped transaction helper that every request and job goes through.
package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// AppRole is the Postgres role tenant transactions switch to. Row-level
// security applies to it, so a query that forgets its tenant filter still
// cannot read another tenant's rows.
const AppRole = "initsaja_app"

// Connect opens a pgx pool and checks the connection.
func Connect(ctx context.Context, url string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("open pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return pool, nil
}

// Scope says whose data a unit of work may touch.
type Scope struct {
	TenantID uuid.UUID
	// Departments the caller may read. Nil or empty means every department.
	Departments []string
}

// AllDepartments reports whether the scope is unrestricted.
func (s Scope) AllDepartments() bool { return len(s.Departments) == 0 }

// Allows reports whether the scope may read the given department.
func (s Scope) Allows(dept string) bool {
	if s.AllDepartments() {
		return true
	}
	for _, d := range s.Departments {
		if d == dept {
			return true
		}
	}
	return false
}

// WithTenant runs fn in a transaction bound to one tenant: the role is
// switched to AppRole and app.tenant_id is set, so RLS policies apply.
// The transaction commits if fn returns nil.
func WithTenant(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, fn func(tx pgx.Tx) error) (err error) {
	if tenantID == uuid.Nil {
		return errors.New("db: tenant id is required")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback(ctx)
		}
	}()
	if _, err = tx.Exec(ctx, "SET LOCAL ROLE "+AppRole); err != nil {
		return fmt.Errorf("set role: %w", err)
	}
	if _, err = tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID.String()); err != nil {
		return fmt.Errorf("set tenant: %w", err)
	}
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

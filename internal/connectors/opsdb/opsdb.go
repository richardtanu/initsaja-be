// Package opsdb will sync the Operations department's database.
//
// STUB: the database type is not known yet (open question in the design
// doc). The plan is a read-only connection, synced nightly or by change
// capture, mapping orders, stock levels and fulfilment times into datasets
// for department "operations". Until then Operations uploads sheet exports.
package opsdb

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

var ErrNotAvailable = errors.New("operations db: database type unknown; upload Operations exports as sheets")

type Syncer interface {
	Sync(ctx context.Context, tenantID uuid.UUID) error
}

type Stub struct{}

func (Stub) Sync(context.Context, uuid.UUID) error { return ErrNotAvailable }

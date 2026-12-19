// Package millepos will pull sales from the Mille POS API.
//
// STUB: Blitz has asked Mille support for their API list (endpoints, auth,
// rate limits, webhooks or polling). Until it arrives, POS data comes in as
// sheet exports through the normal upload flow. When the API is known,
// implement Client so Sync writes transactions into a dataset (department
// "pos") and enqueue a new_data agent run, exactly as ingest does.
package millepos

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

var ErrNotAvailable = errors.New("mille pos: API details not available yet; upload POS exports as sheets")

type Client interface {
	Sync(ctx context.Context, tenantID uuid.UUID) error
}

// Stub reports that the integration is not built yet.
type Stub struct{}

func (Stub) Sync(context.Context, uuid.UUID) error { return ErrNotAvailable }

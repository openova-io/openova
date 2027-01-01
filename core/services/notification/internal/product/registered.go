package product

import (
	"context"
	"database/sql"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
)

// Registered runs do in one transaction with the caller's row in place, under
// the limits of its Organization: for a registration that has a table of its
// own and refers to that row.
func (p *Postgres) Registered(ctx context.Context, c caller.Caller, do func(*sql.Tx, time.Time) error) error {
	return p.registered(ctx, c, do)
}

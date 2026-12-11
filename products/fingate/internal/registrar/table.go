package registrar

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Table reads the registrar's table for the open-banking API, which decides with it whether a
// partner certificate is honoured: only while the row of its client is active, the organization
// controller made the client (state ready), and the row holds the certificate's thumbprint. A
// certificate that was signed and never recorded is in no row, so it is honoured nowhere, and
// taking a certificate back is setting its row to suspended. Table neither writes nor migrates.
type Table struct{ pool *pgxpool.Pool }

// OpenTable connects to the database of the registrar's table at url.
func OpenTable(ctx context.Context, url string) (*Table, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("registrar table: %w", err)
	}
	return &Table{pool: pool}, nil
}

// Close closes every connection of the table.
func (t *Table) Close() { t.pool.Close() }

// Active reports whether the row of clientID is active and ready and holds thumbprint.
func (t *Table) Active(ctx context.Context, clientID, thumbprint string) (bool, error) {
	var ok bool
	err := t.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM registrar_clients WHERE client_id = $1
		AND certificate_thumbprint = $2 AND desired = 'active' AND state = 'ready')`, clientID, thumbprint).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("registrar table: read the client %s: %w", clientID, err)
	}
	return ok, nil
}

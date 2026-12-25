// Package migrations holds the schema of the service's own database, one
// numbered file per step, each only adding to the one before.
package migrations

import "embed"

// Files are the numbered steps.
//
//go:embed *.sql
var Files embed.FS

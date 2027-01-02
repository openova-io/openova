package storetest

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/lib/pq" // the driver "postgres"
)

// DatabaseURL names the variable with the address of a real PostgreSQL. The
// workflow test-tenant-integration.yaml sets it; without it the tests skip.
const DatabaseURL = "ORGANIZATIONS_TEST_PG_URL"

var schemas atomic.Int64

// Database makes an own, empty schema for one test and returns its address.
func Database(t *testing.T) (address string) {
	t.Helper()
	base := os.Getenv(DatabaseURL)
	if base == "" {
		t.Skip(DatabaseURL + " is not set")
	}
	admin, err := sql.Open("postgres", base)
	must(t, err)
	schema := fmt.Sprintf("organizations_%d_%d", time.Now().UnixNano(), schemas.Add(1))
	_, err = admin.Exec("CREATE SCHEMA " + schema)
	must(t, err)
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Errorf("drop the schema: %v", err)
		}
		_ = admin.Close()
	})
	u, err := url.Parse(base)
	must(t, err)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

// Pool opens the database at address once more: another process.
func Pool(t *testing.T, address string) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", address)
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

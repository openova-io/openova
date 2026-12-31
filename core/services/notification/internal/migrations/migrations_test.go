package migrations

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	_ "github.com/lib/pq"
)

// emptySchema opens the test database with a schema of its own, which is gone
// after the test.
func emptySchema(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is not set: this test needs PostgreSQL")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("DATABASE_URL is not a URL")
	}
	name := fmt.Sprintf("migrations_%d", time.Now().UnixNano())
	q := u.Query()
	q.Set("search_path", name)
	u.RawQuery = q.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(`CREATE SCHEMA ` + name); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DROP SCHEMA ` + name + ` CASCADE`)
		_ = db.Close()
	})
	return db
}

func TestUpTwiceAndTogether(t *testing.T) {
	db := emptySchema(t)

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = Up(context.Background(), db)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("replica %d: %v", i, err)
		}
	}
	var steps int
	if err := db.QueryRow(`SELECT count(*) FROM schema_steps`).Scan(&steps); err != nil {
		t.Fatal(err)
	}
	written, err := filepath.Glob("*.sql")
	if err != nil || steps != len(written) {
		t.Errorf("recorded steps = %d, want %d (%v)", steps, len(written), err)
	}
	for _, table := range []string{"callers", "caller_keys", "notices", "idempotency_keys", "outbox", "product_callers", "notice_types", "erasures", "sender_domains"} {
		var there bool
		if err := db.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, table).Scan(&there); err != nil || !there {
			t.Errorf("table %s: there = %v, err = %v", table, there, err)
		}
	}
}

// A database that has the first three steps, with a caller in it, gets the
// fourth alone.
func TestTheSenderDomainsComeAfterTheDeletion(t *testing.T) {
	db, ctx := emptySchema(t), context.Background()
	before := fstest.MapFS{}
	for _, name := range []string{"0001_notices.sql", "0002_products.sql", "0003_organization_deleted.sql"} {
		step, err := Files.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		before[name] = &fstest.MapFile{Data: step}
	}
	if err := apply(ctx, db, before); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO product_callers (id, organization, display_name, created_at, updated_at)
		VALUES ('organization/acme/shop', 'acme', 'acme', now(), now())`); err != nil {
		t.Fatal(err)
	}
	if err := Up(ctx, db); err != nil {
		t.Fatal(err)
	}
	var callers, domains, steps int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM product_callers), (SELECT count(*) FROM sender_domains),
		(SELECT count(*) FROM schema_steps)`).Scan(&callers, &domains, &steps); err != nil {
		t.Fatal(err)
	}
	if callers != 1 || domains != 0 || steps != 4 {
		t.Errorf("%d callers, %d domains, %d steps", callers, domains, steps)
	}
}

func TestAFailedStepLeavesNothing(t *testing.T) {
	db := emptySchema(t)
	files := fstest.MapFS{
		"0001_a.sql": {Data: []byte(`CREATE TABLE a (id int);`)},
		"0002_b.sql": {Data: []byte(`CREATE TABLE b (id int); SELECT no_such_function();`)},
	}
	if err := apply(context.Background(), db, files); err == nil {
		t.Fatal("apply succeeded with a broken step")
	}
	var there bool
	if err := db.QueryRow(`SELECT to_regclass('a') IS NOT NULL OR to_regclass('schema_steps') IS NOT NULL`).Scan(&there); err != nil {
		t.Fatal(err)
	}
	if there {
		t.Error("the failed run left tables behind")
	}
}

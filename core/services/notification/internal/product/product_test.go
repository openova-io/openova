package product

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/catalogue"
	"github.com/openova-io/openova/core/services/notification/internal/migrations"
)

type fixed struct {
	mu sync.Mutex
	at time.Time
}

func (c *fixed) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fixed) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func fixture(t *testing.T) (*Postgres, *sql.DB, *fixed) {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is not set: this test needs PostgreSQL")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("DATABASE_URL is not a URL")
	}
	name := fmt.Sprintf("product_%d", time.Now().UnixNano())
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
	if err := migrations.Up(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	c := &fixed{at: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)}
	return NewPostgres(db, c), db, c
}

func of(organization, account string) caller.Caller {
	return caller.Caller{ID: "organization/" + organization + "/" + account, Kind: caller.Organization, DisplayName: organization}
}

func text(subject string) []byte {
	return []byte(`{"defaultLanguage":"en","texts":{"en":{"subject":"` + subject + `","text":"Hello"}}}`)
}

func count(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestATypeBelongsToOneServiceAccount(t *testing.T) {
	p, _, _ := fixture(t)
	ctx := context.Background()
	web := of("acme", "web")
	if err := p.Put(ctx, web, "welcome", text("one")); err != nil {
		t.Fatal(err)
	}
	for _, other := range []caller.Caller{of("acme", "shop"), of("other", "web")} {
		if _, err := p.Get(ctx, other, "welcome"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s reads the type: %v", other.ID, err)
		}
		if err := p.Remove(ctx, other, "welcome"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s removes the type: %v", other.ID, err)
		}
		if types, err := p.List(ctx, other); err != nil || len(types) != 0 {
			t.Errorf("%s lists %d types, %v", other.ID, len(types), err)
		}
	}
	if types, err := p.List(ctx, web); err != nil || len(types) != 1 || types[0].CallerName != "acme" {
		t.Errorf("own types: %d, %v", len(types), err)
	}
	if err := p.Put(ctx, caller.Caller{ID: "child-a", Kind: caller.Sovereign}, "welcome", text("one")); !errors.Is(err, caller.ErrForbidden) {
		t.Errorf("a child registers a type: %v", err)
	}
	if err := p.Remove(ctx, web, "welcome"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Get(ctx, web, "welcome"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a removed type is still there: %v", err)
	}
}

func TestVersions(t *testing.T) {
	p, db, c := fixture(t)
	ctx, web := context.Background(), of("acme", "web")
	id := func(subject string) string {
		t.Helper()
		if err := p.Put(ctx, web, "welcome", text(subject)); err != nil {
			t.Fatal(err)
		}
		got, err := p.Get(ctx, web, "welcome")
		if err != nil {
			t.Fatal(err)
		}
		return got.ID
	}
	first := id("one")
	if again := id("one"); again != first {
		t.Error("the same definition makes a new version")
	}
	second := id("two")
	if second == first || count(t, db, `SELECT count(*) FROM notice_types`) != 2 {
		t.Error("a new version does not leave the first in place")
	}
	c.add(2 * keepRetired)
	id("three")
	if n := count(t, db, `SELECT count(*) FROM notice_types`); n != 1 && n != 2 {
		t.Errorf("%d versions are kept", n)
	}
	if n := count(t, db, `SELECT count(*) FROM notice_types WHERE id = '`+first+`'`); n != 0 {
		t.Error("an old version that no notice needs is kept")
	}
	if err := p.Put(ctx, web, "welcome", []byte(`{}`)); !errors.Is(err, catalogue.ErrInvalidDefinition) {
		t.Errorf("an empty definition: %v", err)
	}
}

func TestDisplayName(t *testing.T) {
	p, _, _ := fixture(t)
	ctx, web := context.Background(), of("acme", "web")
	if err := p.Put(ctx, web, "welcome", text("one")); err != nil {
		t.Fatal(err)
	}
	if err := p.Rename(ctx, web, "Acme Shop"); err != nil {
		t.Fatal(err)
	}
	if got, err := p.Get(ctx, web, "welcome"); err != nil || got.CallerName != "Acme Shop" {
		t.Errorf("name %q, %v", got.CallerName, err)
	}
	for _, name := range []string{"", " ", "a@example.org", "<x>", "a\r\nBcc: b", strings.Repeat("x", 201)} {
		if err := p.Rename(ctx, web, name); !errors.Is(err, ErrInvalidName) {
			t.Errorf("%q: %v", name, err)
		}
	}
}

func TestLimitsOfOneOrganization(t *testing.T) {
	p, _, c := fixture(t)
	ctx := context.Background()
	for i := range maxTypes {
		if err := p.Put(ctx, of("acme", "web"), fmt.Sprintf("t%d", i), text("one")); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Put(ctx, of("acme", "web"), "one-more", text("one")); !errors.Is(err, ErrTooMany) {
		t.Errorf("more types than the limit: %v", err)
	}
	var wait sync.WaitGroup
	results := make(chan error, maxCallers+4)
	for i := range maxCallers + 4 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			results <- p.Rename(ctx, of("busy", fmt.Sprintf("a%d", i)), "Busy")
		}()
	}
	wait.Wait()
	close(results)
	refused := 0
	for err := range results {
		if errors.Is(err, ErrTooMany) {
			refused++
		} else if err != nil {
			t.Error(err)
		}
	}
	if refused != 4 {
		t.Errorf("%d callers refused, want 4", refused)
	}
	if err := p.Rename(ctx, of("other", "web"), "Other"); err != nil {
		t.Errorf("one Organization takes the room of another: %v", err)
	}
	c.add(2 * keepRetired)
	if err := p.Rename(ctx, of("busy", "late"), "Busy"); err != nil {
		t.Errorf("a caller without a type keeps its place: %v", err)
	}
}

func TestARefusalOfTheDatabaseRepeatsNoValue(t *testing.T) {
	p, db, _ := fixture(t)
	if _, err := db.Exec(`DROP TABLE notice_types CASCADE`); err != nil {
		t.Fatal(err)
	}
	err := p.Put(context.Background(), of("acme", "web"), "secret-name", text("one"))
	if err == nil || strings.Contains(err.Error(), "secret-name") || !strings.HasPrefix(err.Error(), "product: ") {
		t.Errorf("err = %v", err)
	}
}

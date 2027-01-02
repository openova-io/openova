package senderdomain

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/migrations"
	"github.com/openova-io/openova/core/services/notification/internal/product"
)

type fixed struct {
	mu sync.Mutex
	at time.Time
}

func (c *fixed) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.at }

func (c *fixed) add(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.at = c.at.Add(d) }

// zone is what the public DNS holds.
type zone struct {
	mu     sync.Mutex
	txt    map[string][]string
	silent bool
	asked  int
}

func (z *zone) LookupTXT(_ context.Context, name string) ([]string, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.asked++
	if z.silent {
		return nil, &net.DNSError{Err: "server misbehaving", Name: name, IsTemporary: true}
	}
	values, ok := z.txt[strings.TrimSuffix(name, ".")]
	if !ok || !strings.HasSuffix(name, ".") {
		return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	return values, nil
}

func (z *zone) set(name string, values ...string) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if delete(z.txt, name); len(values) > 0 {
		z.txt[name] = values
	}
}

func (z *zone) quiet(silent bool) { z.mu.Lock(); defer z.mu.Unlock(); z.silent = silent }

// publish does what the owner of the domain is asked to do.
func (z *zone) publish(s Status) {
	for _, r := range s.Records {
		z.set(r.Name, r.Value)
	}
}

type fixture struct {
	*Registry
	t     *testing.T
	db    *sql.DB
	clock *fixed
	zone  *zone
	keys  string // the folder of the vault keys
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is not set: this test needs PostgreSQL")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("DATABASE_URL is not a URL")
	}
	name := fmt.Sprintf("senderdomain_%d", time.Now().UnixNano())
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
	f := &fixture{t: t, db: db, clock: &fixed{at: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)},
		zone: &zone{txt: map[string][]string{}}, keys: t.TempDir()}
	f.key("recipient", "r")
	f.key("k1", "1")
	f.current("k1")
	f.Registry = f.registry("cloud.example.org")
	return f
}

func (f *fixture) registry(reserved ...string) *Registry {
	return New(f.db, product.NewPostgres(f.db, f.clock), credential.NewFiles(f.keys), f.zone, f.clock, reserved)
}

func (f *fixture) key(name, letter string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.keys, name), []byte(strings.Repeat(letter, 32)), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) current(id string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.keys, "current"), []byte(id), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func of(organization, account string) caller.Caller {
	return caller.Caller{ID: "organization/" + organization + "/" + account, Kind: caller.Organization, Account: "uid-" + account, DisplayName: organization}
}

var shop, stall = of("acme", "shop"), of("other", "stall")

func (f *fixture) put(c caller.Caller, domain string) Status {
	f.t.Helper()
	s, err := f.Put(context.Background(), c, domain)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

// later reads the status after the pause between two checks.
func (f *fixture) later(c caller.Caller) Status {
	f.t.Helper()
	f.clock.add(checkPause)
	s, err := f.Get(context.Background(), c)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *fixture) sends(c caller.Caller, domain string) {
	f.t.Helper()
	s, err := f.Sender(context.Background(), c.ID, c.Account)
	if err != nil {
		f.t.Fatal(err)
	}
	got := ""
	if s != nil {
		got = s.Domain
	}
	if got != domain {
		f.t.Errorf("%s sends from %q, want %q", c.ID, got, domain)
	}
}

func states(s Status) string { return s.State + " " + s.Records[0].State + " " + s.Records[1].State }

func (f *fixture) want(s Status, states_ string) {
	f.t.Helper()
	if got := states(s); got != states_ {
		f.t.Errorf("state, dkim, dmarc: %s, want %s", got, states_)
	}
}

func TestADomainIsUsedOnlyAfterItsRecordsWereRead(t *testing.T) {
	f := newFixture(t)
	s := f.put(shop, "Mail.Example.COM.")
	f.want(s, "pending missing missing")
	dkimName, dmarcName := s.Records[0].Name, s.Records[1].Name
	if s.Domain != "mail.example.com" || !strings.HasSuffix(dkimName, "._domainkey.mail.example.com") || dmarcName != "_dmarc.mail.example.com" {
		t.Errorf("%+v", s)
	}
	f.sends(shop, "")

	f.zone.set(dkimName, s.Records[0].Value)
	f.want(f.later(shop), "pending found missing")
	f.sends(shop, "")
	f.zone.set(dmarcName, s.Records[1].Value)
	f.want(f.later(shop), "verified found found")
	f.sends(shop, "mail.example.com")
	f.sends(stall, "")

	// The same domain again keeps the key that is published.
	if again := f.put(shop, "mail.example.com"); again.Records[0] != (Record{"dkim", "TXT", dkimName, s.Records[0].Value, Found}) {
		t.Errorf("another key: %+v", again)
	}

	// The owner takes a record away.
	f.zone.set(dkimName)
	f.want(f.later(shop), "pending missing found")
	f.sends(shop, "")
}

func TestWhatCountsAsARecord(t *testing.T) {
	const key = "v=DKIM1; k=rsa; p=abc"
	for name, tc := range map[string]struct {
		judge  func([]string) string
		values []string
		want   string
	}{
		"the key":                  {sameKey(key), []string{key}, Found},
		"the key as a console":     {sameKey(key), []string{"v=DKIM1;k=rsa;  p=abc;"}, Found},
		"another key":              {sameKey(key), []string{"v=DKIM1; k=rsa; p=abd"}, Different},
		"two keys":                 {sameKey(key), []string{key, "v=DKIM1; p=x"}, Different},
		"an empty answer":          {sameKey(key), nil, Missing},
		"a policy":                 {policy, []string{"v=DMARC1; p=none; rua=mailto:a@example.org"}, Found},
		"a policy beside a record": {policy, []string{"verify=1", "v=DMARC1;p=quarantine"}, Found},
		"no policy":                {policy, []string{"verify=1"}, Missing},
		"a policy of nothing":      {policy, []string{"v=DMARC1; sp=reject"}, Different},
		"two policies":             {policy, []string{"v=DMARC1; p=none", "v=DMARC1; p=reject"}, Different},
	} {
		if got := tc.judge(tc.values); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}

// A second product cannot get the domain of the first, whatever it copies.
func TestOneProductNeverSendsFromTheDomainOfAnother(t *testing.T) {
	f := newFixture(t)
	f.zone.publish(f.put(shop, "mail.example.com"))
	f.want(f.later(shop), "verified found found")

	s := f.put(stall, "mail.example.com")
	if s.Records[0].Name == f.later(shop).Records[0].Name {
		t.Fatal("two products are asked for the same record")
	}
	f.want(s, "pending missing found") // the first product's records are there
	f.sends(stall, "")

	// Even with its own key published, one at a time.
	f.zone.publish(s)
	f.want(f.later(stall), "taken found found")
	f.sends(stall, "")
	f.sends(shop, "mail.example.com")

	// The first gives it back.
	if err := f.Remove(context.Background(), shop); err != nil {
		t.Fatal(err)
	}
	f.want(f.later(stall), "verified found found")
	f.sends(shop, "")
	f.sends(stall, "mail.example.com")
}

func TestAnotherDomainStartsAgain(t *testing.T) {
	f := newFixture(t)
	first := f.put(shop, "mail.example.com")
	f.zone.publish(first)
	f.later(shop)
	if _, err := f.Put(context.Background(), shop, "news.example.com"); err != nil {
		t.Fatal(err)
	}
	f.sends(shop, "")
	f.clock.add(KeyPause)
	if back := f.put(shop, "mail.example.com"); back.Records[0].Name == first.Records[0].Name || back.State != Pending {
		t.Errorf("a domain that was left counts as proven: %+v", back)
	}
	if _, err := f.Put(context.Background(), of("acme", "second"), "x.example.com"); !errors.Is(err, ErrTooSoon) {
		t.Errorf("the Organization makes one key after the other: %v", err)
	}
	f.put(stall, "y.example.com") // another Organization is not held up
}

// Two checks overlap and the slow one saw the records that are gone by now.
func TestASlowCheckDoesNotUndoALaterOne(t *testing.T) {
	f := newFixture(t)
	s := f.put(shop, "mail.example.com")
	f.zone.publish(s)
	f.later(shop)
	claimed := f.now()
	g, err := f.of(context.Background(), shop.ID, shop.Account)
	if err != nil {
		t.Fatal(err)
	}
	f.zone.set(s.Records[0].Name)
	f.want(f.later(shop), "pending missing found")
	f.zone.publish(s) // what the slow check read
	if err := f.check(context.Background(), g, claimed); err != nil {
		t.Fatal(err)
	}
	f.sends(shop, "")
}

func TestTheEnvironmentsDomainsAreNobodys(t *testing.T) {
	f := newFixture(t)
	for _, domain := range []string{"cloud.example.org", "CLOUD.example.org.", "shop.cloud.example.org", "example.org"} {
		if _, err := f.Put(context.Background(), shop, domain); !errors.Is(err, ErrReserved) {
			t.Errorf("%s: %v", domain, err)
		}
	}
	for _, domain := range []string{"", "example", "a b.example.com", "x@example.com", "192.0.2.1", "a.example.com\r\nx", "*.example.com",
		"-a.example.com", "ex\u0430mple.com", "notification.svc.cluster.local", "a.internal", "localhost", strings.Repeat("a.", 100) + "com"} {
		if _, err := f.Put(context.Background(), shop, domain); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v", domain, err)
		}
	}
	// Another kind of caller is refused before its domain is read and before a
	// key is made, so it learns nothing and the pause between two keys is not its.
	for _, domain := range []string{"mail.example.com", "mail.example.com", "example", "cloud.example.org"} {
		if _, err := f.Put(context.Background(), caller.Caller{ID: "child-a", Kind: caller.Sovereign}, domain); !errors.Is(err, caller.ErrForbidden) {
			t.Errorf("a Sovereign names %s: %v", domain, err)
		}
	}
	f.put(shop, "myexample.org") // ends alike, and is no name below

	// The domains below which Organizations get their names, as the chart lists
	// them, with the names of any depth below.
	f.Registry = f.registry("cloud.example.org", "homes.example.net", "rest.example.com")
	for _, domain := range []string{"homes.example.net", "rest.example.com", "acme.homes.example.net", "console.acme.homes.example.net", "other.rest.example.com"} {
		if _, err := f.Put(context.Background(), stall, domain); !errors.Is(err, ErrReserved) {
			t.Errorf("%s: %v", domain, err)
		}
	}
	f.Registry = f.registry("cloud.example.org")

	// The environment gets the domain of a product: the product loses it before
	// any check, and the check says so.
	f.zone.publish(f.put(stall, "mail.example.com"))
	f.later(stall)
	f.Registry = f.registry("example.com")
	f.sends(stall, "")
	f.want(f.later(stall), "taken found found")
}

// A domain a product has proven and sends from becomes one of the environment's
// own. However the two are written and whichever lies below the other: the
// product sends nothing more from it, reads why before any check, and gets no
// further key; it can still give the domain back. Where the environment gives
// the domain up, the product sends from it again.
func TestAProvenDomainTheEnvironmentTakes(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ proven, reserved string }{
		{"mail.example.com", "mail.example.com"},
		{"mail.example.com", "example.com"},
		{"example.com", "pool.example.com"},
		{"Mail.Example.com.", "mail.EXAMPLE.com"},
		{"mail.example.com", " example.com. "},
		{"mail.xn--bcher-kva.example", "XN--BCHER-KVA.example"},
	} {
		t.Run(tc.proven+" under "+tc.reserved, func(t *testing.T) {
			f := newFixture(t)
			named := f.put(stall, tc.proven)
			f.zone.publish(named)
			if s := f.later(stall); s.State != Verified || s.Reserved {
				t.Fatalf("not proven: %+v", s)
			}
			f.sends(stall, named.Domain)

			f.Registry = f.registry("cloud.example.org", tc.reserved)
			f.sends(stall, "")
			s, err := f.Get(ctx, stall)
			if err != nil || s.State != Taken || !s.Reserved {
				t.Errorf("before a check: %+v, %v", s, err)
			}
			if s := f.later(stall); s.State != Taken || !s.Reserved {
				t.Errorf("after a check: %+v", s)
			}
			// The check wrote it down: a replica that holds the former list still
			// does not sign with the domain either.
			if g, err := f.of(ctx, stall.ID, stall.Account); err != nil || g.state != Taken {
				t.Errorf("the row after a check: %s, %v", g.state, err)
			}
			f.clock.add(KeyPause)
			if _, err := f.NewKey(ctx, stall); !errors.Is(err, ErrReserved) {
				t.Errorf("the next key: %v", err)
			}
			if _, err := f.Put(ctx, stall, tc.proven); !errors.Is(err, ErrReserved) {
				t.Errorf("named again: %v", err)
			}
			f.sends(stall, "")

			f.Registry = f.registry("cloud.example.org", "")
			if s := f.later(stall); s.State != Verified || s.Reserved {
				t.Errorf("given up: %+v", s)
			}
			f.sends(stall, named.Domain)

			f.Registry = f.registry(tc.reserved)
			if err := f.Remove(ctx, stall); err != nil {
				t.Errorf("remove: %v", err)
			}
			if _, err := f.Get(ctx, stall); !errors.Is(err, ErrNotFound) {
				t.Errorf("removed: %v", err)
			}
		})
	}
}

// Taken by another product is not taken by the environment: the two read apart.
func TestTakenByAnotherProductIsNotReserved(t *testing.T) {
	f := newFixture(t)
	f.zone.publish(f.put(shop, "mail.example.com"))
	f.later(shop)
	f.zone.publish(f.put(stall, "mail.example.com"))
	if s := f.later(stall); s.State != Taken || s.Reserved {
		t.Errorf("%+v", s)
	}
}

func TestADomainOutlivesADNSFailureForADay(t *testing.T) {
	f := newFixture(t)
	f.zone.publish(f.put(shop, "mail.example.com"))
	f.later(shop)
	f.zone.quiet(true)
	f.want(f.later(shop), "verified unread unread")
	f.sends(shop, "mail.example.com")
	f.clock.add(trusted)
	f.sends(shop, "") // also when no check ran since
	f.want(f.later(shop), "pending unread unread")
	f.zone.quiet(false)
	f.want(f.later(shop), "verified found found")
}

// The checks go on without a product that asks.
func TestDueDomainsAreChecked(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	did := func() bool {
		t.Helper()
		did, err := f.checkDue(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return did
	}
	s := f.put(shop, "mail.example.com")
	if did() {
		t.Error("checked again at once")
	}
	f.zone.publish(s)
	f.clock.add(time.Minute)
	if !did() || did() {
		t.Error("want one check after a minute")
	}
	f.sends(shop, "mail.example.com")
	f.zone.set(s.Records[1].Name)
	f.clock.add(59 * time.Minute)
	if did() {
		t.Error("a settled domain is read more than once an hour")
	}
	f.clock.add(time.Minute)
	if !did() {
		t.Error("a settled domain is not read again")
	}
	f.sends(shop, "")
}

// A check that read DNS before the domain was replaced changes nothing.
func TestALateCheckDoesNotVerifyAnotherRegistration(t *testing.T) {
	f := newFixture(t)
	f.zone.publish(f.put(shop, "mail.example.com"))
	old, err := f.of(context.Background(), shop.ID, shop.Account)
	if err != nil {
		t.Fatal(err)
	}
	f.clock.add(KeyPause)
	f.put(shop, "news.example.com")
	if err := f.check(context.Background(), old, f.now()); err != nil {
		t.Fatal(err)
	}
	f.sends(shop, "")
}

func TestTheKeyFollowsTheVaultAndIsNeverShown(t *testing.T) {
	f := newFixture(t)
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	f.zone.publish(f.put(shop, "mail.example.com"))
	f.key("k2", "2")
	f.current("k2")
	status := f.later(shop)
	if err := os.Remove(filepath.Join(f.keys, "k1")); err != nil {
		t.Fatal(err)
	}
	f.sends(shop, "mail.example.com") // sealed with k2 by the check

	g, err := f.of(context.Background(), shop.ID, shop.Account)
	if err != nil {
		t.Fatal(err)
	}
	_, plain, err := f.open(g.key)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(g.sealed.Data, plain) {
		t.Error("the key lies readable in the database")
	}
	answer, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(answer)+log.String(), "PRIVATE") || strings.Contains(log.String(), "p=") {
		t.Errorf("a key in the answer or the log: %s", log.String())
	}

	// A key that moved to another row does not open there.
	f.zone.publish(f.put(stall, "mail.example.net"))
	f.later(stall)
	if _, err := f.db.Exec(`UPDATE sender_domains SET sealed_key = $1 WHERE caller_id = $2`, g.sealed.Data, stall.ID); err != nil {
		t.Fatal(err)
	}
	f.sends(stall, "")
	f.want(f.later(stall), "unusable found found")
	f.sends(shop, "mail.example.com")
}

// A deleted Organization's domain never serves the next one of its name, also
// when the deletion is told after that one has named itself or a type, or has
// asked for the same domain.
func TestADomainGoesWithItsOrganization(t *testing.T) {
	ctx := context.Background()
	kept := func(context.Context, []string) error { return nil }
	for name, next := range map[string]func(*fixture, *product.Postgres) error{
		"told at once":        func(*fixture, *product.Postgres) error { return nil },
		"after the next name": func(_ *fixture, p *product.Postgres) error { return p.Rename(ctx, shop, "The Next Shop") },
		"after the next type": func(_ *fixture, p *product.Postgres) error {
			return p.Put(ctx, shop, "welcome", []byte(`{"defaultLanguage":"en","texts":{"en":{"subject":"Welcome","text":"Hello"}}}`))
		},
		"after the same domain": func(f *fixture, _ *product.Postgres) error {
			_, err := f.Put(ctx, shop, "mail.example.com")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			products := product.NewPostgres(f.db, f.clock)
			for _, c := range []caller.Caller{shop, stall} {
				f.zone.publish(f.put(c, c.Organization()+".example.com"))
				f.want(f.later(c), "verified found found")
			}
			f.clock.add(KeyPause)
			older := f.put(shop, "mail.example.com")
			f.zone.publish(older)
			f.want(f.later(shop), "verified found found")
			f.sends(shop, "mail.example.com")

			f.clock.add(time.Minute)
			deleted := f.clock.Now()
			f.clock.add(time.Hour)
			if err := next(f, products); err != nil {
				t.Fatal(err)
			}
			if err := products.DeleteOrganization(ctx, "acme", deleted, kept); err != nil {
				t.Fatal(err)
			}
			f.sends(shop, "")
			if _, err := f.Get(ctx, shop); !errors.Is(err, ErrNotFound) {
				t.Errorf("the domain is still there: %v", err)
			}
			var keys int
			if err := f.db.QueryRow(`SELECT count(*) FROM sender_domains WHERE domain = 'mail.example.com'`).Scan(&keys); err != nil || keys != 0 {
				t.Errorf("%d keys of the domain are kept, %v", keys, err)
			}
			f.sends(stall, "other.example.com")

			// The records of the older key are still published: they prove
			// nothing for the next registration.
			f.clock.add(KeyPause)
			newer := f.put(shop, "mail.example.com")
			if newer.Records[0].Name == older.Records[0].Name || newer.Records[0].Value == older.Records[0].Value {
				t.Error("the next registration has the older record")
			}
			f.want(f.later(shop), "pending missing found")
			f.sends(shop, "")
		})
	}
}

// What the next Organization proved itself stays when the deletion is told
// late, also below a caller that the older one left.
func TestADomainNamedAfterTheDeletionStays(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.put(shop, "old.example.com")
	f.clock.add(time.Minute)
	deleted := f.clock.Now()
	f.clock.add(time.Hour)
	f.zone.publish(f.put(shop, "mail.example.com"))
	f.want(f.later(shop), "verified found found")
	products := product.NewPostgres(f.db, f.clock)
	for range 2 {
		if err := products.DeleteOrganization(ctx, "acme", deleted, func(_ context.Context, callers []string) error {
			t.Errorf("the counters of %v are forgotten", callers)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		f.sends(shop, "mail.example.com")
	}
}

func TestADomainHoldsThePlaceOfItsCallerAndGoesWithIt(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.zone.publish(f.put(shop, "mail.example.com"))
	f.clock.add(48 * time.Hour)
	names := product.NewPostgres(f.db, f.clock)
	if err := names.Rename(ctx, of("acme", "second"), "Second"); err != nil {
		t.Fatal(err)
	}
	f.want(f.later(shop), "verified found found")
	if _, err := f.db.Exec(`DELETE FROM product_callers WHERE id = $1`, shop.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Get(ctx, shop); !errors.Is(err, ErrNotFound) {
		t.Errorf("the domain outlives its caller: %v", err)
	}
	if err := f.Remove(ctx, shop); !errors.Is(err, ErrNotFound) {
		t.Errorf("remove: %v", err)
	}
	f.sends(shop, "")
}

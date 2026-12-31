package endedsessions_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/valkey-io/valkey-go"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
)

func session(id string, issued time.Time, persons ...string) endedsessions.Session {
	return endedsessions.Session{ID: id, Persons: persons, IssuedAt: issued, Expires: issued.Add(endedsessions.Lifetime)}
}

func want(t *testing.T, what string, got, wanted error) {
	t.Helper()
	if !errors.Is(got, wanted) {
		t.Errorf("%s: %v; want %v", what, got, wanted)
	}
}

// sharedRecord proves the rules on two records over one store, the way two
// replicas of the API share it.
func sharedRecord(t *testing.T, one, other *endedsessions.Record) {
	t.Helper()
	ctx, now := context.Background(), time.Now()
	a, b := session("jti:a", now, "ada@example.com"), session("jti:b", now, "ada@example.com")
	want(t, "before the sign-out", other.Check(ctx, a), nil)
	if err := one.End(ctx, a); err != nil {
		t.Fatal(err)
	}
	want(t, "the replica that ended it", one.Check(ctx, a), endedsessions.ErrEnded)
	want(t, "the other replica", other.Check(ctx, a), endedsessions.ErrEnded)
	want(t, "another session of the person", other.Check(ctx, b), nil)

	if err := one.EndPerson(ctx, " Bob@Example.com"); err != nil {
		t.Fatal(err)
	}
	hourAgo, later := now.Add(-time.Hour), time.Now().Add(2*time.Second)
	want(t, "given before the end", other.Check(ctx, session("jti:c", hourAgo, "bob@example.com")), endedsessions.ErrEnded)
	want(t, "known by the second name", other.Check(ctx, session("jti:d", hourAgo, "sub-1", "bob@example.com")), endedsessions.ErrEnded)
	want(t, "without a time of issue", other.Check(ctx, session("jti:e", time.Time{}, "bob@example.com")), endedsessions.ErrEnded)
	want(t, "a sign-in after the end", other.Check(ctx, session("jti:f", later, "bob@example.com")), nil)
	want(t, "another person", other.Check(ctx, session("jti:g", hourAgo, "eve@example.com")), nil)
}

func TestRecordIsSharedByReplicas(t *testing.T) {
	store := endedsessionstest.NewMemory()
	sharedRecord(t, endedsessions.New(store), endedsessions.New(store))
}

func TestEntriesGoWithTheSessionsTheyEnd(t *testing.T) {
	ctx, now, store := context.Background(), time.Now(), endedsessionstest.NewMemory()
	r := endedsessions.New(store)
	short := session("jti:short", now, "ada@example.com")
	short.Expires = now.Add(time.Hour)
	expired := session("jti:old", now.Add(-24*time.Hour), "ada@example.com")
	for _, err := range []error{r.End(ctx, short), r.End(ctx, expired), r.EndPerson(ctx, "bob@example.com")} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		after time.Duration
		left  int
	}{{0, 2}, {time.Hour, 2}, {5 * time.Minute, 1}, {7 * time.Hour, 0}} {
		store.Advance(step.after)
		if got := store.Len(); got != step.left {
			t.Errorf("entries %s later = %d; want %d", step.after, got, step.left)
		}
	}
}

func TestStoreDownIsNeverAnAnswer(t *testing.T) {
	ctx, store := context.Background(), endedsessionstest.NewMemory()
	r := endedsessions.New(store)
	s := session("jti:a", time.Now(), "ada@example.com")
	store.SetDown(true)
	want(t, "check", r.Check(ctx, s), endedsessions.ErrUnavailable)
	want(t, "end", r.End(ctx, s), endedsessions.ErrUnavailable)
	want(t, "end person", r.EndPerson(ctx, "ada@example.com"), endedsessions.ErrUnavailable)
	store.SetDown(false)
	want(t, "check after the store is back", r.Check(ctx, s), nil)
}

func TestNamelessIsRefused(t *testing.T) {
	ctx, r := context.Background(), endedsessions.New(endedsessionstest.NewMemory())
	want(t, "a session without an id", r.Check(ctx, session("", time.Now())), endedsessions.ErrEnded)
	if r.End(ctx, session("", time.Now())) == nil || r.EndPerson(ctx, " ") == nil {
		t.Error("a session without an id, or no person, was reported ended")
	}
}

func TestFromEnvironment(t *testing.T) {
	ctx, log := context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil))
	s := session("jti:a", time.Now(), "ada@example.com")

	t.Setenv(endedsessions.DirectoryEnv, "")
	t.Setenv(endedsessions.AddressEnv, "")
	t.Setenv("SOVEREIGN_FQDN", "")
	if r := endedsessions.FromEnvironment(log); r != nil || r.Check(ctx, s) != nil || r.End(ctx, s) != nil || r.EndPerson(ctx, "ada") != nil {
		t.Error("an installation without a store: want no record, which refuses nothing")
	}

	t.Setenv("SOVEREIGN_FQDN", "sovereign.example")
	want(t, "a Sovereign without the address", endedsessions.FromEnvironment(log).Check(ctx, s), endedsessions.ErrUnavailable)

	// A port that nobody listens on: refused fast, no start-up failure.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	t.Setenv(endedsessions.AddressEnv, addr)
	begin := time.Now()
	r := endedsessions.FromEnvironment(log)
	want(t, "store unreachable", r.Check(ctx, s), endedsessions.ErrUnavailable)
	want(t, "sign-out, store unreachable", r.End(ctx, s), endedsessions.ErrUnavailable)
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("an unreachable store held the requests for %s", took)
	}
}

// TestRecordInValkey runs the same rules on a real server
// (REDIS_ADDR, `with-valkey go test`).
func TestRecordInValkey(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("no Valkey: REDIS_ADDR is not set")
	}
	t.Setenv(endedsessions.AddressEnv, addr)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{addr}, ForceSingleClient: true, DisableCache: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	// A server that an earlier run used still holds that run's entries.
	if left, err := c.Do(ctx, c.B().Keys().Pattern("catalyst:ended-session:*").Build()).AsStrSlice(); err != nil {
		t.Fatal(err)
	} else if len(left) > 0 {
		if err := c.Do(ctx, c.B().Del().Key(left...).Build()).Error(); err != nil {
			t.Fatal(err)
		}
	}

	one, other := endedsessions.FromEnvironment(log), endedsessions.FromEnvironment(log)
	sharedRecord(t, one, other)

	keys, err := c.Do(ctx, c.B().Keys().Pattern("catalyst:ended-session:*").Build()).AsStrSlice()
	if err != nil || len(keys) != 2 {
		t.Fatalf("keys = %q, %v; want one session and one person", keys, err)
	}
	for _, key := range keys {
		ttl, err := c.Do(ctx, c.B().Pttl().Key(key).Build()).AsInt64()
		if left := time.Duration(ttl) * time.Millisecond; err != nil || left <= 0 || left > endedsessions.Lifetime+3*time.Minute {
			t.Errorf("time to live of %s = %s, %v; want at most the life of a session", key, left, err)
		}
	}

	// The server drops the entry by itself.
	brief := session("jti:brief", time.Now(), "grace@example.com")
	if err := c.Do(ctx, c.B().Set().Key("probe").Value("1").Px(50*time.Millisecond).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	if n, err := c.Do(ctx, c.B().Exists().Key("probe").Build()).AsInt64(); err != nil || n != 0 {
		t.Errorf("an entry past its time still exists: %d, %v", n, err)
	}
	want(t, "a session nobody ended", one.Check(ctx, brief), nil)
}

// TestForServicesReadsThePasswordOfTheMountedFile: a service that gets the
// store's password as a file reaches the record with it, and is refused while
// the file does not hold it (REDIS_ADDR, `with-valkey go test`).
func TestForServicesReadsThePasswordOfTheMountedFile(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("no Valkey: REDIS_ADDR is not set")
	}
	c, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{addr}, ForceSingleClient: true, DisableCache: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, log := context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := c.Do(ctx, c.B().Arbitrary("ACL", "SETUSER", "svc", "reset", "on", ">of-the-file", "~*", "+@all").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "password")
	t.Setenv(endedsessions.ServiceAddressEnv, addr)
	t.Setenv("VALKEY_USERNAME", "svc")
	t.Setenv("VALKEY_PASSWORD", "not-this-one")
	t.Setenv("VALKEY_PASSWORD_FILE", file)
	s := session("jti:file", time.Now(), "ada@example.com")

	want(t, "no file", endedsessions.ForServices(log).Check(ctx, s), endedsessions.ErrUnavailable)
	for content, wanted := range map[string]error{"another\n": endedsessions.ErrUnavailable, "of-the-file\n": nil} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		want(t, "the file holds "+content, endedsessions.ForServices(log).Check(ctx, s), wanted)
	}
}

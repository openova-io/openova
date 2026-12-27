package caller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/migrations"
)

// registry is the Postgres registry in a schema of its own.
func registry(t *testing.T, c *fixed) *Postgres {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is not set: run under with-postgres")
	}
	address, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("DATABASE_URL is not a URL")
	}
	schema := "caller_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	root := open(t, dsn)
	exec(t, root, "CREATE SCHEMA "+schema)
	t.Cleanup(func() { exec(t, root, "DROP SCHEMA "+schema+" CASCADE") })
	q := address.Query()
	q.Set("search_path", schema)
	address.RawQuery = q.Encode()
	db := open(t, address.String())
	names, err := fs.Glob(migrations.Files, "*.sql")
	if err != nil || len(names) == 0 {
		t.Fatalf("no migrations: %v", err)
	}
	for _, name := range names {
		text, err := migrations.Files.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		exec(t, db, string(text))
	}
	return NewPostgres(db, c)
}

func open(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func exec(t *testing.T, db *sql.DB, text string) {
	t.Helper()
	if _, err := db.Exec(text); err != nil {
		t.Fatal(err)
	}
}

func put(t *testing.T, p *Postgres, id string, r Registration) {
	t.Helper()
	if err := p.Put(context.Background(), id, r); err != nil {
		t.Fatalf("Put %s: %v", id, err)
	}
}

func accepted(t *testing.T, a Authenticator, c *fixed, s signer, id string) bool {
	t.Helper()
	_, err := a.Authenticate(context.Background(), s.sign(t, claims(c, id)))
	if err != nil && !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("Authenticate: %v", err)
	}
	return err == nil
}

func TestDeleteTakesEffectAtTheNextCall(t *testing.T) {
	c := start()
	p := registry(t, c)
	tokens := NewTokens(config(), &cluster{users: map[string]string{inside("admin"): admin}}, p, c)
	mux := http.NewServeMux()
	Routes(mux, tokens, p)
	s := ecSigner(t, "one", "k")
	body, err := json.Marshal(registered(s))
	if err != nil {
		t.Fatal(err)
	}
	if w := send(mux, "PUT", "/v1/callers/child", inside("admin"), string(body)); w.Code != http.StatusNoContent {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	if !accepted(t, tokens, c, s, "child") {
		t.Fatal("a registered child was refused")
	}
	if w := send(mux, "DELETE", "/v1/callers/child", inside("admin"), ""); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE: %d %s", w.Code, w.Body)
	}
	if accepted(t, tokens, c, s, "child") {
		t.Error("a removed child was served")
	}
	if w := send(mux, "DELETE", "/v1/callers/child", inside("admin"), ""); w.Code != http.StatusNotFound {
		t.Errorf("second DELETE: %d, want 404", w.Code)
	}
	var keys int
	if err := p.db.QueryRow(`SELECT count(*) FROM caller_keys`).Scan(&keys); err != nil || keys != 0 {
		t.Errorf("%d keys left (%v)", keys, err)
	}
}

func TestSuspended(t *testing.T) {
	c := start()
	p := registry(t, c)
	tokens := NewTokens(config(), &cluster{users: map[string]string{inside("admin"): admin}}, p, c)
	s := ecSigner(t, "one", "k")
	put(t, p, "child", registered(s))
	if !accepted(t, tokens, c, s, "child") {
		t.Fatal("a registered child was refused")
	}
	r := registered(s)
	yes, no := true, false
	r.Suspended = &yes
	put(t, p, "child", r)
	wantErr(t, tokens, s.sign(t, claims(c, "child")), ErrSuspended)
	// Who cannot prove to be the child does not learn its state.
	wantErr(t, tokens, ecSigner(t, "one", "k").sign(t, claims(c, "child")), ErrUnauthenticated)
	// The console registers every Sovereign again without a word on its state.
	mux := http.NewServeMux()
	Routes(mux, tokens, p)
	again, err := json.Marshal(map[string]any{"displayName": "Example", "subject": subject, "keys": []Key{s.key}})
	if err != nil {
		t.Fatal(err)
	}
	if w := send(mux, "PUT", "/v1/callers/child", inside("admin"), string(again)); w.Code != http.StatusNoContent {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	wantErr(t, tokens, s.sign(t, claims(c, "child")), ErrSuspended)
	r.Suspended = &no
	put(t, p, "child", r)
	if !accepted(t, tokens, c, s, "child") {
		t.Error("still refused after the suspension ended")
	}
}

func TestRotationOverlaps(t *testing.T) {
	c := start()
	p := registry(t, c)
	tokens := NewTokens(config(), &cluster{}, p, c)
	mux := http.NewServeMux()
	Routes(mux, tokens, p)
	old, next, second := ecSigner(t, "one", "old"), ecSigner(t, "one", "next"), rsaSigner(t, "two", "second")
	put(t, p, "child", registered(old, second))

	body, err := json.Marshal(map[string][]Key{"keys": {next.key}})
	if err != nil {
		t.Fatal(err)
	}
	if w := send(mux, "PUT", "/v1/caller/keys", old.sign(t, claims(c, "child")), string(body)); w.Code != http.StatusNoContent {
		t.Fatalf("PUT keys: %d %s", w.Code, w.Body)
	}
	c.now = c.now.Add(59 * time.Minute)
	if !accepted(t, tokens, c, old, "child") || !accepted(t, tokens, c, next, "child") {
		t.Error("old and new key must both be valid during the overlap")
	}
	// A second call with the same set, as after a lost answer, moves no end.
	if err := p.RotateKeys(context.Background(), "child", []Key{next.key}); err != nil {
		t.Fatal(err)
	}
	c.now = c.now.Add(time.Minute)
	if accepted(t, tokens, c, old, "child") {
		t.Error("the old key is valid after one hour")
	}
	if !accepted(t, tokens, c, next, "child") {
		t.Error("the new key is refused")
	}
	if !accepted(t, tokens, c, second, "child") {
		t.Error("the rotation of one cluster touched the key of the other")
	}
	if err := p.RotateKeys(context.Background(), "nobody", []Key{ecSigner(t, "one", "k").key}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown caller: %v, want ErrNotFound", err)
	}
}

// Who holds a replaced key cannot make it permanent within the overlap.
func TestReplacedKeyIsNotTakenBack(t *testing.T) {
	c := start()
	p := registry(t, c)
	tokens := NewTokens(config(), &cluster{}, p, c)
	mux := http.NewServeMux()
	Routes(mux, tokens, p)
	old, next := ecSigner(t, "one", "old"), ecSigner(t, "one", "next")
	put(t, p, "child", registered(old))
	if err := p.RotateKeys(context.Background(), "child", []Key{next.key}); err != nil {
		t.Fatal(err)
	}
	c.now = c.now.Add(30 * time.Minute)
	body, err := json.Marshal(map[string][]Key{"keys": {old.key}})
	if err != nil {
		t.Fatal(err)
	}
	if w := send(mux, "PUT", "/v1/caller/keys", old.sign(t, claims(c, "child")), string(body)); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("PUT of a replaced key: %d %s", w.Code, w.Body)
	}
	c.now = c.now.Add(2 * time.Hour)
	if accepted(t, tokens, c, old, "child") {
		t.Error("the replaced key is valid after its overlap")
	}
	if !accepted(t, tokens, c, next, "child") {
		t.Error("the replaced key pushed the new one out")
	}
}

func TestPutDropsOldKeys(t *testing.T) {
	c := start()
	p := registry(t, c)
	tokens := NewTokens(config(), &cluster{}, p, c)
	old, retired, next := ecSigner(t, "one", "old"), ecSigner(t, "one", "retired"), ecSigner(t, "one", "next")
	put(t, p, "child", registered(retired))
	if err := p.RotateKeys(context.Background(), "child", []Key{old.key}); err != nil {
		t.Fatal(err)
	}
	put(t, p, "child", registered(next))
	if accepted(t, tokens, c, old, "child") || accepted(t, tokens, c, retired, "child") {
		t.Error("a key that the PUT does not name is still valid")
	}
	if !accepted(t, tokens, c, next, "child") {
		t.Error("the new key is refused")
	}
}

func TestKeyTaken(t *testing.T) {
	ctx, c := context.Background(), start()
	p := registry(t, c)
	tokens := NewTokens(config(), &cluster{}, p, c)
	a, b := ecSigner(t, "one", "a"), ecSigner(t, "one", "b")
	put(t, p, "child-a", registered(a))
	put(t, p, "child-b", registered(b))

	// The same key under another name is still the same key.
	renamed := a.key
	renamed.JWK = json.RawMessage(strings.Replace(string(a.key.JWK), `"kid":"a"`, `"kid":"z"`, 1))
	if err := p.Put(ctx, "child-b", Registration{DisplayName: "Example", Subject: subject, Keys: []Key{renamed}}); !errors.Is(err, ErrKeyTaken) {
		t.Errorf("Put: %v, want ErrKeyTaken", err)
	}
	if err := p.RotateKeys(ctx, "child-b", []Key{renamed}); !errors.Is(err, ErrKeyTaken) {
		t.Errorf("RotateKeys: %v, want ErrKeyTaken", err)
	}
	if !accepted(t, tokens, c, a, "child-a") || !accepted(t, tokens, c, b, "child-b") {
		t.Error("a refused call changed the registered keys")
	}
	if _, err := p.Get(ctx, "nobody"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get: %v, want ErrNotFound", err)
	}
}

func TestInvalidRegistration(t *testing.T) {
	p := NewPostgres(nil, start()) // refused before the database is asked
	k := ecSigner(t, "one", "k").key
	good := Registration{DisplayName: "Example", Subject: subject, Keys: []Key{k}}
	for name, change := range map[string]func(*Registration) string{
		"id with a slash":   func(*Registration) string { return "organization/acme" },
		"no name":           func(r *Registration) string { r.DisplayName = " "; return "child" },
		"line break":        func(r *Registration) string { r.DisplayName = "a\r\nBcc: b"; return "child" },
		"no subject":        func(r *Registration) string { r.Subject = ""; return "child" },
		"subject, a person": func(r *Registration) string { r.Subject = "owner@example.org"; return "child" },
		"no keys":           func(r *Registration) string { r.Keys = nil; return "child" },
		"one key twice":     func(r *Registration) string { r.Keys = []Key{k, k}; return "child" },
		"no cluster":        func(r *Registration) string { r.Keys = []Key{{JWK: k.JWK}}; return "child" },
	} {
		r := good
		if err := p.Put(context.Background(), change(&r), r); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
}

package endedsessions_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
)

// A record in a directory outlives the process that wrote it.
func TestRecordInADirectory(t *testing.T) {
	dir := t.TempDir()
	sharedRecord(t, endedsessions.New(endedsessions.Directory(dir)), endedsessions.New(endedsessions.Directory(dir)))
}

func TestDirectoryDropsExpiredEntries(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	store := endedsessions.Directory(dir)
	if err := store.Write(ctx, "short", "1", time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if got, err := store.Read(ctx, "short"); err != nil || got[0] != "" {
		t.Errorf("an expired entry: got %q, %v, want none", got, err)
	}
	if err := store.Write(ctx, "long", "2", time.Hour); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Errorf("after the next write: %d files (%v), want the unexpired entry alone", len(files), err)
	}
}

func TestDirectoryThatCannotBeReadIsNeverAnAnswer(t *testing.T) {
	ctx, s := context.Background(), session("jti:a", time.Now(), "ada@example.com")

	missing := endedsessions.New(endedsessions.Directory(filepath.Join(t.TempDir(), "absent", "deeper")))
	want(t, "no directory", missing.Check(ctx, s), endedsessions.ErrUnavailable)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	want(t, "sign-out, no directory", endedsessions.New(endedsessions.Directory(file)).End(ctx, s), endedsessions.ErrUnavailable)

	dir := t.TempDir()
	r := endedsessions.New(endedsessions.Directory(dir))
	want(t, "sign-out", r.End(ctx, s), nil)
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("%d entries (%v), want 1", len(files), err)
	}
	if err := os.WriteFile(filepath.Join(dir, files[0].Name()), []byte("garbled"), 0o600); err != nil {
		t.Fatal(err)
	}
	want(t, "a garbled entry", r.Check(ctx, s), endedsessions.ErrUnavailable)
}

func TestFromEnvironmentTakesTheDirectory(t *testing.T) {
	ctx, log := context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil))
	s := session("jti:a", time.Now(), "ada@example.com")
	t.Setenv(endedsessions.AddressEnv, "")
	t.Setenv("SOVEREIGN_FQDN", "")
	t.Setenv(endedsessions.DirectoryEnv, filepath.Join(t.TempDir(), "ended-sessions"))
	want(t, "sign-out", endedsessions.FromEnvironment(log).End(ctx, s), nil)
	want(t, "after a restart", endedsessions.FromEnvironment(log).Check(ctx, s), endedsessions.ErrEnded)
}

// A service of the Organizations without the address refuses everybody.
func TestForServicesWithoutAnAddress(t *testing.T) {
	t.Setenv(endedsessions.ServiceAddressEnv, "")
	r := endedsessions.ForServices(slog.New(slog.NewTextHandler(io.Discard, nil)))
	want(t, "no address", r.Check(context.Background(), session("jti:a", time.Now(), "ada@example.com")), endedsessions.ErrUnavailable)
}

func TestOfToken(t *testing.T) {
	claims := func(more map[string]any) map[string]any {
		c := map[string]any{"sub": "u-1", "email": "ada@example.com", "typ": "session", "iat": float64(100), "exp": float64(200)}
		for k, v := range more {
			c[k] = v
		}
		return c
	}
	for _, tc := range []struct {
		name    string
		claims  map[string]any
		id      string
		persons int
	}{
		{"every token of a sign-in has its name", claims(map[string]any{"sid": "s-1", "jti": "j-1"}), "sid:s-1", 2},
		{"a token with its own id", claims(map[string]any{"jti": "j-1"}), "jti:j-1", 2},
		{"a token without an id", claims(nil), "token:3c469e9d6c5875d37a43f353d4f88e61fcf812c66eee3457465a40b0da4153e0", 2},
		{"a personal access token is no sign-in", claims(map[string]any{"typ": "pat", "jti": "j-1"}), "jti:j-1", 0},
	} {
		s := endedsessions.OfToken("token", tc.claims)
		if s.ID != tc.id || len(s.Persons) != tc.persons || s.IssuedAt.Unix() != 100 || s.Expires.Unix() != 200 {
			t.Errorf("%s: got %+v", tc.name, s)
		}
	}
}

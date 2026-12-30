package notifycallers

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// ownServiceStub gives the registrar a notification service that takes every
// registration.
func ownServiceStub(t *testing.T) {
	t.Helper()
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(service.Close)
	env := map[string]string{EnvURL: service.URL, EnvTokenFile: filepath.Join(t.TempDir(), "token")}
	if err := os.WriteFile(env[EnvTokenFile], []byte("caller"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := OwnService
	OwnService = func() *Client { return FromEnv(func(name string) string { return env[name] }) }
	t.Cleanup(func() { OwnService = prev })
}

// TestCompareDelay: the pauses grow to about an hour and never end.
func TestCompareDelay(t *testing.T) {
	prev := RetryDelay
	RetryDelay = func(int) time.Duration { return 2 * time.Minute }
	t.Cleanup(func() { RetryDelay = prev })
	for try, want := range map[int]time.Duration{
		0:                 2 * time.Minute,
		registerTries - 2: 2 * time.Minute,
		registerTries - 1: 4 * time.Minute,
		registerTries:     8 * time.Minute,
		registerTries + 3: 64 * time.Minute,
		1_000_000:         64 * time.Minute,
	} {
		if got := compareDelay(try); got != want {
			t.Errorf("pause after try %d: %s, want %s", try, got, want)
		}
	}
}

// TestANewLoginEndsTheLongPause: a region that sends its kubeconfig while the
// registrar pauses is registered at once, not after the pause.
func TestANewLoginEndsTheLongPause(t *testing.T) {
	ownServiceStub(t)
	prevDelay := RetryDelay
	paused := make(chan struct{}, 1)
	RetryDelay = func(int) time.Duration { paused <- struct{}{}; return time.Hour }
	t.Cleanup(func() { RetryDelay = prevDelay })

	r := Registrar{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Keys: func(_ context.Context, path string) ([]byte, error) {
		if path == "silent" {
			return nil, errors.New("no answer")
		}
		return []byte(`{"keys":[{"kid":"a"}]}`), nil
	}}
	child := func(path string) Child {
		return Child{ID: "wake", Gone: func() bool { return false },
			Kubeconfigs: func() map[string]string { return map[string]string{PrimaryCluster: path} }}
	}
	r.Register(child("silent"))
	<-paused
	r.Register(child("answers"))
	for deadline := time.Now().Add(20 * time.Second); !Idle(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the new login waits for the pause to end")
		}
	}
}

// TestPutNamesTheMissingRegions: a region counts as there under each name it
// may report in with.
func TestPutNamesTheMissingRegions(t *testing.T) {
	ownServiceStub(t)
	r := Registrar{Keys: func(context.Context, string) ([]byte, error) { return []byte(`{"keys":[{"kid":"a"}]}`), nil }}
	regions := []provisioner.RegionSpec{{CloudRegion: "region-a"}, {Code: "b", CloudRegion: "region-b"}, {CloudRegion: "region-c"}}
	for _, tc := range []struct{ stored, missing []string }{
		{[]string{"primary"}, []string{"b-1", "region-c-2"}},
		{[]string{"primary", "region-b-1"}, []string{"region-c-2"}},
		{[]string{"b-1", "region-c-2"}, []string{"primary"}},
		{[]string{"primary", "b-1", "region-c-2"}, []string{}},
	} {
		paths := map[string]string{}
		for _, cluster := range tc.stored {
			paths[cluster] = cluster + ".yaml"
		}
		state, err := r.Put(context.Background(), Child{ID: "names", Regions: regions,
			Gone: func() bool { return false }, Kubeconfigs: func() map[string]string { return paths }})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(state.Missing, tc.missing) {
			t.Errorf("stored %v: missing %v, want %v", tc.stored, state.Missing, tc.missing)
		}
	}
}

// main_test.go — coverage for the bake-time owner UserAccess seed
// (TBD-A34 / issue #1891) that setK8sCache starts. The seed converges
// D21 (the owner's grant) at catalyst-api boot WITHOUT requiring an
// operator PIN-login + /auth/handover, by committing the grant's file
// through the access routes' dependencies (CTL-210).
//
// runBakeTimeOwnerSeed is exercised directly here — the call in
// setK8sCache is just `go runBakeTimeOwnerSeed(...)`, so a synchronous
// unit test against the function covers the same code path without the
// goroutine-scheduling surface.
package main

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	clientgofeatures "k8s.io/client-go/features"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// TestDisableWatchListClient_TurnsGateOff is the #4071 regression guard.
// client-go v0.36 ships WatchListClient default-ON (Beta from v1.35); on the
// Sovereign chroot's k3s apiserver the streaming watch-list path that gate
// selects 404s freshly-served CRDs (apps.openova.io/applications et al) and
// the reflector never falls back to the working LIST+WATCH. disableWatchListClient
// must flip the effective gate OFF so reflectors use classic LIST+WATCH.
func TestDisableWatchListClient_TurnsGateOff(t *testing.T) {
	// Sanity: default is ON for the client-go version we build against — if a
	// future bump flips the default OFF, this test's premise is moot (and the
	// production call becomes a harmless no-op), so just skip rather than fail.
	if !clientgofeatures.FeatureGates().Enabled(clientgofeatures.WatchListClient) {
		t.Skip("WatchListClient already disabled by default in this client-go version; #4071 call is a no-op")
	}
	disableWatchListClient(silentLogger())
	if clientgofeatures.FeatureGates().Enabled(clientgofeatures.WatchListClient) {
		t.Fatalf("WatchListClient still enabled after disableWatchListClient — reflectors will take the broken streaming watch-list path (#4071)")
	}
}

// bakeTimeSeedDeps gives the access routes' dependencies over a fake Git
// and a cache that shows nothing: a commit is not applied within the sync
// wait, which the seed takes as done (the routes would answer 202).
func bakeTimeSeedDeps(t *testing.T) (func(context.Context) (intent.Deps, error), *fake.Writer) {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	d := intent.Deps{Git: w, Cache: emptyCache{}, ClusterID: "c1", FQDN: "omantel.omani.works", SyncWait: 10 * time.Millisecond}
	return func(context.Context) (intent.Deps, error) { return d, nil }, w
}

// ownerSeedPath is the file of the owner's grant of the tests.
const ownerSeedPath = "clusters/omantel.omani.works/intent/access/useraccess-owner-emrah-baysal-at-openova-io.yaml"

// captureLogger returns a slog.Logger that writes JSON lines into the
// returned buffer. Tests assert on the buffer's content to confirm the
// goroutine logged the expected skip / converged / error message.
func captureLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	l := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return l, &buf
}

// TestRunBakeTimeOwnerSeed_SeedsWhenChrootEnvsSet proves the canonical
// happy path: chroot mode (SOVEREIGN_FQDN set) + OPERATOR_EMAIL set +
// the access dependencies present → the owner's grant is committed as
// its file within the first attempt.
func TestRunBakeTimeOwnerSeed_SeedsWhenChrootEnvsSet(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "omantel.omani.works")
	t.Setenv("OPERATOR_EMAIL", "emrah.baysal@openova.io")

	deps, w := bakeTimeSeedDeps(t)
	log, buf := captureLogger()

	runBakeTimeOwnerSeed(context.Background(), log, deps)

	// The grant's shape is covered in the handler tests; this test only
	// proves the boot wiring commits it.
	commits := w.Commits()
	if len(commits) != 1 || len(commits[0].Paths) != 1 || commits[0].Paths[0] != ownerSeedPath {
		t.Fatalf("commits = %+v; want one of %s", commits, ownerSeedPath)
	}
	// Log should carry the converged Info line so an operator can
	// confirm bake-time seeding fired without reading Git.
	if !strings.Contains(buf.String(), "owner auto-seeded at bake-time") {
		t.Errorf("expected converged Info log; got %s", buf.String())
	}
}

// TestRunBakeTimeOwnerSeed_SkipsWithoutDependencies proves the path
// without an informer cache (CI / smoke / local dev) is a clean no-op.
func TestRunBakeTimeOwnerSeed_SkipsWithoutDependencies(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "omantel.omani.works")
	t.Setenv("OPERATOR_EMAIL", "emrah.baysal@openova.io")

	log, buf := captureLogger()
	runBakeTimeOwnerSeed(context.Background(), log, nil)

	if !strings.Contains(buf.String(), "no informer cache") {
		t.Errorf("expected no-informer-cache skip log; got %s", buf.String())
	}
}

// TestRunBakeTimeOwnerSeed_SkipsOnMotherMode proves the contabo
// (Catalyst-Zero) catalyst-api boot path — SOVEREIGN_FQDN unset —
// surfaces a structured skip and does NOT attempt the seed.
func TestRunBakeTimeOwnerSeed_SkipsOnMotherMode(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	t.Setenv("OPERATOR_EMAIL", "emrah.baysal@openova.io")

	deps, w := bakeTimeSeedDeps(t)
	log, buf := captureLogger()
	runBakeTimeOwnerSeed(context.Background(), log, deps)

	if n := len(w.Commits()); n != 0 {
		t.Fatalf("expected no commit in mother mode; got %d", n)
	}
	if !strings.Contains(buf.String(), "SOVEREIGN_FQDN unset") {
		t.Errorf("expected mother-mode skip log; got %s", buf.String())
	}
}

// TestRunBakeTimeOwnerSeed_SkipsOnEmptyOperatorEmail proves the
// chroot-but-orgEmail-not-yet-stamped path is a clean no-op (the
// orchestrator overlay writer can stamp orgEmail later — the next
// Pod restart picks it up).
func TestRunBakeTimeOwnerSeed_SkipsOnEmptyOperatorEmail(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "omantel.omani.works")
	t.Setenv("OPERATOR_EMAIL", "")

	deps, w := bakeTimeSeedDeps(t)
	log, buf := captureLogger()
	runBakeTimeOwnerSeed(context.Background(), log, deps)

	if n := len(w.Commits()); n != 0 {
		t.Fatalf("expected no commit when OPERATOR_EMAIL empty; got %d", n)
	}
	if !strings.Contains(buf.String(), "OPERATOR_EMAIL unset") {
		t.Errorf("expected OPERATOR_EMAIL-unset skip log; got %s", buf.String())
	}
}

// TestRunBakeTimeOwnerSeed_IdempotentReRun proves a second invocation
// (simulating Pod restart) returns cleanly without error or a second
// commit. Covers the production case where catalyst-api rolls and the
// goroutine fires a second time over an already-seeded chroot.
func TestRunBakeTimeOwnerSeed_IdempotentReRun(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "omantel.omani.works")
	t.Setenv("OPERATOR_EMAIL", "emrah.baysal@openova.io")

	deps, w := bakeTimeSeedDeps(t)
	logA, _ := captureLogger()
	runBakeTimeOwnerSeed(context.Background(), logA, deps)

	// Second run — must be a no-op (the grant's file exists).
	logB, bufB := captureLogger()
	runBakeTimeOwnerSeed(context.Background(), logB, deps)

	if n := len(w.Commits()); n != 1 {
		t.Fatalf("expected exactly 1 commit after an idempotent re-run; got %d", n)
	}
	// Second run still logs the Info converged line (because
	// EnsureOwnerUserAccess folds an existing grant to nil and returns
	// success — the second goroutine reports it auto-seeded too).
	if !strings.Contains(bufB.String(), "owner auto-seeded at bake-time") {
		t.Errorf("expected converged log on second run; got %s", bufB.String())
	}
}

// lateGit gives deps an error until ready has passed since the call: a Git
// service, or its token, that comes up after this process.
func lateGit(deps func(context.Context) (intent.Deps, error), ready time.Duration) func(context.Context) (intent.Deps, error) {
	start := time.Now()
	return func(ctx context.Context) (intent.Deps, error) {
		if time.Since(start) < ready {
			return intent.Deps{}, errors.New("the Git service is not ready")
		}
		return deps(ctx)
	}
}

// TestRunBakeTimeOwnerSeed_SeedsWhenGitIsLate proves the owner's grant is
// committed however late the Git service answers (SOV-658), exactly once, and
// soon after it does: the wait between two tries has a ceiling.
func TestRunBakeTimeOwnerSeed_SeedsWhenGitIsLate(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "omantel.omani.works")
	t.Setenv("OPERATOR_EMAIL", "emrah.baysal@openova.io")

	for _, ready := range []time.Duration{3 * time.Minute, 20 * time.Minute, 6 * time.Hour} {
		synctest.Test(t, func(t *testing.T) {
			deps, w := bakeTimeSeedDeps(t)
			log, buf := captureLogger()
			start := time.Now()

			runBakeTimeOwnerSeed(t.Context(), log, lateGit(deps, ready))

			commits := w.Commits()
			if len(commits) != 1 || len(commits[0].Paths) != 1 || commits[0].Paths[0] != ownerSeedPath {
				t.Fatalf("Git ready after %s: commits = %+v; want one of %s; log: %s", ready, commits, ownerSeedPath, buf.String())
			}
			// The ceiling, its jitter and the commit itself.
			if late := time.Since(start) - ready; late > settingRetryMax+settingRetryMax/5+time.Second {
				t.Errorf("Git ready after %s: the grant came %s later; want at most one capped wait", ready, late)
			}
		})
	}
}

// TestRunBakeTimeOwnerSeed_StopsWithTheServer proves the retry ends with the
// context it was given, without waiting for its next try and without a commit.
func TestRunBakeTimeOwnerSeed_StopsWithTheServer(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "omantel.omani.works")
	t.Setenv("OPERATOR_EMAIL", "emrah.baysal@openova.io")

	synctest.Test(t, func(t *testing.T) {
		deps, w := bakeTimeSeedDeps(t)
		log, buf := captureLogger()
		const stopAfter = 30 * time.Minute
		ctx, cancel := context.WithTimeout(t.Context(), stopAfter)
		defer cancel()
		start := time.Now()

		runBakeTimeOwnerSeed(ctx, log, lateGit(deps, 24*time.Hour))

		if ran := time.Since(start); ran != stopAfter {
			t.Errorf("the seed ended after %s; want %s, the end of its context", ran, stopAfter)
		}
		if n := len(w.Commits()); n != 0 {
			t.Errorf("%d commits; want none", n)
		}
		if !strings.Contains(buf.String(), "stopped with the server") {
			t.Errorf("expected the stop in the log; got %s", buf.String())
		}
	})
}

// testServer is a server for setK8sCache that shuts down when the test ends.
func testServer(t *testing.T) *http.Server {
	t.Helper()
	srv := &http.Server{ReadHeaderTimeout: time.Second}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	return srv
}

// TestMainStopsTheOwnerSeedWithTheServer holds the call sites the tests above
// cannot see: main hands setK8sCache the server it runs, and setK8sCache gives
// the seed a context that ends when that server shuts down.
func TestMainStopsTheOwnerSeedWithTheServer(t *testing.T) {
	for _, c := range []struct{ file, fn, call, arg string }{
		{"network_registry_wire.go", "setK8sCache", "runBakeTimeOwnerSeed", "serverCtx"},
		{"network_registry_wire.go", "setK8sCache", "RegisterOnShutdown", "stop"},
		{"main.go", "main", "setK8sCache", "srv"},
	} {
		file, err := parser.ParseFile(token.NewFileSet(), c.file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != c.fn {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				name := ""
				switch f := call.Fun.(type) {
				case *ast.Ident:
					name = f.Name
				case *ast.SelectorExpr:
					name = f.Sel.Name
				}
				arg, ok := call.Args[0].(*ast.Ident)
				found = found || (name == c.call && ok && arg.Name == c.arg)
				return true
			})
		}
		if !found {
			t.Errorf("%s: %s does not call %s with %s: the owner's seed would outlive the server", c.file, c.fn, c.call, c.arg)
		}
	}
}

// silentLogger is a convenience for tests that don't care about log
// output (e.g. the import-only ensure-the-helpers-compile sanity).
//
//lint:ignore U1000 helper kept for future tests that should suppress log noise
func silentLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestDecidePubkeyPublish locks the #4450 write guard: on a Sovereign the
// runtime signer's local pubkey must NEVER overwrite a pre-existing,
// DIFFERENT key in catalyst-handover-jwt-public (the mothership-injected
// inbound-handover verification key). On the mothership (SOVEREIGN_FQDN
// empty) the original #4114 self-heal still applies.
func TestDecidePubkeyPublish(t *testing.T) {
	const (
		localJWK = `{"kty":"RSA","alg":"RS256","n":"wjDc-local","e":"AQAB"}`
		mothJWK  = `{"kty":"RSA","alg":"RS256","n":"u8Ca-mothership","e":"AQAB"}`
	)
	cases := []struct {
		name        string
		pubJWK      string
		current     []byte // nil ⇒ Secret key absent
		isSovereign bool
		want        pubkeyPublishDecision
	}{
		{
			// THE #4450 REGRESSION GUARD: Sovereign, Secret already holds the
			// mothership key, runtime signer is the self-gen local key. Must
			// PRESERVE the injected key, not overwrite.
			name:        "sovereign preserves injected mothership key",
			pubJWK:      localJWK,
			current:     []byte(mothJWK),
			isSovereign: true,
			want:        pubkeyPublishPreserveInjected,
		},
		{
			// Sovereign, Secret empty/absent (no injected key to clobber) —
			// safe to publish so off-pod consumers have something.
			name:        "sovereign with empty secret writes",
			pubJWK:      localJWK,
			current:     nil,
			isSovereign: true,
			want:        pubkeyPublishWrite,
		},
		{
			// Sovereign, Secret already carries our exact JWK — no-op (avoids
			// Reloader bounce). Should win over the preserve branch.
			name:        "sovereign already current is no-op",
			pubJWK:      mothJWK,
			current:     []byte(mothJWK),
			isSovereign: true,
			want:        pubkeyPublishAlreadyCurrent,
		},
		{
			// Mothership / Catalyst-Zero: the Secret IS the local signer's
			// mirror, so a stale differing value must be overwritten (#4114).
			name:        "mothership overwrites stale mirror",
			pubJWK:      localJWK,
			current:     []byte(`{"kty":"RSA","n":"stale-self","e":"AQAB"}`),
			isSovereign: false,
			want:        pubkeyPublishWrite,
		},
		{
			name:        "mothership already current is no-op",
			pubJWK:      localJWK,
			current:     []byte(localJWK),
			isSovereign: false,
			want:        pubkeyPublishAlreadyCurrent,
		},
		{
			name:        "mothership empty secret writes",
			pubJWK:      localJWK,
			current:     nil,
			isSovereign: false,
			want:        pubkeyPublishWrite,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decidePubkeyPublish([]byte(tc.pubJWK), tc.current, tc.isSovereign)
			if got != tc.want {
				t.Errorf("decidePubkeyPublish(isSovereign=%v, current=%q) = %d, want %d",
					tc.isSovereign, string(tc.current), got, tc.want)
			}
		})
	}
}

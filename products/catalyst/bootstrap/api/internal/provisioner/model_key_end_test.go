package provisioner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// AIP-623: EndModelKey asks for a revoke whether or not the gateway is
// published, tries again within its bound, and names a key it could not end by
// its id.
func TestEndModelKey(t *testing.T) {
	const id = "0123456789ABcdef"
	const published = "https://models.t1.example.org"
	bounds := SetModelKeyEndBounds(ModelKeyEndBounds{Total: 300 * time.Millisecond, First: 5 * time.Millisecond})
	t.Cleanup(func() { SetModelKeyEndBounds(*bounds) })
	gone := errors.New("dial tcp: connection refused")
	for _, tc := range []struct {
		name, address string
		before        string
		// answer is the revoker's answer to its n-th call, from 1.
		answer    func(ctx context.Context, n int32) error
		calls     int32 // the exact number, or at least -calls
		stands    bool
		saved     int
		wantCause string
	}{
		{name: "offer off: asked all the same", answer: func(context.Context, int32) error { return nil }, calls: 1},
		{name: "offer off, gateway gone", answer: func(context.Context, int32) error { return gone }, calls: -2, stands: true, saved: 1, wantCause: gone.Error()},
		{name: "offer on, two failures and then an answer", address: published, answer: func(_ context.Context, n int32) error {
			if n < 3 {
				return errors.New("HTTP 503")
			}
			return nil
		}, calls: 3},
		{name: "a try that hangs leaves room for the next", answer: func(ctx context.Context, n int32) error {
			if n == 1 {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}, calls: 2},
		{name: "a revoker that ignores its context holds nothing up", answer: func(context.Context, int32) error {
			time.Sleep(3 * time.Second)
			return nil
		}, calls: 1, stands: true, saved: 1, wantCause: "no try was answered"},
		{name: "an earlier note: tried again and cleared", before: "stands", answer: func(context.Context, int32) error { return nil }, calls: 1, saved: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keepModelKeys(t)
			t.Setenv("CATALYST_MODEL_GATEWAY_URL", tc.address)
			req := Request{SovereignFQDN: "child.t1.example.org", DeploymentID: id, ModelKeyStanding: tc.before}
			// A revoker that outlives its bound holds the key's lock until it returns.
			t.Cleanup(func() { lockModelKey(req)() })
			var calls atomic.Int32
			SetModelKeyRevoker(func(ctx context.Context, _, _ string) error { return tc.answer(ctx, calls.Add(1)) })
			var mu sync.Mutex
			var told []string
			saved := 0
			begin := time.Now()
			note := EndModelKey(&mu, &req, id, func(_, level, msg string) { told = append(told, level+": "+msg) }, func() { saved++ })
			if took := time.Since(begin); took > 2*time.Second {
				t.Errorf("took %s, want no longer than the bound", took)
			}
			if n := calls.Load(); tc.calls >= 0 && n != tc.calls || tc.calls < 0 && n < -tc.calls {
				t.Errorf("the revoker was called %d times, want %d", n, tc.calls)
			}
			if (note != "") != tc.stands || req.ModelKeyStanding != note || saved != tc.saved {
				t.Fatalf("note %q, kept %q, saved %d times; want a note: %v, the same kept, saved %d times", note, req.ModelKeyStanding, saved, tc.stands, tc.saved)
			}
			if !tc.stands {
				if len(told) != 0 {
					t.Errorf("told %q, want nothing", told)
				}
				return
			}
			for _, want := range []string{"sovereign-0123456789abcdef", "child.t1.example.org", "may still be valid: revoke it at the gateway", tc.wantCause} {
				if !strings.Contains(note, want) {
					t.Errorf("the note %q does not say %q", note, want)
				}
			}
			if strings.Contains(note, "ovk_") || len(told) != 1 || told[0] != "error: "+note {
				t.Errorf("told %q, want the note once as an error, without the key's value", told)
			}
		})
	}
}

// The end of the bound is never read as the end of the key: the tries stop at
// the same moment, and a key that no try could end still stands.
func TestEndModelKeyThatStandsAtTheEndOfItsBound(t *testing.T) {
	keepModelKeys(t)
	SetModelKeyRevoker(func(context.Context, string, string) error { return errors.New("HTTP 503") })
	req := Request{SovereignFQDN: "child.t1.example.org", DeploymentID: "0123456789abcdef"}
	// The waits 1, 2, 4 and 8 end with the bound of 15, so the last try meets it.
	for i := range 1000 {
		if err := endModelKey(req, ModelKeyEndBounds{Total: 3 * time.Millisecond, First: 200 * time.Microsecond}); err == nil {
			t.Fatalf("round %d: the key counts as ended, but every try was refused", i)
		}
	}
}

// AIP-623: a run gives the Sovereign a key; the offer goes off; a later run of
// the same deployment writes its variables file without one. The end of the
// deployment ends the key all the same, also when the first run ended before
// its variables file was written.
func TestEndModelKeyAfterALaterRunWithoutTheOffer(t *testing.T) {
	bounds := SetModelKeyEndBounds(ModelKeyEndBounds{Total: 300 * time.Millisecond, First: 5 * time.Millisecond})
	t.Cleanup(func() { SetModelKeyEndBounds(*bounds) })
	for name, written := range map[string]bool{"the first run wrote its file": true, "the first run ended before its file": false} {
		t.Run(name, func(t *testing.T) {
			keepModelKeys(t)
			registered := map[string]bool{}
			SetModelKeyIssuer(func(_ context.Context, fqdn, id string) (string, error) {
				registered[fqdn+" "+id] = true
				return "ovk_child", nil
			})
			SetModelKeyRevoker(func(_ context.Context, fqdn, id string) error {
				delete(registered, fqdn+" "+id)
				return nil
			})
			work := t.TempDir()
			t.Setenv("CATALYST_TOFU_WORKDIR", work)
			req := validBase()
			req.Region, req.DeploymentID = "fsn1", "0123456789abcdef"
			dir := filepath.Join(work, req.workdirKey())
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			// The address is the environment of the process, so each run is one of its own.
			run := func(address string, write bool) {
				t.Setenv("CATALYST_MODEL_GATEWAY_URL", address)
				modelKeyMemo.Clear()
				r := req
				var err error
				if r.ModelUpstreamKey, err = modelUpstreamKey(context.Background(), dir, r); err == nil && write {
					err = writeTfvars(dir, r)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			run("https://models.t1.example.org", written)
			if len(registered) != 1 {
				t.Fatalf("registered %v after the first run, want one key", registered)
			}
			run("", true)
			modelKeyMemo.Clear()
			note := EndModelKey(&sync.Mutex{}, &req, req.DeploymentID, func(string, string, string) {}, func() {})
			if note != "" || len(registered) != 0 {
				t.Errorf("after the end of the deployment: note %q, registered %v; want neither", note, registered)
			}
		})
	}
}

// AIP-623: Destroy destroys a cloud whatever state the registry of keys is in:
// it asks for no revoke.
func TestDestroyAsksForNoRevoke(t *testing.T) {
	for _, address := range []string{"", "https://models.t1.example.org"} {
		keepModelKeys(t)
		t.Setenv("CATALYST_MODEL_GATEWAY_URL", address)
		SetModelKeyRevoker(func(context.Context, string, string) error {
			t.Error("Destroy asked for a revoke")
			return errors.New("HTTP 403")
		})
		req := Request{SovereignFQDN: "child.t1.example.org", DeploymentID: "0123456789abcdef"}
		modelKeyMemo.Store(modelKeyID(req), "ovk_child")
		if err := (&Provisioner{WorkDir: t.TempDir()}).Destroy(context.Background(), req, make(chan Event, 256)); err != nil {
			t.Errorf("Destroy with the offer at %q = %v", address, err)
		}
	}
}

// A wiped deployment is not asked to give up a name another one runs under.
func TestNameHolder(t *testing.T) {
	holders := []Holder{
		{ID: "w", Wiped: true, Request: Request{SovereignFQDN: "a.example.org"}},
		{ID: "l", Request: Request{SovereignFQDN: "B.example.org"}},
	}
	for fqdn, want := range map[string]string{"a.example.org": "", "b.example.org": "l", "c.example.org": ""} {
		if got := NameHolder(holders, fqdn); got != want {
			t.Errorf("%s: %q, want %q", fqdn, got, want)
		}
	}
}

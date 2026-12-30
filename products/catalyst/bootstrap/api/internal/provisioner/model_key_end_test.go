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

// AIP-623: EndModelKey asks for a revoke only where a key can stand, tries
// again within its bound, and names a key it could not end by its id.
func TestEndModelKey(t *testing.T) {
	const id = "0123456789ABcdef"
	const published = "https://models.t1.example.org"
	bounds := SetModelKeyEndBounds(ModelKeyEndBounds{Total: 300 * time.Millisecond, First: 5 * time.Millisecond})
	t.Cleanup(func() { SetModelKeyEndBounds(*bounds) })
	gone := errors.New("dial tcp: connection refused")
	for _, tc := range []struct {
		name, address string
		recorded      bool
		before        string
		// answer is the revoker's answer to its n-th call, from 1.
		answer    func(ctx context.Context, n int32) error
		calls     int32 // the exact number, or at least -calls
		stands    bool
		saved     int
		wantCause string
	}{
		{name: "offer off, no key given: nothing is asked", answer: func(context.Context, int32) error { return gone }},
		{name: "offer off, key recorded: revoked", recorded: true, answer: func(context.Context, int32) error { return nil }, calls: 1},
		{name: "key recorded, gateway gone", recorded: true, answer: func(context.Context, int32) error { return gone }, calls: -2, stands: true, saved: 1, wantCause: gone.Error()},
		{name: "offer on, two failures and then an answer", address: published, answer: func(_ context.Context, n int32) error {
			if n < 3 {
				return errors.New("HTTP 503")
			}
			return nil
		}, calls: 3},
		{name: "a try that hangs leaves room for the next", recorded: true, answer: func(ctx context.Context, n int32) error {
			if n == 1 {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}, calls: 2},
		{name: "a revoker that ignores its context holds nothing up", recorded: true, answer: func(context.Context, int32) error {
			time.Sleep(3 * time.Second)
			return nil
		}, calls: 1, stands: true, saved: 1, wantCause: "no try was answered"},
		{name: "an earlier note, the directories gone: tried again and cleared", before: "stands", answer: func(context.Context, int32) error { return nil }, calls: 1, saved: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keepModelKeys(t)
			work := t.TempDir()
			t.Setenv("CATALYST_TOFU_WORKDIR", work)
			t.Setenv("CATALYST_MODEL_GATEWAY_URL", tc.address)
			req := Request{SovereignFQDN: "child.t1.example.org", DeploymentID: id, ModelKeyStanding: tc.before}
			if tc.recorded {
				if err := os.MkdirAll(filepath.Join(work, req.workdirKey()), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(work, req.workdirKey(), "tofu.auto.tfvars.json"), []byte(`{"model_upstream_key":"ovk_child"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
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

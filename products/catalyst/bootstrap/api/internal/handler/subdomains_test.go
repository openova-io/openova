// Tests for subdomains.go — the catalyst-api side of the PDM contract.
// These cover three architectural invariants:
//
//   1. Managed pools NEVER call net.LookupHost. The DNS-wildcard parking
//      record at omani.works (which previously made every subdomain
//      resolve to 185.53.179.128) cannot cause a false positive when
//      the pool is in DYNADOT_MANAGED_DOMAINS — PDM is the single source
//      of truth.
//   2. BYO domains use a DNS lookup (net.LookupHost in production, a stub
//      here) — the customer's nameserver is authoritative; PDM doesn't
//      manage their zone.
//   3. The PDM client is consulted exactly once per managed-pool request,
//      with the response surfaced verbatim.
//
// These guarantees are what prevent the regression #163 was opened for.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
)

// fakePDM is a stub pdmClient that records every call. We assert against the
// recorded calls to prove the behaviour the architecture requires.
//
// mu guards the recorded-call slices because the orphan-release path
// introduced by issue #489 fires pdm.Release in a goroutine spawned by
// restoreFromStore. Without the mutex, -race flags the slice append in
// Release racing the test's read.
type fakePDM struct {
	mu       sync.Mutex
	checks   []checkCall
	check    func(ctx context.Context, pool, sub string) (*pdm.CheckResult, error)
	reserves []reserveCall
	reserve  func(ctx context.Context, pool, sub, by string) (*pdm.Reservation, error)
	commits  []pdm.CommitInput
	commit   func(ctx context.Context, pool string, in pdm.CommitInput) error
	releases []releaseCall
	release  func(ctx context.Context, pool, sub string) error
}

// snapshotReleases returns a copy of the recorded Release calls under
// the mutex. Tests that race goroutines against the recorder MUST use
// this instead of reading `f.releases` directly, otherwise -race flags
// the read.
func (f *fakePDM) snapshotReleases() []releaseCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]releaseCall, len(f.releases))
	copy(out, f.releases)
	return out
}

type checkCall struct{ pool, sub string }
type reserveCall struct{ pool, sub, by string }
type releaseCall struct{ pool, sub string }

func (f *fakePDM) Check(ctx context.Context, pool, sub string) (*pdm.CheckResult, error) {
	f.mu.Lock()
	f.checks = append(f.checks, checkCall{pool, sub})
	cb := f.check
	f.mu.Unlock()
	if cb != nil {
		return cb(ctx, pool, sub)
	}
	return &pdm.CheckResult{Available: true, FQDN: sub + "." + pool}, nil
}

func (f *fakePDM) Reserve(ctx context.Context, pool, sub, by string) (*pdm.Reservation, error) {
	f.mu.Lock()
	f.reserves = append(f.reserves, reserveCall{pool, sub, by})
	cb := f.reserve
	f.mu.Unlock()
	if cb != nil {
		return cb(ctx, pool, sub, by)
	}
	return &pdm.Reservation{
		PoolDomain: pool, Subdomain: sub, State: "reserved",
		ReservationToken: "00000000-0000-0000-0000-000000000000",
	}, nil
}

func (f *fakePDM) Commit(ctx context.Context, pool string, in pdm.CommitInput) error {
	f.mu.Lock()
	f.commits = append(f.commits, in)
	cb := f.commit
	f.mu.Unlock()
	if cb != nil {
		return cb(ctx, pool, in)
	}
	return nil
}

// CommitWithRetry on the fake delegates to the same commit hook used by
// Commit (so existing tests that stub `commit` keep working unchanged)
// but threads the re-Reserve loop manually so the retry behaviour can
// be exercised against in-memory fakes too. The 5xx-backoff branch
// is a no-op on the fake (it returns whatever the hook returns and
// the caller's MaxAttempts gate stops the loop) — callers that want
// to verify backoff timing should use the httptest-based test in
// pdm/client_test.go instead.
func (f *fakePDM) CommitWithRetry(
	ctx context.Context,
	pool string,
	in pdm.CommitInput,
	reserve func(ctx context.Context) (*pdm.Reservation, error),
	onRereserve func(newToken string),
	cfg pdm.CommitRetryConfig,
) error {
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 5
	}
	current := in
	var lastErr error
	for attempt := 1; attempt <= cfg.MaxAttempts; attempt++ {
		err := f.Commit(ctx, pool, current)
		if err == nil {
			return nil
		}
		lastErr = err
		if errors.Is(err, pdm.ErrNotFound) || errors.Is(err, pdm.ErrExpired) || errors.Is(err, pdm.ErrTokenMismatch) {
			if reserve == nil || attempt == cfg.MaxAttempts {
				break
			}
			fresh, rerr := reserve(ctx)
			if rerr != nil {
				return rerr
			}
			current.ReservationToken = fresh.ReservationToken
			if onRereserve != nil {
				onRereserve(fresh.ReservationToken)
			}
			continue
		}
		// Non-sentinel error — fakes don't sleep; just keep iterating
		// up to MaxAttempts so a stub returning an error N times then
		// success behaves the same as the real client.
		if attempt == cfg.MaxAttempts {
			break
		}
	}
	return lastErr
}

func (f *fakePDM) Release(ctx context.Context, pool, sub string) error {
	f.mu.Lock()
	f.releases = append(f.releases, releaseCall{pool, sub})
	cb := f.release
	f.mu.Unlock()
	if cb != nil {
		return cb(ctx, pool, sub)
	}
	return nil
}

// ReleaseWithRetry on the fake delegates to the same `release` hook used
// by Release (so existing tests that stub `release` keep working) but
// threads the retry loop manually — ErrNotFound counts as success, and
// non-sentinel errors are retried up to MaxAttempts with NO sleep (fakes
// don't sleep; callers that want to verify backoff timing use the
// httptest-based test in pdm/client_test.go instead). Refs #3728.
func (f *fakePDM) ReleaseWithRetry(ctx context.Context, pool, sub string, cfg pdm.CommitRetryConfig) error {
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 5
	}
	var lastErr error
	for attempt := 1; attempt <= cfg.MaxAttempts; attempt++ {
		err := f.Release(ctx, pool, sub)
		if err == nil || errors.Is(err, pdm.ErrNotFound) {
			return nil
		}
		lastErr = err
		if attempt == cfg.MaxAttempts {
			break
		}
	}
	return lastErr
}

func decodeResp(t *testing.T, body io.Reader) SubdomainCheckResponse {
	t.Helper()
	var got SubdomainCheckResponse
	raw, _ := io.ReadAll(body)
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode response: %v (body=%s)", err, string(raw))
	}
	return got
}

func makeRequest(body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/subdomains/check", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func TestCheckSubdomain_ManagedPoolDelegatesToPDM(t *testing.T) {
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works,openova.io")
	pdm.ResetManagedDomains()

	fake := &fakePDM{
		check: func(ctx context.Context, pool, sub string) (*pdm.CheckResult, error) {
			return &pdm.CheckResult{Available: true, FQDN: sub + "." + pool}, nil
		},
	}
	h := NewWithPDM(slog.Default(), fake)

	w := httptest.NewRecorder()
	h.CheckSubdomain(w, makeRequest(`{"subdomain":"dadasg4543sdfs","poolDomain":"omani.works"}`))

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	got := decodeResp(t, w.Body)
	if !got.Available {
		t.Errorf("Available=false body=%+v", got)
	}
	if len(fake.checks) != 1 || fake.checks[0].pool != "omani.works" || fake.checks[0].sub != "dadasg4543sdfs" {
		t.Errorf("expected single PDM check call, got %+v", fake.checks)
	}
}

// The architectural invariant: even if the customer happens to type a
// random string that "would" resolve via the omani.works wildcard, PDM
// (which has no DNS dependency) returns Available=true — i.e. the
// wildcard parking record is NEVER consulted on the managed-pool path.
func TestCheckSubdomain_WildcardParkingIsIgnored(t *testing.T) {
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	pdm.ResetManagedDomains()

	fake := &fakePDM{
		check: func(ctx context.Context, pool, sub string) (*pdm.CheckResult, error) {
			// PDM has nothing in its allocation table — it returns
			// Available=true regardless of what DNS says.
			return &pdm.CheckResult{Available: true, FQDN: sub + "." + pool}, nil
		},
	}
	h := NewWithPDM(slog.Default(), fake)

	for _, sub := range []string{"foo", "dadasg4543sdfs", "totally-random-name"} {
		w := httptest.NewRecorder()
		h.CheckSubdomain(w, makeRequest(`{"subdomain":"`+sub+`","poolDomain":"omani.works"}`))
		got := decodeResp(t, w.Body)
		if !got.Available {
			t.Errorf("sub=%s: Available=false (wildcard regression!): %+v", sub, got)
		}
	}
	// Exactly one check per call — PDM is consulted, DNS is not.
	if len(fake.checks) != 3 {
		t.Errorf("expected 3 PDM checks, got %d", len(fake.checks))
	}
}

func TestCheckSubdomain_ManagedPoolPDMConflict(t *testing.T) {
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	pdm.ResetManagedDomains()

	fake := &fakePDM{
		check: func(ctx context.Context, pool, sub string) (*pdm.CheckResult, error) {
			return &pdm.CheckResult{
				Available: false,
				Reason:    "active-state",
				Detail:    "this subdomain is already taken by a live Sovereign — pick a different name",
				FQDN:      sub + "." + pool,
			}, nil
		},
	}
	h := NewWithPDM(slog.Default(), fake)

	w := httptest.NewRecorder()
	h.CheckSubdomain(w, makeRequest(`{"subdomain":"omantel","poolDomain":"omani.works"}`))
	got := decodeResp(t, w.Body)
	if got.Available {
		t.Fatalf("expected unavailable, got %+v", got)
	}
	if got.Reason != "active-state" {
		t.Errorf("Reason=%s want active-state", got.Reason)
	}
}

func TestCheckSubdomain_BYOFallsBackToDNS(t *testing.T) {
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	pdm.ResetManagedDomains()

	fake := &fakePDM{}
	h := NewWithPDM(slog.Default(), fake)
	var asked []string
	stubLookup(t, &asked, []string{"192.0.2.10"}, nil)

	// The name resolves: the handler surfaces "exists".
	w := httptest.NewRecorder()
	h.CheckSubdomain(w, makeRequest(`{"subdomain":"www","poolDomain":"example.com"}`))
	got := decodeResp(t, w.Body)
	if got.Available || got.Reason != "exists" {
		t.Errorf("www.example.com resolves: want unavailable with reason exists, got %+v", got)
	}
	if len(asked) != 1 || asked[0] != "www.example.com" {
		t.Errorf("DNS lookups %q, want exactly [www.example.com]", asked)
	}
	if len(fake.checks) != 0 {
		t.Errorf("BYO path must NOT consult PDM; got %d checks", len(fake.checks))
	}
}

func TestCheckSubdomain_BYONXDomainAvailable(t *testing.T) {
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	pdm.ResetManagedDomains()

	fake := &fakePDM{}
	h := NewWithPDM(slog.Default(), fake)
	var asked []string
	stubLookup(t, &asked, nil, &net.DNSError{
		Err: "no such host", Name: "this-name-must-not-resolve-1234567.example.com", IsNotFound: true,
	})

	w := httptest.NewRecorder()
	h.CheckSubdomain(w, makeRequest(`{"subdomain":"this-name-must-not-resolve-1234567","poolDomain":"example.com"}`))
	got := decodeResp(t, w.Body)
	if !got.Available {
		t.Errorf("BYO NXDOMAIN should be available, got %+v", got)
	}
	if len(asked) != 1 || asked[0] != "this-name-must-not-resolve-1234567.example.com" {
		t.Errorf("DNS lookups %q, want exactly the one name", asked)
	}
}

// A lookup that fails for any reason other than NXDOMAIN (here a timeout)
// must not report the name as available.
func TestCheckSubdomain_BYOLookupErrorIsNotAvailable(t *testing.T) {
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	pdm.ResetManagedDomains()

	h := NewWithPDM(slog.Default(), &fakePDM{})
	var asked []string
	stubLookup(t, &asked, nil, &net.DNSError{
		Err: "i/o timeout", Name: "www.example.com", IsTimeout: true,
	})

	w := httptest.NewRecorder()
	h.CheckSubdomain(w, makeRequest(`{"subdomain":"www","poolDomain":"example.com"}`))
	got := decodeResp(t, w.Body)
	if got.Available || got.Reason != "lookup-error" {
		t.Errorf("a failed lookup: want unavailable with reason lookup-error, got %+v", got)
	}
}

// stubLookup puts a stub in byoLookupHost, the DNS lookup of the BYO check,
// for the rest of the test, so these tests do not depend on the resolver of
// the machine they run on. The stub records each name asked and checks that
// the handler bounded the lookup with a deadline of at most two seconds.
// The tests that call it must not run in parallel: byoLookupHost is a
// package variable.
func stubLookup(t *testing.T, asked *[]string, addrs []string, err error) {
	t.Helper()
	saved := byoLookupHost
	t.Cleanup(func() { byoLookupHost = saved })
	byoLookupHost = func(ctx context.Context, host string) ([]string, error) {
		*asked = append(*asked, host)
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Errorf("lookup of %s has no deadline", host)
		} else if left := time.Until(deadline); left > 2*time.Second {
			t.Errorf("lookup of %s has %s left, want at most 2s", host, left)
		}
		return addrs, err
	}
}

func TestCheckSubdomain_InvalidLabel(t *testing.T) {
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	pdm.ResetManagedDomains()

	fake := &fakePDM{}
	h := NewWithPDM(slog.Default(), fake)

	w := httptest.NewRecorder()
	h.CheckSubdomain(w, makeRequest(`{"subdomain":"-bad-","poolDomain":"omani.works"}`))
	got := decodeResp(t, w.Body)
	if got.Available {
		t.Errorf("invalid label should be unavailable")
	}
	if got.Reason != "invalid-format" {
		t.Errorf("Reason=%s want invalid-format", got.Reason)
	}
	if len(fake.checks) != 0 {
		t.Errorf("invalid label must short-circuit before PDM is called")
	}
}

func TestCheckSubdomain_PDMUnavailable(t *testing.T) {
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	pdm.ResetManagedDomains()

	fake := &fakePDM{
		check: func(ctx context.Context, pool, sub string) (*pdm.CheckResult, error) {
			return nil, errors.New("connection refused")
		},
	}
	h := NewWithPDM(slog.Default(), fake)

	w := httptest.NewRecorder()
	h.CheckSubdomain(w, makeRequest(`{"subdomain":"omantel","poolDomain":"omani.works"}`))
	got := decodeResp(t, w.Body)
	if got.Available {
		t.Errorf("PDM unavailable must NOT be reported as Available=true")
	}
	if got.Reason != "pdm-unavailable" {
		t.Errorf("Reason=%s want pdm-unavailable", got.Reason)
	}
}

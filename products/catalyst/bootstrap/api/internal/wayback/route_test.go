package wayback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
)

func TestRoute(t *testing.T) {
	owner := &auth.Claims{Email: "owner@example.test", Tier: "owner"}
	broken := errors.New("broken")
	for _, tc := range []struct {
		name     string
		claims   *auth.Claims
		harm     func(*cutoverreconcile.Ops, map[string]string)
		code     int
		outcome  string
		recorded bool
		fired    bool
		jobs     func(context.Context) (bool, error)
	}{
		{name: "an owner", claims: owner, code: 202, outcome: "requested", recorded: true, fired: true},
		{name: "nobody", code: 401, outcome: "unauthenticated"},
		{name: "an administrator", claims: &auth.Claims{Email: "a@example.test", Tier: "admin"}, code: 403, outcome: "owner-only"},
		{name: "an owner of one Organization", claims: &auth.Claims{Email: "a@example.test", Tier: "owner", Org: "acme"}, code: 403, outcome: "owner-only"},
		{name: "no status", claims: owner, code: 503, outcome: "status-unavailable", harm: func(o *cutoverreconcile.Ops, _ map[string]string) {
			o.Read = func(context.Context) (map[string]string, error) { return nil, broken }
		}},
		{name: "no seal", claims: owner, code: 503, outcome: "seal-unavailable", harm: func(o *cutoverreconcile.Ops, _ map[string]string) {
			o.CutoverSealed = func(context.Context) (bool, error) { return false, broken }
		}},
		{name: "sealed while the status says incomplete", claims: owner, code: 409, outcome: "no-way-back", harm: func(o *cutoverreconcile.Ops, _ map[string]string) {
			o.CutoverSealed = func(context.Context) (bool, error) { return true, nil }
		}},
		{name: "the release has started", claims: owner, code: 409, outcome: "no-way-back", harm: func(_ *cutoverreconcile.Ops, s map[string]string) {
			s["step.parent-release.startedAt"] = "now"
		}},
		{name: "a Job of the release runs", claims: owner, code: 409, outcome: "no-way-back", jobs: func(context.Context) (bool, error) { return true, nil }},
		{name: "the Jobs cannot be read", claims: owner, code: 503, outcome: "jobs-unavailable", jobs: func(context.Context) (bool, error) { return false, broken }},
		{name: "no write", claims: owner, code: 502, outcome: "status-patch-failed", harm: func(o *cutoverreconcile.Ops, _ map[string]string) {
			o.Record = func(context.Context, map[string]string) error { return broken }
		}},
		{name: "no engine", claims: owner, code: 202, outcome: "requested", recorded: true, harm: func(o *cutoverreconcile.Ops, _ map[string]string) {
			o.Fire = func(context.Context) (bool, error) { return false, broken }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := flipped()
			status[RequestKey], status[cutoverreconcile.HaltedKey] = "", "true"
			var patch map[string]string
			fired := false
			ops := cutoverreconcile.Ops{
				Read:          func(context.Context) (map[string]string, error) { return status, nil },
				CutoverSealed: func(context.Context) (bool, error) { return false, nil },
				Record:        func(_ context.Context, p map[string]string) error { patch = p; return nil },
				Fire:          func(context.Context) (bool, error) { fired = true; return true, nil },
			}
			if tc.jobs == nil {
				tc.jobs = noJobs
			}
			if tc.harm != nil {
				tc.harm(&ops, status)
			}
			var log bytes.Buffer
			rt := New(slog.New(slog.NewTextHandler(&log, nil)), func() cutoverreconcile.Ops { return ops }, func() *audit.Bus { return nil }, tc.jobs)
			rec := post(rt, tc.claims)
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if rec.Code != tc.code || body["result"]+body["error"] != tc.outcome || body["detail"] == "" {
				t.Fatalf("got %d %v, want %d %s", rec.Code, body, tc.code, tc.outcome)
			}
			if (patch != nil) != tc.recorded || fired != tc.fired {
				t.Errorf("recorded %v, fired %v", patch, fired)
			}
			if tc.recorded && (patch[RequestKey] != requested || !cleared(patch, cutoverreconcile.HaltedKey)) {
				t.Errorf("patch %v", patch)
			}
			if !bytes.Contains(log.Bytes(), []byte("outcome="+tc.outcome)) {
				t.Errorf("the request left no line with its outcome: %s", log.String())
			}
		})
	}
}

func post(rt *Route, claims *auth.Claims) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sovereign/cutover/way-back", nil)
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	rt.Post(rec, req)
	return rec
}

func TestRouteLimitsTheTries(t *testing.T) {
	ops := cutoverreconcile.Ops{Read: func(context.Context) (map[string]string, error) { return nil, errors.New("broken") }}
	rt := New(slog.New(slog.NewTextHandler(io.Discard, nil)), func() cutoverreconcile.Ops { return ops }, func() *audit.Bus { return nil }, noJobs)
	now := at
	rt.now = func() time.Time { return now }
	owner := &auth.Claims{Email: "owner@example.test", Tier: "owner"}
	for range perMinute {
		if rec := post(rt, owner); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("got %d", rec.Code)
		}
	}
	if rec := post(rt, owner); rec.Code != http.StatusTooManyRequests {
		t.Errorf("one more in the same minute: got %d, want 429", rec.Code)
	}
	now = now.Add(61e9)
	if rec := post(rt, owner); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a minute later: got %d", rec.Code)
	}
}

func noJobs(context.Context) (bool, error) { return false, nil }

// Asking again after a failed attempt is a new request, not a failed one.
func TestAskingAgainClearsTheFailure(t *testing.T) {
	status := flipped()
	status["failedStep"], status["lastError"] = Step, "no record"
	ops := cutoverreconcile.Ops{
		Read:          func(context.Context) (map[string]string, error) { return maps.Clone(status), nil },
		CutoverSealed: func(context.Context) (bool, error) { return false, nil },
		Record:        func(_ context.Context, p map[string]string) error { maps.Copy(status, p); return nil },
		Fire:          func(context.Context) (bool, error) { return true, nil },
	}
	rt := New(slog.New(slog.NewTextHandler(io.Discard, nil)), func() cutoverreconcile.Ops { return ops }, func() *audit.Bus { return nil }, noJobs)
	if rec := post(rt, &auth.Claims{Email: "o@example.test", Tier: "owner"}); rec.Code != 202 {
		t.Fatalf("code %d: %s", rec.Code, rec.Body)
	}
	if !Pending(status) || Failed(status) || status["lastError"] != "" {
		t.Errorf("status %v", status)
	}
}

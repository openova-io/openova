package handler

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgintake"
)

// TestOrgComplianceStream_IsJudgedAgainAtEveryConnection: the compliance stream
// of an Organization ends at its limit; a member's next connection is served,
// and a person who was taken off the team while the stream was open is refused
// at the next one, with the same session.
func TestOrgComplianceStream_IsJudgedAgainAtEveryConnection(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-zeta", "m")), false); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ans)
	}
	installTokenReviewReactor(t, f.core, orgintake.OrganizationsServiceAccount, orgintake.Audience)
	f.h.SetSovereignDepsFactory(func() (*sovereignDeps, error) { return &sovereignDeps{dyn: f.dyn}, nil })
	change := func(path, email, role string) {
		t.Helper()
		if code, ans := f.member(t, path, organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: email, Role: role}); code != http.StatusOK && code != http.StatusAccepted {
			t.Fatalf("%s: %d %v", path, code, ans)
		}
	}
	const stays, leaves = "stays@example.test", "leaves@example.test"
	change(orgmembers.RecordSet("zeta"), stays, orgmembers.RoleViewer)
	change(orgmembers.RecordSet("zeta"), leaves, orgmembers.RoleViewer)

	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			claims := &auth.Claims{Email: req.Header.Get("X-Test-Person"), Tier: orgScopedTier, Org: "zeta"}
			next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims)))
		})
	}, f.h.OrgScopeGuard)
	deps := f.h.CompliancePosture()
	target := compliance.Target{Cluster: "c", Model: compliance.NewReadModel(nil, compliance.NewCacheResolver(nil)), Stream: compliance.NewStream(8), OrgLimit: 300 * time.Millisecond}
	deps.Target = func(*http.Request) (compliance.Target, bool) { return target, true }
	compliance.RegisterOrg(r, deps)
	srv := httptest.NewServer(r)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second) // a stream that does not end fails the read, not the run
	defer cancel()
	connect := func(person string) (int, *bufio.Reader) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/org/compliance/stream", nil)
		req.Header.Set("X-Test-Person", person)
		req.Header.Set("X-Forwarded-Host", sovereignHost)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = res.Body.Close() })
		return res.StatusCode, bufio.NewReader(res.Body)
	}
	open := map[string]*bufio.Reader{}
	for _, person := range []string{stays, leaves} {
		code, body := connect(person)
		if line, err := body.ReadString('\n'); code != http.StatusOK || err != nil || line != ": connected cluster=c\n" {
			t.Fatalf("%s: HTTP %d %q %v, want the open stream", person, code, line, err)
		}
		open[person] = body
	}
	change(orgmembers.RecordRemove("zeta"), leaves, "")
	for person, body := range open {
		if _, err := io.ReadAll(body); err != nil {
			t.Errorf("the stream of %s did not end cleanly: %v", person, err)
		}
	}
	if code, _ := connect(stays); code != http.StatusOK {
		t.Errorf("a member connects again: HTTP %d, want 200", code)
	}
	code, body := connect(leaves)
	if answer, _ := io.ReadAll(body); code != http.StatusForbidden || !strings.Contains(string(answer), "org-membership-required") {
		t.Errorf("a removed person connects again: HTTP %d %s, want 403 org-membership-required", code, answer)
	}
}

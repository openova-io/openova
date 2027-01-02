package compliance

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// openLimited opens path as a session of org ("": none) and returns the body
// after its connected comment. A stream that does not end fails the read after
// 10 seconds, not the run.
func openLimited(t *testing.T, srv *httptest.Server, org, path string) *bufio.Reader {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
	if org != "" {
		req.Header.Set(orgHeader, org)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	body := bufio.NewReader(res.Body)
	line, err := body.ReadString('\n')
	if err != nil || res.StatusCode != http.StatusOK || line != ": connected cluster=c\n" {
		t.Fatalf("GET %s: HTTP %d, %q, %v", path, res.StatusCode, line, err)
	}
	_, _ = body.ReadString('\n')
	return body
}

// TestTheStreamOfAnOrganizationEndsAtItsLimit: it ends as a finished answer,
// not as a broken one, so a client connects again, and the next connection is
// served. The stream of the Sovereign, over the same limit, stays open.
func TestTheStreamOfAnOrganizationEndsAtItsLimit(t *testing.T) {
	const limit = 100 * time.Millisecond
	s, fire := manualStream(8)
	target := orgTarget(orgFixture(t), s)
	target.OrgLimit = limit
	srv := httptest.NewServer(orgRouter(target))
	defer srv.Close()

	sovereign := openLimited(t, srv, "", "/api/v1/sovereigns/s1/compliance/stream")
	for _, connection := range []string{"first", "second"} {
		start := time.Now()
		rest, err := io.ReadAll(openLimited(t, srv, "acme", orgBase+"/stream"))
		if err != nil || len(rest) != 0 {
			t.Fatalf("the %s connection ended with %q, %v; want a clean end", connection, rest, err)
		}
		if lived := time.Since(start); lived < limit {
			t.Errorf("the %s connection ended after %s, before its limit", connection, lived)
		}
	}
	s.Changed("c", KindFinding, []ScopeRef{{ScopeSovereign, ""}})
	(*fire)[0]()
	if line, err := sovereign.ReadString('\n'); err != nil || !strings.HasPrefix(line, "id: ") {
		t.Errorf("the Sovereign's stream after two limits: %q, %v; want it open", line, err)
	}
}

// TestTheLimitOfAnOrganizationsStream: without a value of its own a request
// has the limit of the Organization gateway's stream (maxRelay).
func TestTheLimitOfAnOrganizationsStream(t *testing.T) {
	d := Deps{Target: func(*http.Request) (Target, bool) { return orgTarget(orgFixture(t), NewStream(1)), true }}
	got, ok := d.target(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, orgBase+"/stream", nil))
	if !ok || got.OrgLimit != 15*time.Minute {
		t.Errorf("limit %s, %v; want 15m", got.OrgLimit, ok)
	}
}

package suite

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// aipG13Fake is catalyst-api's simulation credential route (GET and PUT, each
// with its code and body) and the Secret list of each region.
type aipG13Fake struct {
	getCode, putCode int
	getBody, putBody string
	secrets          map[string]string // region -> the JSON list of every Secret; absent: the read fails
	calls            []string          // <method> <path> <body> <session cookie> of every call of the route
	listed           []string          // the regions whose Secrets were read
}

func (f *aipG13Fake) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		session := ""
		if c, err := req.Cookie("catalyst_session"); err == nil {
			session = c.Value
		}
		f.calls = append(f.calls, strings.Join([]string{req.Method, req.URL.Path, string(b), session}, " "))
		switch {
		case req.URL.Path != aipG13Route:
			http.NotFound(w, req)
		case req.Method == http.MethodGet:
			w.WriteHeader(f.getCode)
			_, _ = io.WriteString(w, f.getBody)
		case req.Method == http.MethodPut:
			w.WriteHeader(f.putCode)
			_, _ = io.WriteString(w, f.putBody)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *aipG13Fake) kubectl(r kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	if got := strings.Join(args, " "); got != "get secret --all-namespaces -o json" {
		return nil, fmt.Errorf("unexpected kubectl %q", got)
	}
	f.listed = append(f.listed, r.ID)
	if s, ok := f.secrets[r.ID]; ok {
		return []byte(s), nil
	}
	return nil, fmt.Errorf("[%s] kubectl get secret: Forbidden", r.ID)
}

// aipG13Doc is a credential document under a member name of the test's own.
const aipG13Doc = `{"login": {"accessToken": "a", "refreshToken": "r", "expiresAt": 1767225600000}}`

func aipG13B64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// aipG13Secrets is a list of Secrets: a release Secret, and a Secret of
// another component whose data key document holds an empty object, which is no
// credential document.
func aipG13Secrets(extra ...string) string {
	items := append([]string{
		`{"metadata": {"name": "sh.helm.release.v1.axon.v1", "namespace": "axon"}, "data": {"release": "eA=="}}`,
		`{"metadata": {"name": "form", "namespace": "other"}, "data": {"document": "` + aipG13B64(`{}`) + `"}}`,
	}, extra...)
	return `{"items": [` + strings.Join(items, ", ") + `]}`
}

// aipG13Good is a Sovereign of two regions where every clause holds.
func aipG13Good() *aipG13Fake {
	return &aipG13Fake{
		getCode: http.StatusOK,
		getBody: `{"stored": {"version": 0, "updatedAt": ""}, "axon": {"state": "absent"}}`,
		putCode: http.StatusUnprocessableEntity,
		putBody: `{"error": "not-a-credential-document", "detail": "no member of the document is a login object"}`,
		secrets: map[string]string{"region-a": aipG13Secrets(), "region-b": aipG13Secrets()},
	}
}

// aipG13Run runs check AIP-G13 the way the runner does, with the console
// session "owner". It fails the test unless the check passed (want is empty)
// or failed with a reason that holds want.
func aipG13Run(t *testing.T, f *aipG13Fake, want string) *runner {
	t.Helper()
	cc := &CheckContext{Regions: twoRegions(), API: api.New(f.server(t).URL, "owner")}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	c := aipG13Check{kubectl: f.kubectl}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateRequired)}}, []Check{c}, cc, true)
	if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
		t.Errorf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
	}
	return r
}

// TestAipG13Check: with every clause true the check passes. It calls GET and
// then PUT with the body {} and the run's session, and reads the Secrets of
// every namespace in both regions: four steps.
func TestAipG13Check(t *testing.T) {
	f := aipG13Good()
	r := aipG13Run(t, f, "")
	want := "GET " + aipG13Route + "  owner|PUT " + aipG13Route + " {} owner"
	if got := strings.Join(f.calls, "|"); got != want {
		t.Errorf("calls %q, want %q", got, want)
	}
	if got := strings.Join(f.listed, " "); got != "region-a region-b" {
		t.Errorf("Secrets read in %q, want region-a region-b", got)
	}
	if n := len(r.run.Steps); n != 4 {
		t.Errorf("%d steps, want 4 (GET, PUT, one Secret scan per region)", n)
	}
	ev := r.run.Steps[0].Evidence
	if ev["stored_version"] != int64(0) || ev["credential_state"] != "absent" {
		t.Errorf("evidence of the GET %v, want stored_version 0 and credential_state absent", ev)
	}
	// A stored document and each other state of the credential owner pass too.
	for _, state := range []string{"valid", "expired", "rejected", "conflict"} {
		f := aipG13Good()
		f.getBody = `{"stored": {"version": 7, "updatedAt": "2026-11-30T08:00:00Z"}, "axon": {"state": "` + state + `"}}`
		aipG13Run(t, f, "")
	}
}

// TestAipG13CheckFails: each clause can fail the check, with a reason that names it.
func TestAipG13CheckFails(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(f *aipG13Fake)
	}{
		{"the GET is refused", `answered 503 "axon-unavailable", want 200`, func(f *aipG13Fake) {
			f.getCode, f.getBody = http.StatusServiceUnavailable, `{"error": "axon-unavailable", "detail": "axon: GET /stats: refused"}`
		}},
		{"the session is not a sovereign-admin", `answered 403 "forbidden", want 200`, func(f *aipG13Fake) {
			f.getCode, f.getBody = http.StatusForbidden, `{"error": "forbidden"}`
		}},
		{"no stored version", "has no stored.version", func(f *aipG13Fake) { f.getBody = `{"axon": {"state": "absent"}}` }},
		{"a negative version", "stored.version -1, want a whole number", func(f *aipG13Fake) {
			f.getBody = `{"stored": {"version": -1}, "axon": {"state": "absent"}}`
		}},
		{"a fractional version", "stored.version 1.5, want a whole number", func(f *aipG13Fake) {
			f.getBody = `{"stored": {"version": 1.5}, "axon": {"state": "absent"}}`
		}},
		{"no credential state", "has no axon.state", func(f *aipG13Fake) { f.getBody = `{"stored": {"version": 0}}` }},
		{"a state outside the five", `the credential state "unknown"`, func(f *aipG13Fake) {
			f.getBody = `{"stored": {"version": 0}, "axon": {"state": "unknown"}}`
		}},
		{"the answer is not JSON", "is not JSON", func(f *aipG13Fake) { f.getBody = `<html>` }},
		{"the PUT stores what is no document", `answered 200 "", want 422 "not-a-credential-document"`, func(f *aipG13Fake) {
			f.putCode, f.putBody = http.StatusOK, `{"stored": {"version": 1}}`
		}},
		{"the PUT refuses for another reason", `answered 422 "bad-body"`, func(f *aipG13Fake) {
			f.putBody = `{"error": "bad-body"}`
		}},
		{"the PUT answers 503", `answered 503 "openbao-unavailable"`, func(f *aipG13Fake) {
			f.putCode, f.putBody = http.StatusServiceUnavailable, `{"error": "openbao-unavailable"}`
		}},
		{"a Secret holds the document", "[region-b] the credential document rests in a Secret object: default/copy", func(f *aipG13Fake) {
			f.secrets["region-b"] = aipG13Secrets(`{"metadata": {"name": "copy", "namespace": "default"}, "data": {"document": "` + aipG13B64(aipG13Doc) + `"}}`)
		}},
		{"a region lists no Secret", "[region-a] the region lists no Secret at all", func(f *aipG13Fake) {
			f.secrets["region-a"] = `{"items": []}`
		}},
		{"the Secrets cannot be read", "[region-b] kubectl get secret: Forbidden", func(f *aipG13Fake) { delete(f.secrets, "region-b") }},
		{"the Secrets are not JSON", "[region-a] the Secrets are not JSON", func(f *aipG13Fake) { f.secrets["region-a"] = `{` }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := aipG13Good()
			tc.change(f)
			aipG13Run(t, f, tc.want)
		})
	}
}

// TestAipG13NoConsole: a run without a console address fails the check; a
// missing input is never a pass.
func TestAipG13NoConsole(t *testing.T) {
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	c := aipG13Check{kubectl: aipG13Good().kubectl}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateRequired)}}, []Check{c}, &CheckContext{Regions: twoRegions()}, true)
	if res := r.run.Checks[0]; res.Status == Pass || !strings.Contains(res.Reason, "no console address") {
		t.Errorf("status %s, reason %q; want a FAIL that names the console address", res.Status, res.Reason)
	}
}

// TestAipG13IsDocument: the rule of the route for a credential document.
func TestAipG13IsDocument(t *testing.T) {
	for _, tc := range []struct {
		doc  string
		want bool
	}{
		{aipG13Doc, true},
		{`{"other": 1, "login": {"accessToken": "a", "refreshToken": "r", "expiresAt": 1}}`, true},
		{`{}`, false},
		{`[]`, false},
		{`"x"`, false},
		{`not json`, false},
		{`{"apiKey": {"key": "k"}}`, true},
		{`{"apiKey": "k"}`, true},
		{`{"apikey": {"key": "k"}}`, false},
		{`{"login": {"accessToken": "", "refreshToken": "r", "expiresAt": 1}}`, false},
		{`{"login": {"accessToken": "a", "expiresAt": 1}}`, false},
		{`{"login": {"accessToken": "a", "refreshToken": "r", "expiresAt": 0}}`, false},
		{`{"login": {"accessToken": "a", "refreshToken": "r", "expiresAt": 1.5}}`, false},
		{`{"login": {"accessToken": "a", "refreshToken": "r", "expiresAt": "1"}}`, false},
		{`{"login": {"AccessToken": "a", "RefreshToken": "r", "ExpiresAt": 1}}`, false},
	} {
		if got := aipG13IsDocument([]byte(tc.doc)); got != tc.want {
			t.Errorf("aipG13IsDocument(%s) = %v, want %v", tc.doc, got, tc.want)
		}
	}
	// A value of the data key that is not base64 is no document either.
	secrets := []kube.Object{{"metadata": map[string]any{"name": "s", "namespace": "n"}, "data": map[string]any{"document": "%%%"}}}
	if got := aipG13Holders(secrets); len(got) != 0 {
		t.Errorf("aipG13Holders of a value that is not base64 = %v, want none", got)
	}
}

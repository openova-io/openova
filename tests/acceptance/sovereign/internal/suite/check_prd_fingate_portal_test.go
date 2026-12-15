package suite

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

type prtRec struct {
	names []string
	errs  []error
}

func (p *prtRec) Step(_, name string, fn func(ev Evidence) error) {
	p.names = append(p.names, name)
	p.errs = append(p.errs, fn(Evidence{}))
}

func (p *prtRec) Skip(_, name, reason string) {
	p.names = append(p.names, name)
	p.errs = append(p.errs, errors.New(reason))
}

// prtKC answers every kubectl call with *out and err and keeps its standard input in *stdin.
func prtKC(stdin, out *string, err error) kubectlFunc {
	return func(_ kube.Region, _ context.Context, in io.Reader, _ ...string) ([]byte, error) {
		b, _ := io.ReadAll(in)
		*stdin = string(b)
		return []byte(*out), err
	}
}

func TestPrtID(t *testing.T) {
	if got := (prtCheck{}).ID(); got != "PRD-G14" {
		t.Fatalf("ID %q, want PRD-G14", got)
	}
}

// A failing step stops the journey; the Organization is still removed, and the realm is
// not touched when the test users were never added.
func TestPrtRunStopsAndRemovesTheOrganization(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ensure error
		want   int
	}{
		{"the Organization is not ready", errors.New("no org"), 2},
		{"the certificate fails", nil, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			removed, kc := 0, 0
			fx := fgtLive
			fx.ensure = func(context.Context, *CheckContext, string) error { return tc.ensure }
			fx.remove = func(_ context.Context, _ *CheckContext, slug string) error {
				if slug != prtOrg {
					t.Errorf("removed %q, want %q", slug, prtOrg)
				}
				removed++
				return nil
			}
			kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
				if slices.Contains(args, prdKCPod) {
					kc++
				}
				return nil, errors.New("no cluster")
			}
			rec := &prtRec{}
			if err := (prtCheck{kubectl: kubectl, fx: &fx}).Run(context.Background(), &CheckContext{Regions: []kube.Region{{}}}, rec); err != nil {
				t.Fatal(err)
			}
			if len(rec.names) != tc.want || removed != 1 || kc != 0 {
				t.Fatalf("steps %q, removed %d, kcadm %d", rec.names, removed, kc)
			}
			if rec.errs[tc.want-2] == nil || rec.errs[tc.want-1] != nil || !strings.Contains(rec.names[tc.want-1], "is removed") {
				t.Fatalf("steps %q errs %v", rec.names, rec.errs)
			}
		})
	}
	if err := (prtCheck{}).Run(context.Background(), &CheckContext{}, &prtRec{}); err == nil {
		t.Fatal("a run with no region passed")
	}
}

func TestPrtValues(t *testing.T) {
	v := prtValues(map[string]any{"definitions": map[string]any{"partners": []any{"x"}, "profile": "p"}}, "https://console.s.test", "dep1")
	d := v["definitions"].(map[string]any)
	if p := d["partners"].([]any); len(p) != 0 || d["profile"] != "p" {
		t.Fatalf("definitions %v, want no partner and the rest kept", d)
	}
	p := v["portal"].(map[string]any)
	if p["platformURL"] != "https://console.s.test" || p["sovereign"] != "dep1" {
		t.Fatalf("portal %v", p)
	}
}

func TestPrtCommitsAndSince(t *testing.T) {
	shas, err := prtCommits([]byte(`[{"sha":"c3"},{"sha":"c2"},{"sha":"c1"}]`))
	if err != nil || !slices.Equal(shas, []string{"c3", "c2", "c1"}) {
		t.Fatalf("%v %v", shas, err)
	}
	if _, err := prtCommits([]byte("not json")); err == nil {
		t.Fatal("a list that is not JSON parsed")
	}
	for _, tc := range []struct {
		base string
		want []string
		err  bool
	}{
		{"", []string{"c3", "c2", "c1"}, false},
		{"c3", []string{}, false},
		{"c2", []string{"c3"}, false},
		{"c0", nil, true},
	} {
		got, err := prtSince(shas, tc.base)
		if (err != nil) != tc.err || !slices.Equal(got, tc.want) {
			t.Errorf("base %q: %v %v, want %v", tc.base, got, err, tc.want)
		}
	}
	// The baseline is the newest commit; an Application file with no commit fails.
	for _, tc := range []struct{ out, base string }{{"[]", ""}, {`[{"sha":"c2"},{"sha":"c1"}]`, "c2"}} {
		r := &prtRun{fgtRun: &fgtRun{c: fgtCheck{kubectl: func(kube.Region, context.Context, io.Reader, ...string) ([]byte, error) { return []byte(tc.out), nil }}}}
		if err := r.baseline(context.Background(), Evidence{}); (err == nil) != (tc.base != "") || r.base != tc.base {
			t.Errorf("%s: %v, base %q", tc.out, err, r.base)
		}
	}
}

func TestPrtAppendAndThumb(t *testing.T) {
	old := []any{map[string]any{"id": "a"}}
	params := map[string]any{"definitions": map[string]any{"partners": old}}
	entry := map[string]any{"id": "b", "applications": []any{map[string]any{"certificates": []any{map[string]any{"sha256": "T"}}}}}
	got, err := prtAppend(params, entry)
	if err != nil {
		t.Fatal(err)
	}
	p := got["definitions"].(map[string]any)["partners"].([]any)
	if len(p) != 2 || p[1].(map[string]any)["id"] != "b" || len(old) != 1 {
		t.Fatalf("partners %v", p)
	}
	if _, err := prtAppend(map[string]any{}, entry); err == nil {
		t.Fatal("parameters without definitions took an entry")
	}
	if prtThumb(entry) != "T" || prtThumb(map[string]any{}) != "" {
		t.Fatal("prtThumb")
	}
}

// kcUsers reads the outcome of the realm script: a missing role is named, a script that
// does not finish fails, and its output never reaches an error.
func TestPrtKCUsers(t *testing.T) {
	client := "CLIENTBODY=" + shellQuote(`{"attributes":{"access.token.signed.response.alg":"PS256"},"clientId":"gate-prd-g14","directAccessGrantsEnabled":true,"protocolMappers":[{"config":{"access.token.claim":"true","id.token.claim":"false","included.client.audience":"fingate-portal"},"name":"audience fingate-portal","protocol":"openid-connect","protocolMapper":"oidc-audience-mapper"}],"publicClient":true,"standardFlowEnabled":false}`)
	for _, tc := range []struct {
		out, want string
		err       error
	}{
		{"done=yes\n", "", nil},
		{"missing=partner-developer\n", "defines no role partner-developer", nil},
		{"secret-output\n", "did not finish", nil},
		{"", "may hold a credential", errors.New("exit 1: secret-output")},
	} {
		var stdin string
		r := &prtRun{fgtRun: &fgtRun{c: fgtCheck{org: prtOrg, kubectl: prtKC(&stdin, &tc.out, tc.err)}, realm: "org-x"}, devPass: "dev-pass", adminPass: "admin-pass", users: true}
		err := r.kcUsers(context.Background(), "up")
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret")) {
			t.Errorf("out %q: %v, want %q", tc.out, err, tc.want)
		}
		for _, s := range []string{"MODE='up'", "REALM='org-x'", "dev-pass", "admin-pass", "missing=$role", prtDevRole, prtAdminRole, client} {
			if !strings.Contains(stdin, s) {
				t.Errorf("the realm script lacks %q", s)
			}
		}
	}
}

// down removes the test client and users and creates nothing; absent only counts the
// partner's clients; a failed lookup stops either before it prints a result.
func TestPrtKCScript(t *testing.T) {
	out, log, err := fgfShell(t, prtKCInput("org-x", "down", "d", "a"))
	if err != nil || out != "done=yes\n" || !strings.Contains(log, "[delete] [clients/id-1]") || !strings.Contains(log, "[delete] [users/id-2]") || strings.Contains(log, "[create]") {
		t.Fatalf("down: %v %q %q", err, out, log)
	}
	out, log, err = fgfShell(t, prtKCInput("org-x", "absent", "d", "a"))
	if err != nil || out != "partners=2\ndone=yes\n" || !strings.Contains(log, "[clientId="+fgtClientID(prtOrg)+"]") || strings.Contains(log, "[delete]") {
		t.Fatalf("absent: %v %q %q", err, out, log)
	}
	for _, mode := range []string{"absent", "down"} {
		if out, _, err := fgfShell(t, prtKCInput("org-x", mode, "d", "a"), "STUB_GET=fail"); err == nil || out != "" {
			t.Errorf("%s with a failed lookup: %v %q", mode, err, out)
		}
	}
}

// A sign-in that fails half way still leaves the realm marked; cleanUp then records one
// step that removes the test client and users, and none once they are gone.
func TestPrtCleanUp(t *testing.T) {
	out, stdin := "partial\n", ""
	r := &prtRun{fgtRun: &fgtRun{c: fgtCheck{org: prtOrg, kubectl: prtKC(&stdin, &out, nil)}, realm: "org-x"}}
	if err := r.signIn(context.Background(), Evidence{}); err == nil || !r.users {
		t.Fatalf("a sign-in the script did not finish: %v, users %v", err, r.users)
	}
	out = "done=yes\n"
	rec, n := &prtRec{}, 0
	step := func(name string, fn func(Evidence) error) bool { n++; return checkStep(rec, prtID, n, name, fn) }
	r.cleanUp(context.Background(), step)
	r.cleanUp(context.Background(), step)
	if len(rec.names) != 1 || rec.errs[0] != nil || r.users || !strings.Contains(stdin, "MODE='down'") {
		t.Fatalf("steps %q %v, users %v", rec.names, rec.errs, r.users)
	}
}

// noToken passes only when the realm holds no client of the partner and the token
// endpoint refuses it as invalid_client; it never asks the endpoint otherwise, and no
// token reaches its error.
func TestPrtNoToken(t *testing.T) {
	const ok = "partners=0\ndone=yes\n"
	for _, tc := range []struct {
		out, body, want string
		status          int
	}{
		{ok, `{"error":"invalid_client"}`, "", 401},
		{ok, `{"error":"invalid_client"}`, "", 400},
		{"partners=1\ndone=yes\n", `{"error":"invalid_client"}`, `holds "1" clients`, 401},
		{"partners=0\n", `{"error":"invalid_client"}`, "did not finish", 401},
		{ok, `{"error":"invalid_scope"}`, "invalid_scope", 400},
		{ok, `{"error":"unauthorized_client"}`, "unauthorized_client", 401},
		{ok, "down", "HTTP 503, not a JSON error", 503},
		{ok, `{"access_token":"tok-secret"}`, "HTTP 200, a token answer", 200},
		{ok, "", "got no answer", 0},
	} {
		var stdin, client string
		posts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			posts++
			client = q.PostFormValue("client_id")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		if tc.status == 0 {
			srv.Close()
		}
		r := &prtRun{fgtRun: &fgtRun{c: fgtCheck{org: prtOrg, kubectl: prtKC(&stdin, &tc.out, nil)}, realm: "org-x", tokenEP: srv.URL, client: srv.Client()}}
		err := r.noToken(context.Background(), Evidence{})
		srv.Close()
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "tok-secret")) {
			t.Errorf("%q, HTTP %d %s: %v, want %q", tc.out, tc.status, tc.body, err, tc.want)
		}
		if asked := tc.out == ok && tc.status != 0; (posts == 1) != asked || posts > 1 || asked && client != fgtClientID(prtOrg) {
			t.Errorf("%q: %d token requests for %q", tc.out, posts, client)
		}
		if !strings.Contains(stdin, "MODE='absent'") || !strings.Contains(stdin, "PARTNER="+shellQuote(fgtClientID(prtOrg))) {
			t.Errorf("the realm script does not count the partner's clients: %q", stdin)
		}
	}
}

// install takes the hosts from the Organization object and points the portal at the
// platform route of the Sovereign the run fired.
func TestPrtInstall(t *testing.T) {
	var got []any
	fx := fgtLive
	fx.install = func(_ context.Context, _ *CheckContext, org, bp, name string, v map[string]any) error {
		got = []any{org, bp, name, v["portal"], v["definitions"].(map[string]any)["partners"]}
		return nil
	}
	org := `{"items":[{"metadata":{"name":"gate-prd-g14"},"spec":{"slug":"gate-prd-g14","tenantPublic":{"parentDomain":"Omani.Homes"}}}]}`
	kubectl := func(kube.Region, context.Context, io.Reader, ...string) ([]byte, error) { return []byte(org), nil }
	fqdn := []*Step{{Journey: "D0", ID: "D0.1", Evidence: Evidence{"sovereignFQDN": "S.Test"}}}
	r := &prtRun{fgtRun: &fgtRun{c: fgtCheck{org: prtOrg, kubectl: kubectl}, fx: &fx, leaf: &x509.Certificate{}}}
	r.cc = &CheckContext{Prior: fqdn, Deploy: &DeploymentInfo{ID: "dep1"}}
	if err := r.install(context.Background(), Evidence{}); err != nil {
		t.Fatal(err)
	}
	want := []any{prtOrg, fgtBP, fgtApp, map[string]any{"platformURL": "https://console.s.test", "sovereign": "dep1"}, []any{}}
	if r.host != "fingate.gate-prd-g14.omani.homes" || r.portal != "https://fingate-portal.gate-prd-g14.omani.homes" ||
		r.console != "https://console.s.test/api/v1/sovereigns/dep1/applications/fingate?namespace=gate-prd-g14" || !reflect.DeepEqual(got, want) {
		t.Fatalf("host %q, portal %q, console %q, install %v", r.host, r.portal, r.console, got)
	}
	for _, cc := range []*CheckContext{{Deploy: &DeploymentInfo{ID: "dep1"}}, {Prior: fqdn}} {
		got, r.cc = nil, cc
		if err := r.install(context.Background(), Evidence{}); err == nil || got != nil {
			t.Errorf("an install with no FQDN or no deployment: %v, install %v", err, got)
		}
	}
}

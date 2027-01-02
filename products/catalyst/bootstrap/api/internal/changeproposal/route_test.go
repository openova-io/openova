package changeproposal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

const testCluster = "cluster-a"

// fakeCache is an ObjectCache that holds objects set before a request.
type fakeCache struct {
	mu      sync.Mutex
	objects map[string]*unstructured.Unstructured
}

func (c *fakeCache) Get(cluster, kind, ns, name string) *unstructured.Unstructured {
	c.mu.Lock()
	defer c.mu.Unlock()
	if o, ok := c.objects[cluster+"|"+kind+"|"+ns+"|"+name]; ok {
		return o.DeepCopy()
	}
	return nil
}

func (c *fakeCache) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	ch := make(chan intent.CacheEvent)
	var once sync.Once
	return ch, func() { once.Do(func() { close(ch) }) }
}

// fakeLister is an OpenProposals with a fixed answer.
type fakeLister struct {
	open  []Proposal
	err   error
	calls int
	org   string
}

func (f *fakeLister) Open(_ context.Context, org string) ([]Proposal, error) {
	f.calls++
	f.org = org
	return f.open, f.err
}

type rig struct {
	git     *fake.Writer
	cache   *fakeCache
	lister  *fakeLister
	route   *Route
	depsOrg string
	depsErr error
	// readErr and commitErr, when set, are the answers of every Read and
	// Commit the route makes through its intent dependencies.
	readErr, commitErr error
}

// failingGit is the rig's fake Writer whose Read or Commit fails with the
// rig's readErr or commitErr.
type failingGit struct {
	*fake.Writer
	r *rig
}

func (g failingGit) Read(ctx context.Context, s gitwrite.Scope, repo gitwrite.Repo, p string) ([]byte, string, error) {
	if g.r.readErr != nil {
		return nil, "", g.r.readErr
	}
	return g.Writer.Read(ctx, s, repo, p)
}

func (g failingGit) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if g.r.commitErr != nil {
		return gitwrite.Result{}, g.r.commitErr
	}
	return g.Writer.Commit(ctx, c)
}

func blueprint(schema map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "catalog.openova.io/v1", "kind": "Blueprint",
		"metadata": map[string]any{"name": "bp-wordpress"},
		"spec":     map[string]any{"version": "1.3.0", "configSchema": schema},
	}}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	r := &rig{git: w, lister: &fakeLister{}, cache: &fakeCache{objects: map[string]*unstructured.Unstructured{
		testCluster + "|blueprint||bp-wordpress": blueprint(map[string]any{
			"type":       "object",
			"properties": map[string]any{"replicas": map[string]any{"type": "integer", "maximum": int64(3)}},
		}),
	}}}
	deps := func(_ context.Context, org string) (intent.Deps, error) {
		r.depsOrg = org
		if r.depsErr != nil {
			return intent.Deps{}, r.depsErr
		}
		return intent.Deps{Git: failingGit{Writer: w, r: r}, Cache: r.cache, ClusterID: testCluster, FQDN: "example.invalid", SyncWait: time.Second}, nil
	}
	r.route = New(slog.New(slog.NewTextHandler(io.Discard, nil)), deps, r.lister)
	return r
}

func appDoc(name, ns string, replicas int) string {
	return fmt.Sprintf(`apiVersion: apps.openova.io/v1
kind: Application
metadata:
  name: %s
  namespace: %s
spec:
  environmentRef: %s-prod
  blueprintRef:
    name: bp-wordpress
    version: 1.3.0
  placement: single-region
  regions:
    - hz-fsn-rtz-prod
  parameters:
    replicas: %d
`, name, ns, ns, replicas)
}

func site(replicas int) File {
	return File{Path: "intent/applications/site.yaml", Content: appDoc("site", "acme", replicas)}
}

func reqBody(title, desc string, files ...File) string {
	b, err := json.Marshal(Request{Title: title, Description: desc, Files: files})
	if err != nil {
		panic(err)
	}
	return string(b)
}

func agent(tier string) *auth.Claims {
	return &auth.Claims{Sub: "agent-fixer", Org: "acme", Tier: tier, Typ: "agent", Agent: "fixer"}
}

func person(tier string, roles ...string) *auth.Claims {
	cl := &auth.Claims{Sub: "user-1", Email: "dev@acme.example", Org: "acme", Tier: tier}
	cl.RealmAccess.Roles = roles
	return cl
}

func call(rt *Route, cl *auth.Claims, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/org/change-proposals", strings.NewReader(body))
	if cl != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, cl))
	}
	rec := httptest.NewRecorder()
	rt.HandleCreate(rec, req)
	return rec
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body.String(), err)
	}
	return m
}

func withLabel(doc, key, value string) string {
	return strings.Replace(doc, "metadata:\n", "metadata:\n  labels:\n    "+key+": \""+value+"\"\n", 1)
}

// object parses doc as one object.
func object(doc string) *unstructured.Unstructured {
	m := map[string]any{}
	if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
		panic(err)
	}
	return &unstructured.Unstructured{Object: m}
}

// putSame puts into main the file of site with replicas, as a commit of
// the intent writes it: a proposal of site(replicas) changes nothing.
func putSame(r *rig, replicas int) {
	obj := object(appDoc("site", "acme", replicas))
	obj.SetLabels(map[string]string{intent.ManagedByLabel: intent.ManagedByValue})
	obj.SetAnnotations(map[string]string{intent.ChangeIDAnnotation: "01JAAAAAAAAAAAAAAAAAAAAAAA"})
	b, err := intent.Serialize(obj)
	if err != nil {
		panic(err)
	}
	r.git.Put(intent.TenantRepo("acme"), "intent/applications/site.yaml", b)
}

// TestHandleCreateRefusals walks every refusal of the route's state table,
// and its order: a row named "order:" breaks two checks and the earlier one
// answers. Each refusal leaves Git without a commit: nothing is written
// before the last check.
func TestHandleCreateRefusals(t *testing.T) {
	ok := reqBody("Raise the replicas of site", "", site(2))
	six := make([]File, 6)
	for i := range six {
		n := fmt.Sprintf("app-%d", i)
		six[i] = File{Path: "intent/applications/" + n + ".yaml", Content: appDoc(n, "acme", 1)}
	}
	open := []Proposal{{URL: "https://gitea.example.invalid/acme/catalyst-tenant/pulls/7", Branch: "change/01J", Paths: []string{"intent/blueprints/x.yaml", "intent/applications/site.yaml"}}}
	cases := []struct {
		name   string
		claims *auth.Claims
		body   string
		setup  func(r *rig)
		status int
		code   string
	}{
		{"no session", nil, ok, nil, 401, "unauthorized"},
		{"no Organization", &auth.Claims{Sub: "u", Email: "a@b.example", Tier: "owner"}, ok, nil, 403, "organization-required"},
		{"an Organization of white space", &auth.Claims{Sub: "u", Org: "  ", Tier: "owner"}, ok, nil, 403, "organization-required"},
		{"agent of tier viewer", agent("viewer"), ok, nil, 403, "tier-forbidden"},
		{"agent with no tier", agent(""), ok, nil, 403, "tier-forbidden"},
		{"agent of tier viewer with a developer realm role", func() *auth.Claims {
			cl := agent("viewer")
			cl.RealmAccess.Roles = []string{"catalyst-developer"}
			return cl
		}(), ok, nil, 403, "tier-forbidden"},
		{"person of tier viewer", person("viewer"), ok, nil, 403, "tier-forbidden"},
		{"person with no tier and no role", person(""), ok, nil, 403, "tier-forbidden"},
		{"person with a viewer realm role only", person("", "catalyst-viewer"), ok, nil, 403, "tier-forbidden"},
		{"body not JSON", agent("developer"), "{", nil, 400, "invalid-body"},
		{"body with an unknown field", agent("developer"), `{"title":"t","files":[],"branch":"main"}`, nil, 400, "invalid-body"},
		{"two JSON values", agent("developer"), ok + "{}", nil, 400, "invalid-body"},
		{"blank title", agent("developer"), reqBody("   ", "", site(2)), nil, 400, "invalid-body"},
		{"title of 73 characters", agent("developer"), reqBody(strings.Repeat("a", 73), "", site(2)), nil, 400, "invalid-body"},
		{"title of two lines", agent("developer"), reqBody("Raise\nreplicas", "", site(2)), nil, 400, "invalid-body"},
		{"description of 2001 characters", agent("developer"), reqBody("t", strings.Repeat("d", 2001), site(2)), nil, 400, "invalid-body"},
		{"no file", agent("developer"), reqBody("t", ""), nil, 400, "invalid-body"},
		{"six files", agent("developer"), reqBody("t", "", six...), nil, 400, "invalid-body"},
		{"a path outside the Applications", agent("developer"), reqBody("t", "", File{Path: "intent/blueprints/site.yaml", Content: appDoc("site", "acme", 2)}), nil, 422, "invalid-path"},
		{"a path that climbs", agent("developer"), reqBody("t", "", File{Path: "intent/applications/../flux/site.yaml", Content: appDoc("site", "acme", 2)}), nil, 422, "invalid-path"},
		{"a path in upper case", agent("developer"), reqBody("t", "", File{Path: "intent/applications/Site.yaml", Content: appDoc("site", "acme", 2)}), nil, 422, "invalid-path"},
		{"the same path twice", agent("developer"), reqBody("t", "", site(2), site(3)), nil, 422, "invalid-path"},
		{"two documents", agent("developer"), reqBody("t", "", File{Path: "intent/applications/site.yaml", Content: appDoc("site", "acme", 2) + "---\n" + appDoc("site", "acme", 3)}), nil, 422, "invalid-application"},
		{"an empty content", agent("developer"), reqBody("t", "", File{Path: "intent/applications/site.yaml", Content: "# nothing\n---\n"}), nil, 422, "invalid-application"},
		{"not an Application", agent("developer"), reqBody("t", "", File{Path: "intent/applications/site.yaml", Content: strings.Replace(appDoc("site", "acme", 2), "kind: Application", "kind: ConfigMap", 1)}), nil, 422, "invalid-application"},
		{"another API version", agent("developer"), reqBody("t", "", File{Path: "intent/applications/site.yaml", Content: strings.Replace(appDoc("site", "acme", 2), "apps.openova.io/v1", "apps.openova.io/v2", 1)}), nil, 422, "invalid-application"},
		{"a name other than the path", agent("developer"), reqBody("t", "", File{Path: "intent/applications/site.yaml", Content: appDoc("web", "acme", 2)}), nil, 422, "invalid-application"},
		{"the namespace of another Organization", agent("developer"), reqBody("t", "", File{Path: "intent/applications/site.yaml", Content: appDoc("site", "globex", 2)}), nil, 422, "invalid-application"},
		{"an Application the platform owns", agent("developer"), reqBody("t", "", File{Path: "intent/applications/site.yaml", Content: withLabel(appDoc("site", "acme", 2), intent.BootstrapOwnedLabel, "true")}), nil, 422, "invalid-application"},
		{"a spine Application", agent("developer"), reqBody("t", "", File{Path: "intent/applications/site.yaml", Content: withLabel(appDoc("site", "acme", 2), intent.SpineLabel, "true")}), nil, 422, "invalid-application"},
		{"a retired product", agent("developer"), reqBody("t", "", File{Path: "intent/applications/openclaw.yaml", Content: appDoc("openclaw", "acme", 2)}), nil, 422, "invalid-application"},
		{"intent not wired", agent("developer"), ok, func(r *rig) { r.route.deps = nil }, 503, "intent-not-configured"},
		{"intent not synced", agent("developer"), ok, func(r *rig) { r.depsErr = intent.ErrNotReady }, 503, "intent-not-ready"},
		{"an Application that breaks the schema", agent("developer"), reqBody("t", "", File{Path: "intent/applications/site.yaml", Content: strings.Replace(appDoc("site", "acme", 2), "version: 1.3.0", "version: latest", 1)}), nil, 422, "schema-invalid"},
		{"parameters that break the Blueprint schema", agent("developer"), reqBody("t", "", site(9)), nil, 422, "schema-invalid"},
		{"a Blueprint the cache does not hold", agent("developer"), ok, func(r *rig) { r.cache.objects = map[string]*unstructured.Unstructured{} }, 422, "schema-invalid"},
		{"no lister", agent("developer"), ok, func(r *rig) { r.route.proposals = nil }, 503, "git-unavailable"},
		{"the lister fails as unavailable", agent("developer"), ok, func(r *rig) { r.lister.err = fmt.Errorf("%w: down", gitwrite.ErrUnavailable) }, 503, "git-unavailable"},
		{"the lister fails with any error", agent("developer"), ok, func(r *rig) { r.lister.err = errors.New("boom") }, 503, "git-unavailable"},
		{"an open proposal changes the path", agent("developer"), ok, func(r *rig) { r.lister.open = open }, 409, "proposal-open"},
		// The Application as it stands now, whatever the proposal says.
		{"main holds an Application the platform owns, the proposal no label", agent("developer"), ok, func(r *rig) {
			r.git.Put(intent.TenantRepo("acme"), "intent/applications/site.yaml", []byte(withLabel(appDoc("site", "acme", 1), intent.BootstrapOwnedLabel, "true")))
		}, 422, "invalid-application"},
		{"main holds a spine Application by spec.bootstrap", agent("developer"), ok, func(r *rig) {
			r.git.Put(intent.TenantRepo("acme"), "intent/applications/site.yaml", []byte(appDoc("site", "acme", 1)+"  bootstrap: true\n"))
		}, 422, "invalid-application"},
		{"the live Application is a spine one, main holds no file", agent("developer"), ok, func(r *rig) {
			r.cache.objects[testCluster+"|application|acme|site"] = object(withLabel(appDoc("site", "acme", 1), intent.SpineLabel, "true"))
		}, 422, "invalid-application"},
		{"the platform owns the second of two files", agent("developer"), reqBody("t", "", site(2), File{Path: "intent/applications/web.yaml", Content: appDoc("web", "acme", 1)}), func(r *rig) {
			r.cache.objects[testCluster+"|application|acme|web"] = object(withLabel(appDoc("web", "acme", 1), intent.BootstrapOwnedLabel, "true"))
		}, 422, "invalid-application"},
		{"main cannot be read", agent("developer"), ok, func(r *rig) { r.readErr = fmt.Errorf("%w: down", gitwrite.ErrUnavailable) }, 503, "git-unavailable"},
		{"a Blueprint whose configSchema is not a schema", agent("developer"), ok, func(r *rig) {
			r.cache.objects[testCluster+"|blueprint||bp-wordpress"] = blueprint(map[string]any{"type": "no-such-type"})
		}, 502, "blueprint-schema-malformed"},
		// Git refuses or fails the commit: the intent refusal, nothing kept.
		{"Git refuses the commit as a conflict", agent("developer"), ok, func(r *rig) {
			r.commitErr = &gitwrite.ConflictError{Path: "intent/applications/site.yaml", Want: "a1", Current: "b2"}
		}, 409, "conflict"},
		{"Git is unavailable at the commit", agent("developer"), ok, func(r *rig) { r.commitErr = fmt.Errorf("%w: down", gitwrite.ErrUnavailable) }, 503, "git-unavailable"},
		{"Git fails the commit with any error", agent("developer"), ok, func(r *rig) { r.commitErr = errors.New("boom") }, 500, "intent-failed"},
		// The order: two checks break, the earlier answers.
		{"order: no session and a body not JSON", nil, "{", nil, 401, "unauthorized"},
		{"order: no Organization and an agent of tier viewer", &auth.Claims{Sub: "u", Typ: "agent", Tier: "viewer"}, ok, nil, 403, "organization-required"},
		{"order: an agent of tier viewer and a body not JSON", agent("viewer"), "{", nil, 403, "tier-forbidden"},
		{"order: a blank title and a path outside the Applications", agent("developer"), reqBody(" ", "", File{Path: "intent/blueprints/site.yaml", Content: appDoc("site", "acme", 2)}), nil, 400, "invalid-body"},
		{"order: a bad Application in the first file and a bad path in the second", agent("developer"), reqBody("t", "", File{Path: "intent/applications/site.yaml", Content: appDoc("web", "acme", 2)}, File{Path: "intent/x.yaml", Content: appDoc("x", "acme", 2)}), nil, 422, "invalid-path"},
		{"order: a bad Application and intent not synced", agent("developer"), reqBody("t", "", File{Path: "intent/applications/site.yaml", Content: appDoc("site", "globex", 2)}), func(r *rig) { r.depsErr = intent.ErrNotReady }, 422, "invalid-application"},
		{"order: intent not synced and parameters that break the schema", agent("developer"), reqBody("t", "", site(9)), func(r *rig) { r.depsErr = intent.ErrNotReady }, 503, "intent-not-ready"},
		{"order: a platform Application in main and parameters that break the schema", agent("developer"), reqBody("t", "", site(9)), func(r *rig) {
			r.git.Put(intent.TenantRepo("acme"), "intent/applications/site.yaml", []byte(withLabel(appDoc("site", "acme", 1), intent.BootstrapOwnedLabel, "true")))
		}, 422, "invalid-application"},
		{"order: parameters that break the schema and no lister", agent("developer"), reqBody("t", "", site(9)), func(r *rig) { r.route.proposals = nil }, 422, "schema-invalid"},
		{"order: the lister fails and an open proposal changes the path", agent("developer"), ok, func(r *rig) { r.lister.open, r.lister.err = open, errors.New("boom") }, 503, "git-unavailable"},
		{"order: an open proposal changes the path and the files equal main", agent("developer"), ok, func(r *rig) { r.lister.open = open; putSame(r, 2) }, 409, "proposal-open"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			if tc.setup != nil {
				tc.setup(r)
			}
			rec := call(r.route, tc.claims, tc.body)
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d; body %s", rec.Code, tc.status, rec.Body.String())
			}
			m := decodeMap(t, rec)
			if m["error"] != tc.code {
				t.Fatalf("error %v, want %q; body %s", m["error"], tc.code, rec.Body.String())
			}
			if msg, _ := m["message"].(string); strings.TrimSpace(msg) == "" {
				t.Fatalf("no message: %s", rec.Body.String())
			}
			if n := len(r.git.Commits()); n != 0 {
				t.Fatalf("%d commits after a refusal, want 0", n)
			}
			if rec.Header().Get("Catalyst-Change-Id") != "" {
				t.Fatalf("a refusal carries a change id")
			}
			if tc.code == "proposal-open" && m["url"] != open[0].URL {
				t.Fatalf("url %v, want %q", m["url"], open[0].URL)
			}
		})
	}
}

// TestHandleCreateNoChange: files equal to main's are refused and nothing is
// committed or opened.
func TestHandleCreateNoChange(t *testing.T) {
	r := newRig(t)
	putSame(r, 2)
	rec := call(r.route, agent("developer"), reqBody("Same again", "", site(2)))
	if rec.Code != http.StatusUnprocessableEntity || decodeMap(t, rec)["error"] != "no-change" {
		t.Fatalf("status %d body %s, want 422 no-change", rec.Code, rec.Body.String())
	}
	if n := len(r.git.Commits()); n != 0 {
		t.Fatalf("%d commits, want 0", n)
	}
	// The same file with another replica count is a change.
	rec = call(r.route, agent("developer"), reqBody("Raise", "", site(3)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d body %s, want 202", rec.Code, rec.Body.String())
	}
}

// TestAProposalIsJudgedAgainstTheFile: a setting the Blueprint does not name
// stays when main holds it and the proposal leaves it alone; changed or new it
// is refused by its name.
func TestAProposalIsJudgedAgainstTheFile(t *testing.T) {
	with := func(replicas int, setting string) File {
		f := site(replicas)
		f.Content += "    " + setting + "\n"
		return f
	}
	for name, tc := range map[string]struct {
		file   File
		status int
	}{
		"left alone beside a change": {with(3, "colour: blue"), http.StatusAccepted},
		"changed":                    {with(2, "colour: red"), http.StatusUnprocessableEntity},
		"another case":               {with(2, "Colour: blue"), http.StatusUnprocessableEntity},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			b, err := intent.Serialize(object(with(2, "colour: blue").Content))
			if err != nil {
				t.Fatal(err)
			}
			r.git.Put(intent.TenantRepo("acme"), "intent/applications/site.yaml", b)
			rec := call(r.route, agent("developer"), reqBody("Change", "", tc.file))
			if rec.Code != tc.status {
				t.Fatalf("status %d body %s, want %d", rec.Code, rec.Body.String(), tc.status)
			}
			if tc.status != http.StatusAccepted && !strings.Contains(strings.ToLower(rec.Body.String()), "colour") {
				t.Errorf("the refusal does not name the setting: %s", rec.Body.String())
			}
		})
	}
}

// TestHandleCreateProposes: an accepted proposal is one commit on branch
// change/<id> with an open pull request; main keeps what it held.
func TestHandleCreateProposes(t *testing.T) {
	web := File{Path: "intent/applications/web.yaml", Content: appDoc("web", "acme", 1)}
	other := []Proposal{{URL: "https://gitea.example.invalid/acme/catalyst-tenant/pulls/3", Branch: "change/01H", Paths: []string{"intent/applications/blog.yaml"}}}
	cases := []struct {
		name       string
		claims     *auth.Claims
		title      string
		desc       string
		files      []File
		open       []Proposal
		proposedBy string
		descLine   string // "" when the trailer is absent
		author     string // "" for the robot
	}{
		{"agent of tier developer", agent("developer"), "Raise the replicas of site", "Load is high:\n  raise replicas\tto 3.", []File{site(3)}, nil, "agent fixer", "Load is high: raise replicas to 3.", ""},
		{"agent with the tier in upper case", agent(" Developer "), "Raise", "", []File{site(3)}, nil, "agent fixer", "", ""},
		{"person of tier developer", person("developer"), "Raise", "", []File{site(3)}, nil, "dev@acme.example", "", "dev@acme.example"},
		{"person with a blank description", person("operator"), "Raise", " \n\t ", []File{site(3)}, nil, "dev@acme.example", "", "dev@acme.example"},
		{"person of the Organization admin tier", person(auth.OrgScopedTier), "Raise", "", []File{site(3)}, nil, "dev@acme.example", "", "dev@acme.example"},
		{"person of tier viewer with a developer realm role", person("viewer", "catalyst-developer"), "Raise", "", []File{site(3)}, nil, "dev@acme.example", "", "dev@acme.example"},
		{"person without e-mail", &auth.Claims{Sub: "user-7", Org: "acme", Tier: "owner"}, "Raise", "", []File{site(3)}, nil, "user-7", "", ""},
		{"Organization in upper case with spaces", func() *auth.Claims { cl := agent("developer"); cl.Org = " ACME "; return cl }(), "Raise", "", []File{site(3)}, nil, "agent fixer", "", ""},
		{"title of 72 characters", agent("developer"), strings.Repeat("t", 72), "", []File{site(3)}, nil, "agent fixer", "", ""},
		{"two files and an open proposal on another path", agent("developer"), "Two", "d", []File{site(3), web}, other, "agent fixer", "d", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.lister.open = tc.open
			rec := call(r.route, tc.claims, reqBody(tc.title, tc.desc, tc.files...))
			if rec.Code != http.StatusAccepted {
				t.Fatalf("status %d, want 202; body %s", rec.Code, rec.Body.String())
			}
			var resp Response
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if len(resp.ChangeID) != 26 || rec.Header().Get("Catalyst-Change-Id") != resp.ChangeID {
				t.Fatalf("change id %q, header %q", resp.ChangeID, rec.Header().Get("Catalyst-Change-Id"))
			}
			want := Response{ChangeID: resp.ChangeID, PullRequestURL: "https://gitea.double.invalid/acme/catalyst-tenant/pulls/1", Branch: "change/" + resp.ChangeID, State: "awaiting-approval"}
			if resp != want {
				t.Fatalf("response %+v, want %+v", resp, want)
			}
			if r.depsOrg != "acme" || r.lister.org != "acme" || r.lister.calls != 1 {
				t.Fatalf("deps org %q, lister org %q calls %d", r.depsOrg, r.lister.org, r.lister.calls)
			}
			commits := r.git.Commits()
			if len(commits) != 1 {
				t.Fatalf("%d commits, want 1", len(commits))
			}
			c := commits[0]
			if base := intent.TenantRepo("acme"); c.Repo.Owner != base.Owner || c.Repo.Name != base.Name || c.Repo.Branch != "change/"+resp.ChangeID {
				t.Fatalf("repo %+v, want %s/%s on change/%s", c.Repo, base.Owner, base.Name, resp.ChangeID)
			}
			var paths []string
			for _, f := range tc.files {
				paths = append(paths, f.Path)
			}
			if !reflect.DeepEqual(c.Paths, paths) {
				t.Fatalf("paths %v, want %v", c.Paths, paths)
			}
			lines := strings.Split(c.Message, "\n")
			if lines[0] != tc.title {
				t.Fatalf("summary %q, want %q", lines[0], tc.title)
			}
			has := map[string]bool{}
			for _, l := range lines {
				has[l] = true
			}
			for _, l := range []string{"Change-Id: " + resp.ChangeID, "Proposed-By: " + tc.proposedBy} {
				if !has[l] {
					t.Fatalf("message lacks %q:\n%s", l, c.Message)
				}
			}
			if got := strings.Count(c.Message, "Proposal-Description:"); (tc.descLine == "" && got != 0) || (tc.descLine != "" && !has["Proposal-Description: "+tc.descLine]) {
				t.Fatalf("description trailer, want %q:\n%s", tc.descLine, c.Message)
			}
			if tc.author == "" {
				if !strings.HasSuffix(c.Author.Email, "@"+fake.RobotDomain) {
					t.Fatalf("author %+v, want the robot", c.Author)
				}
			} else if c.Author.Email != tc.author {
				t.Fatalf("author %+v, want %q", c.Author, tc.author)
			}
			for _, p := range paths {
				_, _, err := r.git.Read(context.Background(), gitwrite.OrgIntent("acme"), intent.TenantRepo("acme"), p)
				if !errors.Is(err, gitwrite.ErrNotFound) {
					t.Fatalf("main holds %s after a proposal: err %v", p, err)
				}
			}
		})
	}
}

func TestOneLine(t *testing.T) {
	for in, want := range map[string]string{"": "", " a \n b\t\tc ": "a b c", "\r\n": "", "x": "x"} {
		if got := oneLine(in); got != want {
			t.Errorf("oneLine(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestAnAgentProposesForItsOwnEnvironmentOnly: the token of an agent without a
// person that names an Environment proposes changes of that Environment's
// Applications only, as the file says it, as main holds it and as it runs. Each
// refusal leaves Git without a commit and one line in the log with the token's
// identifier. A token that names none proposes as before; a person merges it.
func TestAnAgentProposesForItsOwnEnvironmentOnly(t *testing.T) {
	in := func(environment string) *auth.Claims {
		cl := agent("developer")
		cl.Environment, cl.TokenID = environment, "jti-7"
		return cl
	}
	elsewhere := strings.Replace(appDoc("site", "acme", 1), "environmentRef: acme-prod", "environmentRef: acme-dev", 1)
	mainElsewhere := func(r *rig) {
		r.git.Put(intent.TenantRepo("acme"), "intent/applications/site.yaml", []byte(elsewhere))
	}
	for _, c := range []struct {
		name   string
		claims *auth.Claims
		body   string
		setup  func(r *rig)
		status int
	}{
		{"its own", in("acme-prod"), reqBody("Raise", "", site(3)), nil, 202},
		{"no Environment named", in(""), reqBody("Raise", "", site(3)), nil, 202},
		{"another in the file", in("acme-dev"), reqBody("Raise", "", site(3)), nil, 403},
		{"none in the file", in("acme-prod"), reqBody("Raise", "", File{Path: "intent/applications/site.yaml", Content: strings.Replace(appDoc("site", "acme", 3), "  environmentRef: acme-prod\n", "", 1)}), nil, 403},
		{"another in the second file", in("acme-prod"), reqBody("Two", "", site(3), File{Path: "intent/applications/web.yaml", Content: strings.Replace(appDoc("web", "acme", 1), "acme-prod", "acme-dev", 1)}), nil, 403},
		{"another in main: the file would move it", in("acme-prod"), reqBody("Raise", "", site(3)), mainElsewhere, 403},
		{"another in main, no Environment named", in(""), reqBody("Raise", "", site(3)), mainElsewhere, 202},
		{"another where it runs", in("acme-prod"), reqBody("Raise", "", site(3)), func(r *rig) {
			r.cache.objects[testCluster+"|application|acme|site"] = object(elsewhere)
		}, 403},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			var lines bytes.Buffer
			r.route.log = slog.New(slog.NewTextHandler(&lines, nil))
			if c.setup != nil {
				c.setup(r)
			}
			rec := call(r.route, c.claims, c.body)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d; body %s", rec.Code, c.status, rec.Body.String())
			}
			if c.status != 403 {
				return
			}
			if m := decodeMap(t, rec); m["error"] != "outside-environment" || m["message"] == "" {
				t.Fatalf("body %s, want outside-environment", rec.Body.String())
			}
			if n := len(r.git.Commits()); n != 0 {
				t.Fatalf("%d commits after a refusal, want 0", n)
			}
			if strings.Count(lines.String(), "\n") != 1 || !strings.Contains(lines.String(), "tokenId=jti-7") {
				t.Fatalf("the log %q, want one line with the token's identifier", lines.String())
			}
		})
	}
}

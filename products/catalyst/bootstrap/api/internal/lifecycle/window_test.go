package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// winNow is the clock of every window test.
var winNow = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

func winPath(region string) string {
	return "clusters/" + kkFQDN + "/regions/" + region + "/" + BaseWorkspaceFile
}

// winSeed is a base Workspace as the hand-over commits it; open adds a window
// ending at 12:00 UTC.
func winSeed(open bool) []byte {
	policies, window := "  - Observe\n", ""
	if open {
		policies = "  - Observe\n  - Create\n  - Update\n  - LateInitialize\n"
		window = "    " + WindowAnnotation + ": \"2026-12-17T12:00:00Z\"\n"
	}
	return []byte("apiVersion: opentofu.m.upbound.io/v1beta1\nkind: Workspace\nmetadata:\n  annotations:\n" +
		"    catalyst.openova.io/change-id: seed\n    crossplane.io/external-name: sovereign-base\n" + window +
		"  labels:\n    app.kubernetes.io/managed-by: flux\n    compose.openova.io/workspace-class: base\n" +
		"  name: sovereign-base\n  namespace: catalyst-infra\nspec:\n  forProvider:\n    module: ./base\n    source: Inline\n" +
		"  managementPolicies:\n" + policies + "  providerConfigRef:\n    kind: ClusterProviderConfig\n    name: cloud\n")
}

func inPath(region string) string {
	return "clusters/" + kkFQDN + "/regions/" + region + "/" + BaseInputsFile
}

// inSeed is the plain inputs file of a region as the hand-over commits it.
func inSeed(region string) []byte {
	return []byte("apiVersion: v1\ndata:\n  inputs.auto.tfvars.json: '{\"flavor\":\"s6.large\",\"node_count\":3,\"region\":\"" + region +
		"\",\"zones\":[\"a\"]}'\nkind: ConfigMap\nmetadata:\n  annotations:\n    catalyst.openova.io/change-id: seed\n" +
		"    kustomize.toolkit.fluxcd.io/substitute: disabled\n  labels:\n    app.kubernetes.io/managed-by: flux\n" +
		"  name: sovereign-base-inputs\n  namespace: catalyst-infra\n")
}

// winUnit is a unit Workspace beside the base one in alpha: no request of
// the window ever writes it.
func winUnit() (string, []byte) {
	return "clusters/" + kkFQDN + "/regions/alpha/platform/root/workspace-unit-web.yaml",
		[]byte(strings.NewReplacer("workspace-class: base", "workspace-class: unit", "sovereign-base", "unit-web").Replace(string(winSeed(false))))
}

// winWriter seeds the base Workspace and the inputs file of alpha and beta,
// open as given, a unit Workspace in alpha, and a region gamma that holds no
// base Workspace.
func winWriter(t *testing.T, alphaOpen, betaOpen bool) *fake.Writer {
	w := fake.New()
	t.Cleanup(w.Close)
	w.Put(FleetRepo, winPath("alpha"), winSeed(alphaOpen))
	w.Put(FleetRepo, winPath("beta"), winSeed(betaOpen))
	w.Put(FleetRepo, inPath("alpha"), inSeed("alpha"))
	w.Put(FleetRepo, inPath("beta"), inSeed("beta"))
	unitPath, unit := winUnit()
	w.Put(FleetRepo, unitPath, unit)
	w.Put(FleetRepo, kkPath("gamma"), kkSeed("gamma"))
	return w
}

// winReady is the reader of an API in region self: its base Workspace is
// ready, and every read is recorded in asked.
func winReady(self string, asked *[]string) func(context.Context) (string, bool, string, error) {
	return func(context.Context) (string, bool, string, error) {
		*asked = append(*asked, self)
		return self, true, "", nil
	}
}

func winRoute(g gitwrite.Writer) *WindowRoute {
	var asked []string
	return &WindowRoute{Git: g, FQDN: kkFQDN, Now: func() time.Time { return winNow }, Ready: winReady("alpha", &asked)}
}

func winDo(t *testing.T, route *WindowRoute, method string, claims *auth.Claims, body string) *httptest.ResponseRecorder {
	t.Helper()
	router := chi.NewRouter()
	router.Post("/api/v1/sovereign/infrastructure/base/window", route.Open)
	router.Delete("/api/v1/sovereign/infrastructure/base/window", route.Close)
	req := httptest.NewRequest(method, "/api/v1/sovereign/infrastructure/base/window", strings.NewReader(body))
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// winDoc is the part of a committed base Workspace the window changes.
type winDoc struct {
	Metadata struct {
		Annotations map[string]string `json:"annotations"`
		Labels      map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		ManagementPolicies []string          `json:"managementPolicies"`
		ProviderConfigRef  map[string]string `json:"providerConfigRef"`
	} `json:"spec"`
}

func winRead(t *testing.T, w *fake.Writer, region string) winDoc {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, winPath(region))
	if err != nil {
		t.Fatalf("read %s: %v", region, err)
	}
	var d winDoc
	if err := yaml.Unmarshal(b, &d); err != nil {
		t.Fatalf("parse %s: %v", region, err)
	}
	return d
}

// winAccepted checks a 202 against the one commit it made.
func winAccepted(t *testing.T, w *fake.Writer, rec *httptest.ResponseRecorder, paths []string, summary string) fake.Commit {
	t.Helper()
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	commits := w.Commits()
	if len(commits) != 1 {
		t.Fatalf("%d commits, want 1", len(commits))
	}
	c := commits[0]
	if !reflect.DeepEqual(c.Paths, paths) {
		t.Fatalf("commit paths %v, want %v", c.Paths, paths)
	}
	if c.Author.Email != kkOwner.Email || !strings.HasPrefix(c.Message, summary+"\n") || !strings.HasSuffix(c.Message, "\nRequested-Via: api") {
		t.Fatalf("author %v, message %q", c.Author, c.Message)
	}
	var resp struct {
		Commit string   `json:"commit"`
		Paths  []string `json:"paths"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Commit != c.SHA || !reflect.DeepEqual(resp.Paths, paths) {
		t.Fatalf("response %s (%v), want commit %s and paths %v", rec.Body, err, c.SHA, paths)
	}
	return c
}

// The end is read in any offset, kept in UTC to the second, and every region
// holding the base Workspace changes in one commit; the rest of the document
// stays as the hand-over wrote it.
func TestWindowOpenCommitsEveryBase(t *testing.T) {
	w := winWriter(t, false, false)
	rec := winDo(t, winRoute(w), http.MethodPost, kkOwner, `{"until":"2026-12-17T18:30:00.9+04:00"}`)
	c := winAccepted(t, w, rec, []string{winPath("alpha"), winPath("beta")}, "base-window: open until 2026-12-17T14:30:00Z")
	for _, region := range []string{"alpha", "beta"} {
		d := winRead(t, w, region)
		if !reflect.DeepEqual(d.Spec.ManagementPolicies, []string{"Observe", "Create", "Update", "LateInitialize"}) {
			t.Fatalf("%s managementPolicies %v", region, d.Spec.ManagementPolicies)
		}
		a := d.Metadata.Annotations
		if a[WindowAnnotation] != "2026-12-17T14:30:00Z" || a["crossplane.io/external-name"] != "sovereign-base" {
			t.Fatalf("%s annotations %v", region, a)
		}
		if a["catalyst.openova.io/change-id"] == "seed" || !strings.Contains(c.Message, "\nChange-Id: "+a["catalyst.openova.io/change-id"]+"\n") {
			t.Fatalf("%s change-id %q is not the Change-Id of the commit:\n%s", region, a["catalyst.openova.io/change-id"], c.Message)
		}
		if d.Metadata.Labels["app.kubernetes.io/managed-by"] != "flux" || d.Spec.ProviderConfigRef["name"] != "cloud" {
			t.Fatalf("%s lost a field of the hand-over: %+v", region, d)
		}
	}
}

// Eight hours ahead is the longest window.
func TestWindowOpenEightHours(t *testing.T) {
	w := winWriter(t, false, true)
	rec := winDo(t, winRoute(w), http.MethodPost, kkOwner, `{"until":"2026-12-17T18:00:00Z"}`)
	winAccepted(t, w, rec, []string{winPath("alpha"), winPath("beta")}, "base-window: open until 2026-12-17T18:00:00Z")
	if d := winRead(t, w, "beta"); d.Metadata.Annotations[WindowAnnotation] != "2026-12-17T18:00:00Z" {
		t.Fatalf("an open window is not moved: %v", d.Metadata.Annotations)
	}
}

// winInputs reads the inputs of a region's inputs file and its change id.
func winInputs(t *testing.T, w *fake.Writer, region string) (map[string]interface{}, string) {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, inPath(region))
	if err != nil {
		t.Fatalf("read %s: %v", region, err)
	}
	var d struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(b, &d); err != nil {
		t.Fatalf("parse %s: %v", region, err)
	}
	if d.Metadata.Annotations["kustomize.toolkit.fluxcd.io/substitute"] != "disabled" {
		t.Fatalf("%s lost an annotation of the hand-over: %v", region, d.Metadata.Annotations)
	}
	var vars map[string]interface{}
	if err := json.Unmarshal([]byte(d.Data["inputs.auto.tfvars.json"]), &vars); err != nil {
		t.Fatalf("%s inputs: %v", region, err)
	}
	return vars, d.Metadata.Annotations["catalyst.openova.io/change-id"]
}

// The scenario of a window: open it changing inputs of the base Workspace,
// in the same commit as the Workspace of each region, then close it in every
// region with one read of this API's own region; the inputs stay as changed,
// the Workspace observes again, and the unit Workspace beside it is never
// written.
func TestWindowInputsOpenThenClose(t *testing.T) {
	w := winWriter(t, false, false)
	_, unitBefore := winUnit()
	rec := winDo(t, winRoute(w), http.MethodPost, kkOwner, `{"until":"2026-12-17T12:00:00Z","inputs":{"node_count":5,"flavor":"s7.large"}}`)
	c := winAccepted(t, w, rec, []string{winPath("alpha"), inPath("alpha"), winPath("beta"), inPath("beta")},
		"base-window: open until 2026-12-17T12:00:00Z, inputs flavor, node_count")
	for _, region := range []string{"alpha", "beta"} {
		vars, id := winInputs(t, w, region)
		want := map[string]interface{}{"flavor": "s7.large", "node_count": float64(5), "region": region, "zones": []interface{}{"a"}}
		if !reflect.DeepEqual(vars, want) {
			t.Fatalf("%s inputs %v, want %v", region, vars, want)
		}
		if id == "seed" || id != winRead(t, w, region).Metadata.Annotations["catalyst.openova.io/change-id"] || !strings.Contains(c.Message, "\nChange-Id: "+id+"\n") {
			t.Fatalf("%s inputs change-id %q is not the Change-Id of the commit:\n%s", region, id, c.Message)
		}
	}
	closer := winRoute(w)
	var asked []string
	closer.Ready = winReady("alpha", &asked)
	rec = winDo(t, closer, http.MethodDelete, kkOwner, "")
	if commits := w.Commits(); rec.Code != http.StatusAccepted || len(commits) != 2 ||
		!reflect.DeepEqual(commits[1].Paths, []string{winPath("alpha"), winPath("beta")}) || !strings.HasPrefix(commits[1].Message, "base-window: close\n") {
		t.Fatalf("close: status %d body %s, commits %+v", rec.Code, rec.Body, commits)
	}
	if !reflect.DeepEqual(asked, []string{"alpha"}) {
		t.Fatalf("close read %v, want one read of this region, alpha", asked)
	}
	for _, region := range []string{"alpha", "beta"} {
		if d := winRead(t, w, region); !reflect.DeepEqual(d.Spec.ManagementPolicies, []string{"Observe"}) || d.Metadata.Annotations[WindowAnnotation] != "" {
			t.Fatalf("%s after close: %+v", region, d)
		}
		if vars, _ := winInputs(t, w, region); vars["flavor"] != "s7.large" || vars["node_count"] != float64(5) {
			t.Fatalf("%s inputs after close %v", region, vars)
		}
	}
	unitPath, _ := winUnit()
	if b, _, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, unitPath); err != nil || string(b) != string(unitBefore) {
		t.Fatalf("the unit Workspace changed (%v):\n%s", err, b)
	}
}

// No inputs, or an empty object, leaves every inputs file as it is. A
// variable the file holds as null has no type yet and takes a value of any.
func TestWindowOpenNoInputs(t *testing.T) {
	w := winWriter(t, false, false)
	rec := winDo(t, winRoute(w), http.MethodPost, kkOwner, `{"until":"2026-12-17T12:00:00Z","inputs":{}}`)
	winAccepted(t, w, rec, []string{winPath("alpha"), winPath("beta")}, "base-window: open until 2026-12-17T12:00:00Z")
	if vars, id := winInputs(t, w, "alpha"); id != "seed" || vars["flavor"] != "s6.large" {
		t.Fatalf("inputs %v change-id %q, want the seed", vars, id)
	}

	w = winWriter(t, false, false)
	for _, region := range []string{"alpha", "beta"} {
		w.Put(FleetRepo, inPath(region), []byte(strings.Replace(string(inSeed(region)), `"zones":["a"]`, `"zones":null`, 1)))
	}
	rec = winDo(t, winRoute(w), http.MethodPost, kkOwner, `{"until":"2026-12-17T12:00:00Z","inputs":{"zones":["a","b"]}}`)
	winAccepted(t, w, rec, []string{winPath("alpha"), inPath("alpha"), winPath("beta"), inPath("beta")}, "base-window: open until 2026-12-17T12:00:00Z, inputs zones")
	for _, region := range []string{"alpha", "beta"} {
		if vars, _ := winInputs(t, w, region); !reflect.DeepEqual(vars["zones"], []interface{}{"a", "b"}) || vars["region"] != region {
			t.Fatalf("%s: a variable null in every region set to %v, want [a b]; region %v", region, vars["zones"], vars["region"])
		}
	}
}

// winInputsWith is the inputs file of a region with one variable's JSON
// replaced as written.
func winInputsWith(region, from, to string) []byte {
	return []byte(strings.Replace(string(inSeed(region)), from, to, 1))
}

// A variable whose current value differs between the regions (the region's
// own name in the hand-over, a value one region holds and another holds as
// null, or a variable one region holds and another does not) is refused with
// its own code, naming it, and nothing is committed, also not a variable
// beside it whose value is equal.
func TestWindowInputsPerRegion(t *testing.T) {
	cases := []struct {
		name, alpha, beta, inputs, variable string
	}{
		{"the region's own name", "", "", `{"region":"alpha"}`, "region"},
		{"beside an equal variable", "", "", `{"flavor":"s7.large","region":"west"}`, "region"},
		{"null in the first region only", `"zones":null`, "", `{"zones":["a","b"]}`, "zones"},
		{"null in the second region only", "", `"zones":null`, `{"zones":["a","b"]}`, "zones"},
		{"another value of the same type", "", `"zones":["b"]`, `{"zones":["a","b"]}`, "zones"},
		{"held by the first region only", `"zones":["a"],"extra":1`, "", `{"extra":2}`, "extra"},
		{"held by the second region only", "", `"zones":["a"],"extra":null`, `{"extra":2}`, "extra"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := winWriter(t, false, false)
			if tc.alpha != "" {
				w.Put(FleetRepo, inPath("alpha"), winInputsWith("alpha", `"zones":["a"]`, tc.alpha))
			}
			if tc.beta != "" {
				w.Put(FleetRepo, inPath("beta"), winInputsWith("beta", `"zones":["a"]`, tc.beta))
			}
			rec := winDo(t, winRoute(w), http.MethodPost, kkOwner, `{"until":"2026-12-17T12:00:00Z","inputs":`+tc.inputs+`}`)
			var got map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			if rec.Code != http.StatusBadRequest || got["error"] != "per-region-input" || got["field"] != "inputs" ||
				!strings.HasPrefix(got["detail"], tc.variable+" differs per region (alpha and beta)") ||
				!strings.Contains(got["detail"], "is not changed through this route") || len(w.Commits()) != 0 {
				t.Fatalf("status %d body %s, %d commits; want 400 per-region-input naming %s and no commit", rec.Code, rec.Body, len(w.Commits()), tc.variable)
			}
		})
	}
}

// Equal is equal as a JSON value: a list spelled with other spacing and an
// object with its keys in another order are the same in both regions, so the
// variable is changed in both.
func TestWindowInputsEqualOtherSpelling(t *testing.T) {
	w := winWriter(t, false, false)
	w.Put(FleetRepo, inPath("beta"), winInputsWith("beta", `"zones":["a"]`, `"zones": [ "a" ]`))
	rec := winDo(t, winRoute(w), http.MethodPost, kkOwner, `{"until":"2026-12-17T12:00:00Z","inputs":{"zones":["c"]}}`)
	winAccepted(t, w, rec, []string{winPath("alpha"), inPath("alpha"), winPath("beta"), inPath("beta")}, "base-window: open until 2026-12-17T12:00:00Z, inputs zones")
	for _, region := range []string{"alpha", "beta"} {
		if vars, _ := winInputs(t, w, region); !reflect.DeepEqual(vars["zones"], []interface{}{"c"}) {
			t.Fatalf("%s zones %v, want [c]", region, vars["zones"])
		}
	}
}

// sameValue compares JSON values, never their bytes, and never rounds.
func TestSameValue(t *testing.T) {
	cases := []struct {
		a, b string
		same bool
	}{
		{`["a"]`, ` [ "a" ] `, true},
		{`{"a":1,"b":[2]}`, `{"b":[2],"a":1}`, true},
		{`null`, `null`, true},
		{`null`, `[]`, false},
		{`"a"`, `"b"`, false},
		{`3`, `3.0`, false},
		{`9007199254740993`, `9007199254740992`, false},
		{`x`, `x`, false},
		{`x`, `null`, false},
		{`null`, `x`, false},
	}
	for _, tc := range cases {
		if got := sameValue(json.RawMessage(tc.a), json.RawMessage(tc.b)); got != tc.same {
			t.Errorf("sameValue(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.same)
		}
	}
}

// An inputs file the request cannot change is refused before any commit.
func TestWindowInputsRepositoryRefusals(t *testing.T) {
	seed := string(inSeed("beta"))
	cases := []struct {
		name    string
		beta    []byte
		errCode string
	}{
		{"no inputs file", nil, "no-inputs"},
		{"not YAML", []byte("data: [\n"), "bad-document"},
		{"another object", []byte(strings.Replace(seed, "name: sovereign-base-inputs", "name: sovereign-base-facts", 1)), "bad-document"},
		{"another apiVersion", []byte(strings.Replace(seed, "apiVersion: v1", "apiVersion: v2", 1)), "bad-document"},
		{"another kind", []byte(strings.Replace(seed, "kind: ConfigMap", "kind: Secret", 1)), "bad-document"},
		{"another namespace", []byte(strings.Replace(seed, "namespace: catalyst-infra", "namespace: default", 1)), "bad-document"},
		{"inputs not JSON", []byte(strings.Replace(seed, "'{", "'[", 1)), "bad-document"},
		{"no inputs", []byte(strings.Replace(seed, "inputs.auto.tfvars.json", "facts.json", 1)), "bad-document"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := fake.New()
			t.Cleanup(w.Close)
			w.Put(FleetRepo, winPath("alpha"), winSeed(false))
			w.Put(FleetRepo, inPath("alpha"), inSeed("alpha"))
			w.Put(FleetRepo, winPath("beta"), winSeed(false))
			if tc.beta != nil {
				w.Put(FleetRepo, inPath("beta"), tc.beta)
			}
			rec := winDo(t, winRoute(w), http.MethodPost, kkOwner, `{"until":"2026-12-17T12:00:00Z","inputs":{"flavor":"s7.large"}}`)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"`+tc.errCode+`"`) || len(w.Commits()) != 0 {
				t.Fatalf("status %d body %s, %d commits; want 409 %s and no commit", rec.Code, rec.Body, len(w.Commits()), tc.errCode)
			}
		})
	}
}

// Every refusal answers its code and error, and commits nothing.
func TestWindowRefusals(t *testing.T) {
	admin := &auth.Claims{Email: "admin@example.test", Tier: "admin"}
	cases := []struct {
		name, method, body string
		claims             *auth.Claims
		code               int
		errCode, field     string
	}{
		{"open, no session", http.MethodPost, `{"until":"2026-12-17T12:00:00Z"}`, nil, 403, "forbidden", ""},
		{"open, tier admin", http.MethodPost, `{"until":"2026-12-17T12:00:00Z"}`, admin, 403, "forbidden", ""},
		{"close, no session", http.MethodDelete, "", nil, 403, "forbidden", ""},
		{"close, tier admin", http.MethodDelete, "", admin, 403, "forbidden", ""},
		{"not JSON", http.MethodPost, `until=tomorrow`, kkOwner, 400, "bad-body", ""},
		{"two JSON values", http.MethodPost, `{"until":"2026-12-17T12:00:00Z"} {}`, kkOwner, 400, "bad-body", ""},
		{"data after the object", http.MethodPost, `{"until":"2026-12-17T12:00:00Z"}x`, kkOwner, 400, "bad-body", ""},
		{"unknown field", http.MethodPost, `{"until":"2026-12-17T12:00:00Z","force":true}`, kkOwner, 400, "bad-body", ""},
		{"inputs not an object", http.MethodPost, `{"until":"2026-12-17T12:00:00Z","inputs":["flavor"]}`, kkOwner, 400, "bad-body", ""},
		{"input not a variable", http.MethodPost, `{"until":"2026-12-17T12:00:00Z","inputs":{"flavor":"s7.large","ssh_private_key":"x"}}`, kkOwner, 400, "bad-input", "inputs"},
		{"input of another type", http.MethodPost, `{"until":"2026-12-17T12:00:00Z","inputs":{"node_count":"five"}}`, kkOwner, 400, "bad-input", "inputs"},
		{"input null", http.MethodPost, `{"until":"2026-12-17T12:00:00Z","inputs":{"zones":null}}`, kkOwner, 400, "bad-input", "inputs"},
		{"inputs past end", http.MethodPost, `{"until":"2026-12-17T09:00:00Z","inputs":{"flavor":"s7.large"}}`, kkOwner, 400, "bad-until", "until"},
		{"not a time", http.MethodPost, `{"until":"tomorrow"}`, kkOwner, 400, "bad-until", "until"},
		{"no until", http.MethodPost, `{}`, kkOwner, 400, "bad-until", "until"},
		{"past", http.MethodPost, `{"until":"2026-12-17T09:59:59Z"}`, kkOwner, 400, "bad-until", "until"},
		{"now", http.MethodPost, `{"until":"2026-12-17T10:00:00.5Z"}`, kkOwner, 400, "bad-until", "until"},
		{"over eight hours", http.MethodPost, `{"until":"2026-12-17T18:00:01Z"}`, kkOwner, 400, "bad-until", "until"},
		{"over eight hours, offset", http.MethodPost, `{"until":"2026-12-17T20:00:01+02:00"}`, kkOwner, 400, "bad-until", "until"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := winWriter(t, true, false)
			rec := winDo(t, winRoute(w), tc.method, tc.claims, tc.body)
			var got map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			if rec.Code != tc.code || got["error"] != tc.errCode || got["field"] != tc.field {
				t.Fatalf("status %d body %s, want %d error %q field %q", rec.Code, rec.Body, tc.code, tc.errCode, tc.field)
			}
			if c := w.Commits(); len(c) != 0 {
				t.Fatalf("%d commits after a refusal", len(c))
			}
		})
	}
}

// A name that is not a variable of the inputs file is refused as such, for
// any value, and never added to the file.
func TestWindowInputNotAVariable(t *testing.T) {
	for _, value := range []string{`"x"`, `null`, `5`} {
		w := winWriter(t, false, false)
		rec := winDo(t, winRoute(w), http.MethodPost, kkOwner, `{"until":"2026-12-17T12:00:00Z","inputs":{"ssh_private_key":`+value+`}}`)
		var got map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if rec.Code != http.StatusBadRequest || got["error"] != "bad-input" || !strings.Contains(got["detail"], "ssh_private_key is not a variable") || len(w.Commits()) != 0 {
			t.Fatalf("value %s: status %d body %s, %d commits; want 400 bad-input naming ssh_private_key and no commit", value, rec.Code, rec.Body, len(w.Commits()))
		}
	}
}

// A repository without a usable base Workspace is refused before any commit.
func TestWindowRepositoryRefusals(t *testing.T) {
	cases := []struct {
		name    string
		files   map[string][]byte
		errCode string
	}{
		{"no region", nil, "no-region"},
		{"no base Workspace", map[string][]byte{kkPath("alpha"): kkSeed("alpha")}, "no-base-workspace"},
		{"not YAML", map[string][]byte{winPath("alpha"): []byte("kind: [\n")}, "bad-document"},
		{"another object", map[string][]byte{winPath("alpha"): []byte(strings.Replace(string(winSeed(false)), "\n  name: sovereign-base", "\n  name: sovereign-unit", 1))}, "bad-document"},
		{"a unit Workspace", map[string][]byte{winPath("alpha"): []byte(strings.Replace(string(winSeed(false)), "workspace-class: base", "workspace-class: unit", 1))}, "bad-document"},
		{"another apiVersion", map[string][]byte{winPath("alpha"): []byte(strings.Replace(string(winSeed(false)), "apiVersion: opentofu.m.upbound.io/v1beta1", "apiVersion: opentofu.m.upbound.io/v1alpha1", 1))}, "bad-document"},
		{"another kind", map[string][]byte{winPath("alpha"): []byte(strings.Replace(string(winSeed(false)), "kind: Workspace", "kind: Composition", 1))}, "bad-document"},
		{"another namespace", map[string][]byte{winPath("alpha"): []byte(strings.Replace(string(winSeed(false)), "namespace: catalyst-infra", "namespace: default", 1))}, "bad-document"},
		{"no spec", map[string][]byte{winPath("alpha"): []byte(string(winSeed(false))[:strings.Index(string(winSeed(false)), "spec:")])}, "bad-document"},
	}
	for _, tc := range cases {
		for _, method := range []string{http.MethodPost, http.MethodDelete} {
			t.Run(tc.name+" "+method, func(t *testing.T) {
				w := fake.New()
				t.Cleanup(w.Close)
				for p, b := range tc.files {
					w.Put(FleetRepo, p, b)
				}
				rec := winDo(t, winRoute(w), method, kkOwner, `{"until":"2026-12-17T12:00:00Z"}`)
				if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"`+tc.errCode+`"`) || len(w.Commits()) != 0 {
					t.Fatalf("status %d body %s, %d commits; want 409 %s and no commit", rec.Code, rec.Body, len(w.Commits()), tc.errCode)
				}
			})
		}
	}
}

func TestWindowGitUnreachable(t *testing.T) {
	for name, g := range map[string]gitwrite.Writer{"not configured": nil, "unreachable": downWriter{}} {
		for _, method := range []string{http.MethodPost, http.MethodDelete} {
			rec := winDo(t, winRoute(g), method, kkOwner, `{"until":"2026-12-17T12:00:00Z"}`)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s %s: status %d body %s, want 503", name, method, rec.Code, rec.Body)
			}
		}
	}
}

// winMovingWriter lets another writer change a file between the route's read
// and its commit.
type winMovingWriter struct {
	*fake.Writer
	path    string
	content []byte
}

func (m winMovingWriter) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	m.Put(FleetRepo, m.path, m.content)
	return m.Writer.Commit(ctx, c)
}

// A base Workspace or inputs file changed since it was read is not
// overwritten.
func TestWindowHeadMoved(t *testing.T) {
	for name, tc := range map[string]struct{ path, content, body string }{
		"base Workspace": {winPath("alpha"), string(winSeed(false)), `{"until":"2026-12-17T12:00:00Z"}`},
		"inputs file":    {inPath("beta"), string(inSeed("beta")), `{"until":"2026-12-17T12:00:00Z","inputs":{"flavor":"s7.large"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			w := winWriter(t, false, false)
			moved := winMovingWriter{w, tc.path, []byte(strings.Replace(tc.content, "change-id: seed", "change-id: moved", 1))}
			rec := winDo(t, winRoute(moved), http.MethodPost, kkOwner, tc.body)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"head-moved"`) || len(w.Commits()) != 0 {
				t.Fatalf("status %d body %s, %d commits; want 409 head-moved and no commit", rec.Code, rec.Body, len(w.Commits()))
			}
		})
	}
}

// Close writes only the regions whose window is open, and puts them back to
// [Observe] without the end. It reads once, the base Workspace of the API's
// own region, whichever region that is.
func TestWindowCloseOpenRegionsOnly(t *testing.T) {
	for _, self := range []string{"alpha", "beta"} {
		t.Run("API in "+self, func(t *testing.T) {
			w := winWriter(t, true, false)
			route := winRoute(w)
			var asked []string
			route.Ready = winReady(self, &asked)
			rec := winDo(t, route, http.MethodDelete, kkOwner, "")
			c := winAccepted(t, w, rec, []string{winPath("alpha")}, "base-window: close")
			if !reflect.DeepEqual(asked, []string{self}) {
				t.Fatalf("reads %v, want one read of %s", asked, self)
			}
			d := winRead(t, w, "alpha")
			if !reflect.DeepEqual(d.Spec.ManagementPolicies, []string{"Observe"}) {
				t.Fatalf("managementPolicies %v, want [Observe]", d.Spec.ManagementPolicies)
			}
			if _, ok := d.Metadata.Annotations[WindowAnnotation]; ok || !strings.Contains(c.Message, "\nChange-Id: "+d.Metadata.Annotations["catalyst.openova.io/change-id"]+"\n") {
				t.Fatalf("annotations %v after close, commit:\n%s", d.Metadata.Annotations, c.Message)
			}
		})
	}
}

// An end left behind on a Workspace that observes is a window to close too.
func TestWindowCloseEndOnly(t *testing.T) {
	w := fake.New()
	t.Cleanup(w.Close)
	w.Put(FleetRepo, winPath("alpha"), []byte(strings.Replace(string(winSeed(false)), "  labels:", "    "+WindowAnnotation+": \"2026-12-17T12:00:00Z\"\n  labels:", 1)))
	rec := winDo(t, winRoute(w), http.MethodDelete, kkOwner, "")
	winAccepted(t, w, rec, []string{winPath("alpha")}, "base-window: close")
	if d := winRead(t, w, "alpha"); d.Metadata.Annotations[WindowAnnotation] != "" {
		t.Fatalf("end kept: %v", d.Metadata.Annotations)
	}
}

// Close refuses while it cannot tell that the apply is done.
func TestWindowCloseRefusals(t *testing.T) {
	cases := []struct {
		name      string
		alphaOpen bool
		ready     func(context.Context) (string, bool, string, error)
		errCode   string
		detail    string
	}{
		{"no window", false, nil, "no-window", ""},
		{"no reader", true, nil, "ready-unknown", "this region's base Workspace cannot be read"},
		{"read failed", true, func(context.Context) (string, bool, string, error) {
			return "", false, "", errors.New("forbidden")
		}, "ready-unknown", "this region's base Workspace: forbidden"},
		{"applying", true, func(context.Context) (string, bool, string, error) {
			return "beta", false, "condition Ready is False (Creating)", nil
		}, "not-ready", "region beta: the base Workspace is not ready, condition Ready is False (Creating)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := winWriter(t, tc.alphaOpen, false)
			route := winRoute(w)
			route.Ready = tc.ready
			rec := winDo(t, route, http.MethodDelete, kkOwner, "")
			var got map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			if rec.Code != http.StatusConflict || got["error"] != tc.errCode || !strings.Contains(got["detail"], tc.detail) || len(w.Commits()) != 0 {
				t.Fatalf("status %d body %s, %d commits; want 409 %s and no commit", rec.Code, rec.Body, len(w.Commits()), tc.errCode)
			}
		})
	}
}

func TestBaseReady(t *testing.T) {
	cond := func(typ, status string, gen interface{}) map[string]interface{} {
		c := map[string]interface{}{"type": typ, "status": status, "reason": "R"}
		if gen != nil {
			c["observedGeneration"] = gen
		}
		return c
	}
	obj := func(gen interface{}, conds ...map[string]interface{}) map[string]interface{} {
		list := []interface{}{}
		for _, c := range conds {
			list = append(list, c)
		}
		meta := map[string]interface{}{"name": "sovereign-base"}
		if gen != nil {
			meta["generation"] = gen
		}
		return map[string]interface{}{"metadata": meta, "status": map[string]interface{}{"conditions": list}}
	}
	cases := []struct {
		name  string
		obj   map[string]interface{}
		ready bool
		why   string
	}{
		{"both true", obj(int64(3), cond("Synced", "True", int64(3)), cond("Ready", "True", int64(3))), true, ""},
		{"both true, JSON numbers", obj(float64(3), cond("Ready", "True", float64(3)), cond("Synced", "True", float64(3))), true, ""},
		{"no generations", obj(nil, cond("Ready", "True", nil), cond("Synced", "True", nil)), true, ""},
		{"no status", map[string]interface{}{"metadata": map[string]interface{}{}}, false, "condition Ready is not reported"},
		{"Synced missing", obj(int64(3), cond("Ready", "True", int64(3))), false, "condition Synced is not reported"},
		{"Ready false", obj(int64(3), cond("Ready", "False", int64(3)), cond("Synced", "True", int64(3))), false, "condition Ready is False (R)"},
		{"Synced false", obj(int64(3), cond("Ready", "True", int64(3)), cond("Synced", "False", int64(3))), false, "condition Synced is False (R)"},
		{"Ready of an older generation", obj(int64(4), cond("Ready", "True", int64(3)), cond("Synced", "True", int64(4))), false, "condition Ready is of generation 3, the object is at 4"},
		{"Synced of an older generation", obj(int(4), cond("Ready", "True", int(4)), cond("Synced", "True", float64(3))), false, "condition Synced is of generation 3, the object is at 4"},
	}
	for _, tc := range cases {
		if ready, why := BaseReady(tc.obj); ready != tc.ready || why != tc.why {
			t.Errorf("%s: BaseReady = %v, %q; want %v, %q", tc.name, ready, why, tc.ready, tc.why)
		}
	}
}

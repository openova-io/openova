package agentproject

import (
	"net/http"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

var wikiMark = map[string]string{Label: "wiki"}

// legs are the releases that status.perCluster of an Application names.
func legs(obj *unstructured.Unstructured, releases ...string) *unstructured.Unstructured {
	var of []any
	for _, name := range releases {
		of = append(of, map[string]any{"hr": name})
	}
	_ = unstructured.SetNestedSlice(obj.Object, of, "status", "perCluster")
	return obj
}

// regional is the cache of the home cluster c and of c-b, the other region.
type regional struct {
	cache
	b cache
}

func (r regional) Regions(string) []string { return []string{"c-b"} }

func (r regional) List(cluster, kind, ns string) ([]*unstructured.Unstructured, error) {
	if cluster == "c-b" {
		return r.b.List(cluster, kind, ns)
	}
	return r.cache.List(cluster, kind, ns)
}

// TestANameAPersonGaveIsTaken: the server name in a sibling's parameters and
// the fixed name of a sibling's database are taken before any release shows
// them: no release in this cluster, one without an inventory, and one with.
func TestANameAPersonGaveIsTaken(t *testing.T) {
	bare := release("wiki-rtz-b", "wiki")
	unstructured.RemoveNestedField(bare.Object, "status")
	for name, c := range map[string]struct {
		sibling *unstructured.Unstructured
		release *unstructured.Unstructured
		take    []string // names the agent asks for, each refused
	}{
		"a server name, no release":           {app("wiki", "bp-postgres", wikiMark, map[string]any{"instance": map[string]any{"name": "crm-data"}}), nil, []string{"crm-data", "crm", "crm-data-replica"}},
		"a server name, no inventory":         {app("wiki", "bp-postgres", wikiMark, map[string]any{"instance": map[string]any{"name": "crm-data"}}), bare, []string{"crm-data"}},
		"a server name, in the inventory":     {app("wiki", "bp-postgres", wikiMark, map[string]any{"instance": map[string]any{"name": "crm-data"}}), release("wiki-rtz-b", "wiki", "crm-data"), []string{"crm-data"}},
		"a server without a name of its own":  {app("wiki", "bp-postgres", wikiMark, nil), nil, []string{"postgres", "postgres-replica"}},
		"a name in a list":                    {app("wiki", "bp-postgres", nil, map[string]any{"databases": []any{map[string]any{"name": "ledger"}}}), nil, []string{"ledger"}},
		"a name in a manifest":                {app("wiki", "bp-postgres", nil, map[string]any{"extra": "kind: Secret\nmetadata:\n  name: ledger-keys\n"}), nil, []string{"ledger-keys", "ledger"}},
		"the fixed database of a new sibling": {app("flows", "bp-temporal", nil, nil), nil, []string{"bp-temporal-pg", "bp-temporal"}},
	} {
		r := newRig(t)
		r.offer(published(t, platformFile("postgres")))
		r.offer(published(t, platformFile("temporal"))) // as if proven: its release is not what is missed here
		r.put(t, c.sibling, c.sibling)
		if c.release != nil {
			r.live["helmrelease/acme/"+c.release.GetName()] = c.release
		}
		for _, take := range c.take {
			code, out := r.call(agentFor("shop"), http.MethodPost, installPath, installOf("bp-postgres", take, ""))
			if code != http.StatusForbidden || out["error"] != "name-refused" || r.calls != 0 {
				t.Errorf("%s: %q: %d %v, the route ran %d times; want 403 name-refused", name, take, code, out, r.calls)
			}
		}
		if code, out := r.call(agentFor("shop"), http.MethodPost, installPath, installOf("bp-postgres", "orders", "")); code != http.StatusOK {
			t.Errorf("%s: a free name: %d %v", name, code, out)
		}
	}
}

// TestANameTheBlueprintGivesIsTaken: the values a Blueprint gives its chart
// (spec.manifests.values) name objects as a person's parameters do, and a
// parameter that replaces one replaces its name.
func TestANameTheBlueprintGivesIsTaken(t *testing.T) {
	for _, c := range []struct {
		parameters map[string]any // the sibling's
		take       string
		want       int
	}{
		{nil, "sessions", http.StatusForbidden},
		{nil, "sessions-store", http.StatusForbidden},
		{nil, "orders", http.StatusOK},
		{map[string]any{"cache": map[string]any{"name": "orders"}}, "sessions", http.StatusOK},
		{map[string]any{"cache": map[string]any{"name": "orders"}}, "orders", http.StatusForbidden},
	} {
		r := newRig(t)
		_ = unstructured.SetNestedField(r.live["blueprint//bp-wordpress"].Object, map[string]any{"cache": map[string]any{"name": "sessions"}}, "spec", "manifests", "values")
		wiki := app("wiki", "bp-wordpress", wikiMark, c.parameters)
		r.put(t, wiki, wiki)
		if code, out := r.call(agentFor("shop"), http.MethodPost, installPath, installOf("bp-wordpress", c.take, "")); code != c.want || code == http.StatusForbidden && out["error"] != "name-refused" {
			t.Errorf("%q beside a sibling with %v: %d %v, want %d", c.take, c.parameters, code, out, c.want)
		}
	}
}

// TestWhatCannotBeReadIsTaken: beside an Application whose objects nothing
// tells, an agent installs and changes nothing.
func TestWhatCannotBeReadIsTaken(t *testing.T) {
	bare := release("wiki-rtz-a", "wiki")
	unstructured.RemoveNestedField(bare.Object, "status")
	at := func(app *unstructured.Unstructured, version string) *unstructured.Unstructured {
		_ = unstructured.SetNestedField(app.Object, version, "spec", "blueprintRef", "version")
		return app
	}
	other := at(app("wiki", "bp-wordpress", wikiMark, nil), "0.9.0")
	for name, c := range map[string]struct {
		sibling  *unstructured.Unstructured // of bp-plain, which carries no mark
		file     *unstructured.Unstructured // what Git has of it, when that is not the same
		releases []*unstructured.Unstructured
		b        []*unstructured.Unstructured // the releases of the other region
		want     string                       // part of the refusal, "" when it passes
	}{
		"its Blueprint is gone":                   {sibling: app("wiki", "bp-none", wikiMark, nil), want: `"bp-none" is not in this cluster`},
		"no release yet":                          {sibling: app("wiki", "bp-plain", wikiMark, nil), want: `"wiki" has no inventory`},
		"another version than the proven one":     {sibling: other, want: `"wiki" has no inventory`},
		"a release under the Application's name":  {sibling: app("wiki", "bp-plain", wikiMark, nil), releases: []*unstructured.Unstructured{release("wiki", "wiki", "x")}},
		"a release that is not there":             {sibling: legs(app("wiki", "bp-plain", wikiMark, nil), "wiki-rtz-a"), want: `"wiki-rtz-a" has no inventory`},
		"a release without an inventory":          {sibling: legs(app("wiki", "bp-plain", wikiMark, nil), "wiki-rtz-a"), releases: []*unstructured.Unstructured{bare}, want: `"wiki-rtz-a" has no inventory`},
		"a release with one":                      {sibling: legs(app("wiki", "bp-plain", wikiMark, nil), "wiki-rtz-a"), releases: []*unstructured.Unstructured{release("wiki-rtz-a", "wiki", "x")}},
		"the other region does not show it":       {sibling: legs(app("wiki", "bp-plain", wikiMark, nil), "wiki-rtz-a", "wiki-rtz-b"), releases: []*unstructured.Unstructured{release("wiki-rtz-a", "wiki", "x")}, want: `"wiki-rtz-b" has no inventory`},
		"the other region is read":                {sibling: legs(app("wiki", "bp-plain", wikiMark, nil), "wiki-rtz-b"), b: []*unstructured.Unstructured{release("wiki-rtz-b", "wiki", "x")}},
		"the other region holds the name":         {sibling: legs(app("wiki", "bp-plain", wikiMark, nil), "wiki-rtz-b"), b: []*unstructured.Unstructured{release("wiki-rtz-b", "wiki", "web")}, want: `"web"`},
		"between two versions":                    {sibling: legs(app("wiki", "bp-plain", wikiMark, nil), "wiki-rtz-a"), file: at(app("wiki", "bp-plain", wikiMark, nil), "2.0.0"), releases: []*unstructured.Unstructured{release("wiki-rtz-a", "wiki", "x")}, want: "between two versions: 1.0.0 and 2.0.0"},
		"the platform's release has no inventory": {sibling: app("wiki", "bp-wordpress", wikiMark, nil), releases: []*unstructured.Unstructured{func() *unstructured.Unstructured { r := bare.DeepCopy(); r.SetName("gate"); r.SetLabels(nil); return r }()}, want: `release "gate"`},
	} {
		for method, call := range map[string][2]string{
			http.MethodPost: {installPath, installOf("bp-wordpress", "web-new", "")},
			http.MethodPut:  {installPath + "/web?namespace=acme", `{"parameters":{"replicas":2}}`},
		} {
			r := newRig(t)
			plain := r.live["blueprint//bp-wordpress"].DeepCopy()
			plain.SetName("bp-plain")
			unstructured.RemoveNestedField(plain.Object, "spec", InstallableField)
			r.live["blueprint//bp-plain"] = plain
			b := cache{}
			for _, obj := range c.b {
				b["helmrelease/acme/"+obj.GetName()] = obj
			}
			r.as = func(home cache) intent.ObjectCache { return regional{home, b} }
			mine := app("web", "bp-wordpress", shopMark, nil)
			r.put(t, mine, mine)
			if c.file == nil {
				c.file = c.sibling
			}
			r.put(t, c.sibling, c.file)
			for _, obj := range c.releases {
				r.live["helmrelease/acme/"+obj.GetName()] = obj
			}
			code, out := r.call(agentFor("shop"), method, call[0], call[1])
			if c.want == "" {
				if code != http.StatusOK || r.calls != 1 {
					t.Errorf("%s: %s %d %v, want it to reach the route", name, method, code, out)
				}
			} else if code != http.StatusForbidden || out["error"] != "name-refused" || !strings.Contains(out["detail"], c.want) || r.calls != 0 {
				t.Errorf("%s: %s %d %v, the route ran %d times; want 403 name-refused with %s", name, method, code, out, r.calls, c.want)
			}
		}
	}
}

// TestABrokenFileIsTaken: an Application file that does not parse, whose
// Application is not live, says no name; an agent installs and changes nothing
// beside it, and the refusal names the file.
func TestABrokenFileIsTaken(t *testing.T) {
	r := newRig(t)
	mine := app("web", "bp-wordpress", shopMark, nil)
	r.put(t, mine, mine)
	path := intent.ApplicationPath("wiki")
	r.git.Put(intent.TenantRepo("acme"), path, []byte("metadata: {name: wiki\n"))
	for method, call := range map[string][2]string{
		http.MethodPost: {installPath, installOf("bp-wordpress", "web-new", "")},
		http.MethodPut:  {installPath + "/web?namespace=acme", `{"parameters":{"replicas":2}}`},
	} {
		if code, out := r.call(agentFor("shop"), method, call[0], call[1]); code != http.StatusForbidden || out["error"] != "name-refused" || !strings.Contains(out["detail"], path) || r.calls != 0 {
			t.Errorf("%s: %d %v, the route ran %d times; want 403 name-refused with %s", method, code, out, r.calls, path)
		}
	}
}

// TestANameTakenInAdvanceIsCheckedOnAChange: an agent has a server under a name
// that a person's later install gives to its own database. From then on two
// releases hold one server, and no change of the agent's reaches the route: its
// release would drop what the other one holds.
func TestANameTakenInAdvanceIsCheckedOnAChange(t *testing.T) {
	for name, c := range map[string]struct {
		mine, later *unstructured.Unstructured
		release     *unstructured.Unstructured // the later one's
	}{
		"Temporal, not installed yet":        {app("bp-temporal-pg", "bp-postgres", shopMark, nil), app("flows", "bp-temporal", wikiMark, nil), nil},
		"Temporal, installed":                {app("bp-temporal-pg", "bp-postgres", shopMark, nil), app("flows", "bp-temporal", wikiMark, nil), release("flows-rtz-a", "flows", "bp-temporal-pg")},
		"a site whose database is <name>-db": {app("blog-db", "bp-postgres", shopMark, nil), app("blog", "bp-wordpress-tenant", wikiMark, nil), nil},
		"a server name given by a person":    {app("orders", "bp-postgres", shopMark, map[string]any{"instance": map[string]any{"name": "ledger"}}), app("wiki", "bp-postgres", nil, map[string]any{"instance": map[string]any{"name": "ledger"}}), nil},
		"an object of my own release":        {app("orders", "bp-postgres", shopMark, nil), app("wiki", "bp-postgres", nil, nil), release("wiki-rtz-a", "wiki", "sessions")},
	} {
		for _, body := range []string{`{"version":"1.0.0"}`, `{"parameters":{"topology":{"instances":2}}}`} {
			r := newRig(t)
			for _, dir := range []string{"postgres", "temporal", "wordpress-tenant"} {
				r.offer(published(t, platformFile(dir)))
			}
			if strings.Contains(body, "parameters") {
				if given, set, _ := unstructured.NestedString(c.mine.Object, "spec", "parameters", "instance", "name"); set {
					body = `{"parameters":{"instance":{"name":"` + given + `"},"topology":{"instances":2}}}`
				}
			}
			r.put(t, c.mine, c.mine)
			r.live["helmrelease/acme/mine-rtz-a"] = release("mine-rtz-a", c.mine.GetName(), "sessions")
			path := installPath + "/" + c.mine.GetName() + "?namespace=acme"
			if code, out := r.call(agentFor("shop"), http.MethodPut, path, body); code != http.StatusOK || r.calls != 1 {
				t.Errorf("%s: %s before the other one: %d %v, want it to reach the route", name, body, code, out)
			}
			r.put(t, c.later, c.later)
			if c.release != nil {
				r.live["helmrelease/acme/"+c.release.GetName()] = c.release
			}
			if code, out := r.call(agentFor("shop"), http.MethodPut, path, body); code != http.StatusForbidden || out["error"] != "name-refused" || r.calls != 1 {
				t.Errorf("%s: %s: %d %v, %d runs; want 403 name-refused and no second run", name, body, code, out, r.calls)
			}
		}
	}
}

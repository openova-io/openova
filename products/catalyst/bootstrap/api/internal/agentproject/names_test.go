package agentproject

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// release is a HelmRelease of acme that holds Clusters of the names; owner is
// its Application, or "".
func release(name, owner string, clusters ...string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease"}}
	obj.SetName(name)
	obj.SetNamespace("acme")
	if owner != "" {
		regionfile.SetApplicationOwner([]*unstructured.Unstructured{obj}, owner, "acme")
	}
	entries := []any{}
	for _, c := range clusters {
		entries = append(entries, map[string]any{"id": "acme_" + c + "_postgresql.cnpg.io_Cluster", "v": "v1"})
	}
	_ = unstructured.SetNestedSlice(obj.Object, entries, "status", "inventory", "entries")
	return obj
}

// TestNamesOfANewApplication: a limited agent gives a new Application no name
// that a release or an object of what runs outside its project has or can
// take; beside its own Applications only a double release is refused.
func TestNamesOfANewApplication(t *testing.T) {
	long := strings.Repeat("a", 41)
	for name, want := range map[string]string{
		"web2":       "",
		"web-db":     "", // web is the project's own
		"wikipedia":  "",
		"wi":         "",
		long[:40]:    "",
		"wiki":       "409",
		"livesite":   "409", // live alone, as one that is being removed
		"drafted":    "409", // in Git alone
		"wiki-rtz-a": "wiki", "wiki-mgmt-a": "wiki", "wiki-dmz-z": "wiki",
		"orders":       "orders", // the server a person gave the unmarked plain
		"orders-rw":    "orders",
		"wiki-db":      "wiki",
		"plain-db":     "plain",
		"team":         "team-docs",
		"livesite-x":   "livesite",
		"drafted-x":    "drafted",
		"pg-1old":      "1old", // the server of a bp-postgres named 1old
		"keycloak":     "keycloak",
		"keycloak-0":   "keycloak",
		"postgres-x":   "postgres",   // spec.releaseName of the release tools
		"gone":         "gone-rtz-a", // its Application is gone, the release not yet
		"agenity":      "agenity",
		"agenity-gate": "agenity",
		"web-rtz-a":    "a release of the same name",
		"1web":         "1 to 40", "Web2": "1 to 40", "web2-": "1 to 40", "web.2": "1 to 40", "": "1 to 40", long: "1 to 40",
	} {
		r := newRig(t)
		r.offer(published(t, platformFile("postgres")))
		for _, obj := range []*unstructured.Unstructured{
			app("web", "bp-wordpress", shopMark, nil), app("wiki", "bp-wordpress", wikiMark, nil), app("plain", "bp-wordpress", nil, nil),
			app("team-docs", "bp-wordpress", wikiMark, nil), app("1old", "bp-postgres", nil, nil),
		} {
			r.put(t, obj, obj)
		}
		r.put(t, app("livesite", "bp-wordpress", nil, nil), nil) // live and not in Git
		r.put(t, app("drafted", "bp-wordpress", nil, nil), app("drafted", "bp-wordpress", nil, nil))
		delete(r.live, "application/acme/drafted") // in Git and not yet live
		tools := release("tools", "")
		_ = unstructured.SetNestedField(tools.Object, "postgres", "spec", "releaseName")
		for _, obj := range []*unstructured.Unstructured{release("keycloak", ""), tools, release("web-rtz-a", "web", "web-db"), release("plain-rtz-a", "plain", "plain-rtz-a", "orders"), release("gone-rtz-a", "gone")} {
			r.live["helmrelease/acme/"+obj.GetName()] = obj
		}
		elsewhere := release("web2", "")
		elsewhere.SetNamespace("globex")
		r.live["helmrelease/globex/web2"] = elsewhere
		code, out := r.call(agentFor("shop"), http.MethodPost, installPath, `{"blueprintRef":{"name":"bp-wordpress","version":"1.0.0"},"name":"`+name+`"}`)
		switch {
		case want == "":
			if code != http.StatusOK || r.calls != 1 {
				t.Errorf("%q: %d %v, want it to reach the route", name, code, out)
			}
		case want == "409":
			if code != http.StatusConflict || out["error"] != "application-exists" || r.calls != 0 {
				t.Errorf("%q: %d %v, the route ran %d times; want 409 application-exists from the gate", name, code, out, r.calls)
			}
		case code != http.StatusForbidden || out["error"] != "name-refused" || !strings.Contains(out["detail"], want) || r.calls != 0:
			t.Errorf("%q: %d %v, the route ran %d times; want 403 name-refused for %s", name, code, out, r.calls, want)
		}
	}
}

// TestAReleaseOfAnotherNamespaceHoldsItsNames: a HelmRelease that lies
// elsewhere and installs into the Organization's namespace, in this cluster or
// in the other region, holds the names of its objects there.
func TestAReleaseOfAnotherNamespaceHoldsItsNames(t *testing.T) {
	for _, target := range []string{"acme", "globex"} {
		for _, region := range []string{"home", "other"} {
			for _, name := range []string{"ledger-pg", "ledger", "acme-books", "books"} {
				r := newRig(t)
				hr := release("books", "", "ledger-pg")
				hr.SetNamespace("flux-system")
				_ = unstructured.SetNestedField(hr.Object, target, "spec", "targetNamespace")
				b := cache{}
				if at := "helmrelease/flux-system/books"; region == "home" {
					r.live[at] = hr
				} else {
					b[at] = hr
				}
				r.as = func(home cache) intent.ObjectCache { return regional{home, b} }
				code, out := r.call(agentFor("shop"), http.MethodPost, installPath, installOf("bp-wordpress", name, ""))
				if target != "acme" {
					if code != http.StatusOK || r.calls != 1 {
						t.Errorf("into %s: %q is %d %v, want it to reach the route", target, name, code, out)
					}
				} else if code != http.StatusForbidden || out["error"] != "name-refused" || r.calls != 0 {
					t.Errorf("in the %s region: %q is %d %v, the route ran %d times; want 403 name-refused", region, name, code, out, r.calls)
				}
			}
		}
	}
}

// TestOneApplicationOfABlueprintThatAllowsOne: the chart of bp-temporal calls
// its database bp-temporal-pg in every Application, so a second one would take
// over the first one's, whatever its name is. The published Blueprints say
// which of them an Organization can have more than once.
func TestOneApplicationOfABlueprintThatAllowsOne(t *testing.T) {
	for _, c := range []struct {
		dir    string
		labels map[string]string // of the Application that runs
		live   bool              // false: it stands in Git alone
		want   string
	}{
		{"temporal", nil, true, "multi-instance-disabled"},
		{"temporal", nil, false, "multi-instance-disabled"},
		{"temporal", shopMark, true, "multi-instance-disabled"}, // the project's own
		{"langfuse", nil, true, "multi-instance-disabled"},
		{"postgres", nil, true, ""},
		{"wordpress-tenant", nil, true, ""},
	} {
		bp := published(t, platformFile(c.dir))
		r := newRig(t)
		r.offer(bp)
		body := `{"blueprintRef":{"name":"` + bp.GetName() + `","version":"1.0.0"},"name":"orders"}`
		if code, out := r.call(agentFor("shop"), http.MethodPost, installPath, body); code != http.StatusOK {
			t.Errorf("%s: the first one is %d %v, want it to reach the route", c.dir, code, out)
		}
		first := app("flows", bp.GetName(), c.labels, nil)
		r.put(t, first, first)
		if !c.live {
			delete(r.live, "application/acme/flows")
		}
		code, out := r.call(agentFor("shop"), http.MethodPost, installPath, body)
		if c.want == "" && (code != http.StatusOK || r.calls != 2) || c.want != "" && (code != http.StatusForbidden || out["error"] != c.want || r.calls != 1) {
			t.Errorf("%s, beside one with %v: %d %v, %d runs; want %q", c.dir, c.labels, code, out, r.calls, c.want)
		}
	}

	r := newRig(t)
	_ = unstructured.SetNestedField(r.live["blueprint//bp-wordpress"].Object, int64(2), "spec", "multiInstance", "maxPerOrg")
	for _, name := range []string{"one", "two"} {
		r.put(t, app(name, "bp-wordpress", nil, nil), app(name, "bp-wordpress", nil, nil)) // in Git and live: counted once
		code, out := r.call(agentFor("shop"), http.MethodPost, installPath, `{"blueprintRef":{"name":"bp-wordpress","version":"1.0.0"},"name":"web"}`)
		if want := map[string]string{"two": "max-per-org-exceeded"}[name]; out["error"] != want || (want == "") != (code == http.StatusOK) {
			t.Errorf("after %s of at most two: %d %v, want %q", name, code, out, want)
		}
	}
}

// TestStagingsOfAnOrganizationAreCounted: the agents of an Organization have as
// many stagings together as the published Blueprint says, whichever project
// made them; one more is refused.
func TestStagingsOfAnOrganizationAreCounted(t *testing.T) {
	r := newRig(t)
	r.offer(listedStage(t))
	const most = 20
	for i := range most {
		if code, out := r.call(agentFor("shop"), http.MethodPost, installPath, installOf(stageBlueprint, "web", ","+parametersOf(t, ownImage))); code != http.StatusOK {
			t.Fatalf("beside %d: %d %v", i, code, out)
		}
		one := staging(fmt.Sprintf("stage%d", i), "agent:acme/agenity/wiki", map[string]string{Label: "wiki"})
		r.put(t, one, one)
	}
	if code, out := r.call(agentFor("shop"), http.MethodPost, installPath, installOf(stageBlueprint, "web", ","+parametersOf(t, ownImage))); code != http.StatusForbidden || out["error"] != "max-per-org-exceeded" || r.calls != most {
		t.Errorf("beside %d: %d %v, %d runs; want 403 max-per-org-exceeded", most, code, out, r.calls)
	}
}

// noList is a cache that cannot list.
type noList struct{ intent.ObjectCache }

// unsynced is a cache that has not read its objects yet.
type unsynced struct{ cache }

func (unsynced) List(string, string, string) ([]*unstructured.Unstructured, error) {
	return nil, errors.New("not synced")
}

// halfRead is a cache that has read the releases of the home cluster and not
// those of the other region, c-b.
type halfRead struct{ cache }

func (halfRead) Regions(string) []string { return []string{"c-b"} }

func (h halfRead) List(cluster, kind, ns string) ([]*unstructured.Unstructured, error) {
	if cluster == "c-b" {
		return unsynced(h).List(cluster, kind, ns)
	}
	return h.cache.List(cluster, kind, ns)
}

// TestNamesNeedAWholeAnswer: when the cache cannot say what runs, in this
// cluster or in another region, nothing is installed and nothing is changed.
func TestNamesNeedAWholeAnswer(t *testing.T) {
	for name, c := range map[string]func(cache) intent.ObjectCache{
		"cannot list": func(c cache) intent.ObjectCache { return noList{c} },
		"not synced":  func(c cache) intent.ObjectCache { return unsynced{c} },
		"a region":    func(c cache) intent.ObjectCache { return halfRead{c} },
	} {
		r := newRig(t)
		r.as = c
		code, out := r.call(agentFor("shop"), http.MethodPost, installPath, `{"blueprintRef":{"name":"bp-wordpress","version":"1.0.0"},"name":"web"}`)
		if code != http.StatusServiceUnavailable || out["error"] != "intent-not-ready" || r.calls != 0 {
			t.Errorf("%s: %d %v, %d runs; want 503 intent-not-ready and none", name, code, out, r.calls)
		}
		mine := app("web", "bp-wordpress", shopMark, nil)
		r.put(t, mine, mine)
		if code, out = r.call(agentFor("shop"), http.MethodPut, installPath+"/web?namespace=acme", `{"version":"1.0.0"}`); code != http.StatusServiceUnavailable || r.calls != 0 {
			t.Errorf("%s, on a change: %d %v, %d runs; want 503 and none", name, code, out, r.calls)
		}
	}
}

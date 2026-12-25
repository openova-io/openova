package handler

// console_ui_test.go — EPIC #6723 lane C: the sidebar mapping layer.
//
// Table-driven, cluster-free tests for the two pure seams
// (validateSidebarOverrides, mergeSidebarEntries + the projections) plus one
// round-trip through the real handlers against a fake dynamic client behind
// a started k8scache.Factory, with the PUT committing to a fake Git whose
// commits a stand-in for Flux applies to that client — so the commit of the
// overrides file and the merged GET are exercised by the same code the
// console calls, not by a re-derivation of it.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/consolemenu"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
)

func intPtr(i int) *int { return &i }

// ── fixtures ─────────────────────────────────────────────────────────────

func blueprintCR(name string, consoleUI map[string]interface{}, endpoints []interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("catalyst.openova.io/v1")
	u.SetKind("Blueprint")
	u.SetName(name)
	spec := map[string]interface{}{"version": "1.0.0"}
	if consoleUI != nil {
		spec["consoleUI"] = consoleUI
	}
	if endpoints != nil {
		spec["endpoints"] = endpoints
	}
	_ = unstructured.SetNestedMap(u.Object, spec, "spec")
	return u
}

func applicationCR(name, ns, blueprint string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("apps.openova.io/v1")
	u.SetKind("Application")
	u.SetName(name)
	u.SetNamespace(ns)
	_ = unstructured.SetNestedMap(u.Object, map[string]interface{}{
		"blueprintRef":   map[string]interface{}{"name": blueprint, "version": "1.0.0"},
		"environmentRef": ns + "-prod",
	}, "spec")
	return u
}

var (
	agenityConsoleUI = map[string]interface{}{
		"sidebarEntry": true,
		"sidebarLabel": "Agenity",
		"sidebarRoute": "/apps/bp-agenity/dashboard",
		"sidebarOrder": int64(40),
		"sidebarIcon":  "M3 4h18",
	}
	uiEndpoints  = []interface{}{map[string]interface{}{"name": "console", "launchDefault": true, "ssoEnabled": true}}
	apiEndpoints = []interface{}{map[string]interface{}{"name": "api", "protocol": "https"}}
	// testPages stands in for the list of console pages, which starts empty.
	testPages = []consolemenu.Page{{Name: "test-view", Label: "Test view", Route: "/cloud?class=test", Order: 30, Icon: "M4 6h16"}}
)

// ── validation ───────────────────────────────────────────────────────────

func TestConsoleUI_ValidateSidebarOverrides(t *testing.T) {
	hosts := []string{"hw310.omani.works", "omani.homes"}
	cases := []struct {
		name     string
		ov       SidebarOverrides
		hosts    []string
		wantOK   bool
		wantHint string // substring one of the problems must carry
	}{
		{name: "empty is valid", ov: SidebarOverrides{}, hosts: hosts, wantOK: true},
		{name: "blueprint id enable only", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-agenity", Enabled: true}}}, hosts: hosts, wantOK: true},
		{name: "application id with parent + order + label + console route", ov: SidebarOverrides{Entries: []SidebarOverride{
			{ID: "app:grafana", Enabled: true, Label: "Observability", Route: "/app/grafana", Order: intPtr(10), Parent: "cloud"},
		}}, hosts: hosts, wantOK: true},
		{name: "https on the sovereign fqdn", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "app:grafana", Route: "https://grafana.hw310.omani.works/d/home"}}}, hosts: hosts, wantOK: true},
		{name: "https on an org pool subdomain", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "app:agenity", Route: "https://agenity.acme.omani.homes"}}}, hosts: hosts, wantOK: true},
		{name: "order 0 and 100 are inclusive bounds", ov: SidebarOverrides{Entries: []SidebarOverride{
			{ID: "bp-a", Order: intPtr(0)}, {ID: "bp-b", Order: intPtr(100)},
		}}, hosts: hosts, wantOK: true},
		{name: "label exactly 40 runes", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Label: "0123456789012345678901234567890123456789"}}}, hosts: hosts, wantOK: true},

		{name: "missing id", ov: SidebarOverrides{Entries: []SidebarOverride{{Enabled: true}}}, hosts: hosts, wantHint: ".id: required"},
		{name: "id with uppercase", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "BP-Agenity"}}}, hosts: hosts, wantHint: ".id: must be a Blueprint name"},
		{name: "id with a slash", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "app:acme/grafana"}}}, hosts: hosts, wantHint: ".id: must be a Blueprint name"},
		{name: "duplicate id", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a"}, {ID: "bp-a"}}}, hosts: hosts, wantHint: "duplicate id bp-a"},
		{name: "label 41 runes", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Label: "01234567890123456789012345678901234567890"}}}, hosts: hosts, wantHint: ".label: at most 40 characters"},
		{name: "label with control char", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Label: "bad\x01label"}}}, hosts: hosts, wantHint: ".label: control characters"},
		{name: "route without leading slash", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Route: "apps/x"}}}, hosts: hosts, wantHint: ".route: must start with /"},
		{name: "route protocol-relative", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Route: "//evil.example/x"}}}, hosts: hosts, wantHint: "must not start with //"},
		{name: "route http not https", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Route: "http://grafana.hw310.omani.works"}}}, hosts: hosts, wantHint: ".route: must start with /"},
		{name: "route https off-domain", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Route: "https://evil.example/x"}}}, hosts: hosts, wantHint: "not on one of this Sovereign's parent domains"},
		{name: "route https suffix-spoof is off-domain", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Route: "https://notomani.homes/x"}}}, hosts: hosts, wantHint: "not on one of this Sovereign's parent domains"},
		{name: "route https with no known hosts fails closed", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Route: "https://grafana.hw310.omani.works"}}}, hosts: nil, wantHint: "none is known"},
		{name: "route with whitespace", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Route: "/apps/x y"}}}, hosts: hosts, wantHint: "whitespace"},
		{name: "order 101", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Order: intPtr(101)}}}, hosts: hosts, wantHint: ".order: must be between 0 and 100"},
		{name: "order -1", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Order: intPtr(-1)}}}, hosts: hosts, wantHint: ".order: must be between 0 and 100"},
		{name: "parent settings is refused (no sub-nav children)", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Parent: "settings"}}}, hosts: hosts, wantHint: ".parent: \"settings\" is not a mappable menu item"},
		{name: "parent sovereignty is refused (anchor, not a page)", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Parent: "sovereignty"}}}, hosts: hosts, wantHint: ".parent: \"sovereignty\" is not a mappable"},
		{name: "parent unknown", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-a", Parent: "nope"}}}, hosts: hosts, wantHint: ".parent: \"nope\" is not a mappable"},

		{name: "page id of a listed page with label, order and parent", ov: SidebarOverrides{Entries: []SidebarOverride{
			{ID: "page:test-view", Enabled: true, Label: "Databases", Order: intPtr(20), Parent: "cloud"},
		}}, hosts: hosts, wantOK: true},
		{name: "page id that no listed page carries", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "page:no-such-view", Enabled: true}}}, hosts: hosts, wantHint: ".id: page:no-such-view is not a console page of this Sovereign"},
		{name: "page id without a name", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "page:"}}}, hosts: hosts, wantHint: "or page:<page-name>"},
		{name: "unknown prefix", ov: SidebarOverrides{Entries: []SidebarOverride{{ID: "view:test-view"}}}, hosts: hosts, wantHint: "or page:<page-name>"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			problems := validateSidebarOverrides(c.ov, c.hosts, testPages)
			if c.wantOK {
				if len(problems) != 0 {
					t.Fatalf("expected valid, got problems: %v", problems)
				}
				return
			}
			if len(problems) == 0 {
				t.Fatalf("expected a problem containing %q, got none", c.wantHint)
			}
			for _, p := range problems {
				if bytes.Contains([]byte(p), []byte(c.wantHint)) {
					return
				}
			}
			t.Fatalf("no problem contains %q; got %v", c.wantHint, problems)
		})
	}
}

func TestConsoleUI_ValidateSidebarOverrides_CapsEntryCount(t *testing.T) {
	ov := SidebarOverrides{Entries: make([]SidebarOverride, sidebarMaxEntries+1)}
	for i := range ov.Entries {
		ov.Entries[i].ID = "bp-x"
	}
	problems := validateSidebarOverrides(ov, nil, testPages)
	if len(problems) != 1 || !bytes.Contains([]byte(problems[0]), []byte("at most 200 overrides")) {
		t.Fatalf("expected the single cap problem, got %v", problems)
	}
}

// ── projections + merge ──────────────────────────────────────────────────

func TestConsoleUI_ProjectSidebarEntry(t *testing.T) {
	cases := []struct {
		name    string
		bp      *unstructured.Unstructured
		wantOK  bool
		want    SidebarEntry
		enabled bool
	}{
		{name: "nil", bp: nil},
		{name: "no consoleUI block is not an entry", bp: blueprintCR("bp-plain", nil, uiEndpoints)},
		{
			name:   "opt-in projects enabled with all fields",
			bp:     blueprintCR("bp-agenity", agenityConsoleUI, uiEndpoints),
			wantOK: true,
			want: SidebarEntry{
				ID: "bp-agenity", Label: "Agenity", Route: "/apps/bp-agenity/dashboard", Order: 40, Icon: "M3 4h18",
				Source: "blueprint", Enabled: true,
				DefaultLabel: "Agenity", DefaultRoute: "/apps/bp-agenity/dashboard", DefaultOrder: 40, DefaultEnabled: true,
			},
		},
		{
			name:   "opt-out still projects as a disabled candidate with defaults filled",
			bp:     blueprintCR("bp-shy", map[string]interface{}{"sidebarEntry": false}, nil),
			wantOK: true,
			want: SidebarEntry{
				ID: "bp-shy", Label: "bp-shy", Route: "/apps/bp-shy", Order: 0,
				Source: "blueprint", Enabled: false,
				DefaultLabel: "bp-shy", DefaultRoute: "/apps/bp-shy", DefaultOrder: 0, DefaultEnabled: false,
			},
		},
		{
			name:   "explicit order 0 is honoured (Wave 5.69d)",
			bp:     blueprintCR("bp-top", map[string]interface{}{"sidebarEntry": true, "sidebarOrder": int64(0)}, nil),
			wantOK: true,
			want: SidebarEntry{
				ID: "bp-top", Label: "bp-top", Route: "/apps/bp-top", Order: 0,
				Source: "blueprint", Enabled: true,
				DefaultLabel: "bp-top", DefaultRoute: "/apps/bp-top", DefaultOrder: 0, DefaultEnabled: true,
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := projectSidebarEntry(c.bp)
			if ok != c.wantOK {
				t.Fatalf("ok=%v want %v (entry=%+v)", ok, c.wantOK, got)
			}
			if ok && got != c.want {
				t.Fatalf("entry mismatch\n got  %+v\n want %+v", got, c.want)
			}
		})
	}
}

func TestConsoleUI_ProjectApplicationCandidate(t *testing.T) {
	bps := map[string]*unstructured.Unstructured{
		"bp-grafana":  blueprintCR("bp-grafana", nil, uiEndpoints),
		"bp-valkey":   blueprintCR("bp-valkey", nil, apiEndpoints),
		"bp-noeps":    blueprintCR("bp-noeps", nil, nil),
		"bp-uinamed":  blueprintCR("bp-uinamed", nil, []interface{}{map[string]interface{}{"name": "UI"}}),
		"bp-agenity":  blueprintCR("bp-agenity", agenityConsoleUI, uiEndpoints),
		"bp-ssoonly":  blueprintCR("bp-ssoonly", nil, []interface{}{map[string]interface{}{"name": "web", "ssoEnabled": true}}),
		"bp-launcher": blueprintCR("bp-launcher", nil, []interface{}{map[string]interface{}{"name": "web", "launchDefault": true}}),
	}
	cases := []struct {
		name   string
		app    *unstructured.Unstructured
		wantOK bool
		wantID string
		icon   string
	}{
		{name: "nil app", app: nil},
		{name: "unknown blueprint fails closed", app: applicationCR("mystery", "acme", "bp-unknown")},
		{name: "api-only blueprint is not a candidate", app: applicationCR("cache", "acme", "bp-valkey")},
		{name: "blueprint with no endpoints is not a candidate", app: applicationCR("thing", "acme", "bp-noeps")},
		{name: "launchDefault qualifies", app: applicationCR("grafana", "monitoring", "bp-grafana"), wantOK: true, wantID: "app:grafana"},
		{name: "ssoEnabled qualifies", app: applicationCR("portal", "acme", "bp-ssoonly"), wantOK: true, wantID: "app:portal"},
		{name: "launchDefault alone qualifies", app: applicationCR("front", "acme", "bp-launcher"), wantOK: true, wantID: "app:front"},
		{name: "endpoint named ui qualifies case-insensitively", app: applicationCR("shop", "acme", "bp-uinamed"), wantOK: true, wantID: "app:shop"},
		{name: "inherits the blueprint sidebarIcon", app: applicationCR("agenity", "acme", "bp-agenity"), wantOK: true, wantID: "app:agenity", icon: "M3 4h18"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := projectApplicationCandidate(c.app, bps)
			if ok != c.wantOK {
				t.Fatalf("ok=%v want %v (%+v)", ok, c.wantOK, got)
			}
			if !ok {
				return
			}
			if got.ID != c.wantID || got.Source != "application" || got.Enabled || got.DefaultEnabled {
				t.Fatalf("candidate shape wrong: %+v", got)
			}
			if got.Route != "/app/"+c.app.GetName() || got.DefaultRoute != got.Route {
				t.Fatalf("candidate route should be the console AppDetail page, got %+v", got)
			}
			if got.Order != 50 || got.DefaultOrder != 50 {
				t.Fatalf("candidate order should default to 50, got %+v", got)
			}
			if got.Icon != c.icon {
				t.Fatalf("icon=%q want %q", got.Icon, c.icon)
			}
		})
	}
}

func TestConsoleUI_CollectSidebarDefaults_DedupesAndOrders(t *testing.T) {
	bps := []*unstructured.Unstructured{
		blueprintCR("bp-zeta", map[string]interface{}{"sidebarEntry": true, "sidebarOrder": int64(70)}, nil),
		blueprintCR("bp-agenity", agenityConsoleUI, uiEndpoints),
		blueprintCR("bp-grafana", nil, uiEndpoints),
	}
	apps := []*unstructured.Unstructured{
		applicationCR("grafana", "org-b", "bp-grafana"),
		applicationCR("grafana", "org-a", "bp-grafana"), // same name, other Org — collapses
		applicationCR("agenity", "org-a", "bp-agenity"),
	}
	got := collectSidebarDefaults(bps, apps, testPages)
	ids := make([]string, 0, len(got))
	for _, e := range got {
		ids = append(ids, e.ID)
	}
	want := []string{"bp-agenity", "bp-zeta", "app:agenity", "app:grafana", "page:test-view"}
	if len(ids) != len(want) {
		t.Fatalf("ids=%v want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids=%v want %v", ids, want)
		}
	}
}

func TestConsoleUI_MergeSidebarEntries(t *testing.T) {
	defaults := func() []SidebarEntry {
		return collectSidebarDefaults(
			[]*unstructured.Unstructured{
				blueprintCR("bp-agenity", agenityConsoleUI, uiEndpoints),
				blueprintCR("bp-grafana", nil, uiEndpoints),
				blueprintCR("bp-shy", map[string]interface{}{"sidebarEntry": false, "sidebarLabel": "Shy", "sidebarOrder": int64(60)}, nil),
			},
			[]*unstructured.Unstructured{applicationCR("grafana", "monitoring", "bp-grafana")},
			nil,
		)
	}
	find := func(entries []SidebarEntry, id string) SidebarEntry {
		for _, e := range entries {
			if e.ID == id {
				return e
			}
		}
		t.Fatalf("entry %s missing from %+v", id, entries)
		return SidebarEntry{}
	}

	t.Run("no overrides keeps defaults and sorts by order", func(t *testing.T) {
		got := mergeSidebarEntries(defaults(), SidebarOverrides{})
		if len(got) != 3 {
			t.Fatalf("want 3 entries, got %+v", got)
		}
		if got[0].ID != "bp-agenity" || got[1].ID != "app:grafana" || got[2].ID != "bp-shy" {
			t.Fatalf("order wrong: %s %s %s", got[0].ID, got[1].ID, got[2].ID)
		}
		for _, e := range got {
			if e.Overridden || e.Parent != "" {
				t.Fatalf("untouched entry must not read as overridden: %+v", e)
			}
		}
		if !find(got, "bp-agenity").Enabled || find(got, "app:grafana").Enabled || find(got, "bp-shy").Enabled {
			t.Fatalf("default enabled flags wrong: %+v", got)
		}
	})

	t.Run("override enables, renames, re-routes, re-orders and nests", func(t *testing.T) {
		ov := SidebarOverrides{Entries: []SidebarOverride{
			{ID: "app:grafana", Enabled: true, Label: "Observability", Route: "https://grafana.hw310.omani.works", Order: intPtr(5), Parent: "cloud"},
			{ID: "bp-agenity", Enabled: false},
			{ID: "bp-shy", Enabled: true, Order: intPtr(0)},
		}}
		got := mergeSidebarEntries(defaults(), ov)
		g := find(got, "app:grafana")
		if !g.Enabled || g.Label != "Observability" || g.Route != "https://grafana.hw310.omani.works" || g.Order != 5 || g.Parent != "cloud" || !g.Overridden {
			t.Fatalf("grafana override not applied: %+v", g)
		}
		if g.DefaultLabel != "grafana" || g.DefaultRoute != "/app/grafana" || g.DefaultOrder != 50 || g.DefaultEnabled {
			t.Fatalf("defaults must survive the overlay: %+v", g)
		}
		a := find(got, "bp-agenity")
		if a.Enabled || !a.Overridden || a.Label != "Agenity" || a.Route != "/apps/bp-agenity/dashboard" {
			t.Fatalf("agenity disable must keep its label/route: %+v", a)
		}
		// explicit order 0 pins first; then grafana (5); then agenity (40)
		if got[0].ID != "bp-shy" || got[1].ID != "app:grafana" || got[2].ID != "bp-agenity" {
			t.Fatalf("merged order wrong: %s %s %s", got[0].ID, got[1].ID, got[2].ID)
		}
	})

	t.Run("blank label/route and nil order inherit the default", func(t *testing.T) {
		ov := SidebarOverrides{Entries: []SidebarOverride{{ID: "bp-agenity", Enabled: true, Label: "   ", Route: ""}}}
		a := find(mergeSidebarEntries(defaults(), ov), "bp-agenity")
		if a.Label != "Agenity" || a.Route != "/apps/bp-agenity/dashboard" || a.Order != 40 {
			t.Fatalf("blank override fields must inherit: %+v", a)
		}
	})

	t.Run("unknown ids are ignored, invalid parent is dropped", func(t *testing.T) {
		ov := SidebarOverrides{Entries: []SidebarOverride{
			{ID: "app:uninstalled", Enabled: true},
			{ID: "bp-agenity", Enabled: true, Parent: "settings"},
		}}
		got := mergeSidebarEntries(defaults(), ov)
		if len(got) != 3 {
			t.Fatalf("unknown override must not materialise an entry: %+v", got)
		}
		if p := find(got, "bp-agenity").Parent; p != "" {
			t.Fatalf("settings can never be a parent, got %q", p)
		}
	})
}

// A console page is a candidate of source page: off by default, switched
// on, renamed, ordered and nested by an override like any other candidate,
// and never returned to an Organization session.
func TestConsoleUI_PageCandidates(t *testing.T) {
	defaults := collectSidebarDefaults(
		[]*unstructured.Unstructured{blueprintCR("bp-agenity", agenityConsoleUI, uiEndpoints)},
		nil,
		testPages,
	)
	page := func(entries []SidebarEntry) *SidebarEntry {
		for i := range entries {
			if entries[i].ID == "page:test-view" {
				return &entries[i]
			}
		}
		return nil
	}

	off := page(mergeSidebarEntries(defaults, SidebarOverrides{}))
	if off == nil || off.Source != "page" || off.Enabled || off.DefaultEnabled || off.Overridden ||
		off.Label != "Test view" || off.Route != "/cloud?class=test" || off.Order != 30 || off.Icon != "M4 6h16" {
		t.Fatalf("a page candidate must be listed, off by default, with the values of the list: %+v", off)
	}

	ov := SidebarOverrides{Entries: []SidebarOverride{{ID: "page:test-view", Enabled: true, Label: "Databases", Order: intPtr(20), Parent: "cloud"}}}
	if problems := validateSidebarOverrides(ov, nil, testPages); len(problems) != 0 {
		t.Fatalf("an override of a listed page must be valid: %v", problems)
	}
	merged := mergeSidebarEntries(defaults, ov)
	on := page(merged)
	if on == nil || !on.Enabled || !on.Overridden || on.Label != "Databases" || on.Order != 20 || on.Parent != "cloud" ||
		on.DefaultLabel != "Test view" || on.DefaultOrder != 30 || on.DefaultEnabled {
		t.Fatalf("the override must switch the page on, rename, order and nest it: %+v", on)
	}

	org := blueprintSourcedOnly(merged)
	if page(org) != nil {
		t.Fatalf("an Organization session must not get a page candidate: %+v", org)
	}
	if len(org) != 1 || org[0].ID != "bp-agenity" {
		t.Fatalf("an Organization session keeps the Blueprint entry: %+v", org)
	}
}

func TestConsoleUI_DecodeSidebarOverrides(t *testing.T) {
	if ov, err := decodeSidebarOverrides(""); err != nil || len(ov.Entries) != 0 || ov.Entries == nil {
		t.Fatalf("empty payload must decode to an empty (non-nil) mapping: %+v %v", ov, err)
	}
	if _, err := decodeSidebarOverrides("{not json"); err == nil {
		t.Fatalf("malformed payload must error")
	}
	ov, err := decodeSidebarOverrides(`{"entries":[{"id":"bp-agenity","enabled":true,"order":0}]}`)
	if err != nil || len(ov.Entries) != 1 || ov.Entries[0].Order == nil || *ov.Entries[0].Order != 0 {
		t.Fatalf("order 0 must round-trip as an explicit pointer: %+v %v", ov, err)
	}
}

// ── handler round trip (fake cluster) ────────────────────────────────────

func newConsoleUIRig(t *testing.T, objs ...runtime.Object) (*Handler, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, gvk := range []schema.GroupVersionKind{
		{Version: "v1", Kind: "ConfigMap"}, {Version: "v1", Kind: "ConfigMapList"},
		{Group: "catalyst.openova.io", Version: "v1", Kind: "Blueprint"}, {Group: "catalyst.openova.io", Version: "v1", Kind: "BlueprintList"},
		{Group: "apps.openova.io", Version: "v1", Kind: "Application"}, {Group: "apps.openova.io", Version: "v1", Kind: "ApplicationList"},
	} {
		if len(gvk.Kind) > 4 && gvk.Kind[len(gvk.Kind)-4:] == "List" {
			scheme.AddKnownTypeWithName(gvk, &unstructured.UnstructuredList{})
			continue
		}
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
	}
	listKinds := map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "configmaps"}:                               "ConfigMapList",
		{Group: "catalyst.openova.io", Version: "v1", Resource: "blueprints"}: "BlueprintList",
		{Group: "apps.openova.io", Version: "v1", Resource: "applications"}:   "ApplicationList",
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, listKinds, objs...)

	reg := k8scache.NewRegistry()
	for _, k := range []k8scache.Kind{
		{Name: "configmap", GVR: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, Namespaced: true, Sensitive: true},
		{Name: "blueprint", GVR: schema.GroupVersionResource{Group: "catalyst.openova.io", Version: "v1", Resource: "blueprints"}, Namespaced: false},
		{Name: "application", GVR: schema.GroupVersionResource{Group: "apps.openova.io", Version: "v1", Resource: "applications"}, Namespaced: true},
	} {
		if err := reg.Add(k); err != nil {
			t.Fatalf("registry add %s: %v", k.Name, err)
		}
	}
	f, err := k8scache.NewFactory(k8scache.Config{
		Logger:   quietHandlerLogger(),
		Registry: reg,
		Clusters: []k8scache.ClusterRef{{ID: "alpha", DynamicClient: dyn, CoreClient: kfake.NewSimpleClientset()}},
	})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	if err := f.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(f.Stop)

	wantBPs, wantApps := 0, 0
	for _, o := range objs {
		if u, ok := o.(*unstructured.Unstructured); ok {
			switch u.GetKind() {
			case "Blueprint":
				wantBPs++
			case "Application":
				wantApps++
			}
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		bps, _, _ := f.List("alpha", "blueprint", labels.Everything())
		apps, _, _ := f.List("alpha", "application", labels.Everything())
		if len(bps) >= wantBPs && len(apps) >= wantApps {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	h := NewWithPDM(quietHandlerLogger(), &fakePDM{})
	h.SetK8sCache(f, k8scache.NewSARCache(), "X-Forwarded-User")
	return h, dyn
}

// sidebarFQDN is the Sovereign of the intent dependencies of the sidebar tests.
const sidebarFQDN = "hw310.omani.works"

// sidebarSim stands in for Git and for Flux's sovereign-intent in the tests
// of the sidebar overrides: a commit goes through the fake commit library,
// and a committed ConfigMap is applied at once to the fake cluster the routes
// read and to the cache the commit waits on.
type sidebarSim struct {
	*fake.Writer
	t       *testing.T
	dyn     *dynamicfake.FakeDynamicClient
	cluster string // the writer region of the dependencies
	mu      sync.Mutex
	cms     map[string]*unstructured.Unstructured // by namespace/name
}

func (s *sidebarSim) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	res, err := s.Writer.Commit(ctx, c)
	if err != nil || !res.Committed {
		return res, err
	}
	for _, fc := range c.Files {
		u := &unstructured.Unstructured{Object: map[string]interface{}{}}
		if yaml.Unmarshal(fc.Content, &u.Object) != nil || u.GetKind() != "ConfigMap" {
			continue
		}
		rc := s.dyn.Resource(cmGVR).Namespace(u.GetNamespace())
		if live, gerr := rc.Get(ctx, u.GetName(), metav1.GetOptions{}); gerr == nil {
			u.SetResourceVersion(live.GetResourceVersion())
			_, err = rc.Update(ctx, u, metav1.UpdateOptions{})
		} else {
			_, err = rc.Create(ctx, u, metav1.CreateOptions{})
		}
		if err != nil {
			s.t.Errorf("apply the committed ConfigMap %s/%s: %v", u.GetNamespace(), u.GetName(), err)
			continue
		}
		s.mu.Lock()
		s.cms[u.GetNamespace()+"/"+u.GetName()] = u
		s.mu.Unlock()
	}
	return res, nil
}

func (s *sidebarSim) Get(clusterID, kind, namespace, name string) *unstructured.Unstructured {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o := s.cms[namespace+"/"+name]; clusterID == s.cluster && kind == "configmap" && o != nil {
		return o.DeepCopy()
	}
	return nil
}

// Watch delivers nothing: the sim applies a commit before Commit returns.
func (s *sidebarSim) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	return make(chan intent.CacheEvent), func() {}
}

func (s *sidebarSim) deps(context.Context, string) (intent.Deps, error) {
	return intent.Deps{Git: s, Cache: s, ClusterID: s.cluster, FQDN: sidebarFQDN, SyncWait: 2 * time.Second}, nil
}

// file is the committed overrides file, "" when there is none.
func (s *sidebarSim) file(t *testing.T) string {
	t.Helper()
	b, _, err := s.Read(context.Background(), gitwrite.FleetIntent(sidebarFQDN), intent.OfferRepo, intent.SettingsPath(sidebarFQDN, intent.ConsoleSidebar.File))
	if err != nil {
		return ""
	}
	return string(b)
}

// withSidebarIntent opens the routes of h to Git through a sidebarSim whose
// writer region is cluster and which applies to dyn.
func withSidebarIntent(t *testing.T, h *Handler, dyn *dynamicfake.FakeDynamicClient, cluster string) *sidebarSim {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	s := &sidebarSim{Writer: w, t: t, dyn: dyn, cluster: cluster, cms: map[string]*unstructured.Unstructured{}}
	h.SetApplicationIntent(s.deps)
	return s
}

func consoleUIRouter(h *Handler) *chi.Mux {
	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/console-ui/sidebar-entries", h.HandleConsoleUISidebarEntries)
	r.Get("/api/v1/sovereigns/{id}/console-ui/sidebar-overrides", h.HandleConsoleUISidebarOverridesGet)
	r.Put("/api/v1/sovereigns/{id}/console-ui/sidebar-overrides", h.HandleConsoleUISidebarOverridesPut)
	return r
}

type sidebarEntriesResponse struct {
	Entries []SidebarEntry `json:"entries"`
	Parents []string       `json:"parents"`
}

func TestConsoleUISidebar_RoundTrip_MergedViewReflectsPut(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "hw310.omani.works")
	h, dyn := newConsoleUIRig(t,
		blueprintCR("bp-agenity", agenityConsoleUI, uiEndpoints),
		blueprintCR("bp-grafana", nil, uiEndpoints),
		blueprintCR("bp-valkey", nil, apiEndpoints),
		applicationCR("grafana", "monitoring", "bp-grafana"),
		applicationCR("cache", "acme", "bp-valkey"),
	)
	sim := withSidebarIntent(t, h, dyn, "alpha")
	r := consoleUIRouter(h)

	get := func() sidebarEntriesResponse {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/alpha/console-ui/sidebar-entries", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET sidebar-entries: %d %s", rec.Code, rec.Body.String())
		}
		var resp sidebarEntriesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return resp
	}
	find := func(resp sidebarEntriesResponse, id string) *SidebarEntry {
		for i := range resp.Entries {
			if resp.Entries[i].ID == id {
				return &resp.Entries[i]
			}
		}
		return nil
	}

	// 1. No ConfigMap yet → pure defaults: agenity enabled, grafana a
	//    disabled candidate, the api-only cache app absent.
	before := get()
	if len(before.Parents) == 0 || before.Parents[0] != "dashboard" {
		t.Fatalf("parents must be returned for the Settings dropdown: %+v", before.Parents)
	}
	if a := find(before, "bp-agenity"); a == nil || !a.Enabled || a.Source != "blueprint" || a.Overridden {
		t.Fatalf("agenity default wrong: %+v", a)
	}
	if g := find(before, "app:grafana"); g == nil || g.Enabled || g.Source != "application" || g.Route != "/app/grafana" {
		t.Fatalf("grafana candidate wrong: %+v", g)
	}
	if find(before, "app:cache") != nil {
		t.Fatalf("an api-only Application must not be a candidate")
	}

	// 2. GET overrides before any write → empty list, never 404.
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/alpha/console-ui/sidebar-overrides", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"entries":[]`)) {
		t.Fatalf("GET overrides (none stored): %d %s", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`hw310.omani.works`)) {
		t.Fatalf("allowedHosts must surface the Sovereign FQDN: %s", rec.Body.String())
	}

	// 3. Invalid PUT is refused with the problems listed and writes nothing.
	bad := `{"entries":[{"id":"app:grafana","enabled":true,"route":"https://evil.example/x","order":500,"parent":"settings"}]}`
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/sovereigns/alpha/console-ui/sidebar-overrides", bytes.NewBufferString(bad))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid PUT: want 400, got %d %s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{"parent domains", "between 0 and 100", `is not a mappable menu item`} {
		if !bytes.Contains(rec.Body.Bytes(), []byte(want)) {
			t.Fatalf("400 body must name %q: %s", want, rec.Body.String())
		}
	}
	if _, err := dyn.Resource(cmGVR).Namespace(sidebarOverridesNamespace).Get(context.Background(), sidebarOverridesConfigMap, metav1.GetOptions{}); err == nil {
		t.Fatalf("a refused PUT must not create the ConfigMap")
	}

	// 3b. A page id that the list of console pages does not carry is refused.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/v1/sovereigns/alpha/console-ui/sidebar-overrides", bytes.NewBufferString(`{"entries":[{"id":"page:no-such-view","enabled":true}]}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !bytes.Contains(rec.Body.Bytes(), []byte("is not a console page of this Sovereign")) {
		t.Fatalf("a PUT with an unknown page id: want 400 naming it, got %d %s", rec.Code, rec.Body.String())
	}
	if n := len(sim.Commits()); n != 0 || sim.file(t) != "" {
		t.Fatalf("a refused PUT must commit nothing: %d commits, file %q", n, sim.file(t))
	}

	// 4. Valid PUT commits the overrides file; once applied, the merged view
	//    reflects it.
	good := `{"entries":[
	  {"id":"app:grafana","enabled":true,"label":"Observability","route":"https://grafana.hw310.omani.works/","order":5,"parent":"cloud"},
	  {"id":"bp-agenity","enabled":false}
	]}`
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/v1/sovereigns/alpha/console-ui/sidebar-overrides", bytes.NewBufferString(good))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid PUT: %d %s", rec.Code, rec.Body.String())
	}
	commits := sim.Commits()
	wantPath := "clusters/hw310.omani.works/intent/settings/console-sidebar.yaml"
	if len(commits) != 1 || len(commits[0].Paths) != 1 || commits[0].Paths[0] != wantPath {
		t.Fatalf("a valid PUT must make one commit of %s: %+v", wantPath, commits)
	}
	if !strings.Contains(commits[0].Message, "Requested-Via: api") {
		t.Fatalf("the commit must say it came from the route: %q", commits[0].Message)
	}
	var put struct {
		ChangeID  string            `json:"changeId"`
		CommitSHA string            `json:"commitSha"`
		Entries   []SidebarOverride `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &put); err != nil {
		t.Fatal(err)
	}
	changeID := rec.Header().Get("Catalyst-Change-Id")
	if changeID == "" || put.ChangeID != changeID || put.CommitSHA != commits[0].SHA || len(put.Entries) != 2 {
		t.Fatalf("the answer must name the change %q and the commit %s: %s", changeID, commits[0].SHA, rec.Body.String())
	}
	var file unstructured.Unstructured
	if err := yaml.Unmarshal([]byte(sim.file(t)), &file.Object); err != nil {
		t.Fatal(err)
	}
	committed, _, _ := unstructured.NestedString(file.Object, "data", sidebarOverridesDataKey)
	var stored SidebarOverrides
	if err := json.Unmarshal([]byte(committed), &stored); err != nil || len(stored.Entries) != 2 ||
		stored.Entries[0].ID != "app:grafana" || stored.Entries[0].Label != "Observability" || stored.Entries[0].Parent != "cloud" ||
		stored.Entries[0].Order == nil || *stored.Entries[0].Order != 5 || stored.Entries[1].ID != "bp-agenity" || stored.Entries[1].Enabled {
		t.Fatalf("the committed overrides are not the PUT body: %v %s", err, committed)
	}
	if file.GetNamespace() != sidebarOverridesNamespace || file.GetName() != sidebarOverridesConfigMap || file.GetAnnotations()[intent.ChangeIDAnnotation] != changeID {
		t.Fatalf("the committed file is not the overrides ConfigMap of the change: %s", sim.file(t))
	}
	cm, err := dyn.Resource(cmGVR).Namespace(sidebarOverridesNamespace).Get(context.Background(), sidebarOverridesConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the applied ConfigMap must exist after PUT: %v", err)
	}
	if raw, _, _ := unstructured.NestedString(cm.Object, "data", sidebarOverridesDataKey); raw != committed {
		t.Fatalf("the applied payload is not the committed one: %s", raw)
	}

	after := get()
	g := find(after, "app:grafana")
	if g == nil || !g.Enabled || g.Label != "Observability" || g.Parent != "cloud" || g.Order != 5 || g.Route != "https://grafana.hw310.omani.works/" || !g.Overridden {
		t.Fatalf("merged grafana wrong: %+v", g)
	}
	if a := find(after, "bp-agenity"); a == nil || a.Enabled || !a.Overridden {
		t.Fatalf("merged agenity wrong: %+v", a)
	}

	// 5. Second PUT takes the UPDATE path and the read-back is the new list.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/v1/sovereigns/alpha/console-ui/sidebar-overrides", bytes.NewBufferString(`{"entries":[]}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("second PUT: %d %s", rec.Code, rec.Body.String())
	}
	if n := len(sim.Commits()); n != 2 {
		t.Fatalf("the second PUT must make a second commit: %d", n)
	}
	if err := yaml.Unmarshal([]byte(sim.file(t)), &file.Object); err != nil {
		t.Fatal(err)
	}
	if raw, _, _ := unstructured.NestedString(file.Object, "data", sidebarOverridesDataKey); !strings.Contains(raw, `"entries": []`) {
		t.Fatalf("the committed overrides after the reset: %s", raw)
	}
	reset := get()
	if a := find(reset, "bp-agenity"); a == nil || !a.Enabled || a.Overridden {
		t.Fatalf("clearing overrides must restore the default: %+v", a)
	}
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/alpha/console-ui/sidebar-overrides", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"entries":[]`)) {
		t.Fatalf("GET overrides after reset: %d %s", rec.Code, rec.Body.String())
	}
}

// TestConsoleUISidebar_PutCommitsForTheWriterRegionOnly: without the intent
// repository a PUT is refused with 503, and a PUT naming a cluster other than
// the writer region with 409; neither commits nor writes the cluster.
func TestConsoleUISidebar_PutCommitsForTheWriterRegionOnly(t *testing.T) {
	put := func(r *chi.Mux) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/v1/sovereigns/alpha/console-ui/sidebar-overrides", bytes.NewBufferString(`{"entries":[{"id":"bp-agenity","enabled":false}]}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rec, req)
		return rec
	}
	absent := func(dyn *dynamicfake.FakeDynamicClient) bool {
		_, err := dyn.Resource(cmGVR).Namespace(sidebarOverridesNamespace).Get(context.Background(), sidebarOverridesConfigMap, metav1.GetOptions{})
		return err != nil
	}

	h, dyn := newConsoleUIRig(t, blueprintCR("bp-agenity", agenityConsoleUI, uiEndpoints))
	if rec := put(consoleUIRouter(h)); rec.Code != http.StatusServiceUnavailable || !absent(dyn) {
		t.Fatalf("a PUT without the intent repository: want 503 and no ConfigMap, got %d %s", rec.Code, rec.Body.String())
	}

	h, dyn = newConsoleUIRig(t, blueprintCR("bp-agenity", agenityConsoleUI, uiEndpoints))
	sim := withSidebarIntent(t, h, dyn, "omega")
	rec := put(consoleUIRouter(h))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"not-intent-cluster"`) {
		t.Fatalf("a PUT naming another cluster than the writer region: want 409, got %d %s", rec.Code, rec.Body.String())
	}
	if n := len(sim.Commits()); n != 0 || sim.file(t) != "" || !absent(dyn) {
		t.Fatalf("a refused PUT must neither commit nor write the cluster: %d commits", n)
	}
}

func TestConsoleUISidebar_OverridesGate(t *testing.T) {
	h, dyn := newConsoleUIRig(t,
		blueprintCR("bp-agenity", agenityConsoleUI, uiEndpoints),
		blueprintCR("bp-grafana", nil, uiEndpoints),
		applicationCR("grafana", "monitoring", "bp-grafana"),
	)
	sim := withSidebarIntent(t, h, dyn, "alpha")
	r := consoleUIRouter(h)

	do := func(claims *auth.Claims, method string) int {
		req := httptest.NewRequest(method, "/api/v1/sovereigns/alpha/console-ui/sidebar-overrides", bytes.NewBufferString(`{"entries":[]}`))
		req.Header.Set("Content-Type", "application/json")
		if claims != nil {
			req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code
	}

	orgScoped := &auth.Claims{Email: "owner@acme.omani.homes", Tier: auth.OrgScopedTier, Org: "acme"}
	viewer := &auth.Claims{Email: "viewer@hw310.omani.works", Tier: "viewer"}
	admin := &auth.Claims{Email: "admin@hw310.omani.works", Tier: "admin"}

	for _, c := range []struct {
		name   string
		claims *auth.Claims
		method string
		want   int
	}{
		{"org-scoped GET refused", orgScoped, http.MethodGet, http.StatusForbidden},
		{"org-scoped PUT refused", orgScoped, http.MethodPut, http.StatusForbidden},
		{"viewer PUT refused", viewer, http.MethodPut, http.StatusForbidden},
		{"admin GET allowed", admin, http.MethodGet, http.StatusOK},
		{"admin PUT allowed", admin, http.MethodPut, http.StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := do(c.claims, c.method); got != c.want {
				t.Fatalf("want %d got %d", c.want, got)
			}
		})
	}
	if n := len(sim.Commits()); n != 1 {
		t.Fatalf("only the admin PUT commits: %d commits", n)
	}

	// The merged view stays readable for any session — the console renders
	// it on every page load; the gate protects the mapping, not the menu.
	readMerged := func(claims *auth.Claims) sidebarEntriesResponse {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/alpha/console-ui/sidebar-entries", nil)
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s must read the merged view: %d %s", claims.Email, rec.Code, rec.Body.String())
		}
		var resp sidebarEntriesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return resp
	}
	ids := func(resp sidebarEntriesResponse) map[string]bool {
		out := map[string]bool{}
		for _, e := range resp.Entries {
			out[e.ID] = true
		}
		return out
	}
	if got := ids(readMerged(viewer)); !got["bp-agenity"] || !got["app:grafana"] {
		t.Fatalf("a Sovereign session sees Blueprint entries AND Application candidates: %v", got)
	}
	// Scope follows the SOURCE (#6723 correction): an Org-scoped session keeps
	// the Blueprint-sourced Agenity entry — exactly as the former static row —
	// and never sees a Sovereign-level Application candidate.
	if got := ids(readMerged(orgScoped)); !got["bp-agenity"] || got["app:grafana"] {
		t.Fatalf("an Org-scoped session must see source=blueprint only: %v", got)
	}
	// And the OrgScopeGuard admits exactly that read — not the mapping store.
	if !orgaccess.RequestIsOrgSafe(http.MethodGet, "/api/v1/sovereigns/alpha/console-ui/sidebar-entries") {
		t.Fatalf("OrgScopeGuard must admit GET sidebar-entries for an Org session")
	}
	for _, denied := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/sovereigns/alpha/console-ui/sidebar-overrides"},
		{http.MethodPut, "/api/v1/sovereigns/alpha/console-ui/sidebar-overrides"},
		{http.MethodPut, "/api/v1/sovereigns/alpha/console-ui/sidebar-entries"},
		{http.MethodGet, "/api/v1/sovereigns/alpha/console-ui/sidebar-entries/extra"},
	} {
		if orgaccess.RequestIsOrgSafe(denied.method, denied.path) {
			t.Fatalf("OrgScopeGuard must deny %s %s for an Org session", denied.method, denied.path)
		}
	}
}

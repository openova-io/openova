package bootstrapkit

// A release of the kit whose workload waits for a definition that only a later
// release brings waits for that release in its dependsOn, never inside its own
// install.
//
// helm-controller runs a few releases at once (platform/flux/chart/values.yaml,
// --concurrent). A release that waits inside its install holds one of these
// places, and the release it waits for may then find none; a release that waits
// on dependsOn holds none.
//
// bp-model-gateway (slot 81) renders the meter in the primary
// (platform/model-gateway/chart/templates/meter.yaml). The meter lists
// organizations.orgs.openova.io (core/services/model-meter/meter/organizations.go):
// until the definition exists it runs, is not ready and asks again
// (core/services/model-meter/main.go, serveMeter). The definition is carried
// only by bp-catalyst-platform's crds/ (slot 13), which the kit suspends in
// every other region. A plain dependency would never be met there, so the
// dependency carries an expression (readyExpr) that takes a suspended release
// as passed: there the slot renders no meter.
//
// For each entry of laterDefinitions:
//
//	L1  the definition is in the later release's chart and not in the
//	    release's own chart (the reason for the entry still holds);
//	L2  the release depends on the later release, with exactly the
//	    expression ldwReadyExpr;
//	L3  the install and the upgrade wait for the workload (no disableWait):
//	    Ready then means that the gateway has a meter;
//	L4  spec.install.remediation.retries is -1.

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// laterDefinition is a release of the kit whose workload waits for a
// definition a later release brings.
type laterDefinition struct {
	Slot      string // the kit file of the release
	Release   string // metadata.name of its HelmRelease
	OwnChart  string // its chart, from the repository root
	WaitsFor  string // metadata.name of the CustomResourceDefinition
	From      string // the HelmRelease that brings the definition
	FromChart string // that release's chart, from the repository root
}

// ldwReadyExpr passes where the kit suspends the later release, and asks for
// Ready of its current generation where it does not. helm-controller evaluates
// the expression in place of its own check, so it states that check in full.
const ldwReadyExpr = "(has(dep.spec.suspend) && dep.spec.suspend) || " +
	"(has(dep.status.observedGeneration) && " +
	"dep.status.observedGeneration == dep.metadata.generation && " +
	"has(dep.status.conditions) && " +
	"dep.status.conditions.exists(c, c.type == 'Ready' && c.status == 'True'))"

var laterDefinitions = []laterDefinition{{
	Slot:      "81-bp-model-gateway.yaml",
	Release:   "bp-model-gateway",
	OwnChart:  "platform/model-gateway/chart",
	WaitsFor:  "organizations.orgs.openova.io",
	From:      "bp-catalyst-platform",
	FromChart: "products/catalyst/chart",
}}

// ldwActions are the two parts of a HelmRelease's spec that set the wait. They
// are field names: this file runs no Helm command and renders no chart. It is
// an array, not a slice, because the guard umbrella-deps (tools/guards) reads a
// string slice that starts with "install" as the arguments of a Helm command.
var ldwActions = [2]string{"install", "upgrade"}

// ldwCarries tells whether a chart has a YAML file naming the definition. A
// packed subchart is not read: a definition there would be the chart's own.
func ldwCarries(dir, name string) (bool, error) {
	found := false
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || found || (!strings.HasSuffix(p, ".yaml") && !strings.HasSuffix(p, ".yml")) {
			return nil
		}
		raw, err := os.ReadFile(p) //nolint:gosec // a chart file of this repository
		if err != nil {
			return err
		}
		text := string(raw)
		if !strings.Contains(text, "CustomResourceDefinition") {
			return nil
		}
		for _, line := range strings.Split(text, "\n") {
			if strings.TrimSpace(line) == "name: "+name {
				found = true
				break
			}
		}
		return nil
	})
	return found, err
}

// ldwRelease reads the named HelmRelease of a kit text.
func ldwRelease(raw []byte, name string) (map[string]any, error) {
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("no HelmRelease %s", name)
			}
			return nil, err
		}
		if doc != nil && doc["kind"] == "HelmRelease" && ftbDig(doc, "metadata", "name") == name {
			return doc, nil
		}
	}
}

// ldwJudge applies L2 to L4 to a release; from is the later release.
func ldwJudge(hr map[string]any, from string) []string {
	var out []string
	deps, _ := ftbDig(hr, "spec", "dependsOn").([]any)
	found := false
	for _, d := range deps {
		if ftbDig(d, "name") != from {
			continue
		}
		found = true
		if e := ftbDig(d, "readyExpr"); e != ldwReadyExpr {
			out = append(out, fmt.Sprintf("L2 its dependency on %s has the readyExpr %q: without exactly ldwReadyExpr it never starts where the kit suspends that release, or starts before it is Ready", from, fmt.Sprint(e)))
		}
	}
	if !found {
		out = append(out, fmt.Sprintf("L2 it does not depend on %s, which brings the definition: its install waits for it inside a place of helm-controller", from))
	}
	for _, a := range ldwActions {
		if ftbDig(hr, "spec", a, "disableWait") == true {
			out = append(out, fmt.Sprintf("L3 spec.%s.disableWait is true: the release is Ready with a workload that never came up", a))
		}
	}
	if r := ftbDig(hr, "spec", "install", "remediation", "retries"); r != -1 {
		out = append(out, fmt.Sprintf("L4 spec.install.remediation.retries is %v, not -1: the install gives up, and phase 1 reads the failed release as failed", r))
	}
	return out
}

// TestLaterDefinitionWait_KitWaitsOnTheDependency applies L1 to L4 to every entry.
func TestLaterDefinitionWait_KitWaitsOnTheDependency(t *testing.T) {
	root := repoRoot(t)
	for _, e := range laterDefinitions {
		if ok, err := ldwCarries(filepath.Join(root, e.FromChart), e.WaitsFor); err != nil || !ok {
			t.Errorf("%s: L1 %s does not carry %s (%v): the entry is stale", e.Release, e.FromChart, e.WaitsFor, err)
		}
		if ok, err := ldwCarries(filepath.Join(root, e.OwnChart), e.WaitsFor); err != nil || ok {
			t.Errorf("%s: L1 its own chart %s carries %s (%v): the entry is stale", e.Release, e.OwnChart, e.WaitsFor, err)
		}
		raw, err := os.ReadFile(filepath.Join(root, "clusters", "_template", "bootstrap-kit", e.Slot)) //nolint:gosec // a slot file of this repository
		if err != nil {
			t.Errorf("%s: %v", e.Release, err)
			continue
		}
		hr, err := ldwRelease(raw, e.Release)
		if err != nil {
			t.Errorf("%s: %v", e.Slot, err)
			continue
		}
		for _, p := range ldwJudge(hr, e.From) {
			t.Errorf("%s (%s): %s", e.Release, e.Slot, p)
		}
	}
}

// TestLaterDefinitionWait_EachRuleCanFail proves the judge is not vacuous: each
// shape breaks the rules named and no other.
func TestLaterDefinitionWait_EachRuleCanFail(t *testing.T) {
	action := func(disableWait bool, retries int) map[string]any {
		return map[string]any{"disableWait": disableWait, "remediation": map[string]any{"retries": retries}}
	}
	const from = "bp-catalyst-platform"
	on := func(name, expr string) map[string]any {
		d := map[string]any{"name": name}
		if expr != "" {
			d["readyExpr"] = expr
		}
		return d
	}
	waits, never, holds := action(false, -1), action(true, -1), on(from, ldwReadyExpr)
	for name, c := range map[string]struct {
		install, upgrade map[string]any
		dependsOn        map[string]any
		want             string
	}{
		"waits for the later release and its workload": {waits, waits, holds, ""},
		"does not depend on the later release":         {waits, waits, on("bp-cilium", ""), "L2"},
		"depends on it with Flux's own check":          {waits, waits, on(from, ""), "L2"},
		"depends on it with another expression":        {waits, waits, on(from, "true"), "L2"},
		"does not wait for its workload":               {never, never, holds, "L3 L3"},
		"gives up after five installs":                 {action(false, 5), waits, holds, "L4"},
	} {
		hr := map[string]any{"spec": map[string]any{"install": c.install, "upgrade": c.upgrade,
			"dependsOn": []any{c.dependsOn}}}
		var rules []string
		got := ldwJudge(hr, from)
		for _, p := range got {
			rules = append(rules, strings.Fields(p)[0])
		}
		if strings.Join(rules, " ") != c.want {
			t.Errorf("a release that %s breaks %q, want %q: %v", name, strings.Join(rules, " "), c.want, got)
		}
	}
}

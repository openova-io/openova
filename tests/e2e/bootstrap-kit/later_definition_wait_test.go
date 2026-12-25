package bootstrapkit

// A release of the kit whose workload waits for a definition that only a later
// release brings, and that cannot depend on that release, waits for its
// workload long enough for the later release to arrive, and never gives up its
// install.
//
// bp-model-gateway (slot 81) renders the meter in the primary
// (platform/model-gateway/chart/templates/meter.yaml). The meter lists
// organizations.orgs.openova.io (core/services/model-meter/meter/organizations.go):
// until the definition exists it runs, is not ready and asks again
// (core/services/model-meter/main.go, serveMeter). The definition is carried
// only by bp-catalyst-platform's crds/ (slot 13), which the kit suspends in
// every other region, so slot 81 cannot depend on it (render test R11). The
// release therefore waits for its workload: Ready then means that the gateway
// has a meter. Its wait must outlast the later release's own install, because
// the phase-1 watch of catalyst-api reads a failed install as failed, and its
// install is retried for ever.
//
// For each entry of laterDefinitions:
//
//	L1  the definition is in the later release's chart and not in the
//	    release's own chart (the reason for the entry still holds);
//	L2  the release does not depend on the later release (if it did, the
//	    dependency would wait for the definition and the entry is stale);
//	L3  the install and the upgrade wait for the workload (no disableWait),
//	    and the install longer than the later release's install timeout, which
//	    starts no earlier than this release's may;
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
	"time"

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
	FromSlot  string // the kit file of that release
	FromChart string // that release's chart, from the repository root
}

var laterDefinitions = []laterDefinition{{
	Slot:      "81-bp-model-gateway.yaml",
	Release:   "bp-model-gateway",
	OwnChart:  "platform/model-gateway/chart",
	WaitsFor:  "organizations.orgs.openova.io",
	From:      "bp-catalyst-platform",
	FromSlot:  "13-bp-catalyst-platform.yaml",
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

// ldwInstallTimeout is the install timeout of a release: spec.install.timeout,
// else spec.timeout, else Flux's default.
func ldwInstallTimeout(hr map[string]any) (time.Duration, error) {
	d, _, err := ftbDuration(hr, ftbFluxDefault, []string{"spec", "install", "timeout"}, []string{"spec", "timeout"})
	return d, err
}

// ldwJudge applies L2 to L4 to a release; later is the later release.
func ldwJudge(hr, later map[string]any, from string) []string {
	var out []string
	deps, _ := ftbDig(hr, "spec", "dependsOn").([]any)
	for _, d := range deps {
		if ftbDig(d, "name") == from {
			out = append(out, fmt.Sprintf("L2 it depends on %s, which waits for the definition: the entry is stale, remove it", from))
		}
	}
	for _, a := range ldwActions {
		if ftbDig(hr, "spec", a, "disableWait") == true {
			out = append(out, fmt.Sprintf("L3 spec.%s.disableWait is true: the release is Ready with a workload that never came up", a))
		}
	}
	own, err := ldwInstallTimeout(hr)
	other, errLater := ldwInstallTimeout(later)
	if err := errors.Join(err, errLater); err != nil {
		out = append(out, fmt.Sprintf("L3 %v", err))
	} else if own <= other {
		out = append(out, fmt.Sprintf("L3 the install waits %s, not longer than the install of %s may take (%s): it fails before the definition arrives, and phase 1 reads the failed release as failed", own, from, other))
	}
	if r := ftbDig(hr, "spec", "install", "remediation", "retries"); r != -1 {
		out = append(out, fmt.Sprintf("L4 spec.install.remediation.retries is %v, not -1: the install gives up before %s brings the definition, and phase 1 reads the failed release as failed", r, from))
	}
	return out
}

// TestLaterDefinitionWait_KitDoesNotGiveUp applies L1 to L4 to every entry.
func TestLaterDefinitionWait_KitDoesNotGiveUp(t *testing.T) {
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
		laterRaw, err := os.ReadFile(filepath.Join(root, "clusters", "_template", "bootstrap-kit", e.FromSlot)) //nolint:gosec // a slot file of this repository
		if err != nil {
			t.Errorf("%s: %v", e.Release, err)
			continue
		}
		later, err := ldwRelease(laterRaw, e.From)
		if err != nil {
			t.Errorf("%s: %v", e.FromSlot, err)
			continue
		}
		for _, p := range ldwJudge(hr, later, e.From) {
			t.Errorf("%s (%s): %s", e.Release, e.Slot, p)
		}
	}
}

// TestLaterDefinitionWait_EachRuleCanFail proves the judge is not vacuous: each
// shape breaks the rules named and no other.
func TestLaterDefinitionWait_EachRuleCanFail(t *testing.T) {
	action := func(timeout string, disableWait bool, retries int) map[string]any {
		return map[string]any{"timeout": timeout, "disableWait": disableWait, "remediation": map[string]any{"retries": retries}}
	}
	later := map[string]any{"spec": map[string]any{"install": action("30m", true, -1)}}
	for name, c := range map[string]struct {
		install, upgrade map[string]any
		dependsOn        string
		want             string
	}{
		"waits long and never gives up":   {action("60m", false, -1), action("60m", false, 3), "bp-cilium", ""},
		"gives up after a short wait":     {action("10m", false, 5), action("10m", false, 3), "bp-cilium", "L3 L4"},
		"does not wait for its workload":  {action("60m", true, -1), action("60m", true, 3), "bp-cilium", "L3 L3"},
		"depends on the later release":    {action("60m", false, -1), action("60m", false, 3), "bp-catalyst-platform", "L2"},
		"waits as long as the later one":  {action("30m", false, -1), action("60m", false, 3), "bp-cilium", "L3"},
		"names a timeout that is no time": {action("long", false, -1), action("60m", false, 3), "bp-cilium", "L3"},
	} {
		hr := map[string]any{"spec": map[string]any{"install": c.install, "upgrade": c.upgrade,
			"dependsOn": []any{map[string]any{"name": c.dependsOn}}}}
		var rules []string
		got := ldwJudge(hr, later, "bp-catalyst-platform")
		for _, p := range got {
			rules = append(rules, strings.Fields(p)[0])
		}
		if strings.Join(rules, " ") != c.want {
			t.Errorf("a release that %s breaks %q, want %q: %v", name, strings.Join(rules, " "), c.want, got)
		}
	}
}

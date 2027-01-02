package k8scache

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestMachineKindsGrantedToTheCatalystAPI ties the kinds of the group
// machines.openova.io the cache registers (DefaultKinds, which the run routes
// and the Machines page read through) to the rules of catalyst-api's
// ClusterRole (INF-455). The template carries no Helm directive but comments, so
// the file without those comments is the rendered role. It holds three things:
//   - the three rules of the group, verb by verb: machines and machinesources
//     read-only; machineruns read, created and updated (no patch, no delete);
//     patchpolicies and maintenancewindows read-only; scanpolicies and
//     hardeningbaselines read-only (INF-490); testscopes read-only, with patch
//     on their status alone, where the kill route writes (INF-515);
//   - nothing wider: no wildcard group, resource or verb reaches the group, and
//     the role names no other resource of it;
//   - every kind of the group in DefaultKinds has its rule, so a kind added to
//     the cache without its grant fails here instead of never syncing live.
func TestMachineKindsGrantedToTheCatalystAPI(t *testing.T) {
	const group = "machines.openova.io"
	raw, err := os.ReadFile("../../../../chart/templates/clusterrole-cutover-driver.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// Helm drops a template comment with all that stands in it, so a rule inside
	// one is not granted: it goes before the rules are read.
	raw = regexp.MustCompile(`(?s)\{\{(- )?/\*.*?\*/( -)?\}\}`).ReplaceAll(raw, nil)
	if bytes.Contains(raw, []byte("{{")) {
		t.Fatal("the ClusterRole template carries a Helm directive: render it before reading its rules")
	}
	type rule struct {
		APIGroups []string `yaml:"apiGroups"`
		Resources []string `yaml:"resources"`
		Verbs     []string `yaml:"verbs"`
	}
	type role struct {
		Kind  string `yaml:"kind"`
		Rules []rule `yaml:"rules"`
	}
	verbs := map[string]map[string]bool{}
	named := map[string]int{}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var r role
		if err := dec.Decode(&r); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("the ClusterRole does not parse: %v", err)
		}
		if r.Kind != "ClusterRole" {
			continue
		}
		for _, ru := range r.Rules {
			if slices.Contains(ru.APIGroups, "*") {
				t.Errorf("a rule grants %v on every group", ru.Verbs)
			}
			if !slices.Contains(ru.APIGroups, group) {
				continue
			}
			if slices.Contains(ru.Verbs, "*") {
				t.Errorf("a rule of %s grants every verb on %v", group, ru.Resources)
			}
			for _, res := range ru.Resources {
				if strings.Contains(res, "*") {
					t.Errorf("a rule of %s grants %v on the wildcard %q", group, ru.Verbs, res)
					continue
				}
				named[res]++
				if verbs[res] == nil {
					verbs[res] = map[string]bool{}
				}
				for _, v := range ru.Verbs {
					verbs[res][v] = true
				}
			}
		}
	}
	read := []string{"get", "list", "watch"}
	want := map[string][]string{
		"machines":           read,
		"machinesources":     read,
		"machineruns":        {"create", "get", "list", "update", "watch"},
		"patchpolicies":      read,
		"maintenancewindows": read,
		"scanpolicies":       read,
		"hardeningbaselines": read,
		"testscopes":         read,
		"testscopes/status":  {"patch"},
		"machineworkers":     read,
	}
	if got := slices.Sorted(maps.Keys(verbs)); !slices.Equal(got, slices.Sorted(maps.Keys(want))) {
		t.Errorf("the role names %v of %s, want exactly %v", got, group, slices.Sorted(maps.Keys(want)))
	}
	for res, w := range want {
		if got := slices.Sorted(maps.Keys(verbs[res])); named[res] != 1 || !slices.Equal(got, w) {
			t.Errorf("%s of %s: %d rules name it and they grant %v, want one rule and exactly %v", res, group, named[res], got, w)
		}
	}
	var cached []string
	for _, k := range DefaultKinds {
		if k.GVR.Group != group {
			continue
		}
		cached = append(cached, k.GVR.Resource)
		for _, v := range read {
			if !verbs[k.GVR.Resource][v] {
				t.Errorf("the cache registers kind %q (%s) but the role does not grant %q on it: its informer is refused", k.Name, k.GVR.Resource, v)
			}
		}
	}
	slices.Sort(cached)
	kinds := slices.DeleteFunc(slices.Sorted(maps.Keys(want)), func(res string) bool { return strings.Contains(res, "/") }) // a subresource is no kind
	if !slices.Equal(cached, kinds) {
		t.Errorf("the cache registers %v of %s, the role grants %v: each kind needs its rule and each rule its kind", cached, group, kinds)
	}
}

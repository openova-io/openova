package k8scache

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestDefaultKinds_AccessSession pins the session kind of bp-guacamole that
// the Sessions page of the console lists through /k8s/accesssession
// (ACC-122): its exact group, version and resource, namespaced, optional (a
// cluster without the Blueprint still starts the cache), not sensitive, and
// both its name and its plural resolve to it.
func TestDefaultKinds_AccessSession(t *testing.T) {
	r := NewRegistry()
	for _, k := range DefaultKinds {
		if err := r.Add(k); err != nil {
			t.Fatalf("Add %q: %v", k.Name, err)
		}
	}
	for _, key := range []string{KindAccessSession, "accesssessions"} {
		k, ok := r.Get(key)
		got := fmt.Sprintf("%v %s %s/%s/%s %v %v %v", ok, k.Name, k.GVR.Group, k.GVR.Version, k.GVR.Resource, k.Namespaced, k.Optional, k.Sensitive)
		if want := "true accesssession access.openova.io/v1alpha1/accesssessions true true false"; got != want {
			t.Errorf("%q resolves to %q, want %q", key, got, want)
		}
	}
}

// TestAccessSessionRBAC holds the verbs the console's reads need, and no
// more: catalyst-api's ClusterRole reads the three kinds of the group
// access.openova.io the access pages read (accesstargets, accessgrants,
// accesssessions) with get, list and watch only, else the cache never syncs a
// kind (and the page reads nothing on a live Sovereign) or the service account
// could change the targets, the grants or the sessions of the access tool
// outside the intent routes. It reads the ClusterRole as YAML and joins, per
// kind, the verbs of EVERY rule that reaches the kind or any subresource of
// it (accesssessions/status, accessgrants/*), by its name or by a wildcard of
// the group or the resource, so a second rule, a subresource rule or a
// wildcard that grants a write verb fails it too.
func TestAccessSessionRBAC(t *testing.T) {
	raw, err := os.ReadFile("../../../../chart/templates/clusterrole-cutover-driver.yaml")
	if err != nil {
		t.Fatal(err)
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
	kinds := []string{"accesstargets", "accessgrants", "accesssessions"}
	// Whether a resource of a rule reaches the kind k or a subresource of it.
	reaches := func(res, k string) bool {
		return res == k || res == "*" || strings.HasPrefix(res, k+"/") || strings.HasPrefix(res, "*/")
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
			if !slices.Contains(ru.APIGroups, "access.openova.io") && !slices.Contains(ru.APIGroups, "*") {
				continue
			}
			for _, k := range kinds {
				if slices.Contains(ru.Resources, k) {
					named[k]++
				}
				if !slices.ContainsFunc(ru.Resources, func(res string) bool { return reaches(res, k) }) {
					continue
				}
				if verbs[k] == nil {
					verbs[k] = map[string]bool{}
				}
				for _, v := range ru.Verbs {
					verbs[k][v] = true
				}
			}
		}
	}
	for _, k := range kinds {
		got := slices.Sorted(maps.Keys(verbs[k]))
		if named[k] != 1 || !slices.Equal(got, []string{"get", "list", "watch"}) {
			t.Errorf(`%s of group access.openova.io: %d rules name it and the rules that reach it or a subresource of it grant %v; want one rule by name and exactly [get list watch]`, k, named[k], got)
		}
	}
}

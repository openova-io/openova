package k8scache

import (
	"os"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestPolicyKindsGrantedToTheCatalystAPI ties the kinds of the group
// policies.kyverno.io the cache registers to the rules of catalyst-api's
// ClusterRole: a kind registered without get, list and watch has its informer
// refused on a live cluster, and the policies route then leaves its objects
// out. No rule of the group grants another verb.
func TestPolicyKindsGrantedToTheCatalystAPI(t *testing.T) {
	const group = "policies.kyverno.io"
	raw, err := os.ReadFile("../../../../chart/templates/clusterrole-cutover-driver.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var role struct {
		Rules []struct {
			APIGroups []string `yaml:"apiGroups"`
			Resources []string `yaml:"resources"`
			Verbs     []string `yaml:"verbs"`
		} `yaml:"rules"`
	}
	if err := yaml.Unmarshal(raw, &role); err != nil {
		t.Fatalf("the ClusterRole does not parse: %v", err)
	}
	read := []string{"get", "list", "watch"}
	granted := map[string][]string{}
	for _, r := range role.Rules {
		if !slices.Contains(r.APIGroups, group) {
			continue
		}
		for _, v := range r.Verbs {
			if !slices.Contains(read, v) {
				t.Errorf("a rule of %s grants %q on %v: the API only reads policies", group, v, r.Resources)
			}
		}
		for _, res := range r.Resources {
			granted[res] = append(granted[res], r.Verbs...)
		}
	}
	registered := 0
	for _, k := range DefaultKinds {
		if k.GVR.Group != group {
			continue
		}
		registered++
		for _, v := range read {
			if !slices.Contains(granted[k.GVR.Resource], v) {
				t.Errorf("the cache registers kind %q but the role does not grant %q on %s: its informer is refused", k.Name, v, k.GVR.Resource)
			}
		}
	}
	if registered == 0 {
		t.Fatalf("the cache registers no kind of %s: nothing was compared", group)
	}
}

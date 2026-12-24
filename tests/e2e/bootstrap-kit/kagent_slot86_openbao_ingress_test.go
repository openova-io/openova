package bootstrapkit

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestKagentSlot86_BirthJobsReachOpenBao holds that the namespace of each birth
// Job of the slot is admitted by NetworkPolicy openbao-default-deny, which
// bp-plane-isolation renders from its own values (slot 26b sets no components).
// bp-openbao's peer trust admits a birth Job only with peers, so without the
// entry no value of the slot is born on a Sovereign of one region.
func TestKagentSlot86_BirthJobsReachOpenBao(t *testing.T) {
	k := k86Load(t)
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "platform", "plane-isolation", "chart", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(b, &values); err != nil {
		t.Fatal(err)
	}
	admitted := k86Strs(k86Get(k86Component(k86Get(values, "components"), "openbao"), "allowIngressFrom"))
	jobs := 0
	for _, rel := range []string{"substrate", "substrate-atelet"} {
		for _, j := range k86All(k.upstream[rel], "Job") {
			if k86Str(k86Get(j, "spec", "template", "metadata", "labels", "app.kubernetes.io/name")) != "secrets-birth" {
				continue
			}
			jobs++
			if ns := k86Str(k86Get(j, "metadata", "namespace")); !k86Has(admitted, ns) {
				t.Errorf("Job %s logs in at OpenBao from namespace %s, which openbao-default-deny does not admit (platform/plane-isolation/chart/values.yaml, component openbao, allowIngressFrom)", k86Str(k86Get(j, "metadata", "name")), ns)
			}
		}
	}
	if jobs == 0 {
		t.Fatal("slot 86 renders no birth Job: nothing was judged")
	}
}

// k86Component is the component of a namespace.
func k86Component(l any, namespace string) any {
	for _, c := range k86List(l) {
		if k86Str(k86Get(c, "namespace")) == namespace {
			return c
		}
	}
	return nil
}

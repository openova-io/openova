package bootstrapkit

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const k86DatabaseClients = "bp-kagent-organization-database-clients"

// TestKagentSlot86_TheSignerTakesItsDatabaseClientsFromTheList holds the way an
// Organization's kagent controller gets a client certificate for its session
// database: the release bp-kagent reads the list the Organization controller
// writes, Flux watches that list, the controller may write that one ConfigMap
// of flux-system and no other, and a line of the list reaches the signer.
func TestKagentSlot86_TheSignerTakesItsDatabaseClientsFromTheList(t *testing.T) {
	k := k86Load(t)

	var entry map[string]any
	for _, d := range k.docs {
		if d["kind"] != "HelmRelease" || k86Str(k86Get(d, "metadata", "name")) != "bp-kagent" {
			continue
		}
		for _, v := range k86List(k86Get(d, "spec", "valuesFrom")) {
			if k86Str(k86Get(v, "name")) == k86DatabaseClients {
				entry, _ = v.(map[string]any)
			}
		}
	}
	want := map[string]any{"kind": "ConfigMap", "name": k86DatabaseClients, "valuesKey": "values.yaml", "optional": true}
	if !reflect.DeepEqual(entry, want) {
		t.Errorf("the release bp-kagent reads the client list by %v, want %v", entry, want)
	}

	seed := k86Find(k.docs, "ConfigMap", k86DatabaseClients)
	if ns := k86Str(k86Get(seed, "metadata", "namespace")); ns != "flux-system" {
		t.Errorf("the seed lies in %q, want flux-system, the namespace of the release", ns)
	}
	if k86Str(k86Get(seed, "metadata", "labels", "reconcile.fluxcd.io/watch")) != "Enabled" {
		t.Error("the seed carries no label by which Flux sees a change of the list")
	}
	if k86Str(k86Get(seed, "metadata", "annotations", "kustomize.toolkit.fluxcd.io/ssa")) != "IfNotPresent" {
		t.Error("the kit would write the empty seed over the controller's list")
	}

	rules, err := json.Marshal(k86Get(k86Find(k.docs, "Role", "organization-controller-agent-database-clients"), "rules"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"apiGroups":[""],"resourceNames":["` + k86DatabaseClients + `"],"resources":["configmaps"],"verbs":["get","update"]}]`; string(rules) != want {
		t.Errorf("the controller's rights in flux-system are %s, want %s", rules, want)
	}

	// The document as Flux merges it: the slot's own values win.
	const client = "acme/kagent-controller=kagent_owner_user,kagent_readwrite_user"
	var list map[string]any
	if err := yaml.Unmarshal([]byte("substrate-podcert:\n  postgresClients: ["+`"`+client+`"`+"]\n"), &list); err != nil {
		t.Fatal(err)
	}
	r := k.releases["substrate"]
	merged, _ := r.values.(map[string]any)
	if merged == nil {
		t.Fatal("the release substrate has no values")
	}
	if merged["substrate-podcert"] != nil {
		t.Fatal("the slot sets substrate-podcert itself, so this test must merge the two")
	}
	merged["substrate-podcert"] = list["substrate-podcert"]
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	r.values = merged
	admitted := func(objs []map[string]any) (in []string) {
		for _, o := range objs {
			b, err := json.Marshal(o)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(b), client) {
				in = append(in, k86Str(o["kind"])+"/"+k86Str(k86Get(o, "metadata", "name")))
			}
		}
		return in
	}
	got := admitted(k86Helm(t, helmBin, filepath.Join(repoRoot(t), k86Chart), r))
	if want := []string{"Deployment/podcertificate-controller"}; !reflect.DeepEqual(got, want) {
		t.Errorf("a line of the list reaches %v, want %v", got, want)
	}
	if before := admitted(k.upstream["substrate"]); before != nil {
		t.Errorf("without the list %v already admits the Organization's client", before)
	}
}

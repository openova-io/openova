package bootstrapkit

// Each workload that signs in to the bus is the one the contract names.
//
// The secret store lets one service account of one namespace read the password
// of an account, and the bus gives the rights to the name the client states. So
// the test renders each chart with the whole kit's values and holds the name, the
// namespace and the service account of every signing Pod to
// docs/contracts/C3-bus-accounts.yaml, and its volume to the path of that account.
//
// A client is found by the address of the bus and never by its own word: each
// container that holds the address, in an argument, a variable or a
// configuration it reads, names an account, and so does each template that reads
// a value with the address (bus_clients_sec664_test.go).
//
// Every kit that installs a service with an account on the message bus installs
// the bus, and installs it first.
//
// The release of the bus writes the passwords of the accounts
// (platform/nats-jetstream/chart/templates/bus-accounts.yaml) and each service
// mounts its own: without the bus its Pods would wait for ever. So the release
// of each chart that mounts a password depends on bp-nats-jetstream, in the
// whole kit and in the two reduced ones, the local pack's and the hand-over
// scenario's, and every release on that way is in the same kit.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const busRelease = "bp-nats-jetstream"

// busKit is the releases of a kit by name.
func busKit(t *testing.T, repo, kustomization string) map[string]map[string]any {
	t.Helper()
	file := filepath.Join(repo, kustomization)
	out := map[string]map[string]any{}
	for _, k := range readYAMLDocs(t, file) {
		for _, r := range fbStrings(k["resources"]) {
			for _, d := range readYAMLDocs(t, filepath.Join(filepath.Dir(file), r)) {
				if fbStr(d, "kind") == "HelmRelease" {
					out[fbStr(d, "metadata", "name")] = d
				}
			}
		}
	}
	return out
}

// busCharts is the charts whose templates hold the class of an account's password, with their folders.
func busCharts(t *testing.T, repo string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, tree := range []string{"platform", "products"} {
		charts, err := filepath.Glob(filepath.Join(repo, tree, "*/chart/Chart.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range charts {
			meta := readYAMLDocs(t, c)[0]
			err := filepath.WalkDir(filepath.Join(filepath.Dir(c), "templates"), func(p string, d os.DirEntry, err error) error {
				if err != nil {
					if os.IsNotExist(err) {
						return nil
					}
					return err
				}
				if d.IsDir() {
					return nil
				}
				b, err := os.ReadFile(p) //nolint:gosec // a file of this repository
				if err == nil && strings.Contains(string(b), `include "openova.bus.secretProviderClass"`) {
					out[fbStr(meta, "name")] = filepath.Dir(c)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	return out
}

func TestEveryKitWithAServiceOnTheBusInstallsTheBusFirst(t *testing.T) {
	repo := repoRoot(t)
	charts := busCharts(t, repo)
	if charts["bp-catalyst-platform"] == "" || charts["bp-chargeback"] == "" {
		t.Fatalf("the charts that mount a password of the bus: %v", charts)
	}
	contract := readYAMLDocs(t, filepath.Join(repo, "docs/contracts/C3-bus-accounts.yaml"))[0]

	for kustomization, whole := range map[string]bool{
		"clusters/_template/bootstrap-kit/kustomization.yaml":       true,
		"clusters/_template/providers/local/kit/kustomization.yaml": false,
		"tests/hermetic/handover/fixtures/kit/kustomization.yaml":   false,
	} {
		t.Run(kustomization, func(t *testing.T) {
			kit := busKit(t, repo, kustomization)
			bus, ok := kit[busRelease]
			if !ok {
				t.Fatalf("the kit does not install %s", busRelease)
			}
			if got, want := fbStr(bus, "spec", "targetNamespace"), fbStr(contract, "server", "namespace"); got != want {
				t.Errorf("the bus runs in %q, and the passwords are born for a server in %q", got, want)
			}
			// What the birth of the passwords and their mounts need.
			for _, need := range []string{"bp-openbao", "bp-secrets-store-csi", "bp-external-secrets-stores"} {
				if !busDependsOn(kit, busRelease, need, map[string]bool{}) {
					t.Errorf("%s does not wait for %s in this kit", busRelease, need)
				}
			}
			services := 0
			for name, r := range kit {
				// The release that installs only the definitions of a chart runs none of its services.
				if charts[fbStr(r, "spec", "chart", "spec", "chart")] == "" || name == busRelease || ppGet(r, "spec", "values", "crdsAndController") == true {
					continue
				}
				services++
				if !busDependsOn(kit, name, busRelease, map[string]bool{}) {
					t.Errorf("%s mounts a password that %s writes and does not wait for it", name, busRelease)
				}
			}
			if services == 0 || (whole && services != len(charts)-1) {
				t.Errorf("%d releases of this kit mount a password of the bus, of the %d charts that do", services, len(charts)-1)
			}
		})
	}
}

// busDependsOn says whether a release waits for another one, by releases of the kit alone.
func busDependsOn(kit map[string]map[string]any, name, other string, seen map[string]bool) bool {
	r, ok := kit[name]
	if !ok || seen[name] {
		return false
	}
	seen[name] = true
	spec, _ := r["spec"].(map[string]any)
	for _, d := range fbNames(spec["dependsOn"]) {
		if _, ok := kit[d]; ok && (d == other || busDependsOn(kit, d, other, seen)) {
			return true
		}
	}
	return false
}

func TestEveryServiceSignsInWithTheAccountTheContractNames(t *testing.T) {
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	bin, err := exec.LookPath(helmBin)
	if err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	root := repoRoot(t)
	kit := meshKitDocs(t, os.DirFS(root), "clusters/_template/bootstrap-kit", ksvFixture(t, root))

	// account -> namespace/service account, by the contract.
	want := map[string]string{}
	contract := readYAMLDocs(t, filepath.Join(root, "docs/contracts/C3-bus-accounts.yaml"))[0]
	// The server itself, and the controller whose login stands in an Account object, by the contract too.
	other := map[string]bool{kiString(contract, "server", "namespace") + "/" + kiString(contract, "server", "serviceAccount"): true}
	for _, key := range []string{"accounts", "platformAccounts"} {
		list, _ := contract[key].([]any)
		for _, item := range list {
			a, _ := item.(map[string]any)
			// The JetStream controller states its login in an Account object, and an
			// account that no program opens has no Pod.
			if a["name"] == "stream-controller" {
				other[kiString(a, "namespace")+"/"+kiString(a, "serviceAccount")] = true
			}
			if a["connects"] == false || a["name"] == "stream-controller" {
				continue
			}
			want[kiString(a, "name")] = kiString(a, "namespace") + "/" + kiString(a, "serviceAccount")
		}
	}

	got := map[string]string{}
	judge := func(chart, own string, docs []map[string]any) {
		paths := map[string]string{} // namespace/class -> the objects it mounts
		for _, d := range docs {
			if kiString(d, "kind") == "SecretProviderClass" {
				paths[busNamespace(d, own)+"/"+kiString(d, "metadata", "name")] = kiString(d, "spec", "parameters", "objects")
			}
		}
		clients, loose := busClients(docs)
		for _, l := range loose {
			t.Errorf("%s: %s holds the address of the bus, and no container of the release reads it: name who signs in with it", chart, l)
		}
		for _, c := range clients {
			ns := busNamespace(c.doc, own)
			who := ns + "/" + kiString(c.pod, "serviceAccountName")
			if c.account == "" {
				if !other[who] {
					t.Errorf("%s: %s holds the address of the bus and names no account", chart, c.where)
				}
				continue
			}
			if want[c.account] != who {
				t.Errorf("%s: %s signs in as %q and runs as %s; the contract gives that account to %q", chart, c.where, c.account, who, want[c.account])
			}
			place := "/for/" + who + "/bus-" + c.account + "/e"
			mounts := false
			volumes, _ := c.pod["volumes"].([]any)
			for _, v := range volumes {
				mounts = mounts || strings.Contains(paths[ns+"/"+kiString(v, "csi", "volumeAttributes", "secretProviderClass")], place)
			}
			if !mounts {
				t.Errorf("%s: %s mounts no class with the path %s", chart, c.where, place)
			}
			got[c.account] = who
		}
	}
	rendered := busRenders(t, bin, root, kit, judge)
	t.Logf("judged %s", strings.Join(rendered, ", "))
	for account, who := range want {
		if got[account] == "" {
			t.Errorf("the contract gives the account %q to %s and no rendered Pod signs in with it", account, who)
		}
	}
}

func busNamespace(d map[string]any, own string) string {
	if ns := kiString(d, "metadata", "namespace"); ns != "" {
		return ns
	}
	return own
}

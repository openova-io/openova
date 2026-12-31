package bootstrapkit

// The firewall in front of the shared Gateway (ADR-0050, NET-626). The folders
// are built as Flux builds them; the pattern that keeps only the firewall files
// of the fleet intent folder is read from the chart that ships it.

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

const (
	sfFolder   = "clusters/_template/sovereign-firewall"
	sfTemplate = "platform/sovereign-tls-vars/chart/templates/firewall-kustomizations.yaml"
)

// sfBuild builds one folder that holds the given files.
func sfBuild(t *testing.T, files map[string]string) []map[string]any {
	t.Helper()
	mem := filesys.MakeFsInMemory()
	for name, text := range files {
		if err := mem.WriteFile(path.Join("/repo/x", name), []byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	docs, err := ppFluxBuild(mem, "./x", nil, types.LoadRestrictionsRootOnly)
	if err != nil {
		t.Fatal(err)
	}
	return docs
}

func sfRead(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), rel)) //nolint:gosec // a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSovereignFirewallFolderHoldsTheOneFirewall(t *testing.T) {
	docs := sfBuild(t, map[string]string{
		"kustomization.yaml": sfRead(t, sfFolder+"/kustomization.yaml"),
		"firewall.yaml":      sfRead(t, sfFolder+"/firewall.yaml"),
	})
	if len(docs) != 1 || docs[0]["kind"] != "WebApplicationFirewall" {
		t.Fatalf("%s builds to %v, want one WebApplicationFirewall", sfFolder, docs)
	}
	meta := docs[0]["metadata"].(map[string]any)
	if meta["name"] != "cilium-gateway" || meta["namespace"] != "kube-system" {
		t.Errorf("the firewall is %v/%v, want kube-system/cilium-gateway", meta["namespace"], meta["name"])
	}
	if a := meta["annotations"].(map[string]any); a["kustomize.toolkit.fluxcd.io/ssa"] != "IfNotPresent" {
		t.Errorf("annotations %v: the kit must create the object and never overwrite one", a)
	}
	if l := meta["labels"].(map[string]any); l["catalyst.openova.io/gateway-front"] != "true" {
		t.Errorf("labels %v: without the front label the console would remove this firewall", l)
	}
	spec := docs[0]["spec"].(map[string]any)
	if spec["mode"] != "detect" || spec["failureMode"] != "closed" {
		t.Errorf("mode %v, failureMode %v, want detect and closed", spec["mode"], spec["failureMode"])
	}
	hosts := spec["hostOverrides"].([]any)
	if len(hosts) == 0 || len(hosts) > 8 {
		t.Fatalf("%d hostOverrides, the definition takes 1 to 8", len(hosts))
	}
	if h := hosts[0].(map[string]any); h["host"] != "auth.${SOVEREIGN_FQDN}" || h["mode"] != "block" {
		t.Errorf("hostOverrides %v: the sign-in host must be in block mode", h)
	} else if h["requestBody"] != nil {
		t.Errorf("hostOverrides %v: the bodies of the sign-in host must be judged", h)
	}
	// The other entries only let bodies pass: a body over the limit is refused
	// also in detect, and an image layer or a Git push is larger.
	passing := map[any]bool{}
	for _, raw := range hosts[1:] {
		h := raw.(map[string]any)
		if len(h) != 2 || h["requestBody"] != "pass" {
			t.Errorf("hostOverrides %v: want a host whose bodies pass, and nothing else changed", h)
		}
		passing[h["host"]] = true
	}
	for _, name := range []string{"registry", "gitea"} {
		if !passing[name+".${SOVEREIGN_FQDN}"] {
			t.Errorf("the bodies of the host %s do not pass: an upload to it over 128 KiB would be refused", name)
		}
	}
}

// The front has the same owner in every region: sovereign-firewall-intent
// applies the front's file alone, sovereign-intent everything but it.
func TestTheFrontHasOneOwnerInTheIntentFolder(t *testing.T) {
	kustomization := func(from string, resources ...string) string {
		m := regexp.MustCompile(`(?m)^  patches:\n(?:    .*\n?)+`).FindAllString(sfRead(t, from), -1)
		if len(m) != 1 {
			t.Fatalf("%s holds %d lists of patches, want one", from, len(m))
		}
		return "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [" +
			strings.Join(resources, ", ") + "]\n" + regexp.MustCompile(`(?m)^  `).ReplaceAllString(m[0], "")
	}
	object := func(api, kind string) string {
		return "apiVersion: " + api + "\nkind: " + kind + "\nmetadata: {name: x}\n"
	}
	others := []string{
		object("v1", "ConfigMap"), object("batch/v1", "CronJob"), object("orgs.openova.io/v1", "Organization"),
		object("access.openova.io/v1alpha1", "UserAccess"), object("catalyst.openova.io/v1", "Environment"),
		object("compose.openova.io/v1alpha1", "WorkloadPool"), object("compose.openova.io/v1alpha1", "Web"),
		object("compose.openova.io/v1alpha1", "WebApplicationFirewall"),
	}
	files := map[string]string{"others.yaml": strings.Join(others, "---\n"), "firewall.yaml": fsFile}

	files["kustomization.yaml"] = kustomization(sfTemplate, "others.yaml", "firewall.yaml")
	docs := sfBuild(t, files)
	if len(docs) != 1 || ftbDig(docs[0], "metadata", "name") != "cilium-gateway" {
		t.Errorf("sovereign-firewall-intent applies %v, want the front alone", docs)
	}
	// Before anybody changes the firewall the folder holds none.
	files["kustomization.yaml"] = kustomization(sfTemplate, "others.yaml")
	if docs := sfBuild(t, files); len(docs) != 0 {
		t.Errorf("without a front's file sovereign-firewall-intent applies %v, want nothing", docs)
	}
	files["kustomization.yaml"] = kustomization(fsIntent, "others.yaml", "firewall.yaml")
	docs = sfBuild(t, files)
	if len(docs) != len(others) {
		t.Errorf("sovereign-intent applies %d objects, want the %d that are not the front", len(docs), len(others))
	}
	for _, d := range docs {
		if ftbDig(d, "metadata", "name") == "cilium-gateway" {
			t.Error("sovereign-intent applies the front too")
		}
	}
}

package bootstrapkit

// The firewalls in front of the shared Gateway (ADR-0050, NET-626) and of the
// console's own (NET-634). The folders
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

// The console's own Gateway has a firewall of its own, under the name the
// console gives the firewall of that Gateway.
func TestSovereignFirewallFolderHoldsTheConsolesFirewall(t *testing.T) {
	const folder = sfFolder + "/console"
	docs := sfBuild(t, map[string]string{
		"kustomization.yaml": sfRead(t, folder+"/kustomization.yaml"),
		"firewall.yaml":      sfRead(t, folder+"/firewall.yaml"),
	})
	if len(docs) != 1 || docs[0]["kind"] != "WebApplicationFirewall" {
		t.Fatalf("%s builds to %v, want one WebApplicationFirewall", folder, docs)
	}
	d := docs[0]
	for _, w := range [][]string{
		{fsOwn.object, "metadata", "name"},
		{"kube-system", "metadata", "namespace"},
		{"IfNotPresent", "metadata", "annotations", "kustomize.toolkit.fluxcd.io/ssa"},
		{fsOwn.label, "metadata", "labels", "catalyst.openova.io/gateway-front"},
		{fsOwn.gateway, "spec", "gatewayRef", "name"},
		{"detect", "spec", "mode"},
		{"closed", "spec", "failureMode"},
	} {
		want, field := w[0], w[1:]
		if got := ftbDig(d, field...); got != want {
			t.Errorf("%s is %v, want %s", strings.Join(field, "."), got, want)
		}
	}
	if h := ftbDig(d, "spec", "organizationHosts"); h != nil {
		t.Errorf("the kit names the hosts of Organizations, which the organization controller writes: %v", h)
	}
	hosts, _ := ftbDig(d, "spec", "hostOverrides").([]any)
	got := map[any]map[string]any{}
	for _, raw := range hosts {
		h := raw.(map[string]any)
		got[h["host"]] = h
	}
	if h := got["marketplace.${SOVEREIGN_FQDN}"]; h["mode"] != "block" || h["requestBody"] != nil {
		t.Errorf("the storefront reads %v, want mode block with its bodies judged", h)
	}
	for _, name := range []string{"console", "api"} {
		if h := got[name+".${SOVEREIGN_FQDN}"]; h["mode"] != nil || h["requestBody"] != "pass" {
			t.Errorf("the host %s reads %v, want a host whose bodies pass and nothing else changed", name, h)
		}
	}
}

// Each front has the same owner in every region: the Kustomization of its
// Gateway applies that front's file alone, sovereign-intent everything but both.
func TestTheFrontHasOneOwnerInTheIntentFolder(t *testing.T) {
	kustomization := func(from, front string, resources ...string) string {
		m := regexp.MustCompile(`(?m)^  patches:\n(?:    .*\n?)+`).FindAllString(sfRead(t, from), -1)
		if len(m) != 1 {
			t.Fatalf("%s holds %d lists of patches, want one", from, len(m))
		}
		return "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [" +
			strings.Join(resources, ", ") + "]\n" + regexp.MustCompile(`(?m)^  `).ReplaceAllString(strings.ReplaceAll(m[0], "{{ $f.front }}", front), "")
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
	files := map[string]string{"others.yaml": strings.Join(others, "---\n"), "firewall.yaml": fsShared.file(), "console.yaml": fsOwn.file()}

	for _, side := range []fsSide{fsShared, fsOwn} {
		files["kustomization.yaml"] = kustomization(sfTemplate, side.label, "others.yaml", "firewall.yaml", "console.yaml")
		docs := sfBuild(t, files)
		if len(docs) != 1 || ftbDig(docs[0], "metadata", "name") != side.object {
			t.Errorf("the intent Kustomization of %s applies %v, want its front alone", side.gateway, docs)
		}
		// Before anybody changes the firewall the folder holds none.
		files["kustomization.yaml"] = kustomization(sfTemplate, side.label, "others.yaml")
		if docs := sfBuild(t, files); len(docs) != 0 {
			t.Errorf("without a front's file the intent Kustomization of %s applies %v, want nothing", side.gateway, docs)
		}
	}
	files["kustomization.yaml"] = kustomization(fsIntent, "", "others.yaml", "firewall.yaml", "console.yaml")
	docs := sfBuild(t, files)
	if len(docs) != len(others) {
		t.Errorf("sovereign-intent applies %d objects, want the %d that are no front", len(docs), len(others))
	}
	for _, d := range docs {
		if ftbDig(d, "metadata", "labels", "catalyst.openova.io/gateway-front") != nil {
			t.Errorf("sovereign-intent applies the front %v too", ftbDig(d, "metadata", "name"))
		}
	}
}

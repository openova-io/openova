package intent

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// consoleKitFirewall is the kit's firewall in front of the console's own
// Gateway, read from its file.
func consoleKitFirewall(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	b, err := os.ReadFile(repoRoot + "/clusters/_template/sovereign-firewall/console/firewall.yaml")
	if err != nil {
		t.Fatal(err)
	}
	obj := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte(strings.ReplaceAll(string(b), "${SOVEREIGN_FQDN}", "example.invalid")), &obj.Object); err != nil {
		t.Fatal(err)
	}
	return obj
}

// TestTheKitsConsoleFirewallFitsTheDefinition: the console finds the object by
// the name it gives the firewall of a Gateway, and the definition takes it, with
// and without the hosts of Organizations.
func TestTheKitsConsoleFirewallFitsTheDefinition(t *testing.T) {
	obj := consoleKitFirewall(t)
	if want := FirewallName(consoleGateway); obj.GetName() != want || obj.GetNamespace() != "kube-system" {
		t.Errorf("the kit's object is %s/%s, the console looks for kube-system/%s", obj.GetNamespace(), obj.GetName(), want)
	}
	if errs := Validate(obj); len(errs) != 0 {
		t.Errorf("the kit's object does not match its definition: %v", errs)
	}
	if v, _, _ := unstructured.NestedString(obj.Object, "spec", "ruleSet", "version"); v != FirewallRuleSetVersion {
		t.Errorf("the kit asks for rule set %q, the console writes %q", v, FirewallRuleSetVersion)
	}
	setOrganizationHosts(t, obj)
	if errs := Validate(obj); len(errs) != 0 {
		t.Errorf("with the hosts of an Organization the object does not match its definition: %v", errs)
	}
}

func setOrganizationHosts(t *testing.T, obj *unstructured.Unstructured) {
	t.Helper()
	if err := unstructured.SetNestedMap(obj.Object, map[string]interface{}{
		"serverNames":  []interface{}{"*.acme.omani.homes"},
		"certificates": []interface{}{map[string]interface{}{"name": "cilium-secrets/kube-system-org-wildcard-tls-acme-omani-homes"}},
	}, "spec", "organizationHosts"); err != nil {
		t.Fatal(err)
	}
}

// TestTheConsoleFirewallsFile: the first change keeps the label that tells its
// front from the shared one, and leaves the Organizations' hosts to the
// organization controller. The removal waits until the Gateway holds its public
// ports, which are 8443 and 8080 for this Gateway and for no other.
func TestTheConsoleFirewallsFile(t *testing.T) {
	f, c, d := newTest(t)
	ctx := context.Background()
	live := consoleKitFirewall(t)
	setOrganizationHosts(t, live)
	c.set(live)
	gateway := func(name string, ports ...int64) *unstructured.Unstructured {
		gw := frontedGateway(ports...)
		gw.SetName(name)
		return gw
	}
	c.set(gateway(consoleGateway, 8445, 8082))
	block := FirewallChoice{Implementation: "coraza", Mode: "block", Level: 1}
	if _, err := SetFirewall(ctx, d, "kube-system", consoleGateway, block, "", testUser, gitwrite.ViaConsole); err != nil {
		t.Fatal(err)
	}
	file, sha, err := CommittedFirewall(ctx, d, "kube-system", consoleGateway)
	if err != nil {
		t.Fatal(err)
	}
	if got := file.GetLabels()[FirewallFrontLabel]; got != consoleGateway {
		t.Errorf("the file's front label is %q, want %q: the Kustomization of the other Gateway would apply it", got, consoleGateway)
	}
	if hosts, ok, _ := unstructured.NestedFieldNoCopy(file.Object, "spec", "organizationHosts"); ok {
		t.Errorf("the file holds the Organizations' hosts %v: the next Organization would be taken off again", hosts)
	}
	if hosts, _, _ := unstructured.NestedSlice(file.Object, "spec", "hostOverrides"); len(hosts) != 3 {
		t.Errorf("hostOverrides = %v, want the three of the kit", hosts)
	}
	for _, ports := range [][]int64{{8445, 8082}, {8443, 8082}} {
		c.set(gateway(consoleGateway, ports...))
		if _, err := DeleteFirewall(ctx, d, "kube-system", consoleGateway, sha, testUser, gitwrite.ViaConsole); !errors.Is(err, ErrFirewallInFront) {
			t.Errorf("the Gateway on %v: %v, want ErrFirewallInFront", ports, err)
		}
	}
	c.set(gateway(consoleGateway, 8443, 8080))
	if _, err := DeleteFirewall(ctx, d, "kube-system", consoleGateway, sha, testUser, gitwrite.ViaConsole); err != nil {
		t.Errorf("the Gateway holds 8443 and 8080 again: %v", err)
	}

	c.set(kitFirewall())
	c.set(gateway("cilium-gateway", 8443, 8080))
	before := len(f.Commits())
	if _, err := DeleteFirewall(ctx, d, "kube-system", "cilium-gateway", "", testUser, gitwrite.ViaConsole); !errors.Is(err, ErrFirewallInFront) {
		t.Errorf("the shared Gateway on 8443 and 8080: %v, want ErrFirewallInFront", err)
	}
	if n := len(f.Commits()); n != before {
		t.Errorf("%d commits after the refusal, want %d", n, before)
	}
}

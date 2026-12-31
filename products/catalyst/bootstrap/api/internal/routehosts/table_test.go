package routehosts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tableOwners is the Sovereign that the table describes.
func tableOwners() Owners {
	return Owners{
		Namespace: "acme", ConsoleHost: "console.acme.orgs.example",
		Installation: "cloud.example", Parents: []string{"orgs.example", "cloud.example"},
		Registered: map[string]string{
			"console.acme.orgs.example": "acme",
			"console.beta.orgs.example": "beta",
			"console.shop.orgs.example": "gamma",
		},
	}
}

// TestRefusalAgreesWithTheTable: the API gives the decision of the admission
// policy for every host of the one table, which the policy
// (route-host-ownership-table.sh) and the charts (console-host-refused.sh) are
// tested with too.
func TestRefusalAgreesWithTheTable(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "..",
		"platform", "kyverno-policies", "chart", "tests", "route-host-ownership", "hosts.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		c := strings.Split(line, "\t")
		if len(c) != 4 {
			t.Fatalf("the line %q has %d columns, want 4", line, len(c))
		}
		n++
		host, want, word := c[0], c[1], c[3]
		got := Refusal(map[string]interface{}{"gateway": map[string]interface{}{"host": host}}, tableOwners())
		if (got == "") != (want == "admit") || word != "-" && !strings.Contains(got, word) {
			t.Errorf("%s: %q; want %s with the word %q", host, got, want, word)
		}
	}
	if n < 20 {
		t.Fatalf("only %d hosts read", n)
	}
}

// TestRefusalOfASovereignNamedLikeAnOrganization: the Sovereign's own name and
// every host below it are the platform's, whatever an Organization is called.
func TestRefusalOfASovereignNamedLikeAnOrganization(t *testing.T) {
	o := Owners{
		Namespace: "north", ConsoleHost: "console.north.orgs.example",
		Installation: "north.orgs.example", Parents: []string{"orgs.example"},
		Registered: map[string]string{"console.north.orgs.example": "north", "console.beta.orgs.example": "beta"},
	}
	for host, want := range map[string]string{
		"auth.north.orgs.example": "platform",
		"blog.north.orgs.example": "platform",
		"north.orgs.example":      "platform",
		"blog.beta.orgs.example":  "another Organization",
		"blog.example.org":        "",
	} {
		got := Refusal(map[string]interface{}{"route": map[string]interface{}{"host": host}}, o)
		if (got == "") != (want == "") || !strings.Contains(got, want) {
			t.Errorf("%s: %q, want a message with %q", host, got, want)
		}
	}
}

// TestRefusalReadsTheRouteOfTheChart: the owner is asked for the hosts of the
// chart's own route; a host the chart only calls may be any host but a console.
func TestRefusalReadsTheRouteOfTheChart(t *testing.T) {
	m := func(path, host string) map[string]interface{} {
		keys := strings.Split(path, ".")
		var v interface{} = host
		for i := len(keys) - 1; i >= 0; i-- {
			v = map[string]interface{}{keys[i]: v}
		}
		return v.(map[string]interface{})
	}
	const platformHost = "auth.cloud.example"
	for _, path := range []string{
		"host", "gateway.host", "route.host", "ingress.host", "ingress.hostname", "ingress.webmail.host",
		"webmail.adminRoute.host", "netbird.httproute.hostname", "publish.hostname", "mail.adminHost",
		"netbird.management.domain",
	} {
		if got := Refusal(m(path, platformHost), tableOwners()); !strings.Contains(got, path) {
			t.Errorf("%s: %q, want a refusal that names it", path, got)
		}
	}
	endpoints := map[string]interface{}{"openova": map[string]interface{}{"endpoints": []interface{}{
		map[string]interface{}{"name": "a"}, map[string]interface{}{"hostname": platformHost}}}}
	if got := Refusal(endpoints, tableOwners()); !strings.Contains(got, "openova.endpoints[1].hostname") {
		t.Errorf("the host of an endpoint: %q, want a refusal that names it", got)
	}
	for _, path := range []string{"smtp.host", "postgresql.host", "powerdns.host", "database.external.host", "egress.hosts"} {
		if got := Refusal(m(path, platformHost), tableOwners()); got != "" {
			t.Errorf("%s: %q, want no refusal: the chart only calls it", path, got)
		}
		if got := Refusal(m(path, "console.cloud.example"), tableOwners()); got == "" {
			t.Errorf("%s names a console and is not refused", path)
		}
	}
	// An Organization that has a word reserved for new ones since before the rule.
	older := tableOwners()
	older.Namespace, older.ConsoleHost = "docs", "console.docs.orgs.example"
	if got := Refusal(m("gateway.host", platformHost), older); !strings.Contains(got, "platform") {
		t.Errorf("a host of the platform for the Organization docs: %q, want a refusal", got)
	}
	if got := Refusal(m("gateway.host", "blog.docs.orgs.example"), older); got != "" {
		t.Errorf("its own host for the Organization docs: %q, want none", got)
	}
	// The Organization's zone is not registered yet: its first Application.
	first := tableOwners()
	first.Namespace, first.ConsoleHost = "fresh", ""
	if got := Refusal(m("gateway.host", "blog.fresh.orgs.example"), first); got != "" {
		t.Errorf("a host of the coming zone: %q, want none", got)
	}
}

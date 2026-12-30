package huawei

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The module and the cloud-init template this package names doors after,
// relative to this package's folder.
const (
	moduleMainTF    = "../../../../../../../infra/providers/huawei/main.tf"
	controlPlaneTpl = "../../../../../../../infra/providers/_shared/cloudinit-control-plane.tftpl"
)

// collapse folds every run of white space into one space.
func collapse(s string) string { return strings.Join(strings.Fields(s), " ") }

func readCollapsed(t *testing.T, path string) (raw, flat string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b), collapse(string(b))
}

// resourceName returns the expression of the name argument of one resource
// block of main.tf.
func resourceName(t *testing.T, src, typ, name string) string {
	t.Helper()
	head := fmt.Sprintf("resource %q %q {", typ, name)
	i := strings.Index(src, head)
	if i < 0 {
		t.Fatalf("main.tf holds no block %s", head)
	}
	body := src[i+len(head):]
	if j := strings.Index(body, "\nresource "); j >= 0 {
		body = body[:j]
	}
	m := regexp.MustCompile(`(?m)^ {2}name\s*=\s*(.+?)\s*$`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("%s.%s has no name argument", typ, name)
	}
	return m[1]
}

// TestFrontDoorNames_MatchTheModule holds frontDoorNames against main.tf.
// Mechanism: the test reads main.tf, renders its own name expressions of each
// door's load balancer and pools for a two-region sample, and compares them
// with frontDoorNames, so a change of either side changes one side of the
// comparison; an expression the test cannot render fails it too.
func TestFrontDoorNames_MatchTheModule(t *testing.T) {
	src, flat := readCollapsed(t, moduleMainTF)
	_, tpl := readCollapsed(t, controlPlaneTpl)

	// The inputs of the names: the region codes in the order of var.regions
	// (index 0 is the primary region), the prefix, and the region keys the
	// kit carries to the controller. The primary key is the region at
	// position 0 of the whole Sovereign (regions_total): with no list given it
	// is this pack's own list, labelled hw-<code>-rtz-prod, and a list given
	// must carry each region of this pack at its position with that label, so
	// the key is "hw-${var.regions[0].code}-rtz-prod" whenever this pack builds
	// position 0 (a one-region Sovereign, the Huawei region of a pair it
	// leads).
	for _, line := range []string{
		`region_keys = [for r in var.regions : r.code]`,
		`fqdn_slug = replace(var.sovereign_fqdn, ".", "-")`,
		`name_prefix = "catalyst-${local.fqdn_slug}-${substr(var.deployment_id, 0, 8)}"`,
		`deployment_id = var.deployment_id`,
		`sovereign_region_key = "hw-${r.code}-rtz-prod"`,
		`primary_region_canonical_label = local.regions_total[0].cloudRegion`,
		`cloudRegion = "hw-${rr.code}-rtz-prod"`,
		`try(local.regions_total[tonumber(k)].cloudRegion, "") == "hw-${rr.code}-rtz-prod"`,
	} {
		if !strings.Contains(flat, line) {
			t.Fatalf("main.tf no longer holds %q: frontDoorNames and the controller's region keys are built on it", line)
		}
	}
	for _, line := range []string{
		`SOVEREIGN_DEPLOYMENT_ID: ${deployment_id}`,
		`SOVEREIGN_REGION_KEY: ${sovereign_region_key}`,
		`SOVEREIGN_PRIMARY_REGION: "${primary_region_canonical_label}"`,
	} {
		if !strings.Contains(tpl, line) {
			t.Fatalf("the cloud-init template no longer holds %q: the kit gives it to the controller", line)
		}
	}
	m := regexp.MustCompile(`elb_name_prefix = \[for i, c in local\.region_keys : i == 0 \? local\.name_prefix : "([^"]*)"\]`).FindStringSubmatch(flat)
	if m == nil {
		t.Fatal("main.tf's elb_name_prefix is not `[for i, c in local.region_keys : i == 0 ? local.name_prefix : \"...\"]`")
	}
	peerPrefixTpl := m[1]
	m = regexp.MustCompile(`elb_gateway_name = \[ ?for i, c in local\.region_keys : i == 0 \? "([^"]*)" : "([^"]*)" ?\]`).FindStringSubmatch(flat)
	if m == nil {
		t.Fatal("main.tf's elb_gateway_name is not `[for i, c in local.region_keys : i == 0 ? \"...\" : \"...\"]`")
	}
	primaryGatewayTpl, peerGatewayTpl := m[1], m[2]

	const fqdn, deployment = "hw9.omani.works", "5b413990-1c2d-4e5f-8a9b-0c1d2e3f4a5b"
	codes := []string{"me-east-215-a", "me-east-215-b"}
	prefix := "catalyst-" + strings.ReplaceAll(fqdn, ".", "-") + "-" + deployment[:8]

	var elbPrefix func(i int) string
	render := func(expr string, i int) string {
		t.Helper()
		if expr == "local.elb_gateway_name[count.index]" {
			if i == 0 {
				expr = `"` + primaryGatewayTpl + `"`
			} else {
				expr = `"` + peerGatewayTpl + `"`
			}
		}
		s, quoted := strings.CutPrefix(expr, `"`)
		s, closed := strings.CutSuffix(s, `"`)
		if !quoted || !closed {
			t.Fatalf("the test cannot render the name expression %s", expr)
		}
		if strings.Contains(s, "${local.elb_name_prefix[count.index]}") {
			s = strings.ReplaceAll(s, "${local.elb_name_prefix[count.index]}", elbPrefix(i))
		}
		s = strings.ReplaceAll(s, "${local.name_prefix}", prefix)
		s = strings.ReplaceAll(s, "${c}", codes[i])
		if strings.Contains(s, "${") {
			t.Fatalf("the test cannot render the name expression %s", expr)
		}
		return s
	}
	elbPrefix = func(i int) string {
		if i == 0 {
			return prefix
		}
		return render(`"`+peerPrefixTpl+`"`, i)
	}

	// door -> load balancer, HTTPS pool, HTTP pool and the two name-server
	// pools (NET-186; the console has none, an empty resource name).
	doors := map[string][5][2]string{
		"gateway": {{"huaweicloud_elb_loadbalancer", "primary"}, {"huaweicloud_elb_pool", "https"}, {"huaweicloud_elb_pool", "http"},
			{"huaweicloud_elb_pool", "dns_udp"}, {"huaweicloud_elb_pool", "dns_tcp"}},
		"console": {{"huaweicloud_elb_loadbalancer", "console"}, {"huaweicloud_elb_pool", "console_https"}, {"huaweicloud_elb_pool", "console_http"}},
	}
	checked := 0
	for door, res := range doors {
		for i, code := range codes {
			got, err := frontDoorNames(fqdn, deployment, "hw-"+code+"-rtz-prod", "hw-"+codes[0]+"-rtz-prod", door)
			if err != nil {
				t.Fatalf("frontDoorNames(%s, region %s): %v", door, code, err)
			}
			name := func(r [2]string) string {
				if r[0] == "" {
					return ""
				}
				return render(resourceName(t, src, r[0], r[1]), i)
			}
			want := doorNames{
				elb:        name(res[0]),
				poolHTTPS:  name(res[1]),
				poolHTTP:   name(res[2]),
				poolDNSUDP: name(res[3]),
				poolDNSTCP: name(res[4]),
				exact:      true,
			}
			if got != want {
				t.Errorf("door %s, region %s (index %d): frontDoorNames gives %+v, main.tf names %+v", door, code, i, got, want)
			}
			checked++
		}
	}
	if checked != 4 {
		t.Fatalf("compared %d door names, want 4 (2 doors x 2 regions)", checked)
	}
}

// The names of both doors in the primary and in a peer region, and the inputs
// frontDoorNames refuses.
func TestFrontDoorNames(t *testing.T) {
	const fqdn, dep, a, b = "hw9.omani.works", "5b413990-1c2d", "hw-me-east-215-a-rtz-prod", "hw-me-east-215-b-rtz-prod"
	const p = "catalyst-hw9-omani-works-5b413990"
	for _, tc := range []struct {
		region, door string
		want         doorNames
	}{
		{a, "gateway", doorNames{p + "-elb-primary", p + "-elb-pool-https", p + "-elb-pool-http", p + "-elb-pool-dns-udp", p + "-elb-pool-dns-tcp", true}},
		{b, "gateway", doorNames{p + "-me-east-215-b-elb-gateway", p + "-me-east-215-b-elb-pool-https", p + "-me-east-215-b-elb-pool-http", p + "-me-east-215-b-elb-pool-dns-udp", p + "-me-east-215-b-elb-pool-dns-tcp", true}},
		{a, "console", doorNames{p + "-elb-console", p + "-elb-pool-console-https", p + "-elb-pool-console-http", "", "", true}},
		{b, "console", doorNames{p + "-me-east-215-b-elb-console", p + "-me-east-215-b-elb-pool-console-https", p + "-me-east-215-b-elb-pool-console-http", "", "", true}},
	} {
		got, err := frontDoorNames(fqdn, dep, tc.region, a, tc.door)
		if err != nil || got != tc.want {
			t.Errorf("frontDoorNames(region %s, %s) = %+v, %v; want %+v", tc.region, tc.door, got, err, tc.want)
		}
	}
	for _, tc := range []struct{ name, fqdn, dep, region, primary, door, wantErr string }{
		{"no FQDN", "", dep, a, a, "gateway", "the Sovereign FQDN and the deployment id are both required"},
		{"no deployment id", fqdn, " ", a, a, "gateway", "the Sovereign FQDN and the deployment id are both required"},
		{"region key of another shape", fqdn, dep, "me-east-215-a", a, "gateway", `region key "me-east-215-a" is not hw-<region code>-rtz-prod`},
		{"empty region code", fqdn, dep, "hw--rtz-prod", a, "gateway", `region key "hw--rtz-prod" is not`},
		{"no primary region key", fqdn, dep, a, "", "gateway", `primary region key "" is not`},
		{"unknown door", fqdn, dep, a, a, "admin", `front door "admin" is not gateway or console`},
	} {
		if _, err := frontDoorNames(tc.fqdn, tc.dep, tc.region, tc.primary, tc.door); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: err = %v, want one containing %q", tc.name, err, tc.wantErr)
		}
	}
}

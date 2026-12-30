package gitops

// SEC-330 — an Organization's releases follow the ONE listener stage of the
// Sovereign. The controller is given the stage (env OPENBAO_LISTENER_STAGE,
// the chart's openova.openbao.listenerStage) beside the address of that stage
// (OPENBAO_ADDR); it hands the stage to the Organization's Keycloak release as
// global.openbaoListenerStage, its SecretStore dials the address, and the
// egress it writes admits the ports the server serves at that stage
// (storetls.ServedPorts, the plane-isolation chart's table). The guard of the
// stage table (tools/guards/cmd/openbao-plain-address) is a stdlib module that
// cannot import this one, so the Organization's row of that table lives here.

import (
	"net/url"
	"reflect"
	"strconv"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/storetls"
)

// stageRow is one row of the stage table, as the catalyst chart hands it to
// the controller: the stage and the address openova.openbao.address renders
// for it.
type stageRow struct {
	stage, addr, scheme string
	dialPort            int
	egress              []int
}

func stageRows() []stageRow {
	return []stageRow{
		{storetls.StageBothClientsPlain, "http://openbao.openbao.svc.cluster.local:8200", "http", 8200, []int{8200, 8202}},
		{storetls.StageBothClientsTLS, "https://openbao.openbao.svc.cluster.local:8202", "https", 8202, []int{8200, 8202}},
		{storetls.StageTLS, "https://openbao.openbao.svc.cluster.local:8202", "https", 8202, []int{8202}},
	}
}

// stageTenantInputs is an Organization of the signup funnel (it carries the
// Keycloak release) as the controller renders it with the given store inputs.
func stageTenantInputs(stage, addr string) Inputs {
	in := liveShapedInputs()
	in.OpenBaoAddr = addr
	in.OpenBaoListenerStage = stage
	in.OrgTenant = &OrgTenantInputs{TenantID: "org-7f3a", ParentDomain: "omani.homes",
		AdminEmail: "owner@acme.example", CompanyName: "Acme Trading", KeycloakChartVersion: "1.2.3"}
	return in
}

// storeEgressPorts returns the TCP ports the policy of one tree opens to the
// store's server Pods.
func storeEgressPorts(t *testing.T, out map[string][]byte, tree string) []int {
	t.Helper()
	raw, ok := out[tree+"/"+ciliumNetworkPolicyDoc]
	if !ok {
		t.Fatalf("no %s/%s", tree, ciliumNetworkPolicyDoc)
	}
	var doc struct {
		Spec struct {
			Egress []struct {
				ToEndpoints []struct {
					MatchLabels map[string]string `json:"matchLabels"`
				} `json:"toEndpoints"`
				ToPorts []struct {
					Ports []struct {
						Port     string `json:"port"`
						Protocol string `json:"protocol"`
					} `json:"ports"`
				} `json:"toPorts"`
			} `json:"egress"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s: %v", tree, err)
	}
	var ports []int
	rules := 0
	for _, rule := range doc.Spec.Egress {
		if len(rule.ToEndpoints) != 1 || rule.ToEndpoints[0].MatchLabels["k8s:io.kubernetes.pod.namespace"] != "openbao" {
			continue
		}
		rules++
		for _, tp := range rule.ToPorts {
			for _, p := range tp.Ports {
				n, err := strconv.Atoi(p.Port)
				if err != nil || p.Protocol != "TCP" {
					t.Fatalf("%s: the store rule opens %q/%s", tree, p.Port, p.Protocol)
				}
				ports = append(ports, n)
			}
		}
	}
	if rules != 1 {
		t.Fatalf("%s: %d egress rules to the store, want 1", tree, rules)
	}
	return ports
}

// keycloakStage returns the store's listener stage the Organization's
// Keycloak release carries, and whether it carries one.
func keycloakStage(t *testing.T, out map[string][]byte) (string, bool) {
	t.Helper()
	var hr struct {
		Spec struct {
			Values struct {
				Global map[string]any `json:"global"`
			} `json:"values"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(out[SharedHostAppsDir+"/"+OrgTenantKeycloakDoc], &hr); err != nil {
		t.Fatalf("%s: %v", OrgTenantKeycloakDoc, err)
	}
	v, ok := hr.Spec.Values.Global["openbaoListenerStage"]
	s, _ := v.(string)
	return s, ok
}

func storeServer(t *testing.T, out map[string][]byte) string {
	t.Helper()
	docs := esoDocs(t, out, SharedHostAppsDir+"/"+esoStoresDoc)
	var store esoSecretStore
	if err := yaml.UnmarshalStrict([]byte(docs[1]), &store); err != nil {
		t.Fatalf("the second document does not decode strictly as a SecretStore: %v", err)
	}
	return store.Spec.Provider.Vault.Server
}

// The Organization row of the three-stage table: at each stage the store
// dials the stage's address and scheme, the Keycloak release carries the
// stage, and both trees' egress opens exactly the ports the server serves at
// that stage, the dialled port among them.
func TestOrganizationFollowsTheListenerStage(t *testing.T) {
	t.Parallel()
	for _, row := range stageRows() {
		out, err := Render(stageTenantInputs(row.stage, row.addr))
		if err != nil {
			t.Fatalf("stage %s: %v", row.stage, err)
		}
		server := storeServer(t, out)
		u, err := url.Parse(server)
		if err != nil || u.Scheme != row.scheme || u.Port() != strconv.Itoa(row.dialPort) {
			t.Errorf("stage %s: the store dials %q, want %s on %d", row.stage, server, row.scheme, row.dialPort)
		}
		if got, ok := keycloakStage(t, out); !ok || got != row.stage {
			t.Errorf("stage %s: the Keycloak release carries global.openbaoListenerStage %q (set %v), want %q", row.stage, got, ok, row.stage)
		}
		served, err := storetls.ServedPorts(row.stage)
		if err != nil || !reflect.DeepEqual(served, row.egress) {
			t.Fatalf("stage %s: ServedPorts = %v, %v; the table says %v", row.stage, served, err, row.egress)
		}
		for _, tree := range []string{SharedHostAppsDir, RegionBaselineHostAppsDir} {
			got := storeEgressPorts(t, out, tree)
			if !reflect.DeepEqual(got, row.egress) {
				t.Errorf("stage %s %s: the egress to the store opens %v, want %v", row.stage, tree, got, row.egress)
			}
			if !containsPort(got, row.dialPort) {
				t.Errorf("stage %s %s: the store dials %d, which the egress %v does not open", row.stage, tree, row.dialPort, got)
			}
		}
	}
}

// The review's case: the controller is given only the plain address of the
// first transitional stage. Both trees must open 8200 (what the store and a
// pinned chart dial) as well as 8202.
func TestOrganizationEgressAdmitsThePlainAddress(t *testing.T) {
	t.Parallel()
	out, err := Render(Inputs{Slug: "acme", DisplayName: "Org acme", Tier: "org", PlanSlug: "m",
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.4",
		OpenBaoAddr: "http://openbao.openbao.svc.cluster.local:8200"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tree := range []string{SharedHostAppsDir, RegionBaselineHostAppsDir} {
		if got := storeEgressPorts(t, out, tree); !reflect.DeepEqual(got, []int{8200, 8202}) {
			t.Errorf("%s: the egress to the store opens %v, want [8200 8202]", tree, got)
		}
	}
}

// Every render writes the stage into the Keycloak release. A release that
// carries no stage value (the code before this change wrote none) dials what
// its chart reads for an empty stage, tls (openova.openbao.listenerStage), so
// 8202: every stage serves 8202 and every stage's egress opens it beside the
// stage's own port. The files an Organization holds from the code before this
// change, and the reconcile that rewrites them, are the controller's
// TestReconcile_ExistingOrganizationGetsTheStageAndItsEgress. A render given
// the address alone (OPENBAO_LISTENER_STAGE unset) is the render of the stage
// that address belongs to (storetls.StageOf).
func TestEveryStageWritesItsStageAndAdmitsAReleaseWithNone(t *testing.T) {
	t.Parallel()
	const noStageDials = storetls.TLSPort
	for _, row := range stageRows() {
		next, err := Render(stageTenantInputs(row.stage, row.addr))
		if err != nil {
			t.Fatalf("stage %s: %v", row.stage, err)
		}
		if got, ok := keycloakStage(t, next); !ok || got != row.stage {
			t.Errorf("stage %s: the render writes global.openbaoListenerStage %q (set %v), want %q", row.stage, got, ok, row.stage)
		}
		derived, err := storetls.StageOf("", row.addr)
		if err != nil {
			t.Fatalf("stage %s: %v", row.stage, err)
		}
		addressOnly, err := Render(stageTenantInputs("", row.addr))
		if err != nil {
			t.Fatalf("stage %s, address only: %v", row.stage, err)
		}
		ofDerived, err := Render(stageTenantInputs(derived, row.addr))
		if err != nil || !reflect.DeepEqual(addressOnly, ofDerived) {
			t.Errorf("stage %s: the render from the address alone differs from the render of stage %s (%v)", row.stage, derived, err)
		}
		for _, tree := range []string{SharedHostAppsDir, RegionBaselineHostAppsDir} {
			got := storeEgressPorts(t, next, tree)
			if !containsPort(got, noStageDials) || !containsPort(got, row.dialPort) {
				t.Errorf("stage %s %s: the egress %v does not open both %d (a release with no stage) and %d (the stage)",
					row.stage, tree, got, noStageDials, row.dialPort)
			}
		}
	}
}

// A stage that disagrees with the address fails the render: nothing is
// written that dials a port the server does not serve.
func TestStageThatDisagreesWithTheAddressFailsTheRender(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ stage, addr string }{
		{storetls.StageTLS, "http://openbao.openbao.svc.cluster.local:8200"},
		{storetls.StageBothClientsPlain, "https://openbao.openbao.svc.cluster.local:8202"},
		{"plain", "http://openbao.openbao.svc.cluster.local:8200"},
	} {
		if _, err := Render(stageTenantInputs(tc.stage, tc.addr)); err == nil {
			t.Errorf("stage %q with address %q rendered, want an error", tc.stage, tc.addr)
		}
	}
}

func containsPort(ports []int, p int) bool {
	for _, q := range ports {
		if q == p {
			return true
		}
	}
	return false
}

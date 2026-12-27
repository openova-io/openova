package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// networkRegistry is the ConfigMap of the network registry; entry i carries
// the console address consoles[i], none when it is empty.
func networkRegistry(consoles ...string) *unstructured.Unstructured {
	entries := make([]string, 0, len(consoles))
	for _, c := range consoles {
		e := `{"edgeAddress":"203.0.113.200"`
		if c != "" {
			e += `,"consoleAddress":"` + c + `"`
		}
		entries = append(entries, e+"}")
	}
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"data": map[string]interface{}{networkRegistryKey: `{"regions":[` + strings.Join(entries, ",") + `]}`},
	}}
	u.SetAPIVersion("v1")
	u.SetKind("ConfigMap")
	u.SetNamespace("flux-system")
	u.SetName(networkRegistryConfigMap)
	return u
}

// fanoutApp is an Application with one public name, installed region by
// region: the Primary on cluster primary, a hot standby on cluster standby
// (none when it is empty).
func fanoutApp(primary, standby string) *unstructured.Unstructured {
	regs := []string{"hetzner-fsn-rtz-prod"}
	mode := "single-region"
	region := map[string]string{"mgmt-A": "fsn", "mgmt-B": "nbg"}
	targets := []map[string]interface{}{{"region": region[primary], "cluster": primary, "vcluster": "mgmt", "role": "Primary"}}
	if standby != "" {
		regs = append(regs, "hetzner-nbg-rtz-prod")
		mode = "active-hotstandby"
		targets = append(targets, map[string]interface{}{"region": region[standby], "cluster": standby, "vcluster": "mgmt", "role": "Standby", "standbyType": "Hot"})
	}
	return makeAppWithTargets("acme", "obs", "acme-prod", "bp-grafana", "1.0.6", mode, regs, targets)
}

func newFanoutDNSReconciler(t *testing.T, app *unstructured.Unstructured, objs ...*unstructured.Unstructured) (*Reconciler, *fakeGitea) {
	t.Helper()
	bp := makeBlueprintNoTopology("bp-grafana", "1.0.6", "primary+standby")
	bp.Object["spec"].(map[string]interface{})["endpoints"] = []interface{}{map[string]interface{}{
		"name": "web", "hostnameTemplate": "grafana.{OrgDomain}", "port": int64(443), "protocol": "https", "tls": true,
	}}
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	fg.orgsExist["openova"] = true
	r := newReconciler(t, fg, append([]*unstructured.Unstructured{app, bp, makeMultiRegionEnv("acme-prod", "acme", "prod"), makeOrg("acme")}, objs...)...)
	r.Cfg.SovereignFQDN = dnsTestFQDN
	return r, fg
}

// moveApp gives the Application the placement of next, as a change of the
// Primary or a removal of a region does.
func moveApp(t *testing.T, r *Reconciler, next *unstructured.Unstructured) {
	t.Helper()
	cur := readApp(t, r, "acme", "obs")
	cur.Object["spec"] = next.Object["spec"]
	cur.SetGeneration(cur.GetGeneration() + 1)
	if _, err := r.Dynamic.Resource(ApplicationGVR).Namespace("acme").Update(context.Background(), cur, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// releasesWithDNSWriter counts the committed releases of the Application whose
// routes external-dns is told to skip, and all of them.
func releasesWithDNSWriter(fg *fakeGitea) (marked, all int) {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	for _, branches := range fg.repos {
		for _, files := range branches {
			for _, data := range files {
				all += strings.Count(string(data), "\nkind: HelmRelease\n")
				marked += strings.Count(string(data), "external-dns.alpha.kubernetes.io/controller: bp-powerdns-zone-bootstrap")
			}
		}
	}
	return marked, all
}

// TestFanoutApplicationHasOneDNSItem: an Application installed region by
// region has one item, its Primary first, at the console door; it is taken
// away with the second region and with the Application.
func TestFanoutApplicationHasOneDNSItem(t *testing.T) {
	for _, tc := range []struct{ name, primary, standby, first, second string }{
		{"the first region leads", "mgmt-A", "mgmt-B", testRegionA, testRegionB},
		{"the second region leads", "mgmt-B", "mgmt-A", testRegionB, testRegionA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, fg := newFanoutDNSReconciler(t, fanoutApp(tc.primary, tc.standby), networkRegistry("203.0.113.10", "203.0.113.20"))
			reconcileAndApplyAll(t, r, fg, "acme", "obs")
			got := dnsFile(t, fg)
			if len(got) != 1 || got[0].owner != "acme/obs" || got[0].item.Door != "console" ||
				!strings.HasPrefix(got[0].item.Hostname, "grafana.") || !reflect.DeepEqual(got[0].item.Regions, []string{tc.first, tc.second}) {
				t.Fatalf("items = %#v, want one item with the regions %s, %s", got, tc.first, tc.second)
			}
			if marked, all := releasesWithDNSWriter(fg); marked == 0 || marked != all {
				t.Fatalf("%d of %d releases leave the name to the item's writer, want all", marked, all)
			}
		})
	}
	t.Run("one region has none", func(t *testing.T) {
		r, fg := newFanoutDNSReconciler(t, fanoutApp("mgmt-A", ""), networkRegistry("203.0.113.10", "203.0.113.20"))
		reconcileAndApplyAll(t, r, fg, "acme", "obs")
		if got := dnsFile(t, fg); len(got) != 0 {
			t.Fatalf("items = %#v, want none", got)
		}
		if marked, all := releasesWithDNSWriter(fg); marked != 0 || all == 0 {
			t.Fatalf("%d of %d releases are marked, want none: no item answers for the name", marked, all)
		}
	})
	t.Run("the second region goes, then the item goes", func(t *testing.T) {
		r, fg := newFanoutDNSReconciler(t, fanoutApp("mgmt-A", "mgmt-B"), networkRegistry("203.0.113.10", "203.0.113.20"))
		reconcileAndApplyAll(t, r, fg, "acme", "obs")
		if got := dnsFile(t, fg); len(got) != 1 {
			t.Fatalf("items = %#v, want one", got)
		}
		moveApp(t, r, fanoutApp("mgmt-A", ""))
		reconcileAndApplyAll(t, r, fg, "acme", "obs")
		if got := dnsFile(t, fg); len(got) != 0 {
			t.Fatalf("items = %#v, want none", got)
		}
	})
}

// TestFanoutApplicationWithoutAnAddress: a region without a published
// console address, or a registry that cannot be read, writes no item,
// leaves a standing one as it is, and the status says why.
func TestFanoutApplicationWithoutAnAddress(t *testing.T) {
	broken := networkRegistry()
	broken.Object["data"] = map[string]interface{}{networkRegistryKey: "{"}
	for _, tc := range []struct {
		name     string
		registry []*unstructured.Unstructured
		says     string
	}{
		{"one region publishes none", []*unstructured.Unstructured{networkRegistry("203.0.113.10", "")}, "publishes no console address for " + testRegionB},
		{"the registry holds one region", []*unstructured.Unstructured{networkRegistry("203.0.113.10")}, "publishes no console address for " + testRegionB},
		{"no registry", nil, "publishes no console address for " + testRegionA + ", " + testRegionB},
		{"a registry that does not parse", []*unstructured.Unstructured{broken}, networkRegistryKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, fg := newFanoutDNSReconciler(t, fanoutApp("mgmt-A", "mgmt-B"), tc.registry...)
			reconcileAndApplyAll(t, r, fg, "acme", "obs")
			if got := dnsFile(t, fg); len(got) != 0 {
				t.Fatalf("items = %#v, want none", got)
			}
			if marked, all := releasesWithDNSWriter(fg); marked != 0 || all == 0 {
				t.Fatalf("%d of %d releases are marked, want none: no item answers for the name", marked, all)
			}
			phase, _, msg := readPhaseAndReason(t, readApp(t, r, "acme", "obs"))
			if phase == PhaseFailed || !strings.Contains(msg, "the address of the Application is not written") || !strings.Contains(msg, tc.says) {
				t.Fatalf("phase %s, message %q does not say %q", phase, msg, tc.says)
			}
		})
	}
	t.Run("a standing item stays", func(t *testing.T) {
		ctx := context.Background()
		r, fg := newFanoutDNSReconciler(t, fanoutApp("mgmt-A", "mgmt-B"), networkRegistry("203.0.113.10", ""))
		standing := dnsItem{Hostname: "grafana.acme.omani.homes", Door: "console", Regions: []string{testRegionA, testRegionB}, TTL: 60, ProbePort: 443}
		if err := r.syncDNSItems(ctx, "acme/obs", []dnsItem{standing}, true); err != nil {
			t.Fatal(err)
		}
		moved := []dnsItem{{Hostname: "grafana.acme.omani.homes", Door: "console", Regions: []string{testRegionB, testRegionA}, TTL: 60, ProbePort: 443}}
		note, err := r.syncAppDNSItems(ctx, "acme/obs", moved, []string{testRegionB, testRegionA})
		if err != nil || !strings.Contains(note, testRegionB) {
			t.Fatalf("note %q, err %v", note, err)
		}
		if got := dnsFile(t, fg); len(got) != 1 || !reflect.DeepEqual(got[0].item, standing) {
			t.Fatalf("items = %#v, want the standing one", got)
		}
		if held, err := r.dnsItemsHoldNames(ctx, moved, []string{testRegionB, testRegionA}); err != nil || !held {
			t.Fatalf("held %v, err %v: the standing item still answers for the name", held, err)
		}
	})
}

package controller

import (
	"context"
	"net/url"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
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
	org := makeOrg("acme")
	org.Object["spec"].(map[string]interface{})["tenantPublic"] = map[string]interface{}{"parentDomain": "omani.homes"}
	return newFanoutDNSReconcilerOf(t, org, "grafana.{OrgDomain}", app, objs...)
}

// newFanoutDNSReconcilerOf is the same for an Application of org whose
// Blueprint names its endpoint by host.
func newFanoutDNSReconcilerOf(t *testing.T, org *unstructured.Unstructured, host string, app *unstructured.Unstructured, objs ...*unstructured.Unstructured) (*Reconciler, *fakeGitea) {
	t.Helper()
	bp := makeBlueprintNoTopology("bp-grafana", "1.0.6", "primary+standby")
	bp.Object["spec"].(map[string]interface{})["endpoints"] = []interface{}{map[string]interface{}{
		"name": "web", "hostnameTemplate": host, "port": int64(443), "protocol": "https", "tls": true,
	}}
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	fg.orgsExist["openova"] = true
	r := newReconciler(t, fg, append([]*unstructured.Unstructured{app, bp, makeMultiRegionEnv("acme-prod", "acme", "prod"), org}, objs...)...)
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
				got[0].item.Hostname != "grafana.acme.omani.homes" || !reflect.DeepEqual(got[0].item.Regions, []string{tc.first, tc.second}) {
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

// TestFanoutApplicationNamesOutsideTheOrganization: only a name below the
// public domain of the Organization has an item; any other name of an
// Application in two regions keeps the writer it has, so no release is marked.
func TestFanoutApplicationNamesOutsideTheOrganization(t *testing.T) {
	internal := func() *unstructured.Unstructured {
		o := makeOrg("acme")
		spec := o.Object["spec"].(map[string]interface{})
		spec["kind"], spec["sovereignRef"] = "internal", dnsTestFQDN
		return o
	}
	public := func() *unstructured.Unstructured {
		o := makeOrg("acme")
		o.Object["spec"].(map[string]interface{})["tenantPublic"] = map[string]interface{}{"parentDomain": "omani.homes"}
		return o
	}
	for _, tc := range []struct {
		name, host string
		org        *unstructured.Unstructured
		want       string
	}{
		{"a name of the Sovereign", "auth.{SovereignFQDN}", public(), ""},
		{"a name of the Sovereign, internal Organization", "auth.{SovereignFQDN}", internal(), ""},
		{"an internal Organization's own name", "grafana.{OrgDomain}", internal(), "grafana.acme." + dnsTestFQDN},
		{"an Organization without a public domain", "grafana.{OrgDomain}", makeOrg("acme"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, fg := newFanoutDNSReconcilerOf(t, tc.org, tc.host, fanoutApp("mgmt-A", "mgmt-B"), networkRegistry("203.0.113.10", "203.0.113.20"))
			reconcileAndApplyAll(t, r, fg, "acme", "obs")
			got, _ := fg.get("openova", "sovereign-regions", "main", dnsItemsPath(dnsTestFQDN))
			items, _, _ := parseDNSItems(got)
			marked, all := releasesWithDNSWriter(fg)
			if all == 0 {
				t.Fatal("no release was written")
			}
			if tc.want == "" {
				if len(items) != 0 || marked != 0 {
					t.Fatalf("items = %#v, %d of %d releases marked, want none", items, marked, all)
				}
				return
			}
			if len(items) != 1 || items[0].item.Hostname != tc.want || marked != all {
				t.Fatalf("items = %#v, %d of %d releases marked, want %s and all", items, marked, all, tc.want)
			}
		})
	}
}

// TestApplicationOfASharedDomain: with a second Organization of the same domain
// an Application gets its item only while DNSReady of its Organization's present
// generation says that the names are its own; a standing item stays.
func TestApplicationOfASharedDomain(t *testing.T) {
	ctx := context.Background()
	public := func(name, subdomain string) *unstructured.Unstructured {
		o := makeOrg(name)
		o.SetGeneration(2)
		o.Object["spec"].(map[string]interface{})["tenantPublic"] = map[string]interface{}{"parentDomain": "omani.homes", "subdomain": subdomain}
		return o
	}
	ready := func(status string, generation int64) map[string]interface{} {
		return map[string]interface{}{"observedGeneration": generation, "conditions": []interface{}{
			map[string]interface{}{"type": "DNSReady", "status": status},
		}}
	}
	for _, tc := range []struct {
		name   string
		other  string
		status map[string]interface{}
		want   int
	}{
		{"another domain", "beta", nil, 1},
		{"no status", "Acme", nil, 0},
		{"not ready", "acme", ready("False", 2), 0},
		{"ready before the last change", "acme", ready("True", 1), 0},
		{"ready", "acme", ready("True", 2), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			org := public("acme", "")
			if tc.status != nil {
				org.Object["status"] = tc.status
			}
			r, fg := newFanoutDNSReconcilerOf(t, org, "grafana.{OrgDomain}", fanoutApp("mgmt-A", "mgmt-B"), public("beta", tc.other), networkRegistry("203.0.113.10", "203.0.113.20"))
			want := forOrganization(org, []dnsItem{{Hostname: "grafana.acme.omani.homes", Regions: []string{testRegionA, testRegionB}}})
			if err := r.syncDNSItems(ctx, "acme/earlier", []dnsItem{{Hostname: "earlier.acme.omani.homes"}}, true); err != nil {
				t.Fatal(err)
			}
			note, err := r.syncAppDNSItems(ctx, org, "acme/obs", want, []string{testRegionA, testRegionB})
			got, released := dnsFileOf(t, fg)
			if err != nil || len(got) != 1+tc.want || len(released) != 0 {
				t.Fatalf("items %#v, released %q, err %v; want %d of the Application", got, released, err, tc.want)
			}
			if says := strings.Contains(note, "Organization beta has the domain acme.omani.homes too"); says != (tc.want == 0) {
				t.Fatalf("note %q", note)
			}
		})
	}
}

// TestFanoutApplicationTakesALaterAddress: the registry is not watched, so a
// Ready Application whose items are not written is read again after
// UnsettledRecheck, and that pass writes them once the address is published.
func TestFanoutApplicationTakesALaterAddress(t *testing.T) {
	ctx := context.Background()
	r, fg := newFanoutDNSReconciler(t, fanoutApp("mgmt-A", "mgmt-B"), networkRegistry("203.0.113.10", ""))
	// Both regions serve, so only the missing address can ask for a pass.
	var asked []url.Values
	r.Cfg.PeerObserverURLTemplate = peerObserver(t, `{"region":"`+testRegionB+`","status":"True","reason":"Serving","message":"answered HTTP 200"}`, &asked).URL
	reconcileAndApplyAll(t, r, fg, "acme", "obs")
	releases, err := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace("").List(ctx, metav1.ListOptions{})
	if err != nil || len(releases.Items) == 0 {
		t.Fatalf("%v releases, err %v", releases, err)
	}
	for i := range releases.Items {
		hr := &releases.Items[i]
		hr.Object["status"] = map[string]interface{}{"conditions": []interface{}{
			map[string]interface{}{"type": "Ready", "status": "True", "reason": "InstallSucceeded", "message": "installed"},
		}}
		if _, err := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace(hr.GetNamespace()).Update(ctx, hr, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	pass := func() ctrl.Result {
		res, err := (&Runner{R: r}).Reconcile(ctx, appKey("acme", "obs"))
		if err != nil {
			t.Fatal(err)
		}
		if phase, _, msg := readPhaseAndReason(t, readApp(t, r, "acme", "obs")); phase != PhaseReady {
			t.Fatalf("phase %s (%s), want %s", phase, msg, PhaseReady)
		}
		return res
	}
	if got := pass(); got != (ctrl.Result{RequeueAfter: UnsettledRecheck}) {
		t.Fatalf("next pass %+v, want one after %s", got, UnsettledRecheck)
	}
	registry := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	if _, err := r.Dynamic.Resource(registry).Namespace("flux-system").Update(ctx, networkRegistry("203.0.113.10", "203.0.113.20"), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	pass()
	if s := d7RegionServingOf(t, readApp(t, r, "acme", "obs"), testRegionB); s["status"] != "True" {
		t.Fatalf("region B Serving = %v, want True", s)
	}
	if got := dnsFile(t, fg); len(got) != 1 || !reflect.DeepEqual(got[0].item.Regions, []string{testRegionA, testRegionB}) {
		t.Fatalf("items = %#v, want one in both regions", got)
	}
	if got := pass(); got != (ctrl.Result{}) {
		t.Fatalf("next pass %+v, want none: the items are written", got)
	}
	if _, _, msg := readPhaseAndReason(t, readApp(t, r, "acme", "obs")); strings.Contains(msg, dnsItemsNotWritten) {
		t.Fatalf("message %q still says that the address is not written", msg)
	}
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
		note, err := r.syncAppDNSItems(ctx, makeOrg("acme"), "acme/obs", moved, []string{testRegionB, testRegionA})
		if err != nil || !strings.Contains(note, "publishes no console address for "+testRegionB) ||
			!strings.Contains(note, "grafana.acme.omani.homes written earlier stands and answers in the order "+testRegionA+", "+testRegionB) {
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

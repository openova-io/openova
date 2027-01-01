package registrypivot

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// status holds node acks of every kind and keys that are no node ack.
var status = map[string]string{
	"node.a.registriesYaml": "v2",
	"node.b.registriesYaml": "v1", // laggard
	"node.c.registriesYaml": "",   // laggard (unset)
	"node.d.registriesYaml": "v2",
	"node.e.registriesYaml": "local-only",
	"registriesYamlActive":  "v2", // not a node ack
	"progressPercent":       "27", // ignored
	"node.f.reason":         "v2", // a node key, not its ack
	"g.registriesYaml":      "v2", // the ack name, not under a node
}

// TestCount counts only node ack keys whose value is accepted: step 04 takes
// v2 or local-only, upstream-flip only local-only.
func TestCount(t *testing.T) {
	if got := Count(status, Pivoted()); got != 3 {
		t.Errorf("Count(Pivoted) = %d, want 3 (the v2 and local-only node acks)", got)
	}
	if got := Count(status, LocalOnly()); got != 1 {
		t.Errorf("Count(LocalOnly) = %d, want 1 (only the local-only node ack)", got)
	}
}

// TestNodeEvidence_CountsTheNodesThatExist: the nodes of the region answer, not
// the acks. A node that was replaced leaves its ack behind: it neither stands
// for the new node nor holds the proof up.
func TestNodeEvidence_CountsTheNodesThatExist(t *testing.T) {
	const all, gone = "local-only", "worker-gone"
	for _, c := range []struct {
		name      string
		nodes     []string
		acks      map[string]string
		tolerance int
		want      string
	}{
		{"every node answered", []string{"cp-1", "worker-1"}, map[string]string{"cp-1": all, "worker-1": all}, 0, ""},
		{"a new node is silent, the ack of the one it replaced is still there", []string{"cp-1", "worker-1", "worker-new"},
			map[string]string{"cp-1": all, "worker-1": all, gone: all}, 0,
			"2 of 3 nodes acked local-only in ns/st (nodes that never answered: worker-new)"},
		{"the node that is gone never switched", []string{"cp-1", "worker-1"}, map[string]string{"cp-1": all, "worker-1": all, gone: "v2"}, 0, ""},
		{"one at another state, one silent", []string{"cp-1", "worker-1", "worker-2"}, map[string]string{"cp-1": all, "worker-1": "v2", "worker-2": ""}, 1,
			"1 of 3 nodes acked local-only in ns/st (nodes with another ack: worker-1; nodes that never answered: worker-2)"},
		{"within the tolerance", []string{"cp-1", "worker-1"}, map[string]string{"cp-1": all}, 1, ""},
		{"no node listed", nil, map[string]string{gone: all}, 0, "the list of the nodes is empty"},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := map[string]string{"registriesYamlActive": "v2"}
			for node, v := range c.acks {
				data["node."+node+".registriesYaml"] = v
			}
			ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: DaemonSetName, Namespace: "ns"}}
			ds.Status.DesiredNumberScheduled = 3 // it runs; the nodes are counted from their own list
			client := fake.NewSimpleClientset(ds, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "st", Namespace: "ns"}, Data: data})
			for _, n := range c.nodes {
				if err := client.Tracker().Add(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n}}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := NodeEvidence(t.Context(), Region{Client: client, NS: "ns", DS: DaemonSetName, Status: "st"}, LocalOnly(), c.tolerance)
			if err != nil || got != c.want {
				t.Errorf("NodeEvidence = %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

// TestRegions_DefaultClientReportsABadKubeconfig: with no client builder the
// production one reads the follower's kubeconfig; one it cannot read is a
// missing region, never a region dropped from the proof.
func TestRegions_DefaultClientReportsABadKubeconfig(t *testing.T) {
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "kubeconfigs", Namespace: "cutover"},
		Data:       map[string][]byte{"region-b.yaml": []byte("not a kubeconfig")},
	}
	primary := Region{Name: "primary", Client: fake.NewSimpleClientset(sec), NS: "cutover"}
	regions, missing := Regions(context.Background(), primary, Topology{Declared: true, Followers: 1, Secret: "kubeconfigs"}, nil)
	if len(regions) != 1 || len(missing) != 1 || !strings.Contains(missing[0], "region region-b: its kubeconfig in cutover/kubeconfigs gives no client") {
		t.Errorf("Regions = %d regions, missing %q; want the primary and region-b missing", len(regions), missing)
	}
}

// TestAskLocal: after a step skipped as done only a region that was never asked
// is asked; right after the step every value is replaced. A status that does
// not exist is an error, never an answer.
func TestAskLocal(t *testing.T) {
	for _, c := range []struct {
		name, active     string
		onlyIfNeverAsked bool
		want             string
		asked            bool
	}{
		{"after the step", "v1", false, "v2", true},
		{"after the step, taken back by hand", "rollback", false, "v2", true},
		{"skipped, first value", "v1", true, "v2", true},
		{"skipped, no value", "", true, "v2", true},
		{"skipped, asked before", "v2", true, "v2", false},
		{"skipped, taken back by hand", "rollback", true, "rollback", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "st", Namespace: "ns"},
				Data:       map[string]string{"registriesYamlActive": c.active, "kept": "yes"},
			}
			client := fake.NewSimpleClientset(cm)
			asked, err := AskLocal(t.Context(), Region{Client: client, NS: "ns", Status: "st"}, c.onlyIfNeverAsked)
			if err != nil || asked != c.asked {
				t.Fatalf("AskLocal = %v, %v; want %v", asked, err, c.asked)
			}
			got, err := client.CoreV1().ConfigMaps("ns").Get(t.Context(), "st", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got.Data["registriesYamlActive"] != c.want || got.Data["kept"] != "yes" {
				t.Errorf("the status is %v, want registriesYamlActive=%s and the other keys kept", got.Data, c.want)
			}
		})
	}
	for _, skipped := range []bool{true, false} {
		if asked, err := AskLocal(t.Context(), Region{Client: fake.NewSimpleClientset(), NS: "ns", Status: "st"}, skipped); err == nil || asked {
			t.Errorf("without a status (skipped=%v): AskLocal = %v, %v; want an error", skipped, asked, err)
		}
	}
}

package registrypivot

import (
	"context"
	"slices"
	"strings"
	"testing"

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

// TestUnacked lists exactly the nodes whose ack is not accepted, ignoring the
// keys that are no node ack.
func TestUnacked(t *testing.T) {
	got := Unacked(status, Pivoted())
	slices.Sort(got)
	if !slices.Equal(got, []string{"b", "c"}) {
		t.Errorf("Unacked(Pivoted) = %v, want [b c]", got)
	}
	// SOV-250: upstream-flip waits for local-only; a v2 node still lags.
	got = Unacked(status, LocalOnly())
	slices.Sort(got)
	if !slices.Equal(got, []string{"a", "b", "c", "d"}) {
		t.Errorf("Unacked(LocalOnly) = %v, want [a b c d]", got)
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

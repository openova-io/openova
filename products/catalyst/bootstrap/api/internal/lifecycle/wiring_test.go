// An outside test: package crossregion, whose writer it drives, imports lifecycle.
package lifecycle_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/crossregion"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

const wtFQDN = "sov.example.test"

const wtOlder = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: sovereign-wiring\n  namespace: flux-system\n" +
	"data:\n  KEPT: \"yes\"\n  PEER: older\n"

func wtRoot(region string) string {
	return "clusters/" + wtFQDN + "/regions/" + region + "/platform/root/"
}

// wtRig is a fleet repository with the seeded regions alpha and beta; file is
// the wiring of alpha, or empty for a region seeded without one.
func wtRig(t *testing.T, file string) (*fake.Writer, *lifecycle.WiringFile) {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	for _, region := range []string{"alpha", "beta"} {
		w.Put(lifecycle.FleetRepo, wtRoot(region)+"kustomization.yaml", []byte("apiVersion: kustomize.config.k8s.io/v1beta1\n"+
			"kind: Kustomization\nresources:\n- sovereign-variables.yaml\n- bootstrap-kit.yaml\n"))
	}
	if file != "" {
		w.Put(lifecycle.FleetRepo, wtRoot("alpha")+"sovereign-wiring.yaml", []byte(file))
	}
	return w, &lifecycle.WiringFile{Git: w, FQDN: wtFQDN}
}

func wtVariables(fqdn, region string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "sovereign-variables", Namespace: "flux-system"},
		Data: map[string]string{"SOVEREIGN_FQDN": fqdn, "SOVEREIGN_REGION_CANONICAL_LABEL": region}}
}

func wtRead(t *testing.T, w *fake.Writer, path string, into any) {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.Catalog(), lifecycle.FleetRepo, path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := yaml.Unmarshal(b, into); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
}

func wtData(t *testing.T, w *fake.Writer) map[string]string {
	t.Helper()
	var cm corev1.ConfigMap
	wtRead(t, w, wtRoot("alpha")+"sovereign-wiring.yaml", &cm)
	return cm.Data
}

func TestWiringFileChangesOnlyItsKeys(t *testing.T) {
	w, f := wtRig(t, wtOlder)
	committed, err := f.SetWiring(context.Background(), k8sfake.NewSimpleClientset(wtVariables(wtFQDN, "alpha")), map[string]string{"PEER": "newer", "ADDED": "1"})
	if err != nil || !committed {
		t.Fatalf("committed %v, err %v", committed, err)
	}
	if got, want := wtData(t, w), map[string]string{"KEPT": "yes", "PEER": "newer", "ADDED": "1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("data %v, want %v", got, want)
	}
	commits := w.Commits()
	if len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{wtRoot("alpha") + "sovereign-wiring.yaml"}) {
		t.Fatalf("commits %+v, want one that changes the wiring of alpha alone", commits)
	}
	if !strings.HasSuffix(commits[0].Message, "\nRequested-Via: controller") {
		t.Fatalf("message %q", commits[0].Message)
	}
}

func TestWiringFileCreatesTheFileAndListsIt(t *testing.T) {
	w, f := wtRig(t, "")
	committed, err := f.SetWiring(context.Background(), k8sfake.NewSimpleClientset(wtVariables(wtFQDN, "alpha")), map[string]string{"PEER": "beta"})
	if err != nil || !committed {
		t.Fatalf("committed %v, err %v", committed, err)
	}
	if n := len(w.Commits()); n != 1 {
		t.Fatalf("%d commits, want the file and its listing in one", n)
	}
	var cm corev1.ConfigMap
	wtRead(t, w, wtRoot("alpha")+crossregion.WiringConfigMap+".yaml", &cm)
	if cm.Kind != "ConfigMap" || cm.Name != crossregion.WiringConfigMap || cm.Namespace != "flux-system" || cm.Data["PEER"] != "beta" ||
		cm.Annotations["kustomize.toolkit.fluxcd.io/substitute"] != "disabled" || cm.Labels["app.kubernetes.io/managed-by"] != "flux" {
		t.Fatalf("created %+v", cm)
	}
	var k struct{ Resources []string }
	wtRead(t, w, wtRoot("alpha")+"kustomization.yaml", &k)
	if want := []string{"sovereign-variables.yaml", "sovereign-wiring.yaml", "bootstrap-kit.yaml"}; !reflect.DeepEqual(k.Resources, want) {
		t.Fatalf("resources %v, want %v", k.Resources, want)
	}
	wtRead(t, w, wtRoot("beta")+"kustomization.yaml", &k)
	if len(k.Resources) != 2 {
		t.Fatalf("the other region changed: %v", k.Resources)
	}
}

func TestWiringFileCommitsNothingWhenEqual(t *testing.T) {
	w, f := wtRig(t, wtOlder)
	committed, err := f.SetWiring(context.Background(), k8sfake.NewSimpleClientset(wtVariables(wtFQDN, "alpha")), map[string]string{"PEER": "older"})
	if err != nil || committed || len(w.Commits()) != 0 {
		t.Fatalf("committed %v, err %v, %d commits", committed, err, len(w.Commits()))
	}
}

func TestWiringFileRefusesARegionThatIsNotSeeded(t *testing.T) {
	for name, c := range map[string]struct {
		fqdn, region, want string
	}{
		"not listed in Git":      {wtFQDN, "gamma", "region is not seeded"},
		"without a region id":    {wtFQDN, "", "SOVEREIGN_REGION_CANONICAL_LABEL"},
		"of another Sovereign":   {"other.example.test", "alpha", "belongs to"},
		"without a Sovereign id": {"", "alpha", "belongs to"},
	} {
		t.Run(name, func(t *testing.T) {
			w, f := wtRig(t, wtOlder)
			committed, err := f.SetWiring(context.Background(), k8sfake.NewSimpleClientset(wtVariables(c.fqdn, c.region)), map[string]string{"PEER": "newer"})
			if err == nil || !strings.Contains(err.Error(), c.want) || committed || len(w.Commits()) != 0 {
				t.Fatalf("committed %v, err %v, %d commits", committed, err, len(w.Commits()))
			}
		})
	}
}

// Flux owns the ConfigMap and Git holds an older value: the whole path of the
// wiring ends in one commit of the computed value and changes no value in the
// cluster, not even when it runs again: Flux is only asked to reconcile.
func TestWiringFileCommitsTheComputedValueOverAnOlderOne(t *testing.T) {
	w, f := wtRig(t, wtOlder)
	cs := k8sfake.NewSimpleClientset(wtVariables(wtFQDN, "alpha"), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "sovereign-wiring", Namespace: "flux-system", Labels: map[string]string{"kustomize.toolkit.fluxcd.io/name": "sovereign-root"}},
		Data:       map[string]string{"KEPT": "yes", "PEER": "older"},
	})
	kit := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": "bootstrap-kit", "namespace": "flux-system"},
		"spec": map[string]any{"postBuild": map[string]any{"substituteFrom": []any{
			map[string]any{"kind": "ConfigMap", "name": "sovereign-wiring", "optional": true},
		}}},
	}}
	source := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
		"metadata": map[string]any{"name": "sovereign-region", "namespace": "flux-system"},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}: "KustomizationList",
		{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "gitrepositories"}:   "GitRepositoryList",
	}, kit, source)
	for pass, want := range []bool{true, false} {
		wrote, err := crossregion.WriteWiring(context.Background(), cs, dyn, []string{"bootstrap-kit"}, map[string]string{"PEER": "computed"}, time.Second, f)
		if err != nil || wrote != want {
			t.Fatalf("pass %d: wrote %v, err %v", pass, wrote, err)
		}
	}
	if got := wtData(t, w); got["PEER"] != "computed" || len(w.Commits()) != 1 {
		t.Fatalf("data %v after %d commits, want the computed value in one", got, len(w.Commits()))
	}
	for _, a := range append(cs.Actions(), dyn.Actions()...) {
		p, ok := a.(k8stesting.PatchAction)
		if a.GetVerb() == "get" || ok && a.GetResource().Resource != "configmaps" && strings.HasPrefix(string(p.GetPatch()), `{"metadata":{"annotations":`) && !strings.Contains(string(p.GetPatch()), `"spec"`) {
			continue
		}
		t.Fatalf("a value written in the cluster: %s %s", a.GetVerb(), a.GetResource().Resource)
	}
}

// The value is in force in the cluster but Git does not hold it: it changed
// between the read of the seed and the hand-over (an older value in the file),
// or the region was seeded without wiring (no file, and the ConfigMap is still
// the one the API wrote). The next pass commits it, once.
func TestWiringInForceButMissingInGitIsCommitted(t *testing.T) {
	for name, c := range map[string]struct {
		inGit string
		owner map[string]string
	}{
		"an older value in Git": {wtOlder, map[string]string{"kustomize.toolkit.fluxcd.io/name": "sovereign-region"}},
		"no file in Git":        {"", nil},
	} {
		t.Run(name, func(t *testing.T) {
			w, f := wtRig(t, c.inGit)
			cs := k8sfake.NewSimpleClientset(wtVariables(wtFQDN, "alpha"), &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "sovereign-wiring", Namespace: "flux-system", Labels: c.owner},
				Data:       map[string]string{"PEER": "computed"},
			})
			kit := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
				"metadata": map[string]any{"name": "bootstrap-kit", "namespace": "flux-system",
					"labels": map[string]any{"kustomize.toolkit.fluxcd.io/name": "sovereign-region"}},
				"spec": map[string]any{"postBuild": map[string]any{"substituteFrom": []any{
					map[string]any{"kind": "ConfigMap", "name": "sovereign-wiring", "optional": true},
				}}},
			}}
			source := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
				"metadata": map[string]any{"name": "sovereign-region", "namespace": "flux-system"},
			}}
			dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}: "KustomizationList",
				{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "gitrepositories"}:   "GitRepositoryList",
			}, kit, source)
			for pass, want := range []bool{true, false} {
				wrote, err := crossregion.WriteWiring(context.Background(), cs, dyn, []string{"bootstrap-kit"}, map[string]string{"PEER": "computed"}, time.Second, f)
				if err != nil || wrote != want {
					t.Fatalf("pass %d: wrote %v, err %v", pass, wrote, err)
				}
			}
			if got := wtData(t, w); got["PEER"] != "computed" || len(w.Commits()) != 1 {
				t.Fatalf("data %v after %d commits, want the value in force in one", got, len(w.Commits()))
			}
		})
	}
}

package crossregion

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
)

const (
	pairSwitch = "SOVEREIGN_ENABLE_CNPG_PAIR"
	peerNames  = "SOVEREIGN_PEER_CLUSTERMESH_NAMES"
)

var both = []string{"sovereign-tls", kitKustomization}

// listed is a Kustomization of this release: it names the wiring as a source.
func listed(name string, inline map[string]any) *unstructured.Unstructured {
	post := map[string]any{"substituteFrom": []any{
		map[string]any{"kind": "ConfigMap", "name": "sovereign-variables"},
		map[string]any{"kind": "ConfigMap", "name": WiringConfigMap, "optional": true},
	}}
	if inline != nil {
		post["substitute"] = inline
	}
	u := kitKustomizationObject()
	u.SetName(name)
	u.Object["spec"] = map[string]any{"interval": "5m", "postBuild": post}
	return u
}

func configMap(name string, labels, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: helmwatch.FluxNamespace, Labels: labels}, Data: data}
}

func wiringRig(t *testing.T, kustomizations []*unstructured.Unstructured, cms ...runtime.Object) (*k8sfake.Clientset, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	dyn := fakeRegion(t, kustomizations...)
	dyn.ClearActions()
	cms = append(cms, configMap("sovereign-variables", nil, map[string]string{pairSwitch: "false"}))
	return k8sfake.NewSimpleClientset(cms...), dyn
}

func currentRelease() []*unstructured.Unstructured {
	return []*unstructured.Unstructured{listed("sovereign-tls", nil), listed(kitKustomization, nil)}
}

// writes are the recorded actions that change something.
func writes(actions []k8stesting.Action) []k8stesting.Action {
	var out []k8stesting.Action
	for _, a := range actions {
		if a.GetVerb() != "get" && a.GetVerb() != "list" {
			out = append(out, a)
		}
	}
	return out
}

func patchOf(t *testing.T, a k8stesting.Action) (string, map[string]any) {
	t.Helper()
	p, ok := a.(k8stesting.PatchAction)
	if !ok {
		t.Fatalf("action %s %s is not a patch", a.GetVerb(), a.GetResource().Resource)
	}
	body := map[string]any{}
	if err := json.Unmarshal(p.GetPatch(), &body); err != nil {
		t.Fatalf("patch body: %v", err)
	}
	return p.GetName(), body
}

func wiringData(t *testing.T, cs kubernetes.Interface) map[string]string {
	t.Helper()
	cm, err := cs.CoreV1().ConfigMaps(helmwatch.FluxNamespace).Get(context.Background(), WiringConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the wiring: %v", err)
	}
	return cm.Data
}

type recordedGit struct {
	calls []map[string]string
}

func (g *recordedGit) SetWiring(_ context.Context, _ kubernetes.Interface, values map[string]string) (bool, error) {
	g.calls = append(g.calls, values)
	return true, nil
}

func TestWriteWiringNeverPatchesSpecWhenTheSourceIsListed(t *testing.T) {
	values := map[string]string{pairSwitch: "true", peerNames: "region-b"}
	for name, cms := range map[string][]runtime.Object{
		"absent":  nil,
		"present": {configMap(WiringConfigMap, nil, map[string]string{"OTHER": "kept"})},
	} {
		t.Run(name, func(t *testing.T) {
			cs, dyn := wiringRig(t, currentRelease(), cms...)
			changed, err := WriteWiring(context.Background(), cs, dyn, both, values, testTimeout, nil)
			if err != nil || !changed {
				t.Fatalf("changed=%v err=%v, want a write", changed, err)
			}
			for _, a := range writes(dyn.Actions()) {
				if ks, body := patchOf(t, a); body["spec"] != nil {
					t.Errorf("patch of Kustomization %s changes the specification: %v", ks, body)
				}
			}
			got := wiringData(t, cs)
			if got[pairSwitch] != "true" || got[peerNames] != "region-b" {
				t.Errorf("wiring = %v", got)
			}
			if name == "present" && got["OTHER"] != "kept" {
				t.Errorf("the key of another caller is gone: %v", got)
			}

			// The second pass finds the values effective and writes nothing.
			cs.ClearActions()
			dyn.ClearActions()
			changed, err = WriteWiring(context.Background(), cs, dyn, both, values, testTimeout, nil)
			if err != nil || changed {
				t.Fatalf("second pass: changed=%v err=%v, want nothing", changed, err)
			}
			if n := len(writes(cs.Actions())) + len(writes(dyn.Actions())); n != 0 {
				t.Errorf("second pass wrote %d times", n)
			}
		})
	}
}

func TestWriteWiringWritesAllKeysInOnePatch(t *testing.T) {
	cs, dyn := wiringRig(t, currentRelease(), configMap(WiringConfigMap, nil, map[string]string{"SAME": "1", "OTHER": "kept"}))
	changed, err := WriteWiring(context.Background(), cs, dyn, both,
		map[string]string{pairSwitch: "true", peerNames: "region-b", "SAME": "1"}, testTimeout, nil)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	got := writes(cs.Actions())
	if len(got) != 1 {
		t.Fatalf("%d writes of the ConfigMap, want one", len(got))
	}
	_, body := patchOf(t, got[0])
	if want := map[string]any{pairSwitch: "true", peerNames: "region-b"}; !reflect.DeepEqual(body["data"], want) {
		t.Errorf("patched data = %v, want %v", body["data"], want)
	}
}

func TestWriteWiringAsksEveryKustomizationToReconcile(t *testing.T) {
	cs, dyn := wiringRig(t, currentRelease())
	if _, err := WriteWiring(context.Background(), cs, dyn, both, map[string]string{pairSwitch: "true"}, testTimeout, nil); err != nil {
		t.Fatal(err)
	}
	var asked []string
	for _, a := range writes(dyn.Actions()) {
		name, body := patchOf(t, a)
		meta, _ := body["metadata"].(map[string]any)
		annotations, _ := meta["annotations"].(map[string]any)
		if annotations[reconcileRequestedAt] == nil || len(annotations) != 1 || len(meta) != 1 || len(body) != 1 {
			t.Errorf("patch of %s is more than the request to reconcile: %v", name, body)
		}
		asked = append(asked, name)
	}
	if !reflect.DeepEqual(asked, both) {
		t.Errorf("asked %v, want %v in this order", asked, both)
	}

	// One refusal does not keep the next one from being asked.
	cs, dyn = wiringRig(t, currentRelease())
	dyn.PrependReactor("patch", "kustomizations", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.(k8stesting.PatchAction).GetName() == "sovereign-tls" {
			return true, nil, errors.New("refused")
		}
		return false, nil, nil
	})
	changed, err := WriteWiring(context.Background(), cs, dyn, both, map[string]string{pairSwitch: "true"}, testTimeout, nil)
	if !changed || err == nil {
		t.Errorf("changed=%v err=%v, want the write and the refusal", changed, err)
	}
	if n := len(writes(dyn.Actions())); n != 2 {
		t.Errorf("%d Kustomizations asked, want 2", n)
	}
}

func TestWriteWiringHandsAFluxOwnedMapToGit(t *testing.T) {
	owned := configMap(WiringConfigMap, map[string]string{fluxOwnerLabel: "sovereign-root"}, map[string]string{pairSwitch: "false"})
	values := map[string]string{pairSwitch: "true", peerNames: "region-b"}

	cs, dyn := wiringRig(t, currentRelease(), owned)
	git := &recordedGit{}
	changed, err := WriteWiring(context.Background(), cs, dyn, both, values, testTimeout, git)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if len(git.calls) != 1 || !reflect.DeepEqual(git.calls[0], values) {
		t.Errorf("Git got %v, want one call with %v", git.calls, values)
	}

	// The installing side has no Git writer: an error that says so, and the
	// process-level writer turns it into a log line and no change.
	if _, err := WriteWiring(context.Background(), cs, dyn, both, values, testTimeout, nil); !errors.Is(err, ErrHeldByGit) || !strings.Contains(err.Error(), "held by Git") {
		t.Errorf("err = %v, want: held by Git", err)
	}
	var log strings.Builder
	changed, err = Wiring{CallTimeout: testTimeout, Log: textLog(&log)}.Write(context.Background(), cs, dyn, both, values)
	if changed || err != nil {
		t.Errorf("changed=%v err=%v, want no change and no error", changed, err)
	}
	if strings.Count(log.String(), "held by Git") != 1 {
		t.Errorf("log = %q, want one line", log.String())
	}
	if n := len(writes(cs.Actions())) + len(writes(dyn.Actions())); n != 0 {
		t.Errorf("%d cluster writes on a ConfigMap Flux owns", n)
	}
}

func TestWriteWiringFallsBackOnAnOlderRelease(t *testing.T) {
	older := kitKustomizationObject()
	for name, tc := range map[string][]*unstructured.Unstructured{
		"source not named": {listed("sovereign-tls", nil), older},
		"other value inline": {
			listed("sovereign-tls", nil), listed(kitKustomization, map[string]any{pairSwitch: "false"}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			cs, dyn := wiringRig(t, tc)
			values := map[string]string{pairSwitch: "true", peerNames: "region-b"}
			changed, err := WriteWiring(context.Background(), cs, dyn, both, values, testTimeout, nil)
			if err != nil || !changed {
				t.Fatalf("changed=%v err=%v", changed, err)
			}
			if n := len(writes(cs.Actions())); n != 0 {
				t.Errorf("%d ConfigMap writes, want the inline patch only", n)
			}
			got := writes(dyn.Actions())
			if len(got) != 2 {
				t.Fatalf("%d patches, want one of each Kustomization", len(got))
			}
			for i, a := range got {
				ks, body := patchOf(t, a)
				inline, _, _ := unstructured.NestedMap(body, "spec", "postBuild", "substitute")
				if ks != both[i] || !reflect.DeepEqual(inline, map[string]any{pairSwitch: "true", peerNames: "region-b"}) {
					t.Errorf("patch %d of %s = %v", i, ks, body)
				}
			}
			if changed, err = WriteWiring(context.Background(), cs, dyn, both, values, testTimeout, nil); changed || err != nil {
				t.Errorf("second pass: changed=%v err=%v", changed, err)
			}
		})
	}

	// The refusal of the lock arrives unchanged.
	refusal := errors.New("the specification of this object belongs to Git")
	cs, dyn := wiringRig(t, []*unstructured.Unstructured{older})
	dyn.PrependReactor("patch", "kustomizations", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, refusal
	})
	if _, err := WriteWiring(context.Background(), cs, dyn, []string{kitKustomization}, map[string]string{pairSwitch: "true"}, testTimeout, nil); err != refusal { //nolint:errorlint // unchanged is the point
		t.Errorf("err = %v, want the refusal itself", err)
	}
}

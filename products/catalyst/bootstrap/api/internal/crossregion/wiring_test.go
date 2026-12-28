package crossregion

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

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
		if annotations[reconcileRequestedAt] == nil || annotations[wiringRequested] == nil || len(annotations) != 2 || len(meta) != 1 || len(body) != 1 {
			t.Errorf("patch of %s is more than the request to reconcile: %v", name, body)
		}
		asked = append(asked, name)
	}
	if !reflect.DeepEqual(asked, both) {
		t.Errorf("asked %v, want %v in this order", asked, both)
	}

	// One refusal does not keep the next one from being asked.
	cs, dyn = wiringRig(t, currentRelease())
	refuse := true
	dyn.PrependReactor("patch", "kustomizations", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if refuse && a.(k8stesting.PatchAction).GetName() == "sovereign-tls" {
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

	// The refused request is repeated on every pass until it is accepted, also
	// though every value is in force by now; the accepted one is not.
	for pass, want := range [][]string{{"sovereign-tls"}, {"sovereign-tls"}, nil} {
		refuse = pass == 0
		dyn.ClearActions()
		changed, err := WriteWiring(context.Background(), cs, dyn, both, map[string]string{pairSwitch: "true"}, testTimeout, nil)
		if changed || (err != nil) != refuse {
			t.Errorf("repeat %d: changed=%v err=%v", pass, changed, err)
		}
		var asked []string
		for _, a := range writes(dyn.Actions()) {
			name, _ := patchOf(t, a)
			asked = append(asked, name)
		}
		if !reflect.DeepEqual(asked, want) {
			t.Errorf("repeat %d: asked %v, want %v", pass, asked, want)
		}
	}
}

// regionRepository is the source of the region's folder in the Sovereign's Git.
func regionRepository() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": helmwatch.GitRepositoryGVR.Group + "/" + helmwatch.GitRepositoryGVR.Version, "kind": "GitRepository",
		"metadata": map[string]any{"name": regionSource, "namespace": helmwatch.FluxNamespace},
	}}
}

// asksOfGit counts the requests to fetch the region's folder.
func asksOfGit(actions []k8stesting.Action) int {
	n := 0
	for _, a := range writes(actions) {
		if a.GetResource() == helmwatch.GitRepositoryGVR {
			n++
		}
	}
	return n
}

// A value in force in the cluster is no proof that Git holds it: Git is asked
// too, wherever Git holds the region. At the first boot it does not yet.
func TestWriteWiringGivesGitAValueThatIsInForceAlready(t *testing.T) {
	values := map[string]string{pairSwitch: "true"}
	fromGit := listed(kitKustomization, nil)
	fromGit.SetLabels(map[string]string{fluxOwnerLabel: regionSource})
	for name, c := range map[string]struct {
		owner map[string]string
		kit   *unstructured.Unstructured
		calls int
	}{
		"Flux owns the ConfigMap":                      {map[string]string{fluxOwnerLabel: regionSource}, fromGit, 1},
		"Git holds the region but not yet its wiring":  {nil, fromGit, 1},
		"first boot, no folder of the region in a Git": {nil, listed(kitKustomization, nil), 0},
	} {
		t.Run(name, func(t *testing.T) {
			cs, dyn := wiringRig(t, []*unstructured.Unstructured{c.kit, regionRepository()}, configMap(WiringConfigMap, c.owner, values))
			git := &recordedGit{}
			changed, err := WriteWiring(context.Background(), cs, dyn, []string{kitKustomization}, values, testTimeout, git)
			if err != nil || changed != (c.calls == 1) {
				t.Fatalf("changed=%v err=%v", changed, err)
			}
			if len(git.calls) != c.calls || c.calls == 1 && !reflect.DeepEqual(git.calls[0], values) {
				t.Errorf("Git got %v, want %d calls with every value", git.calls, c.calls)
			}
			if n := asksOfGit(dyn.Actions()); n != c.calls {
				t.Errorf("the repository was asked %d times, want %d", n, c.calls)
			}
			if n := len(writes(cs.Actions())); n != 0 {
				t.Errorf("%d writes of a ConfigMap that holds the value", n)
			}
		})
	}
}

// heldGit holds every value already: nothing is left to commit.
type heldGit struct{}

func (heldGit) SetWiring(context.Context, kubernetes.Interface, map[string]string) (bool, error) {
	return false, nil
}

func TestWriteWiringRepeatsTheRequestAfterACommit(t *testing.T) {
	owner := map[string]string{fluxOwnerLabel: regionSource}
	values := map[string]string{pairSwitch: "true"}
	kustomizations := []*unstructured.Unstructured{listed(kitKustomization, nil), regionRepository()}
	cs, dyn := wiringRig(t, kustomizations, configMap(WiringConfigMap, owner, map[string]string{pairSwitch: "false"}))
	refuse := true
	dyn.PrependReactor("patch", "gitrepositories", func(k8stesting.Action) (bool, runtime.Object, error) {
		return refuse, nil, errors.New("refused")
	})
	write := func(git GitWiring) (bool, error) {
		dyn.ClearActions()
		return WriteWiring(context.Background(), cs, dyn, []string{kitKustomization}, values, testTimeout, git)
	}
	if changed, err := write(&recordedGit{}); !changed || err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("changed=%v err=%v, want the commit and the refusal", changed, err)
	}
	// Committed, but the cluster does not hold the value yet: asked again.
	refuse = false
	if changed, err := write(heldGit{}); changed || err != nil || asksOfGit(dyn.Actions()) != 1 {
		t.Errorf("changed=%v err=%v asked=%d, want one more request", changed, err, asksOfGit(dyn.Actions()))
	}
	// Flux applied the file: nothing is left to ask of the repository.
	cs = k8sfake.NewSimpleClientset(configMap(WiringConfigMap, owner, values), configMap("sovereign-variables", nil, nil))
	if changed, err := write(heldGit{}); changed || err != nil || asksOfGit(dyn.Actions()) != 0 {
		t.Errorf("changed=%v err=%v asked=%d, want nothing", changed, err, asksOfGit(dyn.Actions()))
	}
}

// The value is in force from another source than the ConfigMap. It is committed
// and the repository refuses the request: it is asked until Flux has applied
// the file, and no pass fails the caller.
func TestWriteRepeatsTheRequestForAValueInForceFromAnotherSource(t *testing.T) {
	owner := map[string]string{fluxOwnerLabel: regionSource}
	values := map[string]string{pairSwitch: "true"}
	_, dyn := wiringRig(t, []*unstructured.Unstructured{listed(kitKustomization, map[string]any{pairSwitch: "true"}), regionRepository()})
	refuse := true
	dyn.PrependReactor("patch", "gitrepositories", func(k8stesting.Action) (bool, runtime.Object, error) {
		return refuse, nil, errors.New("refused")
	})
	for _, pass := range []struct {
		name   string
		git    GitWiring
		refuse bool
		data   map[string]string // of the ConfigMap in the cluster
		asked  int
	}{
		{"commit, request refused", &recordedGit{}, true, nil, 1},
		{"refused again", heldGit{}, true, nil, 1},
		{"accepted", heldGit{}, false, nil, 1},
		{"Flux applied the file", heldGit{}, false, values, 0},
	} {
		refuse = pass.refuse
		dyn.ClearActions()
		cs := k8sfake.NewSimpleClientset(configMap(WiringConfigMap, owner, pass.data), configMap("sovereign-variables", nil, nil))
		if _, err := (Wiring{Git: pass.git, CallTimeout: testTimeout, Log: quietLog()}).Write(context.Background(), cs, dyn, []string{kitKustomization}, values); err != nil {
			t.Errorf("%s: %v", pass.name, err)
		}
		if n := asksOfGit(dyn.Actions()); n != pass.asked {
			t.Errorf("%s: the repository was asked %d times, want %d", pass.name, n, pass.asked)
		}
	}
}

// silentGit does not answer: a call ends only when its context does.
type silentGit struct{ calls int }

func (g *silentGit) SetWiring(ctx context.Context, _ kubernetes.Interface, _ map[string]string) (bool, error) {
	g.calls++
	<-ctx.Done()
	return false, ctx.Err()
}

// With every value in force, what is left (Git, a reconcile request) is one
// line in the log and comes again on the next pass; it never fails the caller.
// With a value that is not in force the caller gets the error.
func TestWriteWithEveryValueInForceOutlivesARefusal(t *testing.T) {
	owner := map[string]string{fluxOwnerLabel: regionSource}
	values := map[string]string{pairSwitch: "true"}
	for name, c := range map[string]struct {
		owner    map[string]string
		inForce  string
		git      GitWiring
		refuse   string // resource whose patches are refused
		wantFail bool
	}{
		"Git does not answer":                       {owner, "true", &silentGit{}, "", false},
		"a Kustomization refuses the request":       {owner, "true", heldGit{}, "kustomizations", false},
		"the repository refuses the request":        {nil, "true", heldGit{}, "gitrepositories", false},
		"Git does not answer, a value is not there": {owner, "false", &silentGit{}, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			kit := listed(kitKustomization, nil)
			kit.SetLabels(owner)
			cs, dyn := wiringRig(t, []*unstructured.Unstructured{kit, regionRepository()},
				configMap(WiringConfigMap, c.owner, map[string]string{pairSwitch: c.inForce}))
			refused := 0
			dyn.PrependReactor("patch", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
				if a.GetResource().Resource != c.refuse {
					return false, nil, nil
				}
				refused++
				return true, nil, errors.New("refused")
			})
			var log strings.Builder
			w := Wiring{Git: c.git, CallTimeout: 50 * time.Millisecond, Log: textLog(&log)}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			for pass := 1; pass <= 2; pass++ {
				if _, err := w.Write(ctx, cs, dyn, []string{kitKustomization}, values); (err != nil) != c.wantFail {
					t.Fatalf("pass %d: err=%v, want an error: %v", pass, err, c.wantFail)
				}
				if c.wantFail {
					return
				}
				tries := refused
				if g, ok := c.git.(*silentGit); ok {
					tries = g.calls
				}
				if lines := strings.Count(log.String(), "every value is in force"); tries != pass || lines != pass {
					t.Fatalf("pass %d: %d tries and %d log lines, want one of each per pass: %s", pass, tries, lines, log.String())
				}
			}
		})
	}
}

// Git and the ConfigMap hold the value, a later source has another one: no
// fetch of the repository can help, so the error names the cause.
func TestWriteWiringNamesALaterSourceThatOverridesGit(t *testing.T) {
	values := map[string]string{pairSwitch: "true"}
	kit := listed(kitKustomization, nil)
	if err := unstructured.SetNestedSlice(kit.Object, []any{
		map[string]any{"kind": "ConfigMap", "name": WiringConfigMap, "optional": true},
		map[string]any{"kind": "ConfigMap", "name": "later"},
	}, "spec", "postBuild", "substituteFrom"); err != nil {
		t.Fatal(err)
	}
	cs, dyn := wiringRig(t, []*unstructured.Unstructured{kit, regionRepository()},
		configMap(WiringConfigMap, map[string]string{fluxOwnerLabel: regionSource}, values),
		configMap("later", nil, map[string]string{pairSwitch: "false"}))
	_, err := WriteWiring(context.Background(), cs, dyn, []string{kitKustomization}, values, testTimeout, heldGit{})
	if err == nil || !strings.Contains(err.Error(), "later substituteFrom source overrides") {
		t.Errorf("err = %v, want the overriding source", err)
	}
	if n := asksOfGit(dyn.Actions()); n != 0 {
		t.Errorf("the repository was asked %d times, want 0", n)
	}
}

func TestWriteWiringHandsAFluxOwnedMapToGit(t *testing.T) {
	owned := configMap(WiringConfigMap, map[string]string{fluxOwnerLabel: "sovereign-root"}, map[string]string{pairSwitch: "false"})
	values := map[string]string{pairSwitch: "true", peerNames: "region-b"}

	cs, dyn := wiringRig(t, append(currentRelease(), regionRepository()), owned)
	git := &recordedGit{}
	changed, err := WriteWiring(context.Background(), cs, dyn, both, values, testTimeout, git)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if len(git.calls) != 1 || !reflect.DeepEqual(git.calls[0], values) {
		t.Errorf("Git got %v, want one call with %v", git.calls, values)
	}
	if n := len(writes(cs.Actions())); n != 0 {
		t.Errorf("%d writes of a ConfigMap Flux owns", n)
	}
	cs.ClearActions()
	dyn.ClearActions()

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

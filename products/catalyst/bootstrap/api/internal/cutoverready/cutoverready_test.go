package cutoverready

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/registrypivot"
)

const digest = "rc7@sha256:aa"

func object(apiVersion, kind, namespace, name string, fields map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind}}
	for k, v := range fields {
		u.Object[k] = v
	}
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

func running(version, tag, revision string) []runtime.Object {
	return []runtime.Object{
		object("v1", "ConfigMap", fluxNamespace, releaseName, map[string]any{"data": map[string]any{releaseKey: version}}),
		object("source.toolkit.fluxcd.io/v1", "OCIRepository", fluxNamespace, catalogName, map[string]any{
			"spec": map[string]any{"ref": map[string]any{"tag": tag}}, "status": map[string]any{"artifact": map[string]any{"revision": revision}}}),
	}
}

func helmRelease(namespace, name, ready string) *unstructured.Unstructured {
	return object("helm.toolkit.fluxcd.io/v2", "HelmRelease", namespace, name, map[string]any{"status": map[string]any{
		"conditions": []any{map[string]any{"type": "Ready", "status": ready, "message": "install failed\nmore"}}}})
}

func deployment(namespace, name string, ready int32) *appsv1.Deployment {
	two := int32(2)
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: appsv1.DeploymentSpec{Replicas: &two}, Status: appsv1.DeploymentStatus{ReadyReplicas: ready, UpdatedReplicas: 2}}
}

func dyn(objs ...runtime.Object) dynamic.Interface {
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		ociRepositories: "OCIRepositoryList", helmReleases: "HelmReleaseList",
	}, objs...)
}

// pair is a Sovereign of two regions; topology overrides what it declares.
type pair struct {
	follower []runtime.Object
	core     []runtime.Object
	noAccess error
	topology *registrypivot.Topology
	status   map[string]string
}

// check runs the readiness check on a fake clock and tells how often it waited.
func (p pair) check(t *testing.T, ctx context.Context) (int, error) {
	t.Helper()
	savedNow, savedSleep, savedIn := registrypivot.Now, registrypivot.Sleep, InCluster
	t.Cleanup(func() { registrypivot.Now, registrypivot.Sleep, InCluster = savedNow, savedSleep, savedIn })
	now, sleeps := time.Unix(0, 0), 0
	registrypivot.Now = func() time.Time { return now }
	registrypivot.Sleep = func(ctx context.Context, d time.Duration) error { now = now.Add(d); sleeps++; return ctx.Err() }
	InCluster = func() (dynamic.Interface, error) { return dyn(running("3.1.0", "rc7", digest)...), nil }
	topology := registrypivot.Topology{Declared: true, Followers: 1, Secret: "kc"}
	if p.topology != nil {
		topology = *p.topology
	}
	home := fake.NewSimpleClientset()
	if topology.Followers > 0 {
		home = fake.NewSimpleClientset(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "kc"}, Data: map[string][]byte{"region-b.yaml": []byte("b")}})
	}
	regionsOf := func(f coreFactory) registrypivot.RegionsFunc {
		return func(ctx context.Context) ([]registrypivot.Region, []string) {
			return registrypivot.Regions(ctx, registrypivot.Region{Name: "primary", Client: home, NS: "ns"}, topology, f)
		}
	}
	err := Run(ctx, p.status, regionsOf,
		func(string) (kubernetes.Interface, error) { return fake.NewSimpleClientset(p.core...), p.noAccess },
		func(string) (dynamic.Interface, error) { return dyn(p.follower...), nil })
	return sleeps, err
}

func same(more ...runtime.Object) []runtime.Object {
	return append(running("3.1.0", "rc7", digest), more...)
}

// Every reason that stops the start is named, after the region had its time.
func TestRunRefuses(t *testing.T) {
	healthy := helmRelease("flux-system", "bp-a", "True")
	many := same()
	for i := range 7 {
		many = append(many, helmRelease("flux-system", fmt.Sprintf("bp-%d", i), "False"))
	}
	for _, tc := range []struct {
		name string
		p    pair
		want string
	}{
		{"no access to the region", pair{noAccess: errors.New("bad kubeconfig")}, "region region-b: its kubeconfig in ns/kc gives no client: bad kubeconfig"},
		{"a region without a kubeconfig", pair{topology: &registrypivot.Topology{Declared: true, Followers: 2, Secret: "kc"}, follower: same(healthy)}, "followers: 2 declared, the kubeconfig Secret ns/kc names 1"},
		{"an unknown number of regions", pair{topology: &registrypivot.Topology{Secret: "kc"}}, "region count:"},
		{"no catalog", pair{}, "region region-b: its release catalog cannot be read: "},
		{"no release record", pair{follower: running("3.1.0", "rc7", digest)[1:]}, "region region-b: its release record cannot be read: "},
		{"nothing pulled yet", pair{follower: running("3.1.0", "rc7", "")}, "it does not say what it runs yet: "},
		{"another version", pair{follower: running("3.0.9", "rc7", digest)}, "runs release 3.0.9 (candidate rc7, pulled " + digest + "), the primary region runs release 3.1.0"},
		{"another candidate", pair{follower: running("3.1.0", "rc6", digest)}, "(candidate rc6, "},
		{"the same tag with another digest", pair{follower: running("3.1.0", "rc7", "rc7@sha256:bb")}, "pulled rc7@sha256:bb), the primary"},
		{"no Helm release", pair{follower: same()}, "it has no Helm release at all"},
		{"a failed Helm release", pair{follower: same(healthy, helmRelease("x", "bp-b", "False"))}, "not settled: HelmRelease x/bp-b is not Ready: install failed"},
		{"seven failed ones", pair{follower: many}, "bp-4 is not Ready: install failed and 2 more"},
		{"a workload that rolls", pair{follower: same(healthy), core: []runtime.Object{deployment("x", "api", 1)}}, "Deployment x/api has 1 of 2 ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sleeps, err := tc.p.check(t, context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "a further region of this Sovereign is not ready for the cutover, nothing was changed: ") {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if StepOf(err) != StepSecondRegion {
				t.Errorf("failedStep %q", StepOf(err))
			}
			if want := int(Timeout / registrypivot.PollInterval); sleeps != want {
				t.Errorf("waited %d times, want %d", sleeps, want)
			}
		})
	}
}

func TestRunStarts(t *testing.T) {
	suspended := helmRelease("flux-system", "bp-s", "False")
	suspended.Object["spec"] = map[string]any{"suspend": true}
	ready := pair{
		follower: same(helmRelease("flux-system", "bp-a", "True"), helmRelease("acme", "shop", "False"), helmRelease("flux-system", cutoverChart, "False"), suspended),
		core: []runtime.Object{deployment("x", "api", 2), deployment("acme", "shop", 0),
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme", Labels: map[string]string{organizationMark: "acme"}}}},
	}
	unready := pair{noAccess: errors.New("gone")}
	flipped, back := unready, unready
	flipped.status = map[string]string{"step.upstream-flip.result": "success"}
	back.status = map[string]string{"wayBack": "requested"}
	for name, p := range map[string]pair{
		"both regions ready": ready, "a declared single region": {topology: &registrypivot.Topology{Declared: true, Secret: "kc"}},
		"a flip that is committed": flipped, "a way back": back,
	} {
		if sleeps, err := p.check(t, context.Background()); err != nil || sleeps != 0 {
			t.Errorf("%s: waited %d times, got %v", name, sleeps, err)
		}
	}
}

// An engine that has to stop is no fault of the region.
func TestRunYieldsWhenTheEngineStops(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	stop()
	_, err := pair{}.check(t, ctx)
	if !errors.Is(err, context.Canceled) || StepOf(err) == StepSecondRegion {
		t.Errorf("got %v", err)
	}
}

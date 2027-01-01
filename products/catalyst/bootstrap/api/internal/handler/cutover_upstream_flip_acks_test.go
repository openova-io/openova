// SOV-250: in the cutover absence is never an answer. The upstream-flip step
// commits SOVEREIGN_CONSUME=local, after which every node's registry-pivot pod
// writes the node registry file that lists only the local registry and acks
// "local-only". These tests prove the node-ack waits pass ONLY on positive
// evidence in every region — the status ConfigMap exists, its key is present
// and every node the region's DaemonSet schedules acked — and that a missing
// ConfigMap, key, DaemonSet, ack or kubeconfig and a refused read are waited
// for, then fail naming the region and what was missing. The clock is
// injected: no test waits on real time.
package handler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/registrypivot"
)

// ackWaitSleeps is the number of polls a wait makes before its deadline with
// the 1m timeout the tests set and the 5s poll interval: a wait that fails
// after exactly this many sleeps waited for the evidence, it did not infer it.
const ackWaitSleeps = 12

// ackClock replaces the clock of the node-ack waits with a fake one: a sleep
// advances it by the poll interval, and onSleep (if set) runs on the n-th
// sleep so a test can make evidence arrive late. It returns the number of
// sleeps so far.
func ackClock(t *testing.T, onSleep func(n int)) func() int {
	t.Helper()
	t.Setenv(envCutoverDaemonSetWait, "1m")
	pivotClockFaked = true
	t.Cleanup(func() { pivotClockFaked = false })
	var mu sync.Mutex
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	sleeps := 0
	savedNow, savedSleep := registrypivot.Now, registrypivot.Sleep
	t.Cleanup(func() { registrypivot.Now, registrypivot.Sleep = savedNow, savedSleep })
	registrypivot.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	registrypivot.Sleep = func(ctx context.Context, d time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		mu.Lock()
		now = now.Add(d)
		sleeps++
		n := sleeps
		mu.Unlock()
		if onSleep != nil {
			onSleep(n)
		}
		return nil
	}
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return sleeps
	}
}

// statusCM is a status ConfigMap with registriesYamlActive=v2 and the given
// per-node acks.
func statusCM(name string, acks map[string]string) *corev1.ConfigMap {
	data := map[string]string{"cutoverComplete": "false", "registriesYamlActive": "v2"}
	for node, v := range acks {
		data["node."+node+".registriesYaml"] = v
	}
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cutoverTestNS}, Data: data}
}

// localOnlyStatusCM is the primary status ConfigMap with the given acks.
func localOnlyStatusCM(acks map[string]string) *corev1.ConfigMap {
	return statusCM(cutoverStatusConfigMapName(), acks)
}

// pivotDS is the registry-pivot DaemonSet scheduling the given number of nodes.
func pivotDS(desired int32) *appsv1.DaemonSet {
	ds := makeReadyDaemonSet(registrypivot.DaemonSetName)
	ds.Status.DesiredNumberScheduled = desired
	ds.Status.NumberReady = desired
	return ds
}

var allLocalOnly = map[string]string{"cp-1": "local-only", "worker-1": "local-only", "worker-2": "local-only"}

// ackHandler is a Handler on a Sovereign that declares the given regions
// (comma-separated, as CATALYST_CONFIGURED_REGIONS carries them).
func ackHandler(t *testing.T, regions string) *Handler {
	t.Helper()
	t.Setenv("CATALYST_CONFIGURED_REGIONS", regions)
	t.Setenv(envCutoverAckTolerance, "")
	return NewWithPDM(silentLogger(), &fakePDM{})
}

// flipWait is the wait of upstream-flip as runCutover calls it.
func flipWait(ctx context.Context, h *Handler, deps *cutoverDeps) error {
	return waitForLocalOnlyNodeAcks(ctx, pivotRegions(deps, h.resolveCutoverDeployment, h.coreFactory))
}

func refuse(client *fakek8s.Clientset, resource string) {
	client.PrependReactor("*", resource, func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource(resource), "x", errors.New("denied"))
	})
}

const oneRegion = "hw-me-east-215-a-rtz-prod"

// Every missing or unreadable piece of evidence of the primary is waited for
// until the deadline, then fails naming it — in the wait of step 04 (v2 or
// local-only accepted) and in the wait of upstream-flip (local-only only).
func TestNodeAckWait_WaitsOnAbsenceAndFailsNamingTheRegion(t *testing.T) {
	ns, st, ds := cutoverTestNS, cutoverStatusConfigMapName(), registrypivot.DaemonSetName
	noKey := localOnlyStatusCM(allLocalOnly)
	delete(noKey.Data, "registriesYamlActive")
	cases := []struct {
		name    string
		objs    []k8sruntime.Object
		refuse  string
		want    string
		regions string
	}{
		{name: "status ConfigMap missing", objs: []k8sruntime.Object{pivotDS(3)},
			want: "region primary: the status ConfigMap " + ns + "/" + st + " does not exist"},
		{name: "status key missing", objs: []k8sruntime.Object{pivotDS(3), noKey},
			want: "region primary: the status ConfigMap " + ns + "/" + st + " has no registriesYamlActive"},
		{name: "status read refused", objs: []k8sruntime.Object{pivotDS(3), localOnlyStatusCM(allLocalOnly)}, refuse: "configmaps",
			want: "region primary: the status ConfigMap " + ns + "/" + st + " cannot be read: "},
		{name: "DaemonSet missing", objs: []k8sruntime.Object{localOnlyStatusCM(allLocalOnly)},
			want: "region primary: the DaemonSet " + ns + "/" + ds + " does not exist"},
		{name: "DaemonSet read refused", objs: []k8sruntime.Object{pivotDS(3), localOnlyStatusCM(allLocalOnly)}, refuse: "daemonsets",
			want: "region primary: the DaemonSet " + ns + "/" + ds + " cannot be read: "},
		{name: "DaemonSet schedules no node", objs: []k8sruntime.Object{pivotDS(0), localOnlyStatusCM(allLocalOnly)},
			want: "region primary: the DaemonSet " + ns + "/" + ds + " schedules no node yet"},
		{name: "a node with another ack", objs: []k8sruntime.Object{pivotDS(3), localOnlyStatusCM(map[string]string{"cp-1": "local-only", "worker-1": "local-only", "worker-2": "v1"})},
			want: "2 of 3 nodes acked "},
		{name: "nodes cannot be listed", objs: []k8sruntime.Object{pivotDS(3), localOnlyStatusCM(allLocalOnly)}, refuse: "nodes",
			want: "region primary: the nodes cannot be listed: "},
		{name: "a node that never acked", objs: []k8sruntime.Object{pivotDS(3), localOnlyStatusCM(map[string]string{"cp-1": "local-only", "worker-1": "local-only"})},
			want: "(nodes that never answered: worker-2)"},
		{name: "fewer acks than nodes", objs: []k8sruntime.Object{pivotDS(4), localOnlyStatusCM(allLocalOnly)},
			want: "3 of 4 nodes acked "},
		{name: "region count unknown", objs: []k8sruntime.Object{pivotDS(3), localOnlyStatusCM(allLocalOnly)}, regions: " ",
			want: "region count: neither the deployment record nor CATALYST_CONFIGURED_REGIONS declares how many regions this Sovereign has"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			regions := oneRegion
			if tc.regions != "" {
				regions = tc.regions
			}
			h := ackHandler(t, regions)
			client := pivotCluster(tc.objs...)
			if tc.refuse != "" {
				refuse(client, tc.refuse)
			}
			deps := &cutoverDeps{core: client, ns: cutoverTestNS}
			sleeps := ackClock(t, nil)
			err := flipWait(context.Background(), h, deps)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "not known after 1m0s") {
				t.Fatalf("upstream-flip wait: want a failure naming %q after the deadline, got %v", tc.want, err)
			}
			if got := sleeps(); got != ackWaitSleeps {
				t.Errorf("upstream-flip wait: %d sleeps, want %d: the missing evidence must be waited for until the deadline", got, ackWaitSleeps)
			}
			sleeps = ackClock(t, nil)
			err = waitForRegistryPivotNodeAcks(context.Background(), pivotRegions(deps, h.resolveCutoverDeployment, h.coreFactory))
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "not known after 1m0s") {
				t.Fatalf("registry-pivot wait: want a failure naming %q after the deadline, got %v", tc.want, err)
			}
			if got := sleeps(); got != ackWaitSleeps {
				t.Errorf("registry-pivot wait: %d sleeps, want %d", got, ackWaitSleeps)
			}
		})
	}
}

// A node that acked a value the wait does not accept is named.
func TestNodeAckWait_NamesTheNodeThatIsStillV2(t *testing.T) {
	h := ackHandler(t, oneRegion)
	client := pivotCluster(pivotDS(3), localOnlyStatusCM(map[string]string{"cp-1": "local-only", "worker-1": "local-only", "worker-2": "v2"}))
	ackClock(t, nil)
	err := flipWait(context.Background(), h, &cutoverDeps{core: client, ns: cutoverTestNS})
	want := "2 of 3 nodes acked local-only in " + cutoverTestNS + "/" + cutoverStatusConfigMapName() + " (nodes with another ack: worker-2)"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("worker-2 still at v2: want %q, got %v", want, err)
	}
	// Step 04 accepts v2: the same acks pass its wait.
	if err := waitForRegistryPivotNodeAcks(context.Background(), pivotRegions(&cutoverDeps{core: client, ns: cutoverTestNS}, h.resolveCutoverDeployment, h.coreFactory)); err != nil {
		t.Fatalf("registry-pivot wait with v2 and local-only acks: want nil, got %v", err)
	}
}

func TestNodeAckWait_PassesWhenEveryNodeIsLocalOnly(t *testing.T) {
	h := ackHandler(t, oneRegion)
	client := pivotCluster(pivotDS(3), localOnlyStatusCM(allLocalOnly))
	sleeps := ackClock(t, nil)
	if err := flipWait(context.Background(), h, &cutoverDeps{core: client, ns: cutoverTestNS}); err != nil {
		t.Fatalf("every node local-only: want nil, got %v", err)
	}
	if got := sleeps(); got != 0 {
		t.Errorf("%d sleeps, want 0: the evidence was there on the first read", got)
	}
}

// Evidence that arrives during the wait is taken: the wait retries, it does
// not decide on the first read.
func TestNodeAckWait_PassesOnceTheEvidenceArrives(t *testing.T) {
	h := ackHandler(t, oneRegion)
	client := pivotCluster(pivotNodes(3)...)
	ctx := context.Background()
	sleeps := ackClock(t, func(n int) {
		var err error
		switch n {
		case 2:
			_, err = client.CoreV1().ConfigMaps(cutoverTestNS).Create(ctx, localOnlyStatusCM(map[string]string{"cp-1": "local-only"}), metav1.CreateOptions{})
		case 4:
			_, err = client.AppsV1().DaemonSets(cutoverTestNS).Create(ctx, pivotDS(3), metav1.CreateOptions{})
		case 6:
			_, err = client.CoreV1().ConfigMaps(cutoverTestNS).Update(ctx, localOnlyStatusCM(allLocalOnly), metav1.UpdateOptions{})
		}
		if err != nil {
			t.Errorf("sleep %d: %v", n, err)
		}
	})
	if err := flipWait(ctx, h, &cutoverDeps{core: client, ns: cutoverTestNS}); err != nil {
		t.Fatalf("status, DaemonSet and acks arrive during the wait: want nil, got %v", err)
	}
	if got := sleeps(); got != 6 {
		t.Errorf("%d sleeps, want 6: the wait passes on the first read after the last ack", got)
	}
}

// A status that says the nodes were never told to pivot is a known wrong
// state: both waits fail at once, naming the region.
func TestNodeAckWait_FailsAtOnceOnAKnownWrongState(t *testing.T) {
	h := ackHandler(t, oneRegion)
	cm := localOnlyStatusCM(allLocalOnly)
	cm.Data["registriesYamlActive"] = "v1"
	deps := &cutoverDeps{core: pivotCluster(pivotDS(3), cm), ns: cutoverTestNS}
	want := `region primary: the status ConfigMap ` + cutoverTestNS + "/" + cutoverStatusConfigMapName() + ` says registriesYamlActive="v1" (want v2)`
	sleeps := ackClock(t, nil)
	if err := flipWait(context.Background(), h, deps); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("upstream-flip wait: want %q, got %v", want, err)
	}
	if err := waitForRegistryPivotNodeAcks(context.Background(), pivotRegions(deps, h.resolveCutoverDeployment, h.coreFactory)); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("registry-pivot wait: want %q, got %v", want, err)
	}
	if got := sleeps(); got != 0 {
		t.Errorf("%d sleeps, want 0: a known wrong state is not waited for", got)
	}
}

// The existing laggard tolerance (#4674) still lets that many nodes through.
func TestNodeAckWait_AckToleranceLetsOneLaggardThrough(t *testing.T) {
	h := ackHandler(t, oneRegion)
	client := pivotCluster(pivotDS(3), localOnlyStatusCM(map[string]string{"cp-1": "local-only", "worker-1": "local-only", "worker-2": "v2"}))
	ackClock(t, nil)
	t.Setenv(envCutoverAckTolerance, "1")
	if err := flipWait(context.Background(), h, &cutoverDeps{core: client, ns: cutoverTestNS}); err != nil {
		t.Fatalf("tolerance 1 with one v2 node: want nil, got %v", err)
	}
}

// When the cutover's context ends the wait stops and says what was missing.
func TestNodeAckWait_StopsWhenTheContextEnds(t *testing.T) {
	h := ackHandler(t, oneRegion)
	ackClock(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := flipWait(ctx, h, &cutoverDeps{core: pivotCluster(), ns: cutoverTestNS})
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "while region primary: the status ConfigMap") {
		t.Fatalf("cancelled context: want context.Canceled naming the missing status, got %v", err)
	}
	// The production sleep stops on the context and returns at the end of
	// its interval (zero here, so no test waits on real time).
	if err := productionAckSleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("production sleep on an ended context: want context.Canceled, got %v", err)
	}
	if err := productionAckSleep(context.Background(), 0); err != nil {
		t.Errorf("production sleep of 0: want nil, got %v", err)
	}
}

// productionAckSleep is the sleep of the node-ack waits before any test
// replaced it.
var productionAckSleep = registrypivot.Sleep

// follower makes region-b a follower of h: the kubeconfig Secret names it, and
// its client is a fake holding the given objects (the copy of the
// registry-pivot DaemonSet step 03 applied and its status ConfigMap).
func follower(h *Handler, objs ...k8sruntime.Object) *corev1.Secret {
	cs := pivotCluster(objs...)
	h.coreFactory = func(kubeconfig string) (kubernetes.Interface, error) {
		if kubeconfig != "region-b kubeconfig" {
			return nil, errors.New("not a kubeconfig")
		}
		return cs, nil
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: cutoverSecondaryKubeconfigsSecretName(), Namespace: cutoverTestNS},
		Data:       map[string][]byte{"region-b.yaml": []byte("region-b kubeconfig")},
	}
}

const twoRegions = "hw-me-east-215-a-rtz-prod,hw-me-east-215-b-rtz-prod"

// Every region is read: a follower whose kubeconfig, status, DaemonSet or
// acks are missing is waited for, then fails naming the region.
func TestNodeAckWait_ReadsEveryFollowerRegion(t *testing.T) {
	ns, fst, ds, sec := cutoverTestNS, registrypivot.FollowerStatusName, registrypivot.DaemonSetName, cutoverSecondaryKubeconfigsSecretName()
	noKey := statusCM(fst, allLocalOnly)
	delete(noKey.Data, "registriesYamlActive")
	cases := []struct {
		name   string
		secret func(h *Handler) []k8sruntime.Object
		want   string
	}{
		{name: "kubeconfig Secret missing", secret: func(*Handler) []k8sruntime.Object { return nil },
			want: "followers: 1 declared, the kubeconfig Secret " + ns + "/" + sec + " cannot be read: "},
		{name: "kubeconfig Secret names no follower", secret: func(*Handler) []k8sruntime.Object {
			return []k8sruntime.Object{&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: sec, Namespace: ns}, Data: map[string][]byte{"notes.txt": []byte("x")}}}
		}, want: "followers: 1 declared, the kubeconfig Secret " + ns + "/" + sec + " names 0"},
		{name: "a kubeconfig gives no client", secret: func(h *Handler) []k8sruntime.Object {
			s := follower(h, pivotDS(3), statusCM(fst, allLocalOnly))
			s.Data["region-b.yaml"] = []byte("garbage")
			return []k8sruntime.Object{s}
		}, want: "region region-b: its kubeconfig in " + ns + "/" + sec + " gives no client: not a kubeconfig"},
		{name: "follower status missing", secret: func(h *Handler) []k8sruntime.Object {
			return []k8sruntime.Object{follower(h, pivotDS(3))}
		}, want: "region region-b: the status ConfigMap " + ns + "/" + fst + " does not exist"},
		{name: "follower status key missing", secret: func(h *Handler) []k8sruntime.Object {
			return []k8sruntime.Object{follower(h, pivotDS(3), noKey)}
		}, want: "region region-b: the status ConfigMap " + ns + "/" + fst + " has no registriesYamlActive"},
		{name: "follower DaemonSet missing", secret: func(h *Handler) []k8sruntime.Object {
			return []k8sruntime.Object{follower(h, statusCM(fst, allLocalOnly))}
		}, want: "region region-b: the DaemonSet " + ns + "/" + ds + " does not exist"},
		{name: "follower node still v2", secret: func(h *Handler) []k8sruntime.Object {
			return []k8sruntime.Object{follower(h, pivotDS(3), statusCM(fst, map[string]string{"cp-1": "local-only", "worker-1": "v2", "worker-2": "local-only"}))}
		}, want: "region region-b: 2 of 3 nodes acked local-only in " + ns + "/" + fst + " (nodes with another ack: worker-1)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := ackHandler(t, twoRegions)
			objs := append([]k8sruntime.Object{pivotDS(3), localOnlyStatusCM(allLocalOnly)}, tc.secret(h)...)
			sleeps := ackClock(t, nil)
			err := flipWait(context.Background(), h, &cutoverDeps{core: pivotCluster(objs...), ns: cutoverTestNS})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "not known after 1m0s") {
				t.Fatalf("want a failure naming %q after the deadline, got %v", tc.want, err)
			}
			if got := sleeps(); got != ackWaitSleeps {
				t.Errorf("%d sleeps, want %d", got, ackWaitSleeps)
			}
		})
	}
	t.Run("every node of both regions local-only", func(t *testing.T) {
		h := ackHandler(t, twoRegions)
		sec := follower(h, pivotDS(3), statusCM(fst, allLocalOnly))
		ackClock(t, nil)
		if err := flipWait(context.Background(), h, &cutoverDeps{core: pivotCluster(pivotDS(3), localOnlyStatusCM(allLocalOnly), sec), ns: cutoverTestNS}); err != nil {
			t.Fatalf("want nil, got %v", err)
		}
	})
}

// The end gate of the cutover asks every node of every region for the final
// state: a follower whose status is missing is waited for, then fails; one that
// says v1 fails at once; a node still at v2 fails, also where the steps before
// tolerate a laggard; every node at local-only passes.
func TestRunCutover_EndGateReadsEveryRegion(t *testing.T) {
	ns, fst := cutoverTestNS, registrypivot.FollowerStatusName
	noKey := statusCM(fst, nil)
	delete(noKey.Data, "registriesYamlActive")
	v1 := statusCM(fst, nil)
	v1.Data["registriesYamlActive"] = "v1"
	cases := []struct {
		name     string
		follower []k8sruntime.Object
		want     string
		sleeps   int
	}{
		{name: "follower status missing", follower: []k8sruntime.Object{pivotDS(3)}, want: "region region-b: the status ConfigMap " + ns + "/" + fst + " does not exist", sleeps: ackWaitSleeps},
		{name: "follower status key missing", follower: []k8sruntime.Object{noKey}, want: "region region-b: the status ConfigMap " + ns + "/" + fst + " has no registriesYamlActive", sleeps: ackWaitSleeps},
		{name: "follower says v1", follower: []k8sruntime.Object{v1}, want: `region region-b: the status ConfigMap ` + ns + "/" + fst + ` says registriesYamlActive="v1"`},
		{name: "follower node still at v2", follower: []k8sruntime.Object{pivotDS(3), statusCM(fst, oneNodeStillV2)}, want: "region region-b: 2 of 3 nodes acked local-only in " + ns + "/" + fst + " (nodes with another ack: worker-1)", sleeps: ackWaitSleeps},
		{name: "every node local-only", follower: []k8sruntime.Object{pivotDS(3), statusCM(fst, allLocalOnly)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := ackHandler(t, twoRegions)
			t.Setenv(envCutoverAckTolerance, "1")
			sec := follower(h, tc.follower...)
			sleeps := ackClock(t, nil)
			err := registryPivotProven(context.Background(), pivotRegions(&cutoverDeps{core: pivotCluster(pivotDS(3), localOnlyStatusCM(allLocalOnly), sec), ns: cutoverTestNS}, h.resolveCutoverDeployment, h.coreFactory))
			if tc.want == "" {
				if err != nil {
					t.Fatalf("want nil, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
			if got := sleeps(); got != tc.sleeps {
				t.Errorf("%d sleeps, want %d", got, tc.sleeps)
			}
		})
	}
}

// runPivotChain runs harbor-prewarm, registry-pivot and, when flip is set,
// upstream-flip end to end against the fake with the given per-node acks of
// the primary and returns its final status ConfigMap. Follower objects, when
// given, make region B (recordWaitKey) a follower that holds them: its
// kubeconfig is on disk and the two-region record is stored, so the cutover's
// pre-step materializes the kubeconfig Secret at once, and the follower's
// client is a fake built only from that delivered kubeconfig. pivotDone: an
// earlier run recorded registry-pivot as done, so this one only proves it.
func runPivotChain(t *testing.T, flip, pivotDone bool, acks map[string]string, followerObjs ...k8sruntime.Object) map[string]string {
	t.Helper()
	// A usable document pointing at a local port nothing listens on, so no
	// code path of the run can reach a real address.
	kc := strings.ReplaceAll(completeKubeconfigSameCluster, "https://212.72.24.6:6443", "https://127.0.0.1:1")
	if len(followerObjs) > 0 {
		dir := t.TempDir()
		t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", dir)
		t.Setenv("SOVEREIGN_FQDN", recordWaitFQDN)
		t.Setenv("CATALYST_OTECH_FQDN", recordWaitFQDN)
		t.Setenv("CATALYST_CONFIGURED_REGIONS", twoRegions)
		// The record is stored before the run: the pre-step never waits, and
		// a fixture that broke would fail after one second, not hang.
		t.Setenv("CATALYST_HANDOVER_EXPORT_BUDGET_SECONDS", "1")
		if err := os.WriteFile(filepath.Join(dir, recordWaitDepID+"-"+recordWaitKey+".yaml"), []byte(kc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(envCutoverAckTolerance, "")
	ackClock(t, nil)
	status := localOnlyStatusCM(acks)
	delete(status.Data, "registriesYamlActive")
	if pivotDone {
		status.Data["step.registry-pivot.result"] = "success"
	}
	objs := []k8sruntime.Object{
		makeCutoverStepCM("cutover-step-03-harbor-prewarm", cutoverStepHarborPrewarm, 1, cutoverModeJob, minimalPodSpecYAML, ""),
		makeCutoverStepCM("cutover-step-04-registry-pivot", cutoverStepRegistryPivot, 2, cutoverModeDaemonSetWait, "", registrypivot.DaemonSetName),
		makeReadyDaemonSet(registrypivot.DaemonSetName),
		status,
	}
	wantSteps := 2
	if flip {
		objs = append(objs, makeCutoverStepCM("cutover-step-05-upstream-flip", cutoverStepUpstreamFlip, 3, cutoverModeJob, minimalPodSpecYAML, ""))
		wantSteps = 3
	}
	h, client := fakeHandlerWithCutover(t, objs...)
	if len(followerObjs) > 0 {
		h.deployments.Store(recordWaitDepID, &Deployment{
			ID:      recordWaitDepID,
			Request: provisioner.Request{SovereignFQDN: recordWaitFQDN, Regions: recordWaitRegions()},
		})
		cs := pivotCluster(followerObjs...)
		h.coreFactory = func(kubeconfig string) (kubernetes.Interface, error) {
			if kubeconfig != kc {
				return nil, errors.New("not the delivered region B kubeconfig")
			}
			return cs, nil
		}
		settledRegions(t, h)
	}
	installJobReactor(t, client, batchv1.JobComplete)

	// The engine runs synchronously: the test never waits on the wall clock.
	deps := &cutoverDeps{core: client, ns: cutoverTestNS}
	steps, err := listCutoverSteps(context.Background(), deps)
	if err != nil || len(steps) != wantSteps {
		t.Fatalf("listCutoverSteps: %d steps, err %v; want %d", len(steps), err, wantSteps)
	}
	h.runCutover(context.Background(), deps, steps, false)
	cm, err := client.CoreV1().ConfigMaps(cutoverTestNS).Get(context.Background(), cutoverStatusConfigMapName(), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get status ConfigMap: %v", err)
	}
	return cm.Data
}

func TestCutover_UpstreamFlipCompletesWhenEveryNodeIsLocalOnly(t *testing.T) {
	got := runPivotChain(t, true, false, allLocalOnly)
	if got["step.registry-pivot.result"] != "success" {
		t.Errorf("step.registry-pivot.result = %q, want success (step 04 accepts local-only)", got["step.registry-pivot.result"])
	}
	if got["step.upstream-flip.result"] != "success" {
		t.Errorf("step.upstream-flip.result = %q, want success; lastError=%q", got["step.upstream-flip.result"], got["lastError"])
	}
	if got["cutoverComplete"] != "true" {
		t.Errorf("cutoverComplete = %q, want true; lastError=%q", got["cutoverComplete"], got["lastError"])
	}
}

func TestCutover_UpstreamFlipFailsWhileANodeListsOutsideRegistries(t *testing.T) {
	got := runPivotChain(t, true, false, map[string]string{"cp-1": "local-only", "worker-1": "v2", "worker-2": "local-only"})
	if got["step.registry-pivot.result"] != "success" {
		t.Errorf("step.registry-pivot.result = %q, want success (v2 is enough for step 04)", got["step.registry-pivot.result"])
	}
	if got["failedStep"] != cutoverStepUpstreamFlip {
		t.Errorf("failedStep = %q, want %q", got["failedStep"], cutoverStepUpstreamFlip)
	}
	if !strings.Contains(got["lastError"], "not proven local-only in every region") || !strings.Contains(got["lastError"], "(nodes with another ack: worker-1)") {
		t.Errorf("lastError = %q, want it to name the node that is not local-only", got["lastError"])
	}
	if got["cutoverComplete"] == "true" {
		t.Error("cutoverComplete = true, want false: a node still lists outside registries")
	}
}

// The engine itself reads the follower region: in the waits of registry-pivot
// and upstream-flip and in the end gate, a follower that is not proven fails the cutover naming
// region B; a follower proven local-only completes it.
func TestCutover_PivotChainReadsTheFollowerRegion(t *testing.T) {
	ns, fst, rb := cutoverTestNS, registrypivot.FollowerStatusName, "region "+recordWaitKey+": "
	cases := []struct {
		name     string
		flip     bool
		done     bool
		follower []k8sruntime.Object
		failed   string
		want     string
	}{
		{name: "follower node still v2 at upstream-flip", flip: true,
			follower: []k8sruntime.Object{pivotDS(3), statusCM(fst, map[string]string{"cp-1": "local-only", "worker-1": "v2", "worker-2": "local-only"})},
			failed:   cutoverStepUpstreamFlip, want: rb + "2 of 3 nodes acked local-only in " + ns + "/" + fst + " (nodes with another ack: worker-1)"},
		{name: "follower status missing at registry-pivot", flip: true, follower: []k8sruntime.Object{pivotDS(3)},
			failed: cutoverStepRegistryPivot, want: "not all nodes of every region acked v2 or local-only in 1m0s: not known after 1m0s: " + rb + "the status ConfigMap " + ns + "/" + fst + " does not exist"},
		{name: "follower status missing, registry-pivot recorded as done", done: true, follower: []k8sruntime.Object{pivotDS(3)},
			failed: cutoverStepRegistryPivot, want: "not all nodes of every region acked v2 or local-only in 1m0s: not known after 1m0s: " + rb + "the status ConfigMap " + ns + "/" + fst + " does not exist"},
		{name: "every node of both regions local-only", flip: true, follower: []k8sruntime.Object{pivotDS(3), statusCM(fst, allLocalOnly)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runPivotChain(t, tc.flip, tc.done, allLocalOnly, tc.follower...)
			if tc.want == "" {
				if got["cutoverComplete"] != "true" {
					t.Fatalf("cutoverComplete = %q, want true; lastError=%q", got["cutoverComplete"], got["lastError"])
				}
				return
			}
			if got["failedStep"] != tc.failed || !strings.Contains(got["lastError"], tc.want) {
				t.Errorf("failedStep = %q, lastError = %q; want %q naming %q", got["failedStep"], got["lastError"], tc.failed, tc.want)
			}
			if got["cutoverComplete"] == "true" {
				t.Error("cutoverComplete = true, want false: region B is not proven")
			}
		})
	}
}

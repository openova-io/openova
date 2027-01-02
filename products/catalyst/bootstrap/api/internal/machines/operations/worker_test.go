package operations

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/jointoken"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

const (
	workerK3s     = "v1.35.10+k3s1"
	workerAddress = "192.0.2.20"
	workerMachine = "0123456789abcdef0123456789abcdef"
	workerSet     = "kube-system/node-agent"
)

// grants is the store the real maker of join secrets writes to.
type grants struct {
	made  int
	alive map[int64]string // the living versions
	paths []string
}

func (g *grants) Current(context.Context, string) (int64, bool, error) {
	return int64(g.made), g.alive[int64(g.made)] != "", nil
}

func (g *grants) Write(_ context.Context, path string, cas int64, data map[string]string) error {
	if cas != int64(g.made) {
		return errors.New("another version is there")
	}
	g.made++
	g.paths = append(g.paths, path)
	g.alive[int64(g.made)] = data["token"]
	return nil
}

func (g *grants) Destroy(_ context.Context, _ string, version int64) error {
	delete(g.alive, version)
	return nil
}

// clusterCA is a certificate of a cluster.
func clusterCA() ([]byte, error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, public, private)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), err
}

type workerWorld struct {
	*world
	r *WorkerReconciler
	g *grants
	m *jointoken.Workers // nil: the maker does not work
}

func workerObject(name string) *unstructured.Unstructured {
	u := object(v1alpha1.MachineWorkerKind, ns, name, map[string]interface{}{"spec": map[string]interface{}{
		"machineRef": map[string]interface{}{"namespace": ns, "name": "given-1"}}})
	u.SetCreationTimestamp(metav1.NewTime(t0))
	return u
}

func givenMachine(change func(status map[string]interface{})) *unstructured.Unstructured {
	status := map[string]interface{}{"phase": v1alpha1.PhaseActive, "primaryAddress": workerAddress,
		"os":       map[string]interface{}{"family": "ubuntu", "version": "24.04"},
		"hostKeys": []interface{}{map[string]interface{}{"type": "ssh-ed25519", "sha256": "key-a", "pinnedAt": t0.UTC().Format(time.RFC3339)}}}
	if change != nil {
		change(status)
	}
	return object(v1alpha1.MachineKind, ns, "given-1", map[string]interface{}{
		"spec":   map[string]interface{}{"sourceRef": map[string]interface{}{"name": "given"}, "externalId": "given-1", "class": v1alpha1.ClassHost},
		"status": status})
}

func variables(consume, registry string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "flux-system", Name: "sovereign-variables"}, Data: map[string]string{
		"SOVEREIGN_MODE": "sovereign", "SOVEREIGN_CONSUME": consume, "HANDOVER_AUTO": "true", "HANDOVER_HOLD_SECONDS": "600",
		"REGISTRY_HOST": registry, "REGISTRY_SCHEME": "https", "LOCAL_REGISTRY_HOST": "registry.alpha.example.org",
		"ORIGIN_REGISTRY_HOST": map[string]string{"origin": registry}[consume], "ORIGIN_REGISTRY_SCHEME": "https", "ORIGIN_REGISTRY_CA_B64": "",
		"ORIGIN_PROXY_ENDPOINTS_JSON": "{}", "REGISTRY_PULL_SECRET": "ghcr-pull", "REGISTRY_PATH_CHARTS": "openova-io",
		"REGISTRY_PATH_RELEASE": "openova-io/release", "REGISTRY_PATH_PROVIDER_PACKS": "openova-io/provider-packs", "REGISTRY_PATH_XPKG": "proxy-xpkg",
		"REGISTRY_PATH_TOFU_PROVIDERS": "openova-io/tofu-providers", "REGISTRY_PATH_NODE_ARTIFACTS": "node-artifacts",
		"REGISTRY_PATH_VULN_DB":        "proxy-vulndb/aquasecurity/trivy-db",
		"REGISTRY_PROXY_PROJECTS_JSON": `{"docker.io":"proxy-dockerhub","ghcr.io":"proxy-ghcr"}`,
		"RELEASE_PUBLIC_KEY_B64":       "LS0tLS1CRUdJTiBQVUJMSUMgS0VZLS0tLS0K", "RELEASE_CHANNEL": "stable", "RELEASE_VERSION": "", "RELEASE_AUTO": "false",
		"RELEASE_SYNC_SCHEDULE": "0 3 * * *", "ORIGIN_PARENT_FQDN": "parent.example.net", "ORIGIN_PARENT_API_URL": "https://console.parent.example.net/sovereign",
		"ORIGIN_PARENT_MODEL_URL": "https://models.parent.example.net", "ORIGIN_PARENT_MODEL_UPSTREAM": "true",
		"ORIGIN_PARENT_NOTIFY_URL": "https://notification.parent.example.net", "DNS_MODE": "delegated", "DNS_UPSTREAM_API_URL": "",
		"MAIL_MODE": "local", "MAIL_RELAY_HOST": "", "MAIL_RELAY_PORT": "587", "MAIL_FROM": "", "MAIL_RELAY_SECRET": "",
		"K3S_VERSION": workerK3s, "CLOUD_CREDENTIAL_MODE": "minted", "GITOPS_REPO_URL": "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack",
	}}
}

// clusterObjects are one control plane node with a part that runs on every node.
func clusterObjects() []client.Object {
	port := int32(6443)
	control := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1", UID: "uid-node-1", Labels: map[string]string{labelControlPlane: "true"}},
		Spec: corev1.NodeSpec{PodCIDR: "10.42.0.0/24", PodCIDRs: []string{"10.42.0.0/24"}},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}},
			NodeInfo: corev1.NodeSystemInfo{KubeletVersion: workerK3s}}}
	return []client.Object{control,
		ciliumConfig("enable-wireguard"), ciliumNode("node-1", runner.EncryptionWireGuard), ciliumNode("worker-a", runner.EncryptionWireGuard),
		&networkingv1.ServiceCIDR{ObjectMeta: metav1.ObjectMeta{Name: "kubernetes"}, Spec: networkingv1.ServiceCIDRSpec{CIDRs: []string{"10.43.0.0/16"}}},
		&discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "kubernetes"}, AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}}}, Ports: []discoveryv1.EndpointPort{{Port: &port}}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "node-agent", UID: "uid-node-agent"},
			Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}}}}}},
	}
}

func newWorkerWorld(t *testing.T, funcs *interceptor.Funcs, objects ...client.Object) *workerWorld {
	t.Helper()
	w := newWorld(t, funcs, append(clusterObjects(), objects...)...)
	g := &grants{alive: map[int64]string{}}
	m := &jointoken.Workers{Cluster: jointoken.Cluster{Client: w.c, CA: clusterCA, Now: func() time.Time { return w.now }}, Vault: g}
	return &workerWorld{world: w, g: g, m: m, r: &WorkerReconciler{RunReconciler: w.runs}}
}

func standardWorld(t *testing.T, funcs *interceptor.Funcs) *workerWorld {
	return newWorkerWorld(t, funcs, workerObject("worker-a"), givenMachine(nil), variables("local", "registry.alpha.example.org"))
}

// tokens are the living join tokens of the cluster.
func (w *workerWorld) tokens() []corev1.Secret {
	w.t.Helper()
	list := &corev1.SecretList{}
	if err := w.c.List(context.Background(), list, client.InNamespace("kube-system")); err != nil {
		w.t.Fatal(err)
	}
	return list.Items
}

// pass reconciles worker-a, lets the maker of join secrets answer, and gives
// worker-a back; nil when it is gone.
func (w *workerWorld) pass() *v1alpha1.MachineWorker {
	w.t.Helper()
	got := w.look()
	for w.m != nil && got != nil {
		if _, err := w.m.Reconcile(context.Background(), key("worker-a")); err != nil {
			w.t.Fatal(err)
		}
		if next := w.worker(); next.ResourceVersion == got.ResourceVersion {
			break
		}
		got = w.look()
	}
	return got
}

func (w *workerWorld) look() *v1alpha1.MachineWorker {
	w.t.Helper()
	for range 2 { // the first pass of a new object only sets the finalizer
		if _, err := w.r.Reconcile(context.Background(), key("worker-a")); err != nil {
			w.t.Fatal(err)
		}
		if got := w.worker(); got == nil || got.Status.Phase != "" {
			return got
		}
	}
	return w.worker()
}

func (w *workerWorld) worker() *v1alpha1.MachineWorker {
	w.t.Helper()
	u := newObject(v1alpha1.MachineWorkerKind)
	err := w.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "worker-a"}, u)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		w.t.Fatal(err)
	}
	m, err := v1alpha1.MachineWorkerFromUnstructured(u)
	if err != nil {
		w.t.Fatal(err)
	}
	return m
}

func (w *workerWorld) want(phase, reason string) *v1alpha1.MachineWorker {
	w.t.Helper()
	got := w.pass()
	if got == nil {
		w.t.Fatalf("the worker is gone, want %s %s", phase, reason)
	}
	c := meta.FindStatusCondition(got.Status.Conditions, ConditionWorkerReady)
	if got.Status.Phase != phase || c == nil || c.Reason != reason || (c.Status == metav1.ConditionTrue) != (phase == v1alpha1.WorkerReady) {
		w.t.Fatalf("the worker is %s with %+v, want %s %s", got.Status.Phase, c, phase, reason)
	}
	return got
}

// job is the running Job of the worker, with the task it was made for.
func (w *workerWorld) job(task string) batchv1.Job {
	w.t.Helper()
	s := w.worker().Status
	if s.Job == nil || s.Job.Task != task {
		w.t.Fatalf("the running Job is %+v, want the task %s", s.Job, task)
	}
	for _, j := range w.jobs() {
		if j.Name == s.Job.Name {
			return j
		}
	}
	w.t.Fatalf("there is no Job %s", s.Job.Name)
	return batchv1.Job{}
}

// answer ends the running Job of the task with a result document.
func (w *workerWorld) answer(task string, d runresult.Document) {
	w.t.Helper()
	w.job(task)
	w.end(fmt.Sprintf("worker-uid-worker-a-%d", w.worker().Status.Attempt), "given-1", "", map[string]string{task: encode(w.t, d)})
}

func done(worker *runresult.Worker) runresult.Document {
	return runresult.Document{Outcome: runresult.Succeeded, Completed: true, Worker: worker}
}

func fits() *runresult.Worker {
	return &runresult.Worker{System: "ubuntu 24.04", Architecture: "arm64", CPUs: 64, MemoryMiB: 257000, DiskMiB: 900000, MachineID: workerMachine}
}

// register makes the Node the agent of the machine registers.
func (w *workerWorld) register(machineID string) {
	w.t.Helper()
	w.create(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-a", UID: "uid-node-a", Labels: map[string]string{corev1.LabelArchStable: "arm64"}},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{MachineID: machineID, KubeletVersion: workerK3s},
			Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: workerAddress}},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}})
}

func (w *workerWorld) create(o client.Object) {
	w.t.Helper()
	if err := w.c.Create(context.Background(), o); err != nil {
		w.t.Fatal(err)
	}
}

func (w *workerWorld) node() *corev1.Node {
	w.t.Helper()
	n := &corev1.Node{}
	err := w.c.Get(context.Background(), types.NamespacedName{Name: "worker-a"}, n)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		w.t.Fatal(err)
	}
	return n
}

func (w *workerWorld) delete(o client.Object) {
	w.t.Helper()
	if err := w.c.Delete(context.Background(), o); err != nil {
		w.t.Fatal(err)
	}
}

func podOn(name, set string) *corev1.Pod {
	yes := true
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: name, UID: types.UID("uid-" + name)},
		Spec:   corev1.PodSpec{NodeName: "worker-a"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	if set != "" {
		p.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: set, UID: "uid-node-agent", Controller: &yes}}
	}
	return p
}

// joined brings worker-a to Ready.
func joined(t *testing.T, funcs *interceptor.Funcs) *workerWorld {
	t.Helper()
	w := standardWorld(t, funcs)
	w.want(v1alpha1.WorkerChecking, WorkerReasonRunning)
	w.answer(runner.TaskWorkerCheck, done(fits()))
	w.want(v1alpha1.WorkerJoining, WorkerReasonRunning)
	w.answer(runner.TaskWorkerJoin, done(fits()))
	w.register(workerMachine)
	w.create(podOn("node-agent-x", "node-agent"))
	w.want(v1alpha1.WorkerReady, WorkerReasonReady)
	return w
}

func TestWorkerJoinsAndIsReadyOnlyFromWhatWasRead(t *testing.T) {
	w := standardWorld(t, nil)
	w.want(v1alpha1.WorkerChecking, WorkerReasonRunning)
	w.want(v1alpha1.WorkerChecking, WorkerReasonRunning)
	if n := len(w.jobs()); n != 1 || w.g.made != 0 {
		t.Fatalf("%d Jobs and %d join secrets while the machine is checked, want 1 and 0", n, w.g.made)
	}
	args := strings.Join(w.job(runner.TaskWorkerCheck).Spec.Template.Spec.Containers[0].Args, "\n")
	for _, want := range []string{`"node":"worker-a"`, `"servers":["10.0.0.1:6443"]`, `"k3sVersion":"` + strings.ReplaceAll(workerK3s, "+", `+`) + `"`, `"registryHost":"registry.alpha.example.org"`, `"nodeArtifacts":"node-artifacts"`, `"encryption":"wireguard"`, `"uid":"uid-worker-a"`} {
		if !strings.Contains(args, want) {
			t.Errorf("the check has no %s in its arguments:\n%s", want, args)
		}
	}
	w.answer(runner.TaskWorkerCheck, done(fits()))
	got := w.want(v1alpha1.WorkerJoining, WorkerReasonRunning)
	if g := got.Status.Grant; g == nil || g.Version != 1 || !got.Status.JoinStarted {
		t.Fatalf("the join began with the grant %+v and joinStarted %v", g, got.Status.JoinStarted)
	}
	if want := []string{runner.WorkerSecret(runner.Ref{Namespace: ns, Name: "given-1"})}; !slices.Equal(w.g.paths, want) {
		t.Errorf("the join secret was stored at %v, want %v", w.g.paths, want)
	}
	if args := strings.Join(w.job(runner.TaskWorkerJoin).Spec.Template.Spec.Containers[0].Args, "\n"); !strings.Contains(args, `"secretVersion":1`) {
		t.Errorf("the join does not name the version of its secret:\n%s", args)
	}
	w.answer(runner.TaskWorkerJoin, done(fits()))
	w.want(v1alpha1.WorkerJoining, WorkerReasonNodeMissing)

	w.register("another machine")
	w.want(v1alpha1.WorkerJoining, WorkerReasonNodeOther)
	if n := w.node(); len(n.Spec.Taints) != 0 || len(w.g.alive) != 1 || len(w.tokens()) != 1 {
		t.Errorf("the Node of another machine was changed (%v), or the join secret was taken back for it (%d left)", n.Spec.Taints, len(w.g.alive))
	}
	w.delete(w.node())

	w.register(workerMachine)
	w.want(v1alpha1.WorkerJoining, WorkerReasonParts)
	if s := w.worker().Status; len(w.g.alive)+len(w.tokens()) != 0 || s.Grant != nil || s.JoinRequestedAt != nil {
		t.Error("the join secret lives on after the Node of the machine is there")
	}
	n := w.node()
	if want := (corev1.Taint{Key: runner.WorkerLabel, Value: "true", Effect: corev1.TaintEffectNoSchedule}); !slices.Contains(n.Spec.Taints, want) || n.Labels[runner.WorkerLabel] != "worker-a" {
		t.Errorf("the Node has the taints %v and the labels %v", n.Spec.Taints, n.Labels)
	}
	w.create(podOn("node-agent-x", "node-agent"))
	if got := w.want(v1alpha1.WorkerReady, WorkerReasonReady); got.Status.Facts.K3sVersion != workerK3s || got.Status.Facts.Architecture != "arm64" {
		t.Errorf("the facts are %+v", got.Status.Facts)
	}

	// Ready is read again at every look, and is not kept.
	n = w.node()
	n.Status.Conditions[0].Status = corev1.ConditionUnknown
	if err := w.c.Status().Update(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	w.want(v1alpha1.WorkerNotReady, WorkerReasonNodeNotReady)
	if n := len(w.jobs()); n != 2 {
		t.Errorf("%d Jobs were made, want 2", n)
	}
}

func TestWorkerWhoseJoinSecretIsNotMadeIsCheckedAndNotChanged(t *testing.T) {
	w := standardWorld(t, nil)
	w.m = nil
	w.want(v1alpha1.WorkerChecking, WorkerReasonRunning)
	w.answer(runner.TaskWorkerCheck, done(fits()))
	w.want(v1alpha1.WorkerChecking, WorkerReasonNoGrant)
	w.now = w.now.Add(time.Hour)
	got := w.want(v1alpha1.WorkerChecking, WorkerReasonNoGrant)
	if c := meta.FindStatusCondition(got.Status.Conditions, ConditionWorkerReady); !strings.Contains(c.Message, "since "+t0.UTC().Format(time.RFC3339)) {
		t.Errorf("the status does not say since when it waits: %s", c.Message)
	}
	if got.Status.JoinStarted || got.Status.Grant != nil || got.Status.Facts == nil || len(w.jobs()) != 1 {
		t.Errorf("the status is %+v with %d Jobs; the machine was only to be read", got.Status, len(w.jobs()))
	}
	// The order is withdrawn: nothing was changed, so nothing runs and the enrolment stays.
	w.delete(workerObject("worker-a"))
	if left := w.pass(); left != nil || len(w.jobs()) != 1 {
		t.Errorf("the worker is %+v with %d Jobs after its removal", left, len(w.jobs()))
	}
	if m, _, err := w.runs.machine(context.Background(), ns+"/given-1"); err != nil || !Enrolled(m) {
		t.Errorf("the machine is not enrolled any more (%v)", err)
	}
}

func TestWorkerRefusesAMachineThatDoesNotFit(t *testing.T) {
	for _, reason := range []string{runner.ReasonSystem, runner.ReasonArchitecture} {
		w := standardWorld(t, nil)
		w.want(v1alpha1.WorkerChecking, WorkerReasonRunning)
		w.answer(runner.TaskWorkerCheck, runresult.Document{Outcome: runresult.Refused, Completed: true, Message: "it does not fit", Worker: &runresult.Worker{Reason: reason}})
		got := w.want(v1alpha1.WorkerRefused, reason)
		if got.Status.JoinStarted || got.Status.Facts != nil || w.g.made != 0 || len(w.jobs()) != 1 {
			t.Errorf("%s: the status is %+v with %d join secrets and %d Jobs", reason, got.Status, w.g.made, len(w.jobs()))
		}
		w.want(v1alpha1.WorkerRefused, reason)
		w.now = w.now.Add(workerRecheck)
		w.want(v1alpha1.WorkerChecking, WorkerReasonRunning)
	}
}

func TestWorkerIsRefusedBeforeAnythingConnects(t *testing.T) {
	address := func(a string) *unstructured.Unstructured {
		return givenMachine(func(s map[string]interface{}) { s["primaryAddress"] = a })
	}
	older := workerObject("worker-0")
	older.SetCreationTimestamp(metav1.NewTime(t0.Add(-time.Hour)))
	local := variables("local", "registry.alpha.example.org")
	for name, tt := range map[string]struct {
		reason  string
		objects []client.Object
	}{
		"no machine":   {WorkerReasonMachineNotFound, []client.Object{local}},
		"not enrolled": {WorkerReasonNotEnrolled, []client.Object{local, givenMachine(func(s map[string]interface{}) { delete(s, "hostKeys") })}},
		"quarantined": {WorkerReasonNotEligible, []client.Object{local, givenMachine(func(s map[string]interface{}) {
			s["conditions"] = []interface{}{map[string]interface{}{"type": "Quarantined", "status": "True", "reason": "IdentityMismatch"}}
		})}},
		"a node already":        {WorkerReasonNotEligible, []client.Object{local, func() client.Object { u := machineObject("given-1", "24.04", false); return u }()}},
		"loopback":              {WorkerReasonAddress, []client.Object{local, address("127.0.0.1")}},
		"link-local":            {WorkerReasonAddress, []client.Object{local, address("169.254.10.10")}},
		"mapped loopback":       {WorkerReasonAddress, []client.Object{local, address("::ffff:127.0.0.1")}},
		"no address":            {WorkerReasonAddress, []client.Object{local, address("host.example.org")}},
		"address of a node":     {WorkerReasonAddress, []client.Object{local, address("10.0.0.1")}},
		"address of a Pod":      {WorkerReasonAddress, []client.Object{local, address("10.42.0.9")}},
		"address of a Service":  {WorkerReasonAddress, []client.Object{local, address("10.43.0.1")}},
		"node name taken":       {WorkerReasonNodeName, []client.Object{local, givenMachine(nil), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-a"}}}},
		"ordered twice":         {WorkerReasonTaken, []client.Object{local, givenMachine(nil), older}},
		"registry of a parent":  {WorkerReasonRegistry, []client.Object{givenMachine(nil), variables("origin", "registry.parent.example.net")}},
		"patched at the moment": {WorkerReasonBusy, []client.Object{local, givenMachine(nil), &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: jobNS, Name: PatchJobName(ns + "/given-1")}, Status: batchv1.JobStatus{Active: 1}}}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorkerWorld(t, nil, append(tt.objects, workerObject("worker-a"))...)
			before := len(w.jobs())
			w.want(v1alpha1.WorkerRefused, tt.reason)
			if len(w.jobs()) != before || w.g.made != 0 {
				t.Errorf("%d Jobs and %d join secrets were made", len(w.jobs())-before, w.g.made)
			}
		})
	}
}

func TestWorkerFinishesABrokenOffJoin(t *testing.T) {
	w := standardWorld(t, nil)
	w.want(v1alpha1.WorkerChecking, WorkerReasonRunning)
	w.answer(runner.TaskWorkerCheck, done(fits()))
	w.want(v1alpha1.WorkerJoining, WorkerReasonRunning)
	first := w.job(runner.TaskWorkerJoin).Name
	w.end("worker-uid-worker-a-1", "given-1", batchv1.JobReasonDeadlineExceeded, nil)
	w.want(v1alpha1.WorkerJoining, WorkerReasonRunFailed)
	if len(w.g.alive)+len(w.tokens()) != 0 {
		t.Error("the join secret of a run that broke off lives on")
	}
	w.want(v1alpha1.WorkerJoining, WorkerReasonRunFailed)
	w.now = w.now.Add(workerRetry)
	w.want(v1alpha1.WorkerJoining, WorkerReasonRunning)
	w.answer(runner.TaskWorkerCheck, done(fits()))
	w.want(v1alpha1.WorkerJoining, WorkerReasonRunning)
	// The secret of the run that broke off ended with it: the next has its own.
	if second := w.job(runner.TaskWorkerJoin).Name; second == first || w.g.made != 2 || len(w.g.alive) != 1 || len(w.tokens()) != 1 {
		t.Errorf("the second join is the Job %s after %s, with %d join secrets of which %d live", second, first, w.g.made, len(w.g.alive))
	}
	if args := strings.Join(w.job(runner.TaskWorkerJoin).Spec.Template.Spec.Containers[0].Args, "\n"); !strings.Contains(args, `"secretVersion":2`) {
		t.Errorf("the second join names another secret than its own:\n%s", args)
	}
	w.answer(runner.TaskWorkerJoin, done(fits()))
	w.want(v1alpha1.WorkerJoining, WorkerReasonNodeMissing)

	// An agent that never registers its Node joins again, with a new secret.
	w.now = w.now.Add(workerRegister + time.Minute)
	w.want(v1alpha1.WorkerJoining, WorkerReasonRunning)
	if len(w.g.alive)+len(w.tokens()) != 0 {
		t.Error("the join secret of an agent that did not register lives on")
	}
	w.answer(runner.TaskWorkerCheck, done(fits()))
	w.want(v1alpha1.WorkerJoining, WorkerReasonRunning)
	w.job(runner.TaskWorkerJoin)
	if w.g.made != 3 || len(w.g.alive) != 1 {
		t.Errorf("%d join secrets were made and %d live, want a third one alone", w.g.made, len(w.g.alive))
	}
}

func TestWorkerTakesBackAJoinSecretWithoutANearEnd(t *testing.T) {
	for _, life := range []time.Duration{48 * time.Hour, time.Minute} {
		w := standardWorld(t, nil)
		w.want(v1alpha1.WorkerChecking, WorkerReasonRunning)
		w.answer(runner.TaskWorkerCheck, done(fits()))
		w.look()
		if _, err := w.m.Reconcile(context.Background(), key("worker-a")); err != nil {
			t.Fatal(err)
		}
		u := newObject(v1alpha1.MachineWorkerKind)
		if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "worker-a"}, u); err != nil {
			t.Fatal(err)
		}
		if err := unstructured.SetNestedField(u.Object, w.now.Add(life).UTC().Format(time.RFC3339), "status", "grant", "expiresAt"); err != nil {
			t.Fatal(err)
		}
		if err := w.c.Status().Update(context.Background(), u); err != nil {
			t.Fatal(err)
		}
		got := w.want(v1alpha1.WorkerRefused, WorkerReasonNoGrant)
		if len(w.g.alive)+len(w.tokens()) != 0 || got.Status.JoinStarted || len(w.jobs()) != 1 {
			t.Errorf("life %s: %d join secrets live, joinStarted %v, %d Jobs", life, len(w.g.alive), got.Status.JoinStarted, len(w.jobs()))
		}
	}
}

// A machine that could not be joined for a while does not start with a secret
// that ends under its hands: it gets another one.
func TestWorkerDoesNotJoinWithAnAgedSecret(t *testing.T) {
	w := standardWorld(t, nil)
	w.want(v1alpha1.WorkerChecking, WorkerReasonRunning)
	w.answer(runner.TaskWorkerCheck, done(fits()))
	w.look()
	if _, err := w.m.Reconcile(context.Background(), key("worker-a")); err != nil {
		t.Fatal(err)
	}
	w.now = w.now.Add(jointoken.WorkerLife - workerGrantMin + time.Second)
	w.want(v1alpha1.WorkerJoining, WorkerReasonRunning)
	if g := w.worker().Status.Grant; w.g.made != 2 || len(w.g.alive) != 1 || g.Version != 2 || g.ExpiresAt.Sub(w.now) < jointoken.WorkerLife-time.Second {
		t.Errorf("the join began with %+v after %d join secrets", g, w.g.made)
	}
}

// No join secret is made for an order whose Machine is gone or no longer
// enrolled, and one that waits is taken back; the order says why, and goes on
// when the machine is there again.
func TestWorkerWithoutItsMachineHasNoJoinSecret(t *testing.T) {
	for reason, lose := range map[string]func(w *workerWorld){
		WorkerReasonMachineNotFound: func(w *workerWorld) { w.delete(givenMachine(nil)) },
		WorkerReasonNotEnrolled: func(w *workerWorld) {
			w.delete(givenMachine(nil))
			w.create(givenMachine(func(s map[string]interface{}) { delete(s, "hostKeys") }))
		},
	} {
		for _, waits := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a secret waits %v", reason, waits), func(t *testing.T) {
				w := standardWorld(t, nil)
				w.want(v1alpha1.WorkerChecking, WorkerReasonRunning)
				w.answer(runner.TaskWorkerCheck, done(fits()))
				w.look()
				made := 0
				if waits {
					made = 1
					if _, err := w.m.Reconcile(context.Background(), key("worker-a")); err != nil || len(w.tokens()) != 1 {
						t.Fatalf("%d join secrets wait (%v)", len(w.tokens()), err)
					}
				}
				lose(w)
				for range 30 {
					w.want(v1alpha1.WorkerRefused, reason)
					w.now = w.now.Add(10 * time.Minute)
				}
				if s := w.worker().Status; w.g.made != made || len(w.g.alive)+len(w.tokens()) != 0 || s.Grant != nil || s.JoinRequestedAt != nil || s.JoinStarted {
					t.Errorf("%d join secrets were made, want %d; %d live; the status is %+v", w.g.made, made, len(w.tokens()), s)
				}
				if reason == WorkerReasonNotEnrolled {
					w.delete(givenMachine(nil))
				}
				w.create(givenMachine(nil))
				w.want(v1alpha1.WorkerJoining, WorkerReasonRunning)
				if w.g.made != made+1 || len(w.tokens()) != 1 {
					t.Errorf("the machine is back: %d join secrets were made, %d live", w.g.made, len(w.tokens()))
				}
			})
		}
	}
}

// The order is withdrawn while the join secret lives: it ends before anything
// else happens, and a maker that does not work holds the removal only until the
// secret's own end.
func TestWorkerThatLeavesDuringItsJoinHasNoSecretLeft(t *testing.T) {
	w := standardWorld(t, nil)
	w.want(v1alpha1.WorkerChecking, WorkerReasonRunning)
	w.answer(runner.TaskWorkerCheck, done(fits()))
	w.want(v1alpha1.WorkerJoining, WorkerReasonRunning)
	w.delete(workerObject("worker-a"))
	m := w.m
	w.m = nil
	w.answer(runner.TaskWorkerJoin, done(fits()))
	w.want(v1alpha1.WorkerRemoving, WorkerReasonNoGrant)
	w.want(v1alpha1.WorkerRemoving, WorkerReasonNoGrant)
	w.now = w.now.Add(jointoken.WorkerLife)
	w.want(v1alpha1.WorkerRemoving, WorkerReasonRunning)
	w.job(runner.TaskWorkerLeave)
	w.m = m
	w.pass()
	if len(w.g.alive)+len(w.tokens()) != 0 {
		t.Error("the join secret lives on")
	}
}

func TestWorkerLeavesAndNothingStays(t *testing.T) {
	budget := true
	w := joined(t, &interceptor.Funcs{SubResourceCreate: func(ctx context.Context, c client.Client, sub string, obj, body client.Object, opts ...client.SubResourceCreateOption) error {
		if sub == "eviction" && budget {
			return apierrors.NewTooManyRequests("the disruption budget needs 1 healthy Pod", 0)
		}
		return c.SubResource(sub).Create(ctx, obj, body, opts...)
	}})
	w.create(podOn("app-1", ""))
	w.delete(workerObject("worker-a"))

	w.want(v1alpha1.WorkerRemoving, WorkerReasonMoving)
	if !w.node().Spec.Unschedulable || w.worker().Status.Job != nil {
		t.Fatal("the Node is open to new Pods, or the machine leaves while a budget holds a Pod on it")
	}
	budget = false
	w.want(v1alpha1.WorkerRemoving, WorkerReasonMoving)
	w.want(v1alpha1.WorkerRemoving, WorkerReasonRunning)
	if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: "kube-system", Name: "node-agent-x"}, &corev1.Pod{}); err != nil {
		t.Errorf("the Pod of a DaemonSet was evicted: %v", err)
	}
	if w.node() == nil {
		t.Fatal("the Node was deleted before the machine left")
	}
	w.answer(runner.TaskWorkerLeave, done(nil))
	w.want(v1alpha1.WorkerRemoving, WorkerReasonRunning)
	if w.node() != nil {
		t.Error("the Node stays after the machine left")
	}
	w.answer(runner.TaskWorkerForget, done(nil))
	if left := w.pass(); left != nil {
		t.Fatalf("the worker stays: %+v", left.Status)
	}
	if m, _, err := w.runs.machine(context.Background(), ns+"/given-1"); err != nil || Enrolled(m) {
		t.Errorf("the machine is still recorded as enrolled (%v)", err)
	}
	if len(w.g.alive)+len(w.tokens()) != 0 {
		t.Error("a join secret stays")
	}
}

func TestWorkerThatDoesNotAnswerLeavesTheClusterAndIsAskedAgain(t *testing.T) {
	w := joined(t, nil)
	w.delete(workerObject("worker-a"))
	w.want(v1alpha1.WorkerRemoving, WorkerReasonRunning)
	w.answer(runner.TaskWorkerLeave, runresult.Document{Outcome: runresult.Unreachable, Completed: true, Message: "it was not reached"})
	w.want(v1alpha1.WorkerRemoving, WorkerReasonRunFailed)
	if w.node() != nil {
		t.Error("the Node of a machine that does not answer stays")
	}
	// It comes back and registers itself again: it leaves again.
	w.now = w.now.Add(workerRetry)
	w.register(workerMachine)
	w.want(v1alpha1.WorkerRemoving, WorkerReasonRunning)
	w.answer(runner.TaskWorkerLeave, done(nil))
	w.want(v1alpha1.WorkerRemoving, WorkerReasonRunning)
	if w.node() != nil {
		t.Error("the Node that came back stays")
	}
	w.job(runner.TaskWorkerForget)
}

func TestWorkerIsNotForgottenWithoutProof(t *testing.T) {
	refused := runresult.Document{Outcome: runresult.AuthFailed, Completed: true, Message: runner.MessageLoginRefused + "192.0.2.20:22 refused the certificate"}
	unsigned := runresult.Document{Outcome: runresult.AuthFailed, Completed: true, Message: "the certificate was not signed: 503"}
	broken := runresult.Document{Outcome: runresult.Failed, Completed: true, Message: "the session broke"}
	w := joined(t, nil)
	w.delete(workerObject("worker-a"))
	w.want(v1alpha1.WorkerRemoving, WorkerReasonRunning)
	w.answer(runner.TaskWorkerLeave, done(nil))
	for _, d := range []runresult.Document{refused, broken, unsigned} {
		w.want(v1alpha1.WorkerRemoving, WorkerReasonRunning)
		w.answer(runner.TaskWorkerForget, d)
		w.want(v1alpha1.WorkerRemoving, WorkerReasonRunFailed)
		w.now = w.now.Add(workerRetry)
	}
	w.want(v1alpha1.WorkerRemoving, WorkerReasonRunning)
	w.answer(runner.TaskWorkerForget, refused)
	if left := w.pass(); left != nil {
		t.Errorf("the worker stays after its machine refused the login a broken run took off: %+v", left.Status)
	}
}

func TestWorkerWhoseMachineIsGoneLeavesTheCluster(t *testing.T) {
	w := joined(t, nil)
	w.delete(givenMachine(nil))
	w.delete(workerObject("worker-a"))
	if left := w.pass(); left != nil || w.node() != nil {
		t.Errorf("the worker (%v) or its Node (%v) stays", left, w.node())
	}
}

// A worker and its Machine may go from Git in one commit: what runs on the
// machine still moves away first, as its disruption budget allows, as long as
// the Node answers.
func TestWorkerWhoseMachineIsGoneLosesNoPodAtOnce(t *testing.T) {
	for _, silent := range []time.Duration{0, workerSilent - time.Second, workerSilent} {
		budget := true
		w := joined(t, &interceptor.Funcs{SubResourceCreate: func(ctx context.Context, c client.Client, sub string, obj, body client.Object, opts ...client.SubResourceCreateOption) error {
			if sub == "eviction" && budget {
				return apierrors.NewTooManyRequests("the disruption budget needs 1 healthy Pod", 0)
			}
			return c.SubResource(sub).Create(ctx, obj, body, opts...)
		}})
		w.create(podOn("app-1", ""))
		w.delete(givenMachine(nil))
		w.delete(workerObject("worker-a"))
		if silent > 0 {
			n := w.node()
			n.Status.Conditions[0].Status = corev1.ConditionUnknown
			n.Status.Conditions[0].LastTransitionTime = metav1.NewTime(w.now.Add(-silent))
			if err := w.c.Status().Update(context.Background(), n); err != nil {
				t.Fatal(err)
			}
		}
		// A cut of the network that is short of five minutes takes nothing away.
		if silent < workerSilent {
			for range 2 {
				w.want(v1alpha1.WorkerRemoving, WorkerReasonMoving)
				if n := w.node(); n == nil || !n.Spec.Unschedulable {
					t.Fatalf("the Node is %+v while a budget holds a Pod on it", n)
				}
			}
			budget = false
			w.want(v1alpha1.WorkerRemoving, WorkerReasonMoving) // the Pod is leaving
			if w.node() == nil {
				t.Fatal("the Node went before its Pod")
			}
		}
		if left := w.pass(); left != nil || w.node() != nil {
			t.Errorf("silent for %v: the worker (%v) or its Node (%v) stays", silent, left, w.node())
		}
	}
}

func TestWorkerIsWokenByItsJobAndItsNode(t *testing.T) {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{annotationWorker: ns + "/worker-a"}}}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{runner.WorkerLabel: "worker-a"}}}
	if a, b := jobWorker(context.Background(), job), nodeWorker(context.Background(), node); len(a) != 1 || a[0] != key("worker-a") || len(b) != 1 || b[0] != key("worker-a") {
		t.Errorf("the Job wakes %v and the Node wakes %v", a, b)
	}
	if a, b := jobWorker(context.Background(), &batchv1.Job{}), nodeWorker(context.Background(), &corev1.Node{}); a != nil || b != nil {
		t.Errorf("a foreign Job wakes %v and a foreign Node wakes %v", a, b)
	}
}

func TestAddressMessage(t *testing.T) {
	for address, want := range map[string]string{
		"192.0.2.20": "", "10.0.0.1": "", "2001:db8::20": "",
		"": MessageNotAnAddress, "host.example.org": MessageNotAnAddress,
		"127.0.0.1": MessageAddressRefused, "::1": MessageAddressRefused, "0.0.0.0": MessageAddressRefused, "::": MessageAddressRefused,
		"169.254.1.1": MessageAddressRefused, "fe80::1": MessageAddressRefused, "224.0.0.1": MessageAddressRefused, "ff02::1": MessageAddressRefused,
		"255.255.255.255": MessageAddressRefused, "::ffff:169.254.1.1": MessageAddressRefused,
	} {
		if got := addressMessage(address); got != want {
			t.Errorf("addressMessage(%q) = %q, want %q", address, got, want)
		}
	}
}

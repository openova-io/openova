package operations

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/inventory"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

func remoteMachine(mode string) (*v1alpha1.MachineRun, *v1alpha1.Machine) {
	m := &v1alpha1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "vm-1", Namespace: "acme"}}
	if mode != "" {
		m.Annotations = map[string]string{AnnotationRemoteManagement: mode}
	}
	m.Status.PrimaryAddress = "10.0.0.5"
	return &v1alpha1.MachineRun{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "acme"}}, m
}

// A Machine annotated for HTTPS remote management is reached in the mode winrm for facts
// and patches, on port 5986, and refused for the tasks the mode does not serve; every
// other Machine stays on SSH and port 22.
func TestRemoteManagementModeArgumentsJobAndEgress(t *testing.T) {
	s := Settings{JobNamespace: jobNS, OpenBaoAddress: "http://openbao.openbao.svc.cluster.local:8200", EvidenceEndpoint: "https://s3.example"}
	for _, c := range []struct {
		label, mode, port string
	}{{"", runner.ModeSSH, "22"}, {"ssh", runner.ModeSSH, "22"}, {RemoteManagementWinRM, runner.ModeWinRM, "5986"}} {
		run, m := remoteMachine(c.label)
		if got := RemoteMode(m); got != c.mode {
			t.Errorf("annotation %q: the mode is %s, want %s", c.label, got, c.mode)
		}
		facts, err := s.FactsArgs(run, m, false)
		if err != nil || !slices.Contains(facts, "--mode="+c.mode) {
			t.Errorf("annotation %q: the facts arguments are %v (%v)", c.label, facts, err)
		}
		patch, err := s.SSHTaskArgs(runner.TaskPatch, run, m, "", nil)
		if err != nil || !slices.Contains(patch, "--mode="+c.mode) || slices.Contains(patch, "--mode="+runner.ModeNode) {
			t.Errorf("annotation %q: the patch arguments are %v (%v)", c.label, patch, err)
		}
		job := s.SSHJob(run, m, []Task{{Name: runner.TaskPatch, Args: patch}})
		if job.Labels[labelMode] != c.mode {
			t.Errorf("annotation %q: the Job's mode label is %q", c.label, job.Labels[labelMode])
		}
		u, err := s.EgressOn(job.Name, m.Status.PrimaryAddress, RemotePort(job.Labels[labelMode]))
		if err != nil {
			t.Fatal(err)
		}
		rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "egress")
		ports, _, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "toPorts")
		inner, _, _ := unstructured.NestedSlice(ports[0].(map[string]interface{}), "ports")
		if got := inner[0].(map[string]interface{})["port"]; got != c.port {
			t.Errorf("annotation %q: the machine's egress port is %v, want %s", c.label, got, c.port)
		}
		for _, task := range []string{runner.TaskInventory, runner.TaskFacts} {
			args, err := s.SSHTaskArgs(task, run, m, "", nil)
			if refused := err != nil; refused != (c.mode == runner.ModeWinRM) {
				t.Errorf("annotation %q: the task %s gave %v (%v)", c.label, task, args, err)
			}
		}
	}
}

// The mode is read from an annotation because each enumeration of the inventory replaces
// the labels of a Machine with its own: after an enumeration the label of the same key is
// gone and the annotation still selects the mode winrm.
func TestRemoteManagementAnnotationSurvivesAnEnumeration(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, k := range []schema.GroupVersionKind{v1alpha1.MachineKind, v1alpha1.MachineSourceKind} {
		scheme.AddKnownTypeWithName(k, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(k.GroupVersion().WithKind(k.Kind+"List"), &unstructured.UnstructuredList{})
	}
	src := object(v1alpha1.MachineSourceKind, ns, "nodes", map[string]interface{}{"spec": map[string]interface{}{"type": v1alpha1.SourceTypeNodes}})
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "vm-1"}, Spec: corev1.NodeSpec{ProviderID: "k3s://vm-1"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.5"}},
			NodeInfo: corev1.NodeSystemInfo{MachineID: "m-1", SystemUUID: "u-1", OSImage: "Ubuntu 22.04.4 LTS", KernelVersion: "5.15.0", Architecture: "amd64"}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(src, node).
		WithStatusSubresource(newObject(v1alpha1.MachineKind), newObject(v1alpha1.MachineSourceKind)).Build()
	now := t0
	r := &inventory.Reconciler{Client: c, Reader: c, Now: func() time.Time { return now }}
	ctx := context.Background()
	machine := func() *unstructured.Unstructured {
		t.Helper()
		if _, err := r.Reconcile(ctx, key("nodes")); err != nil {
			t.Fatalf("enumerate: %v", err)
		}
		u := newObject(v1alpha1.MachineKind)
		if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "vm-1"}, u); err != nil {
			t.Fatal(err)
		}
		return u
	}
	u := machine()
	labels := u.GetLabels()
	labels[AnnotationRemoteManagement] = RemoteManagementWinRM
	u.SetLabels(labels)
	u.SetAnnotations(map[string]string{AnnotationRemoteManagement: RemoteManagementWinRM})
	if err := c.Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	u = machine()
	if got := u.GetLabels()[AnnotationRemoteManagement]; got != "" {
		t.Fatalf("the enumeration kept the label %q: the test no longer shows that the labels are replaced", got)
	}
	m, err := v1alpha1.MachineFromUnstructured(u)
	if err != nil {
		t.Fatal(err)
	}
	if got := RemoteMode(m); got != runner.ModeWinRM {
		t.Fatalf("after an enumeration the mode is %s, want %s (annotations %v)", got, runner.ModeWinRM, u.GetAnnotations())
	}
}

// winrmVM is a virtual machine annotated for HTTPS remote management.
func winrmVM(name string, status map[string]interface{}) *unstructured.Unstructured {
	u := vmObject(name, status)
	u.SetAnnotations(map[string]string{AnnotationRemoteManagement: RemoteManagementWinRM})
	return u
}

// A scan run that reaches a Machine annotated for HTTPS remote management refuses its
// target, since the mode serves only facts and patches, and starts the run's other
// targets: the run does not stop on the machine at each reconcile.
func TestRemoteManagementScanRefusesTheMachineAndStartsTheOthers(t *testing.T) {
	win := winrmVM("vm-1", map[string]interface{}{"os": map[string]interface{}{"family": runner.WindowsFamily, "version": "10.0.17763"}})
	w := factsWorld(t, nil, win, vmObject("vm-2", enrolledAt(t0.Add(-time.Minute), "True")), runObject("s1"))
	targets := map[string]v1alpha1.RunTarget{}
	for i := 0; i < 4 && (targets[ns+"/vm-1"].Outcome == "" || targets[ns+"/vm-2"].JobName == ""); i++ {
		run, _ := w.step("s1")
		if run == nil {
			continue
		}
		for _, tg := range run.Status.Targets {
			targets[tg.Machine] = tg
		}
	}
	if tg := targets[ns+"/vm-1"]; tg.Outcome != string(runresult.Refused) || tg.Message != MessageRemoteManagementScan || tg.JobName != "" {
		t.Fatalf("the scan of the remote-management machine was not refused: %+v", tg)
	}
	jobs := w.jobs()
	if tg := targets[ns+"/vm-2"]; tg.JobName == "" || len(jobs) != 1 || jobs[0].Name != tg.JobName {
		t.Fatalf("the scan did not start the other machine: %+v, %d Jobs", tg, len(jobs))
	}
}

// A facts run of a Machine reached over HTTPS remote management waits while the patch Job
// of the machine has not ended, since each run of the mode ends by setting a new password
// and would cut the patch's session; it looks again after PatchBusyRetry and starts once
// the patch Job ended.
func TestRemoteManagementFactsWaitsForThePatchOfTheMachine(t *testing.T) {
	patch := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: PatchJobName(ns + "/vm-1"), Namespace: jobNS,
		Annotations: map[string]string{AnnotationRun: ns + "/p1"}}}
	w := factsWorld(t, nil, winrmVM("vm-1", nil), patch, factsRun("f1"))
	var run *v1alpha1.MachineRun
	var wait time.Duration
	for i := 0; i < 4 && (run == nil || len(run.Status.Targets) != 1 || run.Status.Targets[0].Message == ""); i++ {
		run, wait = w.step("f1")
	}
	if run == nil || len(run.Status.Targets) != 1 {
		t.Fatalf("the run has no one target: %+v", run)
	}
	if tg := run.Status.Targets[0]; tg.Outcome != "" || tg.JobName != "" || !strings.HasPrefix(tg.Message, MessageMachineBusy) ||
		!strings.Contains(tg.Message, ns+"/p1") || len(w.jobs()) != 1 || wait <= 0 || wait > PatchBusyRetry {
		t.Fatalf("the facts run did not wait for the patch: %+v, %d Jobs, wait %s", tg, len(w.jobs()), wait)
	}
	job := &batchv1.Job{}
	if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: jobNS, Name: patch.Name}, job); err != nil {
		t.Fatal(err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := w.c.Status().Update(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	w.now = w.now.Add(wait)
	run, _ = w.step("f1")
	if tg := run.Status.Targets[0]; tg.JobName != JobName(ns+"/f1", ns+"/vm-1") || tg.Message != "" || len(w.jobs()) != 2 {
		t.Fatalf("the facts run did not start once the patch ended: %+v, %d Jobs", tg, len(w.jobs()))
	}
}

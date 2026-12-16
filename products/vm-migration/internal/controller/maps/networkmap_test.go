package maps

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
)

func networkMap() *migrationv1alpha1.NetworkMap {
	return &migrationv1alpha1.NetworkMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "nm", UID: "nm-uid", Generation: 1},
		Spec: migrationv1alpha1.NetworkMapSpec{Provider: "vc", Map: []migrationv1alpha1.NetworkMapEntry{
			{
				Source:      migrationv1alpha1.MapSource{ID: "network-1", Name: "VM Network"},
				Destination: migrationv1alpha1.NetworkDestination{Type: migrationv1alpha1.NetworkDestinationSubnet, SubnetID: "subnet-a", CIDR: "10.1.0.0/24"},
			},
			{
				Source:      migrationv1alpha1.MapSource{ID: "dvportgroup-7", Name: "app-pg"},
				Destination: migrationv1alpha1.NetworkDestination{Type: migrationv1alpha1.NetworkDestinationSubnet, SubnetID: "subnet-b", CIDR: "10.2.0.0/24"},
			},
		}},
	}
}

func (e *env) networkMap() *migrationv1alpha1.NetworkMap {
	e.t.Helper()
	nm := &migrationv1alpha1.NetworkMap{}
	if err := e.c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: "nm"}, nm); err != nil {
		e.t.Fatal(err)
	}
	return nm
}

func checkResolved(t *testing.T, got, want []migrationv1alpha1.ResolvedNetwork) {
	t.Helper()
	if !equality.Semantic.DeepEqual(got, want) {
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		t.Errorf("resolved %s; want %s", g, w)
	}
}

func TestACleanNetworkMapBecomesReady(t *testing.T) {
	e := newEnv(t, readyProvider(), networkMap())
	e.reconcile(e.nr, "nm")
	e.wantWrites("create Job", "status NetworkMap")
	nm := e.networkMap()
	checkReady(t, nm.Status.Conditions, 1, t0, want{metav1.ConditionUnknown, ReasonPending, "the describe-refs Job " + nmJob + " was started"})
	if nm.Status.Resolved != nil || nm.Status.ObservedGeneration != 1 {
		t.Errorf("resolved %+v, observed generation %d; want none and 1", nm.Status.Resolved, nm.Status.ObservedGeneration)
	}

	job := e.job(nmJob)
	wantArgs := []string{"describe-refs", "--provider-url", testURL, "--thumbprint", testThumb, "--network", "network-1", "--network", "dvportgroup-7"}
	if args := job.Spec.Template.Spec.Containers[0].Args; !reflect.DeepEqual(args, wantArgs) {
		t.Errorf("args %q; want %q", args, wantArgs)
	}
	if d := job.Spec.ActiveDeadlineSeconds; d == nil || *d != 600 {
		t.Errorf("activeDeadlineSeconds %v; want 600", d)
	}
	pod := job.Spec.Template
	if pod.Labels[jobs.LabelRole] != jobs.RoleSource || pod.Labels[jobs.LabelProvider] != "vc" || pod.Spec.Containers[0].Image != testWorker ||
		pod.Spec.NodeSelector["catalyst.openova.io/pool"] != "migration" || pod.Spec.ServiceAccountName != "vm-migration-worker" {
		t.Errorf("pod template labels %v, image %s, node selector %v, account %s; want a source worker of provider vc on pool migration",
			pod.Labels, pod.Spec.Containers[0].Image, pod.Spec.NodeSelector, pod.Spec.ServiceAccountName)
	}
	rendered := jobs.Render(jobs.RoleSource, "describe-refs", jobs.Inputs{
		Namespace: testNS, HashKey: "networkmap/nm-uid/1/sp-uid/1", Provider: "vc",
		Image: testWorker, Pool: "migration", DeadlineSeconds: 600, Args: wantArgs,
	})
	if !equality.Semantic.DeepEqual(job.Spec, rendered.Spec) || !reflect.DeepEqual(job.Labels, rendered.Labels) {
		t.Errorf("the Job is not the rendered describe-refs Job:\n%+v\nwant\n%+v", job.Spec, rendered.Spec)
	}
	owner := metav1.GetControllerOf(job)
	if owner == nil || owner.Kind != "NetworkMap" || owner.Name != "nm" || owner.UID != "nm-uid" || owner.APIVersion != "migration.openova.io/v1alpha1" {
		t.Errorf("controller of the Job %+v; want NetworkMap nm", owner)
	}

	e.reconcile(e.nr, "nm")
	e.wantWrites("status NetworkMap")
	checkReady(t, e.networkMap().Status.Conditions, 1, t0, want{metav1.ConditionUnknown, ReasonPending, "the describe-refs Job " + nmJob + " is running"})
	e.reconcile(e.nr, "nm")
	e.wantWrites()

	e.finish(nmJob, refsResult(`{"networks":{"network-1":0,"dvportgroup-7":120},"datastores":{}}`))
	e.now = t0.Add(time.Minute)
	e.reconcile(e.nr, "nm")
	e.wantWrites("status NetworkMap")
	nm = e.networkMap()
	checkReady(t, nm.Status.Conditions, 1, t0.Add(time.Minute), want{metav1.ConditionTrue, ReasonReady, answered(nmJob) + "every source network exists"})
	checkResolved(t, nm.Status.Resolved, []migrationv1alpha1.ResolvedNetwork{
		{SourceID: "network-1", SubnetID: "subnet-a", CIDR: "10.1.0.0/24"},
		{SourceID: "dvportgroup-7", VLAN: ptr.To[int32](120), SubnetID: "subnet-b", CIDR: "10.2.0.0/24"},
	})

	// The answer outlives its Job: nothing is asked again and nothing written.
	e.expire(nmJob)
	e.now = t0.Add(2 * time.Hour)
	e.reconcile(e.nr, "nm")
	e.wantWrites()
	if names := e.jobNames(); len(names) != 0 {
		t.Errorf("jobs %v after the answer; want none", names)
	}
	checkReady(t, e.networkMap().Status.Conditions, 1, t0.Add(time.Minute), want{metav1.ConditionTrue, ReasonReady, answered(nmJob) + "every source network exists"})
}

func TestTheHighestVLANResolves(t *testing.T) {
	// 4095 is the highest VLAN vSphere names: a port group that trunks VLANs
	// to the guest.
	e := newEnv(t, readyProvider(), networkMap())
	e.reconcile(e.nr, "nm")
	e.finish(nmJob, refsResult(`{"networks":{"network-1":1,"dvportgroup-7":4095}}`))
	e.reconcile(e.nr, "nm")
	nm := e.networkMap()
	checkReady(t, nm.Status.Conditions, 1, t0, want{metav1.ConditionTrue, ReasonReady, answered(nmJob) + "every source network exists"})
	checkResolved(t, nm.Status.Resolved, []migrationv1alpha1.ResolvedNetwork{
		{SourceID: "network-1", VLAN: ptr.To[int32](1), SubnetID: "subnet-a", CIDR: "10.1.0.0/24"},
		{SourceID: "dvportgroup-7", VLAN: ptr.To[int32](4095), SubnetID: "subnet-b", CIDR: "10.2.0.0/24"},
	})
}

func TestAnUnknownNetworkIsNotFound(t *testing.T) {
	for _, c := range []struct {
		name, data, missing string
	}{
		{"one", `{"networks":{"network-1":12,"dvportgroup-7":-1},"datastores":{}}`, "dvportgroup-7"},
		{"both", `{"networks":{"network-1":-1,"dvportgroup-7":-1}}`, "network-1, dvportgroup-7"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, readyProvider(), networkMap())
			e.reconcile(e.nr, "nm")
			e.finish(nmJob, refsResult(c.data))
			e.reconcile(e.nr, "nm")
			e.wantWrites("status NetworkMap")
			nm := e.networkMap()
			checkReady(t, nm.Status.Conditions, 1, t0, want{metav1.ConditionFalse, migrationv1alpha1.ReasonSourceNetworkNotFound,
				answered(nmJob) + "networks not found in vSphere: " + c.missing})
			checkResolved(t, nm.Status.Resolved, nil)
			// The verdict holds until the map or its provider changes.
			e.expire(nmJob)
			e.reconcile(e.nr, "nm")
			e.wantWrites()
		})
	}
}

func TestAnExtensionDestinationIsNotReadyYet(t *testing.T) {
	nm := networkMap()
	nm.Spec.Map[1].Destination = migrationv1alpha1.NetworkDestination{Type: migrationv1alpha1.NetworkDestinationExtension, ExtensionRef: "stretch-app"}
	e := newEnv(t, readyProvider(), nm)
	e.reconcile(e.nr, "nm")
	e.finish(nmJob, refsResult(`{"networks":{"network-1":0,"dvportgroup-7":7}}`))
	e.reconcile(e.nr, "nm")
	got := e.networkMap()
	checkReady(t, got.Status.Conditions, 1, t0, want{metav1.ConditionFalse, migrationv1alpha1.ReasonExtensionNotReady,
		answered(nmJob) + "every source network exists; a NetworkExtension destination is not resolved yet: dvportgroup-7 to stretch-app"})
	checkResolved(t, got.Status.Resolved, []migrationv1alpha1.ResolvedNetwork{
		{SourceID: "network-1", SubnetID: "subnet-a", CIDR: "10.1.0.0/24"},
		{SourceID: "dvportgroup-7", VLAN: ptr.To[int32](7)},
	})
}

func TestAnUnreadableSourceIsUnknownNeverNotFound(t *testing.T) {
	notJSON := "vmcopy: killed"
	badData := refsResult(`{"networks":{"network-1":"ten"}}`)
	hugeVLAN := refsResult(`{"networks":{"network-1":3000000000,"dvportgroup-7":0}}`)
	noPod := func(*env) string {
		_, err := jobs.Result(nil)
		return "the describe-refs Job " + nmJob + " finished without a result: " + err.Error()
	}
	running := func(*env) string { return "the describe-refs Job " + nmJob + " is running" }
	for _, c := range []struct {
		name string
		// finish ends the Job; message is the Ready message it gives.
		finish  func(e *env)
		reason  string
		message func(e *env) string
	}{
		{"read failed", func(e *env) { e.finish(nmJob, failResult("LoginFailed", "the password was refused")) }, ReasonSourceUnreadable,
			func(*env) string {
				return "the describe-refs Job " + nmJob + " could not read the source: LoginFailed: the password was refused"
			}},
		{"no JSON", func(e *env) { e.finish(nmJob, notJSON) }, ReasonSourceUnreadable,
			func(e *env) string {
				_, err := jobs.Result(e.resultPod(nmJob, notJSON))
				return "the describe-refs Job " + nmJob + " left no result: " + err.Error()
			}},
		{"data of another shape", func(e *env) { e.finish(nmJob, badData) }, ReasonSourceUnreadable,
			func(*env) string {
				return "the describe-refs Job " + nmJob + " answered no identifiers: " + json.Unmarshal([]byte(`{"networks":{"network-1":"ten"}}`), &refsData{}).Error()
			}},
		{"VLAN beyond int32", func(e *env) { e.finish(nmJob, hugeVLAN) }, ReasonSourceUnreadable,
			func(*env) string {
				return "the describe-refs Job " + nmJob + " answered no identifiers: " +
					json.Unmarshal([]byte(`{"networks":{"network-1":3000000000,"dvportgroup-7":0}}`), &refsData{}).Error()
			}},
		{"a network left out", func(e *env) { e.finish(nmJob, refsResult(`{"networks":{"network-1":0}}`)) }, ReasonSourceUnreadable,
			func(*env) string { return "the describe-refs Job " + nmJob + " gave no VLAN for network dvportgroup-7" }},
		{"no networks", func(e *env) { e.finish(nmJob, refsResult(`null`)) }, ReasonSourceUnreadable,
			func(*env) string { return "the describe-refs Job " + nmJob + " gave no VLAN for network network-1" }},
		{"VLAN 4096", func(e *env) { e.finish(nmJob, refsResult(`{"networks":{"network-1":4096,"dvportgroup-7":0}}`)) }, ReasonSourceUnreadable,
			func(*env) string { return "the describe-refs Job " + nmJob + " gave no VLAN for network network-1" }},
		{"VLAN -2", func(e *env) { e.finish(nmJob, refsResult(`{"networks":{"network-1":0,"dvportgroup-7":-2}}`)) }, ReasonSourceUnreadable,
			func(*env) string { return "the describe-refs Job " + nmJob + " gave no VLAN for network dvportgroup-7" }},
		{"failed without a pod", func(e *env) { e.failJob(nmJob, false) }, ReasonSourceUnreadable, noPod},
		{"complete without a pod", func(e *env) { e.failJob(nmJob, true) }, ReasonSourceUnreadable, noPod},
		{"running", func(*env) {}, ReasonPending, running},
		{"conditions that do not hold", func(e *env) {
			e.jobConditions(nmJob,
				batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionFalse},
				batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionUnknown})
		}, ReasonPending, running},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, readyProvider(), networkMap())
			e.reconcile(e.nr, "nm")
			c.finish(e)
			e.reconcile(e.nr, "nm")
			nm := e.networkMap()
			checkReady(t, nm.Status.Conditions, 1, t0, want{metav1.ConditionUnknown, c.reason, c.message(e)})
			checkResolved(t, nm.Status.Resolved, nil)
		})
	}
}

func TestAnUnreadableAnswerIsAskedAgainWhenItsJobExpires(t *testing.T) {
	e := newEnv(t, readyProvider(), networkMap())
	e.reconcile(e.nr, "nm")
	e.finish(nmJob, failResult("Unreachable", "no route to the vCenter"))
	e.reconcile(e.nr, "nm")
	checkReady(t, e.networkMap().Status.Conditions, 1, t0, want{metav1.ConditionUnknown, ReasonSourceUnreadable,
		"the describe-refs Job " + nmJob + " could not read the source: Unreachable: no route to the vCenter"})
	e.expire(nmJob)
	e.reconcile(e.nr, "nm")
	e.wantWrites("create Job", "status NetworkMap")
	checkReady(t, e.networkMap().Status.Conditions, 1, t0, want{metav1.ConditionUnknown, ReasonPending, "the describe-refs Job " + nmJob + " was started"})
	e.finish(nmJob, refsResult(`{"networks":{"network-1":0,"dvportgroup-7":0}}`))
	e.now = t0.Add(time.Hour)
	e.reconcile(e.nr, "nm")
	checkReady(t, e.networkMap().Status.Conditions, 1, t0.Add(time.Hour), want{metav1.ConditionTrue, ReasonReady, answered(nmJob) + "every source network exists"})
}

func TestAChangeOfTheProviderOrTheMapAsksAgain(t *testing.T) {
	e := newEnv(t, readyProvider(), networkMap())
	e.reconcile(e.nr, "nm")
	e.finish(nmJob, refsResult(`{"networks":{"network-1":0,"dvportgroup-7":0}}`))
	e.reconcile(e.nr, "nm")
	checkReady(t, e.networkMap().Status.Conditions, 1, t0, want{metav1.ConditionTrue, ReasonReady, answered(nmJob) + "every source network exists"})

	// The provider points at another vCenter and was checked again.
	sp := readyProvider()
	if err := e.c.Get(context.Background(), client.ObjectKeyFromObject(sp), sp); err != nil {
		t.Fatal(err)
	}
	sp.Generation = 2
	sp.Status.Conditions[0].ObservedGeneration = 2
	e.update(sp)
	e.now = t0.Add(time.Hour)
	e.reconcile(e.nr, "nm")
	e.wantWrites("create Job", "status NetworkMap")
	nm := e.networkMap()
	checkReady(t, nm.Status.Conditions, 1, t0.Add(time.Hour), want{metav1.ConditionUnknown, ReasonPending, "the describe-refs Job " + nmJobGen2 + " was started"})
	checkResolved(t, nm.Status.Resolved, nil)
	e.finish(nmJobGen2, refsResult(`{"networks":{"network-1":-1,"dvportgroup-7":0}}`))
	e.reconcile(e.nr, "nm")
	checkReady(t, e.networkMap().Status.Conditions, 1, t0.Add(time.Hour), want{metav1.ConditionFalse, migrationv1alpha1.ReasonSourceNetworkNotFound,
		answered(nmJobGen2) + "networks not found in vSphere: network-1"})

	// The map drops the network that does not exist.
	nm = e.networkMap()
	nm.Generation = 2
	nm.Spec.Map = nm.Spec.Map[1:]
	e.update(nm)
	e.reconcile(e.nr, "nm")
	e.wantWrites("create Job", "status NetworkMap")
	mapGen2 := jobs.JobName("networkmap/nm-uid/2/sp-uid/2", "describe-refs")
	if args := e.job(mapGen2).Spec.Template.Spec.Containers[0].Args; !reflect.DeepEqual(args[len(args)-2:], []string{"--network", "dvportgroup-7"}) || len(args) != 7 {
		t.Errorf("args %q; want only dvportgroup-7", args)
	}
	e.finish(mapGen2, refsResult(`{"networks":{"dvportgroup-7":0}}`))
	e.reconcile(e.nr, "nm")
	nm = e.networkMap()
	checkReady(t, nm.Status.Conditions, 2, t0.Add(time.Hour), want{metav1.ConditionTrue, ReasonReady, answered(mapGen2) + "every source network exists"})
	if nm.Status.ObservedGeneration != 2 {
		t.Errorf("observed generation %d; want 2", nm.Status.ObservedGeneration)
	}
}

func TestOnlyTheNewestPodOfThisJobAnswers(t *testing.T) {
	e := newEnv(t, readyProvider(), networkMap())
	e.reconcile(e.nr, "nm")
	ok := refsResult(`{"networks":{"network-1":0,"dvportgroup-7":0}}`)

	// A pod of an expired Job of the same name carries another UID.
	stale := e.resultPod(nmJob, ok)
	stale.Name = "stale-pod"
	stale.Labels[controllerUIDLabel] = "uid-of-an-expired-job"
	e.addPod(stale)
	e.reconcile(e.nr, "nm")
	checkReady(t, e.networkMap().Status.Conditions, 1, t0, want{metav1.ConditionUnknown, ReasonPending, "the describe-refs Job " + nmJob + " is running"})

	// Two pods of this Job under the legacy labels: the newer one answers.
	older := e.resultPod(nmJob, failResult("Unreachable", "timed out"))
	older.Name, older.Labels = "a-pod", map[string]string{legacyJobNameLabel: nmJob, legacyControllerUIDLabel: string(e.job(nmJob).UID)}
	newer := e.resultPod(nmJob, ok)
	newer.Name, newer.Labels = "b-pod", older.Labels
	older.CreationTimestamp = metav1.NewTime(t0.Add(-time.Minute))
	e.addPod(newer)
	e.addPod(older)
	e.reconcile(e.nr, "nm")
	checkReady(t, e.networkMap().Status.Conditions, 1, t0, want{metav1.ConditionTrue, ReasonReady, answered(nmJob) + "every source network exists"})
}

func TestADeletedNetworkMapIsLeftAlone(t *testing.T) {
	nm := networkMap()
	deleted := metav1.NewTime(t0)
	nm.DeletionTimestamp, nm.Finalizers = &deleted, []string{"migration.openova.io/test"}
	e := newEnv(t, readyProvider(), nm)
	e.reconcile(e.nr, "nm")
	e.wantWrites()
	if names := e.jobNames(); len(names) != 0 {
		t.Errorf("jobs %v; want none", names)
	}
	if conds := e.networkMap().Status.Conditions; conds != nil {
		t.Errorf("conditions %+v on a map being deleted; want none", conds)
	}
}

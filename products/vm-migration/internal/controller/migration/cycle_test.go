package migration

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

func blockDev(key int32) string { return jobs.DevicePath(corev1.PersistentVolumeBlock, key) }

// syncWant is the command of a cycle; an empty qualifier copies the disk whole.
func syncWant(cycle int, root, data string) []string {
	disk := func(key int32, q string) string {
		if q == "" {
			return fmt.Sprintf("%d=%s", key, blockDev(key))
		}
		return fmt.Sprintf("%d=%s,%s", key, blockDev(key), q)
	}
	return []string{"sync", "--provider-url", "https://vc.example", "--thumbprint", "AA:BB", "--vm", vmID,
		"--cycle", fmt.Sprint(cycle), "--migration", migName,
		"--disk", disk(rootKey, root), "--disk", disk(dataKey, data)}
}

func diskOf(t *testing.T, m migrationv1alpha1.MachineStatus, key int32) migrationv1alpha1.MachineDisk {
	t.Helper()
	for _, d := range m.Disks {
		if d.Key == key {
			return d
		}
	}
	t.Fatalf("the machine %s holds no disk %d", m.ID, key)
	return migrationv1alpha1.MachineDisk{}
}

// synchronising runs the first copy to a good end and starts the next cycle
// an interval later.
func (h *harness) synchronising(mig string) {
	h.t.Helper()
	h.syncing(mig)
	h.now = h.now.Add(interval)
	h.reconcile(mig)
	if h.job(mig, "c1") == nil {
		h.t.Fatalf("the second cycle did not start; the Jobs are %q", h.jobNames())
	}
}

func TestTheFirstCopyThenASynchronisationEveryInterval(t *testing.T) {
	h := newHarness(t)
	h.install(newWorld())
	h.migration(migName, nil)
	h.copying(migName)
	if got := h.get(migName).Status.Phase; got != migrationv1alpha1.MigrationPhaseRunning {
		t.Errorf("a copying Migration is %s; want Running", got)
	}
	wantCondition(t, h.condition(migName, ready), metav1.ConditionFalse, ReasonProgressing, "the machines are being prepared and copied")
	wantCondition(t, h.condition(migName, lagging), metav1.ConditionFalse, ReasonInSync, "every synchronising machine had a good cycle in time")
	if got, want := workerArgs(t, h.job(migName, "c0")), syncWant(0, "fresh=true", "fresh=true"); !slices.Equal(got, want) {
		t.Errorf("the first copy runs %q; want %q", got, want)
	}
	if l := h.ledger(migName); l.Cycle != 0 || !l.Started || l.Syncs != 0 {
		t.Errorf("the ledger is %+v; want the cycle 0 started", l)
	}

	h.now = h.now.Add(time.Minute)
	synced := h.now
	h.finish(migName, "c0", copied(0, "cid-root-0", "cid-data-0"), true)
	res := h.reconcile(migName)
	m := h.machine(migName, vmID)
	if m.Phase != migrationv1alpha1.MachinePhaseSyncing || m.SyncCount != 1 || m.LastSyncAt == nil || !m.LastSyncAt.Time.Equal(synced) || m.Error != nil {
		t.Errorf("after the first copy the machine is %s, %d syncs, the last at %v, %+v; want Syncing, 1 at %v", m.Phase, m.SyncCount, m.LastSyncAt, m.Error, synced)
	}
	for _, d := range []struct {
		key   int32
		cid   string
		bytes int64
	}{{rootKey, "cid-root-0", 1000}, {dataKey, "cid-data-0", 500}} {
		if got := diskOf(t, m, d.key); got.ChangeID != d.cid || got.CopiedBytes != d.bytes || got.FullResyncs != 0 {
			t.Errorf("the disk %d is %+v; want the change %s and %d bytes", d.key, got, d.cid, d.bytes)
		}
	}
	if res.RequeueAfter != interval {
		t.Errorf("the controller comes back after %s; want the interval %s", res.RequeueAfter, interval)
	}
	wantCondition(t, h.condition(migName, lagging), metav1.ConditionFalse, ReasonInSync, "every synchronising machine had a good cycle in time")

	h.now = synced.Add(interval - time.Second)
	if res := h.reconcile(migName); res.RequeueAfter != time.Second || h.job(migName, "c1") != nil {
		t.Errorf("a second before the interval the Jobs are %q and the controller comes back after %s; want no c1 and 1s", h.jobNames(), res.RequeueAfter)
	}
	h.now = synced.Add(interval)
	h.reconcile(migName)
	c1 := h.job(migName, "c1")
	if c1 == nil {
		t.Fatalf("no synchronisation at the interval; the Jobs are %q", h.jobNames())
	}
	if got, want := workerArgs(t, c1), syncWant(1, "since=cid-root-0", "since=cid-data-0"); !slices.Equal(got, want) {
		t.Errorf("the synchronisation runs %q; want %q", got, want)
	}
	if got := c1.Spec.Template.Labels[jobs.LabelRole]; got != jobs.RoleCopy {
		t.Errorf("the synchronisation has the role %q; want %q", got, jobs.RoleCopy)
	}

	h.settle(migName, 1, true)
	m = h.machine(migName, vmID)
	if root, data := diskOf(t, m, rootKey), diskOf(t, m, dataKey); m.SyncCount != 2 || root.CopiedBytes != 2000 || data.CopiedBytes != 1000 || root.ChangeID != "cid-root-1" {
		t.Errorf("after two cycles the machine has %d syncs, the disks %+v and %+v; want 2 syncs, 2000 and 1000 bytes, the change cid-root-1", m.SyncCount, root, data)
	}
	if got, want := workerArgs(t, h.job(migName, "c2")), syncWant(2, "since=cid-root-1", "since=cid-data-1"); !slices.Equal(got, want) {
		t.Errorf("the third cycle runs %q; want %q", got, want)
	}
}

func TestFailedCyclesInARowHaveALimitPerPhase(t *testing.T) {
	cases := []struct {
		name     string
		syncing  bool
		failures int
		phase    migrationv1alpha1.MachinePhase
	}{
		{"three failed first copies are retried", false, 3, migrationv1alpha1.MachinePhaseInitialCopy},
		{"the fourth failed first copy fails the machine", false, 4, migrationv1alpha1.MachinePhaseFailed},
		{"two failed synchronisations are retried", true, 2, migrationv1alpha1.MachinePhaseSyncing},
		{"the third failed synchronisation fails the machine", true, 3, migrationv1alpha1.MachinePhaseFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.install(newWorld())
			h.migration(migName, nil)
			first, phase := 0, migrationv1alpha1.MachinePhaseInitialCopy
			if tc.syncing {
				h.synchronising(migName)
				first, phase = 1, migrationv1alpha1.MachinePhaseSyncing
			} else {
				h.copying(migName)
			}
			for c := first; c < first+tc.failures; c++ {
				h.settle(migName, c, false)
			}
			last := first + tc.failures - 1
			m := h.machine(migName, vmID)
			if m.Phase != tc.phase {
				t.Fatalf("after %d failed cycles the machine is %s with %+v; want %s", tc.failures, m.Phase, m.Error, tc.phase)
			}
			next := h.job(migName, cycleStep(last+1))
			want := migrationv1alpha1.MachineError{Phase: phase, Message: fmt.Sprintf("the copy cycle %d failed: %s", last, unreachable)}
			if tc.phase != migrationv1alpha1.MachinePhaseFailed {
				if m.Error == nil || *m.Error != want || next == nil {
					t.Errorf("a retried machine has %+v and the Jobs %q; want %+v and the next cycle", m.Error, h.jobNames(), want)
				}
				if l := h.ledger(migName); int(l.Failures) != tc.failures {
					t.Errorf("the ledger counts %d failures; want %d", l.Failures, tc.failures)
				}
				return
			}
			if m.Error == nil || *m.Error != want || next != nil {
				t.Errorf("the failed machine has %+v and the Jobs %q; want %+v and no further cycle", m.Error, h.jobNames(), want)
			}
			mig := h.get(migName)
			if mig.Status.Phase != migrationv1alpha1.MigrationPhaseFailed || mig.Status.CompletedAt == nil || !mig.Status.CompletedAt.Time.Equal(h.now) {
				t.Errorf("the Migration is %s, completed at %v; want Failed at %v", mig.Status.Phase, mig.Status.CompletedAt, h.now)
			}
			wantCondition(t, h.condition(migName, ready), metav1.ConditionFalse, ReasonMachineFailed, "failed machines: "+vmID)
			done := h.now
			h.now = h.now.Add(time.Hour)
			h.reconcile(migName)
			if got := h.get(migName).Status.CompletedAt; got == nil || !got.Time.Equal(done) || h.job(migName, cycleStep(last+1)) != nil {
				t.Errorf("a later pass moved the end to %v or started a cycle (%q); want %v and none", got, h.jobNames(), done)
			}
		})
	}
}

func TestAGoodCycleResetsTheFailuresInARow(t *testing.T) {
	h := newHarness(t)
	h.install(newWorld())
	h.migration(migName, nil)
	h.synchronising(migName)
	h.settle(migName, 1, false)
	h.settle(migName, 2, false)
	if l := h.ledger(migName); l.Failures != 2 || l.LastError != "the copy cycle 2 failed: "+unreachable {
		t.Errorf("the ledger is %+v; want 2 failures, the last of the cycle 2", l)
	}
	h.settle(migName, 3, true)
	if l := h.ledger(migName); l.Failures != 0 || l.LastError != "" || l.Syncs != 2 {
		t.Errorf("after a good cycle the ledger is %+v; want no failure and 2 syncs", l)
	}
	h.settle(migName, 4, false)
	h.settle(migName, 5, false)
	if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseSyncing {
		t.Errorf("two failures after a good cycle left the machine %s with %+v; want Syncing", m.Phase, m.Error)
	}
	h.settle(migName, 6, false)
	if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseFailed {
		t.Errorf("the third failure in a row left the machine %s; want Failed", m.Phase)
	}
}

// TestACopyThatDidNotEndWellIsNeverRecordedAsDone ends the cycle in hand in
// each way that is not a whole copy: the cycle counts as failed, the machine
// keeps the change identifiers of its last good cycle, and the snapshot the
// copy may have left is removed.
func TestACopyThatDidNotEndWellIsNeverRecordedAsDone(t *testing.T) {
	cases := []struct {
		name    string
		cycle   int
		end     func(h *harness, cycle int)
		want    string
		cleanup bool
	}{
		{"the copy reported a failure", 0, func(h *harness, c int) { h.finish(migName, cycleStep(c), notCopied(c), false) }, unreachable, false},
		{"the Job failed although its pod reported success", 0, func(h *harness, c int) {
			h.finish(migName, cycleStep(c), copied(c, "cid-root-x", "cid-data-x"), false)
		}, "the Job %s failed although its pod reported success", true},
		{"the Job failed without a pod", 0, func(h *harness, c int) { h.finish(migName, cycleStep(c), nil, false) },
			"the Job %s gave no result: no result: no pod", true},
		{"the copy missed the change of a disk", 0, func(h *harness, c int) {
			h.finish(migName, cycleStep(c), copied(c, "cid-root-x", ""), true)
		}, "the copy reported success without the change identifier of the disk 2001", true},
		{"the Job is gone", 0, func(h *harness, c int) { h.del(h.job(migName, cycleStep(c))) }, "the Job %s is gone", true},
		{"a synchronisation missed the change of a disk", 1, func(h *harness, c int) {
			h.finish(migName, cycleStep(c), copied(c, "", "cid-data-x"), true)
		}, "the copy reported success without the change identifier of the disk 2000", true},
		{"a synchronisation Job failed although its pod reported success", 1, func(h *harness, c int) {
			h.finish(migName, cycleStep(c), copied(c, "cid-root-x", "cid-data-x"), false)
		}, "the Job %s failed although its pod reported success", true},
		{"a synchronisation Job is gone", 1, func(h *harness, c int) { h.del(h.job(migName, cycleStep(c))) }, "the Job %s is gone", true},
		{"a pod left by an expired Job of the same name gives no answer", 0, func(h *harness, c int) {
			name := h.jobName(migName, cycleStep(c))
			h.create(&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: name + "-old", Labels: map[string]string{
					"batch.kubernetes.io/job-name": name, "batch.kubernetes.io/controller-uid": "uid-old",
					"job-name": name, "controller-uid": "uid-old",
				}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: jobs.Container, Image: workerImg}}},
				Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
					Name:  jobs.Container,
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: encoded(h.t, *copied(c, "cid-root-x", "cid-data-x"))}},
				}}},
			})
			h.finish(migName, cycleStep(c), nil, false)
		}, "the Job %s gave no result: no result: no pod", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.install(newWorld())
			h.migration(migName, nil)
			// A first copy that did not end well left the volume written in
			// part: the next one writes every byte.
			phase, root, data, bytes := migrationv1alpha1.MachinePhaseInitialCopy, "", "", int64(0)
			next := []string{"", ""}
			if tc.cycle == 0 {
				h.copying(migName)
			} else {
				h.synchronising(migName)
				phase, root, data, bytes = migrationv1alpha1.MachinePhaseSyncing, "cid-root-0", "cid-data-0", 1000
				next = []string{"since=cid-root-0", "since=cid-data-0"}
			}
			h.warnings()
			step := cycleStep(tc.cycle)
			job := h.jobName(migName, step)
			tc.end(h, tc.cycle)
			h.reconcile(migName)

			want := tc.want
			if strings.Contains(want, "%s") {
				want = fmt.Sprintf(want, job)
			}
			want = fmt.Sprintf("the copy cycle %d failed: %s", tc.cycle, want)
			m := h.machine(migName, vmID)
			if m.Phase != phase || int(m.SyncCount) != tc.cycle || m.Error == nil || *m.Error != (migrationv1alpha1.MachineError{Phase: phase, Message: want}) {
				t.Errorf("the machine is %s with %d syncs and %+v; want %s with %d and %q", m.Phase, m.SyncCount, m.Error, phase, tc.cycle, want)
			}
			if r, d := diskOf(t, m, rootKey), diskOf(t, m, dataKey); r.ChangeID != root || d.ChangeID != data || r.CopiedBytes != bytes {
				t.Errorf("the disks are %+v and %+v; want the changes %q and %q of the last good cycle", r, d, root, data)
			}
			l := h.ledger(migName)
			if l.Cycle != tc.cycle+1 || l.Failures != 1 || int(l.Syncs) != tc.cycle || l.LastError != want {
				t.Errorf("the ledger is %+v; want the cycle %d, 1 failure, %d syncs and %q", l, tc.cycle+1, tc.cycle, want)
			}
			if tc.cycle > 0 {
				if h.job(migName, cycleStep(tc.cycle+1)) != nil {
					t.Errorf("a failed synchronisation was retried before the interval: %q", h.jobNames())
				}
				h.now = h.now.Add(interval)
				h.reconcile(migName)
			}
			n := h.job(migName, cycleStep(tc.cycle+1))
			if n == nil {
				t.Fatalf("no next cycle; the Jobs are %q", h.jobNames())
			}
			if got, want := workerArgs(t, n), syncWant(tc.cycle+1, next[0], next[1]); !slices.Equal(got, want) {
				t.Errorf("the next cycle runs %q; want %q", got, want)
			}
			cleanup := h.job(migName, fmt.Sprintf("r%d", tc.cycle))
			if (cleanup != nil) != tc.cleanup {
				t.Errorf("the snapshot removal Job is there: %v; want %v", cleanup != nil, tc.cleanup)
			}
			if got, want := h.warnings(), map[bool]int{true: 1}[tc.cleanup]; got != want {
				t.Errorf("%d SnapshotLeftBehind warnings; want %d", got, want)
			}
		})
	}
}

func leftBehind(cycle int) *result.Result {
	r := copied(cycle, "cid-root-0", "cid-data-0")
	removed := false
	r.SnapshotRemoved = &removed
	return r
}

func TestASnapshotLeftBehindIsRemovedOnce(t *testing.T) {
	cases := []struct {
		name  string
		stale int
		want  string
	}{
		{"older than the default", 0, "120"},
		{"older than the configured age", 45, "45"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.StaleAfterMinutes = tc.stale
			h.install(newWorld())
			h.migration(migName, nil)
			h.copying(migName)
			h.warnings()
			h.finish(migName, "c0", leftBehind(0), true)
			h.reconcile(migName)
			if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseSyncing || m.SyncCount != 1 {
				t.Errorf("a good copy that left its snapshot is %s with %d syncs; want Syncing with 1", m.Phase, m.SyncCount)
			}
			r := h.job(migName, "r0")
			if r == nil {
				t.Fatalf("no removal of the snapshot; the Jobs are %q", h.jobNames())
			}
			want := []string{"remove-stale-snapshots", "--provider-url", "https://vc.example", "--thumbprint", "AA:BB",
				"--vm", vmID, "--migration", migName, "--older-than-minutes", tc.want}
			if got := workerArgs(t, r); !slices.Equal(got, want) {
				t.Errorf("the removal runs %q; want %q", got, want)
			}
			if got := r.Spec.Template.Labels[jobs.LabelRole]; got != jobs.RoleSource {
				t.Errorf("the removal has the role %q; want %q", got, jobs.RoleSource)
			}
			if n := h.warnings(); n != 1 {
				t.Errorf("%d SnapshotLeftBehind warnings; want 1", n)
			}
			h.reconcile(migName)
			h.wantJobs(migName, "c0", "r0")
			if n := h.warnings(); n != 0 {
				t.Errorf("a restart warned %d more times; want none", n)
			}
		})
	}
}

func TestAFullResyncIsCountedOnlyOverAnEarlierCopy(t *testing.T) {
	cases := []struct {
		name  string
		cycle int
		want  int32
	}{
		{"the first copy is whole by nature", 0, 0},
		{"a synchronisation that copied a disk whole", 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.install(newWorld())
			h.migration(migName, nil)
			if tc.cycle == 0 {
				h.copying(migName)
			} else {
				h.synchronising(migName)
			}
			r := copied(tc.cycle, "cid-root-x", "cid-data-x")
			r.Disks[0].FullResync = true
			h.finish(migName, cycleStep(tc.cycle), r, true)
			h.reconcile(migName)
			m := h.machine(migName, vmID)
			if got := diskOf(t, m, rootKey).FullResyncs; got != tc.want {
				t.Errorf("the root disk counts %d full resyncs; want %d", got, tc.want)
			}
			if got := diskOf(t, m, dataKey).FullResyncs; got != 0 {
				t.Errorf("the data disk counts %d full resyncs; want 0", got)
			}
		})
	}
}

func TestARestartResumesAndNeverStartsASecondCopy(t *testing.T) {
	cases := []struct {
		name  string
		run   func(t *testing.T, h *harness)
		phase migrationv1alpha1.MachinePhase
		steps []string
	}{
		{"while the first copy runs", func(_ *testing.T, h *harness) {
			h.copying(migName)
			h.reconcile(migName)
			h.reconcile(migName)
		}, migrationv1alpha1.MachinePhaseInitialCopy, []string{"c0"}},
		{"while a synchronisation runs", func(_ *testing.T, h *harness) {
			h.synchronising(migName)
			h.reconcile(migName)
			h.now = h.now.Add(interval)
			h.reconcile(migName)
		}, migrationv1alpha1.MachinePhaseSyncing, []string{"c0", "c1"}},
		{"after a good first copy whose status was not written", func(t *testing.T, h *harness) {
			h.copying(migName)
			h.now = h.now.Add(time.Minute)
			h.finish(migName, "c0", copied(0, "cid-root-0", "cid-data-0"), true)
			h.failStatus = 1
			if _, err := h.reconcileErr(migName); err == nil {
				t.Fatal("the pass whose status write was cut gave no error")
			}
			h.failStatus = 0
			if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseInitialCopy {
				t.Fatalf("the cut pass wrote the machine as %s", m.Phase)
			}
			if res := h.reconcile(migName); res.RequeueAfter != interval {
				t.Errorf("the resumed pass comes back after %s; want %s", res.RequeueAfter, interval)
			}
			if m := h.machine(migName, vmID); m.SyncCount != 1 || diskOf(t, m, rootKey).ChangeID != "cid-root-0" {
				t.Errorf("the resumed machine has %d syncs and %+v; want the first copy", m.SyncCount, m.Disks)
			}
		}, migrationv1alpha1.MachinePhaseSyncing, []string{"c0"}},
		{"after the fourth failed first copy whose status was not written", func(t *testing.T, h *harness) {
			h.copying(migName)
			for c := 0; c < 3; c++ {
				h.settle(migName, c, false)
			}
			h.finish(migName, "c3", notCopied(3), false)
			h.failStatus = 1
			if _, err := h.reconcileErr(migName); err == nil {
				t.Fatal("the pass whose status write was cut gave no error")
			}
			h.failStatus = 0
			h.reconcile(migName)
		}, migrationv1alpha1.MachinePhaseFailed, []string{"c0", "c1", "c2", "c3"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.install(newWorld())
			h.migration(migName, nil)
			tc.run(t, h)
			if m := h.machine(migName, vmID); m.Phase != tc.phase {
				t.Errorf("the machine is %s with %+v; want %s", m.Phase, m.Error, tc.phase)
			}
			h.wantJobs(migName, tc.steps...)
		})
	}
}

func TestTheCutover(t *testing.T) {
	cases := []struct {
		name      string
		cutover   time.Duration
		rehearsal bool
		phase     migrationv1alpha1.MachinePhase
		requeue   time.Duration
	}{
		{"a cutover that has passed", 0, false, migrationv1alpha1.MachinePhaseFencing, 0},
		{"a cutover at this very moment", time.Minute, false, migrationv1alpha1.MachinePhaseFencing, 0},
		{"a cutover to come", 6 * time.Minute, false, migrationv1alpha1.MachinePhaseSyncing, 5 * time.Minute},
		{"a rehearsal converts its first copy and awaits no cutover", 0, true, migrationv1alpha1.MachinePhaseConverting, time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.RehearsalSubnetID = "subnet-r"
			h.install(newWorld())
			h.migration(migName, func(m *migrationv1alpha1.Migration) {
				c := metav1.NewTime(t0.Add(tc.cutover))
				m.Spec.Cutover = &c
				m.Spec.Rehearsal = tc.rehearsal
			})
			h.copying(migName)
			h.now = t0.Add(time.Minute)
			h.finish(migName, "c0", copied(0, "cid-root-0", "cid-data-0"), true)
			res := h.reconcile(migName)
			if m := h.machine(migName, vmID); m.Phase != tc.phase {
				t.Fatalf("the machine is %s with %+v; want %s", m.Phase, m.Error, tc.phase)
			}
			if tc.requeue != 0 && res.RequeueAfter != tc.requeue {
				t.Errorf("the controller comes back after %s; want %s", res.RequeueAfter, tc.requeue)
			}
			switch {
			case tc.rehearsal:
				h.now = h.now.Add(interval)
				h.reconcile(migName)
				h.wantJobs(migName, "c0", "convert")
				return
			case tc.phase == migrationv1alpha1.MachinePhaseSyncing:
				h.now = t0.Add(tc.cutover)
				h.reconcile(migName)
				if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseFencing {
					t.Errorf("at the cutover the machine is %s; want Fencing", m.Phase)
				}
			}
			if got := h.get(migName).Status.Phase; got != migrationv1alpha1.MigrationPhaseCuttingOver {
				t.Errorf("the Migration is %s; want CuttingOver", got)
			}
			wantCondition(t, h.condition(migName, ready), metav1.ConditionFalse, ReasonCuttingOver, "the machines are being cut over")
			h.now = h.now.Add(2 * interval)
			h.reconcile(migName)
			h.wantJobs(migName, "c0", "fence")

			// A Migration that cuts over is still moved: a machine
			// added to its plan is taken in, and the Migration stays
			// CuttingOver while the first machine is cut over.
			plan := &migrationv1alpha1.MigrationPlan{}
			if err := h.c.Get(h.ctx, client.ObjectKey{Namespace: testNS, Name: planName}, plan); err != nil {
				t.Fatal(err)
			}
			plan.Spec.VMs = append(plan.Spec.VMs, migrationv1alpha1.PlanVM{ID: "vm-2", Name: "db", Flavor: "s6.large.2"})
			facts := *plan.Status.VMs[0].DeepCopy()
			facts.ID, facts.Name = "vm-2", "db"
			plan.Status.VMs = append(plan.Status.VMs, facts)
			h.update(plan)
			h.reconcile(migName)
			if m := h.machine(migName, "vm-2"); m.Phase != migrationv1alpha1.MachinePhasePending || m.Error != nil {
				t.Errorf("the added machine is %s with %+v; want Pending", m.Phase, m.Error)
			}
			if got := h.machineIDs(migName); !slices.Equal(got, []string{vmID, "vm-2"}) {
				t.Errorf("the machines are %v; want [%s vm-2]", got, vmID)
			}
			if got := h.get(migName).Status.Phase; got != migrationv1alpha1.MigrationPhaseCuttingOver {
				t.Errorf("with a machine added the Migration is %s; want CuttingOver", got)
			}
			wantCondition(t, h.condition(migName, ready), metav1.ConditionFalse, ReasonCuttingOver, "the machines are being cut over")
		})
	}
}

func TestTheLagAlarm(t *testing.T) {
	cases := []struct {
		name     string
		interval int32
		factor   int32
		age      time.Duration
		overdue  string
		requeue  time.Duration
	}{
		{"a good cycle at the limit is in time", 10, 0, 30 * time.Minute, "", time.Second},
		{"a second past the limit is overdue", 10, 0, 30*time.Minute + time.Second, "30m0s", 0},
		{"the declared factor sets the limit", 10, 5, 31 * time.Minute, "", 19*time.Minute + time.Second},
		{"past the declared factor", 10, 5, 50*time.Minute + time.Second, "50m0s", 0},
		{"the default interval is an hour", 0, 0, 3 * time.Hour, "", time.Second},
		{"past three default intervals", 0, 0, 3*time.Hour + time.Second, "3h0m0s", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			w := newWorld()
			w.plan.Spec.Warm = &migrationv1alpha1.WarmSettings{PrecopyIntervalMinutes: tc.interval, LagAlarmFactor: tc.factor}
			h.install(w)
			h.migration(migName, nil)
			h.copying(migName)
			synced := t0.Add(time.Minute)
			h.now = synced
			h.finish(migName, "c0", copied(0, "cid-root-0", "cid-data-0"), true)
			h.reconcile(migName)
			h.now = synced.Add(tc.age)
			res := h.reconcile(migName)
			if tc.overdue == "" {
				wantCondition(t, h.condition(migName, lagging), metav1.ConditionFalse, ReasonInSync, "every synchronising machine had a good cycle in time")
			} else {
				wantCondition(t, h.condition(migName, lagging), metav1.ConditionTrue, ReasonCycleOverdue, "no good cycle for more than "+tc.overdue+": "+vmID)
			}
			if tc.requeue != 0 && res.RequeueAfter != tc.requeue {
				t.Errorf("the controller comes back after %s; want %s", res.RequeueAfter, tc.requeue)
			}
		})
	}
}

type decoy struct {
	unlabelled           bool
	host, role, provider string
	done                 bool
}

// decoy makes a Job of another Migration that holds two disks.
func (h *harness) decoy(d decoy) {
	h.t.Helper()
	labels := map[string]string{jobs.LabelHost: d.host}
	if !d.unlabelled {
		labels[jobs.LabelMigration] = "other"
	}
	var volumes []corev1.Volume
	for _, k := range []int32{rootKey, dataKey} {
		volumes = append(volumes, corev1.Volume{Name: fmt.Sprintf("disk-%d", k), VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: jobs.ClaimName("other/vm-9", k)},
		}})
	}
	j := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "decoy", Labels: labels},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{jobs.LabelRole: d.role, jobs.LabelProvider: d.provider}},
			Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers:    []corev1.Container{{Name: jobs.Container, Image: workerImg}},
				Volumes:       volumes,
			},
		}},
	}
	h.create(j)
	if d.done {
		j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		h.status(j)
	}
}

func TestTheLimitsOfTheProviderAdmitACopy(t *testing.T) {
	running := decoy{host: provName, role: jobs.RoleCopy, provider: provName}
	with := func(f func(*decoy)) *decoy {
		d := running
		f(&d)
		return &d
	}
	cases := []struct {
		name     string
		limits   *migrationv1alpha1.SourceLimits
		decoy    *decoy
		admitted bool
	}{
		{"an idle host admits the copy", nil, nil, true},
		{"a machine with more disks than a host takes runs alone", &migrationv1alpha1.SourceLimits{ConnectionsPerHost: 1}, nil, true},
		{"a running copy of the provider holds the connections of its host", nil, &running, false},
		{"more connections per host admit it", &migrationv1alpha1.SourceLimits{ConnectionsPerHost: 4}, &running, true},
		{"a finished copy holds none", nil, with(func(d *decoy) { d.done = true }), true},
		{"a Job of another role holds none", nil, with(func(d *decoy) { d.role = jobs.RoleSource }), true},
		{"a copy from another provider holds none", nil, with(func(d *decoy) { d.provider = "other" }), true},
		{"a Job of no Migration is not seen", nil, with(func(d *decoy) { d.unlabelled = true }), true},
		{"a copy on another host holds no connection of this one", nil, with(func(d *decoy) { d.host = "other" }), true},
		{"but counts against the machines in flight", &migrationv1alpha1.SourceLimits{MachinesInFlight: 1}, with(func(d *decoy) { d.host = "other" }), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			w := newWorld()
			w.provider.Spec.Limits = tc.limits
			h.install(w)
			if tc.decoy != nil {
				h.decoy(*tc.decoy)
			}
			h.migration(migName, nil)
			h.reconcile(migName)
			h.apply(migName, "")
			res := h.reconcile(migName)
			if got := h.job(migName, "c0") != nil; got != tc.admitted {
				t.Errorf("the copy started: %v; want %v (the Jobs %q)", got, tc.admitted, h.jobNames())
			}
			if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseInitialCopy {
				t.Errorf("the machine is %s with %+v; want InitialCopy", m.Phase, m.Error)
			}
			if !tc.admitted && res.RequeueAfter != waitPoll {
				t.Errorf("a refused copy comes back after %s; want %s", res.RequeueAfter, waitPoll)
			}
		})
	}
}

func TestTheLimitsOfTheProviderHoldTheSecondMachine(t *testing.T) {
	cases := []struct {
		name     string
		limits   *migrationv1alpha1.SourceLimits
		admitted bool
	}{
		{"the default limits hold the second machine of the host", nil, false},
		{"four connections per host admit both", &migrationv1alpha1.SourceLimits{ConnectionsPerHost: 4}, true},
		{"three connections per host hold the second", &migrationv1alpha1.SourceLimits{ConnectionsPerHost: 3}, false},
		{"one machine in flight holds the second", &migrationv1alpha1.SourceLimits{MachinesInFlight: 1, ConnectionsPerHost: 4}, false},
		{"two machines in flight admit both", &migrationv1alpha1.SourceLimits{MachinesInFlight: 2, ConnectionsPerHost: 4}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			w := newWorld()
			twoMachines(w)
			w.provider.Spec.Limits = tc.limits
			h.install(w)
			h.migration(migName, nil)
			h.reconcile(migName)
			h.apply(migName, "")
			h.applyMachine(migName, "vm-2")
			res := h.reconcile(migName)
			second := jobs.JobName(migName+"/vm-2", "c0")
			started := func() bool {
				return h.c.Get(h.ctx, client.ObjectKey{Namespace: testNS, Name: second}, &batchv1.Job{}) == nil
			}
			if h.job(migName, "c0") == nil || started() != tc.admitted {
				t.Fatalf("the Jobs are %q; want the first machine copying and the second: %v", h.jobNames(), tc.admitted)
			}
			if tc.admitted {
				return
			}
			if res.RequeueAfter != waitPoll || h.machine(migName, "vm-2").Phase != migrationv1alpha1.MachinePhaseInitialCopy {
				t.Errorf("the held machine is %s and the controller comes back after %s; want InitialCopy and %s",
					h.machine(migName, "vm-2").Phase, res.RequeueAfter, waitPoll)
			}
			h.finish(migName, "c0", copied(0, "cid-root-0", "cid-data-0"), true)
			h.reconcile(migName)
			if !started() {
				t.Errorf("the end of the first copy did not admit the second; the Jobs are %q", h.jobNames())
			}
		})
	}
}

func (h *harness) plan() *migrationv1alpha1.MigrationPlan {
	h.t.Helper()
	plan := &migrationv1alpha1.MigrationPlan{}
	if err := h.c.Get(h.ctx, client.ObjectKey{Namespace: testNS, Name: planName}, plan); err != nil {
		h.t.Fatal(err)
	}
	return plan
}

// TestAPlanValidatedAgainHoldsItsCopyingMachines validates the plan again
// while its machine copies: the plan then lists no facts and is not Ready,
// and the machine waits as it is. It goes on once the plan is Ready again and
// lists it, and fails when the plan no longer lists it or is gone.
func TestAPlanValidatedAgainHoldsItsCopyingMachines(t *testing.T) {
	synchronising := func(h *harness, mig string) {
		h.syncing(mig)
		h.now = h.now.Add(interval)
		h.reconcile(mig)
	}
	phases := []struct {
		name  string
		start func(h *harness, mig string)
		phase migrationv1alpha1.MachinePhase
		cycle int
		steps []string
	}{
		{"a machine in its first copy", (*harness).copying, migrationv1alpha1.MachinePhaseInitialCopy, 0, []string{"c0"}},
		{"a synchronising machine", synchronising, migrationv1alpha1.MachinePhaseSyncing, 1, []string{"c0", "c1"}},
	}
	ends := []string{"Ready again with the machine", "Ready again without the machine", "the plan is removed"}
	for _, ph := range phases {
		for _, end := range ends {
			t.Run(ph.name+", "+end, func(t *testing.T) {
				h := newHarness(t)
				h.install(newWorld())
				h.migration(migName, nil)
				ph.start(h, migName)
				before := *h.ledger(migName)

				plan := h.plan()
				saved := plan.DeepCopy()
				plan.Status.VMs = nil
				plan.Status.Conditions = []metav1.Condition{{
					Type: ready, Status: metav1.ConditionUnknown, Reason: "Validating", ObservedGeneration: 1,
					LastTransitionTime: metav1.NewTime(h.now),
				}}
				h.update(plan)
				h.now = h.now.Add(interval)
				res := h.reconcile(migName)
				if m := h.machine(migName, vmID); m.Phase != ph.phase || m.Error != nil {
					t.Fatalf("while the plan is validated the machine is %s with %+v; want %s", m.Phase, m.Error, ph.phase)
				}
				h.wantJobs(migName, ph.steps...)
				l := h.ledger(migName)
				if l.Cycle != before.Cycle || l.Syncs != before.Syncs || l.Failures != before.Failures ||
					l.Started != before.Started || l.Job != before.Job || l.Seen != before.Seen || l.LastError != before.LastError {
					t.Errorf("while the plan is validated the ledger became %+v; want %+v", l, before)
				}
				wantCondition(t, h.condition(migName, ready), metav1.ConditionFalse, ReasonPlanNotReady,
					`the plan "plan" is being validated, or it, its provider or a map is not ready: the machines wait`)
				if res.RequeueAfter != waitPoll {
					t.Errorf("while the plan is validated the controller comes back after %s; want %s", res.RequeueAfter, waitPoll)
				}

				switch end {
				case ends[0]:
					plan = h.plan()
					plan.Spec, plan.Status = saved.Spec, saved.Status
					h.update(plan)
					h.settle(migName, ph.cycle, true)
					if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseSyncing || int(m.SyncCount) != ph.cycle+1 || m.Error != nil {
						t.Errorf("with the plan Ready again the machine is %s with %d syncs and %+v; want Syncing with %d", m.Phase, m.SyncCount, m.Error, ph.cycle+1)
					}
					n := h.job(migName, cycleStep(ph.cycle+1))
					if n == nil {
						t.Fatalf("with the plan Ready again no next cycle started; the Jobs are %q", h.jobNames())
					}
					want := syncWant(ph.cycle+1, fmt.Sprintf("since=cid-root-%d", ph.cycle), fmt.Sprintf("since=cid-data-%d", ph.cycle))
					if got := workerArgs(t, n); !slices.Equal(got, want) {
						t.Errorf("the next cycle runs %q; want %q", got, want)
					}
				case ends[1]:
					plan = h.plan()
					plan.Spec, plan.Status = saved.Spec, saved.Status
					plan.Spec.VMs[0].ID, plan.Spec.VMs[0].Name = "vm-2", "db"
					plan.Status.VMs[0].ID, plan.Status.VMs[0].Name = "vm-2", "db"
					h.update(plan)
					h.reconcile(migName)
					want := migrationv1alpha1.MachineError{Phase: ph.phase, Message: "the plan does not list the machine"}
					if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseFailed || m.Error == nil || *m.Error != want {
						t.Errorf("the machine the plan dropped is %s with %+v; want Failed with %+v", m.Phase, m.Error, want)
					}
					if m := h.machine(migName, "vm-2"); m.Phase != migrationv1alpha1.MachinePhasePending || m.Error != nil {
						t.Errorf("the machine the plan lists now is %s with %+v; want Pending", m.Phase, m.Error)
					}
					if got := h.machineIDs(migName); !slices.Equal(got, []string{vmID, "vm-2"}) {
						t.Errorf("the machines are %v; want [%s vm-2]", got, vmID)
					}
					if got := h.get(migName).Status.Phase; got != migrationv1alpha1.MigrationPhaseRunning {
						t.Errorf("the Migration is %s; want Running", got)
					}
					wantCondition(t, h.condition(migName, ready), metav1.ConditionFalse, ReasonMachineFailed, "failed machines: "+vmID)
				default:
					h.del(h.plan())
					h.reconcile(migName)
					want := migrationv1alpha1.MachineError{Phase: ph.phase, Message: `the plan "plan" is gone`}
					if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseFailed || m.Error == nil || *m.Error != want {
						t.Errorf("without its plan the machine is %s with %+v; want Failed with %+v", m.Phase, m.Error, want)
					}
					if got := h.get(migName).Status.Phase; got != migrationv1alpha1.MigrationPhaseFailed {
						t.Errorf("the Migration is %s; want Failed", got)
					}
					wantCondition(t, h.condition(migName, ready), metav1.ConditionFalse, ReasonPlanNotFound, `the plan "plan" is not found`)
				}
			})
		}
	}
}

// TestAStartIsRecordedBeforeItsJob cuts the controller between the record of
// a cycle's start in the ledger and its Job, in both orders: the cycle in hand
// is made again under its own name and number, never as a new cycle, and a
// Job made again copies whole, as the first may have written the volume.
func TestAStartIsRecordedBeforeItsJob(t *testing.T) {
	cut := func(t *testing.T, h *harness) {
		t.Helper()
		if _, err := h.reconcileErr(migName); !errors.Is(err, errCut) {
			t.Fatalf("the cut pass returned %v; want the cut", err)
		}
		h.cutPatch, h.failCreate = 0, 0
	}
	landed := func(t *testing.T) *harness {
		h := newHarness(t)
		h.install(newWorld())
		h.migration(migName, nil)
		h.reconcile(migName)
		h.apply(migName, "")
		return h
	}
	c0 := func(h *harness) string { return h.jobName(migName, "c0") }
	wantLedger := func(t *testing.T, h *harness, cycle int, started bool, job string, seen bool) {
		t.Helper()
		if l := h.ledger(migName); l.Cycle != cycle || l.Started != started || l.Job != job || l.Seen != seen || l.Failures != 0 {
			t.Errorf("the ledger is %+v; want the cycle %d, started %v, the Job %q, seen %v and no failure", l, cycle, started, job, seen)
		}
	}
	wantArgs := func(t *testing.T, h *harness, step string, want []string) {
		t.Helper()
		j := h.job(migName, step)
		if j == nil {
			t.Fatalf("the Job of %s is not there; the Jobs are %q", step, h.jobNames())
		}
		if got := workerArgs(t, j); !slices.Equal(got, want) {
			t.Errorf("the Job of %s runs %q; want %q", step, got, want)
		}
	}

	t.Run("the record of the start is cut", func(t *testing.T) {
		h := landed(t)
		h.cutPatch = 1
		cut(t, h)
		h.wantJobs(migName)
		wantLedger(t, h, 0, false, "", false)
		h.reconcile(migName)
		h.wantJobs(migName, "c0")
		wantLedger(t, h, 0, true, c0(h), true)
		wantArgs(t, h, "c0", syncWant(0, "fresh=true", "fresh=true"))
	})
	t.Run("the Job is cut after the record of its start", func(t *testing.T) {
		h := landed(t)
		h.failCreate = 1
		cut(t, h)
		h.wantJobs(migName)
		wantLedger(t, h, 0, true, c0(h), false)
		h.reconcile(migName)
		h.wantJobs(migName, "c0")
		wantLedger(t, h, 0, true, c0(h), true)
		wantArgs(t, h, "c0", syncWant(0, "", ""))
		if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseInitialCopy || m.Error != nil {
			t.Errorf("the machine is %s with %+v; want InitialCopy", m.Phase, m.Error)
		}
	})
	t.Run("the record of the made Job is cut", func(t *testing.T) {
		h := landed(t)
		h.cutPatch = 2
		cut(t, h)
		h.wantJobs(migName, "c0")
		wantLedger(t, h, 0, true, c0(h), false)
		h.reconcile(migName)
		h.wantJobs(migName, "c0")
		wantLedger(t, h, 0, true, c0(h), true)
		wantArgs(t, h, "c0", syncWant(0, "fresh=true", "fresh=true"))
	})
	t.Run("the Job whose record is cut is gone", func(t *testing.T) {
		h := landed(t)
		h.cutPatch = 2
		cut(t, h)
		h.del(h.job(migName, "c0"))
		h.reconcile(migName)
		h.wantJobs(migName, "c0")
		wantLedger(t, h, 0, true, c0(h), true)
		wantArgs(t, h, "c0", syncWant(0, "", ""))
		if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseInitialCopy || m.Error != nil {
			t.Errorf("the machine is %s with %+v; want InitialCopy", m.Phase, m.Error)
		}
	})
	t.Run("a Job found without the record of its start", func(t *testing.T) {
		h := landed(t)
		h.reconcile(migName)
		pvc := h.claim(migName, rootKey)
		pvc.Annotations[ledgerAnnotation] = `{"cycle":0}`
		h.update(pvc)
		h.reconcile(migName)
		wantLedger(t, h, 0, true, c0(h), true)
		h.del(h.job(migName, "c0"))
		h.reconcile(migName)
		want := fmt.Sprintf("the copy cycle 0 failed: the Job %s is gone", c0(h))
		if m := h.machine(migName, vmID); m.Error == nil || m.Error.Message != want {
			t.Errorf("the machine has %+v; want %q", m.Error, want)
		}
		if l := h.ledger(migName); l.Cycle != 1 || l.Failures != 1 {
			t.Errorf("the ledger is %+v; want the cycle 1 and 1 failure", l)
		}
		wantArgs(t, h, "c1", syncWant(1, "", ""))
	})
	t.Run("the Job of a synchronisation is cut after the record of its start", func(t *testing.T) {
		h := newHarness(t)
		h.install(newWorld())
		h.migration(migName, nil)
		h.syncing(migName)
		h.now = h.now.Add(interval)
		h.failCreate = 1
		cut(t, h)
		h.wantJobs(migName, "c0")
		c1 := h.jobName(migName, "c1")
		wantLedger(t, h, 1, true, c1, false)
		h.reconcile(migName)
		h.wantJobs(migName, "c0", "c1")
		wantLedger(t, h, 1, true, c1, true)
		wantArgs(t, h, "c1", syncWant(1, "since=cid-root-0", "since=cid-data-0"))
	})
}

// TestAFailedNewestCycleDoesNotAwaitTheCutover fails the cycle in hand once
// the cutover has passed: the machine synchronises again, and awaits the
// cutover only after a good cycle, or fails by the limit of failed cycles.
func TestAFailedNewestCycleDoesNotAwaitTheCutover(t *testing.T) {
	for _, good := range []bool{true, false} {
		name := map[bool]string{true: "a good cycle after the failure", false: "failed cycles up to the limit"}[good]
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.install(newWorld())
			h.migration(migName, func(m *migrationv1alpha1.Migration) {
				c := metav1.NewTime(t0.Add(15 * time.Minute))
				m.Spec.Cutover = &c
			})
			h.copying(migName)
			h.now = t0.Add(time.Minute)
			h.finish(migName, "c0", copied(0, "cid-root-0", "cid-data-0"), true)
			h.reconcile(migName)
			h.now = t0.Add(11 * time.Minute)
			h.reconcile(migName)
			if h.job(migName, "c1") == nil {
				t.Fatalf("the second cycle did not start; the Jobs are %q", h.jobNames())
			}
			h.now = t0.Add(16 * time.Minute)
			h.finish(migName, "c1", notCopied(1), false)
			res := h.reconcile(migName)
			failed := "the copy cycle 1 failed: " + unreachable
			if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseSyncing || m.Error == nil || m.Error.Message != failed {
				t.Fatalf("after a failed cycle past the cutover the machine is %s with %+v; want Syncing with %q", m.Phase, m.Error, failed)
			}
			if got := h.get(migName).Status.Phase; got != migrationv1alpha1.MigrationPhaseRunning {
				t.Errorf("the Migration is %s; want Running", got)
			}
			if res.RequeueAfter != interval {
				t.Errorf("the controller comes back after %s; want %s", res.RequeueAfter, interval)
			}
			h.now = t0.Add(26 * time.Minute)
			h.reconcile(migName)
			n := h.job(migName, "c2")
			if n == nil {
				t.Fatalf("no synchronisation after the failed cycle; the Jobs are %q", h.jobNames())
			}
			if got, want := workerArgs(t, n), syncWant(2, "since=cid-root-0", "since=cid-data-0"); !slices.Equal(got, want) {
				t.Errorf("the cycle after the failure runs %q; want %q", got, want)
			}

			if good {
				h.settle(migName, 2, true)
				if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseFencing || m.Error != nil {
					t.Fatalf("after a good cycle the machine is %s with %+v; want Fencing", m.Phase, m.Error)
				}
				if got := h.get(migName).Status.Phase; got != migrationv1alpha1.MigrationPhaseCuttingOver {
					t.Errorf("the Migration is %s; want CuttingOver", got)
				}
				wantCondition(t, h.condition(migName, ready), metav1.ConditionFalse, ReasonCuttingOver, "the machines are being cut over")
				// A machine that is cut over makes no copy cycle and raises
				// no lag while its fence runs.
				h.now = h.now.Add(4 * interval)
				h.reconcile(migName)
				wantCondition(t, h.condition(migName, lagging), metav1.ConditionFalse, ReasonInSync, "every synchronising machine had a good cycle in time")
				h.wantJobs(migName, "c0", "c1", "c2", "fence")
				return
			}
			h.settle(migName, 2, false)
			h.settle(migName, 3, false)
			want := migrationv1alpha1.MachineError{Phase: migrationv1alpha1.MachinePhaseSyncing, Message: "the copy cycle 3 failed: " + unreachable}
			if m := h.machine(migName, vmID); m.Phase != migrationv1alpha1.MachinePhaseFailed || m.Error == nil || *m.Error != want {
				t.Errorf("after %d failed cycles the machine is %s with %+v; want Failed with %+v", maxCycleFailures, m.Phase, m.Error, want)
			}
			if got := h.get(migName).Status.Phase; got != migrationv1alpha1.MigrationPhaseFailed {
				t.Errorf("the Migration is %s; want Failed", got)
			}
		})
	}
}

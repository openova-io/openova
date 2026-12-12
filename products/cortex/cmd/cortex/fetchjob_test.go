package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/cortex/internal/ingest/connector"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

const runID = "0b7c9e2a-1111-4222-8333-444455556666"

// memRuns holds one run the way the store moves it.
type memRuns struct {
	run    store.SyncRun
	reason string
	gone   bool // the source was removed, and its run with it
}

func (m *memRuns) SyncRun(context.Context, string) (store.SyncRun, error) {
	if m.gone {
		return store.SyncRun{}, store.ErrNotFound
	}
	return m.run, nil
}
func (m *memRuns) BeginRun(_ context.Context, _, job string, within time.Duration) (bool, error) {
	if m.gone || m.run.State != "requested" {
		return false, nil
	}
	m.run.State, m.run.JobName, m.run.Deadline = "running", job, time.Now().Add(within)
	return true, nil
}
func (m *memRuns) EndRun(_ context.Context, _, state, reason string) (bool, error) {
	if m.gone || m.run.State != "running" || (state == "timed_out" && time.Now().Before(m.run.Deadline)) {
		return false, nil
	}
	m.run.State, m.reason = state, reason
	return true, nil
}

func newFetchJobs(cfg string) (*fetchJobs, *memRuns, *fake.Clientset) {
	runs := &memRuns{run: store.SyncRun{ID: runID, SourceID: "repo", State: "requested", Connector: "git", Config: []byte(cfg)}}
	kc := fake.NewClientset()
	return &fetchJobs{Kube: kc, Runs: runs, Namespace: "acme-ai", Release: "cortex", Image: "ghcr.io/x/cortex:1",
		ResultsURL: "http://cortex-results.acme-ai.svc:9091/internal/v1/fetch-results", Deadline: 10 * time.Minute,
		Limits: connector.Limits{MaxItems: 10, MaxItemBytes: 1 << 20, MaxBytes: 1 << 24}, CIDRs: []string{"10.42.0.0/16"},
		CPU: "500m", Memory: "256Mi"}, runs, kc
}

func syncJob(step string) store.Job {
	item, _ := json.Marshal(store.SyncItem{RunID: runID, Step: step})
	return store.Job{Kind: "sync", SourceID: "repo", Item: item}
}

// TestSyncStartCreatesTheSandboxedJob: the start step begins the run and creates one Job that
// runs non-root on a read-only root, with no capability, no API token, no host path and no
// credential value, bounded in time and resources, with the result route's projected token.
func TestSyncStartCreatesTheSandboxedJob(t *testing.T) {
	f, runs, kc := newFetchJobs(`{"url":"https://git.example.com/docs.git","ref":"main","paths":["docs/**"],"credential":"docs-reader"}`)
	if err := f.Handle(context.Background(), syncJob("start")); err != nil {
		t.Fatal(err)
	}
	if err := f.Handle(context.Background(), syncJob("start")); err != nil { // a second attempt changes nothing
		t.Fatal(err)
	}
	list, _ := kc.BatchV1().Jobs("acme-ai").List(context.Background(), metav1.ListOptions{})
	if len(list.Items) != 1 || runs.run.State != "running" || runs.run.JobName != list.Items[0].Name {
		t.Fatalf("jobs %d, run %+v: want one Job the run names", len(list.Items), runs.run)
	}
	j := list.Items[0]
	p := j.Spec.Template.Spec
	c := p.Containers[0]
	sc := c.SecurityContext
	switch {
	case j.Name != "cortex-fetch-0b7c9e2a" || p.Containers[0].Command[0] != "/cortex-fetch":
		t.Errorf("job %s command %v", j.Name, c.Command)
	case *j.Spec.BackoffLimit != 0 || *j.Spec.ActiveDeadlineSeconds != 600 || j.Spec.TTLSecondsAfterFinished == nil:
		t.Error("the Job is not bounded in time or not removed")
	case p.AutomountServiceAccountToken == nil || *p.AutomountServiceAccountToken || p.ServiceAccountName != "cortex-fetch":
		t.Error("the Job mounts an API token or runs as another service account")
	case !*sc.RunAsNonRoot || !*sc.ReadOnlyRootFilesystem || *sc.AllowPrivilegeEscalation || len(sc.Capabilities.Add) != 0 || sc.Capabilities.Drop[0] != "ALL":
		t.Error("the container is not non-root, read-only and without capabilities")
	case c.Resources.Limits.Cpu().String() != "500m" || c.Resources.Limits.Memory().String() != "256Mi":
		t.Errorf("limits %v", c.Resources.Limits)
	case p.HostNetwork || p.RestartPolicy != corev1.RestartPolicyNever || j.Spec.Template.Labels["cortex.openova.io/role"] != "fetch":
		t.Error("the pod is on the host network or not labelled for its fence")
	case len(c.Env) != 0 || len(c.EnvFrom) != 0:
		t.Error("the container has an environment")
	}
	for _, v := range p.Volumes {
		switch {
		case v.HostPath != nil || v.Secret != nil:
			t.Errorf("volume %s is a host path or a Secret", v.Name)
		case v.Projected != nil && v.Projected.Sources[0].ServiceAccountToken.Audience != "cortex-internal":
			t.Errorf("the token's audience is %q", v.Projected.Sources[0].ServiceAccountToken.Audience)
		case v.CSI != nil && v.CSI.VolumeAttributes["secretProviderClass"] != "cortex-credential-docs-reader":
			t.Errorf("the credential comes from %v", v.CSI.VolumeAttributes)
		}
	}
	if len(p.Volumes) != 2 {
		t.Errorf("volumes %d, want the token and the credential", len(p.Volumes))
	}
	args := strings.Join(c.Args, " ")
	if !strings.Contains(args, "--credential-file=/var/run/cortex/credential/value") || !strings.Contains(args, "--path=docs/**") ||
		!strings.Contains(args, "--cluster-cidrs=10.42.0.0/16") {
		t.Errorf("args %s", args)
	}
}

// TestSyncStartFailureIsReadable: a Job the cluster does not create fails the run with a
// readable reason, and a block that is not git fails it without a Job.
func TestSyncStartFailureIsReadable(t *testing.T) {
	f, runs, kc := newFetchJobs(`{"url":"https://git.example.com/docs.git","ref":"main"}`)
	kc.PrependReactor("create", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("quota")
	})
	if err := f.Handle(context.Background(), syncJob("start")); err != nil {
		t.Fatal(err)
	}
	if runs.run.State != "failed" || !strings.Contains(runs.reason, "the fetch Job was not created") {
		t.Errorf("run %s %q", runs.run.State, runs.reason)
	}
	f, runs, _ = newFetchJobs(`{"bucket":"x"}`)
	if err := f.Handle(context.Background(), syncJob("start")); err != nil || runs.run.State != "failed" {
		t.Errorf("a block that is not git: %v, run %s", err, runs.run.State)
	}
}

// TestSyncStartOfAWebSource: a web source's Job names the web connector and each page, with no
// git reference, no path and no credential; a web block without a page fails the run without a
// Job, and a connector with no fetch fails it the same way.
func TestSyncStartOfAWebSource(t *testing.T) {
	f, runs, kc := newFetchJobs(`{"urls":["https://docs.example.com/guide","https://docs.example.com/faq"]}`)
	runs.run.Connector = "web"
	if err := f.Handle(context.Background(), syncJob("start")); err != nil {
		t.Fatal(err)
	}
	list, _ := kc.BatchV1().Jobs("acme-ai").List(context.Background(), metav1.ListOptions{})
	if len(list.Items) != 1 || runs.run.State != "running" {
		t.Fatalf("jobs %d, run %s %q: want one Job", len(list.Items), runs.run.State, runs.reason)
	}
	p := list.Items[0].Spec.Template.Spec
	args := strings.Join(p.Containers[0].Args, " ")
	if !strings.HasPrefix(args, "--connector=web --url=https://docs.example.com/guide --url=https://docs.example.com/faq --run=") ||
		strings.Contains(args, "--ref=") || strings.Contains(args, "--path=") || strings.Contains(args, "--credential-file=") || len(p.Volumes) != 1 {
		t.Errorf("args %s, volumes %d: want the web connector, its pages and the token only", args, len(p.Volumes))
	}
	for _, c := range []struct{ connector, cfg, reason string }{
		{"web", `{"urls":[]}`, "not a web block"},
		{"web", `{"url":"https://git.example.com/docs.git"}`, "not a web block"},
		{"upload", `{}`, `the connector "upload" has no fetch`},
	} {
		f, runs, kc := newFetchJobs(c.cfg)
		runs.run.Connector = c.connector
		if err := f.Handle(context.Background(), syncJob("start")); err != nil {
			t.Fatal(err)
		}
		list, _ := kc.BatchV1().Jobs("acme-ai").List(context.Background(), metav1.ListOptions{})
		if len(list.Items) != 0 || runs.run.State != "failed" || !strings.Contains(runs.reason, c.reason) {
			t.Errorf("%s %s: %d Jobs, run %s %q", c.connector, c.cfg, len(list.Items), runs.run.State, runs.reason)
		}
	}
}

// TestSyncStartRefusesALimitThatDoesNotParse: a CPU or memory limit that does not parse fails
// the run with a readable reason and creates no Job: never a Job without a limit.
func TestSyncStartRefusesALimitThatDoesNotParse(t *testing.T) {
	for _, bad := range []struct{ cpu, memory string }{{"lots", "256Mi"}, {"500m", "much"}, {"", "256Mi"}} {
		f, runs, kc := newFetchJobs(`{"url":"https://git.example.com/docs.git","ref":"main"}`)
		f.CPU, f.Memory = bad.cpu, bad.memory
		if err := f.Handle(context.Background(), syncJob("start")); err != nil {
			t.Fatal(err)
		}
		list, _ := kc.BatchV1().Jobs("acme-ai").List(context.Background(), metav1.ListOptions{})
		if len(list.Items) != 0 || runs.run.State != "failed" || !strings.Contains(runs.reason, "the fetch Job has no limits") {
			t.Errorf("cpu %q memory %q: %d Jobs, run %s %q; want no Job and a failed run", bad.cpu, bad.memory, len(list.Items), runs.run.State, runs.reason)
		}
	}
}

// TestSyncOfARemovedSource: the run of a removed source went with it: its start creates no Job,
// and its check ends without touching the Job, which ends at its own deadline.
func TestSyncOfARemovedSource(t *testing.T) {
	const cfg = `{"url":"https://git.example.com/docs.git","ref":"main"}`
	count := func(kc *fake.Clientset) int {
		list, _ := kc.BatchV1().Jobs("acme-ai").List(context.Background(), metav1.ListOptions{})
		return len(list.Items)
	}
	f, runs, kc := newFetchJobs(cfg)
	runs.gone = true
	if err := f.Handle(context.Background(), syncJob("start")); err != nil || count(kc) != 0 {
		t.Errorf("the start of a removed run: %v, %d Jobs", err, count(kc))
	}
	f, runs, kc = newFetchJobs(cfg)
	if err := f.Handle(context.Background(), syncJob("start")); err != nil {
		t.Fatal(err)
	}
	runs.gone = true
	if err := f.Handle(context.Background(), syncJob("check")); err != nil || count(kc) != 1 {
		t.Errorf("the check of a removed run: %v, %d Jobs; want it done and the Job left", err, count(kc))
	}
}

// TestSyncCheckTimesOut: the check step ends a running run past its deadline timed_out and
// deletes its Job; before the deadline it is retried; an ended run is left as it is.
func TestSyncCheckTimesOut(t *testing.T) {
	f, runs, kc := newFetchJobs(`{"url":"https://git.example.com/docs.git","ref":"main"}`)
	if err := f.Handle(context.Background(), syncJob("start")); err != nil {
		t.Fatal(err)
	}
	if err := f.Handle(context.Background(), syncJob("check")); err == nil || runs.run.State != "running" {
		t.Fatalf("a check before the deadline: %v, run %s", err, runs.run.State)
	}
	runs.run.Deadline = time.Now().Add(-time.Second)
	if err := f.Handle(context.Background(), syncJob("check")); err != nil {
		t.Fatal(err)
	}
	list, _ := kc.BatchV1().Jobs("acme-ai").List(context.Background(), metav1.ListOptions{})
	if runs.run.State != "timed_out" || len(list.Items) != 0 {
		t.Errorf("run %s, jobs %d: want timed_out and no Job", runs.run.State, len(list.Items))
	}
	runs.run.State = "posted"
	if err := f.Handle(context.Background(), syncJob("check")); err != nil || runs.run.State != "posted" {
		t.Errorf("a check of a posted run: %v, %s", err, runs.run.State)
	}
	if err := f.Handle(context.Background(), store.Job{Kind: "sync", Item: []byte(`{}`)}); err == nil {
		t.Error("a sync job without a run was taken")
	}
}

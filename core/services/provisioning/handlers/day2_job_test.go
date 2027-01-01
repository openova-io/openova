// day2_job_test.go — CTL-207: a day-2 change asked while catalyst-api cannot
// take it is never lost. A transient answer leaves the Job open and the event
// unacknowledged, so the next delivery asks again; a redelivery is dropped as
// a duplicate only when its Job is completed; after Day2GiveUpAfter the Job
// ends failed with a readable reason.

package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// memJobs is the job store in memory, with the store's own rules: one Job per
// IdempotencyKey, UpdatedAt moved by every write, ClaimJob a compare on it, a Job
// that has ended stays as it ended.
type memJobs struct {
	mu    sync.Mutex
	byKey map[string]*store.Job
}

func newMemJobs() *memJobs { return &memJobs{byKey: map[string]*store.Job{}} }

func copyJob(j *store.Job) *store.Job {
	c := *j
	c.Steps = append([]store.JobStep(nil), j.Steps...)
	return &c
}

func hasEnded(j *store.Job) bool { return j.Status == "succeeded" || j.Status == "failed" }

func (m *memJobs) find(id string) *store.Job {
	for _, j := range m.byKey {
		if j.ID == id {
			return j
		}
	}
	return nil
}

func (m *memJobs) CreateJobIfAbsent(_ context.Context, j *store.Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.byKey[j.IdempotencyKey]; ok {
		return store.ErrJobExists
	}
	if j.ID == "" {
		j.ID = "job-" + j.IdempotencyKey
	}
	now := time.Now().UTC()
	j.CreatedAt, j.UpdatedAt = now, now
	m.byKey[j.IdempotencyKey] = copyJob(j)
	return nil
}

func (m *memJobs) GetJobByIdempotencyKey(_ context.Context, key string) (*store.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j := m.byKey[key]; j != nil {
		return copyJob(j), nil
	}
	return nil, nil
}

func (m *memJobs) ClaimJob(_ context.Context, id string, seen time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.find(id)
	if j == nil || !j.UpdatedAt.Equal(seen) {
		return false, nil
	}
	now := time.Now().UTC()
	j.Status, j.UpdatedAt = "running", now
	j.Steps[0].Status, j.Steps[0].StartedAt = "running", now
	return true, nil
}

func (m *memJobs) UpdateJob(_ context.Context, id string, j *store.Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	old := m.find(id)
	if old == nil {
		return store.ErrNoJob
	}
	if !hasEnded(old) {
		c := copyJob(j)
		c.CreatedAt, c.UpdatedAt = old.CreatedAt, time.Now().UTC()
		m.byKey[old.IdempotencyKey] = c
	}
	return nil
}

func (m *memJobs) UpdateJobStep(_ context.Context, id string, idx int, step store.JobStep) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j := m.find(id); j != nil && !hasEnded(j) && idx < len(j.Steps) {
		j.Steps[idx], j.UpdatedAt = step, time.Now().UTC()
	}
	return nil
}

func (m *memJobs) ListJobsByTenant(_ context.Context, tenantID string, _ int) ([]store.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Job
	for _, j := range m.byKey {
		if j.TenantID == tenantID {
			out = append(out, *copyJob(j))
		}
	}
	return out, nil
}

func (m *memJobs) TakeAbandonedJob(_ context.Context, before time.Time) (*store.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.byKey {
		if j.Status == "running" && j.Steps[0].Status == "completed" && j.AppRequest > 0 && j.UpdatedAt.Before(before) {
			j.UpdatedAt = time.Now().UTC()
			return copyJob(j), nil
		}
	}
	return nil, nil
}

func (m *memJobs) JobsBesideAppRequest(_ context.Context, tenantID string, request int64) ([]store.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Job
	for _, j := range m.byKey {
		earlier := j.AppRequest > 0 && j.AppRequest < request && j.Steps[0].Status == "running"
		if j.TenantID == tenantID && (j.AppRequest > request || earlier) {
			out = append(out, *copyJob(j))
		}
	}
	return out, nil
}

func (m *memJobs) ForgetJobs(_ context.Context, before time.Time, keep []string) (n int64, _ error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, j := range m.byKey {
		if hasEnded(j) && j.UpdatedAt.Before(before) && !slices.Contains(keep, j.ID) && !strings.HasPrefix(key, store.RefusedJobPrefix) {
			delete(m.byKey, key)
			n++
		}
	}
	return n, nil
}

func (m *memJobs) get(key string) *store.Job {
	j, _ := m.GetJobByIdempotencyKey(context.Background(), key)
	return j
}

func (m *memJobs) put(j *store.Job) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byKey[j.IdempotencyKey] = copyJob(j)
}

// day2Fresh is the Job a delivery of the install of wordpress in acme brings.
func day2Fresh(key string) *store.Job {
	return &store.Job{
		TenantID: "t-1", TenantSlug: "acme", Kind: "install", AppSlug: "wordpress",
		IdempotencyKey: key, Status: "pending",
		Steps: []store.JobStep{{Name: "commit", Status: "pending"}, {Name: "wait", Status: "pending"}, {Name: "done", Status: "pending"}},
	}
}

// day2Rig runs deliveries of one day-2 install against a catalyst-api that
// answers in order and counts the tails (the waits of a committed change).
type day2Rig struct {
	h     *Handler
	a     *OrganizationAPI
	api   *sequenceAPI
	jobs  *memJobs
	pub   *recordingPublisher
	tails int
}

func newDay2Rig(t *testing.T, answers ...answer) *day2Rig {
	a, api := sequenceClient(t, answers...)
	r := &day2Rig{a: a, api: api, jobs: newMemJobs(), pub: &recordingPublisher{}}
	r.h = &Handler{OrganizationAPI: a, Jobs: r.jobs, Outbox: &memOutbox{}, Producer: r.pub}
	return r
}

func (r *day2Rig) deliver(key string) error {
	data := appChangeData{TenantID: "t-1", TenantSlug: "acme", AppSlug: "wordpress", IdempotencyKey: key}
	return r.h.runDay2Job(context.Background(), data, "install", day2Fresh(key),
		map[string]any{"app_slug": "wordpress", "action": "install"}, func(*store.Job) { r.tails++ })
}

func (r *day2Rig) failures() []map[string]any {
	var out []map[string]any
	for _, e := range r.pub.events() {
		if e.Type == "provision.app_failed" {
			var d map[string]any
			_ = json.Unmarshal(e.Data, &d)
			out = append(out, d)
		}
	}
	return out
}

// TestDay2Job_APIDownThenUp — catalyst-api not reached: the delivery is not
// acknowledged and the Job stays open with its first step pending; when
// catalyst-api is back the next delivery applies the change once, and a
// delivery after that is a duplicate of a completed Job.
func TestDay2Job_APIDownThenUp(t *testing.T) {
	r := newDay2Rig(t, answer{http.StatusCreated, `{}`})
	live := r.a.URL
	r.a.URL = "http://127.0.0.1:1"

	if err := r.deliver("k1"); err == nil {
		t.Fatal("catalyst-api down: the delivery was acknowledged, want it left for redelivery")
	}
	job := r.jobs.get("k1")
	if job == nil || job.Status != "running" || job.Steps[0].Status != "pending" || !strings.Contains(job.Steps[0].Message, "waiting for catalyst-api") {
		t.Fatalf("catalyst-api down: Job %+v, want it open with its first step pending", job)
	}
	if r.tails != 0 || len(r.failures()) != 0 {
		t.Fatalf("catalyst-api down: %d tails, %d failures, want none", r.tails, len(r.failures()))
	}

	r.a.URL = live
	if err := r.deliver("k1"); err != nil {
		t.Fatalf("catalyst-api up: %v", err)
	}
	if n := len(r.api.calls()); n != 1 || r.tails != 1 {
		t.Fatalf("catalyst-api up: %d calls, %d tails, want the change applied once", n, r.tails)
	}
	if job := r.jobs.get("k1"); job.Steps[0].Status != "completed" {
		t.Fatalf("catalyst-api up: first step %q, want completed", job.Steps[0].Status)
	}

	if err := r.deliver("k1"); err != nil || len(r.api.calls()) != 1 || r.tails != 1 {
		t.Fatalf("redelivery of a completed Job: %v, %d calls, %d tails, want it dropped", err, len(r.api.calls()), r.tails)
	}
}

// TestDay2Job_OldAPIThenNew — an old catalyst-api without the route answers a
// plain 404: the Job stays open; the new catalyst-api applies the change once.
func TestDay2Job_OldAPIThenNew(t *testing.T) {
	r := newDay2Rig(t, answer{http.StatusNotFound, "404 page not found"}, answer{http.StatusCreated, `{}`})
	if err := r.deliver("k2"); err == nil {
		t.Fatal("old catalyst-api: the delivery was acknowledged")
	}
	if job := r.jobs.get("k2"); job.Status != "running" || job.Steps[0].Status != "pending" {
		t.Fatalf("old catalyst-api: Job %s / %s, want open", job.Status, job.Steps[0].Status)
	}
	if err := r.deliver("k2"); err != nil {
		t.Fatalf("new catalyst-api: %v", err)
	}
	if err := r.deliver("k2"); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	if n := len(r.api.calls()); n != 2 || r.tails != 1 || len(r.failures()) != 0 {
		t.Fatalf("%d calls, %d tails, %d failures, want one refused call, one applied, no failure", n, r.tails, len(r.failures()))
	}
}

// TestDay2Job_CompletedJobDropsTheRedelivery — only a completed Job (ended, or
// its change committed) drops a redelivery; nothing is asked again.
func TestDay2Job_CompletedJobDropsTheRedelivery(t *testing.T) {
	for _, c := range []struct {
		name   string
		status string
		first  string
	}{
		{"succeeded", "succeeded", "completed"},
		{"failed", "failed", "failed"},
		{"committed, wait running", "running", "completed"},
	} {
		r := newDay2Rig(t, answer{http.StatusCreated, `{}`})
		old := day2Fresh("k3")
		old.ID, old.Status, old.Steps[0].Status = "job-k3", c.status, c.first
		old.CreatedAt, old.UpdatedAt = time.Now().UTC(), time.Now().UTC()
		r.jobs.put(old)
		if err := r.deliver("k3"); err != nil || len(r.api.calls()) != 0 || r.tails != 0 {
			t.Errorf("%s: %v, %d calls, %d tails, want the redelivery dropped", c.name, err, len(r.api.calls()), r.tails)
		}
	}
}

// TestDay2Job_OpenJobIsNotADuplicate — a Job whose change is not committed is
// never dropped: an attempt in flight within the lease makes the delivery
// wait; a stale attempt or a pending step is taken again and applied.
func TestDay2Job_OpenJobIsNotADuplicate(t *testing.T) {
	for _, c := range []struct {
		name    string
		first   string
		age     time.Duration
		applied bool
	}{
		{"attempt in flight", "running", time.Minute, false},
		{"attempt died with its process", "running", day2AttemptLease + time.Minute, true},
		{"waiting after a transient answer", "pending", 0, true},
	} {
		r := newDay2Rig(t, answer{http.StatusCreated, `{}`})
		old := day2Fresh("k4")
		at := time.Now().UTC().Add(-c.age)
		old.ID, old.Status, old.Steps[0].Status, old.CreatedAt, old.UpdatedAt = "job-k4", "running", c.first, at, at
		r.jobs.put(old)
		err := r.deliver("k4")
		calls := len(r.api.calls())
		if c.applied && (err != nil || calls != 1 || r.tails != 1) {
			t.Errorf("%s: %v, %d calls, %d tails, want the change applied once", c.name, err, calls, r.tails)
		}
		if !c.applied && (err == nil || calls != 0 || r.tails != 0) {
			t.Errorf("%s: %v, %d calls, want the delivery left for later with no call", c.name, err, calls)
		}
	}
}

// TestDay2Job_GivesUpAfterTheBound — a change catalyst-api keeps answering
// transiently ends failed, with the bound and the last answer in its reason,
// once Day2GiveUpAfter has passed since it was asked for.
func TestDay2Job_GivesUpAfterTheBound(t *testing.T) {
	r := newDay2Rig(t, answer{http.StatusServiceUnavailable, `{"error":"intent-not-ready","detail":"not ready"}`})
	if err := r.deliver("k5"); err == nil {
		t.Fatal("first 503: acknowledged")
	}
	job := r.jobs.get("k5")
	job.CreatedAt = time.Now().UTC().Add(-Day2GiveUpAfter - time.Minute)
	r.jobs.put(job)
	if err := r.deliver("k5"); err != nil {
		t.Fatalf("after the bound: %v, want the event acknowledged", err)
	}
	job = r.jobs.get("k5")
	want := "catalyst-api did not commit the change in the 6h0m0s after it was asked for; its last answer:"
	if job.Status != "failed" || job.Steps[0].Status != "failed" || !strings.Contains(job.Steps[0].Message, want) {
		t.Fatalf("after the bound: Job %s, step %s %q, want failed with %q", job.Status, job.Steps[0].Status, job.Steps[0].Message, want)
	}
	if f := r.failures(); len(f) != 1 || !strings.Contains(f[0]["error"].(string), "answered 503 intent-not-ready") {
		t.Fatalf("after the bound: failures %v, want one with the last answer", f)
	}
	if r.tails != 0 {
		t.Fatalf("after the bound: %d tails", r.tails)
	}
}

// TestDay2Job_RefusalEndsTheJob — a final answer ends the Job failed at once
// and the event is acknowledged; its redelivery is a duplicate.
func TestDay2Job_RefusalEndsTheJob(t *testing.T) {
	r := newDay2Rig(t, answer{http.StatusUnprocessableEntity, `{"error":"blueprint-schema"}`})
	if err := r.deliver("k6"); err != nil {
		t.Fatalf("refusal: %v, want the event acknowledged", err)
	}
	if job := r.jobs.get("k6"); job.Status != "failed" || len(r.failures()) != 1 || r.tails != 0 {
		t.Fatalf("refusal: Job %s, %d failures, %d tails", job.Status, len(r.failures()), r.tails)
	}
	if err := r.deliver("k6"); err != nil || len(r.api.calls()) != 1 {
		t.Fatalf("redelivery of the refused change: %v, %d calls, want it dropped", err, len(r.api.calls()))
	}
}

// TestDay2Job_EventWithoutAKeyIsKeyedByItsID — an event carries the
// producer's key; one without is keyed by its own id, which every redelivery
// carries, so its Job is found again.
func TestDay2Job_EventWithoutAKeyIsKeyedByItsID(t *testing.T) {
	if got := day2Key("", "e1"); got != "event:e1" {
		t.Errorf("day2Key without a key = %q", got)
	}
	if got := day2Key(" k ", "e1"); got != "k" {
		t.Errorf("day2Key with a key = %q", got)
	}
	r := newDay2Rig(t, answer{http.StatusServiceUnavailable, `{}`}, answer{http.StatusAccepted, `{}`})
	evt, err := events.NewEvent("tenant.app_uninstall_requested", "tenant", "t-1",
		map[string]any{"tenant_id": "t-1", "tenant_slug": "acme", "app_slug": "wordpress"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.h.handleAppUninstallRequested(context.Background(), evt); err == nil {
		t.Fatal("503: the event was acknowledged")
	}
	if job := r.jobs.get("event:" + evt.ID); job == nil || job.Steps[0].Status != "pending" {
		t.Fatalf("503: Job %+v, want it open under the event's id", job)
	}
	if err := r.h.handleAppUninstallRequested(context.Background(), evt); err != nil {
		t.Fatalf("202: %v", err)
	}
	if err := r.h.handleAppUninstallRequested(context.Background(), evt); err != nil || len(r.api.calls()) != 2 {
		t.Fatalf("redelivery: %v after %d calls, want it dropped after two", err, len(r.api.calls()))
	}
}

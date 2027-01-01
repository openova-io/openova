// day2_tail_test.go: every end of a committed install or removal is announced
// with the number of the request it is about, also after a panic; an end that
// the store did not keep is told again, and one that the broker refused leaves
// later.

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// deafPublisher takes no event while it is deaf.
type deafPublisher struct {
	recordingPublisher
	deaf atomic.Bool
}

func (p *deafPublisher) Publish(ctx context.Context, topic string, evt *events.Event) error {
	if p.deaf.Load() {
		return errors.New("no broker")
	}
	return p.recordingPublisher.Publish(ctx, topic, evt)
}

// panickingJobs panics at the first write of a wait.
type panickingJobs struct {
	*memJobs
	done atomic.Bool
}

func (p *panickingJobs) UpdateJobStep(ctx context.Context, id string, idx int, step store.JobStep) error {
	if idx == 1 && p.done.CompareAndSwap(false, true) {
		panic("the wait breaks off")
	}
	return p.memJobs.UpdateJobStep(ctx, id, idx, step)
}

// committed is a Job of request 7 whose change catalyst-api has committed just
// now, so its lease has not passed.
func committed(jobs *memJobs, kind string) (*store.Job, appChangeData) {
	j := day2Fresh("k")
	j.ID, j.Kind, j.Status, j.AppRequest, j.AppID = "job-1", kind, "running", 7, "id-w"
	j.Steps[0].Status, j.UpdatedAt = "completed", time.Now()
	jobs.put(j)
	return j, appChangeData{TenantID: "t-1", TenantSlug: "acme", AppSlug: "wordpress", AppID: "id-w", AppRequest: 7}
}

// waitFor polls for what a goroutine does.
func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within 10 s: %s", what)
		}
	}
}

func requestOf(t *testing.T, e *events.Event) float64 {
	t.Helper()
	var d struct {
		AppRequest float64 `json:"app_request"`
	}
	if err := json.Unmarshal(e.Data, &d); err != nil {
		t.Fatal(err)
	}
	return d.AppRequest
}

func TestDay2Tail_APanicEndsTheChange(t *testing.T) {
	for kind, want := range map[string]struct{ event, status string }{
		"install":   {"provision.app_failed", "failed"},
		"uninstall": {"provision.app_removed", "succeeded"},
	} {
		t.Run(kind, func(t *testing.T) {
			jobs, pub := newMemJobs(), &recordingPublisher{}
			h := &Handler{Jobs: &panickingJobs{memJobs: jobs}, Outbox: &memOutbox{}, Producer: pub}
			job, data := committed(jobs, kind)
			h.launchDay2Tail(data, job)
			waitFor(t, "the Job ends", func() bool { return jobs.get("k").Status == want.status })
			e := pub.byType(want.event)
			if e == nil || requestOf(t, e) != 7 {
				t.Fatalf("announced %v, want %s for request 7", e, want.event)
			}
		})
	}
}

// An end the store does not keep is not told: the Job stays running, so that
// another process takes the wait over when this one is gone.
func TestDay2Tail_AnEndNobodyKeptIsRepeated(t *testing.T) {
	jobs, pub, rows := newMemJobs(), &recordingPublisher{}, &memOutbox{}
	away := &awayStore{outboxStore: rows}
	away.away.Store(true)
	ended := &Handler{Jobs: jobs, Outbox: away, Producer: pub}
	for _, end := range []func(*store.Job, appChangeData){
		func(j *store.Job, d appChangeData) {
			ended.failInstall(context.Background(), d, j, "wordpress", "not ready")
		},
		func(j *store.Job, d appChangeData) { ended.endUninstall(context.Background(), d, j, "ok") },
	} {
		end(committed(jobs, "install"))
		if s := jobs.get("k").Status; s != "running" {
			t.Fatalf("the Job is %s although nobody kept its end, want running", s)
		}
	}

	h := &Handler{Jobs: &panickingJobs{memJobs: jobs}, Outbox: rows, Producer: pub}
	h.resumeAbandonedJobs(context.Background())
	if len(pub.events()) != 0 || jobs.get("k").Status != "running" {
		t.Fatal("a Job that just moved was taken over")
	}
	old := jobs.get("k")
	old.UpdatedAt = time.Now().Add(-2 * day2AttemptLease)
	jobs.put(old)
	h.resumeAbandonedJobs(context.Background()) // its wait ends at once, by the panic
	waitFor(t, "the Job ends", func() bool { return jobs.get("k").Status == "failed" })
	if e := pub.byType("provision.app_failed"); e == nil || requestOf(t, e) != 7 {
		t.Fatalf("announced %v, want the failure of request 7", e)
	}
}

// A Job holds what its outcome says, so an install whose process ended is
// announced as the one that was asked for, with all it brought along.
func TestDay2Tail_ATakenOverInstallSaysWhatWasAskedFor(t *testing.T) {
	jobs, pub := newMemJobs(), &recordingPublisher{}
	h := &Handler{Jobs: &panickingJobs{memJobs: jobs}, Outbox: &memOutbox{}, Producer: pub}
	data := appChangeData{TenantID: "t-1", TenantSlug: "acme", AppSlug: "agenity", AppID: "id-a", AppRequest: 7,
		DeployIDs: []string{"id-w", "id-a"}, DeploySlugs: []string{"wordpress", "agenity"}, IdempotencyKey: "k"}
	j := h.newInstallJob(context.Background(), data)
	j.ID, j.Status, j.UpdatedAt = "job-1", "running", time.Now().Add(-2*day2AttemptLease)
	j.Steps[0].Status = "completed"
	jobs.put(j)

	h.resumeAbandonedJobs(context.Background()) // its wait ends at once, by the panic
	waitFor(t, "the Job ends", func() bool { return jobs.get("k").Status == "failed" })
	e := pub.byType("provision.app_failed")
	if e == nil {
		t.Fatal("the end of the install is not announced")
	}
	var said appChangeData
	if err := json.Unmarshal(e.Data, &said); err != nil {
		t.Fatal(err)
	}
	if said.AppRequest != 7 || said.AppID != "id-a" || !slices.Equal(said.DeployIDs, data.DeployIDs) {
		t.Fatalf("announced %s, want request 7 for id-a with %v", e.Data, data.DeployIDs)
	}
}

// Each product of an install may take 10 minutes, so the wait of three is
// longer than the lease. The Job moves with every product: no other process
// takes a wait over that goes on.
func TestDay2Tail_AWaitThatGoesOnIsNotAbandoned(t *testing.T) {
	jobs, pub := newMemJobs(), &recordingPublisher{}
	h := &Handler{Jobs: jobs, Outbox: &memOutbox{}, Producer: pub}
	job, data := committed(jobs, "install")
	data.DeploySlugs = []string{"agenity", "stalwart-mail", "wordpress"}
	waited := 0
	h.ready = func(ctx context.Context, _, slug string, _ time.Duration, _ func(string)) error {
		if waited++; waited > 1 {
			if j, _ := jobs.TakeAbandonedJob(ctx, time.Now().Add(-day2AttemptLease)); j != nil {
				t.Errorf("the wait was taken over while it waits for %s", slug)
			}
		}
		j := jobs.get("k") // this product takes longer than the lease has left
		j.UpdatedAt = time.Now().Add(-2 * day2AttemptLease)
		jobs.put(j)
		return nil
	}
	h.waitAndFinalizeInstall(context.Background(), data, job)
	if s := jobs.get("k").Status; waited != 3 || s != "succeeded" || pub.byType("provision.app_ready") == nil {
		t.Fatalf("%d products waited for, the Job is %s, want 3 and succeeded with its event", waited, s)
	}
}

// A product that waits for the Organization's sign-in may take longer than the
// lease: each sentence it says moves the Job and is what the customer reads.
func TestDay2Tail_TheSentenceOfAWaitMovesTheJob(t *testing.T) {
	jobs := newMemJobs()
	h := &Handler{Jobs: jobs, Outbox: &memOutbox{}, Producer: &recordingPublisher{}}
	job, data := committed(jobs, "install")
	h.ready = func(ctx context.Context, _, slug string, _ time.Duration, say func(string)) error {
		j := jobs.get("k")
		j.UpdatedAt = time.Now().Add(-2 * day2AttemptLease)
		jobs.put(j)
		say(preparingSignInSentence)
		if j, _ := jobs.TakeAbandonedJob(ctx, time.Now().Add(-day2AttemptLease)); j != nil {
			t.Errorf("the wait was taken over while %s waits for the sign-in", slug)
		}
		if step := jobs.get("k").Steps[1]; step.Status != "running" || step.Message != preparingSignInSentence {
			t.Errorf("the step shows %q (%s)", step.Message, step.Status)
		}
		return nil
	}
	h.waitAndFinalizeInstall(context.Background(), data, job)
	if s := jobs.get("k").Status; s != "succeeded" {
		t.Fatalf("the Job is %s, want succeeded", s)
	}
}

// unreadableJobs cannot be read.
type unreadableJobs struct{ *memJobs }

func (unreadableJobs) TakeAbandonedJob(context.Context, time.Time) (*store.Job, error) {
	return nil, errors.New("no database")
}

// shyJobs cannot be read while it is away.
type shyJobs struct {
	*panickingJobs
	away atomic.Bool
}

func (s *shyJobs) TakeAbandonedJob(ctx context.Context, before time.Time) (*store.Job, error) {
	if s.away.Load() {
		return nil, errors.New("no database")
	}
	return s.panickingJobs.TakeAbandonedJob(ctx, before)
}

// A Job whose process ended is taken over by the next process, also when its
// lease had not passed at the start; a wait that leaves its Job running, and a
// read that failed, set one later look each.
func TestDay2Tail_AnAbandonedJobIsLookedForWhenItsLeaseHasPassed(t *testing.T) {
	looks := make(chan func(), 10)
	later := func(d time.Duration, f func()) {
		if d <= day2AttemptLease {
			t.Errorf("looked for after %s, want later than the lease of %s", d, day2AttemptLease)
		}
		looks <- f
	}
	next := func() func() {
		t.Helper()
		select {
		case f := <-looks:
			return f
		case <-time.After(10 * time.Second):
			t.Fatal("no later look was set within 10 s")
			return nil
		}
	}

	jobs, rows := newMemJobs(), &memOutbox{}
	committed(jobs, "install")
	away := &awayStore{outboxStore: rows}
	away.away.Store(true)
	h := &Handler{Jobs: &panickingJobs{memJobs: jobs}, Outbox: away, Producer: &recordingPublisher{}, after: later}
	h.ResumeDay2Jobs(context.Background())
	look := next()
	expire := func() {
		j := jobs.get("k")
		j.UpdatedAt = time.Now().Add(-2 * day2AttemptLease)
		jobs.put(j)
	}

	expire()
	look() // the wait breaks off, and nobody keeps its end
	next() // set by that wait
	if s := jobs.get("k").Status; s != "running" {
		t.Fatalf("the Job is %s although nobody kept its end, want running", s)
	}
	// That process ends, and with it the end it holds in its memory.
	h = &Handler{Jobs: &panickingJobs{memJobs: jobs}, Outbox: rows, Producer: &recordingPublisher{}, after: later}
	h.ResumeDay2Jobs(context.Background())
	look = next()
	expire()
	look()
	waitFor(t, "the Job ends", func() bool { return jobs.get("k").Status == "failed" })
	next()

	h.Jobs = unreadableJobs{jobs}
	h.resumeAbandonedJobs(context.Background())
	next()
}

// The broker refuses the end of a wait while its connection stays: nobody gives
// a notice and no received event comes again. The later look sends it, once, and
// sets one more look for as long as it is refused, also when the Jobs cannot be
// read.
func TestDay2Tail_AnEndTheBrokerRefusedLeavesAtALaterLook(t *testing.T) {
	looks := make(chan func(), 10)
	jobs, pub := newMemJobs(), &deafPublisher{}
	shy := &shyJobs{panickingJobs: &panickingJobs{memJobs: jobs}}
	h := &Handler{Jobs: shy, Outbox: &memOutbox{}, Producer: pub,
		after: func(_ time.Duration, f func()) { looks <- f }}
	runOutbox(t, h)
	job, data := committed(jobs, "install")
	pub.deaf.Store(true)
	h.launchDay2Tail(data, job) // ends at once, by the panic
	waitFor(t, "the wait sets its look", func() bool { return len(looks) == 1 })
	if s := jobs.get("k").Status; s != "failed" || len(pub.events()) != 0 {
		t.Fatalf("the Job is %s with %d events, want failed with its event waiting", s, len(pub.events()))
	}

	(<-looks)()
	if n := len(looks); n != 1 {
		t.Fatalf("%d looks set while the event is refused, want 1", n)
	}
	shy.away.Store(true)
	(<-looks)()
	if n := len(looks); n != 1 {
		t.Fatalf("%d looks set while the Jobs cannot be read, want 1", n)
	}
	shy.away.Store(false)

	pub.deaf.Store(false)
	(<-looks)()
	waitFor(t, "the event leaves", func() bool { return noneWaits(t, h) })
	for len(looks) > 0 { // the last one set, before the event had left
		(<-looks)()
	}
	if e := pub.byType("provision.app_failed"); len(pub.events()) != 1 || requestOf(t, e) != 7 {
		t.Fatalf("%d events, want the failure of request 7 once", len(pub.events()))
	}
}

// The store refuses the end of a wait. It stays in memory, and each later look
// asks for it again until the store has taken it.
func TestDay2Tail_AnEndTheStoreRefusedIsKeptAtALaterLook(t *testing.T) {
	looks := make(chan func(), 10)
	jobs, pub := newMemJobs(), &recordingPublisher{}
	away := &awayStore{outboxStore: &memOutbox{}}
	away.away.Store(true)
	h := &Handler{Jobs: &panickingJobs{memJobs: jobs}, Outbox: away, Producer: pub, Wake: NewWake(),
		after: func(_ time.Duration, f func()) { looks <- f }}
	job, data := committed(jobs, "install")
	h.launchDay2Tail(data, job) // ends at once, by the panic
	waitFor(t, "the wait gives its notice and sets its look", func() bool { return len(looks) == 1 && len(h.Wake) == 1 })
	<-h.Wake // nobody answers the notice of the end itself here

	(<-looks)()
	if len(looks) != 1 || len(h.Wake) != 1 {
		t.Fatalf("%d looks set and %d notices given while the end is not kept, want one of each", len(looks), len(h.Wake))
	}

	away.away.Store(false)
	runOutbox(t, h)
	waitFor(t, "the end is told", func() bool { return len(pub.events()) == 1 && noneWaits(t, h) })
	if e := pub.byType("provision.app_failed"); jobs.get("k").Status != "failed" || requestOf(t, e) != 7 {
		t.Fatalf("the Job is %s, want failed and the failure of request 7", jobs.get("k").Status)
	}
	if (<-looks)(); len(looks) != 0 {
		t.Fatal("one more look was set although nothing waits")
	}
}

// A look that falls into the moment in which the end is tried again still sees
// that it waits, and sets the next look.
func TestDay2Tail_AnEndThatIsTriedAgainStillWaits(t *testing.T) {
	looks := make(chan func(), 10)
	h := &Handler{Jobs: newMemJobs(), Outbox: &memOutbox{}, Producer: &recordingPublisher{}, Wake: NewWake(),
		after: func(_ time.Duration, f func()) { looks <- f }}
	trying, refused := make(chan bool, 2), make(chan bool)
	h.unkept.add(keeping{"end", func() error {
		trying <- true
		<-refused
		return errors.New("the store does not answer")
	}})
	h.resumeLater(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool)
	go func() { h.RunOutbox(ctx); close(done) }()
	<-trying
	(<-looks)()
	set := len(looks)
	cancel()
	close(refused)
	<-done
	if set != 1 {
		t.Errorf("%d looks set while the end is tried again, want 1", set)
	}
}

func TestDay2Tail_TheDeletionOfTheOrganizationIsSilent(t *testing.T) {
	for _, kind := range []string{"install", "uninstall"} {
		t.Run(kind, func(t *testing.T) {
			jobs, pub := newMemJobs(), &recordingPublisher{}
			h := &Handler{Jobs: jobs, Outbox: &memOutbox{}, Producer: pub}
			job, data := committed(jobs, kind)
			h.launchDay2Tail(data, job)
			waitFor(t, "the wait starts", func() bool { return jobs.get("k").Steps[1].Status == "running" })
			h.day2Cancels.CancelAllFor("acme", data.TenantID)
			waitFor(t, "the Job ends", func() bool { return jobs.get("k").Status == "failed" })
			if n := len(pub.events()); n != 0 {
				t.Fatalf("%d events, want none", n)
			}
		})
	}
}

// A refusal that the store did not keep leaves the event unacknowledged: it
// comes again and is announced then.
func TestDay2Job_ARefusalNobodyKeptComesAgain(t *testing.T) {
	refusal := answer{http.StatusUnprocessableEntity, `{"error":"no"}`}
	r := newDay2Rig(t, refusal, refusal)
	away := &awayStore{outboxStore: r.h.Outbox}
	r.h.Outbox = away
	away.away.Store(true)
	if err := r.deliver("k"); err == nil {
		t.Fatal("the event was acknowledged although nobody kept the failure")
	}
	if s := r.jobs.get("k").Status; s != "running" {
		t.Fatalf("the Job is %s, want running", s)
	}
	away.away.Store(false)
	if err := r.deliver("k"); err != nil {
		t.Fatal(err)
	}
	if s := r.jobs.get("k").Status; s != "failed" || r.pub.byType("provision.app_failed") == nil {
		t.Fatalf("the Job is %s, announced %v", s, r.pub.byType("provision.app_failed"))
	}
}

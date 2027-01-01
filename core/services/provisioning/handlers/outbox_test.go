package handlers

// outbox_test.go: what outbox.go promises when the broker refuses, when a
// process ends between two steps, and when two processes send the same row. Each
// test runs on the stand-in in memory, and on a document store when
// PROVISIONING_TEST_MONGO_URI names one.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// memOutbox is the store's outbox in memory.
type memOutbox struct {
	mu     sync.Mutex
	rows   []store.Outgoing // in the order of Seq
	pauses map[string]store.Pause
}

func (m *memOutbox) PauseOf(_ context.Context, organization string) (*store.Pause, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.pauses[organization]; ok {
		return &p, nil
	}
	return nil, nil
}

func (m *memOutbox) KeepPause(_ context.Context, p store.Pause) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pauses == nil {
		m.pauses = map[string]store.Pause{}
	}
	m.pauses[p.Organization] = p
	return nil
}

func (m *memOutbox) EndPause(_ context.Context, organization string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.pauses, organization)
	return nil
}

func (m *memOutbox) OldestWaiting(context.Context) (out time.Time, _ error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		if r.Waiting && (out.IsZero() || r.CreatedAt.Before(out)) {
			out = r.CreatedAt
		}
	}
	return out, nil
}

func copyOutgoing(o store.Outgoing) store.Outgoing {
	if o.Job != nil {
		o.Job = copyJob(o.Job)
	}
	if o.Provision != nil {
		p := *o.Provision
		p.Steps = slices.Clone(p.Steps)
		o.Provision = &p
	}
	return o
}

func (m *memOutbox) AddOutgoing(_ context.Context, o *store.Outgoing) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		if r.ID == o.ID {
			return nil
		}
	}
	row := copyOutgoing(*o)
	row.Waiting, row.CreatedAt = true, time.Now()
	m.rows = append(m.rows, row)
	return nil
}

func (m *memOutbox) HasOutgoing(_ context.Context, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.ContainsFunc(m.rows, func(r store.Outgoing) bool { return r.ID == id }), nil
}

func (m *memOutbox) WaitingOutgoing(_ context.Context, organization string) ([]store.Outgoing, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Outgoing
	for _, r := range m.rows {
		if r.Waiting && r.Organization == organization {
			out = append(out, copyOutgoing(r))
		}
	}
	return out, nil
}

func (m *memOutbox) OrganizationsWaiting(_ context.Context, cause string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, r := range m.rows {
		if r.Waiting && (cause == "" || r.Cause == cause) && !slices.Contains(out, r.Organization) {
			out = append(out, r.Organization)
		}
	}
	return out, nil
}

func (m *memOutbox) FinishOutgoing(_ context.Context, id, outcome string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.rows {
		if m.rows[i].ID == id {
			m.rows[i].Waiting, m.rows[i].Outcome, m.rows[i].FinishedAt = false, outcome, time.Now()
		}
	}
	return nil
}

func (m *memOutbox) MarkWaiting(context.Context) error { return nil }

func (m *memOutbox) ForgetOutgoing(_ context.Context, before time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	had := len(m.rows)
	m.rows = slices.DeleteFunc(m.rows, func(r store.Outgoing) bool { return !r.Waiting && r.FinishedAt.Before(before) })
	return int64(had - len(m.rows)), nil
}

// broker accepts an event unless refuse says no.
type broker struct {
	recordingPublisher
	refuse func(*events.Event) bool
	hold   chan struct{} // when set, a publish waits for it
}

var errBroker = errors.New("the broker does not answer")

func (b *broker) Publish(ctx context.Context, topic string, e *events.Event) error {
	b.mu.Lock()
	refuse := b.refuse
	b.mu.Unlock()
	if refuse != nil && refuse(e) {
		return errBroker
	}
	if b.hold != nil {
		<-b.hold
	}
	return b.recordingPublisher.Publish(ctx, topic, e)
}

func (b *broker) set(refuse func(*events.Event) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refuse = refuse
}

func all(*events.Event) bool { return true }

// types lists what the broker holds, and ids the events of one type.
func (b *broker) types() (out []string) {
	for _, e := range b.events() {
		out = append(out, e.Type)
	}
	return out
}

func (b *broker) ids(eventType string) (out []string) {
	for _, e := range b.events() {
		if e.Type == eventType {
			out = append(out, e.ID)
		}
	}
	return out
}

// eachStore runs a test on each store. process makes one more process on it.
func eachStore(t *testing.T, test func(t *testing.T, process func(events.BrokerPublisher) *Handler)) {
	t.Run("memory", func(t *testing.T) {
		jobs, provisions, outbox := newMemJobs(), newMemProvisions(), &memOutbox{}
		test(t, func(p events.BrokerPublisher) *Handler {
			return &Handler{Jobs: jobs, Provisions: provisions, Outbox: outbox, Producer: p}
		})
	})
	t.Run("documents", func(t *testing.T) {
		s, _ := documentStore(t)
		test(t, func(p events.BrokerPublisher) *Handler {
			return &Handler{Store: s, Jobs: s, Provisions: s, Outbox: s, Producer: p}
		})
	})
}

// endedProcess is the outbox as a process sees it that ends after the insert
// (atSend), or after the publish and before the mark (atMark).
type endedProcess struct {
	outboxStore
	atSend, atMark bool
}

var errEnded = errors.New("the process has ended")

func (e *endedProcess) WaitingOutgoing(ctx context.Context, organization string) ([]store.Outgoing, error) {
	if e.atSend {
		return nil, errEnded
	}
	return e.outboxStore.WaitingOutgoing(ctx, organization)
}

func (e *endedProcess) FinishOutgoing(ctx context.Context, id, outcome string) error {
	if e.atMark {
		return errEnded
	}
	return e.outboxStore.FinishOutgoing(ctx, id, outcome)
}

// subscription gives the handler that StartConsumer registers.
type subscription struct{ handle func(*events.Event) error }

func (s *subscription) Subscribe(_ context.Context, handle func(*events.Event) error) error {
	s.handle = handle
	return nil
}
func (*subscription) Close() {}

func consumer(t *testing.T, h *Handler) func(*events.Event) error {
	t.Helper()
	s := &subscription{}
	if err := h.StartConsumer(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	return s.handle
}

// openJobRow and openProvision store a Job and a provision that still run.
func openJobRow(t *testing.T, h *Handler, organization, key string) *store.Job {
	t.Helper()
	job := day2Fresh(key)
	job.TenantID, job.Status = organization, "running"
	if err := h.jobs().CreateJobIfAbsent(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	return job
}

func openProvision(t *testing.T, h *Handler, organization, order, run string) *store.Provision {
	t.Helper()
	p := &store.Provision{TenantID: organization, OrderID: order, LaunchRun: run, Status: "provisioning", Steps: buildProvisionSteps(nil, nil, nil)}
	if err := h.provisions().CreateProvision(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	return p
}

func jobStatus(t *testing.T, h *Handler, key string) string {
	t.Helper()
	j, err := h.jobs().GetJobByIdempotencyKey(context.Background(), key)
	if err != nil || j == nil {
		t.Fatalf("job %s: %v %v", key, j, err)
	}
	return j.Status
}

func provisionStatus(t *testing.T, h *Handler, id string) string {
	t.Helper()
	p, err := h.provisions().GetProvision(context.Background(), id)
	if err != nil || p == nil {
		t.Fatalf("provision %s: %v %v", id, p, err)
	}
	return p.Status
}

// endInstall ends an install as the wait for its Pod does.
func endInstall(h *Handler, job *store.Job) error {
	endJob(job, "succeeded", "")
	return h.publishEvent(context.Background(), "provision.app_ready", job.TenantID, map[string]string{"app_slug": job.AppSlug}, endOfJob(job))
}

// The broker refuses while an Organization is removed. The event is not
// acknowledged, the Organization is deleted once, and its removal arrives when
// the broker answers again.
func TestOutbox_ARemovalArrivesAfterTheBrokerAnswersAgain(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		api, calls := sequenceClient(t, answer{http.StatusOK, `{"status":"removed"}`})
		b := &broker{refuse: all}
		h := process(b)
		h.OrganizationAPI = api
		deliver := consumer(t, h)
		removal := tenantDeletedEvent(t, time.Now())
		for range 3 {
			if err := deliver(removal); !errors.Is(err, errBroker) {
				t.Fatalf("the broker refuses the answer: %v, want its refusal, so that the event is not acknowledged", err)
			}
		}
		b.set(nil)
		if err := deliver(removal); err != nil {
			t.Fatalf("the broker answers again: %v", err)
		}
		if err := deliver(removal); err != nil {
			t.Fatalf("a late copy of the event: %v", err)
		}
		if ids := b.ids("provision.tenant_removed"); len(ids) != 1 {
			t.Errorf("%d tenant_removed, want 1", len(ids))
		}
		if n := len(calls.calls()); n != 1 {
			t.Errorf("the deletion was asked for %d times, want 1", n)
		}
	})
}

// A process ends after the end was kept and before anything else. The next one
// writes the end to the Job and to the provision, and sends the events.
func TestOutbox_AProcessEndsBeforeThePublish(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		first := process(&broker{})
		first.Outbox = &endedProcess{outboxStore: first.Outbox, atSend: true}
		job := openJobRow(t, first, "org-a", "k")
		p := openProvision(t, first, "org-b", "order-1", "")
		if err := endInstall(first, job); err != nil {
			t.Fatal(err)
		}
		first.completeProvision(context.Background(), p.ID, "org-b", "bravo")
		if s := jobStatus(t, first, "k"); s != "running" {
			t.Fatalf("the Job is %s: the process did not end where the test wants it", s)
		}

		b := &broker{}
		next := process(b)
		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		go func() { next.RunOutbox(ctx); close(stopped) }()
		for end := time.Now().Add(5 * time.Second); len(b.events()) < 2 && time.Now().Before(end); {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		<-stopped
		if got := b.types(); len(got) != 2 || !slices.Contains(got, "provision.app_ready") || !slices.Contains(got, "provision.completed") {
			t.Errorf("the next process sent %v, want the end of the Job and of the provision", got)
		}
		if j, s := jobStatus(t, next, "k"), provisionStatus(t, next, p.ID); j != "succeeded" || s != "completed" {
			t.Errorf("the Job is %s and the provision %s, want succeeded and completed", j, s)
		}
	})
}

// A process ends after the publish and before the mark, so also before the
// acknowledgement. The event comes again: the same answer with the same id, and
// no second deletion.
func TestOutbox_AProcessEndsAfterThePublish(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		api, calls := sequenceClient(t, answer{http.StatusOK, `{"status":"removed"}`})
		b := &broker{}
		first, next := process(b), process(b)
		first.OrganizationAPI, next.OrganizationAPI = api, api
		first.Outbox = &endedProcess{outboxStore: first.Outbox, atMark: true}
		p := openProvision(t, first, "org-b", "order-1", "")
		first.failProvision(context.Background(), p.ID, "org-b", 0, "timed out")

		removal := tenantDeletedEvent(t, time.Now())
		if err := consumer(t, first)(removal); !errors.Is(err, errEnded) {
			t.Fatalf("the mark is not written: %v, want no acknowledgement", err)
		}
		if err := consumer(t, next)(removal); err != nil {
			t.Fatal(err)
		}
		next.sendWaiting(context.Background())
		for _, eventType := range []string{"provision.tenant_removed", "provision.failed"} {
			ids := b.ids(eventType)
			if len(ids) < 2 || len(slices.Compact(ids)) != 1 {
				t.Errorf("%s was sent with the ids %v, want the same id each time", eventType, ids)
			}
		}
		if n := len(calls.calls()); n != 1 {
			t.Errorf("the deletion was asked for %d times, want 1", n)
		}
		before := len(b.events())
		next.sendWaiting(context.Background())
		if after := len(b.events()); after != before {
			t.Errorf("%d more events after all were marked", after-before)
		}
	})
}

// Two processes send the same rows at the same time: each copy has the id of its
// event, and neither takes the other's end for a refusal.
func TestOutbox_TwoProcessesSendTheSameRow(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		b := &broker{refuse: all, hold: make(chan struct{})}
		one, two := process(b), process(b)
		job := openJobRow(t, one, "org-a", "k")
		p := openProvision(t, one, "org-a", "order-1", "")
		if err := endInstall(one, job); err != nil {
			t.Fatal(err)
		}
		one.completeProvision(context.Background(), p.ID, "org-a", "acme")
		b.set(nil)
		var both sync.WaitGroup
		errs := make([]error, 2)
		for i, h := range []*Handler{one, two} {
			both.Add(1)
			go func() { defer both.Done(); errs[i] = h.sendOrganization(context.Background(), "org-a") }()
		}
		time.Sleep(200 * time.Millisecond) // both have read the rows and stand at the publish
		close(b.hold)
		both.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		for _, eventType := range []string{"provision.app_ready", "provision.completed"} {
			ids := b.ids(eventType)
			if len(ids) != 2 || ids[0] != ids[1] {
				t.Errorf("%s was sent with the ids %v, want two copies of one event", eventType, ids)
			}
		}
	})
}

// A refused event holds the later ones of its Organization, in their order, and
// nobody else's. The ends are written all the same.
func TestOutbox_ARefusedEventHoldsOnlyItsOrganization(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		b := &broker{refuse: func(e *events.Event) bool { return e.TenantID == "org-a" && e.Type == "provision.app_ready" }}
		h := process(b)
		job := openJobRow(t, h, "org-a", "a")
		p := openProvision(t, h, "org-a", "order-1", "")
		other := openJobRow(t, h, "org-b", "b")
		if err := endInstall(h, job); err != nil {
			t.Fatalf("a refused publish is no error of the work: %v", err)
		}
		h.completeProvision(context.Background(), p.ID, "org-a", "acme")
		if err := endInstall(h, other); err != nil {
			t.Fatal(err)
		}
		h.sendWaiting(context.Background())
		if got := b.events(); len(got) != 1 || got[0].TenantID != "org-b" {
			t.Errorf("the broker holds %v, want only the event of the other Organization", b.types())
		}
		if j, s := jobStatus(t, h, "a"), provisionStatus(t, h, p.ID); j != "succeeded" || s != "completed" {
			t.Errorf("the Job is %s and the provision %s while their events wait, want succeeded and completed", j, s)
		}
		b.set(nil)
		h.sendWaiting(context.Background())
		if got := b.types()[1:]; !slices.Equal(got, []string{"provision.app_ready", "provision.completed"}) {
			t.Errorf("the held events left as %v, want their own order", got)
		}
	})
}

// The end of a launch waits for the broker, and the owner launches again. The
// old end is withdrawn: it would mark the new launch as failed.
func TestOutbox_AnEndWaitsAndItsLaunchIsReplaced(t *testing.T) {
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		b := &broker{refuse: all}
		h := process(b)
		old := openProvision(t, h, "org-a", "order-1", run1)
		h.failProvision(context.Background(), old.ID, "org-a", 0, "timed out")
		openProvision(t, h, "org-a", "order-1", run2)
		b.set(nil)
		h.sendWaiting(context.Background())
		if got := b.types(); len(got) != 0 {
			t.Errorf("sent %v for a launch that was replaced, want nothing", got)
		}
		if left, err := h.outbox().OrganizationsWaiting(context.Background(), ""); err != nil || len(left) != 0 {
			t.Errorf("%v still wait (%v), want the end withdrawn", left, err)
		}
	})
}

// An end that cannot be kept is not acknowledged: nothing was said yet.
func TestOutbox_AnAnswerThatIsNotKeptIsAnError(t *testing.T) {
	r := newDay2Rig(t, answer{http.StatusConflict, `{"error":"refused"}`})
	r.h.Outbox = noInsert{&memOutbox{}}
	if err := r.deliver("k"); !errors.Is(err, errEnded) {
		t.Errorf("the refusal could not be kept: %v, want an error so that the event comes again", err)
	}
	if n := len(r.pub.events()); n != 0 {
		t.Errorf("%d events were sent that are not kept", n)
	}
	if s := r.jobs.get("k").Status; s == "failed" {
		t.Error("the Job has ended and nobody will be told")
	}
}

type noInsert struct{ outboxStore }

func (noInsert) AddOutgoing(context.Context, *store.Outgoing) error { return errEnded }

// The broker refuses org_created. The Organization is asked for once, and its
// event arrives when the broker answers again.
func TestOutbox_AnOrganizationIsMadeOnceWhileTheBrokerRefuses(t *testing.T) {
	h, api, _ := apiHarness(t, http.StatusCreated, `{"organization":"acme"}`)
	b := &broker{refuse: all}
	h.Producer = b
	created := tenantCreatedEvent(t, orderPayload)
	deliver := consumer(t, h)
	for range 2 {
		if err := deliver(created); !errors.Is(err, errBroker) {
			t.Fatalf("org_created is refused: %v, want no acknowledgement", err)
		}
	}
	b.set(nil)
	if err := deliver(created); err != nil {
		t.Fatal(err)
	}
	if ids := b.ids("provision.org_created"); len(ids) != 1 {
		t.Errorf("%d org_created, want 1", len(ids))
	}
	if n := len(api.calls()); n != 1 {
		t.Errorf("the Organization was asked for %d times, want 1", n)
	}
}

// A provision starts although the broker refuses, and starts once however often
// its order comes; provision.started arrives when the broker answers again. A
// start that could not even be kept is made by the next delivery.
func TestOutbox_AnOrderStartsOnceWhileTheBrokerRefuses(t *testing.T) {
	h, _, _ := apiHarness(t, http.StatusCreated, `{}`)
	b := &broker{refuse: all}
	h.Producer = b
	outbox := h.Outbox
	h.Outbox = noInsert{outbox}
	data, err := json.Marshal(orderPlacedData{TenantID: redeliveredOrg, OrderID: "order-1", PlanID: "m", Subdomain: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	order := &events.Event{ID: "evt-order", Type: "order.placed", TenantID: redeliveredOrg, Data: data}
	deliver := consumer(t, h)
	if err := deliver(order); !errors.Is(err, errEnded) {
		t.Fatalf("the start is not kept: %v, want no acknowledgement", err)
	}
	h.Outbox = outbox
	for range 2 {
		if err := deliver(order); !errors.Is(err, errBroker) {
			t.Fatalf("provision.started is refused: %v, want no acknowledgement", err)
		}
	}
	b.set(nil)
	if err := deliver(order); err != nil {
		t.Fatal(err)
	}
	if rows, started := len(rowsOf(t, h)), len(b.ids("provision.started")); rows != 1 || started != 1 {
		t.Errorf("%d rows and %d starts told, want 1 of each", rows, started)
	}
}

// documentStore is a new database of the document store, with its indexes.
func documentStore(t *testing.T) (*store.Store, *mongo.Database) {
	t.Helper()
	uri := os.Getenv("PROVISIONING_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("PROVISIONING_TEST_MONGO_URI names no document store")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	name := fmt.Sprintf("test_%d", time.Now().UnixNano())
	s, ctx := store.New(client, name), context.Background()
	if err := errors.Join(s.EnsureJobIndexes(ctx), s.EnsureProvisionIndexes(ctx), s.EnsureOutboxIndexes(ctx)); err != nil {
		t.Fatal(err)
	}
	return s, client.Database(name)
}

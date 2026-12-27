// outgoing_test.go — the events that are stored in the record they speak of:
// refused at first, they leave once; what a process leaves behind, the next
// one sends. The incoming events that come again are in publish_refused_test.go.

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// memProvisions is a provisionStore in memory; inflight is by tenant id.
type memProvisions struct {
	*fakeDedupStore
	jobs *memJobs
	// listErrs, endErrs: how many more calls fail.
	listErrs, endErrs int
}

func newMemProvisions(ps ...*store.Provision) *memProvisions {
	m := &memProvisions{fakeDedupStore: newFakeDedupStore()}
	for _, p := range ps {
		m.inflight[p.TenantID] = p
	}
	return m
}

func (m *memProvisions) byID(id string) *store.Provision {
	for _, p := range m.inflight {
		if p.ID == id {
			return p
		}
	}
	return nil
}

func (m *memProvisions) GetProvision(_ context.Context, id string) (*store.Provision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.byID(id)
	if p == nil {
		return nil, nil
	}
	c := *p
	c.Steps = append([]store.ProvisionStep(nil), p.Steps...)
	return &c, nil
}

func (m *memProvisions) UpdateProvision(_ context.Context, id string, p *store.Provision) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old := m.byID(id); old != nil {
		c := *p
		c.OutgoingStart, c.OutgoingEnd = old.OutgoingStart, old.OutgoingEnd
		m.inflight[p.TenantID] = &c
	}
	return nil
}

func (m *memProvisions) EndProvision(ctx context.Context, id string, p *store.Provision, out store.Outgoing) error {
	m.mu.Lock()
	if m.endErrs > 0 {
		m.endErrs--
		m.mu.Unlock()
		return errors.New("the database is away")
	}
	if old := m.byID(id); old != nil {
		old.OutgoingEnd = &out
	}
	m.mu.Unlock()
	return m.UpdateProvision(ctx, id, p)
}

func (m *memProvisions) UpdateStep(_ context.Context, id string, i int, step store.ProvisionStep) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.byID(id); p != nil && i < len(p.Steps) {
		p.Steps[i] = step
	}
	return nil
}

func (m *memProvisions) ClearOutgoing(_ context.Context, pending store.Pending) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.byID(pending.RecordID)
	if p == nil {
		return nil
	}
	if pending.Slot == store.ProvisionOutgoingStart {
		p.OutgoingStart = nil
	} else {
		p.OutgoingEnd = nil
	}
	return nil
}

func (m *memProvisions) ListOutgoing(context.Context) ([]store.Pending, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.listErrs > 0 {
		m.listErrs--
		return nil, errors.New("the database is away")
	}
	var out []store.Pending
	for _, p := range m.inflight {
		if p.OutgoingEnd != nil {
			out = append(out, store.Pending{RecordID: p.ID, Slot: store.ProvisionOutgoingEnd, Event: *p.OutgoingEnd})
		}
	}
	if m.jobs != nil {
		m.jobs.mu.Lock()
		defer m.jobs.mu.Unlock()
		for _, j := range m.jobs.byKey {
			if j.Outgoing != nil {
				out = append(out, store.Pending{RecordID: j.ID, Slot: store.JobOutgoing, Event: *j.Outgoing})
			}
		}
	}
	return out, nil
}

// waiting says how many events the provisions still hold.
func (m *memProvisions) waiting() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, p := range m.inflight {
		if p.OutgoingStart != nil {
			n++
		}
		if p.OutgoingEnd != nil {
			n++
		}
	}
	return n
}

func runningProvision() *store.Provision {
	return &store.Provision{
		ID: "prov-1", TenantID: "org-1", Status: "provisioning",
		Steps: []store.ProvisionStep{{Name: "one", Status: "running"}, {Name: "two", Status: "pending"}},
	}
}

func setCompleted(p *store.Provision) { p.Status = "completed" }

// TestOutgoing_AProvisionIsAnnouncedAfterARefusal — start and both ends.
func TestOutgoing_AProvisionIsAnnouncedAfterARefusal(t *testing.T) {
	clearK8sEnv(t)
	cases := []struct {
		event, status string
		act           func(*Handler)
		provisions    *memProvisions
	}{
		{"provision.started", "", func(h *Handler) {
			for range 2 { // the second order.placed finds the first one's Provision
				if _, err := h.startProvisioning(context.Background(), "org-1", "o-1", "m", nil, "acme"); err != nil {
					t.Error(err)
				}
			}
		}, newMemProvisions()},
		{"provision.completed", "completed", func(h *Handler) {
			e, err := events.NewEvent("provision.completed", "provisioning", "org-1", map[string]string{})
			h.finishProvision(context.Background(), "prov-1", e, err, setCompleted)
		}, newMemProvisions(runningProvision())},
		{"provision.failed", "failed", func(h *Handler) {
			h.failProvision(context.Background(), "prov-1", "org-1", 0, "the reason")
		}, newMemProvisions(runningProvision())},
	}
	for _, c := range cases {
		t.Run(c.event, func(t *testing.T) {
			pub := &refusingPublisher{refusals: 1}
			h := &Handler{Producer: pub, Provisions: c.provisions, Jobs: newMemJobs()}
			c.act(h)
			if c.provisions.waiting() != 1 {
				t.Errorf("%d events are stored while the broker refuses, want 1", c.provisions.waiting())
			}
			pub.arrivesOnce(t, c.event)
			if !eventually(time.Second, func() bool { return c.provisions.waiting() == 0 }) {
				t.Error("the sent event is still stored and would leave again at the next start")
			}
			if c.status != "" {
				if p, _ := c.provisions.GetProvision(context.Background(), "prov-1"); p.Status != c.status {
					t.Errorf("status %q, want %q", p.Status, c.status)
				}
			}
		})
	}
}

// TestOutgoing_AJobsEndIsAnnouncedAfterARefusal — the detached wait of a day-2
// change has no incoming event left.
func TestOutgoing_AJobsEndIsAnnouncedAfterARefusal(t *testing.T) {
	for event, status := range map[string]string{
		"provision.app_ready": "succeeded", "provision.app_removed": "succeeded", "provision.app_failed": "failed",
	} {
		t.Run(event, func(t *testing.T) {
			jobs, pub := newMemJobs(), &refusingPublisher{refusals: 1}
			job := day2Fresh("k-1")
			job.ID = "job-1"
			jobs.put(job)
			h := &Handler{Producer: pub, Jobs: jobs}
			e, err := events.NewEvent(event, "provisioning", "t-1", map[string]string{})
			h.finishJob(context.Background(), job, status, "", e, err)
			pub.arrivesOnce(t, event)
			if !eventually(time.Second, func() bool { return jobs.get("k-1").Outgoing == nil }) {
				t.Error("the sent event is still stored")
			}
			if got := jobs.get("k-1").Status; got != status {
				t.Errorf("status %q, want %q", got, status)
			}
		})
	}
}

// TestOutgoing_TheDatabaseIsAway — the end is neither announced nor lost
// before it is written: a delivery that cannot write it is not acknowledged,
// and a detached wait goes on until it is written.
func TestOutgoing_TheDatabaseIsAway(t *testing.T) {
	r := newDay2Rig(t, answer{http.StatusUnprocessableEntity, `{"error":"blueprint-schema"}`})
	r.jobs.endErrs = 1
	if err := r.deliver("k-1"); err == nil {
		t.Error("the delivery was acknowledged although its end was not written")
	}
	if n := len(r.failures()); n != 0 {
		t.Errorf("%d failures announced before the end was written", n)
	}
	if err := r.deliver("k-1"); err != nil {
		t.Error(err)
	}
	if n := len(r.failures()); n != 1 {
		t.Errorf("%d failures announced, want 1", n)
	}

	provisions, pub := newMemProvisions(runningProvision()), &refusingPublisher{}
	provisions.endErrs = 1
	h := &Handler{Producer: pub, Provisions: provisions}
	h.failProvision(context.Background(), "prov-1", "org-1", 0, "the reason")
	if len(pub.events()) != 0 {
		t.Error("the end was announced before it was written")
	}
	pub.arrivesOnce(t, "provision.failed")
}

// TestOutgoing_TheNextProcessSendsWhatIsLeft — SendLeftovers, with the
// database away at first.
func TestOutgoing_TheNextProcessSendsWhatIsLeft(t *testing.T) {
	stored := func(eventType, id string) *store.Outgoing {
		e, err := events.NewEvent(eventType, "provisioning", "org-1", map[string]string{})
		if err != nil {
			t.Fatal(err)
		}
		e.ID = id
		body, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		return &store.Outgoing{ID: id, Body: body}
	}
	jobs, p, job := newMemJobs(), runningProvision(), day2Fresh("k-1")
	p.OutgoingEnd = stored("provision.completed", "e-provision")
	job.ID, job.Outgoing = "job-1", stored("provision.app_ready", "e-job")
	jobs.put(job)
	provisions := newMemProvisions(p)
	provisions.jobs, provisions.listErrs = jobs, 1

	pub := &refusingPublisher{}
	h := &Handler{Producer: pub, Provisions: provisions, Jobs: jobs}
	h.SendLeftovers(context.Background())
	h.SendLeftovers(context.Background()) // a second start sends nothing more
	pub.arrivesOnce(t, "provision.completed")
	pub.arrivesOnce(t, "provision.app_ready")
	if e := pub.byType("provision.app_ready"); e == nil || e.ID != "e-job" {
		t.Errorf("the event left as %+v, want the stored id e-job", e)
	}
}

// confirmationLost stores the first event and still reports an error.
type confirmationLost struct {
	events.BrokerPublisher
	lost bool
}

func (p *confirmationLost) Publish(ctx context.Context, topic string, e *events.Event) error {
	if err := p.BrokerPublisher.Publish(ctx, topic, e); err != nil {
		return err
	}
	if !p.lost {
		p.lost = true
		return errors.New("the confirmation is lost")
	}
	return nil
}

// TestOutgoing_TheConfirmationIsLost — the answer goes out twice under one id,
// and the broker keeps one.
func TestOutgoing_TheConfirmationIsLost(t *testing.T) {
	b := startBroker(t)
	h, _ := organizationsRig(t, b, "acme")
	h.Producer = &confirmationLost{BrokerPublisher: h.Producer}
	event := tenantDeletedEvent(t, time.Now())
	event.ID = "e-removed"
	if err := h.handleTenantDeleted(context.Background(), event); err == nil {
		t.Fatal("the event was acknowledged without a confirmation")
	}
	if err := h.handleTenantDeleted(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if n := b.stored()["provision.tenant_removed org-a"]; n != 1 {
		t.Errorf("the answer is in the stream %d times, want 1", n)
	}
}

// TestOutgoing_TheRecordIsGone — nothing is sent for ever for a Provision that
// was removed.
func TestOutgoing_TheRecordIsGone(t *testing.T) {
	lines, pub := captureLog(t), &refusingPublisher{}
	h := &Handler{Producer: pub, Provisions: newMemProvisions()}
	h.failProvision(context.Background(), "prov-gone", "org-1", 0, "the reason")
	if lines.with("its record does not exist", "prov-gone") == "" || len(pub.events()) != 0 {
		t.Error("want an ERROR line that names the record, and no event")
	}
}

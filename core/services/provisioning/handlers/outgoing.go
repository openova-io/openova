package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// How an event leaves this service: a transactional outbox, at-least-once.
//
// An event is stored in the document of the record it speaks about, in the
// write that changes the record (store.Outgoing): the end of a Job, the start
// and end of a Provision, the answer to an incoming event (incoming.go). `send`
// takes the stored events of one Organization to the broker, in the order in
// which they were written, and clears each one when the broker has accepted
// it. It stops at the first one that is refused: a later event never passes an
// earlier one. A late `app_ready` after an `app_removed` would put the removed
// Application back.
//
// `send` runs right after each write. RunSender runs it again for whatever
// still waits, also for what an earlier or a parallel process of this service
// stored: a retry of this service's own outbox in its own database. It asks no
// other service anything.
//
// The store gives each number of an Organization once, also to two processes that
// ask at the same time (store.NextSequence). Taking the number and storing the
// event is one step only under a lock of this process. Two processes run side
// by side for the moments of a rolling update: of two events of one
// Organization that both write within the same milliseconds, the one with the
// higher number may then be stored, and leave, first.
//
// Only `provision.step` is sent once and may be lost (publishStep).

const (
	publishTimeout = 3 * time.Second
	recordTimeout  = 10 * time.Second
	resendFirst    = 5 * time.Second
	resendLast     = 5 * time.Minute
	// senderLast is the longest pause of RunSender between two passes while some
	// event does not leave. A refused event looks the same as a broker that is
	// away, so the event of one Organization that is refused for good keeps
	// every pass failing. Each pass tries every Organization, so this pause bounds
	// how long the others wait once the broker takes events again: it stays
	// well below one minute.
	senderLast = 30 * time.Second
	// senderIdle is the pause of RunSender while nothing waits.
	senderIdle = time.Minute
	// keepJobs is how long a Job is kept after its end. Its idempotency key
	// makes a repeated request do nothing, so it must outlive the repetitions:
	// the broker brings an event again for RedeliverFor at most, and resumeOpen
	// goes on with one that is still open after that. The record of a refusal
	// for good is kept without end (store.RefusedJobPrefix): a later order asks
	// for it at any time.
	keepJobs = 90 * 24 * time.Hour
	// forgetJobsEvery is the pause between two removals of old Jobs: each reads
	// all of them.
	forgetJobsEvery = 24 * time.Hour
	// sendersAtOnce bounds how many Organizations RunSender serves at a time.
	sendersAtOnce = 16
)

// provisionStore is the part of the store the provisioning of an order uses.
type provisionStore interface {
	provisionDedupStore
	GetProvision(ctx context.Context, id string) (*store.Provision, error)
	UpdateProvision(ctx context.Context, id string, p *store.Provision) error
	EndProvision(ctx context.Context, id string, p *store.Provision, out store.Outgoing) error
	UpdateStep(ctx context.Context, provisionID string, stepIndex int, step store.ProvisionStep) error
}

func (h *Handler) provisions() provisionStore {
	if h.Provisions != nil {
		return h.Provisions
	}
	return h.Store
}

// outboxStore is the part of the store that holds the events: those that still
// go out and those that came in.
type outboxStore interface {
	NextSequence(ctx context.Context, org string) (int64, error)
	ListOutgoing(ctx context.Context, org string) ([]store.Pending, error)
	ClearOutgoing(ctx context.Context, p store.Pending) error
	TakeIncoming(ctx context.Context, in store.Incoming) (store.Incoming, error)
	EndIncoming(ctx context.Context, id string, answer *store.Outgoing) error
	OpenIncoming(ctx context.Context, before time.Time) ([]store.Incoming, error)
	ReceivedFor(ctx context.Context, org, eventType string) (bool, error)
	ForgetIncoming(ctx context.Context, before time.Time) error
	ForgetJobs(ctx context.Context, before time.Time) (int64, error)
}

func (h *Handler) outboxStore() outboxStore {
	if h.Outbox != nil {
		return h.Outbox
	}
	return h.Store
}

// outbox is what the sending needs in memory. The zero value is ready to use.
type outbox struct {
	writing  keyedLocks // the number of an event and its write are one step
	sending  keyedLocks // one sender per Organization
	handling keyedLocks // one incoming event per Organization (handleOnce)
	accepted sync.Map   // ids the broker accepted and the store did not clear yet
	watched  sync.Map   // provisions whose workflow runs in this process
	once     sync.Once
	wake     chan struct{}
}

func (o *outbox) wakeup() chan struct{} {
	o.once.Do(func() { o.wake = make(chan struct{}, 1) })
	return o.wake
}

// keyedLocks is one mutex per key, kept only while somebody uses it.
type keyedLocks struct {
	mu   sync.Mutex
	held map[string]*keyedLock
}

type keyedLock struct {
	sync.Mutex
	users int
}

// lock takes the key's mutex and returns its release.
func (k *keyedLocks) lock(key string) func() {
	k.mu.Lock()
	l := k.held[key]
	if l == nil {
		if k.held == nil {
			k.held = map[string]*keyedLock{}
		}
		l = &keyedLock{}
		k.held[key] = l
	}
	l.users++
	k.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		k.mu.Lock()
		defer k.mu.Unlock()
		if l.users--; l.users == 0 {
			delete(k.held, key)
		}
	}
}

// detached is a context for a write or a send that must not end with the
// caller: the wait of a cancelled day-2 Job still has its outcome to announce.
func detached(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}

// publish sends one event and says whether the broker accepted it.
func (h *Handler) publish(ctx context.Context, event *events.Event) error {
	if h.Producer == nil {
		return fmt.Errorf("publish %s: no broker is configured", event.Type)
	}
	ctx, cancel := detached(ctx, publishTimeout)
	defer cancel()
	if err := h.Producer.Publish(ctx, topicProvisionEvents, event); err != nil {
		return fmt.Errorf("publish %s: %w", event.Type, err)
	}
	return nil
}

// publishStep sends `provision.step` once. It is the one event that may be
// lost: it moves a progress bar, no service acts on it, the Provision already
// holds the step, and a late one would move the bar backwards.
func (h *Handler) publishStep(ctx context.Context, tenantID string, data any) {
	event, err := events.NewEvent("provision.step", "provisioning", tenantID, data)
	if err == nil {
		err = h.publish(ctx, event)
	}
	if err != nil {
		slog.Warn("a progress event was not sent; the provision's record holds the step", "tenant_id", tenantID, "error", err)
	}
}

// derivedID is an event id that follows from its cause: the same cause gives
// the same id, and the broker drops the second copy.
func derivedID(cause, what string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(cause+"/"+what)).String()
}

// announcement is an event together with the write that stores it.
type announcement struct {
	event *events.Event
	out   store.Outgoing
	write func(ctx context.Context, out store.Outgoing) error
}

// newAnnouncement prepares the event of the Organization org. buildErr is the
// error of the events.NewEvent that built the event: that call stands at the
// caller, where its literal type can be found.
func newAnnouncement(org string, event *events.Event, buildErr error, write func(ctx context.Context, out store.Outgoing) error) (*announcement, error) {
	if buildErr != nil {
		return nil, fmt.Errorf("build an event of %s: %w", org, buildErr)
	}
	body, err := json.Marshal(event)
	if err != nil {
		return nil, fmt.Errorf("build %s: %w", event.Type, err)
	}
	if org == "" { // about no Organization: it waits for nothing but itself
		org = event.ID
	}
	return &announcement{event: event, out: store.Outgoing{ID: event.ID, Org: org, Body: body}, write: write}, nil
}

// record gives the event its number and stores it with the change it announces.
func (h *Handler) record(ctx context.Context, a *announcement) error {
	ctx, cancel := detached(ctx, recordTimeout)
	defer cancel()
	defer h.outbox.writing.lock(a.out.Org)()
	seq, err := h.outboxStore().NextSequence(ctx, a.out.Org)
	if err != nil {
		return err
	}
	a.out.Seq = seq
	return a.write(ctx, a.out)
}

// announce records the event and sends it. When the store does not take it, a
// goroutine goes on: nobody else knows of the change yet.
func (h *Handler) announce(ctx context.Context, a *announcement) {
	try := func() bool {
		err := h.record(ctx, a)
		if err == nil {
			h.send(ctx, a.out.Org)
			return true
		}
		slog.Error("a state change and its event are not stored yet",
			"type", a.event.Type, "event_id", a.event.ID, "tenant_id", a.out.Org, "error", err)
		return errors.Is(err, store.ErrNoRecord) // nothing to write it to
	}
	if try() {
		return
	}
	go func() {
		wait := resendFirst
		for {
			<-time.After(wait)
			if try() {
				return
			}
			wait = min(2*wait, resendLast)
		}
	}()
}

// send takes the stored events of the Organization to the broker. What it
// cannot send stays stored, and RunSender comes back to it.
func (h *Handler) send(ctx context.Context, org string) {
	if err := h.sendStored(ctx, org); err != nil {
		select {
		case h.outbox.wakeup() <- struct{}{}:
		default:
		}
	}
}

func (h *Handler) sendStored(ctx context.Context, org string) error {
	defer h.outbox.sending.lock(org)()
	listCtx, cancel := detached(ctx, recordTimeout)
	defer cancel()
	pending, err := h.outboxStore().ListOutgoing(listCtx, org)
	if err != nil {
		slog.Error("the stored outgoing events cannot be read; asked again", "tenant_id", org, "error", err)
		return err
	}
	for i, p := range pending {
		var event events.Event
		if err := json.Unmarshal(p.Event.Body, &event); err != nil {
			slog.Error("a stored outgoing event cannot be read; it stays in its record",
				"event_id", p.Event.ID, "tenant_id", org, "record", p.RecordID, "slot", p.Slot, "error", err)
			continue
		}
		if err := h.sendOne(ctx, p, &event); err != nil {
			slog.Error("an outgoing event is not delivered yet; it is sent again, and the later ones of its Organization wait for it",
				"type", event.Type, "event_id", event.ID, "tenant_id", org, "record", p.RecordID,
				"since", event.Timestamp, "waiting", len(pending)-i, "error", err)
			return err
		}
	}
	return nil
}

func (h *Handler) sendOne(ctx context.Context, p store.Pending, event *events.Event) error {
	if _, done := h.outbox.accepted.Load(p.Event.ID); !done {
		if err := h.publish(ctx, event); err != nil {
			return err
		}
		h.outbox.accepted.Store(p.Event.ID, true)
	}
	ctx, cancel := detached(ctx, recordTimeout)
	defer cancel()
	if err := h.outboxStore().ClearOutgoing(ctx, p); err != nil {
		return err
	}
	h.outbox.accepted.Delete(p.Event.ID)
	return nil
}

// RunSender sends what is stored and not sent until ctx ends, and beside it
// goes on with the incoming events the broker no longer brings (resumeOpen) and
// removes the Jobs that ended long ago. main starts it.
func (h *Handler) RunSender(ctx context.Context) {
	go repeat(ctx, senderIdle, resendLast, nil, h.resumeOpen)
	go repeat(ctx, forgetJobsEvery, resendLast, nil, h.forgetJobs)
	repeat(ctx, senderIdle, senderLast, h.outbox.wakeup(), h.sendAll)
}

// forgetJobs removes the Jobs that ended longer than keepJobs ago, but never
// the record of a refusal for good.
func (h *Handler) forgetJobs(ctx context.Context) error {
	removed, err := h.outboxStore().ForgetJobs(ctx, time.Now().Add(-keepJobs))
	if err != nil {
		slog.Warn("the jobs that ended long ago are not removed yet", "error", err)
		return err
	}
	if removed > 0 {
		slog.Info("jobs that ended long ago are removed", "count", removed)
	}
	return nil
}

// repeat runs pass until ctx ends: after idle, soon after a wake, and after a
// pause that grows up to longest as long as pass fails.
func repeat(ctx context.Context, idle, longest time.Duration, wake <-chan struct{}, pass func(context.Context) error) {
	pause := func(d time.Duration, wake <-chan struct{}) {
		select {
		case <-ctx.Done():
		case <-wake:
			select {
			case <-ctx.Done():
			case <-time.After(resendFirst):
			}
		case <-time.After(d):
		}
	}
	wait := resendFirst
	for ctx.Err() == nil {
		if pass(ctx) == nil {
			wait = resendFirst
			pause(idle, wake)
			continue
		}
		pause(wait, nil)
		wait = min(2*wait, longest)
	}
}

// sendAll sends the stored events of every Organization, a few Organizations
// at a time. It returns an error when some event is still not sent.
func (h *Handler) sendAll(ctx context.Context) error {
	pending, err := h.outboxStore().ListOutgoing(ctx, "")
	if err != nil {
		slog.Error("the stored outgoing events cannot be read; asked again", "error", err)
		return err
	}
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed error
		seen   = map[string]bool{}
		free   = make(chan struct{}, sendersAtOnce)
	)
	for _, p := range pending {
		org := p.Event.Org
		if seen[org] || org == "" {
			continue
		}
		seen[org] = true
		free <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-free; wg.Done() }()
			if err := h.sendStored(ctx, org); err != nil {
				mu.Lock()
				failed = err
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return failed
}

// endJob closes the Job and returns the announcement of its end, which writes
// both together.
func (h *Handler) endJob(job *store.Job, status, message string, event *events.Event, buildErr error) (*announcement, error) {
	a, err := newAnnouncement(job.TenantID, event, buildErr, func(ctx context.Context, out store.Outgoing) error {
		return h.jobs().EndJob(ctx, job.ID, job, out)
	})
	if err != nil {
		return nil, err
	}
	closeJob(job, status, message)
	return a, nil
}

// finishJob ends a Job from its detached wait, where no incoming event is left
// to come again.
func (h *Handler) finishJob(ctx context.Context, job *store.Job, status, message string, event *events.Event, buildErr error) {
	a, err := h.endJob(job, status, message, event, buildErr)
	if err != nil {
		slog.Error("the end of a Job cannot be announced", "job_id", job.ID, "error", err)
		h.finalizeJob(ctx, job, status, message)
		return
	}
	h.announce(ctx, a)
}

// finishProvision reads the Provision, lets end change it and writes it with
// the event that announces the end. The event's id follows from the provision
// and the event's type: two workflows that saw the same end announce it once.
func (h *Handler) finishProvision(ctx context.Context, tenantID, provisionID string, event *events.Event, buildErr error, end func(*store.Provision)) {
	if event != nil {
		event.ID = derivedID(provisionID, event.Type)
	}
	a, err := newAnnouncement(tenantID, event, buildErr, func(ctx context.Context, out store.Outgoing) error {
		p, err := h.provisions().GetProvision(ctx, provisionID)
		if err != nil {
			return err
		}
		if p == nil {
			return fmt.Errorf("end provision %s: %w", provisionID, store.ErrNoRecord)
		}
		end(p)
		return h.provisions().EndProvision(ctx, provisionID, p, out)
	})
	if err != nil {
		slog.Error("the end of a provision cannot be announced", "provision_id", provisionID, "error", err)
		return
	}
	h.announce(ctx, a)
}

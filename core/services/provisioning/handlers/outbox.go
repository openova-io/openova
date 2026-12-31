package handlers

// outbox.go: how an event leaves this service.
//
// The pattern is the transactional outbox. publishEvent keeps the event as a row
// of its own (store.Outgoing) before anything is sent, and the row carries the
// end of the Job or of the provision that the event tells. Then, for each row:
//
//	1. the end is written to the Job or the provision   (repeatable)
//	2. the event is published                           (same id every time)
//	3. the row is marked as sent                        (repeatable)
//
// A process that ends between any two of these leaves the row waiting, and the
// next one goes on from step 1 (RunOutbox).
//
// Delivery is at least once. The id of the event is the idempotency key: it is
// made from what the event tells, so a repeated delivery of its cause makes the
// same event, never a second one. The broker drops a copy that comes within its
// window for duplicates; later copies the receivers know by the id, or by a
// change that was made already.
//
// The ordering boundary is one Organization: its events leave in the order they
// were recorded, and one that is refused holds the later ones of the same
// Organization, and nobody else's. Step 1 waits for no broker: the console shows
// an end although its event has not left.
//
// A received event is acknowledged when no answer to it waits any more (consume).

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// outboxStore is what the sender needs from the store. *store.Store satisfies
// it; tests put one in memory.
type outboxStore interface {
	AddOutgoing(ctx context.Context, o *store.Outgoing) error
	HasOutgoing(ctx context.Context, id string) (bool, error)
	WaitingOutgoing(ctx context.Context, organization string) ([]store.Outgoing, error)
	OrganizationsWaiting(ctx context.Context, cause string) ([]string, error)
	FinishOutgoing(ctx context.Context, id, outcome string) error
}

func (h *Handler) outbox() outboxStore {
	if h.Outbox != nil {
		return h.Outbox
	}
	return h.Store
}

const (
	publishTimeout = 3 * time.Second
	storeTimeout   = 10 * time.Second
	// outboxInterval is how often this service looks into its own outbox for
	// events that were refused, or left by a process that ended.
	outboxInterval = 15 * time.Second
	// outboxSenders is how many Organizations are served at the same time.
	outboxSenders = 8
)

// ending says what an event tells: the end of a Job, the end of a provision, or
// a thing with a name. Each is told once.
type ending struct {
	key       string
	job       *store.Job
	provision *store.Provision
}

func named(key string) ending            { return ending{key: key} }
func endOfJob(j *store.Job) ending       { return ending{key: "job|" + j.ID, job: j} }
func endOf(p *store.Provision) ending    { return ending{key: "provision|" + p.ID, provision: p} }
func answerKey(cause, typ string) string { return "answer|" + cause + "|" + typ }

// eventID is the id of the event that tells key.
func eventID(key string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("provisioning|"+key)).String()
}

type causeKey struct{}

func causeOf(ctx context.Context) string {
	id, _ := ctx.Value(causeKey{}).(string)
	return id
}

// consume handles a received event. An error leaves it unacknowledged, so that
// it comes again: the handler's own, or an answer the broker did not accept.
func (h *Handler) consume(ctx context.Context, event *events.Event, handle func(context.Context, *events.Event) error) error {
	ctx = context.WithValue(ctx, causeKey{}, event.ID)
	if err := handle(ctx, event); err != nil {
		return err
	}
	if event.ID == "" {
		return nil
	}
	waiting, err := h.outbox().OrganizationsWaiting(ctx, event.ID)
	if err != nil {
		return err
	}
	for _, organization := range waiting {
		if err := h.sendOrganization(ctx, organization); err != nil {
			return fmt.Errorf("%s %s: its answer has not left: %w", event.Type, event.ID, err)
		}
	}
	return nil
}

// answered says whether an earlier delivery of the received event came as far as
// this answer. Then its work is done and must not be done again: hours later
// the same name can be another Organization's.
func (h *Handler) answered(ctx context.Context, eventType string) (bool, error) {
	cause := causeOf(ctx)
	if cause == "" {
		return false, nil
	}
	return h.outbox().HasOutgoing(ctx, eventID(answerKey(cause, eventType)))
}

// record keeps the event as an outbox row and tries to send it. An error means
// that it was not kept. A refused publish is no error: the row waits.
func (h *Handler) record(ctx context.Context, event *events.Event, tells []ending) error {
	row := &store.Outgoing{Organization: event.TenantID, Cause: causeOf(ctx)}
	if len(tells) > 0 {
		event.ID = eventID(tells[0].key)
		row.Job, row.Provision = tells[0].job, tells[0].provision
	} else if row.Cause != "" {
		event.ID = eventID(answerKey(row.Cause, event.Type))
	}
	row.ID = event.ID
	var err error
	if row.Event, err = json.Marshal(event); err != nil {
		return fmt.Errorf("encode %s: %w", event.Type, err)
	}
	// What has happened is told also when the caller has gone.
	ctx = context.WithoutCancel(ctx)
	addCtx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	if err := h.outbox().AddOutgoing(addCtx, row); err != nil {
		return fmt.Errorf("%s of %s is not kept: %w", event.Type, event.TenantID, err)
	}
	if err := h.sendOrganization(ctx, event.TenantID); err != nil {
		slog.Warn("an event has not left yet; it is kept and sent again", "type", event.Type,
			"event_id", event.ID, "tenant_id", event.TenantID, "error", err)
	}
	return nil
}

// persist repeats an end that no received event brings again until it is kept.
// It runs in the goroutine whose work ended.
func persist(what string, keep func() error) {
	for wait := time.Second; ; wait = min(2*wait, time.Minute) {
		err := keep()
		if err == nil {
			return
		}
		slog.Error("an end is not kept yet; tried again", "end", what, "again_in", wait.String(), "error", err)
		time.Sleep(wait)
	}
}

// sendOrganization writes the ends the waiting events of one Organization tell,
// then sends the events in their order and stops at the first that does not
// leave. nil: none waits.
func (h *Handler) sendOrganization(ctx context.Context, organization string) error {
	lock, _ := h.sending.LoadOrStore(organization, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()

	listCtx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	rows, err := h.outbox().WaitingOutgoing(listCtx, organization)
	if err != nil {
		return err
	}
	told := rows[:0]
	for _, row := range rows {
		news, err := h.writeEnd(listCtx, &row)
		if err == nil && !news {
			err = h.outbox().FinishOutgoing(listCtx, row.ID, store.OutgoingWithdrawn)
		}
		if err != nil {
			return fmt.Errorf("event %s: %w", row.ID, err)
		}
		if news {
			told = append(told, row)
		}
	}
	for i := range told {
		if err := h.send(ctx, &told[i]); err != nil {
			return fmt.Errorf("event %s: %w", told[i].ID, err)
		}
	}
	return nil
}

// send publishes one event and marks it as sent.
func (h *Handler) send(ctx context.Context, row *store.Outgoing) error {
	var event events.Event
	if err := json.Unmarshal(row.Event, &event); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	pubCtx, cancelPub := context.WithTimeout(ctx, publishTimeout)
	defer cancelPub()
	if err := h.Producer.Publish(pubCtx, topicProvisionEvents, &event); err != nil {
		return fmt.Errorf("publish %s: %w", event.Type, err)
	}
	doneCtx, cancelDone := context.WithTimeout(ctx, storeTimeout)
	defer cancelDone()
	return h.outbox().FinishOutgoing(doneCtx, row.ID, store.OutgoingSent)
}

// writeEnd writes the end a row carries to the Job or the provision it ends. It
// answers false when the end is nobody's news: the launch was refused, or a
// newer one took its place, and its owner already has the reason.
func (h *Handler) writeEnd(ctx context.Context, row *store.Outgoing) (bool, error) {
	if row.Job != nil {
		return true, h.jobs().UpdateJob(ctx, row.Job.ID, row.Job)
	}
	if row.Provision == nil {
		return true, nil
	}
	row.Provision.EndedBy = row.ID
	ended, err := h.provisions().EndProvision(ctx, row.Provision.ID, row.Provision)
	if err != nil {
		return false, err
	}
	if !ended {
		// EndedBy tells the end this very row wrote, here before or in another
		// process, from the end that somebody else wrote.
		p, err := h.provisions().GetProvision(ctx, row.Provision.ID)
		if err != nil {
			return false, err
		}
		if p == nil || p.EndedBy != row.ID {
			slog.Info("a provision ended after its end: not announced", "provision_id", row.Provision.ID, "status", row.Provision.Status)
			return false, nil
		}
	}
	if h.overruled(ctx, row.Provision) {
		slog.Info("a provision ended for a launch that was refused or replaced: not announced", "provision_id", row.Provision.ID, "status", row.Provision.Status)
		return false, nil
	}
	return true, nil
}

// RunOutbox sends what waits in the outbox, at once and then every
// outboxInterval, until ctx ends.
func (h *Handler) RunOutbox(ctx context.Context) {
	tick := time.NewTicker(outboxInterval)
	defer tick.Stop()
	for {
		h.sendWaiting(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// sendWaiting goes once through every Organization with a waiting event.
func (h *Handler) sendWaiting(ctx context.Context) {
	listCtx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	waiting, err := h.outbox().OrganizationsWaiting(listCtx, "")
	if err != nil {
		slog.Error("the outbox cannot be read; it is read again", "again_in", outboxInterval.String(), "error", err)
		return
	}
	var all sync.WaitGroup
	free := make(chan struct{}, outboxSenders)
	for _, organization := range waiting {
		free <- struct{}{}
		all.Add(1)
		go func() {
			defer func() { <-free; all.Done() }()
			if err := h.sendOrganization(ctx, organization); err != nil {
				slog.Warn("events of an Organization wait for the broker", "tenant_id", organization, "error", err)
			}
		}()
	}
	all.Wait()
}

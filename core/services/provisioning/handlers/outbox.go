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
// What sends a waiting row again is an event:
//
//   - the received event that caused it: that one is acknowledged only when no
//     answer to it waits any more (consume), so the broker delivers it again;
//   - the start of a process (RunOutbox);
//   - a notice of Handler.Wake: the broker's or the store's connection is back;
//   - the next event this process sends after one was refused: the broker takes
//     events again (sentAgain);
//   - the refusal itself: it asks for one more look outboxRetry later
//     (tryAgainLater). A broker can refuse and take events again while its
//     connection stays, and then nobody gives a notice.

import (
	"cmp"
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

// outboxStore is what the sender needs from the store. *store.Store satisfies
// it; tests put one in memory.
type outboxStore interface {
	AddOutgoing(ctx context.Context, o *store.Outgoing) error
	HasOutgoing(ctx context.Context, id string) (bool, error)
	WaitingOutgoing(ctx context.Context, organization string) ([]store.Outgoing, error)
	OrganizationsWaiting(ctx context.Context, cause string) ([]string, error)
	FinishOutgoing(ctx context.Context, id, outcome string) error
	MarkWaiting(ctx context.Context) error
	ForgetOutgoing(ctx context.Context, before time.Time) (int64, error)
}

// Wake asks RunOutbox to look at the outbox. It holds one notice: a notice that
// comes while a look is under way is answered by one more look. The zero value
// takes no notice.
type Wake chan struct{}

// NewWake returns a Wake that holds a notice until RunOutbox takes it.
func NewWake() Wake { return make(Wake, 1) }

// Notice never waits.
func (w Wake) Notice() {
	select {
	case w <- struct{}{}:
	default:
	}
}

// keeping is an end that the store has not taken yet.
type keeping struct {
	what string
	keep func() error
}

// unkept holds the ends that the store refused, in the memory of this process.
type unkept struct {
	mu     sync.Mutex
	ends   []keeping
	trying bool // RunOutbox has taken ends out and tries them now
}

func (u *unkept) add(k keeping) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ends = append(u.ends, k)
}

func (u *unkept) take() []keeping {
	u.mu.Lock()
	defer u.mu.Unlock()
	ends := u.ends
	u.ends, u.trying = nil, true
	return ends
}

func (u *unkept) tried() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.trying = false
}

func (u *unkept) any() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.ends) > 0
}

// waits is any, also while the ends are tried again: a refusal puts them back.
func (u *unkept) waits() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.trying || len(u.ends) > 0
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
	// outboxSenders is how many Organizations are served at the same time.
	outboxSenders = 8
	// outboxRetry is the pause after a refusal. An event leaves within one minute
	// of the broker taking events again: this pause, and the look that follows.
	outboxRetry = 30 * time.Second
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

// markEarlier makes the waiting rows of an earlier version visible to the list
// that follows. While the service is replaced, that version still writes rows
// without a mark, and a later event of the same Organization must not leave
// before them. It reads the whole outbox, so it ends with the first
// forgetFinished.
func (h *Handler) markEarlier(ctx context.Context) error {
	if h.alone.Load() {
		return nil
	}
	return h.outbox().MarkWaiting(ctx)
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
	if err := h.markEarlier(ctx); err != nil {
		return err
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
	if h.unkept.any() {
		h.Wake.Notice() // the store takes rows again
	}
	if err := h.sendOrganization(ctx, event.TenantID); err != nil {
		slog.Warn("an event has not left yet; it is kept and sent again", "type", event.Type,
			"event_id", event.ID, "tenant_id", event.TenantID, "error", err)
	}
	return nil
}

// persist keeps an end that no received event brings again: the event that began
// the work was acknowledged long before. An end the store refuses stays in the
// memory of this process, and RunOutbox keeps it at its next notice. The first
// one is given here: the store may have come back since the refusal.
func (h *Handler) persist(what string, keep func() error) {
	if !h.keep(keeping{what, keep}) {
		h.Wake.Notice()
	}
}

func (h *Handler) keep(k keeping) bool {
	err := k.keep()
	if err != nil {
		slog.Error("an end is not kept yet; it is kept when the store answers again", "end", k.what, "error", err)
		h.unkept.add(k)
		h.tryAgainLater()
	}
	return err == nil
}

// sendOrganization writes the ends the waiting events of one Organization tell,
// then sends the events in their order and stops at the first that does not
// leave. nil: none waits.
func (h *Handler) sendOrganization(ctx context.Context, organization string) (err error) {
	defer func() {
		if err != nil {
			h.held.Store(true)
			h.tryAgainLater()
		}
	}()
	lock, _ := h.sending.LoadOrStore(organization, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()

	listCtx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	if err := h.markEarlier(listCtx); err != nil {
		return err
	}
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
	if err := h.outbox().FinishOutgoing(doneCtx, row.ID, store.OutgoingSent); err != nil {
		return err
	}
	h.sentAgain()
	return nil
}

// sentAgain gives a notice when an event has left after another one did not.
// Each notice is paid for by a row that is finished, so an event that is refused
// for ever cannot keep RunOutbox busy.
func (h *Handler) sentAgain() {
	if h.held.CompareAndSwap(true, false) {
		h.Wake.Notice()
	}
}

// tryAgainLater asks for one look after a pause. However many events are refused
// meanwhile, one look is on its way; while nothing is refused, none is.
func (h *Handler) tryAgainLater() {
	if h.retrying.CompareAndSwap(false, true) {
		time.AfterFunc(cmp.Or(h.retryAfter, outboxRetry), func() {
			h.retrying.Store(false)
			h.Wake.Notice()
		})
	}
}

// writeEnd writes the end a row carries to the Job or the provision it ends. It
// answers false when the end is nobody's news: the launch was refused, or a
// newer one took its place, and its owner already has the reason. A Job that has
// no record any more has no place for its end: the end is told, and the later
// events of its Organization do not wait for a record that never comes back.
func (h *Handler) writeEnd(ctx context.Context, row *store.Outgoing) (bool, error) {
	if row.Job != nil {
		err := h.jobs().UpdateJob(ctx, row.Job.ID, row.Job)
		if errors.Is(err, store.ErrNoJob) {
			slog.Warn("a job ended and has no record any more: its end is told all the same", "job_id", row.Job.ID, "tenant_id", row.Organization)
			err = nil
		}
		return true, err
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

// RunOutbox sends what waits in the outbox, at once and then at every notice of
// Wake, until ctx ends. The first look finds what an earlier process left. What
// is finished long ago is removed beside it (forgetDaily).
func (h *Handler) RunOutbox(ctx context.Context) {
	h.forgetDaily(ctx, cmp.Or(h.forgetAfter, forgetFirst))
	for {
		for _, k := range h.unkept.take() {
			h.keep(k)
		}
		h.unkept.tried()
		h.sendWaiting(ctx)
		select {
		case <-ctx.Done():
			return
		case <-h.Wake:
		}
	}
}

// sendWaiting goes once through every Organization with a waiting event.
func (h *Handler) sendWaiting(ctx context.Context) {
	listCtx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	err := h.markEarlier(listCtx)
	var waiting []string
	if err == nil {
		waiting, err = h.outbox().OrganizationsWaiting(listCtx, "")
	}
	if err != nil {
		h.held.Store(true)
		h.tryAgainLater()
		slog.Error("the outbox cannot be read; it is read again later", "error", err)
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

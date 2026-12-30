package store

// The outbox of event notifications.
//
// Every accepted change of a consent's state other than its creation, and every change of a
// payment's status, appends one Event in the same write as the change: in Memory under the one
// lock, in Postgres in the one transaction. An event is therefore never lost when the change is
// kept and never invented when the change is refused. When the partner client has an event
// subscription with a callback address at that moment, the same write adds one pending delivery
// of the event; a relay claims due deliveries under a lease and writes their outcome, and only the
// holder of the lease may. A delivered or cancelled delivery keeps its state. The partner can also
// read its events through the poll and acknowledge them, which publishes them and cancels their
// pending deliveries.

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/openova-io/openova/products/fingate/internal/consent"
)

// EventResourceUpdate is the type of every event of the outbox: a resource changed.
const EventResourceUpdate = "urn:uk:org:openbanking:events:resource-update"

// The resource types (rty) of the events.
const (
	RTYAccountAccessConsent     = "account-access-consent"
	RTYPaymentConsent           = "domestic-payment-consent"
	RTYFundsConfirmationConsent = "funds-confirmation-consent"
	RTYVRPConsent               = "domestic-vrp-consent"
	RTYPayment                  = "domestic-payment"
	RTYVRPPayment               = "domestic-vrp"
)

// paymentRTY returns the resource type of the events of a payment: a recurring payment is a
// payment of a VRP consent, read under its own address.
func paymentRTY(recurring bool) string {
	if recurring {
		return RTYVRPPayment
	}
	return RTYPayment
}

// PollLimit is the most events one poll returns.
const PollLimit = 100

// consentRTY holds the resource type of the consents of each family.
var consentRTY = map[consent.Family]string{
	consent.AccountAccess:     RTYAccountAccessConsent,
	consent.Payment:           RTYPaymentConsent,
	consent.FundsConfirmation: RTYFundsConfirmationConsent,
	consent.VRP:               RTYVRPConsent,
}

// ConsentRTY returns the resource type of the events of a consent of the family f.
func ConsentRTY(f consent.Family) (string, error) {
	rty, ok := consentRTY[f]
	if !ok {
		return "", fmt.Errorf("store: the consent family %q has no resource type for its events", f)
	}
	return rty, nil
}

// Event is one event of the outbox.
type Event struct {
	JTI         string // the identifier the partner sees
	Type        string // EventResourceUpdate
	ClientID    string // the partner client the resource belongs to
	RID         string // the identifier of the resource
	RTY         string // the type of the resource
	CreatedAt   time.Time
	PublishedAt time.Time // zero until the event reached the partner
}

// Subscription is the event subscription of one partner client.
type Subscription struct {
	ID          string
	ClientID    string
	CallbackURL string   // empty: the client polls and nothing is pushed
	EventTypes  []string // nil: every type
	Version     string
	CreatedAt   time.Time
}

func (s Subscription) check() error {
	if s.ID == "" || s.ClientID == "" || s.Version == "" {
		return fmt.Errorf("store: a subscription needs an identifier, a client and a version, got %q, %q, %q", s.ID, s.ClientID, s.Version)
	}
	return nil
}

// Delivery is one claimed push of an event to the partner's callback address.
type Delivery struct {
	ID          int64
	Event       Event
	CallbackURL string
	Attempt     int    // the failures before this claim
	Lease       string // names the claim; only its holder writes the outcome
}

// ErrStale is returned when the outcome of a delivery is written by a claim that no longer holds
// it: another relay claimed it again after the lease ended, or it is no longer pending.
var ErrStale = errors.New("store: the delivery's lease was lost")

// ErrNoSubscription is returned for an event subscription that does not exist for the client.
var ErrNoSubscription = errors.New("store: event subscription not found")

// ErrSubscribed is returned when the client has an event subscription already.
var ErrSubscribed = errors.New("store: the client has an event subscription already")

// The states of a delivery.
const (
	deliveryPending   = "pending"
	deliveryDelivered = "delivered"
	deliveryDead      = "dead"
	deliveryCancelled = "cancelled"
)

// Outbox keeps the events, their deliveries and the event subscriptions.
type Outbox interface {
	// Subscribe stores the subscription of a client that has none, else returns an error that
	// wraps ErrSubscribed.
	Subscribe(ctx context.Context, s Subscription) (Subscription, error)
	// Subscriptions returns the subscriptions of the client: none or one.
	Subscriptions(ctx context.Context, clientID string) ([]Subscription, error)
	// ChangeSubscription changes the callback address, the event types and the version of the
	// subscription s.ID of the client s.ClientID, or returns an error that wraps ErrNoSubscription.
	// When the callback address is removed, the pending deliveries of the client are cancelled.
	ChangeSubscription(ctx context.Context, s Subscription) (Subscription, error)
	// Unsubscribe deletes the subscription id of the client and cancels its pending and dead
	// deliveries, or returns an error that wraps ErrNoSubscription.
	Unsubscribe(ctx context.Context, clientID, id string) error
	// Poll publishes the client's own unpublished events named in ack and setErrs (an event the
	// client reported an error for reached it too; the error text is not kept), cancels their
	// pending and dead deliveries, so a replay never pushes an event the client has, and returns at
	// most max of the client's unpublished events, oldest first, with whether more are left.
	// Another client's or an unknown identifier is ignored. max is 0 to PollLimit.
	Poll(ctx context.Context, clientID string, ack []string, setErrs map[string]string, max int) ([]Event, bool, error)
	// Claim leases at most max due pending deliveries of unpublished events whose client has a
	// callback address: their next attempt moves to the end of the lease.
	Claim(ctx context.Context, lease time.Duration, max int) ([]Delivery, error)
	// Delivered records the partner's answer of success, status, and publishes the event.
	Delivered(ctx context.Context, d Delivery, status int) error
	// Failed records a failure, with the answer's status or 0 when none came. The delivery is
	// tried again after the wait after, or is dead when after is 0 or less.
	Failed(ctx context.Context, d Delivery, status int, after time.Duration) error
}

var (
	_ Outbox = (*Memory)(nil)
	_ Outbox = (*Postgres)(nil)
)

func checkPoll(max int) error {
	if max < 0 || max > PollLimit {
		return fmt.Errorf("store: a poll returns 0 to %d events, not %d", PollLimit, max)
	}
	return nil
}

func checkClaim(lease time.Duration, max int) error {
	if lease <= 0 || max <= 0 {
		return fmt.Errorf("store: a claim needs a lease and a number of deliveries, got %s and %d", lease, max)
	}
	return nil
}

// acked returns the identifiers a poll acknowledges: those of ack and those the client reported an
// error for.
func acked(ack []string, setErrs map[string]string) map[string]bool {
	out := make(map[string]bool, len(ack)+len(setErrs))
	for _, j := range ack {
		out[j] = true
	}
	for j := range setErrs {
		out[j] = true
	}
	return out
}

// The outbox of Memory. The caller of every function below that has no context holds m.mu.

type memEvent struct {
	ev Event
}

type memDelivery struct {
	id      int64
	event   int // the index of the event in m.events
	attempt int
	state   string
	nextAt  time.Time
	status  int
	at      time.Time
	lease   string
}

// appendEvent appends one event and, when the client has a callback address, its delivery.
func (m *Memory) appendEvent(clientID, rid, rty string, at time.Time) {
	m.events = append(m.events, memEvent{ev: Event{JTI: rand.Text(), Type: EventResourceUpdate, ClientID: clientID,
		RID: rid, RTY: rty, CreatedAt: at}})
	if s, ok := m.subs[clientID]; ok && s.CallbackURL != "" {
		m.deliveries = append(m.deliveries, memDelivery{id: int64(len(m.deliveries) + 1), event: len(m.events) - 1,
			state: deliveryPending, nextAt: at, at: at})
	}
}

// cancel cancels the deliveries of the client's events, or of the event index only when
// event is 0 or more, whose state is one of states.
func (m *Memory) cancel(clientID string, event int, at time.Time, states ...string) {
	for i := range m.deliveries {
		d := &m.deliveries[i]
		if !slices.Contains(states, d.state) || m.events[d.event].ev.ClientID != clientID || (event >= 0 && d.event != event) {
			continue
		}
		d.state, d.at, d.lease = deliveryCancelled, at, ""
	}
}

// held returns the delivery d when the claim d still holds it.
func (m *Memory) held(d Delivery) (*memDelivery, error) {
	if d.ID < 1 || d.ID > int64(len(m.deliveries)) {
		return nil, fmt.Errorf("%w: delivery %d", ErrStale, d.ID)
	}
	cur := &m.deliveries[d.ID-1]
	if d.Lease == "" || cur.lease != d.Lease || cur.state != deliveryPending {
		return nil, fmt.Errorf("%w: delivery %d", ErrStale, d.ID)
	}
	return cur, nil
}

func cloneSubscription(s Subscription) Subscription {
	s.EventTypes = slices.Clone(s.EventTypes)
	return s
}

// Subscribe implements Outbox.
func (m *Memory) Subscribe(_ context.Context, s Subscription) (Subscription, error) {
	if err := s.check(); err != nil {
		return Subscription{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.subs[s.ClientID]; ok {
		return Subscription{}, fmt.Errorf("%w: %s", ErrSubscribed, s.ClientID)
	}
	for _, other := range m.subs {
		if other.ID == s.ID {
			return Subscription{}, fmt.Errorf("store: the event subscription %s exists already", s.ID)
		}
	}
	s = cloneSubscription(s)
	s.CreatedAt = m.now()
	m.subs[s.ClientID] = s
	return cloneSubscription(s), nil
}

// Subscriptions implements Outbox.
func (m *Memory) Subscriptions(_ context.Context, clientID string) ([]Subscription, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.subs[clientID]
	if !ok {
		return nil, nil
	}
	return []Subscription{cloneSubscription(s)}, nil
}

// ChangeSubscription implements Outbox.
func (m *Memory) ChangeSubscription(_ context.Context, s Subscription) (Subscription, error) {
	if err := s.check(); err != nil {
		return Subscription{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.subs[s.ClientID]
	if !ok || cur.ID != s.ID {
		return Subscription{}, fmt.Errorf("%w: %s", ErrNoSubscription, s.ID)
	}
	cur.CallbackURL, cur.EventTypes, cur.Version = s.CallbackURL, slices.Clone(s.EventTypes), s.Version
	m.subs[s.ClientID] = cur
	if cur.CallbackURL == "" {
		m.cancel(s.ClientID, -1, m.now(), deliveryPending)
	}
	return cloneSubscription(cur), nil
}

// Unsubscribe implements Outbox.
func (m *Memory) Unsubscribe(_ context.Context, clientID, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.subs[clientID]
	if !ok || cur.ID != id {
		return fmt.Errorf("%w: %s", ErrNoSubscription, id)
	}
	delete(m.subs, clientID)
	m.cancel(clientID, -1, m.now(), deliveryPending, deliveryDead)
	return nil
}

// Poll implements Outbox.
func (m *Memory) Poll(_ context.Context, clientID string, ack []string, setErrs map[string]string, max int) ([]Event, bool, error) {
	if err := checkPoll(max); err != nil {
		return nil, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	done := acked(ack, setErrs)
	for i := range m.events {
		e := &m.events[i]
		if !done[e.ev.JTI] || e.ev.ClientID != clientID || !e.ev.PublishedAt.IsZero() {
			continue
		}
		e.ev.PublishedAt = now
		m.cancel(clientID, i, now, deliveryPending, deliveryDead)
	}
	var out []Event
	more := false
	for _, e := range m.events {
		if e.ev.ClientID != clientID || !e.ev.PublishedAt.IsZero() {
			continue
		}
		if len(out) == max {
			more = true
			break
		}
		out = append(out, e.ev)
	}
	return out, more, nil
}

// Claim implements Outbox.
func (m *Memory) Claim(_ context.Context, lease time.Duration, max int) ([]Delivery, error) {
	if err := checkClaim(lease, max); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now, name := m.now(), rand.Text()
	var out []Delivery
	for i := range m.deliveries {
		d := &m.deliveries[i]
		if len(out) == max {
			break
		}
		if d.state != deliveryPending || d.nextAt.After(now) {
			continue
		}
		ev := m.events[d.event].ev
		s, ok := m.subs[ev.ClientID]
		if !ok || s.CallbackURL == "" || !ev.PublishedAt.IsZero() {
			continue
		}
		d.nextAt, d.lease = now.Add(lease), name
		out = append(out, Delivery{ID: d.id, Event: ev, CallbackURL: s.CallbackURL, Attempt: d.attempt, Lease: name})
	}
	return out, nil
}

// Delivered implements Outbox.
func (m *Memory) Delivered(_ context.Context, d Delivery, status int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, err := m.held(d)
	if err != nil {
		return err
	}
	now := m.now()
	cur.state, cur.status, cur.at, cur.lease = deliveryDelivered, status, now, ""
	if e := &m.events[cur.event]; e.ev.PublishedAt.IsZero() {
		e.ev.PublishedAt = now
	}
	return nil
}

// Failed implements Outbox.
func (m *Memory) Failed(_ context.Context, d Delivery, status int, after time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, err := m.held(d)
	if err != nil {
		return err
	}
	now := m.now()
	cur.attempt, cur.status, cur.at, cur.lease, cur.nextAt = cur.attempt+1, status, now, "", now.Add(after)
	if after <= 0 {
		cur.state, cur.nextAt = deliveryDead, now
	}
	return nil
}

// The outbox of Postgres.

// appendEventSQL appends one event and, when the client has a callback address, its delivery.
const appendEventSQL = `WITH e AS (
		INSERT INTO outbox (jti, type, client_id, rid, rty, created_at) VALUES ($1, $2, $3, $4, $5, $6) RETURNING id
	)
	INSERT INTO delivery (outbox_id, attempt, state, next_at, at)
	SELECT e.id, 0, 'pending', $6, $6 FROM e
	WHERE EXISTS (SELECT 1 FROM event_subscription s WHERE s.client_id = $3 AND s.callback_url IS NOT NULL)`

func appendEvent(ctx context.Context, tx pgx.Tx, clientID, rid, rty string, at time.Time) error {
	if _, err := tx.Exec(ctx, appendEventSQL, rand.Text(), EventResourceUpdate, clientID, rid, rty, at); err != nil {
		return fmt.Errorf("store: append the event of %s %s: %w", rty, rid, err)
	}
	return nil
}

// cancelSQL cancels the deliveries of the client's events whose state is in $3.
const cancelSQL = `UPDATE delivery SET state = 'cancelled', at = $2, lease = NULL
	WHERE state = ANY($3) AND outbox_id IN (SELECT id FROM outbox WHERE client_id = $1)`

// Subscribe implements Outbox.
func (p *Postgres) Subscribe(ctx context.Context, s Subscription) (Subscription, error) {
	if err := s.check(); err != nil {
		return Subscription{}, err
	}
	s = cloneSubscription(s)
	s.CreatedAt = p.stamp()
	_, err := p.pool.Exec(ctx, `INSERT INTO event_subscription (id, client_id, callback_url, event_types, version, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, s.ID, s.ClientID, nullText(s.CallbackURL), s.EventTypes, s.Version, s.CreatedAt)
	var pe *pgconn.PgError
	switch {
	case errors.As(err, &pe) && pe.Code == "23505" && pe.ConstraintName == "event_subscription_client_id_key":
		return Subscription{}, fmt.Errorf("%w: %s", ErrSubscribed, s.ClientID)
	case err != nil:
		return Subscription{}, fmt.Errorf("store: add the event subscription %s: %w", s.ID, err)
	}
	return s, nil
}

func scanSubscription(row pgx.Row) (Subscription, error) {
	var (
		s        Subscription
		callback *string
	)
	if err := row.Scan(&s.ID, &s.ClientID, &callback, &s.EventTypes, &s.Version, &s.CreatedAt); err != nil {
		return Subscription{}, err
	}
	if callback != nil {
		s.CallbackURL = *callback
	}
	s.CreatedAt = s.CreatedAt.UTC()
	return s, nil
}

// Subscriptions implements Outbox.
func (p *Postgres) Subscriptions(ctx context.Context, clientID string) ([]Subscription, error) {
	rows, err := p.pool.Query(ctx, `SELECT id, client_id, callback_url, event_types, version, created_at
		FROM event_subscription WHERE client_id = $1 ORDER BY id`, clientID)
	if err != nil {
		return nil, fmt.Errorf("store: read the event subscriptions of %s: %w", clientID, err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Subscription, error) { return scanSubscription(r) })
	if err != nil {
		return nil, fmt.Errorf("store: read the event subscriptions of %s: %w", clientID, err)
	}
	return out, nil
}

// ChangeSubscription implements Outbox.
func (p *Postgres) ChangeSubscription(ctx context.Context, s Subscription) (Subscription, error) {
	if err := s.check(); err != nil {
		return Subscription{}, err
	}
	var out Subscription
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		var err error
		out, err = scanSubscription(tx.QueryRow(ctx, `UPDATE event_subscription SET callback_url = $3, event_types = $4, version = $5
			WHERE id = $1 AND client_id = $2 RETURNING id, client_id, callback_url, event_types, version, created_at`,
			s.ID, s.ClientID, nullText(s.CallbackURL), s.EventTypes, s.Version))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrNoSubscription, s.ID)
		}
		if err != nil {
			return fmt.Errorf("store: change the event subscription %s: %w", s.ID, err)
		}
		if out.CallbackURL == "" {
			if _, err := tx.Exec(ctx, cancelSQL, s.ClientID, p.stamp(), []string{deliveryPending}); err != nil {
				return fmt.Errorf("store: cancel the deliveries of %s: %w", s.ClientID, err)
			}
		}
		return nil
	})
	if err != nil {
		return Subscription{}, err
	}
	return out, nil
}

// Unsubscribe implements Outbox.
func (p *Postgres) Unsubscribe(ctx context.Context, clientID, id string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM event_subscription WHERE id = $1 AND client_id = $2`, id, clientID)
		if err != nil {
			return fmt.Errorf("store: delete the event subscription %s: %w", id, err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: %s", ErrNoSubscription, id)
		}
		if _, err := tx.Exec(ctx, cancelSQL, clientID, p.stamp(), []string{deliveryPending, deliveryDead}); err != nil {
			return fmt.Errorf("store: cancel the deliveries of %s: %w", clientID, err)
		}
		return nil
	})
}

// pollAckSQL publishes the client's own unpublished events named in $3 and cancels their pending
// and dead deliveries.
const pollAckSQL = `WITH acked AS (
		UPDATE outbox SET published_at = $2
		WHERE client_id = $1 AND jti = ANY($3::text[]) AND published_at IS NULL
		RETURNING id
	)
	UPDATE delivery SET state = 'cancelled', at = $2, lease = NULL
	WHERE state IN ('pending', 'dead') AND outbox_id IN (SELECT id FROM acked)`

// Poll implements Outbox.
func (p *Postgres) Poll(ctx context.Context, clientID string, ack []string, setErrs map[string]string, max int) ([]Event, bool, error) {
	if err := checkPoll(max); err != nil {
		return nil, false, err
	}
	done := acked(ack, setErrs)
	jtis := make([]string, 0, len(done))
	for j := range done {
		jtis = append(jtis, j)
	}
	var out []Event
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if len(jtis) > 0 {
			if _, err := tx.Exec(ctx, pollAckSQL, clientID, p.stamp(), jtis); err != nil {
				return fmt.Errorf("store: acknowledge the events of %s: %w", clientID, err)
			}
		}
		rows, err := tx.Query(ctx, `SELECT jti, type, client_id, rid, rty, created_at FROM outbox
			WHERE client_id = $1 AND published_at IS NULL ORDER BY id LIMIT $2`, clientID, max+1)
		if err != nil {
			return fmt.Errorf("store: read the events of %s: %w", clientID, err)
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Event, error) {
			var e Event
			err := r.Scan(&e.JTI, &e.Type, &e.ClientID, &e.RID, &e.RTY, &e.CreatedAt)
			e.CreatedAt = e.CreatedAt.UTC()
			return e, err
		})
		if err != nil {
			return fmt.Errorf("store: read the events of %s: %w", clientID, err)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if len(out) > max {
		return out[:max], true, nil
	}
	return out, false, nil
}

// claimSQL leases the due pending deliveries of unpublished events of clients with a callback
// address. Rows another claim holds are skipped, so two relays never claim the same delivery.
const claimSQL = `WITH due AS (
		SELECT d.id FROM delivery d
		JOIN outbox o ON o.id = d.outbox_id
		JOIN event_subscription s ON s.client_id = o.client_id
		WHERE d.state = 'pending' AND d.next_at <= $1 AND s.callback_url IS NOT NULL AND o.published_at IS NULL
		ORDER BY d.next_at, d.id
		LIMIT $3
		FOR UPDATE OF d SKIP LOCKED
	)
	UPDATE delivery d SET next_at = $2, lease = $4
	FROM due, outbox o, event_subscription s
	WHERE d.id = due.id AND o.id = d.outbox_id AND s.client_id = o.client_id
	RETURNING d.id, d.attempt, o.jti, o.type, o.client_id, o.rid, o.rty, o.created_at, s.callback_url`

// Claim implements Outbox.
func (p *Postgres) Claim(ctx context.Context, lease time.Duration, max int) ([]Delivery, error) {
	if err := checkClaim(lease, max); err != nil {
		return nil, err
	}
	now, name := p.stamp(), rand.Text()
	rows, err := p.pool.Query(ctx, claimSQL, now, dbTime(now.Add(lease)), max, name)
	if err != nil {
		return nil, fmt.Errorf("store: claim the deliveries: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Delivery, error) {
		d := Delivery{Lease: name}
		e := &d.Event
		err := r.Scan(&d.ID, &d.Attempt, &e.JTI, &e.Type, &e.ClientID, &e.RID, &e.RTY, &e.CreatedAt, &d.CallbackURL)
		e.CreatedAt = e.CreatedAt.UTC()
		return d, err
	})
	if err != nil {
		return nil, fmt.Errorf("store: claim the deliveries: %w", err)
	}
	slices.SortFunc(out, func(a, b Delivery) int { return int(a.ID - b.ID) })
	return out, nil
}

// deliveredSQL marks the held delivery delivered and publishes its event; it counts the
// deliveries it marked.
const deliveredSQL = `WITH d AS (
		UPDATE delivery SET state = 'delivered', status_code = $3, at = $4, lease = NULL
		WHERE id = $1 AND lease = $2 AND state = 'pending'
		RETURNING outbox_id
	), o AS (
		UPDATE outbox SET published_at = $4 WHERE id IN (SELECT outbox_id FROM d) AND published_at IS NULL
	)
	SELECT count(*) FROM d`

// Delivered implements Outbox.
func (p *Postgres) Delivered(ctx context.Context, d Delivery, status int) error {
	var n int
	if err := p.pool.QueryRow(ctx, deliveredSQL, d.ID, d.Lease, status, p.stamp()).Scan(&n); err != nil {
		return fmt.Errorf("store: mark the delivery %d delivered: %w", d.ID, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: delivery %d", ErrStale, d.ID)
	}
	return nil
}

// Failed implements Outbox.
func (p *Postgres) Failed(ctx context.Context, d Delivery, status int, after time.Duration) error {
	now := p.stamp()
	state, next := deliveryPending, dbTime(now.Add(after))
	if after <= 0 {
		state, next = deliveryDead, now
	}
	var code *int
	if status != 0 {
		code = &status
	}
	tag, err := p.pool.Exec(ctx, `UPDATE delivery SET attempt = attempt + 1, state = $3, next_at = $4, status_code = $5, at = $6, lease = NULL
		WHERE id = $1 AND lease = $2 AND state = 'pending'`, d.ID, d.Lease, state, next, code, now)
	if err != nil {
		return fmt.Errorf("store: mark the delivery %d failed: %w", d.ID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: delivery %d", ErrStale, d.ID)
	}
	return nil
}

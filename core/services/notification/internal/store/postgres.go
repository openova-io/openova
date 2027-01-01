package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"time"

	"github.com/lib/pq"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

// The retention of ADR-0044 N15 and the life of an idempotency key (N5).
const (
	eraseAfter  = 7 * 24 * time.Hour
	deleteAfter = 90 * 24 * time.Hour
	keyLife     = 24 * time.Hour
)

// batch bounds what one statement of Expire and Purge touches.
const batch = 500

// The subjects of the two events (docs/contracts/C3-event-subjects.yaml).
const (
	subjectAccepted = "catalyst.notification.accepted.v1"
	subjectChanged  = "catalyst.notification.delivery_changed.v1"
)

// The two notification channels of the database.
const (
	workDue       = "notification_work_due"
	noticeChanged = "notification_notice_changed"
)

// defaultSource is the CloudEvents source without a Sovereign and a region.
const defaultSource = "notification"

// Postgres is the Store.
type Postgres struct {
	db     *sql.DB
	clock  clock.Clock
	source string
}

var _ Store = (*Postgres)(nil)

// NewPostgres returns the store.
func NewPostgres(db *sql.DB, c clock.Clock) *Postgres {
	return &Postgres{db: db, clock: c, source: defaultSource}
}

// WithSource sets the CloudEvents source of the events,
// "<component>/<sovereign>/<region>". Call it before the first notice.
func (p *Postgres) WithSource(source string) *Postgres {
	if source != "" {
		p.source = source
	}
	return p
}

// Accept writes the notice, its key, its delivery row and its event row in one
// transaction. With a key that is in use it writes nothing and returns the
// first notice of the key together with ErrKeyInUse.
func (p *Postgres) Accept(ctx context.Context, n New) (Accepted, error) {
	if n.Credential && (n.Sealed == nil || len(n.Request.Values) != 0) {
		return Accepted{}, errors.New("store: a credential notice needs sealed values and no plain ones")
	}
	recipient, err := json.Marshal(n.Request.To)
	if err != nil {
		return Accepted{}, errors.New("store: encode the recipient")
	}
	var plain, sealed []byte
	var sealedKey sql.NullString
	if n.Sealed != nil {
		sealed = n.Sealed.Data
		sealedKey = sql.NullString{String: n.Sealed.KeyID, Valid: true}
	} else if plain, err = json.Marshal(n.Request.Values); err != nil {
		return Accepted{}, errors.New("store: encode the values")
	}

	now := p.now()
	var first Accepted
	err = p.inTx(ctx, func(tx *sql.Tx) error {
		// A key past its 24 hours is free again, also before Purge ran.
		if _, err := tx.ExecContext(ctx, `DELETE FROM idempotency_keys
			WHERE caller_id = $1 AND key = $2 AND expires_at <= $3`, n.Caller.ID, n.IdempotencyKey, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO notices
			(id, caller_id, caller_kind, caller_name, notice, credential, language, recipient, recipient_hash,
			 plain_values, sealed_values, sealed_key_id, expires_at, created_at, updated_at, delete_at,
			 notice_type_id, caller_account)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $14, $15, NULLIF($16, ''), $17)`,
			n.ID, n.Caller.ID, string(n.Caller.Kind), n.Caller.DisplayName, n.Request.Notice, n.Credential,
			n.Request.Language, recipient, n.RecipientHash, nullable(plain), nullable(sealed), sealedKey,
			n.Request.ExpiresAt, now, now.Add(deleteAfter), n.TypeID, n.Caller.Account); err != nil {
			return err
		}
		// Of two calls with one key the second waits here for the first one's
		// commit and then inserts nothing.
		res, err := tx.ExecContext(ctx, `INSERT INTO idempotency_keys
			(caller_id, key, notice_id, request_mac, mac_key_id, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (caller_id, key) DO NOTHING`,
			n.Caller.ID, n.IdempotencyKey, n.ID, n.RequestMAC.Sum, n.RequestMAC.KeyID, now.Add(keyLife))
		if err != nil {
			return err
		}
		if rows, err := res.RowsAffected(); err != nil {
			return err
		} else if rows == 0 {
			return ErrKeyInUse // rolls the notice back
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO outbox (notice_id, kind, next_attempt_at)
			VALUES ($1, 'delivery', $2)`, n.ID, now); err != nil {
			return err
		}
		return p.addEvent(ctx, tx, n.ID, n.Caller, subjectAccepted, now, map[string]string{
			"noticeId": n.ID,
			"callerId": n.Caller.ID,
		})
	})
	if errors.Is(err, ErrKeyInUse) {
		first, err = p.Find(ctx, n.Caller.ID, n.IdempotencyKey)
		if errors.Is(err, ErrNotFound) {
			// The key ended in between: the caller's next try is a new notice.
			return Accepted{}, ErrUnavailable
		}
		if err != nil {
			return Accepted{}, err
		}
		return first, ErrKeyInUse
	}
	if err != nil {
		return Accepted{}, err
	}
	return Accepted{
		Status:     notice.Status{ID: n.ID, State: notice.Queued, UpdatedAt: now},
		RequestMAC: n.RequestMAC,
	}, nil
}

// Find returns the first notice of a caller's key, or ErrNotFound when the key
// is free. A repeated request is answered with it before anything else is
// checked or counted.
func (p *Postgres) Find(ctx context.Context, callerID, key string) (Accepted, error) {
	var a Accepted
	var waiting bool
	err := p.db.QueryRowContext(ctx, `SELECT n.id, n.state, n.waiting, n.channel, n.reason, n.updated_at, k.request_mac, k.mac_key_id
		FROM idempotency_keys k JOIN notices n ON n.id = k.notice_id
		WHERE k.caller_id = $1 AND k.key = $2 AND k.expires_at > $3`, callerID, key, p.now()).
		Scan(&a.Status.ID, &a.Status.State, &waiting, &a.Status.Channel, &a.Status.Reason, &a.Status.UpdatedAt,
			&a.RequestMAC.Sum, &a.RequestMAC.KeyID)
	if errors.Is(err, sql.ErrNoRows) {
		return Accepted{}, ErrNotFound
	}
	if err != nil {
		return Accepted{}, clean(err)
	}
	a.Status.UpdatedAt = a.Status.UpdatedAt.UTC()
	a.Status.Delivery = delivery(a.Status.State, waiting)
	return a, nil
}

// Get answers ErrNotFound for another caller's notice as for none.
func (p *Postgres) Get(ctx context.Context, callerID, noticeID string) (notice.Status, error) {
	var s notice.Status
	var waiting bool
	err := p.db.QueryRowContext(ctx, `SELECT id, state, waiting, channel, reason, updated_at
		FROM notices WHERE id = $1 AND caller_id = $2`, noticeID, callerID).
		Scan(&s.ID, &s.State, &waiting, &s.Channel, &s.Reason, &s.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return notice.Status{}, ErrNotFound
	}
	if err != nil {
		return notice.Status{}, clean(err)
	}
	s.UpdatedAt = s.UpdatedAt.UTC()
	s.Delivery = delivery(s.State, waiting)
	return s, nil
}

// delivery is what the column waiting says of a notice in this state.
func delivery(s notice.State, waiting bool) notice.Delivery {
	switch {
	case s != notice.Sent:
		return ""
	case waiting:
		return notice.Waiting
	}
	return notice.Accepted
}

// ProviderRef is the name a sent notice has at the provider or at the parent.
func (p *Postgres) ProviderRef(ctx context.Context, noticeID string) (string, error) {
	var ref string
	err := p.db.QueryRowContext(ctx, `SELECT provider_ref FROM notices WHERE id = $1`, noticeID).Scan(&ref)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", clean(err)
	}
	return ref, nil
}

// Report writes what became of a notice after it was sent, with its event, in
// one transaction. Failed stays. Delivered gives way to Failed alone: a mail
// server may report a delivery to the next server, which then returns the mail.
// A repeated report changes nothing, so a report may come twice. A
// notice that is still queued answers ErrNotSettled: the report overtook the
// end of the attempt and comes again.
func (p *Postgres) Report(ctx context.Context, noticeID string, r Reported) error {
	if r.State != notice.Delivered && r.State != notice.Failed && (r.State != notice.Sent || r.Delivery != notice.Waiting) {
		return errors.New("store: a report says delivered, failed or waiting")
	}
	now := p.now()
	return p.inTx(ctx, func(tx *sql.Tx) error {
		var c caller.Caller
		var name, channel string
		var state notice.State
		var waiting bool
		err := tx.QueryRowContext(ctx, `SELECT caller_id, caller_kind, notice, state, waiting, channel
			FROM notices WHERE id = $1 FOR UPDATE`, noticeID).Scan(&c.ID, &c.Kind, &name, &state, &waiting, &channel)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return err
		case state == notice.Queued:
			return ErrNotSettled
		case state == notice.Failed,
			state == notice.Delivered && r.State != notice.Failed,
			r.State == notice.Sent && waiting:
			return nil
		}
		// The recipient is still erased 7 days after the notice was sent.
		if _, err := tx.ExecContext(ctx, `UPDATE notices SET state = $2, waiting = $3, reason = $4, updated_at = $5
			WHERE id = $1`, noticeID, string(r.State), r.State == notice.Sent, string(r.Reason), now); err != nil {
			return err
		}
		return p.changed(ctx, tx, noticeID, c, name, now,
			notice.Status{State: r.State, Delivery: r.Delivery, Channel: channel, Reason: r.Reason})
	})
}

// Claim leases up to limit due rows. A row waits until every earlier row of the
// same notice and kind is done, so the events of one notice keep their order.
// The notices of a suspended caller are held: they leave when the suspension
// ends, or expire. A lease is written and compared by the clock of the database,
// so a replica whose own clock runs ahead takes no row another one works on.
func (p *Postgres) Claim(ctx context.Context, k Kind, limit int, lease time.Duration) ([]Work, error) {
	token, err := newToken()
	if err != nil {
		return nil, err
	}
	now := p.now()
	var work []Work
	err = p.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `WITH due AS (
			  SELECT o.id FROM outbox o
			  WHERE o.kind = $1 AND o.done_at IS NULL AND o.next_attempt_at <= $2
			    AND (o.leased_until IS NULL OR o.leased_until < now())
			    AND (o.kind <> 'delivery' OR NOT EXISTS (
			      SELECT 1 FROM notices n JOIN callers c ON c.id = n.caller_id
			      WHERE n.id = o.notice_id AND n.caller_kind = 'sovereign' AND c.state = 'suspended'))
			    AND NOT EXISTS (SELECT 1 FROM outbox e WHERE e.notice_id = o.notice_id AND e.kind = o.kind
			                    AND e.done_at IS NULL AND e.id < o.id)
			  ORDER BY o.next_attempt_at, o.id FOR UPDATE SKIP LOCKED LIMIT $3)
			UPDATE outbox SET lease_token = $4, attempts = attempts + 1,
			  leased_until = clock_timestamp() + $5::bigint * interval '1 millisecond'
			FROM due WHERE outbox.id = due.id
			RETURNING outbox.id, COALESCE(outbox.notice_id, ''), outbox.attempts, outbox.subject, outbox.event_id, outbox.payload,
			  outbox.leased_until`,
			string(k), now, limit, token, lease.Milliseconds())
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			w := Work{Kind: k, Lease: Lease{Token: token}}
			if err := rows.Scan(&w.Lease.RowID, &w.NoticeID, &w.Attempt, &w.Subject, &w.EventID, &w.Payload,
				&w.Lease.Until); err != nil {
				return err
			}
			work = append(work, w)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if k != Delivery {
			return nil
		}
		return load(ctx, tx, work)
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(work, func(i, j int) bool { return work[i].Lease.RowID < work[j].Lease.RowID })
	return work, nil
}

// load reads the notices of the claimed deliveries.
func load(ctx context.Context, tx *sql.Tx, work []Work) error {
	if len(work) == 0 {
		return nil
	}
	ids := make([]string, len(work))
	for i, w := range work {
		ids[i] = w.NoticeID
	}
	rows, err := tx.QueryContext(ctx, `SELECT n.id, n.caller_id, n.caller_kind, n.caller_name, n.notice, n.credential,
		n.language, n.recipient, n.recipient_hash, n.plain_values, n.sealed_values, n.sealed_key_id, n.expires_at,
		COALESCE(n.notice_type_id, ''), t.definition, n.caller_account
		FROM notices n LEFT JOIN notice_types t ON t.id = n.notice_type_id WHERE n.id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	byID := make(map[string]*New, len(work))
	for rows.Next() {
		var n New
		var recipient, plain, sealed []byte
		var sealedKey sql.NullString
		var expires sql.NullTime
		if err := rows.Scan(&n.ID, &n.Caller.ID, &n.Caller.Kind, &n.Caller.DisplayName, &n.Request.Notice,
			&n.Credential, &n.Request.Language, &recipient, &n.RecipientHash, &plain, &sealed, &sealedKey, &expires,
			&n.TypeID, &n.Definition, &n.Caller.Account); err != nil {
			return err
		}
		if len(recipient) != 0 && json.Unmarshal(recipient, &n.Request.To) != nil {
			return errors.New("store: decode a recipient")
		}
		if len(plain) != 0 && json.Unmarshal(plain, &n.Request.Values) != nil {
			return errors.New("store: decode the values of a notice")
		}
		if sealedKey.Valid {
			n.Sealed = &credential.Sealed{KeyID: sealedKey.String, Data: sealed}
		}
		if expires.Valid {
			at := expires.Time.UTC()
			n.Request.ExpiresAt = &at
		}
		byID[n.ID] = &n
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range work {
		work[i].Notice = byID[work[i].NoticeID]
		if work[i].Notice == nil {
			return errors.New("store: a delivery without its notice")
		}
	}
	return nil
}

// Settle writes the final state, deletes the sealed values and adds the event
// row in one transaction.
func (p *Postgres) Settle(ctx context.Context, l Lease, o Outcome) error {
	if !o.State.Final() {
		return errors.New("store: settle needs a final state")
	}
	now := p.now()
	return p.inTx(ctx, func(tx *sql.Tx) error {
		var noticeID string
		err := tx.QueryRowContext(ctx, `UPDATE outbox SET done_at = $3, lease_token = NULL, leased_until = NULL
			WHERE id = $1 AND lease_token = $2 AND kind = 'delivery' AND done_at IS NULL
			RETURNING notice_id`, l.RowID, l.Token, now).Scan(&noticeID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrLeaseLost
		}
		if err != nil {
			return err
		}
		return p.finish(ctx, tx, noticeID, o, now)
	})
}

// finish writes a notice's final state. The caller holds its delivery row.
func (p *Postgres) finish(ctx context.Context, tx *sql.Tx, noticeID string, o Outcome, now time.Time) error {
	var c caller.Caller
	var name string
	if err := tx.QueryRowContext(ctx, `UPDATE notices SET state = $2, channel = $3, reason = $4, provider_ref = $5,
		sealed_values = NULL, sealed_key_id = NULL, updated_at = $6, recipient_erase_at = $7
		WHERE id = $1 AND state = 'queued' RETURNING caller_id, caller_kind, notice`,
		noticeID, string(o.State), o.Channel, string(o.Reason), o.ProviderRef, now, now.Add(eraseAfter)).
		Scan(&c.ID, &c.Kind, &name); err != nil {
		return err
	}
	return p.changed(ctx, tx, noticeID, c, name, now,
		notice.Status{State: o.State, Delivery: delivery(o.State, false), Channel: o.Channel, Reason: o.Reason})
}

// changed adds the event of a new state and wakes the requests that wait for it.
func (p *Postgres) changed(ctx context.Context, tx *sql.Tx, noticeID string, c caller.Caller, name string, now time.Time, s notice.Status) error {
	data := map[string]string{
		"noticeId": noticeID,
		"callerId": c.ID,
		"notice":   name,
		"state":    string(s.State),
	}
	if s.Delivery != "" {
		data["delivery"] = string(s.Delivery)
	}
	if s.Channel != "" {
		data["channel"] = s.Channel
	}
	if s.Reason != "" {
		data["reason"] = string(s.Reason)
	}
	if err := p.addEvent(ctx, tx, noticeID, c, subjectChanged, now, data); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `SELECT pg_notify($1, $2)`, noticeChanged, noticeID)
	return err
}

// Retry gives the row back until next.
func (p *Postgres) Retry(ctx context.Context, l Lease, next time.Time) error {
	return p.leased(ctx, `UPDATE outbox SET next_attempt_at = $3, lease_token = NULL, leased_until = NULL
		WHERE id = $1 AND lease_token = $2 AND done_at IS NULL`, l, next.UTC())
}

// Published closes an event row. The next event of the same notice can be
// claimed from now on.
func (p *Postgres) Published(ctx context.Context, l Lease) error {
	return p.leased(ctx, `UPDATE outbox SET done_at = $3, lease_token = NULL, leased_until = NULL
		WHERE id = $1 AND lease_token = $2 AND kind = 'event' AND done_at IS NULL`, l, p.now())
}

func (p *Postgres) leased(ctx context.Context, query string, l Lease, at time.Time) error {
	res, err := p.db.ExecContext(ctx, query, l.RowID, l.Token, at)
	if err != nil {
		return clean(err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return clean(err)
	}
	if rows == 0 {
		return ErrLeaseLost
	}
	return nil
}

// Expire fails what is past its expiry and deletes its sealed values. A notice
// whose attempt is running is left to that attempt; if it never comes back, its
// lease ends and the next Expire takes the notice.
func (p *Postgres) Expire(ctx context.Context) (int, error) {
	total := 0
	for {
		now := p.now()
		n := 0
		err := p.inTx(ctx, func(tx *sql.Tx) error {
			ids, err := column(ctx, tx, `WITH late AS (
				  SELECT o.id FROM outbox o JOIN notices n ON n.id = o.notice_id
				  WHERE n.state = 'queued' AND n.expires_at <= $1 AND o.kind = 'delivery' AND o.done_at IS NULL
				    AND (o.leased_until IS NULL OR o.leased_until < now())
				  ORDER BY o.id FOR UPDATE OF o SKIP LOCKED LIMIT $2)
				UPDATE outbox SET done_at = $1, lease_token = NULL, leased_until = NULL
				FROM late WHERE outbox.id = late.id RETURNING outbox.notice_id`, now, batch)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if err := p.finish(ctx, tx, id, Outcome{State: notice.Failed, Reason: notice.Expired}, now); err != nil {
					return err
				}
			}
			n = len(ids)
			return nil
		})
		if err != nil {
			return total, err
		}
		total += n
		if n < batch {
			return total, nil
		}
	}
}

// Purge applies the retention fields: recipients and values after 7 days, keys
// after 24 hours, notices with their outbox rows after 90 days.
func (p *Postgres) Purge(ctx context.Context) (int, error) {
	now := p.now()
	total := 0
	for _, query := range []string{
		`UPDATE notices SET recipient = NULL, plain_values = NULL, recipient_erase_at = NULL
			WHERE id IN (SELECT id FROM notices WHERE recipient_erase_at <= $1 AND recipient IS NOT NULL
			             LIMIT $2 FOR UPDATE SKIP LOCKED)`,
		`DELETE FROM idempotency_keys WHERE (caller_id, key) IN
			(SELECT caller_id, key FROM idempotency_keys WHERE expires_at <= $1 LIMIT $2 FOR UPDATE SKIP LOCKED)`,
		`DELETE FROM notices WHERE id IN
			(SELECT id FROM notices WHERE delete_at <= $1 LIMIT $2 FOR UPDATE SKIP LOCKED)`,
		// what DeleteNotices and Erase left to be published
		`DELETE FROM outbox WHERE id IN (SELECT id FROM outbox WHERE notice_id IS NULL
			AND done_at <= $1::timestamptz - interval '7 days' LIMIT $2 FOR UPDATE SKIP LOCKED)`,
	} {
		for {
			res, err := p.db.ExecContext(ctx, query, now, batch)
			if err != nil {
				return total, clean(err)
			}
			rows, err := res.RowsAffected()
			if err != nil {
				return total, clean(err)
			}
			total += int(rows)
			if rows < batch {
				break
			}
		}
	}
	return total, nil
}

// envelope is a CloudEvents 1.0 event in its JSON form.
type envelope struct {
	SpecVersion     string    `json:"specversion"`
	ID              string    `json:"id"`
	Type            string    `json:"type"`
	Source          string    `json:"source"`
	Subject         string    `json:"subject,omitempty"` // the Organization's slug
	Time            time.Time `json:"time"`
	DataContentType string    `json:"datacontenttype"`
	Data            any       `json:"data"`
}

// addEvent adds an event row and wakes the dispatchers. The data names ids,
// states, reasons and counts only: never a recipient, a value or a text. An event
// about no single notice has an empty noticeID.
func (p *Postgres) addEvent(ctx context.Context, tx *sql.Tx, noticeID string, c caller.Caller, subject string, now time.Time, data any) error {
	id, err := NewID(now)
	if err != nil {
		return err
	}
	e := envelope{
		SpecVersion:     "1.0",
		ID:              id,
		Type:            "io.openova." + subject,
		Source:          p.source,
		Time:            now,
		DataContentType: "application/json",
		Data:            data,
	}
	if c.Kind == caller.Organization {
		e.Subject = c.Organization()
	}
	payload, err := json.Marshal(e)
	if err != nil {
		return errors.New("store: encode an event")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO outbox (notice_id, kind, subject, event_id, payload, next_attempt_at)
		VALUES (NULLIF($1, ''), 'event', $2, $3, $4, $5)`, noticeID, subject, id, payload, now); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `SELECT pg_notify($1, '')`, workDue)
	return err
}

func (p *Postgres) inTx(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return clean(err)
	}
	defer func() { _ = tx.Rollback() }() // no effect after Commit
	if err := work(tx); err != nil {
		return clean(err)
	}
	return clean(tx.Commit())
}

// now has the microseconds PostgreSQL keeps, so that an answer and a later read
// show the same time.
func (p *Postgres) now() time.Time { return p.clock.Now().UTC().Truncate(time.Microsecond) }

func column(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func nullable(b []byte) any {
	if b == nil {
		return nil
	}
	return b
}

// clean turns a database error into one that is safe to log. A server's detail
// line can quote a whole row, so only the code and the constraint stay.
func clean(err error) error {
	var pe *pq.Error
	var ne net.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &pe):
		switch pe.Code.Class() {
		// connection, resources, operator, system; a standby after a failover;
		// a rollback the server asks us to repeat
		case "08", "53", "57", "58", "25", "40":
			return fmt.Errorf("%w (sqlstate %s)", ErrUnavailable, pe.Code)
		}
		return fmt.Errorf("store: sqlstate %s, constraint %q", pe.Code, pe.Constraint)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.As(err, &ne), errors.Is(err, driver.ErrBadConn), errors.Is(err, sql.ErrConnDone),
		errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return ErrUnavailable
	}
	return err
}

func newToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("store: random: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewID returns a ULID: 48 bits of time in milliseconds and 80 random bits, in
// 26 characters that sort by time.
func NewID(at time.Time) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[6:]); err != nil {
		return "", fmt.Errorf("store: random: %w", err)
	}
	ms := at.UnixMilli()
	for i := 5; i >= 0; i-- {
		b[i] = byte(ms & 0xff)
		ms >>= 8
	}
	// 128 bits are written as 130 with two leading zero bits.
	var out [26]byte
	var acc uint32
	bits := 2
	n := 0
	for _, v := range b {
		acc = acc<<8 | uint32(v)
		bits += 8
		for bits >= 5 {
			bits -= 5
			out[n] = crockford[acc>>bits&31]
			n++
		}
		acc &= 1<<bits - 1
	}
	return string(out[:]), nil
}

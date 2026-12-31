package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
)

// The end of the keeping time (BSS-639). An erasure keeps the records of a
// purchase and names the day on which their keeping ends; DeleteEndedRecords
// takes them away from that day on. The report and the run compute the day with
// the same SQL, so nothing goes before the day the report named.
//
// The records of one closed customer go together, on the day the last of them
// ends: an invoice, its payment and its credit note refer to each other. A
// document of another customer that names the person stays that customer's; on
// its end day only the address in it becomes the pseudonym.

// erasureEndedMigrationSQL adds to an answered erasure what is still to do for
// it: customers are the person's customers whose records still stand,
// mentions_due is the next end day of a document of another customer that names
// the person, and address_digest finds the address then. The digest is the
// request's own, salted with the erasure id, and goes with the last use of it.
// An erasure answered before this migration has none of them and no end day here.
const erasureEndedMigrationSQL = `
ALTER TABLE erasures ADD COLUMN IF NOT EXISTS keep_months INT NOT NULL DEFAULT 0;
ALTER TABLE erasures ADD COLUMN IF NOT EXISTS customers UUID[] NOT NULL DEFAULT '{}';
ALTER TABLE erasures ADD COLUMN IF NOT EXISTS address_digest TEXT NOT NULL DEFAULT '';
ALTER TABLE erasures ADD COLUMN IF NOT EXISTS mentions_due DATE;
CREATE TABLE IF NOT EXISTS erasure_ended (
	erasure_id TEXT NOT NULL REFERENCES erasures(id) ON DELETE CASCADE,
	what TEXT NOT NULL,
	deleted_on DATE NOT NULL,
	count BIGINT NOT NULL,
	PRIMARY KEY (erasure_id, what, deleted_on)
);
`

// MigrationErasureEnded is the schema version that adds the end of the keeping
// time. Located by content, like the others.
var MigrationErasureEnded = func() int {
	for i, m := range migrations {
		if m == erasureEndedMigrationSQL {
			return i + 1
		}
	}
	return len(migrations)
}()

const (
	erasureTogetherReason = erasureDocumentReason + " The records of this customer go together, on the day the last of them ends."
	erasureServedReason   = erasureDocumentReason + " The customer is still served; its records go once it is closed and their keeping time is over."
	erasureOthersReason   = erasureDocumentReason + " They belong to other customers and name the person; each loses the address on its own end day, the last one on this day."
	erasureOthersSuffix   = " of other customers that name the person"
)

// EndedRecords is what one run deleted of one kind for one erasure. It names
// no person.
type EndedRecords struct {
	ErasureID, What string
	Count           int64
}

// erasureEndDay is the SQL of the day on which a keeping time of months ends
// that counts from at: the UTC date, months later. A day the month does not
// have runs into the next one, 31 January and one month being 3 March, as
// time.AddDate has it.
func erasureEndDay(at, months string) string {
	return `((date_trunc('month', ` + at + ` AT TIME ZONE 'UTC') + make_interval(months => ` + months + `))::date
		+ (extract(day FROM ` + at + ` AT TIME ZONE 'UTC')::int - 1))`
}

// customerEndDay is the day on which all records of a customer have ended, ""
// where it has none. A draft counts from the end of its period.
func (e *erasure) customerEndDay(ctx context.Context, id string, months int) (string, error) {
	parts := []string{`SELECT ` + erasureEndDay("(period_end::timestamp AT TIME ZONE 'UTC')", "$2::int") + ` AS day FROM statements WHERE customer_id = $1::uuid AND status = 'draft'`}
	for _, d := range erasureDocuments {
		parts = append(parts, `SELECT `+erasureEndDay(d.at, "$2::int")+` FROM `+d.from+` WHERE `+d.customer+` = $1::uuid`+d.only)
	}
	var day string
	if err := e.tx.QueryRowContext(ctx, `SELECT COALESCE(max(day)::text, '') FROM (`+strings.Join(parts, " UNION ALL ")+`) t`, id, months).Scan(&day); err != nil {
		return "", fmt.Errorf("end day of customer %s: %w", id, err)
	}
	return day, nil
}

// others selects the documents of kind d that carry the address ($2) and
// belong to none of the customers $1. The name of a customer that is still
// served is its own to correct (contacts reports it).
func (d erasureDocument) others() string {
	if len(d.carries) == 0 {
		return ""
	}
	var carries []string
	for _, c := range d.carries {
		carries = append(carries, "d."+c+"::text ~* $2")
	}
	where := `(` + d.customer + ` = ANY($1::uuid[])) IS NOT TRUE AND (` + strings.Join(carries, " OR ") + `)`
	if d.table() == "customers" {
		where += ` AND d.closed_at IS NOT NULL`
	}
	return where
}

func (d erasureDocument) table() string { return strings.Fields(d.from)[0] }

// documents reports the purchase records that stay and notes what the daily
// run needs to end their keeping.
func (e *erasure) documents(ctx context.Context, ids, closed []string) error {
	isClosed := map[string]bool{}
	byDay := map[string][]string{}
	var days []string
	for _, id := range closed {
		isClosed[id] = true
		day, err := e.customerEndDay(ctx, id, e.req.KeepMonths)
		if err != nil {
			return err
		}
		if day == "" {
			continue
		}
		if byDay[day] == nil {
			days = append(days, day)
		}
		byDay[day] = append(byDay[day], id)
		e.toEnd = append(e.toEnd, id)
	}
	served := []string{}
	for _, id := range ids {
		if !isClosed[id] {
			served = append(served, id)
		}
	}
	e.toEnd = append(e.toEnd, served...)
	last := ""
	for _, d := range erasureDocuments {
		own := func(what, reason string, until *string, of []string) error {
			var n int64
			if err := e.tx.QueryRowContext(ctx, `SELECT count(*) FROM `+d.from+` WHERE `+d.customer+` = ANY($1::uuid[])`+d.only, pq.Array(of)).Scan(&n); err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
			if n > 0 {
				e.out.Kept = append(e.out.Kept, KeptItem{What: what, Count: n, Reason: reason, Until: until})
			}
			return nil
		}
		for _, day := range days {
			if err := own(d.what, erasureTogetherReason, &day, byDay[day]); err != nil {
				return err
			}
		}
		if err := own(d.what+" of a customer still served", erasureServedReason, nil, served); err != nil {
			return err
		}
		if d.others() == "" {
			continue
		}
		var n int64
		var until string
		if err := e.tx.QueryRowContext(ctx, `SELECT count(*), COALESCE(max(`+erasureEndDay(d.at, "$3::int")+`)::text, '') FROM `+d.from+` WHERE `+d.others(),
			pq.Array(ids), e.pattern, e.req.KeepMonths).Scan(&n, &until); err != nil {
			return fmt.Errorf("%s: %w", d.what, err)
		}
		if n > 0 {
			e.out.Kept = append(e.out.Kept, KeptItem{What: d.what + erasureOthersSuffix, Count: n, Reason: erasureOthersReason, Until: &until})
			last = max(last, until)
		}
	}
	due, err := e.nextMention(ctx, ids)
	if err != nil {
		return err
	}
	e.mentionsDue = due
	if len(served) > 0 || due != nil {
		e.keepDigest = true
		kept := KeptItem{What: "digest of the address", Count: 1,
			Reason: "It finds the records above when their keeping ends, names nobody, and goes with the last of them."}
		if len(served) == 0 {
			kept.Until = &last
		}
		e.out.Kept = append(e.out.Kept, kept)
	}
	return nil
}

// nextMention is the first end day of a document of another customer than own
// that carries the address, nil where there is none.
func (e *erasure) nextMention(ctx context.Context, own []string) (*string, error) {
	var parts []string
	for _, d := range erasureDocuments {
		if where := d.others(); where != "" {
			parts = append(parts, `SELECT `+erasureEndDay(d.at, "$3::int")+` AS day FROM `+d.from+` WHERE `+where)
		}
	}
	var day *string
	if err := e.tx.QueryRowContext(ctx, `SELECT min(day)::text FROM (`+strings.Join(parts, " UNION ALL ")+`) t`,
		pq.Array(own), e.pattern, e.req.KeepMonths).Scan(&day); err != nil {
		return nil, fmt.Errorf("next end day of a mention: %w", err)
	}
	return day, nil
}

// DeleteEndedRecords deletes the records of erased persons whose keeping time
// has ended on or before the UTC date of now, and returns what it deleted.
// Each erasure is one transaction under the lock an erasure takes and the locks
// of its customers' rows, which every new record of a customer needs too. A
// second run, also one at the same time on another replica, finds nothing left
// and changes nothing. An erasure that fails does not stop the others; the next
// run takes it again.
func (s *Store) DeleteEndedRecords(ctx context.Context, now time.Time) ([]EndedRecords, error) {
	today := now.UTC().Format(time.DateOnly)
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM erasures WHERE customers <> '{}' OR mentions_due <= $1::date ORDER BY done_at, id`, today)
	if err != nil {
		return nil, fmt.Errorf("ended records: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("ended records: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ended records: %w", err)
	}
	var deleted []EndedRecords
	var failed []error
	for _, id := range ids {
		d, err := s.deleteEndedOf(ctx, id, today)
		if err != nil {
			failed = append(failed, fmt.Errorf("ended records of erasure %s: %w", id, mapErr(err)))
			continue
		}
		deleted = append(deleted, d...)
	}
	return deleted, errors.Join(failed...)
}

// erasedCustomer is a customer of an erased person as the daily run finds it.
type erasedCustomer struct {
	id     string
	closed bool
	// theirs is false once somebody else is the contact: the records are that
	// customer's from then on, not the person's.
	theirs bool
	// named says that the person is still the contact.
	named bool
}

func (s *Store) deleteEndedOf(ctx context.Context, erasureID, today string) ([]EndedRecords, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, erasureLockKey); err != nil {
		return nil, err
	}
	e := erasure{tx: tx, req: ErasureRequest{ID: erasureID}, alias: "erased:" + erasureID}
	var listed []string
	var mentions bool
	if err := tx.QueryRowContext(ctx, `SELECT keep_months, customers::text[], address_digest, COALESCE(mentions_due <= $2::date, false), mentions_due::text
		FROM erasures WHERE id = $1 FOR UPDATE`, erasureID, today).
		Scan(&e.req.KeepMonths, pq.Array(&listed), &e.req.AddressDigest, &mentions, &e.mentionsDue); err != nil {
		return nil, err
	}
	customers, err := e.lockListed(ctx, listed)
	if err != nil {
		return nil, err
	}
	left := []string{}
	for _, c := range customers {
		if !c.theirs {
			mentions = true
			continue
		}
		ended, err := e.endCustomer(ctx, c, today)
		if err != nil {
			return nil, err
		}
		if !ended {
			left = append(left, c.id)
			e.keepDigest = e.keepDigest || c.named
		}
	}
	if mentions && e.req.AddressDigest != "" {
		if err := e.endMentions(ctx, left, today); err != nil {
			return nil, err
		}
	}
	if !e.keepDigest && e.mentionsDue == nil {
		e.req.AddressDigest = ""
	}
	if _, err := tx.ExecContext(ctx, `UPDATE erasures SET customers = $2::uuid[], address_digest = $3, mentions_due = $4::date WHERE id = $1`,
		erasureID, pq.Array(left), e.req.AddressDigest, e.mentionsDue); err != nil {
		return nil, err
	}
	var deleted []EndedRecords
	for _, r := range e.out.Removed {
		if _, err := tx.ExecContext(ctx, `INSERT INTO erasure_ended AS t (erasure_id, what, deleted_on, count) VALUES ($1, $2, $3, $4)
			ON CONFLICT (erasure_id, what, deleted_on) DO UPDATE SET count = t.count + EXCLUDED.count`, erasureID, r.What, today, r.Count); err != nil {
			return nil, err
		}
		deleted = append(deleted, EndedRecords{ErasureID: erasureID, What: r.What, Count: r.Count})
	}
	return deleted, tx.Commit()
}

// lockListed locks the listed customers in id order, as customers does.
func (e *erasure) lockListed(ctx context.Context, listed []string) ([]erasedCustomer, error) {
	rows, err := e.tx.QueryContext(ctx, `SELECT id::text, closed_at IS NOT NULL, admin_email <> '',
		encode(sha256(convert_to($2 || ':' || lower(btrim(admin_email)), 'UTF8')), 'hex') = $3
		FROM customers WHERE id = ANY($1::uuid[]) ORDER BY id FOR UPDATE`, pq.Array(listed), e.req.ID, e.req.AddressDigest)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []erasedCustomer
	for rows.Next() {
		var c erasedCustomer
		var contact, person bool
		if err := rows.Scan(&c.id, &c.closed, &contact, &person); err != nil {
			return nil, err
		}
		c.theirs, c.named = !contact || person, contact && person
		out = append(out, c)
	}
	return out, rows.Err()
}

// endCustomer takes the records of a closed customer away once the last of
// them has ended, and with them what the customer's row still says of the
// person. The longest keeping time of the erasures that list the customer
// holds. It reports whether nothing is left to do.
func (e *erasure) endCustomer(ctx context.Context, c erasedCustomer, today string) (bool, error) {
	if !c.closed {
		return false, nil
	}
	var months int
	if err := e.tx.QueryRowContext(ctx, `SELECT max(keep_months) FROM erasures WHERE $1::uuid = ANY(customers)`, c.id).Scan(&months); err != nil {
		return false, err
	}
	day, err := e.customerEndDay(ctx, c.id, months)
	if err != nil || day > today {
		return false, err
	}
	// Everything is counted before anything goes: an invoice takes others along.
	for _, d := range erasureDocuments {
		var n int64
		if err := e.tx.QueryRowContext(ctx, `SELECT count(*) FROM `+d.from+` WHERE `+d.customer+` = $1::uuid`+d.only, c.id).Scan(&n); err != nil {
			return false, fmt.Errorf("%s: %w", d.what, err)
		}
		e.ended(d.what, n)
	}
	for _, d := range erasureDocuments {
		if d.end == "" {
			continue
		}
		if _, err := e.exec(ctx, d.end, c.id); err != nil {
			return false, err
		}
	}
	// The payment methods of a customer that was still served at the erasure go
	// now; its name is counted above where an invoice carried it.
	if _, _, err := e.forget(ctx, []string{c.id}); err != nil {
		return false, err
	}
	if _, err := e.exec(ctx, `DELETE FROM role_bindings b USING customers c WHERE c.id = $1 AND b.customer_id = c.id
		AND lower(btrim(b.subject_email)) = lower(btrim(c.admin_email))`, c.id); err != nil {
		return false, err
	}
	_, err = e.exec(ctx, `UPDATE customers SET admin_email = '', po_reference = '', external_account_id = '', suspension_reason = '', updated_at = now()
		WHERE id = $1`, c.id)
	return err == nil, err
}

// endMentions puts the pseudonym in the place of the address in each document
// of another customer whose own keeping time has ended, and notes the next day.
func (e *erasure) endMentions(ctx context.Context, own []string, today string) error {
	e.mentionsDue = nil
	found, err := e.findAddress(ctx)
	if err != nil || !found {
		return err
	}
	e.pattern = erasurePattern(e.address)
	for _, d := range erasureDocuments {
		where := d.others()
		if where == "" {
			continue
		}
		where += ` AND ` + erasureEndDay(d.at, "$3::int") + ` <= $4::date`
		args := []any{pq.Array(own), e.pattern, e.req.KeepMonths, today}
		var n int64
		if err := e.tx.QueryRowContext(ctx, `SELECT count(*) FROM `+d.from+` WHERE `+where, args...).Scan(&n); err != nil {
			return fmt.Errorf("%s: %w", d.what, err)
		}
		if n == 0 {
			continue
		}
		for _, c := range d.carries {
			if _, err := e.exec(ctx, `UPDATE `+d.table()+` u SET `+c+` = regexp_replace(u.`+c+`::text, $2, $5, 'gi')`+erasureCast[c]+`
				WHERE u.`+c+`::text ~* $2 AND u.ctid IN (SELECT d.ctid FROM `+d.from+` WHERE `+where+`)`, append(args, e.alias)...); err != nil {
				return err
			}
		}
		e.ended(d.what+erasureOthersSuffix, n)
	}
	e.mentionsDue, err = e.nextMention(ctx, own)
	return err
}

// ended counts what went after its keeping time, one line per kind.
func (e *erasure) ended(what string, n int64) {
	for i := range e.out.Removed {
		if e.out.Removed[i].What == what {
			e.out.Removed[i].Count += n
			return
		}
	}
	e.removed(what, n)
}

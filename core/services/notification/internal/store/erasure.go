package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/lib/pq"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
)

// Person is how a request names whom to erase: digests only, each the hex
// SHA-256 of "<erasure id>:<value>". The value is the mail address trimmed and
// in lower case, a telephone number in E.164, or a name as nameWords joins it.
type Person struct {
	Address string
	Phones  []string // may be empty
	Names   []string // may be empty
}

const (
	maxErasureHints = 100 // of each list
	maxNameWords    = 8   // docs/contracts/C3-erasure-requested-v1.schema.json

	erasedNotices = "notices sent to the person"
	erasedValues  = "values of notices to others that name the person"
	keptAtParent  = "copies of these notices at the parent Sovereign that sent them"
	keptWaiting   = "notices to others that name the person and are not sent yet"
)

var (
	mailInText  = regexp.MustCompile(`[\pL\pN._%+-]+@[\pL\pN-]+(?:\.[\pL\pN-]+)+`)
	phoneInText = regexp.MustCompile(`\+[1-9][0-9]{6,14}`)
)

func (w Person) valid() bool {
	if len(w.Phones) > maxErasureHints || len(w.Names) > maxErasureHints || !erasureDigest.MatchString(w.Address) {
		return false
	}
	for _, d := range slices.Concat(w.Phones, w.Names) {
		if !erasureDigest.MatchString(d) {
			return false
		}
	}
	return true
}

// key is the row of the table erasures that holds the answer to exactly this
// request: one erasure is asked again when a telephone number or a name of the
// person becomes known later, and then there is something new to look for.
func (w Person) key(id string) string {
	if len(w.Phones)+len(w.Names) == 0 {
		return id
	}
	phones, names := slices.Clone(w.Phones), slices.Clone(w.Names)
	slices.Sort(phones)
	slices.Sort(names)
	sum := sha256.Sum256([]byte(strings.Join(phones, ",") + "/" + strings.Join(names, ",")))
	return id + "/" + hex.EncodeToString(sum[:])
}

// Erase removes every notice to one person, takes the values that name the
// person out of the notices to others, and queues the answer, all in one
// transaction. The same request again queues the same answer again.
func (p *Postgres) Erase(ctx context.Context, id string, who Person) error {
	if !erasureID.MatchString(id) || !who.valid() {
		return ErrMalformedErasure
	}
	return p.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('erasure/' || $1, 0))`, id); err != nil {
			return err
		}
		now := p.now()
		var answer json.RawMessage
		err := tx.QueryRowContext(ctx, `SELECT answer FROM erasures WHERE id = $1`, who.key(id)).Scan(&answer)
		if errors.Is(err, sql.ErrNoRows) {
			if answer, err = erase(ctx, tx, id, who); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO erasures (id, answer, done_at) VALUES ($1, $2, $3)`, who.key(id), string(answer), now)
		}
		if err != nil {
			return err
		}
		return p.addEvent(ctx, tx, "", caller.Caller{}, subjectErased, now, answer)
	})
}

func erase(ctx context.Context, tx *sql.Tx, id string, who Person) (json.RawMessage, error) {
	answer, err := answeredBefore(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	// Recipients are held for 7 days after the last state, their keyed hash for
	// as long as the notice. A match on a held recipient names the older notices
	// of the same person by that hash. A number that stands beside the person's
	// address leads to the notices sent to the number alone. A notice to another
	// address goes only when its number is one the request names.
	ids, err := column(ctx, tx, `WITH held AS (
		  SELECT id, recipient_hash, btrim(COALESCE(recipient->>'mail', '')) AS mail, btrim(COALESCE(recipient->>'phone', '')) AS phone
		  FROM notices WHERE recipient IS NOT NULL),
		judged AS (
		  SELECT *, mail <> '' AND encode(sha256(convert_to($1 || ':' || lower(mail), 'UTF8')), 'hex') = $2 AS by_mail,
		    phone <> '' AND encode(sha256(convert_to($1 || ':' || phone, 'UTF8')), 'hex') = ANY($3) AS by_phone FROM held)
		SELECT id FROM notices WHERE id IN (SELECT id FROM judged WHERE by_phone)
		  OR recipient_hash IN (SELECT recipient_hash FROM judged WHERE by_mail
		    OR (mail = '' AND phone IN (SELECT phone FROM judged WHERE phone <> '' AND (by_mail OR by_phone))))`,
		id, who.Address, pq.Array(who.Phones))
	if err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		var passedOn int
		var last sql.NullTime
		if err := tx.QueryRowContext(ctx, `SELECT count(*), max(created_at) FROM notices WHERE id = ANY($1) AND channel = 'parent'`,
			pq.Array(ids)).Scan(&passedOn, &last); err != nil {
			return nil, err
		}
		if err := DeleteNotices(ctx, tx, ids); err != nil {
			return nil, err
		}
		answer.remove(erasedNotices, len(ids))
		if passedOn > 0 {
			answer.keep(keptItems{What: keptAtParent, Count: passedOn,
				Reason: fmt.Sprintf("the parent Sovereign deletes the address %d days after it sent a notice, and the notice after %d days",
					int(eraseAfter/(24*time.Hour)), int(deleteAfter/(24*time.Hour))),
				Until: last.Time.UTC().Add(deleteAfter).Format(time.DateOnly)})
		}
	}
	if err := eraseValues(ctx, tx, id, who, &answer); err != nil {
		return nil, err
	}
	out, err := json.Marshal(answer)
	if err != nil {
		return nil, errors.New("store: encode the answer to an erasure")
	}
	return out, nil
}

// answeredBefore returns what the last request of this erasure was answered,
// so that the answer to a request with more in it counts from the beginning.
// What still waited then is looked at again.
func answeredBefore(ctx context.Context, tx *sql.Tx, id string) (erasureAnswer, error) {
	answer := erasureAnswer{ErasureID: id, Service: erasureService, Removed: []erasedItems{}, Kept: []keptItems{}}
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT answer FROM erasures WHERE id = $1 OR starts_with(id, $1 || '/')
		ORDER BY done_at DESC LIMIT 1`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return answer, nil
	}
	if err != nil {
		return answer, err
	}
	if json.Unmarshal(raw, &answer) != nil {
		return answer, errors.New("store: decode the answer to an erasure")
	}
	answer.Kept = slices.DeleteFunc(answer.Kept, func(k keptItems) bool { return k.What == keptWaiting })
	return answer, nil
}

func (a *erasureAnswer) remove(what string, count int) {
	for i := range a.Removed {
		if a.Removed[i].What == what {
			a.Removed[i].Count += count
			return
		}
	}
	a.Removed = append(a.Removed, erasedItems{What: what, Count: count})
}

func (a *erasureAnswer) keep(k keptItems) {
	for i, have := range a.Kept {
		if have.What == k.What {
			a.Kept[i].Count += k.Count
			a.Kept[i].Until = max(have.Until, k.Until) // both are written year first
			return
		}
	}
	a.Kept = append(a.Kept, k)
}

// eraseValues takes the values that name the person out of every notice that
// is not sent to the person. Values have done their work once a notice is in
// its last state. A notice that still waits needs them: it stays, and the
// answer says until when.
func eraseValues(ctx context.Context, tx *sql.Tx, id string, who Person, answer *erasureAnswer) error {
	naming, err := noticesNaming(ctx, tx, newSearch(id, who))
	if err != nil || len(naming) == 0 {
		return err
	}
	done, err := column(ctx, tx, `UPDATE notices SET plain_values = NULL WHERE id = ANY($1) AND state <> 'queued' RETURNING id`,
		pq.Array(naming))
	if err != nil {
		return err
	}
	if len(done) > 0 {
		answer.remove(erasedValues, len(done))
	}
	var waiting int
	var last sql.NullTime
	if err := tx.QueryRowContext(ctx, `SELECT count(*), max(COALESCE(LEAST(expires_at + make_interval(secs => $2), delete_at), delete_at))
		FROM notices WHERE id = ANY($1) AND plain_values IS NOT NULL`, pq.Array(naming), eraseAfter.Seconds()).Scan(&waiting, &last); err != nil {
		return err
	}
	if waiting > 0 {
		answer.keep(keptItems{What: keptWaiting, Count: waiting,
			Reason: fmt.Sprintf("the values are needed to send the notice; they are deleted %d days after it is sent or has failed",
				int(eraseAfter/(24*time.Hour))),
			Until: last.Time.UTC().Format(time.DateOnly)})
	}
	return nil
}

func noticesNaming(ctx context.Context, tx *sql.Tx, s *search) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, plain_values FROM notices WHERE plain_values IS NOT NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var naming []string
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var values any
		if json.Unmarshal(raw, &values) != nil {
			return nil, errors.New("store: decode the values of a notice")
		}
		if s.in(values) {
			naming = append(naming, id)
		}
	}
	return naming, rows.Err()
}

// search finds the person in a value by the digests of the request.
type search struct {
	prefix  string
	address string
	phones  map[string]bool
	names   map[string]bool
}

func newSearch(id string, who Person) *search {
	s := &search{prefix: id + ":", address: who.Address, phones: map[string]bool{}, names: map[string]bool{}}
	for _, d := range who.Phones {
		s.phones[d] = true
	}
	for _, d := range who.Names {
		s.names[d] = true
	}
	return s
}

func (s *search) digest(value string) string {
	sum := sha256.Sum256([]byte(s.prefix + value))
	return hex.EncodeToString(sum[:])
}

func (s *search) in(value any) bool {
	switch v := value.(type) {
	case string:
		return s.inText(v)
	case []any:
		return slices.ContainsFunc(v, s.in)
	case map[string]any:
		for _, inner := range v {
			if s.in(inner) {
				return true
			}
		}
	}
	return false
}

func (s *search) inText(text string) bool {
	for _, mail := range mailInText.FindAllString(text, -1) {
		if s.digest(strings.ToLower(mail)) == s.address {
			return true
		}
	}
	if len(s.phones) > 0 {
		for _, phone := range phoneInText.FindAllString(text, -1) {
			if s.phones[s.digest(phone)] {
				return true
			}
		}
	}
	if len(s.names) == 0 {
		return false
	}
	// A digest does not say how many words the name has: each run is tried.
	words := nameWords(text)
	for from := range words {
		for to := from + 1; to <= min(from+maxNameWords, len(words)); to++ {
			if s.names[s.digest(strings.Join(words[from:to], " "))] {
				return true
			}
		}
	}
	return false
}

// nameWords splits a text the way billing splits a name before it makes the
// digest (NameWords in core/services/billing/store/erasure_person.go): lower
// case, every run of letters, marks and digits is one word.
func nameWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r)
	})
}

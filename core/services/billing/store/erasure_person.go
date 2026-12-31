package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/lib/pq"
)

// ErasureDetails is what a request knows beyond the customer's mail address.
// The numbers and the names are never written: they leave as digests.
type ErasureDetails struct {
	Phones []string // E.164
	Names  []string
	// NotInstalled are the services of ErasureServices this Sovereign is known
	// to run without. Nobody waits for their answer.
	NotInstalled []string
}

const (
	maxErasureDetails = 10  // numbers, and names, of one call
	maxErasureDigests = 100 // of each, of one erasure: C3-erasure-requested-v1.schema.json
	maxNameLength     = 200 // bytes
	maxNameWords      = 8   // the notification service tries runs of up to 8 words
)

var phoneForm = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// Check says in words for the caller what cannot be looked for. It repeats no
// number and no name.
func (d ErasureDetails) Check() error {
	if len(d.Phones) > maxErasureDetails || len(d.Names) > maxErasureDetails {
		return fmt.Errorf("at most %d phones and %d names", maxErasureDetails, maxErasureDetails)
	}
	for _, phone := range d.Phones {
		if !phoneForm.MatchString(strings.TrimSpace(phone)) {
			return errors.New("each of phones must be a telephone number in the form +<country><number>, digits only")
		}
	}
	for _, name := range d.Names {
		words := NameWords(name)
		if len(name) > maxNameLength || len(words) > maxNameWords || len([]rune(strings.Join(words, ""))) < 2 {
			return fmt.Errorf("each of names must have at least two letters and at most %d words", maxNameWords)
		}
	}
	return nil
}

// NameWords is the form in which a name is compared: lower case, every run of
// letters, marks and digits is one word. A service that looks for a name splits
// its text the same way.
func NameWords(name string) []string {
	return strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r)
	})
}

func erasureDigest(erasureID, value string) string {
	sum := sha256.Sum256([]byte(erasureID + ":" + value))
	return hex.EncodeToString(sum[:])
}

// ErasurePhoneDigest and ErasureNameDigest name a number and a name the way
// ErasureAddressDigest names an address.
func ErasurePhoneDigest(erasureID, phone string) string {
	return erasureDigest(erasureID, strings.TrimSpace(phone))
}

// ErasureNameDigest: see ErasurePhoneDigest.
func ErasureNameDigest(erasureID, name string) string {
	return erasureDigest(erasureID, strings.Join(NameWords(name), " "))
}

// addErasureDetailsTx brings an open erasure up to date with details: the
// digests are added to those it has, and one result per service that owes an
// answer stands in the report. Where something was added the notification
// service, the only one that looks for it, owes its answer anew; what it
// answered before stays readable until then, and its next answer counts it in.
func addErasureDetailsTx(ctx context.Context, tx *sql.Tx, req *ErasureRequested, details ErasureDetails) error {
	added := false
	add := func(to *[]string, digest string) {
		if !slices.Contains(*to, digest) {
			*to, added = append(*to, digest), true
		}
	}
	for _, phone := range details.Phones {
		add(&req.PhoneDigests, ErasurePhoneDigest(req.ErasureID, phone))
	}
	for _, name := range details.Names {
		add(&req.NameDigests, ErasureNameDigest(req.ErasureID, name))
	}
	if len(req.PhoneDigests) > maxErasureDigests || len(req.NameDigests) > maxErasureDigests {
		return ErrErasureTooMany
	}
	if added {
		if _, err := tx.ExecContext(ctx,
			`UPDATE customer_erasures SET phone_digests = COALESCE($2, '{}'::text[]), name_digests = COALESCE($3, '{}'::text[]) WHERE id = $1`,
			req.ErasureID, pq.Array(req.PhoneDigests), pq.Array(req.NameDigests)); err != nil {
			return fmt.Errorf("store: erasure: record the digests: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE customer_erasure_results SET answered_at = NULL WHERE erasure_id = $1 AND service = 'notification'`,
			req.ErasureID); err != nil {
			return fmt.Errorf("store: erasure: ask again: %w", err)
		}
	}
	owing := slices.DeleteFunc(slices.Clone(ErasureServices), func(service string) bool {
		return slices.Contains(details.NotInstalled, service)
	})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO customer_erasure_results (erasure_id, service) SELECT $1, unnest($2::text[]) ON CONFLICT DO NOTHING`,
		req.ErasureID, pq.Array(owing)); err != nil {
		return fmt.Errorf("store: erasure: record the services: %w", err)
	}
	// A service that was removed since the last request can answer no more.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM customer_erasure_results WHERE erasure_id = $1 AND answered_at IS NULL AND service = ANY($2)`,
		req.ErasureID, pq.Array(details.NotInstalled)); err != nil {
		return fmt.Errorf("store: erasure: drop the services that are not installed: %w", err)
	}
	return nil
}

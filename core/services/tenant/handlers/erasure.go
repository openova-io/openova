package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// ErasureRequestedSubject asks for the erasure of a person,
// docs/contracts/C3-event-subjects.yaml.
const ErasureRequestedSubject = "catalyst.erasure.requested.v1"

// erasureService is this service's name in the report of an erasure.
const erasureService = "organization"

// What the report says of the teams.
const (
	erasedMemberships = "memberships and open invitations in the teams of Organizations"
	erasedEntries     = "entries in the records of Organizations, with the accounts and grants made of them"
	keptOwner         = "Organizations this person owns, with the owner's name and address"
	keptOwnerReason   = "an Organization needs its owner; it goes with the Organization, or when it has another owner"
	keptHistory       = "earlier versions of the records of Organizations"
	keptHistoryReason = "the history in Git is the proof of who was given access, and by whom"
)

// erasureTimeout is one try. It ends before the broker's 30 s, after which the
// same request is delivered again.
const erasureTimeout = 20 * time.Second

var (
	erasureID     = regexp.MustCompile(`^[0-9a-f-]{36}$`)
	erasureDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// erasureStore is what an erasure needs of the store, either of the two.
type erasureStore interface {
	teamStore
	MembershipsAndInvitations(ctx context.Context, userID string) ([]store.Member, error)
}

// ErasureRequestConsumer is this service's part in the erasure of a person
// (ACC-666), a step of the saga that billing starts: the person leaves every
// team, in the rows and in the Organization's record, and an invitation that
// waits for the address goes too. Every step is idempotent: a request that
// failed half-way comes again and does the rest.
type ErasureRequestConsumer struct {
	Store  erasureStore
	Record TeamRecord
	// Publisher takes the answer; the request is not done before it has it.
	Publisher interface {
		PublishRaw(ctx context.Context, subject, msgID string, payload []byte) error
	}
	// Source names this service in the answer's envelope.
	Source string
}

type erasedItems struct {
	What  string `json:"what"`
	Count int    `json:"count"`
}

type keptItems struct {
	What   string  `json:"what"`
	Count  int     `json:"count"`
	Reason string  `json:"reason"`
	Until  *string `json:"until"`
}

// erasureAnswer is docs/contracts/C3-erasure-answered-v1.schema.json.
type erasureAnswer struct {
	ErasureID string        `json:"erasureId"`
	Service   string        `json:"service"`
	Removed   []erasedItems `json:"removed"`
	Kept      []keptItems   `json:"kept"`
}

// Start consumes ErasureRequestedSubject until ctx ends.
func (c *ErasureRequestConsumer) Start(ctx context.Context, from events.BrokerSubscriber) error {
	return from.Subscribe(ctx, func(e *events.Event) error { return c.handle(ctx, e) })
}

// handle erases for one request. A request that cannot be read is logged and
// dropped: the next delivery would say the same. Any other failure is an error:
// the bus delivers the request again, and until then the report names this
// service as missing.
func (c *ErasureRequestConsumer) handle(ctx context.Context, e *events.Event) error {
	var req struct {
		ErasureID     string `json:"erasureId"`
		UserID        string `json:"userId"`
		AddressDigest string `json:"addressDigest"`
	}
	if json.Unmarshal(e.Data, &req) != nil || !erasureID.MatchString(req.ErasureID) ||
		!erasureDigest.MatchString(req.AddressDigest) || req.UserID == "" {
		slog.Error("an erasure request is not readable; nothing is erased", "event_id", e.ID)
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, erasureTimeout)
	defer cancel()
	who := erasedPerson{req.ErasureID, req.UserID, req.AddressDigest}
	answer, err := c.erase(ctx, who)
	if err == nil {
		answer.ErasureID, answer.Service = req.ErasureID, erasureService
		var body []byte
		if body, err = json.Marshal(answer); err == nil {
			err = store.SendErasureAnswer(ctx, c.Publisher, c.Source, erasureService, req.ErasureID, body)
		}
	}
	if err != nil {
		slog.Warn("an erasure is not done; the request comes again", "erasure_id", req.ErasureID, "error", err)
		return err
	}
	slog.Info("an erasure is answered", "erasure_id", req.ErasureID)
	return nil
}

// addressDigest is the digest by which the request names an address
// (docs/contracts/C3-erasure-requested-v1.schema.json).
func addressDigest(id, address string) string {
	sum := sha256.Sum256([]byte(id + ":" + strings.ToLower(strings.TrimSpace(address))))
	return hex.EncodeToString(sum[:])
}

// erasedPerson is whom a request names: by the id here, and by a digest of the
// address.
type erasedPerson struct{ erasureID, userID, digest string }

func (p erasedPerson) hasAddress(address string) bool {
	return address != "" && addressDigest(p.erasureID, address) == p.digest
}

// has: the row is this person's. A row with its person is found by that
// person's id, never by the address, which may be that of another account. Only
// an invitation that nobody has accepted is the address's.
func (p erasedPerson) has(m store.Member) bool {
	return m.UserID == p.userID || m.UserID == "" && p.hasAddress(m.Email)
}

func (c *ErasureRequestConsumer) erase(ctx context.Context, who erasedPerson) (*erasureAnswer, error) {
	// Every open invitation is read, because a digest cannot be looked up.
	all, err := c.Store.MembershipsAndInvitations(ctx, who.userID)
	if err != nil {
		return nil, err
	}
	teams := map[string]bool{}
	for _, m := range all {
		if who.has(m) {
			teams[m.TenantID] = true
		}
	}
	rows, entries, owned := 0, 0, 0
	for _, id := range slices.Sorted(maps.Keys(teams)) {
		r, e, o, err := c.eraseInTeam(ctx, id, who)
		if err != nil {
			return nil, err
		}
		rows, entries = rows+r, entries+e
		if o {
			owned++
		}
	}
	answer := &erasureAnswer{Removed: []erasedItems{}, Kept: []keptItems{}}
	if rows > 0 {
		answer.Removed = append(answer.Removed, erasedItems{What: erasedMemberships, Count: rows})
	}
	if entries > 0 {
		answer.Removed = append(answer.Removed, erasedItems{What: erasedEntries, Count: entries})
		answer.Kept = append(answer.Kept, keptItems{What: keptHistory, Count: entries, Reason: keptHistoryReason})
	}
	if owned > 0 {
		answer.Kept = append(answer.Kept, keptItems{What: keptOwner, Count: owned, Reason: keptOwnerReason})
	}
	return answer, nil
}

// eraseInTeam takes the person out of one team, the record first: a row that
// is left brings the repeated request back to this Organization. owner: the
// person owns it, and nothing is taken.
func (c *ErasureRequestConsumer) eraseInTeam(ctx context.Context, id string, who erasedPerson) (rows, entries int, owner bool, err error) {
	release, err := c.Store.LockTeam(ctx, id)
	if err != nil {
		return 0, 0, false, fmt.Errorf("hold the team of %s: %w", id, err)
	}
	defer release()
	tenant, err := c.Store.GetTenant(ctx, id)
	if err != nil {
		return 0, 0, false, err
	}
	members, err := c.Store.ListMembers(ctx, id)
	if err != nil {
		return 0, 0, false, err
	}
	members = slices.DeleteFunc(members, func(m store.Member) bool { return !who.has(m) })
	if hasOwner(members) {
		return 0, 0, true, nil
	}
	if len(members) > 0 && tenant != nil && tenant.Subdomain != "" {
		entries, err = c.Record.erase(ctx, tenant.Subdomain, id, func(address string) bool {
			return who.hasAddress(address) || len(rowsOf(members, address)) > 0
		})
		if refusal := (*teamRefusal)(nil); errors.As(err, &refusal) && refusal.code == orgmembers.IsOwner {
			return 0, 0, true, nil
		}
		if err != nil {
			return 0, 0, false, fmt.Errorf("the record of %s: %w", id, err)
		}
	}
	for _, m := range members {
		if err := c.Store.RemoveMemberByID(ctx, id, m.ID); err != nil {
			return 0, 0, false, err
		}
	}
	return len(members), entries, false, nil
}

// erase removes everybody whom isTheirs names, and says how many that were. A
// name without a record, or with another Organization's, names nobody of this.
func (c TeamRecord) erase(ctx context.Context, slug, tenantID string, isTheirs func(address string) bool) (n int, err error) {
	people, err := c.people(ctx, slug, tenantID)
	if errors.Is(err, errNotInvited) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	for _, p := range people {
		if !isTheirs(p.Email) {
			continue
		}
		if err := c.remove(ctx, slug, tenantID, p.Email); err != nil {
			return 0, err
		}
		n++
	}
	return n, nil
}

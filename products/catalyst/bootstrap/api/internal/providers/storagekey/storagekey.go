// Package storagekey reads, switches off and ends the separate key of a pack's
// object store. It is the one place that decides whether such a key may be
// ended, and it names no cloud: the pack's profile says which key opens the
// store and what was measured there, the adapter has the calls.
//
// A key is switched off only when it is marked as this installation's alone, the
// profile holds a whole measurement of the cloud and another key of the same
// identity is switched on. It is ended only when, besides, the cloud lists it as
// switched off, that was at least Wait ago, and the cloud saw no use since.
// Everything that is not known counts as a refusal.
package storagekey

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// Wait is how long a key is switched off before it can be ended. No input makes
// it shorter.
const Wait = 7 * 24 * time.Hour

// The states of a key in a Result.
const (
	Active = "active"
	Off    = "off"
	Gone   = "gone"
)

// Refused is a refusal of this package: nothing that changes a key was sent.
type Refused struct{ Why string }

func (e *Refused) Error() string { return "refused: " + e.Why }

// NoVerb says that the pack has no such verb for the key of its object store.
type NoVerb struct{ Why string }

func (e *NoVerb) Error() string { return e.Why }

// Request names the key and what the caller recorded of it.
type Request struct {
	providers.StorageKeyInput
	// Shared is the mark of the key. Only an explicit false lets a key be
	// switched off or ended; nil is a key without a mark.
	Shared *bool
	// DisabledAt is Result.At of the call that switched the key off.
	DisabledAt time.Time
}

// Result says what became of a key. The key is named by the last four
// characters of its id, never by more.
type Result struct {
	Source   string `json:"source"`
	Identity string `json:"identity,omitempty"`
	KeyIDEnd string `json:"keyIdEnd"`
	State    string `json:"state"`
	// Changed is false when the key was already in State and nothing was sent.
	Changed bool `json:"changed"`
	// At is when this call changed the key.
	At             *time.Time `json:"at,omitempty"`
	LastUsedAt     *time.Time `json:"lastUsedAt,omitempty"`
	LastUsedUnread string     `json:"lastUsedUnread,omitempty"`
	// OtherActive is how many other keys of the identity are switched on.
	OtherActive int `json:"otherActive"`
}

// Keys works on the storage key of one pack.
type Keys struct {
	Pack     providers.CloudProvider
	Identity cloudprofile.Identity
	Now      func() time.Time
}

// Read reads the state of the key. A key that the identity does not hold is Gone.
func (k Keys) Read(ctx context.Context, req Request) (Result, error) {
	r, ok := k.Pack.(providers.StorageKeyReader)
	switch source := k.Identity.ObjectStorageKey.Source; {
	case source == providers.StorageKeyIsCloudKey:
		return Result{}, &NoVerb{"the cloud key itself opens the object store of this pack; there is no separate key"}
	case source == providers.StorageKeyNone:
		return Result{}, &NoVerb{"the object store of this pack is the installation's own; no key of the cloud opens it"}
	case source != providers.StorageKeyOfInstallation && source != providers.StorageKeyOfOwner:
		return Result{}, &NoVerb{"the pack's profile does not say which key opens its object store"}
	case !ok:
		return Result{}, &NoVerb{"the pack's adapter cannot read the key of the object store"}
	}
	if strings.TrimSpace(req.KeyID) == "" {
		return Result{}, &Refused{"the request names no key"}
	}
	got, err := r.ReadStorageKeys(ctx, req.StorageKeyInput)
	if err != nil {
		return Result{}, k.masked(err, req)
	}
	signer := req.Creds.Get(k.Identity.OwnKey.KeyIDField)
	out := Result{Source: k.Identity.ObjectStorageKey.Source, Identity: got.User, KeyIDEnd: end(req.KeyID), State: Gone}
	for _, key := range got.Keys {
		switch {
		case signer != "" && key.ID == signer:
			return Result{}, &Refused{"the identity holds the cloud key that signs the call, so it is not one of the object store alone"}
		case key.ID == req.KeyID:
			out.State = map[bool]string{true: Active, false: Off}[key.Active]
			if out.LastUsedUnread = mask(key.LastUsedUnread, req.KeyID, signer); !key.LastUsedAt.IsZero() {
				out.LastUsedAt = &key.LastUsedAt
			}
		case key.Active:
			out.OtherActive++
		}
	}
	return out, nil
}

// Disable switches the key off. A key that is already off is left as it is.
func (k Keys) Disable(ctx context.Context, req Request) (Result, error) {
	m, got, err := k.judged(ctx, req)
	switch {
	case err != nil:
		return Result{}, err
	case got.State == Gone:
		return Result{}, &Refused{"the identity holds no key " + end(req.KeyID)}
	case got.State == Off:
		return got, nil
	case got.OtherActive == 0:
		return Result{}, &Refused{"no other key of the identity is switched on, so nothing would open the object store"}
	}
	if err := m.DisableStorageKey(ctx, req.StorageKeyInput); err != nil {
		return Result{}, k.masked(err, req)
	}
	return k.changed(got, Off), nil
}

// End deletes a key that was switched off long enough. A key that the identity
// no longer holds is done.
func (k Keys) End(ctx context.Context, req Request) (Result, error) {
	m, got, err := k.judged(ctx, req)
	now := k.Now()
	switch {
	case err != nil:
		return Result{}, err
	case got.State == Gone:
		return got, nil
	case got.State != Off:
		return Result{}, &Refused{"the key is still switched on; it is switched off first"}
	case req.DisabledAt.IsZero():
		return Result{}, &Refused{"nothing records when the key was switched off"}
	case now.Sub(req.DisabledAt) < Wait:
		return Result{}, &Refused{fmt.Sprintf("the key can be ended from %s on, %d days after it was switched off", req.DisabledAt.Add(Wait).UTC().Format(time.RFC3339), int(Wait.Hours()/24))}
	case got.LastUsedAt == nil:
		return Result{}, &Refused{"the last use of the key cannot be read: " + got.LastUsedUnread}
	case got.LastUsedAt.After(req.DisabledAt):
		return Result{}, &Refused{"the cloud reports a use of the key after the time it was switched off"}
	case got.OtherActive == 0:
		return Result{}, &Refused{"no other key of the identity is switched on, so nothing would open the object store"}
	}
	if err := m.EndStorageKey(ctx, req.StorageKeyInput); err != nil {
		var said *providers.OwnKeyError
		if errors.As(err, &said) && said.Kind == providers.OwnKeyGone {
			got.State = Gone // another run was first
			return got, nil
		}
		return Result{}, k.masked(err, req)
	}
	return k.changed(got, Gone), nil
}

// judged holds what is the same for both verbs that change a key: whose it is,
// the mark and the measurement, in this order and before any call. Then it reads
// the key.
func (k Keys) judged(ctx context.Context, req Request) (providers.StorageKeyManager, Result, error) {
	m, ok := k.Pack.(providers.StorageKeyManager)
	source := k.Identity.ObjectStorageKey.Source
	switch {
	case source == providers.StorageKeyOfOwner:
		return nil, Result{}, &NoVerb{"the owner gave the key of the object store; only the owner switches it off or ends it"}
	case source == providers.StorageKeyOfInstallation && !ok:
		return nil, Result{}, &NoVerb{"the pack's adapter cannot switch off or end the key of the object store"}
	case source == providers.StorageKeyOfInstallation && req.Shared == nil:
		return nil, Result{}, &Refused{"the key carries no mark, so it counts as shared"}
	case source == providers.StorageKeyOfInstallation && *req.Shared:
		return nil, Result{}, &Refused{"the key is marked as shared"}
	case source == providers.StorageKeyOfInstallation:
		address, err := m.IdentityAddress(req.Creds)
		if err != nil {
			return nil, Result{}, &Refused{"the identity address of this cloud is not known, so no measurement fits it: " + k.masked(err, req).Error()}
		}
		if why := unmeasured(k.Identity.OwnKey.Measured, k.Now(), k.Pack.Name(), address); why != "" {
			return nil, Result{}, &Refused{why}
		}
	}
	got, err := k.Read(ctx, req)
	return m, got, err
}

func (k Keys) changed(got Result, state string) Result {
	at := k.Now().UTC()
	got.State, got.Changed, got.At = state, true, &at
	return got
}

// answer is an answer of a cloud that can say that a key is refused.
var answer = regexp.MustCompile(`^(401|403) [A-Za-z0-9._-]{1,64}$`)

// recordVersion is the form of a record that names the cloud it was made on.
const recordVersion = 2

// calls are the kinds of call that the last use of a key is measured with.
var calls = []string{providers.CallIdentity, providers.CallMachines, providers.CallStorage}

// unmeasured says why m is no whole measurement of the cloud of pack whose
// identity service is at address, "" when it is one. The rule is that of
// rotation.Measured.Why in sovereign-ops, which is another Go module.
func unmeasured(m *cloudprofile.KeyMeasured, now time.Time, pack, address string) string {
	if m == nil {
		return "how this cloud behaves with a key that is ended was not measured yet"
	}
	day, err := time.Parse(time.DateOnly, m.Day)
	switch {
	case m.Version != recordVersion:
		return fmt.Sprintf("the record of the measurement has the form %d, not the form %d that names the cloud it was made on; the cloud is to be measured again", m.Version, recordVersion)
	case m.Pack == "" || m.Pack != pack:
		return fmt.Sprintf("the record of the measurement was made with the pack %q, and this cloud has the pack %q", m.Pack, pack)
	case m.Address == "" || m.Address != address:
		return fmt.Sprintf("the record of the measurement was made at the identity address %q, and this cloud has another one", m.Address)
	case err != nil || day.After(now):
		return "the record of the measurement names no day, or one that has not come"
	case !m.Caller:
		return "the measurement found that a key cannot be ended by a call on this cloud"
	case !answer.MatchString(m.OffAnswer) || !answer.MatchString(m.DeletedAnswer):
		return "the record of the measurement does not hold the cloud's answers to an ended key"
	case m.LastUseDelaySeconds < 1 || m.LastUseRoundingSeconds < 1:
		return "the record of the measurement does not hold how late the cloud reports the last use of a key"
	}
	for _, call := range calls {
		if !slices.Contains(m.Calls, call) {
			return "the record of the measurement does not hold how late the cloud reports a call of the kind " + call
		}
	}
	return ""
}

// masked is err without a whole key id: a cloud's own words may quote one. The
// kind of a cloud's answer stays.
func (k Keys) masked(err error, req Request) error {
	signer := req.Creds.Get(k.Identity.OwnKey.KeyIDField)
	var said *providers.OwnKeyError
	if errors.As(err, &said) {
		return &providers.OwnKeyError{Kind: said.Kind, Said: mask(said.Said, req.KeyID, signer)}
	}
	return errors.New(mask(err.Error(), req.KeyID, signer))
}

func mask(text string, ids ...string) string {
	for _, id := range ids {
		if id != "" {
			text = strings.ReplaceAll(text, id, end(id))
		}
	}
	return text
}

// end is the last four characters of id behind three points, and only the
// points of an id so short that four characters would tell most of it.
func end(id string) string {
	if len(id) < 12 {
		return "..."
	}
	return "..." + id[len(id)-4:]
}

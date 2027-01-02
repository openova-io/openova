package providergroup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// accountTimeout bounds the questions to all clouds of one check: the request
// of a wipe is answered within the 60 seconds of the proxy before it.
const accountTimeout = 45 * time.Second

// CheckAccounts compares, for every provider group and before anything is
// removed, the account that the group's access opens with the one the
// installation was made in (providers.AccountMatcher). It returns the refusal
// of the first group that does not fit, or nil. A destroy with the access of
// another account finds none of the objects there and would end well while they
// all stand. What cannot be told is refused as well. A group of which nothing
// was ever recorded has nothing to compare and passes; CheckWipe judges that case.
func CheckAccounts(ctx context.Context, calls []Call) *providers.FieldError {
	fe, _ := checkAccounts(ctx, calls)
	return fe
}

// checkAccounts is CheckAccounts; untold says that the group it refuses is one
// whose account nothing tells any more (providers.ErrAccountNotRecorded).
func checkAccounts(ctx context.Context, calls []Call) (refused *providers.FieldError, untold bool) {
	ctx, cancel := context.WithTimeout(ctx, accountTimeout)
	defer cancel()
	for k, c := range calls {
		cp, err := providers.Get(c.Provider())
		if err != nil {
			return accountRefused(k, c.Provider(), errNoAdapter), true
		}
		if fe := regionOf(k, cp, c); fe != nil {
			return fe, false
		}
		resources, recorded := madeResources(c.Dir)
		if !recorded {
			continue
		}
		if err := matchAccount(ctx, c, resources); err != nil {
			return accountRefused(k, c.Provider(), err), errors.Is(err, providers.ErrAccountNotRecorded)
		}
	}
	return nil, false
}

// errNoAdapter: this program cannot ask the cloud anything, so it destroys
// nothing there and cannot tell the account either.
var errNoAdapter = fmt.Errorf("this program has no adapter for it, %w", providers.ErrAccountNotRecorded)

// regionOf refuses the region that the access of group k brings along when the
// record names others: it may come from the platform's own access, and the lists
// of a region in which the installation never was are empty.
func regionOf(k int, cp providers.CloudProvider, c Call) *providers.FieldError {
	fe := anotherRegion(cp, c.Creds, c.Request, c.Dir)
	if fe == nil {
		return nil
	}
	return &providers.FieldError{Field: CredentialField(k, c.Provider(), fe.Field), Message: "the region of the access to the cloud " + strconv.Quote(c.Provider()) +
		" is not one that the installation's record names. " + nothingRemoved + " and the installation's record stays; ask for the wipe again with the recorded region"}
}

func matchAccount(ctx context.Context, c Call, resources []providers.MadeResource) error {
	cp, err := providers.Get(c.Provider())
	if err != nil {
		return errNoAdapter
	}
	matcher, ok := cp.(providers.AccountMatcher)
	if !ok {
		return errors.New("its adapter cannot read the account of an access")
	}
	return matcher.MatchAccount(ctx, providers.ProviderCreds{Raw: c.Creds}, providers.Made{
		Resources: resources,
		Access:    provisioner.WorkdirCredentials(cp, slices.Sorted(maps.Keys(c.Creds)), c.Dir),
		Prints:    provisioner.WorkdirPrints(c.Dir),
	})
}

// accountRefused words err, the answer for group k, for the person who asked.
func accountRefused(k int, provider string, err error) *providers.FieldError {
	cloud := "the cloud " + strconv.Quote(provider)
	var fe *providers.FieldError
	if errors.As(err, &fe) {
		return &providers.FieldError{Field: CredentialField(k, provider, fe.Field), Message: "the access to " + cloud + " is not that of the account the installation was made in: " +
			fe.Message + ". " + nothingRemoved + " and the installation's record stays; send the access to its own account and ask for the wipe again"}
	}
	// The address of a call may carry the id of the account.
	why := err.Error()
	var ue *url.Error
	if errors.As(err, &ue) {
		why = "it did not answer"
	}
	return &providers.FieldError{Field: "provider", Message: "whether the access to " + cloud + " opens the account the installation was made in could not be read: " +
		why + ". " + nothingRemoved + " and the installation's record stays; ask for the wipe again"}
}

// ErrAccountUnknown is the answer for an installation that was made and of which
// no state names a resource any more (Unrecorded): nothing tells in which account
// it stands, so no wipe and no pass of the janitor closes its record.
var ErrAccountUnknown = errors.New("the platform holds no state that names a resource of this installation any more, so it cannot tell which account it stands in")

// CheckWipe refuses the wipe of deployment id that must not start: one with the
// access of another account (CheckAccounts), and one asked again for an
// installation whose account nothing tells (ErrAccountUnknown). installed: the
// installation was made and no wipe ended well since; asked: a wipe of it was
// asked before. The first wipe of an installation of unknown account runs, deletes
// only what carries the installation's own mark (reclaimable) and keeps the
// record; a later one would prove nothing more, unless a state of
// another cloud still names a resource that it can destroy. Where the access
// fits no account that anything names, the refusal begins with the step that
// closes the record (CloseByHand).
func CheckWipe(ctx context.Context, id string, installed, asked bool, calls []Call) *providers.FieldError {
	unknown := installed && Unrecorded(calls)
	if unknown && asked && !stateStands(calls) {
		return &providers.FieldError{Field: "installation", Message: CloseByHand(id) + " Why: " + ErrAccountUnknown.Error() + ", and a wipe was asked before. " + nothingRemoved +
			" and the installation's record stays; asking again changes nothing"}
	}
	fe, untold := checkAccounts(ctx, calls)
	if fe != nil && (unknown || untold) {
		return &providers.FieldError{Field: fe.Field, Message: "Should no access fit: " + CloseByHand(id) + " Why: " + ErrAccountUnknown.Error() + ". Further, " + fe.Message}
	}
	return fe
}

// CheckResumed refuses a wipe that a restart interrupted and that must not go
// on: one without the access of a cloud (Refused), and one whose access, kept or
// the platform's, opens another account (CheckAccounts).
func CheckResumed(ctx context.Context, calls []Call) *providers.FieldError {
	if fe := Refused(calls, false); fe != nil {
		return fe
	}
	return CheckAccounts(ctx, calls)
}

// Unrecorded reports whether no state of a group names a managed resource, so
// that nothing tells in which account it was made. The empty state that a
// destroy writes into an empty folder names none.
func Unrecorded(calls []Call) bool {
	return slices.ContainsFunc(calls, func(c Call) bool {
		return !readState(c.Dir, stateFile).names && !readState(c.Dir, stateBackup).names
	})
}

// reclaimable returns the ProtectedIDs for the wipe of c: protected, or nil when
// the account of c is unknown. An adapter then deletes only what carries the
// installation's own mark: a free volume that the storage driver made names no
// installation, so in an account nothing ties to this one it may be another's.
func reclaimable(c Call, protected map[string]struct{}) map[string]struct{} {
	if Unrecorded([]Call{c}) {
		return nil
	}
	return protected
}

// stateStands reports whether the state of a group still names a resource, not
// only the backup of a state that a destroy emptied.
func stateStands(calls []Call) bool {
	return slices.ContainsFunc(calls, func(c Call) bool { return readState(c.Dir, stateFile).names })
}

const (
	stateFile   = "terraform.tfstate"
	stateBackup = "terraform.tfstate.backup"
)

// madeResources returns the managed resources of the OpenTofu state in dir, or,
// when it names none, those of the backup that a destroy leaves beside it.
// recorded is false when neither file is a state that was ever written to. A
// file that cannot be read counts as recorded.
func madeResources(dir string) (made []providers.MadeResource, recorded bool) {
	for _, name := range []string{stateFile, stateBackup} {
		s := readState(dir, name)
		recorded = recorded || s.written
		if len(s.made) > 0 {
			return s.made, true
		}
	}
	return nil, recorded
}

// tofuState is what an OpenTofu state file tells: the managed resources, whether
// it names one, and whether it was ever written. One that cannot be read counts
// as both.
type tofuState struct {
	made           []providers.MadeResource
	names, written bool
}

func readState(dir, name string) (s tofuState) {
	raw, err := provisioner.ReadWorkFile(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return s
	}
	var state struct {
		Lineage   string `json:"lineage"`
		Resources []struct {
			Mode      string `json:"mode"`
			Type      string `json:"type"`
			Instances []struct {
				Attributes map[string]any `json:"attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err != nil || json.Unmarshal(raw, &state) != nil {
		return tofuState{names: true, written: true}
	}
	for _, r := range state.Resources {
		if r.Mode != "managed" {
			continue
		}
		s.names = true
		for _, i := range r.Instances {
			s.made = append(s.made, providers.MadeResource{Type: r.Type, Attributes: i.Attributes})
		}
	}
	s.written = s.names || state.Lineage != ""
	return s
}

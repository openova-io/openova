package providergroup

import (
	"context"
	"encoding/json"
	"errors"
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
// was ever recorded has nothing to compare and passes; Unrecorded names that case.
func CheckAccounts(ctx context.Context, calls []Call) *providers.FieldError {
	ctx, cancel := context.WithTimeout(ctx, accountTimeout)
	defer cancel()
	for k, c := range calls {
		resources, recorded := madeResources(c.Dir)
		if !recorded {
			continue
		}
		if err := matchAccount(ctx, c, resources); err != nil {
			return accountRefused(k, c.Provider(), err)
		}
	}
	return nil
}

func matchAccount(ctx context.Context, c Call, resources []providers.MadeResource) error {
	cp, err := providers.Get(c.Provider())
	if err != nil {
		return nil // no adapter, no account to ask: the wipe reports that itself
	}
	matcher, ok := cp.(providers.AccountMatcher)
	if !ok {
		return errors.New("its adapter cannot read the account of an access")
	}
	return matcher.MatchAccount(ctx, providers.ProviderCreds{Raw: c.Creds}, providers.Made{
		Resources: resources,
		Access:    provisioner.WorkdirCredentials(cp, slices.Sorted(maps.Keys(c.Creds)), c.Dir),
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

// Unrecorded reports whether a group has no state at all, so that nothing tells
// in which account it was made.
func Unrecorded(calls []Call) bool {
	return slices.ContainsFunc(calls, func(c Call) bool {
		_, recorded := madeResources(c.Dir)
		return !recorded
	})
}

// madeResources returns the managed resources of the OpenTofu state in dir, or,
// when it names none, those of the backup that a destroy leaves beside it.
// recorded is false when neither file is a state that was ever written to. A
// file that cannot be read counts as recorded.
func madeResources(dir string) (made []providers.MadeResource, recorded bool) {
	for _, name := range []string{"terraform.tfstate", "terraform.tfstate.backup"} {
		raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, name)))
		if errors.Is(err, os.ErrNotExist) {
			continue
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
			recorded = true
			continue
		}
		recorded = recorded || state.Lineage != ""
		for _, r := range state.Resources {
			if r.Mode != "managed" {
				continue
			}
			recorded = true
			for _, i := range r.Instances {
				made = append(made, providers.MadeResource{Type: r.Type, Attributes: i.Attributes})
			}
		}
		if len(made) > 0 {
			return made, true
		}
	}
	return nil, recorded
}

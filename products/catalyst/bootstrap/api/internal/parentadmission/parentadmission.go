// Package parentadmission is the admission policy of a parent (a catalyst-api
// that creates Sovereigns, not the one that runs inside a Sovereign).
//
// Anybody who can sign in may create an environment with credentials he brings
// himself. The parent's OWN credentials (the operator's cloud keys, the
// registrar key, the two registry tokens) are used for a sovereign-admin only.
// The question is therefore never "may he create" but "would a credential of
// the parent be used for him".
//
// The rule is Decide, a pure function; Create and Wipe describe their request
// to it. The HTTP handlers call them at the edge and write the refusal; nothing
// behind the handlers checks again.
package parentadmission

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// AdminEmailsEnv names the mailboxes, separated by commas, that a parent
// signs in as sovereign-admin. Empty or unset: nobody. A Sovereign never reads
// the list; its administrators are the /sovereign-admins group and
// OPERATOR_EMAIL.
const AdminEmailsEnv = "CATALYST_PARENT_ADMIN_EMAILS"

// PoolDomainField names an Organization pool domain in a refusal.
const PoolDomainField = "parentDomains[org-pool]"

// IsAdminEmail reports whether email is on the parent's list.
func IsAdminEmail(email string, onSovereign bool) bool {
	email = strings.TrimSpace(email)
	if email == "" || onSovereign {
		return false
	}
	for _, admin := range strings.Split(os.Getenv(AdminEmailsEnv), ",") {
		if strings.EqualFold(strings.TrimSpace(admin), email) {
			return true
		}
	}
	return false
}

// Brought holds the credentials of a create body that provisioner.Request does
// not decode (json:"-"). They are write-only: never logged, never returned, and
// the stored record redacts them.
type Brought struct {
	DynadotAPIKey    string `json:"dynadotAPIKey"`
	DynadotAPISecret string `json:"dynadotAPISecret"`
	GHCRPullToken    string `json:"ghcrPullToken"`
	HarborRobotToken string `json:"harborRobotToken"`
}

// Stamp sets the brought credentials on req.
func (b Brought) Stamp(req *provisioner.Request) {
	req.DynadotAPIKey = strings.TrimSpace(b.DynadotAPIKey)
	req.DynadotAPISecret = strings.TrimSpace(b.DynadotAPISecret)
	req.GHCRPullToken = strings.TrimSpace(b.GHCRPullToken)
	req.HarborRobotToken = strings.TrimSpace(b.HarborRobotToken)
}

// Need is one credential a request uses.
type Need struct {
	Field      string // its name in the request body
	Brought    string // what the request, or its deployment, carries
	ParentHas  bool   // the parent would fill it in
	Held       string // the value the parent holds: carrying it is not bringing one
	ServerOnly bool   // no request may carry it
}

// Input is what the rule is decided on.
type Input struct {
	SovereignAdmin bool
	Needs          []Need
	PoolDomain     bool // the parent's registrar key would delegate a pool domain
}

// Refusal is the answer to a request that is not admitted.
type Refusal struct {
	Status  int
	Missing []string
	Body    map[string]any
}

// Decide admits (nil) a sovereign-admin, and anybody whose request uses no
// credential of the parent.
func Decide(in Input) *Refusal {
	if in.SovereignAdmin {
		return nil
	}
	var send, serverOnly, missing, says []string
	for _, n := range in.Needs {
		if v := strings.TrimSpace(n.Brought); !n.ParentHas || (v != "" && v != provisioner.RedactedMarker && v != strings.TrimSpace(n.Held)) {
			continue
		}
		missing = append(missing, n.Field)
		if n.ServerOnly {
			serverOnly = append(serverOnly, n.Field)
		} else {
			send = append(send, n.Field)
		}
	}
	if len(send) > 0 {
		says = append(says, fmt.Sprintf("send your own %s: only a sovereign-admin may use the credentials of this installation", strings.Join(send, ", ")))
	}
	if len(serverOnly) > 0 {
		says = append(says, fmt.Sprintf("%s cannot be sent in a request, so this cloud needs a sovereign-admin", strings.Join(serverOnly, ", ")))
	}
	if in.PoolDomain {
		missing = append(missing, PoolDomainField)
		says = append(says, "only a sovereign-admin may name an Organization pool domain ("+PoolDomainField+"): it is delegated with the registrar account of this installation")
	}
	if len(missing) == 0 {
		return nil
	}
	return &Refusal{Status: http.StatusForbidden, Missing: missing, Body: map[string]any{
		"error": "credentials-required", "missing": missing, "message": strings.Join(says, "; "),
	}}
}

// Parent is what the parent holds beside the operator's cloud keys and the two
// registry tokens, which are read from its files and its environment.
type Parent struct {
	RegistrarKey, RegistrarSecret string
	// DelegatesPools: the pool domains of this request are delegated here.
	DelegatesPools bool
}

// Create decides on a create, or on a Phase-0 retry of the stored request.
// It runs before any credential is filled in.
func Create(sovereignAdmin bool, p Parent, req *provisioner.Request) *Refusal {
	if ref := namedAccounts(sovereignAdmin, req); ref != nil || sovereignAdmin {
		return ref
	}
	pool := req.SovereignDomainMode == "pool"
	in := Input{
		Needs: []Need{
			{Field: "dynadotAPIKey", Brought: req.DynadotAPIKey, ParentHas: pool && p.RegistrarKey != "", Held: p.RegistrarKey},
			{Field: "dynadotAPISecret", Brought: req.DynadotAPISecret, ParentHas: pool && p.RegistrarSecret != "", Held: p.RegistrarSecret},
			{Field: "ghcrPullToken", Brought: req.GHCRPullToken, ParentHas: os.Getenv("CATALYST_GHCR_PULL_TOKEN") != "", Held: os.Getenv("CATALYST_GHCR_PULL_TOKEN")},
			{Field: "harborRobotToken", Brought: req.HarborRobotToken, ParentHas: os.Getenv("CATALYST_HARBOR_ROBOT_TOKEN") != "", Held: os.Getenv("CATALYST_HARBOR_ROBOT_TOKEN")},
		},
		// The delegation of a pool domain always signs with the parent's own
		// registrar account, also when the request brings one.
		PoolDomain: p.DelegatesPools && p.RegistrarKey != "" && len(req.OrgPoolParentDomains()) > 0,
	}
	for i, g := range provisioner.ProviderGroups(req) {
		brought, _ := req.CredentialsFor(g.Provider)
		needs, ref := cloudNeeds(i, g.Provider, "", brought)
		if ref != nil {
			return ref
		}
		in.Needs = append(in.Needs, needs...)
	}
	return Decide(in)
}

// Wipe decides on a wipe whose calls were resolved without the parent's
// credentials (providergroup.OwnCallCredentials): what the parent holds and a
// call still lacks would have to come from the parent. A call without
// credentials (Err) is left to the handler, which answers its error.
func Wipe(sovereignAdmin bool, calls []providergroup.Call) *Refusal {
	if sovereignAdmin {
		return nil
	}
	var in Input
	for i, c := range calls {
		if c.Err != nil {
			continue
		}
		needs, ref := cloudNeeds(i, c.Provider(), c.Request.CloudAccount(c.Provider()), c.Creds)
		if ref != nil {
			return ref
		}
		// The body of a wipe carries the keys of every cloud, whichever they are.
		for j := range needs {
			needs[j].ServerOnly = false
		}
		in.Needs = append(in.Needs, needs...)
	}
	return Decide(in)
}

// namedAccounts refuses a request that names an account of the parent, a name
// that the parent does not hold included, before anything is made (CLD-603).
// Anybody but a sovereign-admin gets one answer, whether the account is there
// or not.
func namedAccounts(sovereignAdmin bool, req *provisioner.Request) *Refusal {
	if len(req.CloudAccounts) == 0 {
		return nil
	}
	if !sovereignAdmin {
		return &Refusal{Status: http.StatusForbidden, Missing: []string{"cloudAccounts"}, Body: map[string]any{
			"error": "credentials-required", "missing": []string{"cloudAccounts"},
			"message": "only a sovereign-admin may name an account of this installation: send your own credentials",
		}}
	}
	err := provisioner.CheckNamedAccounts(req)
	var fe *providers.FieldError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &fe):
		return &Refusal{Status: http.StatusBadRequest, Body: map[string]any{"error": "invalid-field", "field": fe.Field, "message": fe.Message}}
	}
	return unreadable(err)
}

func unreadable(err error) *Refusal {
	return &Refusal{Status: http.StatusInternalServerError, Body: map[string]any{
		"error": "operator-credentials-unreadable", "message": err.Error(),
	}}
}

// cloudNeeds lists the operator's keys of group i's provider, in the account
// that the record names; the settings of
// the cloud calls open nothing and are not among them. A key file that cannot
// be read refuses the request: what the parent holds is then unknown. Of an
// account that is no longer mounted the parent holds nothing.
func cloudNeeds(i int, provider, account string, brought map[string]string) ([]Need, *Refusal) {
	operator, err := provisioner.OperatorAccess(provider, account)
	if err != nil && !errors.Is(err, provisioner.ErrAccountNotMounted) {
		return nil, unreadable(err)
	}
	var needs []Need
	for _, key := range slices.Sorted(maps.Keys(operator)) {
		if providergroup.IsSetting(key) {
			continue
		}
		needs = append(needs, Need{
			Field: providergroup.CredentialField(i, provider, key), Brought: brought[key], ParentHas: true, Held: operator[key],
			ServerOnly: slices.Contains(provisioner.ServerOnlyCredentialKeys, key),
		})
	}
	return needs, nil
}

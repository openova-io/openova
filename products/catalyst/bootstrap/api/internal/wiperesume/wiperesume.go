// Package wiperesume decides how a wipe goes on that ended with the process
// that ran it.
//
// The request that asks for a wipe is saved in the deployment record before
// anything is destroyed (store.WipeOrder, OrderOf). A start of the API that
// finds a record in the state of a running wipe asks Decide: either the wipe
// goes on, which is safe because every step of it can be repeated, or it ends
// as failed with the reason in plain words. No record stays in between.
//
// The record holds no credential. A wipe that goes on therefore finds the
// access to each cloud again in the keys the secret store kept for it, which the
// caller opened into Request, or in the variables file of its work folder. The
// parent's own access is used only for a cloud whose wipe a sovereign-admin
// asked for and started with that access. An access that came with a request
// and was not kept ended with the process; another one never takes its place,
// because it may open another account, where the destroy finds nothing and would
// call the wipe complete.
package wiperesume

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/wipereport"
)

// The values of store.WipeOrder.Access.
const (
	accessParent = "parent" // the parent's own access
	accessOwn    = "own"    // sent with the request, or the installation's own
)

// maxTakenUp is how often one request is taken up again. A wipe that itself
// ends the process would otherwise restart the API without end.
const maxTakenUp = 5

// OrderOf is what the request leaves in the record: for each cloud, whose
// access calls uses. No value of a credential is in it.
func OrderOf(sovereignAdmin bool, calls []providergroup.Call) *store.WipeOrder {
	order := &store.WipeOrder{Access: map[string]string{}}
	for _, c := range calls {
		if whose := whoseAccess(sovereignAdmin, c); whose != "" {
			order.Access[c.Provider()] = whose
		}
	}
	return order
}

// whoseAccess is accessParent when every secret of the call is the parent's, of
// the account that the record names; accessOwn when one is not, "" when the call
// holds none.
func whoseAccess(sovereignAdmin bool, c providergroup.Call) string {
	provider, creds := c.Provider(), c.Creds
	parent, _ := provisioner.OperatorAccess(provider, c.Request.CloudAccount(provider))
	plain := provisioner.StoredCredentialKeys(provider)
	whose := ""
	for key, value := range creds {
		if strings.TrimSpace(value) == "" || providergroup.OpensNothing(key) || plain[key] {
			continue
		}
		if !sovereignAdmin || value != parent[key] {
			return accessOwn
		}
		whose = accessParent
	}
	return whose
}

// given is what the record of an interrupted wipe kept of the credentials of
// its request, without the settings of the cloud calls.
func given(req provisioner.Request) map[string]string {
	out := map[string]string{}
	for key := range req.Credentials {
		if v := req.Credential(key); v != "" && !providergroup.IsSetting(key) {
			out[key] = v
		}
	}
	return out
}

// Wipe is a wipe that a start of the API found in a record.
type Wipe struct {
	ID      string
	Request provisioner.Request
	Root    string               // the folder of the work folders
	Order   *store.WipeOrder     // nil: the request was saved before the order existed
	Own     bool                 // the record is that of the installation this API runs on (removal.Own)
	Others  []provisioner.Holder // every other deployment
}

// Plan is the answer: Calls of the wipe that goes on, or Stopped, the reason
// it does not. Order is what the record holds from now on.
type Plan struct {
	Calls   []providergroup.Call
	Order   *store.WipeOrder
	Stopped string
}

// Decide reads the record, the work folders and the parent's mounted files. It
// calls no cloud and removes nothing.
func Decide(w Wipe) Plan {
	order := store.WipeOrder{}
	if w.Order != nil {
		order = *w.Order
	}
	order.TakenUp++
	p := Plan{Order: &order}
	fqdn := strings.TrimSpace(w.Request.SovereignFQDN)
	if w.Own {
		p.Stopped = "the record is that of the Sovereign this API runs on, which never wipes itself"
		return p
	}
	if provisioner.ResolveProvider(&w.Request) == "" {
		p.Stopped = "the record names no cloud provider"
		return p
	}
	// Asked with an order too: the name may have gone to another one while the wipe stood still.
	if other := provisioner.NameHolder(w.Others, fqdn); other != "" {
		p.Stopped = "the name " + fqdn + " is also that of deployment " + other + ", whose names and addresses the wipe could remove"
		return p
	}
	if order.TakenUp > maxTakenUp {
		p.Stopped = fmt.Sprintf("it was taken up %d times and the API restarted during it each time", maxTakenUp)
		return p
	}
	calls := providergroup.Calls(w.ID, w.Request, w.Root, nil, func(cp providers.CloudProvider, provider string, body map[string]string, req provisioner.Request, dir string) (map[string]string, *providers.FieldError) {
		if order.Access[provider] == accessParent {
			return providergroup.CallCredentials(cp, provider, body, req, dir)
		}
		if order.Access[provider] == accessOwn && req.CloudAccount(provider) != "" {
			body = given(req) // kept sealed from the request: with a named account the record alone does not say whose a key is
		}
		return providergroup.OwnCallCredentials(cp, provider, body, req, dir)
	})
	for k, c := range calls {
		if p.Stopped = noAccess(k, c, order.Access[c.Provider()]); p.Stopped != "" {
			return p
		}
	}
	p.Calls = calls
	return p
}

// noAccess says why the cloud of group k cannot be wiped with what is left of
// the access whose, "" when it can.
func noAccess(k int, c providergroup.Call, whose string) string {
	name := strconv.Quote(c.Provider())
	if c.Err != nil {
		return "the access to the cloud " + name + " cannot be used: " + c.Err.Message
	}
	field := "credentials"
	if k > 0 {
		field = "credentialsByProvider." + c.Provider()
	}
	if missing := providergroup.MissingCredential(c.Provider(), c.Request.Installation, c.Creds); missing != nil {
		field = providergroup.CredentialField(k, c.Provider(), missing.Field)
	} else if whose == "" || whoseAccess(false, c) != "" {
		return ""
	}
	why := "it was given for the running process only and ended with it"
	if whose == accessParent {
		why = "it was the parent's own access, which is no longer mounted whole"
	}
	return "the access to the cloud " + name + " is missing (" + field + "): " + why +
		"; the installation's record and the variables file of its work folder do not hold it. Send it with the next request"
}

// Event is a line about the wipe for the history of the record.
func Event(msg string) provisioner.Event {
	return provisioner.Event{Time: time.Now().UTC().Format(time.RFC3339), Phase: "wipe", Level: "info", Message: msg}
}

// TakeUp decides, saves the order with save before anything is destroyed, and
// returns the calls of the wipe that goes on, or the report of one that ended.
func (w Wipe) TakeUp(log *slog.Logger, save func(*store.WipeOrder) error) ([]providergroup.Call, *wipereport.Report) {
	p := Decide(w)
	if p.Stopped == "" {
		// The account behind an access may be another one than at the request (SOV-666).
		if fe := providergroup.CheckResumed(context.Background(), p.Calls); fe != nil {
			p.Stopped = fe.Message
		}
	}
	if err := save(p.Order); err != nil && p.Stopped == "" {
		p.Stopped = "it could not be saved to the deployment record: " + err.Error()
	}
	if p.Stopped == "" {
		log.Info("a wipe that a restart broke off goes on", "id", w.ID, "takenUp", p.Order.TakenUp)
		return p.Calls, nil
	}
	log.Error("a wipe that a restart broke off cannot go on", "id", w.ID, "reason", p.Stopped)
	r := &wipereport.Report{
		DeploymentID: w.ID, SovereignFQDN: w.Request.SovereignFQDN, Provider: provisioner.ResolveProvider(&w.Request),
		ProviderPurge: map[string][]string{}, WipedAt: time.Now().UTC().Format(time.RFC3339),
		Errors: []string{"the API restarted during the wipe and the wipe could not go on: " + p.Stopped},
	}
	r.Close(w.ID)
	return nil, r
}

// ParentZones are the zones that hold the DNS records of the Sovereign of req:
// its parent domains, or without one the domain above its own name.
func ParentZones(req provisioner.Request) (zones []string) {
	for _, pd := range req.ParentDomains {
		if pd.Name != "" {
			zones = append(zones, pd.Name)
		}
	}
	if len(zones) == 0 {
		if idx := strings.IndexByte(req.SovereignFQDN, '.'); idx > 0 {
			zones = append(zones, req.SovereignFQDN[idx+1:])
		}
	}
	return zones
}

// Package cloudkeyuse answers, at the parent, who else uses a cloud key.
//
// A Sovereign may replace and end the key it was created with only when that
// key serves it alone (the mark cloudCredentialShared: false). The parent is
// the one place that sees more than one Sovereign, so it checks the claim: at
// the create, and again when the Sovereign releases the parent. It compares
// keyed fingerprints (package cloudkey) and keeps those, never a key or its id,
// also after the record of a Sovereign is a tombstone or was deleted.
//
// What cannot be compared counts as shared. A key wrongly called shared is
// kept; a key wrongly called alone would be ended under another Sovereign.
//
// The caller holds one lock from the comparison to the write of its result
// (check then act), so that two creates never both take one key.
package cloudkeyuse

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// StatusDeleted is the status of what is kept of a deleted record.
const StatusDeleted = "deleted"

// statusWiped is the status of a deployment whose cloud resources are gone,
// which frees its key. A released Sovereign has no such status here: the report
// of its decommission takes the fingerprint off its record
// (lifecycle.Custody.Decommissioned), and it holds no key from then on.
const statusWiped = "wiped"

// Operator reads the parent's own credentials of a provider, by the name of
// the account, "" for the one without (provisioner.OperatorAccounts).
type Operator func(provider string) (map[string]map[string]string, error)

// isParents reports whether print is the key of any account of the parent. The
// parent keeps each of them, whichever one an installation was made with.
func isParents(provider, print string, accounts map[string]map[string]string) bool {
	for _, access := range accounts {
		if print == fingerprint(provider, access) {
			return true
		}
	}
	return false
}

// Holder is one deployment that has, or had, a cloud key. Keys holds the
// fingerprint of its key by provider; an empty value says that it has a key
// which could not be read.
type Holder struct {
	ID, FQDN, Owner string
	Status          string
	Shared          *bool
	Keys            map[string]string
}

// HolderOf reads a deployment. tofu is the root of the OpenTofu working
// directories, which tell the key of a deployment whose record names no
// fingerprint.
func HolderOf(id, status, owner string, req provisioner.Request, tofu string) Holder {
	return Holder{ID: id, FQDN: req.SovereignFQDN, Owner: owner, Status: status,
		Shared: req.CloudCredentialShared, Keys: Fingerprints(id, req, tofu)}
}

// Kept returns the holders whose record was deleted here. When one of the kept
// records cannot be read, a holder with an unreadable key of every provider
// stands for it, so that no key is called alone beside it.
func Kept(s *store.Store) (out []Holder) {
	if s == nil {
		return nil
	}
	recs, err := s.Deleted()
	for _, rec := range recs {
		out = append(out, Holder{ID: rec.ID, FQDN: rec.Request.SovereignFQDN, Owner: rec.OwnerEmail, Status: rec.Status,
			Shared: rec.Request.CloudCredentialShared, Keys: rec.Request.CloudCredentialFingerprint})
	}
	if err != nil {
		unread := Holder{Status: StatusDeleted, Keys: map[string]string{}}
		for _, name := range providers.Names() {
			unread.Keys[name] = ""
		}
		out = append(out, unread)
	}
	return out
}

// Fingerprints returns the fingerprint of the key of every provider of req:
// the recorded one, else the one of the credentials in memory, else the one of
// the group's work folder (its print, else its variables file).
// A provider whose file is there and gives no key
// has the empty value; one without any trace of a key is left out.
func Fingerprints(id string, req provisioner.Request, tofu string) map[string]string {
	out := map[string]string{}
	for p, print := range req.CloudCredentialFingerprint {
		out[p] = print
	}
	for _, g := range provisioner.ProviderGroups(&req) {
		if g.Provider == "" || out[g.Provider] != "" {
			continue
		}
		creds, _ := req.CredentialsFor(g.Provider) // an error is a provider without an entry
		if print := fingerprint(g.Provider, creds); print != "" {
			out[g.Provider] = print
			continue
		}
		if strings.TrimSpace(tofu) == "" {
			continue
		}
		dir := providergroup.Dir(tofu, id, req, g)
		if _, err := os.Stat(filepath.Join(dir, "tofu.auto.tfvars.json")); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		out[g.Provider] = ""
		if print := provisioner.WorkdirOwnPrint(dir); print != "" {
			out[g.Provider] = print
			continue
		}
		own := keyFields(g.Provider)
		if cp, err := providers.Get(g.Provider); err == nil && own.KeySecretField != "" {
			keys := []string{own.KeySecretField}
			if own.KeyIDField != "" {
				keys = append(keys, own.KeyIDField)
			}
			out[g.Provider] = fingerprint(g.Provider, provisioner.WorkdirCredentials(cp, keys, dir))
		}
	}
	return out
}

// Refusal is the answer to a create that may not have the key it names.
type Refusal struct{ Error, Detail string }

// AtCreate writes the fingerprints of the keys of req into it and settles its
// mark. It refuses a key that belongs to a Sovereign which was promised to
// have it alone, whatever req claims. It turns a claim of "alone" into
// "shared" when the key is the parent's own, serves another deployment, or
// cannot be compared; it never turns "shared" into "alone". mayRead says
// whether the caller may read the record of an owner, and so see its name.
func AtCreate(req *provisioner.Request, holders []Holder, operator Operator, mayRead func(owner string) bool) *Refusal {
	prints, shared := map[string]string{}, false
	for _, g := range provisioner.ProviderGroups(req) {
		if g.Provider == "" {
			continue
		}
		creds, _ := req.CredentialsFor(g.Provider) // an error is a provider without an entry: the operator's key fills it
		accounts, err := operator(g.Provider)
		merged := map[string]string{}
		for k, v := range accounts[req.CloudAccount(g.Provider)] {
			merged[k] = v
		}
		for k, v := range creds {
			if strings.TrimSpace(v) != "" {
				merged[k] = v
			}
		}
		print := fingerprint(g.Provider, merged)
		shared = shared || err != nil || print == "" || isParents(g.Provider, print, accounts)
		if print == "" {
			continue
		}
		prints[g.Provider] = print
		for _, h := range holders {
			theirs, has := h.Keys[g.Provider]
			switch {
			case h.Status == statusWiped || !has:
			case theirs == print && h.Shared != nil && !*h.Shared:
				return refusal(h, mayRead != nil && mayRead(h.Owner))
			case theirs == print || theirs == "":
				shared = true
			}
		}
	}
	req.CloudCredentialFingerprint = prints
	if shared && req.CloudCredentialShared != nil {
		req.CloudCredentialShared = &shared
	}
	return nil
}

func refusal(h Holder, named bool) *Refusal {
	whose := "a Sovereign"
	if named {
		whose = "the Sovereign " + h.FQDN + " (deployment " + h.ID + ")"
	}
	r := &Refusal{Error: "cloud-key-in-use", Detail: "This cloud key belongs to " + whose + " that may replace it. Use a key of its own for the new Sovereign."}
	switch h.Status {
	case store.StatusReleased:
		r.Detail = "This cloud key belongs to " + whose + " that this parent has released and that may replace it. Use a key of its own for the new Sovereign. " +
			"If the released Sovereign is gone, its owner or a sovereign-admin of this parent frees the key with the report of its decommission: POST /api/v1/deployments/{id}/decommissioned with the header X-Confirm-Sovereign-FQDN set to its FQDN."
	case StatusDeleted:
		r.Detail = "This cloud key belongs to " + whose + " whose record was deleted here without a wipe, so it may still run and may replace the key. Use a key of its own for the new Sovereign."
	}
	return r
}

// Compare says for each provider of deployment id whether its key is the
// parent's own operator credential, and whether another deployment here has
// it. What cannot be compared is true. It also returns the fingerprints it
// compared.
func Compare(id string, req provisioner.Request, tofu string, holders []Holder, operator Operator) (same, elsewhere map[string]bool, prints map[string]string) {
	same, elsewhere, prints = map[string]bool{}, map[string]bool{}, map[string]string{}
	found := Fingerprints(id, req, tofu)
	for _, g := range provisioner.ProviderGroups(&req) {
		p := g.Provider
		if p == "" {
			continue
		}
		print := found[p]
		accounts, err := operator(p)
		same[p] = print == "" || err != nil || isParents(p, print, accounts)
		elsewhere[p] = print == ""
		for _, h := range holders {
			if theirs, has := h.Keys[p]; has && h.Status != statusWiped && h.ID != id && (theirs == print || theirs == "") {
				elsewhere[p] = true
			}
		}
		if print != "" {
			prints[p] = print
		}
	}
	return same, elsewhere, prints
}

// DeletedRecord is what is kept of a record that is deleted while its
// Sovereign may still stand: which key it had, under which mark, and whose it
// was. A key that could not be read is kept with the empty value it has in h,
// which no key is called alone beside. last is what its last wipe read, kept
// with it. ok is false when there is nothing to keep: no reading, and the
// Sovereign was wiped or there is no trace of a key. Of a wiped one only the
// reading is kept: its key is free.
func DeletedRecord(h Holder, last *store.LastReading) (rec store.Record, ok bool) {
	rec = store.Record{ID: h.ID, Status: StatusDeleted, OwnerEmail: h.Owner, LastReading: last, Request: store.RedactedRequest{SovereignFQDN: h.FQDN}}
	if h.Status == statusWiped {
		rec.Status = statusWiped
		return rec, last != nil
	}
	rec.Request.CloudCredentialShared, rec.Request.CloudCredentialFingerprint = h.Shared, h.Keys
	return rec, last != nil || len(h.Keys) > 0
}

// fingerprint is cloudkey.Fingerprint of the two fields of creds that the
// provider's profile names as the key itself: the credentials at the parent
// also hold where the cloud answers, which is no part of the key.
func fingerprint(provider string, creds map[string]string) string {
	own := keyFields(provider)
	key := map[string]string{}
	for _, field := range []string{own.KeyIDField, own.KeySecretField} {
		if v := strings.TrimSpace(creds[field]); field != "" && v != "" && v != provisioner.RedactedMarker {
			key[field] = v
		}
	}
	if own.KeyIDField != "" && key[own.KeyIDField] == "" {
		return "" // half a key is not the key
	}
	return cloudkey.Fingerprint(provider, key)
}

// ownKeys caches keyFields by the profiles' directory and the provider.
var ownKeys sync.Map

func keyFields(provider string) cloudprofile.OwnKey {
	at := provisioner.ProvidersDir + "\x00" + provider
	if own, ok := ownKeys.Load(at); ok {
		return own.(cloudprofile.OwnKey)
	}
	profile, err := provisioner.EffectiveProfile(provider, "")
	if err != nil {
		return cloudprofile.OwnKey{}
	}
	ownKeys.Store(at, profile.Spec.Identity.OwnKey)
	return profile.Spec.Identity.OwnKey
}

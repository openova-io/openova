// Package cloudsweep runs the orphan sweep of every registered provider and
// decides which installations have ended, so that a sweep removes only what
// provably belongs to one of them.
package cloudsweep

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// Swept is the count of one kind of a cloud orphan sweep.
type Swept struct {
	Kind  string
	Count int
}

// LogKey is the key under which a pass logs the count. #5545: with the
// destructive gate closed nothing was removed and the count is a WOULD-REAP
// count; under a "...Deleted" key a dry run reported deletions that never
// happened.
func (s Swept) LogKey(destructive bool) string {
	var b strings.Builder
	for _, word := range strings.Split(s.Kind, "_") {
		if word != "" {
			b.WriteString(strings.ToUpper(word[:1]) + word[1:])
		}
	}
	if destructive {
		return "orphan" + b.String() + "Deleted"
	}
	return "orphan" + b.String() + "WouldReap"
}

// Record is what a pass reads of the record of an installation.
type Record struct {
	ID, Status string
	FinishedAt time.Time
	Request    provisioner.Request
}

func (r Record) wiped() bool { return r.Status == "wiped" }

// keepUnsearched bounds how long the record of a wiped installation waits for a
// search that never answers, for example because the account is gone. What was
// seen to be there is not bounded: its record stays until it is gone.
const keepUnsearched = 30 * 24 * time.Hour

// Standing is, by the id of a wiped installation, why its record must stay: the
// record is the proof that what carries its mark belongs to an installation
// that has ended.
type Standing map[string]standing

type standing struct {
	why  string
	seen bool // something of it is still there, as opposed to: nobody could look
}

func (s Standing) add(id, why string, seen bool) {
	old := s[id]
	if old.why != "" {
		why = old.why + "; " + why
	}
	s[id] = standing{why: why, seen: old.seen || seen}
}

// Keeps reports whether the record of the wiped installation id, wiped age ago,
// must stay, and why. A why without keep: the record waited keepUnsearched for a
// search and goes without one, which the caller says aloud.
func (s Standing) Keeps(id string, age time.Duration) (why string, keep bool) {
	r, ok := s[id]
	return r.why, ok && (r.seen || age < keepUnsearched)
}

// Pass is one run over all providers.
type Pass struct {
	Log         *slog.Logger
	Store       *store.Store // nil: only the records in memory count
	Destructive bool
	// Protected returns the 8-character id prefixes no sweep may touch.
	Protected func() map[string]struct{}
	// Root is the root of the OpenTofu working directories.
	Root string
	// InMemory calls add for each record in memory.
	InMemory func(add func(Record))
}

// accounts returns the accounts of provider name that a pass looks at, each by
// its name: the one without a name, every one that the parent holds, and every
// one that a record in memory names.
func (p Pass) accounts(name string) []string {
	held, err := provisioner.OperatorAccounts(name)
	if err != nil {
		p.Log.Warn("[JANITOR] not every credential file of the parent was read", "provider", name, "err", err.Error())
	}
	out := append([]string{""}, slices.Collect(maps.Keys(held))...)
	p.InMemory(func(r Record) { out = append(out, r.Request.CloudAccount(name)) })
	slices.Sort(out)
	return slices.Compact(out)
}

// Credentials returns the credentials that the sweep of one account of provider
// name runs under: those of the first record of that account, by id, whose
// credentials hold every field its cloud profile marks required, else the files
// of the account alone (#4466: the last wipe deletes its own variables file). ok
// is false when neither resolves. A record counts when one of its provider
// groups is of provider name, and the credentials are that group's own
// (providergroup.CallFor), never another provider's or another account's.
func (p Pass) Credentials(cp providers.CloudProvider, name, account string) (map[string]string, bool) {
	var recs []Record
	p.InMemory(func(r Record) {
		if providergroup.IndexOf(&r.Request, name) >= 0 && r.Request.CloudAccount(name) == account {
			recs = append(recs, r)
		}
	})
	slices.SortFunc(recs, func(a, b Record) int { return strings.Compare(a.ID, b.ID) })
	for _, r := range recs {
		groups := provisioner.ProviderGroups(&r.Request)
		c := providergroup.CallFor(r.ID, r.Request, groups, providergroup.IndexOf(&r.Request, name), p.Root, nil, cp, providergroup.CallCredentials)
		if c.Err != nil {
			p.Log.Warn("[JANITOR] the cloud calls of the deployment get no installation, so the adapter refuses them", "id", r.ID, "err", c.Err.Error())
		}
		if providergroup.MissingCredential(name, c.Request.Installation, c.Creds) == nil {
			return c.Creds, true
		}
	}
	var bare provisioner.Request
	if account != "" {
		bare.CloudAccounts = map[string]string{name: account}
	}
	creds, fe := providergroup.CallCredentials(cp, name, nil, bare, "")
	if fe != nil {
		p.Log.Warn("[JANITOR] the orphan sweep of the operator's account gets no installation", "provider", name, "account", account, "err", fe.Error())
		return nil, false
	}
	return creds, providergroup.MissingCredential(name, "", creds) == nil
}

// place is how a pass names one account of a provider.
func place(name, account string) string {
	if account == "" {
		return name
	}
	return name + ", account " + account
}

// Run runs the project-wide orphan sweep of every registered provider whose
// adapter implements providers.OrphanSweeper, once in every account of it
// (accounts). It returns the count of each kind
// in the order the sweepers name them, and the installations in memory whose
// record must stay: something of them is still there, a sweep failed, or one of
// their providers was not searched for them. A provider without a sweeper, or
// without credentials (no account of that provider on this mothership), is
// skipped. A run may take the sum of the adapter's per-kind budgets; errors are
// logged, never returned.
func (p Pass) Run() ([]Swept, Standing) {
	var out []Swept
	stand := Standing{}
	skipped := map[string]string{}           // place to why nobody looked there
	answered := map[string]map[string]bool{} // provider to the ids its sweep answered for
	for _, name := range providers.Names() {
		sweeper, ok, err := providers.As[providers.OrphanSweeper](name)
		if err != nil || !ok {
			skipped[name] = "this provider has no search"
			continue
		}
		cp, _ := providers.Get(name)
		answered[name] = map[string]bool{}
		for _, account := range p.accounts(name) {
			creds, ok := p.Credentials(cp, name, account)
			if !ok {
				skipped[place(name, account)] = "no credentials for this provider"
				continue
			}
			p.sweep(name, account, creds, sweeper, answered[name], stand, &out)
		}
	}
	p.InMemory(func(r Record) {
		if !r.wiped() {
			return
		}
		for _, g := range provisioner.ProviderGroups(&r.Request) {
			if !answered[g.Provider][r.ID] {
				at := place(g.Provider, r.Request.CloudAccount(g.Provider))
				why := cmp.Or(skipped[at], skipped[g.Provider], "the search did not ask for this installation")
				stand.add(r.ID, cmp.Or(at, "no provider in the record")+": not searched: "+why, false)
			}
		}
	})
	return out, stand
}

// sweep runs the sweep of one account and adds what it says to answered, stand
// and out.
func (p Pass) sweep(name, account string, creds map[string]string, sweeper providers.OrphanSweeper, answered map[string]bool, stand Standing, out *[]Swept) {
	protected := p.Protected() // #4454: protect by DEFAULT
	ended, at := p.ended(name, account, protected), place(name, account)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	res, err := sweeper.SweepOrphans(ctx, providers.SweepInput{
		Creds:        providers.ProviderCreds{Raw: creds},
		ProtectedIDs: protected,
		Ended:        ended,
		Destructive:  p.Destructive,
		Progress:     func(msg string) { p.Log.Info("[JANITOR] " + msg) },
	})
	cancel()
	if err != nil {
		p.Log.Warn("[JANITOR] orphan sweep error", "provider", name, "account", account, "err", err.Error())
	}
	for _, e := range ended {
		answered[e.ID] = true
		if err != nil {
			stand.add(e.ID, at+": the sweep did not end well", false)
		}
		if why := res.NotSearched[e.ID]; why != "" {
			stand.add(e.ID, at+": not searched: "+why, false)
		}
		if items := res.Remaining[e.ID]; len(items) > 0 {
			stand.add(e.ID, at+": "+strings.Join(items, ", "), true)
		}
	}
	for _, kind := range sweeper.SweepKinds() {
		i := slices.IndexFunc(*out, func(k Swept) bool { return k.Kind == kind })
		if i < 0 {
			*out = append(*out, Swept{Kind: kind})
			i = len(*out) - 1
		}
		(*out)[i].Count += res.Deleted[kind]
	}
}

// ended returns, by id, the installations of one account of provider name whose record says
// "wiped", with the end of their wipe and the regions they had there: the only
// ones whose marked remains a sweep removes. The store is read as well as the
// memory, which drops a wiped record a minute after its wipe. An installation
// whose prefix is protected has not ended. A domain is not its own when a record
// that is not wiped has the same one, or when a record could not be read.
func (p Pass) ended(name, account string, protected map[string]struct{}) []providers.EndedInstallation {
	records := map[string]Record{}
	add := func(r Record) { records[r.ID] = r }
	allRead := true
	if p.Store != nil {
		stored, err := p.Store.LoadAll(func(path string, err error) {
			allRead = false
			p.Log.Warn("[JANITOR] a record was not read, so no domain proves in this pass that something belongs to an ended installation", "path", path, "err", err.Error())
		})
		if err != nil {
			allRead = false
			p.Log.Warn("[JANITOR] the stored records were not read, so only the wiped records in memory count", "err", err.Error())
		}
		for _, r := range stored {
			add(Record{ID: r.ID, Status: r.Status, FinishedAt: r.FinishedAt, Request: r.Request.ToProvisionerRequest()})
		}
	}
	p.InMemory(add) // the memory wins

	inUse := map[string]bool{}
	for _, r := range records {
		if !r.wiped() {
			inUse[domainKey(r.Request.SovereignFQDN)] = true
		}
	}
	var out []providers.EndedInstallation
	for id, r := range records {
		if !r.wiped() || len(id) < 8 {
			continue
		}
		if _, ok := protected[id[:8]]; ok {
			continue
		}
		k := providergroup.IndexOf(&r.Request, name)
		if k < 0 || r.Request.CloudAccount(name) != account {
			continue
		}
		fqdn := r.Request.SovereignFQDN
		out = append(out, providers.EndedInstallation{
			ID: id, FQDN: fqdn, FQDNIsOwn: allRead && !inUse[domainKey(fqdn)],
			EndedAt: r.FinishedAt, CloudRegions: cloudRegionsOf(&r.Request, k),
		})
	}
	slices.SortFunc(out, func(a, b providers.EndedInstallation) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// domainKey is the form in which two spellings of one domain are equal.
func domainKey(fqdn string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(fqdn), "."))
}

// cloudRegionsOf returns the cloud regions of provider group k of req, each once.
func cloudRegionsOf(req *provisioner.Request, k int) []string {
	var out []string
	add := func(region string) {
		if region = strings.TrimSpace(region); region != "" && !slices.Contains(out, region) {
			out = append(out, region)
		}
	}
	for _, i := range provisioner.ProviderGroups(req)[k].RegionIdx {
		add(req.Regions[i].CloudRegion)
	}
	if len(req.Regions) == 0 {
		add(req.Region)
	}
	return out
}

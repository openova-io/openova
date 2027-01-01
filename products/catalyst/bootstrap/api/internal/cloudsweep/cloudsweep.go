// Package cloudsweep runs the orphan sweep of every registered provider and
// decides which installations have ended, so that a sweep removes only what
// provably belongs to one of them.
package cloudsweep

import (
	"cmp"
	"context"
	"log/slog"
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
	// Credentials resolves what the sweep of a provider runs under.
	Credentials func(cp providers.CloudProvider, name string) (map[string]string, bool)
	// InMemory calls add for each record in memory.
	InMemory func(add func(Record))
}

// Run runs the project-wide orphan sweep of every registered provider whose
// adapter implements providers.OrphanSweeper. It returns the count of each kind
// in the order the sweepers name them, and the installations in memory whose
// record must stay: something of them is still there, a sweep failed, or one of
// their providers was not searched for them. A provider without a sweeper, or
// without credentials (no account of that provider on this mothership), is
// skipped. A run may take the sum of the adapter's per-kind budgets; errors are
// logged, never returned.
func (p Pass) Run() ([]Swept, Standing) {
	var out []Swept
	stand := Standing{}
	skipped := map[string]string{}           // provider to why nobody looked there
	answered := map[string]map[string]bool{} // provider to the ids its sweep answered for
	for _, name := range providers.Names() {
		sweeper, ok, err := providers.As[providers.OrphanSweeper](name)
		if err != nil || !ok {
			skipped[name] = "this provider has no search"
			continue
		}
		cp, _ := providers.Get(name)
		creds, ok := p.Credentials(cp, name)
		if !ok {
			skipped[name] = "no credentials for this provider"
			continue
		}
		protected := p.Protected() // #4454: protect by DEFAULT
		ended := p.ended(name, protected)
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
			p.Log.Warn("[JANITOR] orphan sweep error", "provider", name, "err", err.Error())
		}
		answered[name] = map[string]bool{}
		for _, e := range ended {
			answered[name][e.ID] = true
			if err != nil {
				stand.add(e.ID, name+": the sweep did not end well", false)
			}
			if why := res.NotSearched[e.ID]; why != "" {
				stand.add(e.ID, name+": not searched: "+why, false)
			}
			if items := res.Remaining[e.ID]; len(items) > 0 {
				stand.add(e.ID, name+": "+strings.Join(items, ", "), true)
			}
		}
		for _, kind := range sweeper.SweepKinds() {
			i := slices.IndexFunc(out, func(k Swept) bool { return k.Kind == kind })
			if i < 0 {
				out = append(out, Swept{Kind: kind})
				i = len(out) - 1
			}
			out[i].Count += res.Deleted[kind]
		}
	}
	p.InMemory(func(r Record) {
		if !r.wiped() {
			return
		}
		for _, g := range provisioner.ProviderGroups(&r.Request) {
			if !answered[g.Provider][r.ID] {
				why := cmp.Or(skipped[g.Provider], "the search did not ask for this installation")
				stand.add(r.ID, cmp.Or(g.Provider, "no provider in the record")+": not searched: "+why, false)
			}
		}
	})
	return out, stand
}

// ended returns, by id, the installations of provider name whose record says
// "wiped", with the end of their wipe and the regions they had there: the only
// ones whose marked remains a sweep removes. The store is read as well as the
// memory, which drops a wiped record a minute after its wipe. An installation
// whose prefix is protected has not ended. A domain is not its own when a record
// that is not wiped has the same one, or when a record could not be read.
func (p Pass) ended(name string, protected map[string]struct{}) []providers.EndedInstallation {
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
		if k < 0 {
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

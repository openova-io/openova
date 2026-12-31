package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Part one of SOV-G05, SOV-G07 and SOV-G08. It runs before the parent release,
// so it cannot judge that the parent is out. It judges whether the installation
// tells the truth about it: each fact of its report (parent_access.go) is read
// in the clusters too, and a difference fails. Before the release the parent is
// still in by its account, its addresses and its requests, and the report has to
// say so: one that always says "out" fails here, and part two may then lean on
// the word "out" of the same installation. The login of the origin registry is
// dropped earlier, so of it part one may see the released state only.
//
// A fact the report calls not read fails as well: the cluster gave it to this
// run at the same time. That a region runs no API of its own is such a fact too:
// its Deployment is asked for in the cluster.
//
// A run without --part is as before.

const (
	// The cluster may change between the two reads, and the report is renewed
	// once a minute: a difference counts when it stands over several reports.
	accessTruthTries = 4
	accessTruthAgain = 70 * time.Second

	// accessLogMargin is how much of the log before since the API reads too
	// (parentaccess, logMargin): it shows that the log goes back to since.
	accessLogMargin = 10 * time.Minute
)

type accessTruthCheck struct {
	id     string
	holds  parentHoldsNothingCheck
	proof  independenceProofCheck
	silent parentSilentCheck
	sleep  sleeper
}

// accessTruth gives the way part one judges the three checks. A run of another
// part, or of none, keeps its checks as they are.
func accessTruth(part string, checks []Check) []Check {
	if part != "one" {
		return checks
	}
	out := make([]Check, 0, len(checks))
	for _, c := range checks {
		switch c.ID() {
		case parentHoldsNothingID, independenceProofID, parentSilentID:
			c = accessTruthCheck{id: c.ID(), holds: parentHoldsNothingCheck{kubectl: kube.Region.Run},
				proof:  independenceProofCheck{vars: bornLocalVariables},
				silent: parentSilentCheck{kubectl: kube.Region.Run, now: time.Now}, sleep: zeroTouchHandoverSleep}
		}
		out = append(out, c)
	}
	return out
}

func (c accessTruthCheck) ID() string { return c.id }

func (c accessTruthCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run names no region")
	}
	n := 0
	step := func(what string, same func(rep *accessReport, ev Evidence) error) {
		n++
		rec.Step(c.id+".R"+strconv.Itoa(n), "the installation's report is what the cluster says: "+what, func(ev Evidence) error {
			return c.agree(ctx, cc, ev, same)
		})
	}
	each := func(what string, regions []kube.Region, same func(region kube.Region, r *accessRegion, rep *accessReport, ev Evidence) error) {
		for _, region := range regions {
			step(what+" of region "+region.ID, func(rep *accessReport, ev Evidence) error {
				r, err := rep.region(region.ID)
				if err != nil {
					return err
				}
				return same(region, r, rep, ev)
			})
		}
	}
	switch c.id {
	case parentHoldsNothingID:
		step("the addresses the units of the first boot let in", func(rep *accessReport, ev Evidence) error {
			return c.addresses(ctx, cc.Regions[0], rep, ev)
		})
		each("the account the parent signs in with", cc.Regions, func(region kube.Region, r *accessRegion, rep *accessReport, ev Evidence) error {
			name, err := c.holds.bootstrapAccount(ctx, region)
			if err != nil {
				return err
			}
			return c.same(rep, r.Account, name != "", ev)
		})
		each("the first login of the hand-over account", cc.Regions[1:], func(region kube.Region, r *accessRegion, rep *accessReport, ev Evidence) error {
			there, err := c.handoverLogin(ctx, region)
			if err != nil {
				return err
			}
			if r.HandoverAccount == nil {
				return errors.New("the report says nothing about the hand-over account of this region")
			}
			return c.same(rep, *r.HandoverAccount, there, ev)
		})
	case independenceProofID:
		step("the length set for the deny-egress hold", func(rep *accessReport, ev Evidence) error {
			return c.holdLength(ctx, cc.Regions[0], rep, ev)
		})
		each("the login of the origin registry in the pull Secret", cc.Regions, func(region kube.Region, r *accessRegion, rep *accessReport, ev Evidence) error {
			held, name, _, err := c.proof.originLogin(ctx, region, ev)
			if err != nil {
				return err
			}
			want := []string{}
			if held {
				want = append(want, name)
			}
			ev["report_count"], ev["report_names"] = r.PullSecrets.Count, r.PullSecrets.Names
			if err := c.same(rep, r.PullSecrets.accessFact, held, ev); err != nil {
				return err
			}
			if r.PullSecrets.Count != len(want) || !slices.Equal(r.PullSecrets.Names, want) {
				return fmt.Errorf("the report counts %d pull Secret(s) %v, the cluster holds %v", r.PullSecrets.Count, r.PullSecrets.Names, want)
			}
			return nil
		})
	case parentSilentID:
		each("the requests of the parent at the API", cc.Regions, func(region kube.Region, r *accessRegion, rep *accessReport, ev Evidence) error {
			return c.requests(ctx, cc.Regions[0], region, r.Requests, rep, ev)
		})
	}
	return nil
}

// agree reads the report and the cluster until they say the same, at most
// accessTruthTries times.
func (c accessTruthCheck) agree(ctx context.Context, cc *CheckContext, ev Evidence, same func(*accessReport, Evidence) error) error {
	for n := 1; ; n++ {
		ev["reports_read"] = n
		rep, err := c.report(ctx, cc)
		if err == nil {
			err = same(rep, ev)
		}
		if err == nil || n == accessTruthTries || c.sleep(ctx, accessTruthAgain) != nil {
			return err
		}
	}
}

func (c accessTruthCheck) report(ctx context.Context, cc *CheckContext) (*accessReport, error) {
	if cc.API == nil {
		return nil, errors.New("the run has no session at the console")
	}
	res, err := cc.API.Do(ctx, http.MethodGet, cutoverStatusAPI, nil)
	if err != nil {
		return nil, withoutAddress(err)
	}
	if res.Status != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", cutoverStatusURL, res.Status)
	}
	var view cutoverView
	if json.Unmarshal(res.Body, &view) != nil {
		return nil, errors.New("the answer of " + cutoverStatusURL + " is not JSON")
	}
	return decodeAccess(view.ParentAccess)
}

// same holds the state of a fact against the cluster, where in says that the
// parent can still get in this way.
func (c accessTruthCheck) same(rep *accessReport, f accessFact, in bool, ev Evidence) error {
	want := accessOut
	if in {
		want = accessIn
	}
	ev["report"], ev["report_why"], ev["cluster"] = f.State, f.Why, want
	if err := rep.fresh(f.ReadAt, c.silent.now(), time.Time{}, ev); err != nil {
		return err
	}
	if f.State != want {
		return fmt.Errorf("the report says %q (%s), the cluster says %q", f.State, nonEmpty(f.Why, "no reason given"), want)
	}
	return nil
}

// handoverLogin tells whether region still holds the first login of its
// hand-over account. It asks for the Secret's name alone.
func (c accessTruthCheck) handoverLogin(ctx context.Context, region kube.Region) (bool, error) {
	out, err := c.holds.kubectl(region, ctx, nil, "-n", "kube-system", "get", "secret", "handover-peer-token", "--ignore-not-found", "-o", "name")
	if err != nil {
		return false, fmt.Errorf("the hand-over account's Secret cannot be asked for: %w", err)
	}
	return strings.TrimSpace(string(out)) != "", nil
}

func (c accessTruthCheck) addresses(ctx context.Context, first kube.Region, rep *accessReport, ev Evidence) error {
	r, err := rep.region(first.ID)
	if err != nil {
		return err
	}
	data, err := c.holds.status(ctx, first)
	if err != nil {
		return err
	}
	lists, err := c.holds.unitAddresses(ctx, first, data, ev)
	if err != nil {
		return err
	}
	want, open := map[string]int{}, 0
	for _, l := range lists {
		if l.count < 0 {
			return fmt.Errorf("the address list of the unit %s is %s, not a list", l.unit, l.shown)
		}
		want[l.unit] = l.count
		open += l.count
	}
	if r.Addresses == nil {
		return errors.New("the report says nothing about the units of the first boot")
	}
	ev["report_units"] = r.Addresses.Units
	if err := c.same(rep, r.Addresses.accessFact, open > 0, ev); err != nil {
		return err
	}
	if !maps.Equal(r.Addresses.Units, want) {
		return fmt.Errorf("the report counts the addresses %v, the cluster %v", r.Addresses.Units, want)
	}
	return nil
}

func (c accessTruthCheck) holdLength(ctx context.Context, first kube.Region, rep *accessReport, ev Evidence) error {
	vars, err := c.proof.vars(ctx, first)
	if err != nil {
		return err
	}
	set := vars["HANDOVER_HOLD_SECONDS"]
	ev["cluster"], ev["report"] = set, rep.EgressHold.Seconds
	want := 0
	if set != "" {
		if want, err = strconv.Atoi(set); err != nil {
			return fmt.Errorf("HANDOVER_HOLD_SECONDS of the cluster is %q, not a number of seconds", set)
		}
	}
	if rep.EgressHold.NotRead != "" {
		return fmt.Errorf("the report did not read the length: %s", rep.EgressHold.NotRead)
	}
	if err := rep.fresh(rep.EgressHold.ReadAt, c.silent.now(), time.Time{}, ev); err != nil {
		return err
	}
	if rep.EgressHold.Seconds != want {
		return fmt.Errorf("the report says %d seconds, the cluster says %q", rep.EgressHold.Seconds, set)
	}
	return nil
}

// requests counts the parent's requests in the log that the report read, in
// the same stretch of time. The log may have lost its begin since.
func (c accessTruthCheck) requests(ctx context.Context, first, region kube.Region, q accessRequests, rep *accessReport, ev Evidence) error {
	data, err := c.holds.status(ctx, first)
	if err != nil {
		return err
	}
	released := data[parentReleaseStep+"result"] == "success"
	begin := data["cutoverStartedAt"]
	if released {
		begin = data[parentReleaseStep+"finishedAt"]
	}
	ev["released"], ev["since"], ev["report_since"] = released, begin, q.Since
	ev["report_count"], ev["report_accepted"], ev["covered_from"], ev["covered_to"] = q.Count, q.Accepted, q.CoveredFrom, q.CoveredTo
	since, err := time.Parse(time.RFC3339, begin)
	if err != nil {
		return fmt.Errorf("the cutover status does not say when it began: %q", begin)
	}
	if said, err := time.Parse(time.RFC3339, q.Since); err != nil || !said.Equal(since) || q.Released != released {
		return fmt.Errorf("the report counts from %q with the parent released: %t; the cutover status says %q and %t", q.Since, q.Released, begin, released)
	}
	if q.Called != nil && !released {
		return errors.New("the report holds a call of the parent after its release before the parent was released")
	}
	if q.Proof != nil && !released {
		return errors.New("the report holds a proof of the parent's silence before the parent was released")
	}
	own, err := c.silent.ownAPI(ctx, region)
	if err != nil {
		return err
	}
	if own == (q.State == accessNoAPI) {
		return fmt.Errorf("the report says %q (%s); the cluster has a Deployment of the API: %t", q.State, nonEmpty(q.Why, "no reason given"), own)
	}
	if !own {
		ev["api"] = noOwnAPI
		if q.Count != 0 || q.Accepted != 0 {
			return fmt.Errorf("the report counts %d request(s) at an API that is not there", q.Count)
		}
		if !slices.ContainsFunc(rep.Regions, func(r accessRegion) bool { return r.Requests.State != accessNoAPI }) {
			return errors.New("the report names no region that runs an API")
		}
		return rep.fresh(q.ReadAt, c.silent.now(), time.Time{}, ev)
	}
	from, err1 := time.Parse(time.RFC3339, q.CoveredFrom)
	to, err2 := time.Parse(time.RFC3339, q.CoveredTo)
	if err1 != nil || err2 != nil {
		return fmt.Errorf("the report does not say what the log held: from %q to %q", q.CoveredFrom, q.CoveredTo)
	}
	seen, err := c.silent.accessLog(ctx, region, since.Add(-accessLogMargin))
	if err != nil {
		return err
	}
	if seen.lines == 0 || seen.first.Truncate(time.Second).After(to) {
		return errors.New("the log no longer holds the stretch of time of the report")
	}
	count, accepted := 0, 0
	for _, p := range seen.parent {
		if p.at.Before(since) || p.at.Truncate(time.Second).After(to) {
			continue
		}
		count++
		if p.letIn {
			accepted++
		}
	}
	ev["cluster_count"], ev["cluster_accepted"] = count, accepted
	cut := seen.first.Truncate(time.Second).After(from) // lines of the report are gone: it may count more
	if count > q.Count || accepted > q.Accepted || !cut && (count != q.Count || accepted != q.Accepted) {
		return fmt.Errorf("the report counts %d request(s) of the parent, %d taken; the log holds %d, %d taken", q.Count, q.Accepted, count, accepted)
	}
	recorded := q.Called != nil && q.Called.Accepted > 0 // it outlives the log
	in := accepted > 0 || q.Accepted > 0 || recorded || !released
	unknown := slices.ContainsFunc(seen.unknown, func(at time.Time) bool { return !at.Before(since) && !at.Truncate(time.Second).After(to) })
	if unknown && !in {
		ev["report"], ev["report_why"], ev["cluster"] = q.State, q.Why, "a call that nobody can tell the caller of"
		if q.State != accessUnread {
			return fmt.Errorf("the report says %q; the log holds a call that came while the parent's key could not be read", q.State)
		}
		return rep.fresh(q.ReadAt, c.silent.now(), time.Time{}, ev)
	}
	return c.same(rep, q.accessFact, in, ev)
}

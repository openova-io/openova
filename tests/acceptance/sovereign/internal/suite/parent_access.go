package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The installation's own report about its parent's access: the field
// parentAccess of the cutover status route
// (docs/contracts/sovereign-parent-access.schema.json). An owner without a login
// to a cluster reads there what only a cluster knows. Two readings of it:
//
//   - Part one, while a login exists, reads each fact in the cluster and in the
//     report and fails when they differ (parent_access_truth.go).
//   - Part two judges the released state from it, beside what it probes from
//     outside itself (below).
//
// The report is the installation's word at a trust boundary: a state that is
// absent, unknown, old or not read is never read as "the parent is out".

const (
	accessIn  = "in"
	accessOut = "out"
	// accessNoAPI is a word about the requests alone: the region runs no API.
	accessNoAPI  = "no-api"
	accessUnread = "not-read"

	// accessMaxAge is the oldest reading that is judged. The API renews a
	// reading older than a minute at the next call; one of five minutes was
	// not renewed at the calls between, so the report stands still. The
	// console calls a report old from the same age.
	accessMaxAge = 5 * time.Minute
	// accessClockSlack is how far ahead the installation's clock may be.
	accessClockSlack = 2 * time.Minute

	// accessWait is how long part two waits for a report whose facts are all
	// read: the log of the API needs parentSilentWindow after the release, or
	// after a start of the API, before it shows a silence.
	accessWait  = parentSilentWindow + 5*time.Minute
	accessEvery = 30 * time.Second
)

type accessFact struct {
	State  string `json:"state"`
	ReadAt string `json:"readAt"`
	Why    string `json:"why"`
}

type accessAddresses struct {
	accessFact
	Units map[string]int `json:"units"`
}

type accessPullSecrets struct {
	accessFact
	Count int      `json:"count"`
	Names []string `json:"names"`
}

type accessRequests struct {
	accessFact
	Since       string `json:"since"`
	Released    bool   `json:"released"`
	CoveredFrom string `json:"coveredFrom"`
	CoveredTo   string `json:"coveredTo"`
	Count       int    `json:"count"`
	Accepted    int    `json:"accepted"`
	Last        string `json:"last"`
	// Called is a call the installation has seen since the release, as the
	// cutover's record holds it, whatever became of the log.
	Called *accessCalled `json:"called"`
	// Proof is what the cutover's record holds of the silence. The API wrote
	// it once, when its log still went back to the release.
	Proof *accessProof `json:"proof"`
}

type accessCalled struct {
	Last     string `json:"last"`
	Count    int    `json:"count"`
	Accepted int    `json:"accepted"`
}

type accessProof struct {
	Since string `json:"since"`
	Until string `json:"until"`
	Count *int   `json:"count"`
}

type accessRegion struct {
	Region  string     `json:"region"`
	Account accessFact `json:"account"`
	// HandoverAccount is a fact of each region but the first.
	HandoverAccount *accessFact       `json:"handoverAccount"`
	Addresses       *accessAddresses  `json:"addresses"`
	PullSecrets     accessPullSecrets `json:"pullSecrets"`
	Requests        accessRequests    `json:"requests"`
}

type accessReport struct {
	AgeSeconds int `json:"ageSeconds"`
	EgressHold struct {
		Seconds int    `json:"seconds"`
		ReadAt  string `json:"readAt"`
		NotRead string `json:"notRead"`
	} `json:"egressHold"`
	Regions []accessRegion `json:"regions"`
	NotRead []string       `json:"notRead"`
}

// decodeAccess reads parentAccess of the status route.
func decodeAccess(raw json.RawMessage) (*accessReport, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, notJudged("the installation gives no report about its parent's access (parentAccess of " + cutoverStatusURL + ")")
	}
	var rep accessReport
	if json.Unmarshal(raw, &rep) != nil {
		return nil, notJudged("the installation's report about its parent's access is not of the agreed form")
	}
	return &rep, nil
}

// region is the one entry of the region id.
func (r *accessReport) region(id string) (*accessRegion, error) {
	var found *accessRegion
	for i := range r.Regions {
		if r.Regions[i].Region != id {
			continue
		}
		if found != nil {
			return nil, notJudged("the report speaks twice of region " + id)
		}
		found = &r.Regions[i]
	}
	if found == nil {
		return nil, notJudged(fmt.Sprintf("the report does not speak of region %s; it could not read: %s", id, nonEmpty(strings.Join(r.NotRead, "; "), "nothing named")))
	}
	return found, nil
}

// fresh says why a fact read at readAt says nothing about now: it is old, or
// it was read before since.
func (r *accessReport) fresh(readAt string, now, since time.Time, ev Evidence) error {
	ev["source"], ev["read_at"], ev["age_seconds"] = "parentAccess of "+cutoverStatusURL, readAt, r.AgeSeconds
	at, err := time.Parse(time.RFC3339, readAt)
	if err != nil {
		return notJudged("the report does not say when the fact was read")
	}
	age := max(now.Sub(at), time.Duration(r.AgeSeconds)*time.Second)
	switch {
	case age > accessMaxAge:
		return notJudged(fmt.Sprintf("the fact was read %s ago, longer than %s", age.Truncate(time.Second), accessMaxAge))
	case at.After(now.Add(accessClockSlack)):
		return notJudged("the fact is dated in the future: " + readAt)
	case at.Before(since):
		return notJudged(fmt.Sprintf("the fact was read at %s, before the cutover ended at %s", readAt, since.UTC().Format(time.RFC3339)))
	}
	return nil
}

// released judges one fact of the end state: out passes, in fails, and
// everything else is not judged.
func (r *accessReport) released(f accessFact, now, since time.Time, ev Evidence) error {
	ev["state"], ev["why"] = f.State, f.Why
	if err := r.fresh(f.ReadAt, now, since, ev); err != nil {
		return err
	}
	switch f.State {
	case accessOut:
		return nil
	case accessIn:
		return fmt.Errorf("the installation says that its parent is not out: %s", nonEmpty(f.Why, "no reason given"))
	}
	return notJudged(fmt.Sprintf("the installation says %q: %s", f.State, nonEmpty(f.Why, "no reason given")))
}

// partTwoAccess is the report as part two judges it.
type partTwoAccess struct {
	*accessReport
	now   time.Time // when it was received
	ended time.Time // the end of the cutover: older facts are of another state
	since string    // the end of the parent release
}

func (a *partTwoAccess) account(id string, ev Evidence) error {
	r, err := a.region(id)
	if err != nil {
		return err
	}
	return a.released(r.Account, a.now, a.ended, ev)
}

// handoverAccount judges the first login of the account that a further region
// made for the first region, and that the parent was given too.
func (a *partTwoAccess) handoverAccount(id string, ev Evidence) error {
	r, err := a.region(id)
	if err != nil {
		return err
	}
	if r.HandoverAccount == nil {
		return notJudged("the report says nothing about the hand-over account of region " + id)
	}
	return a.released(*r.HandoverAccount, a.now, a.ended, ev)
}

// addresses judges the settings of the units as they were committed; the cloud's
// firewall itself is not in the report.
func (a *partTwoAccess) addresses(id string, ev Evidence) error {
	r, err := a.region(id)
	if err != nil {
		return err
	}
	if r.Addresses == nil {
		return notJudged("the report says nothing about the units of the first boot in region " + id)
	}
	ev["units"] = r.Addresses.Units
	if err := a.released(r.Addresses.accessFact, a.now, a.ended, ev); err != nil {
		return err
	}
	for unit, n := range r.Addresses.Units {
		if n != 0 {
			return fmt.Errorf("the report says out and counts %d address(es) at the unit %s", n, unit)
		}
	}
	return nil
}

func (a *partTwoAccess) pullSecrets(id string, ev Evidence) error {
	r, err := a.region(id)
	if err != nil {
		return err
	}
	ev["count"], ev["names"] = r.PullSecrets.Count, r.PullSecrets.Names
	if err := a.released(r.PullSecrets.accessFact, a.now, a.ended, ev); err != nil {
		return err
	}
	if r.PullSecrets.Count != 0 || len(r.PullSecrets.Names) > 0 {
		return fmt.Errorf("the report says out and counts %d pull Secret(s) %v", r.PullSecrets.Count, r.PullSecrets.Names)
	}
	return nil
}

// requests asks for more than the word out, which the installation also gives
// when it refused what the parent sent: no request at all since the release.
// A call on the cutover's record fails, let in or refused, whatever else is said.
// Then it judges two things together: the proof, which was written when the log
// still went back to the release, and the log that is there now, which has to
// hold parentSilentWindow or more: one that has just begun shows nothing of now.
// Without the proof nothing shows the time right after the release. Where the
// present log begins after the proof's end, the time between the two is named in
// the evidence. A region that runs no API of its own has neither: it passes when
// the calls to another region's API could be judged. Part one held that word
// against the cluster.
func (a *partTwoAccess) requests(id string, ev Evidence) error {
	r, err := a.region(id)
	if err != nil {
		return err
	}
	q := r.Requests
	ev["since"], ev["covered_from"], ev["covered_to"] = q.Since, q.CoveredFrom, q.CoveredTo
	ev["count"], ev["accepted"], ev["last"] = q.Count, q.Accepted, q.Last
	if c := q.Called; c != nil {
		ev["called_count"], ev["called_accepted"], ev["called_last"] = c.Count, c.Accepted, c.Last
		return fmt.Errorf("the cutover's record holds %d request(s) that the parent sent after its release, %d of them let in, the last at %s", c.Count, c.Accepted, c.Last)
	}
	if q.State == accessNoAPI && q.Count == 0 && q.Accepted == 0 {
		ev["state"], ev["why"], ev["api"] = q.State, q.Why, noOwnAPI
		if err := a.fresh(q.ReadAt, a.now, a.ended, ev); err != nil {
			return err
		}
		return a.judgedElsewhere(id)
	}
	if err := a.released(q.accessFact, a.now, a.ended, ev); err != nil {
		return err
	}
	if q.Count > 0 || q.Accepted > 0 {
		return fmt.Errorf("the parent sent %d request(s) after its release, the last at %s", q.Count, q.Last)
	}
	since, serr := time.Parse(time.RFC3339, q.Since)
	want, werr := time.Parse(time.RFC3339, a.since)
	if !q.Released || serr != nil || werr != nil || !since.Equal(want) {
		return notJudged(fmt.Sprintf("the report counts from %q, not from the end of the parent release at %q", q.Since, a.since))
	}
	if q.Proof == nil {
		return notJudged("no proof of the silence is on record: nothing shows that the log went back to the release")
	}
	ev["proven_since"], ev["proven_until"] = q.Proof.Since, q.Proof.Until
	first, err1 := time.Parse(time.RFC3339, q.Proof.Since)
	until, err2 := time.Parse(time.RFC3339, q.Proof.Until)
	if err1 != nil || err2 != nil || q.Proof.Count == nil || !first.Equal(want) || until.Sub(first) < parentSilentWindow || until.After(a.now.Add(accessClockSlack)) {
		return notJudged(fmt.Sprintf("the proof on record goes from %q to %q; asked for are %s from the parent release at %q on", q.Proof.Since, q.Proof.Until, parentSilentWindow, a.since))
	}
	ev["proven_count"] = *q.Proof.Count
	if *q.Proof.Count != 0 {
		return fmt.Errorf("the parent sent %d request(s) between its release and %s", *q.Proof.Count, q.Proof.Until)
	}
	from, err1 := time.Parse(time.RFC3339, q.CoveredFrom)
	to, err2 := time.Parse(time.RFC3339, q.CoveredTo)
	if err1 != nil || err2 != nil {
		return notJudged(fmt.Sprintf("the report does not say what the present log holds: from %q to %q", q.CoveredFrom, q.CoveredTo))
	}
	if covered := to.Sub(from); covered < parentSilentWindow {
		return notJudged(fmt.Sprintf("the present log holds %s, from %s to %s; asked for are %s", covered, q.CoveredFrom, q.CoveredTo, parentSilentWindow))
	}
	if from.After(until) {
		ev["not_known_between"] = q.Proof.Until + " and " + q.CoveredFrom
	}
	return nil
}

// judgedElsewhere asks for a region beside id that runs an API whose calls can be
// judged, whatever the judgement is: its own step says that.
func (a *partTwoAccess) judgedElsewhere(id string) error {
	for _, r := range a.Regions {
		if r.Region == id || r.Requests.State == accessNoAPI {
			continue
		}
		var why notJudged
		if !errors.As(a.requests(r.Region, Evidence{}), &why) {
			return nil
		}
	}
	return notJudged("this region runs no API of its own, and the calls to no other region's API could be judged")
}

// holdLength is the length the installation sets for the deny-egress hold, in
// the form of HANDOVER_HOLD_SECONDS.
func (a *partTwoAccess) holdLength(ev Evidence) (string, error) {
	h := a.EgressHold
	ev["set_seconds"] = h.Seconds
	if h.NotRead != "" {
		return "", notJudged("the installation could not read the length it is set to: " + h.NotRead)
	}
	if err := a.fresh(h.ReadAt, a.now, a.ended, ev); err != nil {
		return "", err
	}
	if h.Seconds == 0 {
		return "", nil // it sets none: the built-in length holds
	}
	return strconv.Itoa(h.Seconds), nil
}

// everyRegion asks that the report speaks of the regions of part one and of no
// other, and that it left none out.
func (a *partTwoAccess) everyRegion(want []string, ev Evidence) error {
	names := []string{}
	for _, r := range a.Regions {
		names = append(names, r.Region)
	}
	slices.Sort(names)
	want = slices.Sorted(slices.Values(want))
	ev["regions"], ev["not_read"] = names, a.NotRead
	if len(a.NotRead) > 0 || !slices.Equal(names, want) {
		return notJudged(fmt.Sprintf("the report speaks of the regions %v, part one judged %v; not read: %s", names, want, nonEmpty(strings.Join(a.NotRead, "; "), "nothing named")))
	}
	return nil
}

// open is the first reason why a clause cannot be judged yet, nil when every
// one can.
func (a *partTwoAccess) open(regions []string) error {
	errs := []error{a.everyRegion(regions, Evidence{}), a.addresses(regions[0], Evidence{})}
	_, err := a.holdLength(Evidence{})
	errs = append(errs, err)
	for i, id := range regions {
		errs = append(errs, a.account(id, Evidence{}), a.pullSecrets(id, Evidence{}), a.requests(id, Evidence{}))
		if i > 0 {
			errs = append(errs, a.handoverAccount(id, Evidence{}))
		}
	}
	for _, err := range errs {
		var why notJudged
		if errors.As(err, &why) {
			return why
		}
	}
	return nil
}

// readAccess reads the report as the owner until every clause can be judged,
// at most accessWait. What it read last is then judged as it is.
func (p *partTwo) readAccess(ctx context.Context) {
	p.access, p.accessWhy = nil, notJudged("the installation's report about its parent's access was not read")
	ended, err := time.Parse(time.RFC3339, p.status.Raw["cutoverFinishedAt"])
	if err != nil {
		p.accessWhy = notJudged("the status record does not say when the cutover ended (cutoverFinishedAt)")
		return
	}
	_ = p.until(ctx, accessWait, accessEvery, func() (bool, string) {
		view, code, err := p.readStatus(ctx)
		if err == nil && code != http.StatusOK {
			err = fmt.Errorf("HTTP %d", code)
		}
		if err != nil {
			return false, err.Error() // the last report stays, and gets older
		}
		rep, err := decodeAccess(view.ParentAccess)
		if err != nil {
			p.access, p.accessWhy = nil, err
			return false, err.Error()
		}
		p.access, p.accessWhy = &partTwoAccess{accessReport: rep, now: p.now(), ended: ended, since: view.Raw[parentReleaseStep+"finishedAt"]}, nil
		if err := p.access.open(p.one.Regions); err != nil {
			return false, err.Error()
		}
		return true, ""
	})
	if p.access != nil {
		p.access.now = p.now()
	}
}

// judgeAccess records one clause that rests on the report.
func (p *partTwo) judgeAccess(check, name string, fn func(a *partTwoAccess, ev Evidence) error) {
	p.judge(check, name, func(ev Evidence) error {
		if p.access == nil {
			return p.accessWhy
		}
		return fn(p.access, ev)
	})
}

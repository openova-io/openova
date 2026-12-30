package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// What part two judges on the end of the cutover: the status record as the
// installation's API gives it to its owner, the parent's custody report, and
// the parent's old logins. A mark is judged by its own name in the record; a
// mark that is not there fails.

// The record's keys of the pause an owner may ask for before the parent
// release, and of the session key the installation renews at it.
const (
	holdStartedKey   = "releaseHold.startedAt"
	holdUntilKey     = "releaseHold.until"
	holdRequestedKey = "releaseHold.requestedHours"
	holdHoursLimit   = 24

	sessionKeyInUse    = "sessionKey.id"
	sessionKeyReplaced = "sessionKey.replaced"

	parentReleaseStep = "step.parent-release."
)

// requestedPause is the pause the record names, 0 without one.
func requestedPause(raw map[string]string, ev Evidence) (time.Duration, error) {
	hours, named := raw[holdRequestedKey]
	if !named {
		if raw[holdStartedKey] != "" || raw[holdUntilKey] != "" {
			return 0, fmt.Errorf("the record holds a pause without %s", holdRequestedKey)
		}
		ev[holdRequestedKey] = "none"
		return 0, nil
	}
	ev[holdRequestedKey], ev[holdStartedKey], ev[holdUntilKey] = hours, raw[holdStartedKey], raw[holdUntilKey]
	n, err := strconv.Atoi(hours)
	if err != nil || n < 0 || n > holdHoursLimit {
		return 0, fmt.Errorf("%s is %q, not a number of hours from 0 to %d", holdRequestedKey, hours, holdHoursLimit)
	}
	if n == 0 {
		return 0, nil
	}
	started, err1 := time.Parse(time.RFC3339, raw[holdStartedKey])
	until, err2 := time.Parse(time.RFC3339, raw[holdUntilKey])
	if err1 != nil || err2 != nil || until.Before(started) {
		return 0, fmt.Errorf("the pause ran from %q to %q, which is no span of time", raw[holdStartedKey], raw[holdUntilKey])
	}
	pause := until.Sub(started)
	if pause > time.Duration(n)*time.Hour {
		return 0, fmt.Errorf("the pause lasted %s, longer than the %d hours asked for", pause, n)
	}
	return pause, nil
}

// handover is SOV-G02 as the owner sees it.
func (p *partTwo) handover(ctx context.Context, cc *CheckContext) error {
	raw := p.status.Raw
	record := zeroTouchHandoverStatus{data: raw, where: cutoverStatusURL}
	var created time.Time
	var pause time.Duration
	var cerr, perr error
	p.judge(zeroTouchHandoverID, "the time of the create call is known", func(ev Evidence) error {
		created, cerr = zeroTouchHandoverCreated(ctx, cc, ev)
		return cerr
	})
	p.judge(zeroTouchHandoverID, "the pause before the parent release is the one the create request asked for, or shorter", func(ev Evidence) error {
		pause, perr = requestedPause(raw, ev)
		return perr
	})
	p.judge(zeroTouchHandoverID, "the hand-over ended complete, within "+zeroTouchHandoverLimit.String()+" of the create call plus the pause", func(ev Evidence) error {
		if err := errors.Join(cerr, perr); err != nil {
			return err
		}
		ev["source"], ev["phase"], ev["cutoverComplete"], ev["state"] = cutoverStatusURL, raw["phase"], raw["cutoverComplete"], p.status.State
		ev["pause"] = pause.String()
		if raw["phase"] != zeroTouchHandoverIndependent || raw["cutoverComplete"] != "true" || !p.status.CutoverComplete || p.status.State != "sovereign" {
			return fmt.Errorf("the status says phase %q, cutoverComplete %q (%t), state %q", raw["phase"], raw["cutoverComplete"], p.status.CutoverComplete, p.status.State)
		}
		return zeroTouchHandoverEnded(raw, created, created.Add(zeroTouchHandoverLimit+pause), ev)
	})
	p.judge(zeroTouchHandoverID, "each of the six steps recorded success", func(ev Evidence) error {
		ev["source"] = cutoverStatusURL
		return record.steps(ev)
	})
	for _, region := range p.one.Regions {
		p.judge(zeroTouchHandoverID, "the last step recorded success for region "+region, func(ev Evidence) error {
			return record.region(false, region, ev)
		})
	}
	p.judge(zeroTouchHandoverID, "part one ended before the parent release began", func(ev Evidence) error {
		key := parentReleaseStep + "startedAt"
		ev["part_one_finished"], ev[key] = p.one.FinishedAt.UTC().Format(time.RFC3339), raw[key]
		began, err := time.Parse(time.RFC3339, raw[key])
		if err != nil {
			return fmt.Errorf("%s is %q, not a time", key, raw[key])
		}
		if !p.one.FinishedAt.Before(began) {
			return errors.New("the parent release began while part one still ran: part one judged a state that was changing")
		}
		return nil
	})
	p.judge(zeroTouchHandoverID, "nobody repeated a step by hand", func(ev Evidence) error {
		return zeroTouchRetryCalls(ctx, cc, ev)
	})
	return nil
}

// partTwoCustody is the parent's custody report with every field that must be
// empty after the release.
type partTwoCustody struct {
	ParentCustody
	ReleasedAt  string   `json:"releasedAt"`
	Found       []string `json:"found"`
	NotKnown    []string `json:"notKnown"`
	NothingHeld bool     `json:"nothingHeld"`
	Failed      []string `json:"failed"`
	Error       string   `json:"error"`
	source      string
}

func decodeCustody(raw []byte, source string) (*partTwoCustody, error) {
	c := partTwoCustody{source: source}
	var all struct {
		Holds map[string]any `json:"holds"`
	}
	if json.Unmarshal(raw, &c) != nil || json.Unmarshal(raw, &all) != nil || c.DeploymentID == "" {
		return nil, errors.New("the answer is not a custody report")
	}
	c.AllHolds = all.Holds
	return &c, nil
}

// readCustody reads the parent's custody report as the owner, at the parent's
// console, with a sign-in of its own; or from the file of --parent-custody. It
// is the parent's word: the installation's own API never gives it.
func (p *partTwo) readCustody(ctx context.Context) {
	p.custody, p.custodyWhy = func() (*partTwoCustody, error) {
		cfg := p.r.cfg
		if cfg.ParentConsole == "" {
			if cfg.ParentCustody == "" {
				return nil, notJudged("the run was given neither the parent's console (--parent-console) nor its custody report (--parent-custody)")
			}
			raw, err := os.ReadFile(cfg.ParentCustody) // #nosec G304 -- the path is a flag of the run
			if err != nil {
				return nil, notJudged("the file of --parent-custody cannot be read")
			}
			return decodeCustody(raw, "--parent-custody")
		}
		session, err := p.mail.signIn(ctx, p.client(cfg.ParentConsole, ""), p.sleep, Evidence{})
		if errors.Is(err, errCodeHandedOut) {
			return nil, fmt.Errorf("at the parent's console: %w", err)
		}
		if err != nil {
			return nil, notJudged("the owner could not sign in at the parent's console: " + err.Error())
		}
		p.secrets.add(session)
		path := "/api/v1/deployments/" + url.PathEscape(p.r.dep) + "/custody"
		parent := p.client(cfg.ParentConsole, session)
		var body []byte
		if err := p.again(ctx, func() error {
			res, err := parent.Do(ctx, http.MethodGet, path, nil)
			if err != nil {
				return unread{withoutAddress(err)}
			}
			body = res.Body
			if err = fmt.Errorf("HTTP %d", res.Status); tryLater(res.Status) {
				return unread{err}
			}
			if res.Status != http.StatusOK {
				return err
			}
			return nil
		}); err != nil {
			return nil, notJudged(fmt.Sprintf("the parent's console gave no custody report (GET %s): %v", path, err))
		}
		return decodeCustody(body, "GET "+path+" at the parent's console")
	}()
}

// parentHoldsNothing is SOV-G05 as it is seen from outside.
func (p *partTwo) parentHoldsNothing(ctx context.Context, cc *CheckContext) error {
	const id = parentHoldsNothingID
	raw := p.status.Raw
	p.judge(id, "the parent's custody report names no hold", func(ev Evidence) error {
		if p.custodyWhy != nil {
			return p.custodyWhy
		}
		ev["source"] = p.custody.source
		return parentHoldsNothingReport(cc, ev)
	})
	p.judge(id, "the custody report is whole and was made after the parent release", func(ev Evidence) error {
		if p.custodyWhy != nil {
			return p.custodyWhy
		}
		return judgeCustodyWhole(p.custody, raw[parentReleaseStep+"startedAt"], ev)
	})
	p.judge(id, "the status record names every part of the parent release done, for every cloud", func(ev Evidence) error {
		return judgeReleaseMarks(raw, ev)
	})
	p.judge(id, "the installation names itself the holder of its custody", func(ev Evidence) error {
		ev["source"], ev["custodyHolder"] = cutoverStatusURL, raw["custodyHolder"]
		if raw["custodyHolder"] != "self" {
			return fmt.Errorf("custodyHolder is %q, not self", raw["custodyHolder"])
		}
		return nil
	})
	p.judge(id, "the console signs sessions with one key, the one made at the parent release", func(ev Evidence) error {
		return p.oneSessionKey(ctx, ev)
	})
	for _, region := range p.one.Regions {
		p.judge(id, "region "+region+" refuses the session it gave before the parent release", func(ev Evidence) error {
			return p.oldSession(ctx, region, ev)
		})
	}
	for _, region := range p.one.Regions {
		p.judge(id, "the API server of region "+region+" refuses the login the parent had", func(ev Evidence) error {
			outcome, why := tryOldLogin(ctx, p.r.cfg.OldLogins, region, p.one.Logins[region], p.sleep, ev)
			ev["outcome"] = string(outcome)
			switch outcome {
			case loginRefused:
				return nil
			case loginAccepted:
				return errors.New(why)
			}
			return notJudged(why)
		})
	}
	for _, region := range p.one.Regions {
		if p.clusters[p.r.dep+"-"+region] != region {
			continue // the first region: the others reach it, it reaches them
		}
		p.judge(id, "the API server of region "+region+" refuses the login the parent had for the first region", func(ev Evidence) error {
			return p.peerLogin(ctx, region, ev)
		})
	}
	p.judgeAccess(id, "the installation's report about its parent's access speaks of every region", func(a *partTwoAccess, ev Evidence) error {
		return a.everyRegion(p.one.Regions, ev)
	})
	p.judgeAccess(id, "no unit of the first boot is still set to let the parent's address in", func(a *partTwoAccess, ev Evidence) error {
		return a.addresses(p.one.Regions[0], ev)
	})
	for _, region := range p.one.Regions {
		p.judgeAccess(id, "region "+region+" no longer holds the account the parent signed in with", func(a *partTwoAccess, ev Evidence) error {
			return a.account(region, ev)
		})
	}
	for _, region := range p.one.Regions[1:] {
		p.judgeAccess(id, "region "+region+" no longer holds the first login of its hand-over account, which the parent had too", func(a *partTwoAccess, ev Evidence) error {
			return a.handoverAccount(region, ev)
		})
	}
	return nil
}

// peerLogin tries the second login the parent had to a further region: the one
// that region gave out at its first boot for the first region to reach it with
// (kube-system/handover-peer). That login is not given to the gate, so the
// clause ends as not judged. Where a caller does give it, part one records its
// digest only after the region took it: the refusal of a login that never worked
// proves nothing.
func (p *partTwo) peerLogin(ctx context.Context, region string, ev Evidence) error {
	digest := p.one.PeerLogins[region]
	if digest == "" {
		return notJudged("the login the parent had for the first region is not given to this gate, so whether it still works is not known")
	}
	outcome, why := tryOldLogin(ctx, p.r.cfg.OldLogins, region, digest, p.sleep, ev)
	ev["outcome"] = string(outcome)
	switch outcome {
	case loginRefused:
		return nil
	case loginAccepted:
		return errors.New(why)
	}
	return notJudged(why)
}

func judgeCustodyWhole(c *partTwoCustody, releaseBegan string, ev Evidence) error {
	ev["nothing_held"], ev["found"], ev["not_known"], ev["failed"] = c.NothingHeld, c.Found, c.NotKnown, c.Failed
	ev["generated_at"], ev["released_at"] = c.GeneratedAt, c.ReleasedAt
	began, err := time.Parse(time.RFC3339, releaseBegan)
	if err != nil {
		return fmt.Errorf("%sstartedAt of the status record is %q, not a time", parentReleaseStep, releaseBegan)
	}
	made, err := time.Parse(time.RFC3339, c.GeneratedAt)
	switch {
	case err != nil:
		return fmt.Errorf("the custody report was made at %q, which is no time", c.GeneratedAt)
	case made.Before(began):
		return fmt.Errorf("the custody report of %s is older than the parent release of %s", c.GeneratedAt, releaseBegan)
	case !c.NothingHeld || len(c.Found) > 0:
		return fmt.Errorf("the parent says that it still holds something: %s", strings.Join(c.Found, ", "))
	case len(c.NotKnown) > 0:
		return fmt.Errorf("the parent could not look at %s", strings.Join(c.NotKnown, ", "))
	case len(c.Failed) > 0 || c.Error != "":
		return fmt.Errorf("the release at the parent did not end clean: %s %s", strings.Join(c.Failed, ", "), trunc(c.Error, 200))
	}
	return nil
}

// judgeReleaseMarks judges release.<step> for every step of the parent release,
// and release.clouds against the clouds the ownership pivot recorded.
func judgeReleaseMarks(raw map[string]string, ev Evidence) error {
	ev["source"] = cutoverStatusURL
	var open []string
	for _, s := range parentReleaseSteps {
		ev["release."+s] = raw["release."+s]
		if raw["release."+s] != "done" {
			open = append(open, "release."+s)
		}
	}
	if len(open) > 0 {
		return fmt.Errorf("not done: %s", strings.Join(open, ", "))
	}
	clouds, err := recordedClouds(raw[cloudGroupsKey])
	if err != nil {
		return err
	}
	ev[releasedCloudsKey] = raw[releasedCloudsKey]
	for _, g := range clouds {
		if !slices.Contains(strings.Split(raw[releasedCloudsKey], ","), g.Group+"="+g.Provider) {
			return fmt.Errorf("the parent release does not name %s (%s is %q)", g, releasedCloudsKey, raw[releasedCloudsKey])
		}
	}
	return nil
}

func (p *partTwo) oneSessionKey(ctx context.Context, ev Evidence) error {
	want := p.status.Raw[sessionKeyInUse]
	ev[sessionKeyInUse], ev[sessionKeyReplaced] = want, p.status.Raw[sessionKeyReplaced]
	if want == "" {
		return notJudged("the status record names no " + sessionKeyInUse)
	}
	if want == p.status.Raw[sessionKeyReplaced] {
		return errors.New("the key in use is the one that was to be replaced")
	}
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
		} `json:"keys"`
	}
	if _, err := p.get(ctx, "/api/v1/auth/signers.jwks", &set); err != nil {
		return err
	}
	kids := []string{}
	for _, k := range set.Keys {
		kids = append(kids, k.Kid)
	}
	ev["kids"], ev["kid_of_the_session"] = kids, jwtHeaderKid(p.r.api.Session)
	if len(kids) != 1 || kids[0] != want {
		return fmt.Errorf("GET /api/v1/auth/signers.jwks serves %v, not only %q", kids, want)
	}
	if ev["kid_of_the_session"] != want {
		return fmt.Errorf("the session of this run is signed with %q, not %q", ev["kid_of_the_session"], want)
	}
	return nil
}

// oldSession tries the session of the first sign-in at each address of region.
// The session of now is tried beside it: a region that refuses both refuses
// nothing in particular.
func (p *partTwo) oldSession(ctx context.Context, region string, ev Evidence) error {
	replaced := p.status.Raw[sessionKeyReplaced]
	if replaced == "" {
		return notJudged("the status record names no " + sessionKeyReplaced)
	}
	if jwtHeaderKid(p.before) != replaced {
		return notJudged("the run holds no session of the time before: part two signed in after the key was replaced")
	}
	ips := p.r.regionIPs[region]
	if len(ips) == 0 {
		return notJudged("part one recorded no public address of the region")
	}
	for _, ip := range ips {
		fresh, err := p.sessionInRegion(ctx, ip, p.r.api.Session)
		if err != nil || fresh != http.StatusOK {
			return notJudged(fmt.Sprintf("the region does not know the session of now either (HTTP %d)", fresh))
		}
		old, err := p.sessionInRegion(ctx, ip, p.before)
		if err != nil {
			return notJudged(err.Error())
		}
		ev["http"], ev["http_session_of_now"] = old, fresh
		if old >= 200 && old < 300 {
			return fmt.Errorf("the region still takes the session given before the parent release: HTTP %d", old)
		}
		if old != http.StatusUnauthorized {
			return notJudged(fmt.Sprintf("HTTP %d says nothing about the session", old))
		}
	}
	return nil
}

// independence is SOV-G07 on the record the owner reads.
func (p *partTwo) independence(context.Context, *CheckContext) error {
	const id = independenceProofID
	raw := p.status.Raw
	run := raw[independenceRunRecord]
	p.judge(id, "every record is of the last attempt, and that attempt succeeded", func(ev Evidence) error {
		ev["source"] = cutoverStatusURL
		return judgeIndependenceAttempt(raw, ev)
	})
	p.judge(id, "the deny-egress hold covered every region, read back, for "+strconv.Itoa(independenceHoldFloor)+" seconds or more", func(ev Evidence) error {
		ev["source"] = cutoverStatusURL
		var errs []error
		names := independenceRegions(raw)
		for _, r := range p.one.Regions {
			if !slices.Contains(names, r) {
				errs = append(errs, fmt.Errorf("the hold records no region %s", r))
			}
		}
		return errors.Join(append(errs, judgeIndependenceHold(raw, run, "", len(p.one.Regions), ev))...)
	})
	for _, key := range append([]string{independenceRecord + "freshPull"}, independenceProbes...) {
		p.judge(id, "the probe "+key+" passed inside the hold", func(ev Evidence) error {
			ev["source"], ev["run"] = cutoverStatusURL, run
			return independenceValue(raw, run, key, ev)
		})
	}
	p.judgeAccess(id, "the hold lasted what this installation is set to, when that is more", func(a *partTwoAccess, ev Evidence) error {
		length, err := a.holdLength(ev)
		if err != nil {
			return err
		}
		return judgeIndependenceHold(raw, run, length, len(p.one.Regions), ev)
	})
	for _, region := range p.one.Regions {
		p.judgeAccess(id, "no pull Secret of region "+region+" holds a login of the origin registry", func(a *partTwoAccess, ev Evidence) error {
			return a.pullSecrets(region, ev)
		})
	}
	return nil
}

// parentSilent is SOV-G08: the parent speaks for its loops, the installation
// for what reached its API.
func (p *partTwo) parentSilent(_ context.Context, cc *CheckContext) error {
	p.judge(parentSilentID, "the parent runs no standing loop for the Sovereign", func(ev Evidence) error {
		if p.custodyWhy != nil {
			return p.custodyWhy
		}
		ev["source"] = p.custody.source
		_, err := parentSilentCustody(cc, ev)
		return err
	})
	for _, region := range p.one.Regions {
		p.judgeAccess(parentSilentID, "no request of the parent reached the API of region "+region+" after the parent release", func(a *partTwoAccess, ev Evidence) error {
			return a.requests(region, ev)
		})
	}
	return nil
}

package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
)

// Check FND-G14, the upgrade leg of the release train's second fire. The
// train installed the Sovereign from an earlier candidate, the previous
// release, and runs this check with the run's candidate. The check upgrades
// the Sovereign in place to the candidate through catalyst-api's release route
// (products/catalyst/bootstrap/api/internal/lifecycle/release.go), the way a
// sovereign-admin does it from the console, with the run's console session
// (the Sovereign's owner):
//  1. GET /api/v1/sovereign/release answers 200 and every region of the
//     Sovereign is applied at one release, an earlier candidate than the
//     run's: the previous release.
//  2. PUT of the release with the candidate, before a maintenance window is
//     open, answers 409 window-closed: a release moves only inside a window,
//     and nothing was committed.
//  3. POST /api/v1/sovereign/infrastructure/base/window opens a window of
//     three hours: 202.
//  4. PUT of the release with the candidate answers 202 with the commit that
//     pins it in every region: the release document and each region's
//     platform/root/source-catalog.yaml, one commit.
//  5. The same PUT again answers 202 with the same commit: an identical
//     request makes no second commit.
//  6. PUT of the release with the previous release, while the move runs,
//     answers 409 release-moving.
//  7. Every region converges: GET reports each region applied at the
//     candidate (its catalog and its kit Ready at the candidate's tag, the
//     release it runs the candidate's). catalyst-api itself rolls during the
//     move, so a read that gets no answer is read again until the wait ends.
//     A region that stays failed for five minutes fails the step, and only
//     then a step follows:
//     PUT of the release with the previous release and rollback true answers
//     202: the failed kit is rolled back to the recorded previous release.
//
// Last, whenever step 3 opened the window, also after a failure: DELETE of the
// window answers 202, asked again while the apply of the base Workspace runs
// (409 not-ready). The check records codes, tags, phases and commits; never a
// session or a credential.
const (
	upgradeID      = "FND-G14"
	upgradeRoute   = "/api/v1/sovereign/release"
	upgradeWindow  = "/api/v1/sovereign/infrastructure/base/window"
	upgradeApplied = "applied"
	upgradeFailed  = "failed"
	// upgradeNotReady is the window route's answer while the base Workspace applies.
	upgradeNotReady = "not-ready"
)

// upgradeCandidate is the form of a candidate id (release-train.yaml): the
// cut's UTC time and the commit's short hash. Two ids compare as text in the
// order of their cuts.
var upgradeCandidate = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{7}$`)

type upgradeCheck struct {
	wait   time.Duration // the longest wait for the regions to converge, and for the window to close
	poll   time.Duration // between two reads
	settle time.Duration // how long a region stays failed before the step fails
	window time.Duration // how long the window the check opens lasts
	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) error
}

func init() {
	RegisterCheck(upgradeCheck{wait: 90 * time.Minute, poll: 30 * time.Second, settle: 5 * time.Minute, window: 3 * time.Hour, now: time.Now, sleep: upgradeSleep})
}

// upgradeSleep waits d, or less when ctx ends.
func upgradeSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (upgradeCheck) ID() string { return upgradeID }

// upgradeFlux is a Flux object's readiness as the route reports it.
type upgradeFlux struct {
	Ready   string `json:"ready"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// upgradeRegion is a region's release as GET reports it.
type upgradeRegion struct {
	Region  string      `json:"region"`
	Tag     string      `json:"committedTag"`
	Catalog upgradeFlux `json:"catalog"`
	Kit     upgradeFlux `json:"kit"`
	Running string      `json:"running"`
	Phase   string      `json:"phase"`
	Error   string      `json:"error"`
}

// upgradeFailure is a region that stayed failed for the settle time.
type upgradeFailure struct {
	region  string
	since   time.Duration
	catalog upgradeFlux
	kit     upgradeFlux
}

func (f upgradeFailure) Error() string {
	return fmt.Sprintf("region %s has been failed for %s: catalog ready=%s %s %s, kit ready=%s %s %s", f.region, f.since,
		f.catalog.Ready, f.catalog.Reason, f.catalog.Message, f.kit.Ready, f.kit.Reason, f.kit.Message)
}

func (c upgradeCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if cc.API == nil || cc.API.Base == "" {
		return errors.New("the run has no console address")
	}
	candidate := cc.Candidate.ID
	if !upgradeCandidate.MatchString(candidate) {
		return fmt.Errorf("the run's candidate %q is not a candidate id", candidate)
	}
	n := 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, upgradeID, n, name, fn)
	}
	previous := ""
	if !step("GET "+upgradeRoute+" answers 200 and every region is applied at one earlier candidate, the previous release", func(ev Evidence) error {
		regions, err := c.read(ctx, cc.API)
		if err != nil {
			return err
		}
		previous, err = upgradeFrom(regions, candidate)
		ev["regions"], ev["previous"], ev["candidate"] = len(regions), previous, candidate
		return err
	}) {
		return nil
	}
	if !step("PUT "+upgradeRoute+" with the candidate before a window is open answers 409 window-closed", func(ev Evidence) error {
		return c.refused(ctx, cc.API, map[string]any{"version": candidate}, "window-closed", ev)
	}) {
		return nil
	}
	if !step("POST "+upgradeWindow+" opens a maintenance window: 202", func(ev Evidence) error {
		until := c.now().Add(c.window).UTC().Format(time.RFC3339)
		res, err := cc.API.Do(ctx, http.MethodPost, upgradeWindow, map[string]any{"until": until})
		if err != nil {
			return err
		}
		ev["status"], ev["until"] = res.Status, until
		if res.Status != http.StatusAccepted {
			return fmt.Errorf("POST %s answered %d %q, want 202: %s", upgradeWindow, res.Status, aipG13Error(res.Body), api.Snippet(res.Body))
		}
		return nil
	}) {
		return nil
	}
	c.move(ctx, cc.API, step, candidate, previous)
	step("DELETE "+upgradeWindow+" closes the window: 202, asked again while the base Workspace applies", func(ev Evidence) error {
		return c.close(ctx, cc.API, ev)
	})
	return nil
}

// move runs the steps inside the window: the request, the same request again,
// the refusal of a request during the move, the convergence and, when a region
// stayed failed, the rollback.
func (c upgradeCheck) move(ctx context.Context, cl *api.Client, step func(string, func(Evidence) error) bool, candidate, previous string) {
	commit := ""
	if !step("PUT "+upgradeRoute+" with the candidate answers 202 with the commit that pins it in every region", func(ev Evidence) error {
		var err error
		commit, err = c.put(ctx, cl, map[string]any{"version": candidate}, ev)
		return err
	}) {
		return
	}
	step("the same PUT again answers 202 with the same commit", func(ev Evidence) error {
		again, err := c.put(ctx, cl, map[string]any{"version": candidate}, ev)
		if err != nil {
			return err
		}
		if again != commit {
			return fmt.Errorf("the same request answered the commit %s, want %s: an identical request made a second commit", again, commit)
		}
		return nil
	})
	step("PUT "+upgradeRoute+" with the previous release during the move answers 409 release-moving", func(ev Evidence) error {
		return c.refused(ctx, cl, map[string]any{"version": previous}, "release-moving", ev)
	})
	var failed upgradeFailure
	if step("every region converges: applied at the candidate", func(ev Evidence) error {
		err := c.converge(ctx, cl, candidate, ev)
		errors.As(err, &failed)
		return err
	}) || failed.region == "" {
		return
	}
	step("PUT "+upgradeRoute+" with the previous release and rollback true answers 202: the failed kit is rolled back", func(ev Evidence) error {
		_, err := c.put(ctx, cl, map[string]any{"version": previous, "rollback": true}, ev)
		return err
	})
}

// read is one GET of the route, decoded.
func (c upgradeCheck) read(ctx context.Context, cl *api.Client) ([]upgradeRegion, error) {
	res, err := cl.Do(ctx, http.MethodGet, upgradeRoute, nil)
	if err != nil {
		return nil, err
	}
	if res.Status != http.StatusOK {
		return nil, fmt.Errorf("GET %s answered %d %q, want 200: %s", upgradeRoute, res.Status, aipG13Error(res.Body), api.Snippet(res.Body))
	}
	return upgradeRegions(res.Body)
}

// put sends a request of the route and returns its commit; an error unless
// it answers 202 with a commit.
func (c upgradeCheck) put(ctx context.Context, cl *api.Client, body map[string]any, ev Evidence) (string, error) {
	res, err := cl.Do(ctx, http.MethodPut, upgradeRoute, body)
	if err != nil {
		return "", err
	}
	ev["status"] = res.Status
	if res.Status != http.StatusAccepted {
		return "", fmt.Errorf("PUT %s answered %d %q, want 202: %s", upgradeRoute, res.Status, aipG13Error(res.Body), api.Snippet(res.Body))
	}
	var out struct {
		Commit string   `json:"commit"`
		Paths  []string `json:"paths"`
	}
	if err := json.Unmarshal(res.Body, &out); err != nil {
		return "", fmt.Errorf("the answer of PUT %s is not JSON: %v", upgradeRoute, err)
	}
	ev["commit"], ev["paths"] = out.Commit, out.Paths
	if out.Commit == "" {
		return "", fmt.Errorf("PUT %s answered 202 with no commit: %s", upgradeRoute, api.Snippet(res.Body))
	}
	return out.Commit, nil
}

// refused sends a request of the route and returns an error unless it
// answers 409 with the error code want.
func (c upgradeCheck) refused(ctx context.Context, cl *api.Client, body map[string]any, want string, ev Evidence) error {
	res, err := cl.Do(ctx, http.MethodPut, upgradeRoute, body)
	if err != nil {
		return err
	}
	code := aipG13Error(res.Body)
	ev["status"], ev["error"] = res.Status, code
	if res.Status != http.StatusConflict || code != want {
		return fmt.Errorf("PUT %s with %v answered %d %q, want 409 %q: %s", upgradeRoute, body, res.Status, code, want, api.Snippet(res.Body))
	}
	return nil
}

// converge reads the route until every region is applied at the candidate,
// a region has been failed for the settle time (an upgradeFailure) or the
// wait ends. A read that fails is read again: catalyst-api itself rolls during
// the move.
func (c upgradeCheck) converge(ctx context.Context, cl *api.Client, candidate string, ev Evidence) error {
	deadline := c.now().Add(c.wait)
	failedSince := map[string]time.Time{}
	var last error
	for polls := 1; ; polls++ {
		ev["polls"] = polls
		regions, err := c.read(ctx, cl)
		if err == nil {
			var pending []string
			pending, err = upgradeAt(regions, candidate, c.now(), failedSince, c.settle)
			var failed upgradeFailure
			if errors.As(err, &failed) {
				return err
			}
			if err == nil && len(pending) == 0 {
				ev["regions"] = len(regions)
				return nil
			}
			if err == nil {
				err = errors.New(strings.Join(pending, "; "))
			}
		}
		last = err
		if !c.now().Before(deadline) {
			return fmt.Errorf("after %s the regions have not converged at %s: %v", c.wait, candidate, last)
		}
		if err := c.sleep(ctx, c.poll); err != nil {
			return err
		}
	}
}

// close deletes the window, asked again while the base Workspace applies.
func (c upgradeCheck) close(ctx context.Context, cl *api.Client, ev Evidence) error {
	deadline := c.now().Add(c.wait)
	for tries := 1; ; tries++ {
		ev["tries"] = tries
		res, err := cl.Do(ctx, http.MethodDelete, upgradeWindow, nil)
		if err != nil {
			return err
		}
		code := aipG13Error(res.Body)
		ev["status"], ev["error"] = res.Status, code
		switch {
		case res.Status == http.StatusAccepted:
			return nil
		case res.Status != http.StatusConflict || code != upgradeNotReady:
			return fmt.Errorf("DELETE %s answered %d %q, want 202: %s", upgradeWindow, res.Status, code, api.Snippet(res.Body))
		case !c.now().Before(deadline):
			return fmt.Errorf("after %s DELETE %s still answers 409 %s: %s", c.wait, upgradeWindow, upgradeNotReady, api.Snippet(res.Body))
		}
		if err := c.sleep(ctx, c.poll); err != nil {
			return err
		}
	}
}

// upgradeRegions decodes the regions of an answer of GET: a list of regions.
// The route reports an object {"error": ...} when it could not list them.
func upgradeRegions(body []byte) ([]upgradeRegion, error) {
	var doc struct {
		Regions json.RawMessage `json:"regions"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("the answer of GET %s is not JSON: %v", upgradeRoute, err)
	}
	if len(doc.Regions) == 0 || string(doc.Regions) == "null" {
		return nil, fmt.Errorf("the answer of GET %s has no regions", upgradeRoute)
	}
	var list []upgradeRegion
	if err := json.Unmarshal(doc.Regions, &list); err != nil {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(doc.Regions, &e) == nil && e.Error != "" {
			return nil, fmt.Errorf("GET %s could not list the regions: %s", upgradeRoute, e.Error)
		}
		return nil, fmt.Errorf("the regions of GET %s are not a list: %v", upgradeRoute, err)
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("GET %s lists no region", upgradeRoute)
	}
	return list, nil
}

// upgradeFrom returns the release every region is applied at, and an error
// unless they all are, at one candidate earlier than the run's.
func upgradeFrom(regions []upgradeRegion, candidate string) (string, error) {
	tags := map[string]bool{}
	for _, r := range regions {
		switch {
		case r.Error != "":
			return "", fmt.Errorf("region %s cannot be read: %s", r.Region, r.Error)
		case r.Phase != upgradeApplied:
			return "", fmt.Errorf("region %s is %s at %s, want %s", r.Region, r.Phase, r.Tag, upgradeApplied)
		}
		tags[r.Tag] = true
	}
	if len(tags) != 1 {
		all := make([]string, 0, len(tags))
		for t := range tags {
			all = append(all, t)
		}
		sort.Strings(all)
		return "", fmt.Errorf("the regions are applied at different releases: %s", strings.Join(all, ", "))
	}
	previous := regions[0].Tag
	switch {
	case !upgradeCandidate.MatchString(previous):
		return previous, fmt.Errorf("the regions are applied at %s, not a candidate: a release without a catalog cannot be upgraded to a candidate", previous)
	case previous == candidate:
		return previous, fmt.Errorf("the regions are applied at the candidate %s already: the train did not install the previous release", candidate)
	case previous > candidate:
		return previous, fmt.Errorf("the regions are applied at %s, later than the candidate %s", previous, candidate)
	}
	return previous, nil
}

// upgradeAt returns the regions not yet applied at the candidate. A region
// that reports failed is pending until it has been failed for settle; then
// upgradeAt returns an upgradeFailure. failedSince holds when each region was
// first seen failed, across reads.
func upgradeAt(regions []upgradeRegion, candidate string, now time.Time, failedSince map[string]time.Time, settle time.Duration) ([]string, error) {
	var pending []string
	for _, r := range regions {
		if r.Phase != upgradeFailed || r.Error != "" {
			delete(failedSince, r.Region)
		}
		switch {
		case r.Error != "":
			pending = append(pending, "region "+r.Region+" cannot be read: "+r.Error)
		case r.Phase == upgradeFailed:
			since, ok := failedSince[r.Region]
			if !ok {
				since, failedSince[r.Region] = now, now
			}
			if d := now.Sub(since); d >= settle {
				return nil, upgradeFailure{region: r.Region, since: d, catalog: r.Catalog, kit: r.Kit}
			}
			pending = append(pending, "region "+r.Region+" is failed at "+r.Tag)
		case r.Phase != upgradeApplied || r.Tag != candidate:
			pending = append(pending, "region "+r.Region+" is "+r.Phase+" at "+r.Tag)
		}
	}
	return pending, nil
}

package suite

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CTL-G01, Push apply: journey J6 (CTL-130). A commit reaches the
// writer cluster's source by push.
//
// The check commits through the owner-only route
// POST /api/v1/sovereigns/{id}/intent/probe, which changes the label
// catalyst.openova.io/probe of the placeholder intent-root of the fleet
// intent path and answers at once with the commit's SHA and the API's clock
// just before the commit call (committedAt) and once it returned
// (answeredAt). It then watches the GitRepository sovereign-region of the
// writer region (the first region of the run) with kubectl wait, a watch,
// until status.artifact.revision is <branch>@sha1:<SHA>, the branch read
// from the source's spec.ref.branch. One measurement is the seconds from the
// commit call to that revision, each part on one clock: (the runner's time
// at the match - its time at the answer) + (answeredAt - committedAt).
//
// Ten commits are measured one after another, and the check passes when
// their 95th percentile (nearest rank) is under 15 seconds. The 95th
// percentile of ten values is the largest, so the first measurement at or
// over the limit decides FAIL and the check stops there; so does a watch that
// ends without the revision. The sources poll every minute today, so ten
// commits under 15 seconds prove the push. The record holds every measured
// value and the percentile.
//
// The probe leaves the placeholder with the label of its last commit; it
// adds no object.
const pushApplyID = "CTL-G01"

const (
	pushApplyRuns    = 10               // commits measured
	pushApplyLimit   = 15 * time.Second // the 95th percentile must be under it
	pushApplyTimeout = 60 * time.Second // the most one watch waits
	// pushApplySource is the writer cluster's fleet source
	// (clusters/_template/sovereign-region/base/gitrepository.yaml).
	pushApplySourceNS, pushApplySource = "flux-system", "sovereign-region"
)

// pushApplySHA is a full commit SHA of Gitea (SHA-1).
var pushApplySHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// pushApplyCheck is check CTL-G01. Zero fields take the constants and the
// kubectl functions below; tests set them.
type pushApplyCheck struct {
	runs    int
	limit   time.Duration
	timeout time.Duration
	branch  func(ctx context.Context, r kube.Region) (string, error)
	wait    func(ctx context.Context, r kube.Region, revision string, timeout time.Duration) error
	now     func() time.Time
}

func init() { RegisterCheck(pushApplyCheck{}) }

func (pushApplyCheck) ID() string { return pushApplyID }

func (c pushApplyCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if cc.API == nil {
		return errors.New("the run has no console session")
	}
	if cc.Deploy == nil || cc.Deploy.ID == "" {
		return errors.New("the run did not learn the deployment under test")
	}
	if len(cc.Regions) == 0 {
		return errors.New("the run knows no region")
	}
	if c.runs == 0 {
		c.runs = pushApplyRuns
	}
	if c.limit == 0 {
		c.limit = pushApplyLimit
	}
	if c.timeout == 0 {
		c.timeout = pushApplyTimeout
	}
	if c.branch == nil {
		c.branch = pushApplyBranch
	}
	if c.wait == nil {
		c.wait = pushApplyWait
	}
	if c.now == nil {
		c.now = time.Now
	}
	rec.Step(pushApplyID+".1", fmt.Sprintf("%d commits through the probe route reach the writer cluster's source %s by push: the 95th percentile is under %v", c.runs, pushApplySource, c.limit), func(ev Evidence) error {
		return c.judge(ctx, cc.API, cc.Deploy.ID, cc.Regions[0], ev)
	})
	return nil
}

// judge measures up to c.runs commits and judges their 95th percentile.
func (c pushApplyCheck) judge(ctx context.Context, cl *api.Client, dep string, writer kube.Region, ev Evidence) error {
	branch, err := c.branch(ctx, writer)
	if err != nil {
		return fmt.Errorf("read the branch of GitRepository %s/%s: %w", pushApplySourceNS, pushApplySource, err)
	}
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return fmt.Errorf("GitRepository %s/%s names no branch", pushApplySourceNS, pushApplySource)
	}
	path := "/api/v1/sovereigns/" + url.PathEscape(dep) + "/intent/probe"
	ev["region"], ev["branch"], ev["path"], ev["limit_seconds"] = writer.ID, branch, path, c.limit.Seconds()
	// slowAllowed is how many measurements may reach the limit with the 95th
	// percentile still under it: zero for ten.
	slowAllowed, slow := c.runs-pushApplyRank(c.runs, 95), 0
	measured := []float64{}
	commits := []string{}
	for i := 0; i < c.runs; i++ {
		res, err := cl.Do(ctx, http.MethodPost, path, nil)
		received := c.now()
		if err != nil {
			return fmt.Errorf("commit %d: POST %s: %w", i+1, path, err)
		}
		if res.Status != http.StatusOK {
			return fmt.Errorf("commit %d: POST %s: HTTP %d %s; want 200", i+1, path, res.Status, api.Snippet(res.Body))
		}
		var a struct {
			Commit      string `json:"commit"`
			CommittedAt string `json:"committedAt"`
			AnsweredAt  string `json:"answeredAt"`
		}
		if err := res.JSON(&a); err != nil {
			return fmt.Errorf("commit %d: POST %s: %w", i+1, path, err)
		}
		if !pushApplySHA.MatchString(a.Commit) {
			return fmt.Errorf("commit %d: POST %s answered commit %q; want a 40-character SHA", i+1, path, a.Commit)
		}
		committed, err1 := time.Parse(time.RFC3339Nano, a.CommittedAt)
		answered, err2 := time.Parse(time.RFC3339Nano, a.AnsweredAt)
		if err1 != nil || err2 != nil || answered.Before(committed) {
			return fmt.Errorf("commit %d: POST %s answered committedAt %q and answeredAt %q; want two RFC 3339 times, the second not before the first", i+1, path, a.CommittedAt, a.AnsweredAt)
		}
		commits = append(commits, a.Commit)
		ev["commits"] = commits
		revision := branch + "@sha1:" + a.Commit
		if err := c.wait(ctx, writer, revision, c.timeout); err != nil {
			ev["measured_seconds"] = measured
			return fmt.Errorf("commit %d (%s): the source did not reach revision %s within %v: %w", i+1, a.Commit, revision, c.timeout, err)
		}
		d := c.now().Sub(received) + answered.Sub(committed)
		measured = append(measured, math.Round(d.Seconds()*1000)/1000)
		ev["measured_seconds"] = measured
		if d >= c.limit {
			slow++
		}
		if slow > slowAllowed {
			return fmt.Errorf("commit %d (%s) reached the source after %.3f s, not under %v: %d of %d commits at or over the limit already put their 95th percentile there, so the check stops", i+1, a.Commit, d.Seconds(), c.limit, slow, c.runs)
		}
	}
	p95 := pushApplyPercentile(measured, 95)
	ev["p95_seconds"] = p95
	if p95 >= c.limit.Seconds() {
		return fmt.Errorf("the 95th percentile of %d commits is %.3f s, not under %v", c.runs, p95, c.limit)
	}
	return nil
}

// pushApplyRank is the nearest rank of the p-th percentile of n values:
// ceil(p/100 * n), at least 1.
func pushApplyRank(n int, p float64) int {
	rank := int(math.Ceil(p / 100 * float64(n)))
	if rank < 1 {
		rank = 1
	}
	return rank
}

// pushApplyPercentile is the p-th percentile of values by nearest rank: the
// value at rank pushApplyRank of the sorted values.
func pushApplyPercentile(values []float64, p float64) float64 {
	s := append([]float64(nil), values...)
	sort.Float64s(s)
	return s[pushApplyRank(len(s), p)-1]
}

// pushApplyBranch reads spec.ref.branch of the writer cluster's source.
func pushApplyBranch(ctx context.Context, r kube.Region) (string, error) {
	out, err := r.Run(ctx, nil, "-n", pushApplySourceNS, "get", "gitrepository", pushApplySource, "-o", "jsonpath={.spec.ref.branch}")
	return string(out), err
}

// pushApplyWait watches the writer cluster's source with kubectl wait until
// status.artifact.revision is revision, or timeout passes.
func pushApplyWait(ctx context.Context, r kube.Region, revision string, timeout time.Duration) error {
	_, err := r.Run(ctx, nil, "-n", pushApplySourceNS, "wait", "gitrepository/"+pushApplySource,
		"--for=jsonpath={.status.artifact.revision}="+revision, "--timeout="+strconv.Itoa(int(timeout.Seconds()))+"s")
	return err
}

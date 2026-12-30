package suite

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G08, Parent silent: after the hand-over the parent runs nothing
// for the Sovereign and sends it nothing. Two steps:
//
//  1. The custody report of the parent (--parent-custody, the answer of
//     GET /api/v1/deployments/{id}/custody on the parent) is of this
//     deployment, was made after its hand-over, and counts the parent's
//     standing loops for it (holds.standingLoops, read from the parent's one
//     list of them) as 0. A report without the count fails: a count that was
//     not made is no zero.
//  2. In every region, the log of catalyst-api holds no call that carried the
//     parent's valid signature (signedParentCall) from the end of the
//     hand-over exports (parentSilentSettle after the hand-over) on, whatever
//     its answer was. What anybody else sends to the same public routes is
//     not the parent's and is not judged. The access lines of that log cover
//     at least parentSilentWindow there. A log that covers
//     less, or holds no access-log line at all, fails: silence that was not
//     observed is no silence.
//
// The check changes nothing.
const parentSilentID = "SOV-G08"

const (
	parentSilentNS        = "catalyst-system"
	parentSilentContainer = "catalyst-api"
	// parentSilentSettle is how long the one-shot exports of the hand-over
	// may still reach the Sovereign: the kubeconfig export waits up to 10
	// minutes for its file, then every export retries for up to 20 minutes
	// (handover_export_retry.go, deployment_handover_export.go).
	parentSilentSettle = 30 * time.Minute
	// parentSilentWindow is two periods of the 5-minute loops that the
	// hand-over ends: a loop that still ran would show in it.
	parentSilentWindow = 10 * time.Minute
)

// parentSilentAccess is an access-log line of catalyst-api (cmd/api/main.go,
// pathOnlyLogEntry.Write) as kubectl logs --timestamps prints it.
var parentSilentAccess = regexp.MustCompile(`^(\S+) .*\bINFO http method=\S+ path=\S+ .*\bstatus=\d+`)

// ParentCustody is what the check reads of the parent's custody report.
type ParentCustody struct {
	DeploymentID        string `json:"deploymentId"`
	HandoverCompletedAt string `json:"handoverCompletedAt"`
	GeneratedAt         string `json:"generatedAt"`
	Holds               struct {
		StandingLoops *int `json:"standingLoops"`
	} `json:"holds"`
	// State and CloudAccount are read by check SOV-G05: after the parent
	// release the state is released and the cloud account is the Sovereign's.
	State        string `json:"state"`
	CloudAccount string `json:"cloudAccount"`
	// AllHolds is every hold the report lists, as JSON values (SOV-G05).
	AllHolds map[string]any `json:"-"`
}

// parseParentCustody reads the file that --parent-custody names. It returns
// nil when the run did not name one.
func parseParentCustody(path string) (*ParentCustody, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- the path is the operator's flag
	if err != nil {
		return nil, fmt.Errorf("--parent-custody: %w", err)
	}
	var c ParentCustody
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("--parent-custody: %s is not a custody report: %w", path, err)
	}
	var all struct {
		Holds map[string]any `json:"holds"`
	}
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil, fmt.Errorf("--parent-custody: %s is not a custody report: %w", path, err)
	}
	c.AllHolds = all.Holds
	return &c, nil
}

type parentSilentCheck struct {
	kubectl kubectlFunc
	now     func() time.Time
}

func init() { RegisterCheck(parentSilentCheck{kubectl: kube.Region.Run, now: time.Now}) }

func (parentSilentCheck) ID() string { return parentSilentID }

func (c parentSilentCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	var handedOver time.Time
	rec.Step(parentSilentID+".1", "the parent runs no standing loop for the Sovereign", func(ev Evidence) error {
		var err error
		handedOver, err = parentSilentCustody(cc, ev)
		return err
	})
	for i, region := range cc.Regions {
		rec.Step(parentSilentID+"."+strconv.Itoa(i+2), "no request of the parent reached catalyst-api of region "+region.ID+" after the hand-over", func(ev Evidence) error {
			if handedOver.IsZero() {
				return errors.New("the time of the hand-over is not known (step " + parentSilentID + ".1)")
			}
			return c.silent(ctx, region, handedOver, ev)
		})
	}
	return nil
}

// parentSilentCustody judges the custody report and returns the time of the
// hand-over it names.
func parentSilentCustody(cc *CheckContext, ev Evidence) (time.Time, error) {
	if cc.Deploy == nil || cc.Deploy.ParentCustody == nil {
		return time.Time{}, errors.New("the run was not given the parent's custody report (--parent-custody)")
	}
	r := cc.Deploy.ParentCustody
	ev["deployment"], ev["handover_completed_at"], ev["generated_at"] = r.DeploymentID, r.HandoverCompletedAt, r.GeneratedAt
	if r.DeploymentID != cc.Deploy.ID {
		return time.Time{}, fmt.Errorf("the custody report is of deployment %q, not of %q", r.DeploymentID, cc.Deploy.ID)
	}
	handedOver, err := time.Parse(time.RFC3339, r.HandoverCompletedAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("the custody report names no time of the hand-over: %q", r.HandoverCompletedAt)
	}
	generated, err := time.Parse(time.RFC3339, r.GeneratedAt)
	if err != nil || generated.Before(handedOver) {
		return time.Time{}, fmt.Errorf("the custody report was not made after the hand-over at %s (generatedAt %q)", r.HandoverCompletedAt, r.GeneratedAt)
	}
	if r.Holds.StandingLoops == nil {
		return time.Time{}, errors.New("the custody report does not count the parent's standing loops (holds.standingLoops)")
	}
	ev["standing_loops"] = *r.Holds.StandingLoops
	if *r.Holds.StandingLoops != 0 {
		return time.Time{}, fmt.Errorf("the parent still runs %d standing loop(s) for the Sovereign after its hand-over", *r.Holds.StandingLoops)
	}
	return handedOver, nil
}

// silent reads the access log of catalyst-api in region from the end of the
// hand-over exports on and fails on a request of the parent, or when the log
// does not cover parentSilentWindow.
func (c parentSilentCheck) silent(ctx context.Context, region kube.Region, handedOver time.Time, ev Evidence) error {
	from := handedOver.Add(parentSilentSettle)
	ev["from"] = from.UTC().Format(time.RFC3339)
	if now := c.now(); now.Before(from.Add(parentSilentWindow)) {
		return fmt.Errorf("the hand-over was at %s: the parent's silence can be observed from %s on", handedOver.UTC().Format(time.RFC3339), from.Add(parentSilentWindow).UTC().Format(time.RFC3339))
	}
	seen, err := c.accessLog(ctx, region, from)
	if err != nil {
		return err
	}
	parent := []string{}
	for _, p := range seen.parent {
		parent = append(parent, p.line)
	}
	ev["access_lines"], ev["parent_requests"] = seen.lines, parent
	if seen.lines == 0 {
		return fmt.Errorf("the log of catalyst-api holds no access-log line since %s, so nothing was observed", from.UTC().Format(time.RFC3339))
	}
	ev["first"], ev["last"] = seen.first.UTC().Format(time.RFC3339), seen.last.UTC().Format(time.RFC3339)
	if len(parent) > 0 {
		return fmt.Errorf("%d request(s) of the parent reached the Sovereign after its hand-over, the first: %s", len(parent), parent[0])
	}
	if covered := seen.last.Sub(seen.first); covered < parentSilentWindow {
		return fmt.Errorf("the log of catalyst-api covers %s since %s, less than %s", covered.Truncate(time.Second), seen.first.UTC().Format(time.RFC3339), parentSilentWindow)
	}
	return nil
}

// parentRequest is a call that carried the parent's valid signature.
type parentRequest struct {
	at    time.Time
	letIn bool
	line  string // time, route, status and outcome
}

// signedParentCall reads the one line that catalyst-api writes for a call of
// the parent (internal/parentcall/line.go; that package cannot be imported
// from here). Both readers are held to the same lines, that package's
// testdata/signed-call-lines.json. Every other line is no call of the parent.
func signedParentCall(line []byte) (parentRequest, bool) {
	stamp, rest, _ := bytes.Cut(line, []byte(" "))
	if !bytes.HasPrefix(rest, []byte("{")) {
		return parentRequest{}, false
	}
	var l struct {
		Msg, Caller, Route, Outcome string
		Status                      int
	}
	if json.Unmarshal(rest, &l) != nil || l.Msg != "signed call of the parent" || l.Caller != "parent" {
		return parentRequest{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, string(stamp))
	return parentRequest{at: at, letIn: l.Outcome == "let-in", line: fmt.Sprintf("%s %s %d %s", stamp, l.Route, l.Status, l.Outcome)}, err == nil
}

// accessLogView is what the log of catalyst-api holds: how long its access
// lines cover, and the parent's calls.
type accessLogView struct {
	first, last time.Time
	lines       int
	parent      []parentRequest
}

// accessLog reads the log of catalyst-api in region from from on.
func (c parentSilentCheck) accessLog(ctx context.Context, region kube.Region, from time.Time) (accessLogView, error) {
	var v accessLogView
	out, err := c.kubectl(region, ctx, nil, "-n", parentSilentNS, "logs", "deploy/catalyst-api", "-c", parentSilentContainer,
		"--timestamps", "--since-time="+from.UTC().Format(time.RFC3339))
	if err != nil {
		return v, fmt.Errorf("the access log of catalyst-api cannot be read: %w", err)
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		if p, ok := signedParentCall(sc.Bytes()); ok && !p.at.Before(from) {
			v.parent = append(v.parent, p)
			continue
		}
		m := parentSilentAccess.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, m[1])
		if err != nil || at.Before(from) {
			continue
		}
		if v.first.IsZero() {
			v.first = at
		}
		v.last, v.lines = at, v.lines+1
	}
	if err := sc.Err(); err != nil {
		return v, fmt.Errorf("the access log of catalyst-api cannot be read: %w", err)
	}
	return v, nil
}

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
//     observed is no silence. A call that was refused because the parent's
//     key could not be read (unknownCall) fails too: whose it was is not
//     known. A region whose Deployment of catalyst-api is not there runs no
//     API that the parent could call, as the kit installs every region but
//     the first: it passes without a log, when another region has an API.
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
			return c.silent(ctx, cc.Regions, region, handedOver, ev)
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
// does not cover parentSilentWindow. regions are all of the run.
func (c parentSilentCheck) silent(ctx context.Context, regions []kube.Region, region kube.Region, handedOver time.Time, ev Evidence) error {
	from := handedOver.Add(parentSilentSettle)
	ev["from"] = from.UTC().Format(time.RFC3339)
	if now := c.now(); now.Before(from.Add(parentSilentWindow)) {
		return fmt.Errorf("the hand-over was at %s: the parent's silence can be observed from %s on", handedOver.UTC().Format(time.RFC3339), from.Add(parentSilentWindow).UTC().Format(time.RFC3339))
	}
	own, err := c.ownAPI(ctx, region)
	if err != nil {
		return err
	}
	if !own {
		ev["api"] = noOwnAPI
		for _, other := range regions {
			if other.ID == region.ID {
				continue
			}
			if there, err := c.ownAPI(ctx, other); err != nil || there {
				return err
			}
		}
		return errors.New("no region runs an API of its own, so nothing was observed")
	}
	seen, err := c.accessLog(ctx, region, from)
	if err != nil {
		return err
	}
	parent := []string{}
	for _, p := range seen.parent {
		parent = append(parent, p.line)
	}
	ev["access_lines"], ev["parent_requests"], ev["unknown_calls"] = seen.lines, parent, len(seen.unknown)
	if seen.lines == 0 {
		return fmt.Errorf("the log of catalyst-api holds no access-log line since %s, so nothing was observed", from.UTC().Format(time.RFC3339))
	}
	ev["first"], ev["last"] = seen.first.UTC().Format(time.RFC3339), seen.last.UTC().Format(time.RFC3339)
	if len(parent) > 0 {
		return fmt.Errorf("%d request(s) of the parent reached the Sovereign after its hand-over, the first: %s", len(parent), parent[0])
	}
	if n := len(seen.unknown); n > 0 {
		return fmt.Errorf("%d call(s) came while the parent's key could not be read, the first at %s: whose they were is not known", n, seen.unknown[0].UTC().Format(time.RFC3339))
	}
	if covered := seen.last.Sub(seen.first); covered < parentSilentWindow {
		return fmt.Errorf("the log of catalyst-api covers %s since %s, less than %s", covered.Truncate(time.Second), seen.first.UTC().Format(time.RFC3339), parentSilentWindow)
	}
	return nil
}

// noOwnAPI is what the evidence says of a region without catalyst-api.
const noOwnAPI = "this region runs no API of its own; another region's API answers its requests"

// ownAPI tells whether region has the Deployment of catalyst-api, running or not.
func (c parentSilentCheck) ownAPI(ctx context.Context, region kube.Region) (bool, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", parentSilentNS, "get", "deployment", "catalyst-api", "--ignore-not-found", "-o", "name")
	if err != nil {
		return false, fmt.Errorf("whether region %s runs an API of its own cannot be read: %w", region.ID, err)
	}
	return strings.TrimSpace(string(out)) != "", nil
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
	l, stamp, at, ok := apiLogLine(line)
	if !ok || l.Msg != "signed call of the parent" || l.Caller != "parent" {
		return parentRequest{}, false
	}
	return parentRequest{at: at, letIn: l.Outcome == "let-in", line: fmt.Sprintf("%s %s %d %s", stamp, l.Route, l.Status, l.Outcome)}, true
}

// unknownCall reads the line of a call that catalyst-api refused because the
// parent's key could not be read: it may have been the parent's or anybody's.
func unknownCall(line []byte) (time.Time, bool) {
	l, _, at, ok := apiLogLine(line)
	return at, ok && l.Msg == "hand-over call refused" && l.Error == "parent-key-unavailable"
}

type apiLogFields struct {
	Msg, Caller, Route, Outcome, Error string
	Status                             int
}

// apiLogLine takes the time and the JSON object of a line of the log apart.
func apiLogLine(line []byte) (l apiLogFields, stamp string, at time.Time, ok bool) {
	word, rest, _ := bytes.Cut(line, []byte(" "))
	if !bytes.HasPrefix(rest, []byte("{")) || json.Unmarshal(rest, &l) != nil {
		return apiLogFields{}, "", time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, string(word))
	return l, string(word), at, err == nil
}

// accessLogView is what the log of catalyst-api holds: how long its access
// lines cover, the parent's calls, and the times of the unknown ones.
type accessLogView struct {
	first, last time.Time
	lines       int
	parent      []parentRequest
	unknown     []time.Time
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
		if at, ok := unknownCall(sc.Bytes()); ok && !at.Before(from) {
			v.unknown = append(v.unknown, at)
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

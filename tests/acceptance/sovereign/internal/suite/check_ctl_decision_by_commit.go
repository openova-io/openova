package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CTL-G06, A database decision reaches the cluster by commit: journey
// J10 (CTL-190). The billing area carries a decision taken in its database to
// the platform through the internal route, which commits the decision to the
// Organization's file; the cluster is never patched. The check suspends and
// then resumes the Organization of step J1.1 as the billing area does, in the
// first region, the region the API runs in:
//
//  1. the Organization runs and is not suspended (an Organization someone
//     else suspended is not touched: the journey would release it);
//  2. POST /api/v1/internal/organizations/{slug}/suspend, with a token of 10
//     minutes of the ServiceAccount chargeback/chargeback (the caller the
//     internal routes admit by default; `kubectl create token`, not stored)
//     and a body with decisionId ctl-g06-<run>-suspend and a sequence,
//     answers 200 or 202 with a commit, and that commit of
//     openova/sovereign-regions, read from Git with the Git host and token of
//     catalyst-api, carries the trailer Decision-Id of the decision;
//  3. every Kustomization of the Organization (flux-system, label
//     openova.io/organization) shows spec.suspend true: the Organization is
//     parked;
//  4. POST .../resume with decisionId ctl-g06-<run>-resume and a higher
//     sequence answers 200 or 202 with a commit that carries its Decision-Id;
//  5. no Kustomization of the Organization shows spec.suspend true any more.
//
// When the journey suspended the Organization and did not resume it, the end
// resumes it through the same route, whatever the steps gave.
const decisionByCommitID = "CTL-G06"

const (
	decisionCallerNS = "chargeback" // the ServiceAccount the internal routes admit by default
	decisionCallerSA = "chargeback"
	decisionFluxNS   = "flux-system" // where the organization-controller renders the per-Org Kustomizations
)

// commitSHA is the form of a commit identifier the check puts into a command.
var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// decisionWaits are the longest wait for the Kustomizations to follow a
// decision, and the pause between two reads.
type decisionWaits struct{ park, every time.Duration }

type decisionByCommitCheck struct {
	kubectl kubectlFunc
	waits   decisionWaits
	now     func() time.Time
}

func init() {
	RegisterCheck(decisionByCommitCheck{kubectl: kube.Region.Run, waits: decisionWaits{park: 10 * time.Minute, every: 10 * time.Second}, now: time.Now})
}

func (decisionByCommitCheck) ID() string { return decisionByCommitID }

// decisionRun is one journey J10.
type decisionRun struct {
	c                  decisionByCommitCheck
	client             *http.Client
	base, run, slug    string
	region             kube.Region
	seq                int64 // the sequence of the last decision sent
	suspended, resumed bool  // the route accepted the suspend, the resume
}

func (c decisionByCommitCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	switch {
	case cc.API == nil || cc.API.Base == "":
		return errors.New("journey J10 calls the internal route of the console API, and the run has no console address")
	case len(cc.Regions) == 0:
		return errors.New("the run knows no region")
	}
	r := &decisionRun{c: c, client: cc.API.HTTP, base: cc.API.Base, region: cc.Regions[0], run: strings.ToLower(NewRunID(c.now()))}
	if r.client == nil {
		r.client = &http.Client{Timeout: 60 * time.Second}
	}
	for _, s := range cc.Prior {
		if s != nil && s.Journey == "J1" && s.ID == "J1.1" {
			req, _ := s.Evidence["request"].(map[string]any)
			r.slug, _ = req["org"].(string)
		}
	}
	if !intentName.MatchString(r.slug) {
		return fmt.Errorf("the Organization %q of the create of step J1.1 is not a name the check can use", r.slug)
	}
	defer r.cleanup(ctx, rec)
	_ = checkStep(rec, decisionByCommitID, 1, "the Organization "+r.slug+" of step J1.1 runs and is not suspended", r.notSuspended(ctx)) &&
		checkStep(rec, decisionByCommitID, 2, "the internal route suspends it with a commit that carries the trailer Decision-Id", r.decide(ctx, "suspend")) &&
		checkStep(rec, decisionByCommitID, 3, "every Kustomization of the Organization shows spec.suspend true", r.parked(ctx, true)) &&
		checkStep(rec, decisionByCommitID, 4, "the internal route resumes it with a commit that carries the trailer Decision-Id", r.decide(ctx, "resume")) &&
		checkStep(rec, decisionByCommitID, 5, "no Kustomization of the Organization shows spec.suspend true", r.parked(ctx, false))
	return nil
}

func (r *decisionRun) notSuspended(ctx context.Context) func(ev Evidence) error {
	return func(ev Evidence) error {
		out, err := r.c.kubectl(r.region, ctx, nil, "get", "organization", r.slug, "-o", "jsonpath={.spec.suspended}")
		if err != nil {
			return fmt.Errorf("read the Organization %s in region %s: %w", r.slug, r.region.ID, err)
		}
		ev["region"], ev["suspended"] = r.region.ID, strings.TrimSpace(string(out))
		if strings.TrimSpace(string(out)) == "true" {
			return fmt.Errorf("the Organization %s is suspended before the journey, and journey J10 would release it", r.slug)
		}
		return nil
	}
}

// decide sends one decision through the internal route, as the billing area
// does, and reads the trailer of its commit from Git.
func (r *decisionRun) decide(ctx context.Context, action string) func(ev Evidence) error {
	return func(ev Evidence) error {
		out, err := r.c.kubectl(r.region, ctx, nil, "-n", decisionCallerNS, "create", "token", decisionCallerSA, "--audience=catalyst-organizations", "--duration=10m")
		if err != nil {
			return fmt.Errorf("create a token of ServiceAccount %s/%s in region %s: %w", decisionCallerNS, decisionCallerSA, r.region.ID, err)
		}
		token := strings.TrimSpace(string(out))
		if strings.Count(token, ".") != 2 {
			return fmt.Errorf("the API server returned no token for %s/%s", decisionCallerNS, decisionCallerSA)
		}
		r.seq = max(r.c.now().UnixMilli(), r.seq+1)
		id := "ctl-g06-" + r.run + "-" + action
		body := map[string]any{"decisionId": id, "sequence": r.seq}
		if action == "suspend" {
			body["reason"] = "acceptance journey J10"
		}
		path := "/api/v1/internal/organizations/" + url.PathEscape(r.slug) + "/" + action
		ev["request"], ev["service_account"] = body, decisionCallerNS+"/"+decisionCallerSA
		a, err := agentCall(ctx, r.client, r.base, http.MethodPost, path, token, body)
		if err != nil {
			return err
		}
		ev["http"] = a.status
		if a.status != http.StatusOK && a.status != http.StatusAccepted {
			return fmt.Errorf("POST %s: HTTP %d (want 200 or 202): %v", path, a.status, a.body)
		}
		if action == "suspend" {
			r.suspended = true
		} else {
			r.resumed = true
		}
		commit, _ := a.body["commit"].(string)
		noop, _ := a.body["noop"].(bool)
		ev["commit"], ev["change_id"] = commit, a.body["changeId"]
		if noop || !commitSHA.MatchString(commit) {
			return fmt.Errorf("POST %s answered commit %q and noop %v: the decision made no commit", path, commit, noop)
		}
		msg, err := r.commitMessage(ctx, commit)
		if err != nil {
			return err
		}
		lines := strings.Split(msg, "\n")
		ev["trailers"] = lines[min(len(lines), 2):]
		if !slices.Contains(lines, "Decision-Id: "+id) {
			return fmt.Errorf("the commit %s of %s carries no trailer Decision-Id: %s; its message is %q", commit, orgFleetRepo, id, msg)
		}
		return nil
	}
}

// commitMessage reads the message of commit sha of the fleet repository with
// the Git host and token of catalyst-api.
func (r *decisionRun) commitMessage(ctx context.Context, sha string) (string, error) {
	read := `curl -sS -f -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/` + orgFleetRepo + "/git/commits/" + sha + `"`
	out, err := r.c.kubectl(r.region, ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", read)
	if err != nil {
		return "", fmt.Errorf("read the commit %s of %s: %w", sha, orgFleetRepo, err)
	}
	var v struct {
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(out, &v); err != nil || v.Commit.Message == "" {
		return "", fmt.Errorf("the commit %s of %s has no message: %s", sha, orgFleetRepo, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(v.Commit.Message), nil
}

// parked waits until every Kustomization of the Organization shows
// spec.suspend true (want) or none does (!want). The Organization must have
// at least one Kustomization.
func (r *decisionRun) parked(ctx context.Context, want bool) func(ev Evidence) error {
	return func(ev Evidence) error {
		_, err := poll(ctx, r.c.waits.park, r.c.waits.every, func() (bool, string, error) {
			out, err := r.c.kubectl(r.region, ctx, nil, "-n", decisionFluxNS, "get", "kustomizations", "-l", "openova.io/organization="+r.slug,
				"-o", `jsonpath={range .items[*]}{.metadata.name}={.spec.suspend}{"\n"}{end}`)
			if err != nil {
				return false, err.Error(), nil
			}
			seen := strings.Fields(string(out))
			ev["kustomizations"] = seen
			if len(seen) == 0 {
				return false, "the Organization has no Kustomization in " + decisionFluxNS, nil
			}
			for _, k := range seen {
				if _, s, _ := strings.Cut(k, "="); (s == "true") != want {
					return false, strings.Join(seen, ", "), nil
				}
			}
			return true, strings.Join(seen, ", "), nil
		})
		return err
	}
}

// cleanup resumes the Organization when the journey suspended it and did not
// resume it, whatever the steps gave.
func (r *decisionRun) cleanup(ctx context.Context, rec StepRecorder) {
	if !r.suspended || r.resumed {
		return
	}
	checkStep(rec, decisionByCommitID, 6, "the Organization the journey suspended is resumed through the internal route", func(ev Evidence) error {
		end, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		return r.decide(end, "resume")(ev)
	})
}

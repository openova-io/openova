package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/engine"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check BSS-G08, Suspend and resume by decision (BSS-112): journey J10 as the
// billing engine runs it. The engine records a decision and sends it as an
// event; catalyst-api commits it to the Organization's file in the fleet
// repository, the cluster follows Git, and the engine sees the Organization
// carry the decision. Nothing patches the cluster and no internal HTTP route
// is called. The check suspends and then resumes the Organization of the
// onboarding journey, in the first region, behind the gate through a port
// forward to chargeback/chargeback with the first address of the engine's
// OPERATOR_EMAILS in X-Forwarded-Email:
//
//  1. the Organization has a customer in the engine (GET /api/v1/customers)
//     and is not suspended (an Organization someone else suspended is not
//     touched: the check would release it);
//  2. POST /api/v1/customers/{id}/suspend answers 200, and
//     GET /api/v1/customers/{id}/suspensions lists a new decision suspend
//     about the Organization;
//  3. within 5 minutes of the decision a commit of openova/sovereign-regions
//     to the Organization's file, read from Git with the Git host and token
//     of catalyst-api, carries the trailer Decision-Id of the decision;
//  4. within the same 5 minutes every Kustomization of the Organization
//     (flux-system, label openova.io/organization) shows spec.suspend true:
//     the Organization is parked;
//  5. within the same 5 minutes the engine reports the decision applied
//     (applied_at is set);
//  6. POST /api/v1/customers/{id}/resume answers 200 and a new decision
//     resume is listed;
//  7. within 5 minutes of it a commit carries its Decision-Id;
//  8. no Kustomization of the Organization shows spec.suspend true any more;
//  9. the engine reports the resume applied.
//
// When the check may have suspended the Organization and did not resume it,
// the end resumes it through the engine, whatever the steps gave (step 10).
const suspendResumeID = "BSS-G08"

type suspendResumeCheck struct {
	kubectl kubectlFunc
	forward forwardFunc
	http    *http.Client
	org     func(ctx context.Context, cc *CheckContext, rec StepRecorder) (OnboardResult, error)
	apply   time.Duration // the longest a decision may take to be committed, followed and seen applied
	every   time.Duration // the pause between two reads
}

func init() {
	RegisterCheck(suspendResumeCheck{kubectl: kube.Region.Run, forward: portForward, http: &http.Client{Timeout: 30 * time.Second},
		org: onboardedOrg, apply: 5 * time.Minute, every: 10 * time.Second})
}

func (suspendResumeCheck) ID() string { return suspendResumeID }

// engineDecision is one decision GET /api/v1/customers/{id}/suspensions lists.
type engineDecision struct {
	ID        string     `json:"id"`
	OrgSlug   string     `json:"org_slug"`
	Sequence  int64      `json:"sequence"`
	Decision  string     `json:"decision"`
	AppliedAt *time.Time `json:"applied_at"`
}

// suspendResumeRun is one journey J10 through the engine.
type suspendResumeRun struct {
	c                  suspendResumeCheck
	region             kube.Region
	eng                *engine.Client
	end                func() // closes the forward
	slug, customer     string
	known              map[string]bool // the decisions listed before the last one sent
	id                 string          // the decision sent last
	until              time.Time       // when the decision sent last must be applied
	suspended, resumed bool            // the engine may have taken the suspend; it took the resume
}

func (c suspendResumeCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	r := &suspendResumeRun{c: c, region: cc.Regions[0], known: map[string]bool{}}
	defer r.close()
	defer r.cleanup(ctx, rec)
	_ = checkStep(rec, suspendResumeID, 1, "the onboarded Organization has a customer in the engine and is not suspended", r.customerOf(ctx, cc, rec)) &&
		checkStep(rec, suspendResumeID, 2, "the engine records a decision suspend about it (POST /api/v1/customers/{id}/suspend)", r.decide(ctx, "suspend")) &&
		checkStep(rec, suspendResumeID, 3, "within 5 minutes a commit to the Organization's file in the fleet repository carries the trailer Decision-Id of the suspend", r.committed(ctx)) &&
		checkStep(rec, suspendResumeID, 4, "within 5 minutes every Kustomization of the Organization shows spec.suspend true", r.parked(ctx, true)) &&
		checkStep(rec, suspendResumeID, 5, "within 5 minutes the engine reports the suspend applied", r.applied(ctx)) &&
		checkStep(rec, suspendResumeID, 6, "the engine records a decision resume about it (POST /api/v1/customers/{id}/resume)", r.decide(ctx, "resume")) &&
		checkStep(rec, suspendResumeID, 7, "within 5 minutes a commit to the Organization's file in the fleet repository carries the trailer Decision-Id of the resume", r.committed(ctx)) &&
		checkStep(rec, suspendResumeID, 8, "within 5 minutes no Kustomization of the Organization shows spec.suspend true", r.parked(ctx, false)) &&
		checkStep(rec, suspendResumeID, 9, "within 5 minutes the engine reports the resume applied", r.applied(ctx))
	return nil
}

func (r *suspendResumeRun) close() {
	if r.end != nil {
		r.end()
	}
}

// customerOf finds the Organization of the onboarding journey, its customer
// in the engine and the decisions already listed about it.
func (r *suspendResumeRun) customerOf(ctx context.Context, cc *CheckContext, rec StepRecorder) func(ev Evidence) error {
	return func(ev Evidence) error {
		res, err := r.c.org(ctx, cc, rec)
		if err != nil {
			return fmt.Errorf("the onboarding journey: %w", err)
		}
		r.slug, ev["organization"] = res.OrgSlug, res.OrgSlug
		if !intentName.MatchString(r.slug) {
			return fmt.Errorf("the onboarding journey answered the Organization %q, which is not a name the check can use", r.slug)
		}
		if r.eng, r.end, err = (billFileCheck{kubectl: r.c.kubectl, forward: r.c.forward, http: r.c.http}).connect(ctx, r.region); err != nil {
			return err
		}
		var list struct {
			Customers []engineCustomer `json:"customers"`
		}
		if err := r.eng.Do(ctx, http.MethodGet, "/api/v1/customers", nil, &list); err != nil {
			return err
		}
		for _, cu := range list.Customers {
			if cu.OrgSlug != nil && *cu.OrgSlug == r.slug {
				r.customer = cu.ID
			}
		}
		ev["customer"] = r.customer
		if r.customer == "" {
			return fmt.Errorf("GET /api/v1/customers lists %d customers and none of Organization %s", len(list.Customers), r.slug)
		}
		out, err := r.c.kubectl(r.region, ctx, nil, "get", "organization", r.slug, "-o", "jsonpath={.spec.suspended}")
		if err != nil {
			return fmt.Errorf("read the Organization %s in region %s: %w", r.slug, r.region.ID, err)
		}
		ev["region"], ev["suspended"] = r.region.ID, strings.TrimSpace(string(out))
		if strings.TrimSpace(string(out)) == "true" {
			return fmt.Errorf("the Organization %s is suspended before the check, and the check would release it", r.slug)
		}
		before, err := r.decisions(ctx)
		for _, d := range before {
			r.known[d.ID] = true
		}
		ev["decisions_before"] = len(before)
		return err
	}
}

// decisions lists the engine's decisions about the customer, newest first.
func (r *suspendResumeRun) decisions(ctx context.Context) ([]engineDecision, error) {
	var v struct {
		Decisions []engineDecision `json:"decisions"`
	}
	err := r.eng.Do(ctx, http.MethodGet, "/api/v1/customers/"+url.PathEscape(r.customer)+"/suspensions", nil, &v)
	return v.Decisions, err
}

// post sends the action to the engine as the sovereign-admin does.
func (r *suspendResumeRun) post(ctx context.Context, action string, ev Evidence) error {
	var in any
	if action == "suspend" {
		in = map[string]string{"reason": "acceptance check " + suspendResumeID}
		ev["request"] = in
	}
	var answer struct {
		ID    int64  `json:"id"`
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	err := r.eng.Do(ctx, http.MethodPost, "/api/v1/customers/"+url.PathEscape(r.customer)+"/"+action, in, &answer)
	var se *engine.StatusError
	switch {
	case action == "resume":
		r.resumed = err == nil
	case !errors.As(err, &se) || (se.Status >= 500 && se.Status != http.StatusServiceUnavailable):
		// A suspend the engine may have taken: the end resumes it. A refusal
		// (4xx) or an engine without enforcement (503) took nothing.
		r.suspended = true
	}
	ev["suspension"], ev["ok"] = answer.ID, answer.OK
	return err
}

// decide sends one decision and finds it among the engine's decisions.
func (r *suspendResumeRun) decide(ctx context.Context, action string) func(ev Evidence) error {
	return func(ev Evidence) error {
		r.id, r.until = "", time.Now().Add(r.c.apply)
		if err := r.post(ctx, action, ev); err != nil {
			return err
		}
		list, err := r.decisions(ctx)
		if err != nil {
			return err
		}
		for _, d := range list {
			if !r.known[d.ID] && r.id == "" && d.Decision == action && d.OrgSlug == r.slug {
				r.id, ev["sequence"] = d.ID, d.Sequence
			}
			r.known[d.ID] = true
		}
		ev["decision"] = r.id
		if r.id == "" {
			return fmt.Errorf("POST /api/v1/customers/%s/%s answered 200, and the engine lists no new decision %s about the Organization %s", r.customer, action, action, r.slug)
		}
		return nil
	}
}

// inTime names the decision and its time limit in an error of a wait.
func (r *suspendResumeRun) inTime(err error) error {
	if err != nil {
		return fmt.Errorf("within %s of the decision %s: %w", r.c.apply, r.id, err)
	}
	return nil
}

// left is the rest of the time limit of the decision sent last.
func (r *suspendResumeRun) left() time.Duration { return max(time.Until(r.until), 0) }

// committed waits until a commit to the Organization's file in the fleet
// repository carries the trailer Decision-Id of the decision sent last; Git is
// read with the Git host and token of catalyst-api.
func (r *suspendResumeRun) committed(ctx context.Context) func(ev Evidence) error {
	return func(ev Evidence) error {
		file := "clusters/$SOVEREIGN_FQDN/intent/organizations/" + r.slug + ".yaml"
		read := `curl -sS -f -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/` + orgFleetRepo + "/commits?sha=main&path=" + file + `&limit=10&stat=false"`
		trailer := "Decision-Id: " + r.id
		_, err := poll(ctx, r.left(), r.c.every, func() (bool, string, error) {
			out, err := r.c.kubectl(r.region, ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", read)
			if err != nil {
				return false, err.Error(), nil
			}
			var commits []struct {
				SHA    string `json:"sha"`
				Commit struct {
					Message string `json:"message"`
				} `json:"commit"`
			}
			if err := json.Unmarshal(out, &commits); err != nil {
				return false, fmt.Sprintf("the commits of %s do not read: %.200s", file, strings.TrimSpace(string(out))), nil
			}
			for _, cm := range commits {
				if slices.ContainsFunc(strings.Split(cm.Commit.Message, "\n"), func(l string) bool { return strings.TrimSpace(l) == trailer }) {
					ev["commit"] = cm.SHA
					return true, cm.SHA, nil
				}
			}
			return false, fmt.Sprintf("none of the %d newest commits of %s in %s carries %q", len(commits), file, orgFleetRepo, trailer), nil
		})
		return r.inTime(err)
	}
}

// parked waits until every Kustomization of the Organization shows
// spec.suspend true (want) or none does (!want). The Organization must have
// at least one Kustomization.
func (r *suspendResumeRun) parked(ctx context.Context, want bool) func(ev Evidence) error {
	return func(ev Evidence) error {
		_, err := poll(ctx, r.left(), r.c.every, func() (bool, string, error) {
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
		return r.inTime(err)
	}
}

// applied waits until the engine reports the decision sent last applied.
func (r *suspendResumeRun) applied(ctx context.Context) func(ev Evidence) error {
	return func(ev Evidence) error {
		_, err := poll(ctx, r.left(), r.c.every, func() (bool, string, error) {
			list, err := r.decisions(ctx)
			if err != nil {
				return false, err.Error(), nil
			}
			for _, d := range list {
				if d.ID != r.id {
					continue
				}
				if d.AppliedAt == nil {
					return false, "the engine lists the decision with no applied_at", nil
				}
				ev["applied_at"] = d.AppliedAt.UTC().Format(time.RFC3339)
				return true, "applied at " + d.AppliedAt.UTC().Format(time.RFC3339), nil
			}
			return false, "the engine no longer lists the decision", nil
		})
		return r.inTime(err)
	}
}

// cleanup resumes the Organization when the check may have suspended it and
// did not resume it, whatever the steps gave.
func (r *suspendResumeRun) cleanup(ctx context.Context, rec StepRecorder) {
	if !r.suspended || r.resumed {
		return
	}
	checkStep(rec, suspendResumeID, 10, "the Organization the check suspended is resumed through the engine (POST /api/v1/customers/{id}/resume)", func(ev Evidence) error {
		end, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute) // also when the run is interrupted
		defer cancel()
		return r.post(end, "resume", ev)
	})
}

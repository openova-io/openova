package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G08, a mode change is a commit, reaches every region and shows by
// push (CMP-072). The check switches the policy topology-spread through route
// R7 to enforce, then back to audit. After each switch, within 180 seconds:
// in every region of the run the engine's policy object of that name carries
// the mode (engineMode, read with kubectl); route R6 lists the policy in as
// many regions as the run has, naming each (regionsNamed), each with that
// mode in force; and, for a switch that committed (202), a change frame of
// kind policy arrived on the compliance stream. Then, in every region, the
// ConfigMap compliance-policy-values in flux-system carries the change id the
// last switch returned, and its data is the same in every region. When a step
// fails after the switch to enforce committed, a deferred step switches the
// policy back to audit on a context the run's cancel does not end.
const policyModeGitID = "CMP-G08"

const (
	policyModePolicy = "topology-spread"
	policyModeWait   = 180 * time.Second
)

type policyModeGitCheck struct {
	kubectl kubectlFunc
	wait    time.Duration
}

func init() { RegisterCheck(policyModeGitCheck{kubectl: kube.Region.Run, wait: policyModeWait}) }

func (policyModeGitCheck) ID() string { return policyModeGitID }

// object reads one object of a region as JSON; nil when it does not exist.
func (c policyModeGitCheck) object(ctx context.Context, r kube.Region, args ...string) (kube.Object, error) {
	out, err := c.kubectl(r, ctx, nil, append([]string{"get"}, append(args, "-o", "json", "--ignore-not-found")...)...)
	if err != nil || strings.TrimSpace(string(out)) == "" {
		return nil, err
	}
	var o kube.Object
	return o, json.Unmarshal(out, &o)
}

// inForce returns what still differs from mode want: every region's engine
// object, and the row of R6. "" when nothing does.
func (c policyModeGitCheck) inForce(ctx context.Context, cc *CheckContext, base, want string) (string, error) {
	var missing []string
	for _, r := range cc.Regions {
		o, err := c.object(ctx, r, validatingPolicies, policyModePolicy)
		if err == nil && o == nil {
			o, err = c.object(ctx, r, legacyPolicies, policyModePolicy)
		}
		switch {
		case err != nil:
			return "", err
		case o == nil:
			missing = append(missing, "region "+r.ID+" holds no policy object "+policyModePolicy)
		case engineMode(o) != want:
			missing = append(missing, "the engine of region "+r.ID+" carries "+engineMode(o))
		}
	}
	var body struct {
		Items []struct {
			Name    string `json:"name"`
			Regions []struct {
				Region, State string
				Mode          *string
			} `json:"regions"`
		} `json:"items"`
	}
	if _, err := cc.API.Get(ctx, base+"/policies", &body); err != nil {
		return "", err
	}
	for _, it := range body.Items {
		if it.Name != policyModePolicy {
			continue
		}
		var clusters []string
		for _, r := range it.Regions {
			clusters = append(clusters, r.Region)
			if r.State != "in-force" || r.Mode == nil || *r.Mode != want {
				missing = append(missing, fmt.Sprintf("R6 shows region %s %s", r.Region, r.State))
			}
		}
		if left := regionsNamed(cc.Regions, clusters); len(left) > 0 || len(clusters) != len(cc.Regions) {
			missing = append(missing, fmt.Sprintf("R6 lists the regions %v for the run's %d, leaving out %v", clusters, len(cc.Regions), left))
		}
		return strings.Join(missing, "; "), nil
	}
	return strings.Join(append(missing, "R6 does not list "+policyModePolicy), "; "), nil
}

func (c policyModeGitCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var frames <-chan string
	ok := checkStep(rec, policyModeGitID, 1, "the compliance stream opens (GET /compliance/stream)", func(Evidence) error {
		frames, err = openStream(sctx, cc.API, base+"/stream")
		return err
	})
	// owed: the switch to enforce committed (or its answer was lost) and no
	// switch back to audit has committed. Whatever step fails after it, the
	// deferred step switches the policy back, so that no region keeps
	// enforcing topology-spread after the run (CMP-G08 is not destructive).
	last, owed := "", false
	defer func() {
		if owed {
			checkStep(rec, policyModeGitID, 5, "a step failed after the switch to enforce: PUT /policies/"+policyModePolicy+"/mode to audit switches it back", func(ev Evidence) error {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
				defer cancel()
				res, err := cc.API.Do(cleanup, http.MethodPut, base+"/policies/"+policyModePolicy+"/mode", map[string]string{"mode": modeAudit})
				if err != nil {
					return fmt.Errorf("%w; Git may still request %s for %s", err, modeEnforce, policyModePolicy)
				}
				ev["status"] = res.Status
				if res.Status != http.StatusAccepted && res.Status != http.StatusOK {
					return fmt.Errorf("HTTP %d %s; Git still requests %s for %s", res.Status, res.Body, modeEnforce, policyModePolicy)
				}
				return nil
			})
		}
	}()
	for i, want := range []string{modeEnforce, modeAudit} {
		ok = ok && checkStep(rec, policyModeGitID, 2+i, "PUT /policies/"+policyModePolicy+"/mode to "+want+" answers with a change id; within 180 seconds every region's engine carries "+want+", R6 shows it in force in every region, and a change frame of kind policy arrived", func(ev Evidence) error {
			res, err := cc.API.Do(ctx, http.MethodPut, base+"/policies/"+policyModePolicy+"/mode", map[string]string{"mode": want})
			switch committed := err == nil && (res.Status == http.StatusAccepted || res.Status == http.StatusOK); {
			case want == modeEnforce:
				owed = committed || err != nil // no answer: the switch may have committed
			case committed:
				owed = false
			}
			if err != nil {
				return err
			}
			var out struct {
				ChangeID string `json:"changeId"`
			}
			_ = json.Unmarshal(res.Body, &out)
			ev["status"], ev["change_id"] = res.Status, out.ChangeID
			if (res.Status != http.StatusAccepted && res.Status != http.StatusOK) || out.ChangeID == "" {
				return fmt.Errorf("HTTP %d %s, want 202 (or 200 when the document requests %s already) with a change id", res.Status, res.Body, want)
			}
			last = out.ChangeID
			pushed := res.Status == http.StatusOK // nothing committed: no frame is owed
			n, err := onFrames(frames, c.wait, true, func(frame string) (bool, string, error) {
				pushed = pushed || strings.Contains(frame, `"policy"`)
				text, err := c.inForce(ctx, cc, base, want)
				return err == nil && text == "" && pushed, fmt.Sprintf("%s; a policy frame arrived: %v", text, pushed), err
			})
			ev["frames_read"] = n
			return err
		})
	}
	if ok {
		checkStep(rec, policyModeGitID, 4, "in every region the ConfigMap compliance-policy-values in flux-system carries the last change id and the same data", func(ev Evidence) error {
			var first []byte
			for _, r := range cc.Regions {
				o, err := c.object(ctx, r, "configmap", "compliance-policy-values", "-n", "flux-system")
				if err != nil || o == nil {
					return errors.Join(err, errors.New("region "+r.ID+" has no ConfigMap compliance-policy-values"))
				}
				data, _ := json.Marshal(o.Get("data"))
				switch id := o.Str("metadata", "annotations", "catalyst.openova.io/change-id"); {
				case id != last:
					return fmt.Errorf("region %s carries the change id %q, want %q", r.ID, id, last)
				case first != nil && string(data) != string(first):
					return fmt.Errorf("the data of region %s differs from region %s's: %s", r.ID, cc.Regions[0].ID, data)
				}
				first = data
			}
			ev["regions"] = len(cc.Regions)
			return nil
		})
	}
	return nil
}

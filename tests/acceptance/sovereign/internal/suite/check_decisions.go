package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G09, a waiver needs a second person and ends at expiry by push
// (CMP-081). The check applies the seed of CMP-G01 in the first region, the
// region the API runs in, and waives its failing check with two users: the
// run's session (user A) and a session of tier admin that the check mints with
// POST /api/v1/auth/test-session (user B; the route answers 404 where the
// Sovereign does not allow test sessions, and the check then fails). The
// title of each checkStep in Run states its step.
const decisionsID = "CMP-G09"

const (
	decisionsCheck  = "multi-replica-drainability" // the check the seed fails
	decisionsExpiry = 4 * time.Minute
	decisionsBack   = 5 * time.Minute // when the finding must fail again, after the request
)

// selfApproved is a decision approved by its own requester; the admission
// policy catalyst-compliance-decision refuses it. The %q is its namespace.
const selfApproved = `{"apiVersion": "compliance.openova.io/v1alpha1", "kind": "ComplianceDecision",
  "metadata": {"name": "cd-gate-self-approved"},
  "spec": {"decision": "waive", "organization": "", "target": {"check": "multi-replica-drainability", "namespace": %q},
    "reason": {"code": "accepted-risk", "text": "The requester approves the request himself."},
    "requestedBy": {"email": "gate@example.org", "name": "Gate"}, "requestedAt": "2026-11-20T09:00:00Z",
    "expiresAt": "2026-11-20T10:00:00Z",
    "approvals": [{"by": {"email": "Gate@Example.org", "name": "Gate"}, "at": "2026-11-20T09:01:00Z", "verdict": "approve"}]}}`

type decisionsCheckT struct {
	kubectl kubectlFunc
	wait    time.Duration // the longest wait for a frame
}

func init() { RegisterCheck(decisionsCheckT{kubectl: kube.Region.Run, wait: complianceWait}) }

func (decisionsCheckT) ID() string { return decisionsID }

// seedResult is the result of the waived check on the seed, from the subject route.
func seedResult(ctx context.Context, c *api.Client, base, cluster, ns string) (string, error) {
	found, _, rows, err := seedDetail(ctx, c, base, cluster, ns)
	if err != nil || !found {
		return "", err
	}
	for _, r := range rows {
		if r.Check == decisionsCheck {
			return r.Result, nil
		}
	}
	return "", fmt.Errorf("the seed has no finding row of %s", decisionsCheck)
}

// waivedCount is the waived count of the check, from the checks route.
func waivedCount(ctx context.Context, c *api.Client, base string) (int, error) {
	var body struct {
		Items []struct {
			ID     string `json:"id"`
			Counts struct {
				Waived int `json:"waived"`
			} `json:"counts"`
		} `json:"items"`
	}
	if _, err := c.Get(ctx, base+"/checks", &body); err != nil {
		return 0, err
	}
	for _, it := range body.Items {
		if it.ID == decisionsCheck {
			return it.Counts.Waived, nil
		}
	}
	return 0, fmt.Errorf("the checks route has no row %s", decisionsCheck)
}

// decisionState is the state of the decision in the list route, "" when it is not listed.
func decisionState(ctx context.Context, c *api.Client, base, name string) (string, error) {
	var body struct {
		Items []struct {
			Name  string `json:"name"`
			State string `json:"state"`
		} `json:"items"`
	}
	if _, err := c.Get(ctx, base+"/decisions", &body); err != nil {
		return "", err
	}
	for _, it := range body.Items {
		if it.Name == name {
			return it.State, nil
		}
	}
	return "", nil
}

// post sends a write and returns the status, the decoded body and the blob
// of the file it wrote (the ETag of a write of the decision routes).
func post(ctx context.Context, c *api.Client, path string, body any) (int, map[string]any, string, error) {
	res, err := c.Do(ctx, http.MethodPost, path, body)
	if err != nil {
		return 0, nil, "", err
	}
	out := map[string]any{}
	_ = json.Unmarshal(res.Body, &out)
	return res.Status, out, strings.Trim(res.Header.Get("ETag"), `"`), nil
}

// decisionsRemove runs in catalyst-api with its Git host and token, and
// commits the change on stdin (Gitea's change-files route, which deletes
// every path in one commit) to the fleet repository openova/sovereign-regions.
// It prints the HTTP status.
const decisionsRemove = `curl -sS -o /dev/null -w '%{http_code}' -X POST -H "Authorization: token $CATALYST_GITEA_TOKEN" -H 'Content-Type: application/json' --data-binary @- "$CATALYST_GITEA_URL/api/v1/repos/openova/sovereign-regions/contents"`

func (c decisionsCheckT) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	region := cc.Regions[0]
	run := strings.ToLower(NewRunID(time.Now()))
	ns := "cmp-gate-" + run
	streamCtx, closeStream := context.WithCancel(ctx)
	defer closeStream()
	var frames <-chan string
	var cluster, name, blob string
	var paths []string
	var waived0 int
	var userB *api.Client
	var requestedAt time.Time
	created := false

	ok := checkStep(rec, decisionsID, 1, "the seed "+complianceSeed+" is applied in region "+region.ID+" and fails "+decisionsCheck, func(ev Evidence) error {
		if frames, err = openStream(streamCtx, cc.API, base+"/stream"); err != nil {
			return err
		}
		var p posturePosture
		if _, err := cc.API.Get(ctx, base+"/posture", &p); err != nil {
			return err
		}
		if cluster = p.Cluster; cluster == "" {
			return errors.New("the Sovereign posture names no cluster")
		}
		out, err := c.kubectl(region, ctx, nil, "-n", complianceEngine, "get", "deploy", "-o", "jsonpath={.items[0].spec.template.spec.containers[0].image}")
		image := strings.TrimSpace(string(out))
		if err == nil && image == "" {
			err = errors.New("namespace " + complianceEngine + " has no Deployment: the seed has no image")
		}
		if err != nil {
			return err
		}
		if _, err := c.kubectl(region, ctx, nil, "create", "namespace", ns); err != nil {
			return err
		}
		created = true
		if _, err := c.kubectl(region, ctx, strings.NewReader(fmt.Sprintf(seedManifest, ns, image)), "-n", ns, "apply", "-f", "-"); err != nil {
			return err
		}
		ev["cluster"], ev["namespace"] = cluster, ns
		n, err := onFrames(frames, c.wait, true, func(string) (bool, string, error) {
			r, err := seedResult(ctx, cc.API, base, cluster, ns)
			return r == "fail", "the seed's " + decisionsCheck + " is " + fmt.Sprintf("%q", r), err
		})
		ev["frames_read"] = n
		if err == nil {
			waived0, err = waivedCount(ctx, cc.API, base)
			ev["waived_before"] = waived0
		}
		return err
	})
	ok = ok && checkStep(rec, decisionsID, 2, "a second user of tier admin is minted (POST /api/v1/auth/test-session)", func(ev Evidence) error {
		status, out, _, err := post(ctx, cc.API, "/api/v1/auth/test-session?tier=admin", map[string]string{"email": "qa-test-cmp-g09-" + run + "@openova.io"})
		if err != nil {
			return err
		}
		token, _ := out["token"].(string)
		ev["status"] = status
		if status != http.StatusOK || token == "" {
			return fmt.Errorf("HTTP %d and no token: the Sovereign does not mint a second user (CATALYST_TEST_SESSION_ENABLED)", status)
		}
		userB = api.New(cc.API.Base, token)
		userB.HTTP = cc.API.HTTP
		return nil
	})
	ok = ok && checkStep(rec, decisionsID, 3, "user A requests a waiver of "+decisionsCheck+" for the seed, expiring in 4 minutes (POST .../decisions)", func(ev Evidence) error {
		requestedAt = time.Now()
		status, out, etag, err := post(ctx, cc.API, base+"/decisions", map[string]any{"decision": "waive", "organization": "",
			"target":    map[string]string{"check": decisionsCheck, "namespace": ns, "kind": "Deployment", "name": complianceSeed},
			"reason":    map[string]string{"code": "fix-scheduled", "text": "Gate check " + decisionsID + " waives its own seed."},
			"expiresAt": requestedAt.Add(decisionsExpiry).UTC().Format(time.RFC3339)})
		if err != nil {
			return err
		}
		targets, _ := out["targets"].([]any)
		if len(targets) > 0 {
			name, _ = targets[0].(map[string]any)["name"].(string)
		}
		for _, t := range targets {
			if p, _ := t.(map[string]any)["path"].(string); p != "" {
				paths, blob = append(paths, p), etag
			}
		}
		ev["status"], ev["decision"] = status, name
		if status != http.StatusAccepted || name == "" {
			return fmt.Errorf("HTTP %d %v, want 202 naming the decision", status, out)
		}
		return nil
	})
	ok = ok && checkStep(rec, decisionsID, 4, "the decision is listed pending and the finding stays fail", func(ev Evidence) error {
		n, err := onFrames(frames, c.wait, true, func(string) (bool, string, error) {
			st, err := decisionState(ctx, cc.API, base, name)
			if err != nil || st == "" {
				return false, "the decision is not listed yet", err
			}
			if st != "pending" {
				return false, "", fmt.Errorf("the decision is %s before any approval, want pending", st)
			}
			r, err := seedResult(ctx, cc.API, base, cluster, ns)
			if err == nil && r != "fail" {
				err = fmt.Errorf("the seed's %s is %s while the waiver is pending, want fail", decisionsCheck, r)
			}
			return err == nil, "", err
		})
		ev["frames_read"] = n
		return err
	})
	ok = ok && checkStep(rec, decisionsID, 5, "user A's own approval answers 403 self-approval", func(ev Evidence) error {
		status, out, _, err := post(ctx, cc.API, base+"/decisions/"+url.PathEscape(name)+"/approvals", map[string]string{"verdict": "approve"})
		ev["status"], ev["error"] = status, out["error"]
		if err == nil && (status != http.StatusForbidden || out["error"] != "self-approval") {
			err = fmt.Errorf("HTTP %d %v, want 403 self-approval", status, out)
		}
		return err
	})
	ok = ok && checkStep(rec, decisionsID, 6, "user B approves", func(ev Evidence) error {
		status, out, etag, err := post(ctx, userB, base+"/decisions/"+url.PathEscape(name)+"/approvals", map[string]string{"verdict": "approve", "note": decisionsID})
		ev["status"] = status
		if err == nil && status == http.StatusAccepted {
			blob = etag
		}
		if err == nil && status != http.StatusAccepted {
			err = fmt.Errorf("HTTP %d %v, want 202", status, out)
		}
		return err
	})
	ok = ok && checkStep(rec, decisionsID, 7, "within 120 seconds the seed's finding is waived, the waived count rose by one, and a change frame of kind decision arrived", func(ev Evidence) error {
		sawDecision := false
		n, err := onFrames(frames, complianceWait, false, func(frame string) (bool, string, error) {
			sawDecision = sawDecision || strings.Contains(frame, `"decision"`) // a change frame of kind decision
			r, err := seedResult(ctx, cc.API, base, cluster, ns)
			if err != nil || r != "waived" || !sawDecision {
				return false, fmt.Sprintf("the seed's finding is %q; a decision frame arrived: %v", r, sawDecision), err
			}
			w, err := waivedCount(ctx, cc.API, base)
			ev["waived_after"] = w
			if err == nil && w != waived0+1 {
				err = fmt.Errorf("the waived count of %s is %d, was %d: want one more", decisionsCheck, w, waived0)
			}
			return err == nil, "", err
		})
		ev["frames_read"] = n
		return err
	})
	ok = ok && checkStep(rec, decisionsID, 8, "a decision approved by its own requester is refused by admission (kubectl create --dry-run=server)", func(ev Evidence) error {
		out, err := c.kubectl(region, ctx, strings.NewReader(fmt.Sprintf(selfApproved, ns)), "create", "--dry-run=server", "-f", "-")
		text := strings.TrimSpace(string(out))
		if err != nil {
			text = err.Error()
		}
		ev["answer"] = text
		switch {
		case err == nil:
			return errors.New("the self-approved decision was admitted: " + text)
		case !strings.Contains(text, "self-approval"):
			return errors.New("refused, but not by the self-approval rule: " + text)
		}
		return nil
	})
	if ok {
		checkStep(rec, decisionsID, 9, "5 minutes after the request the finding fails again and the decision is expired, by push", func(ev Evidence) error {
			wait := time.Until(requestedAt.Add(decisionsBack))
			if wait < c.wait {
				wait = c.wait
			}
			n, err := onFrames(frames, wait, false, func(string) (bool, string, error) {
				r, err := seedResult(ctx, cc.API, base, cluster, ns)
				if err != nil || r != "fail" {
					return false, fmt.Sprintf("the seed's finding is %q", r), err
				}
				st, err := decisionState(ctx, cc.API, base, name)
				if err == nil && st != "expired" {
					err = fmt.Errorf("the finding fails again but the decision is %s, want expired", st)
				}
				return err == nil, "", err
			})
			ev["frames_read"], ev["after"] = n, time.Since(requestedAt).Round(time.Second).String()
			return err
		})
	}
	if created {
		checkStep(rec, decisionsID, 10, "the namespace of the seed is deleted", func(Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_, err := c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
			return err
		})
	}
	if len(paths) > 0 {
		checkStep(rec, decisionsID, 11, "the decision file is removed from the policy folder of every region, in one commit", func(ev Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			files := make([]map[string]string, 0, len(paths))
			for _, p := range paths {
				files = append(files, map[string]string{"operation": "delete", "path": p, "sha": blob})
			}
			body, err := json.Marshal(map[string]any{"branch": "main", "files": files, "message": "Remove waiver " + name + " of gate check " + decisionsID + "\n\nDecision: " + name})
			if err != nil {
				return err
			}
			out, err := c.kubectl(region, cleanup, bytes.NewReader(body), "-n", "catalyst-system", "exec", "-i", "deploy/catalyst-api", "--", "sh", "-c", decisionsRemove)
			ev["paths"], ev["status"] = paths, strings.TrimSpace(string(out))
			if err == nil && strings.TrimSpace(string(out)) != "201" {
				err = fmt.Errorf("the Git host answers %s, want 201", out)
			}
			return err
		})
	}
	return nil
}

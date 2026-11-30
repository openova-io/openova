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

// Check CMP-G11, an approved waiver admits under an enforcing policy until
// expiry (CMP-083). In namespace cmp-gate-<run id> of the first region, the
// region the API runs in, after hand-over, when probes-present enforces: a
// Deployment without probes is refused; user A (the run's session) requests a
// waiver of probes-present for the namespace, expiring in 4 minutes, and user
// B (a session of tier admin minted as in CMP-G09) approves it; the approval
// commit holds the engine exception in every region; within 180 seconds the
// exception is in catalyst-policy-exceptions, the same Deployment is admitted
// and its finding is waived. The engine exception carries no time condition
// (spike CMP-S1: the engine refuses one), so it ends only when the API's
// sweep deletes its file after the expiry: the check waits until 5 minutes
// after the request, then until no exception of the decision is left, at most
// 10 minutes after the request, and then a second Deployment without probes
// must be refused and the decision be expired. The title of each checkStep in
// Run states its step.
const exceptionID = "CMP-G11"

const (
	exceptionCheck   = "probes-present"
	exceptionNS      = "catalyst-policy-exceptions" // the only namespace in which the engine honours an exception
	exceptionKind    = "policyexceptions.policies.kyverno.io"
	exceptionLabel   = "catalyst.openova.io/decision" // the label of an exception rendered from a decision
	exceptionExpiry  = 4 * time.Minute
	exceptionAdmit   = 180 * time.Second // from the approval: the exception applied, the Deployment admitted, its finding waived
	exceptionBack    = 5 * time.Minute   // from the request: the earliest moment the second Deployment is tried
	exceptionGone    = 10 * time.Minute  // from the request: no exception of the decision is left
	exceptionRefusal = "must declare both livenessProbe and readinessProbe"
)

// noProbes is a Deployment without probes, as JSON: the seed of CMP-G01
// without its two probes, so it satisfies every policy that enforces after
// hand-over except probes-present. The %q are its name, its namespace and
// its image; it has zero replicas, so no Pod starts.
const noProbes = `{"apiVersion": "apps/v1", "kind": "Deployment",
  "metadata": {"name": %q, "namespace": %q, "labels": {
    "app.kubernetes.io/managed-by": "flux", "kustomize.toolkit.fluxcd.io/name": "cmp-gate"}},
  "spec": {"replicas": 0, "selector": {"matchLabels": {"app": "cmp-bad"}}, "template": {
    "metadata": {"labels": {"app": "cmp-bad", "policy.cilium.io/enforced": "true"}},
    "spec": {"containers": [{"name": "main", "image": %q,
      "resources": {"requests": {"cpu": "10m", "memory": "16Mi"}}}]}}}}`

type decisionExceptionCheck struct {
	kubectl kubectlFunc
	wait    time.Duration // the longest wait for a frame
	every   time.Duration // the interval at which the cluster is read while the check waits for Flux
}

func init() {
	RegisterCheck(decisionExceptionCheck{kubectl: kube.Region.Run, wait: complianceWait, every: 5 * time.Second})
}

func (decisionExceptionCheck) ID() string { return exceptionID }

// exceptionResult is the result of probes-present on the Deployment cmp-bad
// of the namespace, from the subject route.
func exceptionResult(ctx context.Context, c *api.Client, base, cluster, ns string) (string, error) {
	found, _, rows, err := seedDetail(ctx, c, base, cluster, ns)
	if err != nil || !found {
		return "", err
	}
	for _, r := range rows {
		if r.Check == exceptionCheck {
			return r.Result, nil
		}
	}
	return "", fmt.Errorf("the Deployment %s has no finding row of %s", complianceSeed, exceptionCheck)
}

// exceptions lists the exception objects of the decision in the region.
func (c decisionExceptionCheck) exceptions(ctx context.Context, region kube.Region, name string) ([]string, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", exceptionNS, "get", exceptionKind, "-l", exceptionLabel+"="+name, "-o", "name")
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

// create creates a Deployment without probes in the namespace and returns the
// answer of kubectl and whether it was admitted.
func (c decisionExceptionCheck) create(ctx context.Context, region kube.Region, name, ns, image string) (string, bool) {
	out, err := c.kubectl(region, ctx, strings.NewReader(fmt.Sprintf(noProbes, name, ns, image)), "create", "-f", "-")
	if err != nil {
		return err.Error(), false
	}
	return strings.TrimSpace(string(out)), true
}

// refused checks that a create was refused by probes-present.
func refused(answer string, admitted bool) error {
	switch {
	case admitted:
		return errors.New("the Deployment without probes was admitted: " + answer)
	case !strings.Contains(answer, exceptionRefusal):
		return errors.New("refused, but not by " + exceptionCheck + ": " + answer)
	}
	return nil
}

func (c decisionExceptionCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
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
	var cluster, image, name, blob string
	var paths []string
	var userB *api.Client
	var requestedAt, approvedAt time.Time
	created, final := false, false

	ok := checkStep(rec, exceptionID, 1, "a Deployment without probes is refused by "+exceptionCheck+" in namespace "+ns+" of region "+region.ID, func(ev Evidence) error {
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
		image = strings.TrimSpace(string(out))
		if err == nil && image == "" {
			err = errors.New("namespace " + complianceEngine + " has no Deployment: the Deployment has no image")
		}
		if err != nil {
			return err
		}
		if _, err := c.kubectl(region, ctx, nil, "create", "namespace", ns); err != nil {
			return err
		}
		created = true
		answer, admitted := c.create(ctx, region, complianceSeed, ns, image)
		ev["cluster"], ev["namespace"], ev["answer"] = cluster, ns, answer
		return refused(answer, admitted)
	})
	ok = ok && checkStep(rec, exceptionID, 2, "a second user of tier admin is minted (POST /api/v1/auth/test-session)", func(ev Evidence) error {
		status, out, _, err := post(ctx, cc.API, "/api/v1/auth/test-session?tier=admin", map[string]string{"email": "qa-test-cmp-g11-" + run + "@openova.io"})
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
	ok = ok && checkStep(rec, exceptionID, 3, "user A requests a waiver of "+exceptionCheck+" for the namespace, expiring in 4 minutes (POST .../decisions)", func(ev Evidence) error {
		requestedAt = time.Now()
		status, out, etag, err := post(ctx, cc.API, base+"/decisions", map[string]any{"decision": "waive", "organization": "",
			"target":    map[string]string{"check": exceptionCheck, "namespace": ns},
			"reason":    map[string]string{"code": "fix-scheduled", "text": "Gate check " + exceptionID + " waives probes in its own namespace."},
			"expiresAt": requestedAt.Add(exceptionExpiry).UTC().Format(time.RFC3339)})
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
	ok = ok && checkStep(rec, exceptionID, 4, "user B approves, and the approval commit adds the engine exception in every region it writes the decision to", func(ev Evidence) error {
		status, out, etag, err := post(ctx, userB, base+"/decisions/"+url.PathEscape(name)+"/approvals", map[string]string{"verdict": "approve", "note": exceptionID})
		approvedAt = time.Now()
		if err != nil {
			return err
		}
		ev["status"] = status
		if status != http.StatusAccepted {
			return fmt.Errorf("HTTP %d %v, want 202", status, out)
		}
		blob = etag
		count := map[string]int{}
		var files []string
		targets, _ := out["targets"].([]any)
		for _, t := range targets {
			m, _ := t.(map[string]any)
			kind, _ := m["kind"].(string)
			op, _ := m["op"].(string)
			p, _ := m["path"].(string)
			count[kind+" "+op]++
			files = append(files, p)
		}
		ev["files"] = files
		if n := count["ComplianceDecision upsert"]; n == 0 || count["PolicyException upsert"] != n || len(files) != 2*n {
			return fmt.Errorf("the approval commit wrote %v, want the decision and its exception in each region", count)
		}
		return nil
	})
	ok = ok && checkStep(rec, exceptionID, 5, "within 180 seconds the exception is in "+exceptionNS+", the same Deployment is admitted and its finding is waived", func(ev Evidence) error {
		if _, err := poll(ctx, time.Until(approvedAt.Add(exceptionAdmit)), c.every, func() (bool, string, error) {
			objs, err := c.exceptions(ctx, region, name)
			return err == nil && len(objs) == 1, fmt.Sprintf("exceptions of the decision: %v", objs), err
		}); err != nil {
			return err
		}
		ev["exception_after"] = time.Since(approvedAt).Round(time.Second).String()
		answer, admitted := c.create(ctx, region, complianceSeed, ns, image)
		ev["answer"] = answer
		if !admitted {
			return errors.New("the Deployment without probes is still refused under the exception: " + answer)
		}
		n, err := onFrames(frames, max(time.Until(approvedAt.Add(exceptionAdmit)), time.Second), true, func(string) (bool, string, error) {
			r, err := exceptionResult(ctx, cc.API, base, cluster, ns)
			return r == "waived", fmt.Sprintf("the finding of %s is %q", exceptionCheck, r), err
		})
		ev["frames_read"], ev["waived_after"] = n, time.Since(approvedAt).Round(time.Second).String()
		return err
	})
	ok = ok && checkStep(rec, exceptionID, 6, "from 5 minutes after the request, within 10 minutes of it, no exception of the decision is left in "+exceptionNS, func(ev Evidence) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Until(requestedAt.Add(exceptionBack))):
		}
		_, err := poll(ctx, time.Until(requestedAt.Add(exceptionGone)), c.every, func() (bool, string, error) {
			objs, err := c.exceptions(ctx, region, name)
			return err == nil && len(objs) == 0, fmt.Sprintf("exceptions of the decision: %v", objs), err
		})
		ev["gone_after"] = time.Since(requestedAt).Round(time.Second).String()
		return err
	})
	if ok {
		checkStep(rec, exceptionID, 7, "a second Deployment without probes is refused again, and the decision is expired", func(ev Evidence) error {
			answer, admitted := c.create(ctx, region, complianceSeed+"-2", ns, image)
			ev["answer"] = answer
			if err := refused(answer, admitted); err != nil {
				return err
			}
			st, err := decisionState(ctx, cc.API, base, name)
			ev["state"] = st
			if err == nil && st != "expired" {
				err = fmt.Errorf("the decision is %s, want expired", st)
			}
			final = err == nil
			return err
		})
	}
	if created {
		checkStep(rec, exceptionID, 8, "the namespace of the check is deleted", func(Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_, err := c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
			return err
		})
	}
	if len(paths) > 0 {
		checkStep(rec, exceptionID, 9, "the waiver is revoked unless it expired (deleting its exception), and its file is removed from the policy folder of every region", func(ev Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if !final {
				who := userB
				if who == nil {
					who = cc.API // the requester withdraws a pending waiver
				}
				status, out, etag, err := post(cleanup, who, base+"/decisions/"+url.PathEscape(name)+"/revocation", map[string]string{"note": exceptionID + " cleans up"})
				ev["revocation"] = status
				switch {
				case err != nil:
					return err
				case status == http.StatusAccepted:
					blob = etag
				case status != http.StatusConflict || out["error"] != "already-final":
					return fmt.Errorf("the revocation answers HTTP %d %v, want 202, or 409 already-final", status, out)
				}
			}
			files := make([]map[string]string, 0, len(paths))
			for _, p := range paths {
				files = append(files, map[string]string{"operation": "delete", "path": p, "sha": blob})
			}
			body, err := json.Marshal(map[string]any{"branch": "main", "files": files, "message": "Remove waiver " + name + " of gate check " + exceptionID + "\n\nDecision: " + name})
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

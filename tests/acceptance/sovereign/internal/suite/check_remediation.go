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

// Check CMP-G12, a remediation request changes no result and resolves
// (CMP-085). The check applies the seed of CMP-G01 in the first region, the
// region the API runs in, and asks for a fix of its failing check. The
// request is refused without dueAt, with a dueAt in the past, and for a
// session of tier viewer (minted with POST /api/v1/auth/test-session, as in
// CMP-G09). Requested by the run's session and due 3 minutes later, it is
// listed open while the finding stays fail and the waived count stays the
// same; it is overdue from dueAt on, by the clock of catalyst-api and by push;
// it is resolved within 120 seconds of the seed's deletion (no subject of its
// target is left in the region); the same request is overdue again when the
// seed comes back; and resolved by hand with a reason it stays resolved while
// the finding fails. The deferred steps delete the namespace of the seed and
// remove the decision file from the policy folder of every region in one
// commit; they run after a step failed as well. The title of each checkStep
// in Run states its step.
const remediationID = "CMP-G12"

// remediationDue is how long after the request the fix is due: the request
// is listed within the 120 seconds of a frame, so it is seen open first.
const remediationDue = 3 * time.Minute

type remediationCheckT struct {
	kubectl kubectlFunc
	wait    time.Duration // the longest wait for a frame
	due     time.Duration // dueAt is this long after the request
}

func init() {
	RegisterCheck(remediationCheckT{kubectl: kube.Region.Run, wait: complianceWait, due: remediationDue})
}

func (remediationCheckT) ID() string { return remediationID }

// listedRequests is the decisions of the list route whose target is in
// namespace ns, by name with their state.
func listedRequests(ctx context.Context, c *api.Client, base, ns string) (map[string]string, error) {
	var body struct {
		Items []struct {
			Name   string `json:"name"`
			State  string `json:"state"`
			Target struct {
				Namespace string `json:"namespace"`
			} `json:"target"`
		} `json:"items"`
	}
	if _, err := c.Get(ctx, base+"/decisions", &body); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, it := range body.Items {
		if it.Target.Namespace == ns {
			out[it.Name] = it.State
		}
	}
	return out, nil
}

// seedFinding is the result of the check on the seed from the subject route,
// "" while the route has no finding of it: the seed is gone, or not measured.
func seedFinding(ctx context.Context, c *api.Client, base, cluster, ns string) (string, error) {
	_, _, rows, err := seedDetail(ctx, c, base, cluster, ns)
	for _, r := range rows {
		if r.Check == decisionsCheck {
			return r.Result, err
		}
	}
	return "", err
}

// written holds the decision files the check's writes created or changed:
// the blob of each path (the ETag of the write), the paths of each decision,
// the order the paths and the decisions came in. The deferred removal deletes
// them all.
type written struct {
	blob  map[string]string
	paths map[string][]string
	order []string
	names []string
}

// keep records the files of a write answered 202 and returns the name of its
// decision ("" : the write was not accepted). A request the API should have
// refused is kept as well: the check removes what it created.
func (f *written) keep(status int, out map[string]any, etag string) string {
	if status != http.StatusAccepted {
		return ""
	}
	targets, _ := out["targets"].([]any)
	first := ""
	for _, t := range targets {
		m, _ := t.(map[string]any)
		n, _ := m["name"].(string)
		if first == "" {
			first = n
		}
		if p, _ := m["path"].(string); p != "" {
			if len(f.paths[n]) == 0 {
				f.names = append(f.names, n)
			}
			if _, seen := f.blob[p]; !seen {
				f.order = append(f.order, p)
				f.paths[n] = append(f.paths[n], p)
			}
			f.blob[p] = etag
		}
	}
	return first
}

// changed records the blob of a later write of decision name.
func (f *written) changed(name, etag string) {
	for _, p := range f.paths[name] {
		f.blob[p] = etag
	}
}

// refusalIs checks the answer of a refused write: its status, its error
// code and the start of its sentence.
func refusalIs(ev Evidence, status int, out map[string]any, err error, wantStatus int, code, sentence string) error {
	ev["status"], ev["error"], ev["message"] = status, out["error"], out["message"]
	msg, _ := out["message"].(string)
	if err == nil && (status != wantStatus || out["error"] != code || !strings.HasPrefix(msg, sentence)) {
		err = fmt.Errorf("HTTP %d %v, want %d %s with the sentence %q", status, out, wantStatus, code, sentence)
	}
	return err
}

func (c remediationCheckT) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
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
	var cluster, image, name string
	files := &written{blob: map[string]string{}, paths: map[string][]string{}}
	var waived0 int
	var viewer *api.Client
	var due time.Time
	created := false
	request := func(dueAt *time.Time) map[string]any {
		body := map[string]any{"decision": "remediate", "organization": "",
			"target": map[string]string{"check": decisionsCheck, "namespace": ns, "kind": "Deployment", "name": complianceSeed},
			"reason": map[string]string{"code": "remediation", "text": "Gate check " + remediationID + " asks for a second replica of its seed."}}
		if dueAt != nil {
			body["dueAt"] = dueAt.UTC().Format(time.RFC3339)
		}
		return body
	}
	// state waits for frames until the request is listed in state want and
	// the seed's finding is result ("" : the seed has no finding).
	state := func(ev Evidence, wait time.Duration, want, result string) error {
		n, err := onFrames(frames, wait, true, func(string) (bool, string, error) {
			listed, err := listedRequests(ctx, cc.API, base, ns)
			if err != nil {
				return false, "", err
			}
			r, err := seedFinding(ctx, cc.API, base, cluster, ns)
			ev["state"], ev["result"] = listed[name], r
			return err == nil && listed[name] == want && r == result, fmt.Sprintf("the request is %q and the seed's %s %q", listed[name], decisionsCheck, r), err
		})
		ev["frames_read"] = n
		return err
	}
	// The deferred steps: they run whatever step failed.
	defer func() {
		if created {
			checkStep(rec, remediationID, 12, "the namespace of the seed is deleted", func(Evidence) error {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
				defer cancel()
				_, err := c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
				return err
			})
		}
		if len(files.order) > 0 {
			checkStep(rec, remediationID, 13, "the decision file is removed from the policy folder of every region, in one commit", func(ev Evidence) error {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
				defer cancel()
				deletes := make([]map[string]string, 0, len(files.order))
				for _, p := range files.order {
					deletes = append(deletes, map[string]string{"operation": "delete", "path": p, "sha": files.blob[p]})
				}
				body, err := json.Marshal(map[string]any{"branch": "main", "files": deletes, "message": "Remove remediation request " + strings.Join(files.names, ", ") + " of gate check " + remediationID + "\n\nDecision: " + strings.Join(files.names, ", ")})
				if err != nil {
					return err
				}
				out, err := c.kubectl(region, cleanup, bytes.NewReader(body), "-n", "catalyst-system", "exec", "-i", "deploy/catalyst-api", "--", "sh", "-c", decisionsRemove)
				ev["paths"], ev["status"] = files.order, strings.TrimSpace(string(out))
				if err == nil && strings.TrimSpace(string(out)) != "201" {
					err = fmt.Errorf("the Git host answers %s, want 201", out)
				}
				return err
			})
		}
	}()

	ok := checkStep(rec, remediationID, 1, "the seed "+complianceSeed+" is applied in region "+region.ID+" and fails "+decisionsCheck, func(ev Evidence) error {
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
			r, err := seedFinding(ctx, cc.API, base, cluster, ns)
			return r == "fail", "the seed's " + decisionsCheck + " is " + fmt.Sprintf("%q", r), err
		})
		ev["frames_read"] = n
		if err == nil {
			waived0, err = waivedCount(ctx, cc.API, base)
			ev["waived_before"] = waived0
		}
		return err
	})
	ok = ok && checkStep(rec, remediationID, 2, "a session of tier viewer is minted (POST /api/v1/auth/test-session)", func(ev Evidence) error {
		status, out, _, err := post(ctx, cc.API, "/api/v1/auth/test-session?tier=viewer", map[string]string{"email": "qa-test-cmp-g12-" + run + "@openova.io"})
		if err != nil {
			return err
		}
		token, _ := out["token"].(string)
		ev["status"] = status
		if status != http.StatusOK || token == "" {
			return fmt.Errorf("HTTP %d and no token: the Sovereign does not mint a second user (CATALYST_TEST_SESSION_ENABLED)", status)
		}
		viewer = api.New(cc.API.Base, token)
		viewer.HTTP = cc.API.HTTP
		return nil
	})
	ok = ok && checkStep(rec, remediationID, 3, "a request without dueAt answers 400 with its sentence", func(ev Evidence) error {
		status, out, etag, err := post(ctx, cc.API, base+"/decisions", request(nil))
		files.keep(status, out, etag)
		return refusalIs(ev, status, out, err, http.StatusBadRequest, "invalid-parameter", "a remediation request needs dueAt")
	})
	ok = ok && checkStep(rec, remediationID, 4, "a request due a minute ago answers 400 with the time of the server's clock", func(ev Evidence) error {
		past := time.Now().Add(-time.Minute)
		status, out, etag, err := post(ctx, cc.API, base+"/decisions", request(&past))
		files.keep(status, out, etag)
		return refusalIs(ev, status, out, err, http.StatusBadRequest, "invalid-parameter", "dueAt is later than now (")
	})
	ok = ok && checkStep(rec, remediationID, 5, "the viewer's request answers 403 not-requester", func(ev Evidence) error {
		later := time.Now().Add(c.due)
		status, out, etag, err := post(ctx, viewer, base+"/decisions", request(&later))
		files.keep(status, out, etag)
		return refusalIs(ev, status, out, err, http.StatusForbidden, "not-requester", "a fix is requested by")
	})
	ok = ok && checkStep(rec, remediationID, 6, "the run's session requests a fix of "+decisionsCheck+" for the seed, due 3 minutes later (POST .../decisions)", func(ev Evidence) error {
		due = time.Now().Add(c.due).UTC().Truncate(time.Second)
		status, out, etag, err := post(ctx, cc.API, base+"/decisions", request(&due))
		if err != nil {
			return err
		}
		name = files.keep(status, out, etag)
		ev["status"], ev["decision"], ev["dueAt"] = status, name, due.Format(time.RFC3339)
		if status != http.StatusAccepted || name == "" {
			return fmt.Errorf("HTTP %d %v, want 202 naming the decision", status, out)
		}
		return nil
	})
	ok = ok && checkStep(rec, remediationID, 7, "the request is listed open, the only decision of the seed's namespace, while the seed's finding stays fail and the waived count is the same", func(ev Evidence) error {
		n, err := onFrames(frames, c.wait, true, func(string) (bool, string, error) {
			listed, err := listedRequests(ctx, cc.API, base, ns)
			if err != nil || listed[name] == "" {
				return false, "the request is not listed yet", err
			}
			ev["listed"] = listed
			switch {
			case len(listed) != 1:
				return false, "", fmt.Errorf("the namespace %s has the decisions %v, want the request %s only: a refused request was written", ns, listed, name)
			case listed[name] != "open":
				return false, "", fmt.Errorf("the request is %s before its dueAt %s, want open", listed[name], due.Format(time.RFC3339))
			}
			r, err := seedFinding(ctx, cc.API, base, cluster, ns)
			if err == nil && r != "fail" {
				err = fmt.Errorf("the seed's %s is %s while a fix is requested, want fail: a remediation request changes no result", decisionsCheck, r)
			}
			if err == nil {
				w, werr := waivedCount(ctx, cc.API, base)
				ev["waived_after"] = w
				if err = werr; err == nil && w != waived0 {
					err = fmt.Errorf("the waived count of %s is %d, was %d: a remediation request changes no result", decisionsCheck, w, waived0)
				}
			}
			return err == nil, "", err
		})
		ev["frames_read"] = n
		return err
	})
	ok = ok && checkStep(rec, remediationID, 8, "from dueAt on the request is overdue by the clock of catalyst-api, by push, and the finding still fails", func(ev Evidence) error {
		err := state(ev, time.Until(due)+c.wait, "overdue", "fail")
		ev["after_due"] = time.Since(due).Round(time.Second).String()
		return err
	})
	ok = ok && checkStep(rec, remediationID, 9, "the seed is deleted: within 120 seconds the request is resolved, its finding measured gone in region "+region.ID, func(ev Evidence) error {
		if _, err := c.kubectl(region, ctx, nil, "-n", ns, "delete", "deployment", complianceSeed, "--ignore-not-found"); err != nil {
			return err
		}
		return state(ev, c.wait, "resolved", "")
	})
	ok = ok && checkStep(rec, remediationID, 10, "the seed is applied again: within 120 seconds the same request is overdue again and the finding fails", func(ev Evidence) error {
		if _, err := c.kubectl(region, ctx, strings.NewReader(fmt.Sprintf(seedManifest, ns, image)), "-n", ns, "apply", "-f", "-"); err != nil {
			return err
		}
		return state(ev, c.wait, "overdue", "fail")
	})
	if ok {
		checkStep(rec, remediationID, 11, "the run's session resolves the request by hand with a reason (POST .../revocation): it is listed resolved while the finding still fails", func(ev Evidence) error {
			status, out, etag, err := post(ctx, cc.API, base+"/decisions/"+url.PathEscape(name)+"/revocation", map[string]string{"note": "Gate check " + remediationID + " resolves its request by hand."})
			if err != nil {
				return err
			}
			ev["status"] = status
			if status != http.StatusAccepted {
				return fmt.Errorf("HTTP %d %v, want 202", status, out)
			}
			files.changed(name, etag)
			return state(ev, c.wait, "resolved", "fail")
		})
	}
	return nil
}

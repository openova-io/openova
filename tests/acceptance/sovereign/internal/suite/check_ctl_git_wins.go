package suite

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CTL-G03, Git wins: journey J7 (CTL-162). An Application deleted
// directly with break-glass is back within 60 seconds of "reconcile now",
// with the same spec.
//
// The check makes its own Application as check CTL-G02 does
// (ctl-gitwins-<run>, through POST /catalyst/v1/apps/instances) and records
// the SHA-256 of the canonical JSON of its live spec. It gives the object the
// break-glass reason annotation of the intent lock and deletes it directly
// in the first region of the run with the group catalyst:break-glass
// (kubectl delete with impersonation), and waits until it is gone: the
// application-controller releases its finalizer last. It then asks for
// "reconcile" on the Organization's intent Kustomization
// flux-system/catalyst-tenant-<org>-intent through the reconciler-action
// route POST /api/v1/deployments/{id}/reconcilers/Kustomization/flux-system/
// catalyst-tenant-<org>-intent/reconcile, and watches with kubectl wait
// until the object exists again. It passes when it is back within 60
// seconds of the request and its spec has the digest it had before. The
// Application is deleted through the API at the end, whatever the result.
const gitWinsID = "CTL-G03"

const (
	gitWinsLimit  = 60 * time.Second // the object must be back within it
	gitWinsGone   = 5 * time.Minute  // the most the check waits for the delete to finish
	gitWinsGroup  = "catalyst:break-glass"
	gitWinsReason = "catalyst.openova.io/break-glass-reason"
)

type gitWinsCheck struct {
	kubectl kubectlFunc
	now     func() time.Time
}

func init() { RegisterCheck(gitWinsCheck{kubectl: kube.Region.Run, now: time.Now}) }

func (gitWinsCheck) ID() string { return gitWinsID }

func (c gitWinsCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	r, err := newIntentRun(cc, c.kubectl, "ctl-gitwins-")
	if err != nil {
		return err
	}
	defer r.remove(ctx, rec, gitWinsID, 3)
	var before string
	if !checkStep(rec, gitWinsID, 1, "an Application created through POST /catalyst/v1/apps/instances is applied from Git", func(ev Evidence) error {
		if err := r.create(ctx, ev); err != nil {
			return err
		}
		live, err := r.liveSpec(ctx)
		before = digest(live)
		ev["spec_sha256"] = before
		return err
	}) {
		return nil
	}
	checkStep(rec, gitWinsID, 2, "deleted directly with break-glass, the Application is back within 60 seconds of reconcile on its intent Kustomization, with the same spec", func(ev Evidence) error {
		return c.deleteAndReconcile(ctx, r, before, ev)
	})
	return nil
}

func (c gitWinsCheck) deleteAndReconcile(ctx context.Context, r *intentRun, before string, ev Evidence) error {
	reason := "CTL-G03 proves that Git wins over a direct delete (" + r.name + ")"
	if _, err := c.kubectl(r.region, ctx, nil, "-n", r.org, "annotate", "application/"+r.name, gitWinsReason+"="+reason, "--overwrite"); err != nil {
		return fmt.Errorf("give Application %s/%s the break-glass reason: %w", r.org, r.name, err)
	}
	if _, err := c.kubectl(r.region, ctx, nil, "-n", r.org, "delete", "application/"+r.name,
		"--as=ctl-g03-break-glass", "--as-group=system:masters", "--as-group="+gitWinsGroup,
		"--timeout="+strconv.Itoa(int(gitWinsGone.Seconds()))+"s"); err != nil {
		return fmt.Errorf("delete Application %s/%s with break-glass: %w", r.org, r.name, err)
	}
	ks := "catalyst-tenant-" + r.org + "-intent"
	path := "/api/v1/deployments/" + url.PathEscape(r.dep) + "/reconcilers/Kustomization/flux-system/" + url.PathEscape(ks) + "/reconcile"
	ev["kustomization"] = "flux-system/" + ks
	asked := c.now()
	res, err := r.api.Do(ctx, http.MethodPost, path, nil)
	if err != nil {
		return err
	}
	ev["reconcile_http"] = res.Status
	if res.Status != http.StatusOK {
		return fmt.Errorf("POST %s: HTTP %d (want 200): %s", path, res.Status, api.Snippet(res.Body))
	}
	if _, err := c.kubectl(r.region, ctx, nil, "-n", r.org, "wait", "--for=create", "application/"+r.name,
		"--timeout="+strconv.Itoa(int(gitWinsLimit.Seconds()))+"s"); err != nil {
		return fmt.Errorf("the Application %s/%s is not back within %v of the reconcile: %w", r.org, r.name, gitWinsLimit, err)
	}
	back := c.now().Sub(asked)
	ev["back_after_seconds"] = back.Seconds()
	if back > gitWinsLimit {
		return fmt.Errorf("the Application %s/%s came back %.1f s after the reconcile, not within %v", r.org, r.name, back.Seconds(), gitWinsLimit)
	}
	live, err := r.liveSpec(ctx)
	if err != nil {
		return err
	}
	after := digest(live)
	ev["spec_sha256_before"], ev["spec_sha256_after"] = before, after
	if after != before {
		return fmt.Errorf("the Application %s/%s came back with spec %s (SHA-256 %s); before the delete its spec had SHA-256 %s", r.org, r.name, live, after, before)
	}
	return nil
}

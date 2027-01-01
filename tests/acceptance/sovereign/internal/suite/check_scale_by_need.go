package suite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
)

// Steps 7 to 10 of check SOV-G10: a pool with bounds (ADR-0068), which the
// region's node autoscaler sizes. They run where the route says that the pack's
// pools take bounds, whatever steps 2 to 6 did, on a pool of their own.
//
// The pool begins with no node, so its first machine starts from what the tags of
// its group say about a node that does not exist yet. The load is a Deployment of
// one Pod, then of two, that ask for a node of the pool and refuse to share one,
// so one node never holds both. A Pod needs only to be placed: whether its
// container runs is not judged. Between the commit of step
// 7 and the end of step 9 the check commits nothing, and at the end the pool's
// file still says what step 7 wrote: the count moved with no hand.
//
// The autoscaler removes a node ten minutes after it stands empty, and not
// within ten minutes of an addition: the wait of step 9 is that of CLD-G04.
const (
	scaleByNeedLoad      = "scale-by-need"
	scaleByNeedMin       = 0
	scaleByNeedMax       = 2
	scaleByNeedVariables = "/platform/root/sovereign-variables.yaml"
)

// scaleByNeedManifest is the load, of the name, namespace, image and pool %q.
const scaleByNeedManifest = `{"apiVersion": "apps/v1", "kind": "Deployment",
  "metadata": {"name": %q, "namespace": %q, "labels": {
    "app.kubernetes.io/managed-by": "flux", "kustomize.toolkit.fluxcd.io/name": "scale-gate"}},
  "spec": {"replicas": 1, "selector": {"matchLabels": {"app": "scale-by-need"}}, "template": {
    "metadata": {"labels": {"app": "scale-by-need", "policy.cilium.io/enforced": "true"}},
    "spec": {"nodeSelector": {"` + cldG04PoolLabel + `": %q},
      "affinity": {"podAntiAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": [
        {"topologyKey": "kubernetes.io/hostname", "labelSelector": {"matchLabels": {"app": "scale-by-need"}}}]}},
      "containers": [{"name": "main", "image": %q,
        "livenessProbe": {"tcpSocket": {"port": 8080}}, "readinessProbe": {"tcpSocket": {"port": 8080}},
        "resources": {"requests": {"cpu": "10m", "memory": "16Mi"}}}]}}}}`

// byNeed runs steps 7 to 10.
func (w *scaleByCommitWalk) byNeed(ctx context.Context, rec StepRecorder, skip func(from, to, after int)) {
	w.pool.name += "-b"
	w.pool.path = strings.TrimSuffix(w.pool.path, ".yaml") + "-b.yaml"
	ns := "acceptance-" + w.pool.name
	created := false
	ok := checkStep(rec, scaleByCommitID, 7, scaleByCommitSteps[7], func(ev Evidence) error {
		ev["pool"], ev["path"] = w.pool.name, w.pool.path
		if err := w.bound(ctx, scaleByNeedMin, scaleByNeedMin, scaleByNeedMax, true, ev); err != nil {
			return err
		}
		return w.sized(ctx, scaleByNeedMin, ev)
	})
	steps := map[int]func(ev Evidence) error{
		8: func(ev Evidence) error {
			image, err := w.g.kubectl(w.region, ctx, nil, "-n", complianceEngine, "get", "deploy", "-o", "jsonpath={.items[0].spec.template.spec.containers[0].image}")
			if err != nil {
				return err
			}
			if len(image) == 0 {
				return errors.New("namespace " + complianceEngine + " has no Deployment: the load has no image")
			}
			ev["namespace"] = ns
			if _, err := w.g.kubectl(w.region, ctx, nil, "create", "namespace", ns); err != nil {
				return err
			}
			created = true
			load := fmt.Sprintf(scaleByNeedManifest, scaleByNeedLoad, ns, w.pool.name, strings.TrimSpace(string(image)))
			if _, err := w.g.kubectl(w.region, ctx, strings.NewReader(load), "-n", ns, "apply", "-f", "-"); err != nil {
				return err
			}
			if err := w.sized(ctx, 1, ev); err != nil {
				return err
			}
			ev["after_first"] = ev["after"]
			if _, err := w.g.kubectl(w.region, ctx, nil, "-n", ns, "scale", "deployment", scaleByNeedLoad, fmt.Sprintf("--replicas=%d", scaleByNeedMax)); err != nil {
				return err
			}
			return w.sized(ctx, scaleByNeedMax, ev)
		},
		9: func(ev Evidence) error {
			if _, err := w.g.kubectl(w.region, ctx, nil, "-n", ns, "delete", "deployment", scaleByNeedLoad); err != nil {
				return err
			}
			if err := w.sized(ctx, scaleByNeedMin, ev); err != nil {
				return err
			}
			return w.stands(ctx, scaleByNeedMin, scaleByNeedMin, scaleByNeedMax)
		},
	}
	for n := 8; n <= 9; n++ {
		if !ok {
			skip(n, 9, n-1)
			break
		}
		ok = checkStep(rec, scaleByCommitID, n, scaleByCommitSteps[n], steps[n])
	}
	// Step 10 runs whatever steps 7 to 9 did: step 7 may have committed.
	checkStep(rec, scaleByCommitID, 10, scaleByCommitSteps[10], func(ev Evidence) error {
		var left error
		if created {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_, left = w.g.kubectl(w.region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
		}
		return errors.Join(left, w.unbound(ctx, ev))
	})
}

// bound sets the pool's count and bounds through the route and checks the
// answer and the pool the route lists next. The commit holds the pool's file
// and, where it turns the autoscaler on, the region's variables document.
func (w *scaleByCommitWalk) bound(ctx context.Context, replicas, smallest, largest int, add bool, ev Evidence) error {
	body := map[string]any{"replicas": replicas, "minReplicas": smallest, "maxReplicas": largest}
	if add {
		body["flavor"] = w.pool.flavor
	}
	res, err := w.api.Do(ctx, http.MethodPut, w.path(), body)
	if err != nil {
		return err
	}
	ev["status"] = res.Status
	if res.Status != http.StatusAccepted {
		return fmt.Errorf("PUT %s with %d replicas between %d and %d answered HTTP %d %s; want 202", w.path(), replicas, smallest, largest, res.Status, api.Snippet(res.Body))
	}
	var out struct {
		Commit string   `json:"commit"`
		Paths  []string `json:"paths"`
	}
	if err := res.JSON(&out); err != nil {
		return err
	}
	ev["commit"], ev["paths"] = out.Commit, out.Paths
	variables := "clusters/" + w.pool.fqdn + "/regions/" + w.pool.regionID + scaleByNeedVariables
	if !commitSHA.MatchString(out.Commit) || (!slices.Equal(out.Paths, []string{w.pool.path}) && !slices.Equal(out.Paths, []string{w.pool.path, variables})) {
		return fmt.Errorf("PUT %s answered the commit %q of the files %q; want a commit of %s, with or without %s", w.path(), out.Commit, out.Paths, w.pool.path, variables)
	}
	return w.stands(ctx, replicas, smallest, largest)
}

// stands checks that the pool's file holds the count and the bounds.
func (w *scaleByCommitWalk) stands(ctx context.Context, replicas, smallest, largest int) error {
	p, err := w.listed(ctx)
	if err != nil {
		return err
	}
	if p == nil || p.Path != w.pool.path || p.Replicas != replicas || p.Min == nil || *p.Min != smallest || p.Max == nil || *p.Max != largest || p.Error != "" {
		return fmt.Errorf("the route lists %s%s; want the pool %s at %s, %d replicas between %d and %d", scaleByCommitShow(p), scaleByNeedBounds(p), w.pool.name, w.pool.path, replicas, smallest, largest)
	}
	return nil
}

// scaleByNeedBounds describes the bounds of a pool the route lists.
func scaleByNeedBounds(p *scaleByCommitPool) string {
	if p == nil || p.Min == nil || p.Max == nil {
		return " without bounds"
	}
	return fmt.Sprintf(" between %d and %d", *p.Min, *p.Max)
}

// sized waits until the pool has want nodes, all Ready, the NodePool and its
// Workspace Synced and Ready. The status of a pool with bounds names no node:
// its machines come and go between two plans of the Workspace.
func (w *scaleByCommitWalk) sized(ctx context.Context, want int, ev Evidence) error {
	start, failed := time.Now(), 0
	last, err := poll(ctx, w.g.wait, w.g.interval, func() (bool, string, error) {
		np, ws, nodes, err := w.g.observe(ctx, w.region, w.pool.name)
		if err != nil {
			failed++
			return false, "a read failed: " + err.Error(), nil
		}
		pool, ready := []cldG04Node{}, 0
		for _, n := range nodes {
			if n.pool != w.pool.name {
				continue
			}
			pool = append(pool, n)
			if n.ready {
				ready++
			}
		}
		detail, _ := cldG04State(w.pool.name, np, ws, pool, want, "")
		_, npOK := cldG04Conditions(np)
		_, wsOK := cldG04Conditions(ws)
		return npOK && wsOK && len(pool) == want && ready == want, detail, nil
	})
	ev["after"], ev["observed"], ev["failed_reads"] = time.Since(start).Round(time.Second).String(), last, failed
	return err
}

// unbound removes the pool: its count and bounds set to zero when they are
// not, the file removed through the route, and the wait until all is gone.
func (w *scaleByCommitWalk) unbound(ctx context.Context, ev Evidence) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cldG04Cleanup)
	defer cancel()
	p, err := w.listed(cleanup)
	if err != nil {
		return err
	}
	if p != nil && p.Max != nil && *p.Max != 0 {
		if err := w.bound(cleanup, 0, 0, 0, false, ev); err != nil {
			return err
		}
	}
	return w.remove(ctx, ev)
}

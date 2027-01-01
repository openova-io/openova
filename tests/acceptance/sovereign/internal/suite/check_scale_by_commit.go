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
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G10, node scaling by Git commit (SOV-710; contract C4,
// docs/contracts/C4-git-layout-and-commit-library.md, section 2.1; the routes
// of docs/contracts/C9-mutating-routes.yaml).
//
// Where CLD-G04 commits a pool's file itself, this check drives the console
// route of catalyst-api a sovereign-admin uses: GET /api/v1/sovereign/pools
// lists the pools of the fleet repository; PUT
// /api/v1/sovereign/pools/{region}/{name} adds a pool or sets its count with
// one commit of the whole file to the region's folder; DELETE removes the
// file with one commit, and refuses while the file still counts replicas.
// The Kustomization sovereign-region applies the folder and the pack's
// Composition makes of the pool a unit Workspace, as for CLD-G04. The pools
// run in the primary region, so the walk runs in the first region of the run.
// The waits are those of CLD-G04. Step 6 runs whenever step 1 passed: a
// failed walk leaves no pool. Where the pack's pools take bounds (the route says
// so), steps 7 to 10 follow, on a pool of their own: check_scale_by_need.go.
const scaleByCommitID = "SOV-G10"

const (
	scaleByCommitRoute   = "/api/v1/sovereign/pools"
	scaleByCommitManaged = "app.kubernetes.io/managed-by"
	scaleByCommitFlux    = "kustomize.toolkit.fluxcd.io/name" // the label Flux puts on what a Kustomization applies
	scaleByCommitChange  = "catalyst.openova.io/change-id"
)

// scaleByCommitSteps are the names of the steps, by number.
var scaleByCommitSteps = [...]string{
	1:  "the inputs of a pool added through the console route in the primary region: the route's pack and primary region, the region folder the Kustomization sovereign-region applies, a flavor and a free pool name",
	2:  "the route adds a pool of one replica with one commit to the region folder's platform/infrastructure/nodepools: one Ready node, the NodePool applied by the Kustomization sovereign-region, labelled managed-by flux, with the change identifier of the commit",
	3:  "the route scales the pool to two replicas with a second commit: two Ready nodes, the node of step 2 one of them, the NodePool with a new change identifier",
	4:  "the route refuses to remove a pool that still counts replicas: 409 pool-not-empty, the pool's file unchanged",
	5:  "the route scales the pool to zero replicas: the NodePool and its Workspace stay Synced and Ready, with no node",
	6:  "the route removes the pool's file with a commit: the NodePool, its Workspace and every node of the pool are gone, and the route lists the pool no more",
	7:  "where the pack's pools take bounds, the route adds a pool of no replica with the bounds 0 and 2 with one commit: the NodePool and its Workspace Synced and Ready, with no node",
	8:  "a load of one Pod takes the pool from no node to one Ready node, and a second Pod that refuses the first one's node takes it to two, with no commit",
	9:  "the load deleted, the pool goes back to no node, with no commit",
	10: "the namespace of the load is deleted, the route sets the bounds to zero and, once the pool has no node, removes its file: the NodePool, its Workspace and every node of the pool are gone",
}

type scaleByCommitCheck struct {
	kubectl  kubectlFunc
	wait     time.Duration // the longest wait for the pool to reach a state
	interval time.Duration // between two reads of the pool
	now      func() time.Time
}

func init() {
	RegisterCheck(scaleByCommitCheck{kubectl: kube.Region.Run, wait: cldG04Wait, interval: cldG04Interval, now: time.Now})
}

func (scaleByCommitCheck) ID() string { return scaleByCommitID }

// scaleByCommitPool is a pool as the route lists it.
type scaleByCommitPool struct {
	Region   string `json:"region"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	Flavor   string `json:"flavor"`
	Zone     string `json:"zone"`
	Replicas int    `json:"replicas"`
	Min      *int   `json:"minReplicas"`
	Max      *int   `json:"maxReplicas"`
	Error    string `json:"error"`
}

// scaleByCommitList is the answer of GET /api/v1/sovereign/pools.
type scaleByCommitList struct {
	Pack       string              `json:"pack"`
	Regions    []string            `json:"regions"`
	Primary    string              `json:"primary"`
	FlavorRule string              `json:"flavorRule"`
	Flavors    []string            `json:"flavors"`
	Bounds     bool                `json:"bounds"` // the pack's pools take bounds
	Pools      []scaleByCommitPool `json:"pools"`
}

// scaleByCommitWalk is one walk: the console client, the primary region and
// the pool of the walk (its name and path; await reads the name).
type scaleByCommitWalk struct {
	g      cldG04Check
	api    *api.Client
	region kube.Region
	pool   cldG04Pool
	bounds bool // the pack's pools take bounds
}

func (c scaleByCommitCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	switch {
	case len(cc.Regions) == 0:
		return errors.New("the run has no region")
	case cc.API == nil || cc.API.Base == "":
		return errors.New("the run has no console session to call the node pool routes of catalyst-api with")
	}
	w := &scaleByCommitWalk{g: cldG04Check{kubectl: c.kubectl, wait: c.wait, interval: c.interval}, api: cc.API, region: cc.Regions[0]}
	skip := func(from, to, after int) {
		for n := from; n <= to; n++ {
			rec.Skip(fmt.Sprintf("%s.%d", scaleByCommitID, n), scaleByCommitSteps[n], fmt.Sprintf("step %d must pass first", after))
		}
	}
	if !checkStep(rec, scaleByCommitID, 1, scaleByCommitSteps[1], func(ev Evidence) error { return w.inputs(ctx, c.now(), ev) }) {
		skip(2, 6, 1)
		return nil
	}
	// first is the uid of the node of step 2, change the change identifier
	// the NodePool carried after the last step.
	first, change := "", ""
	ok := checkStep(rec, scaleByCommitID, 2, scaleByCommitSteps[2], func(ev Evidence) (err error) {
		if err = w.set(ctx, 1, true, ev); err != nil {
			return err
		}
		pool, err := w.g.await(ctx, w.region, w.pool, 1, "", ev)
		if err != nil {
			return err
		}
		first, ev["node"] = pool[0].uid, pool[0].name
		change, err = w.applied(ctx, "", ev)
		return err
	})
	steps := []func(ev Evidence) error{
		3: func(ev Evidence) (err error) {
			if err = w.set(ctx, 2, false, ev); err != nil {
				return err
			}
			if _, err = w.g.await(ctx, w.region, w.pool, 2, first, ev); err != nil {
				return err
			}
			change, err = w.applied(ctx, change, ev)
			return err
		},
		4: func(ev Evidence) error { return w.refused(ctx, 2, ev) },
		5: func(ev Evidence) error {
			if err := w.set(ctx, 0, false, ev); err != nil {
				return err
			}
			return w.empty(ctx, ev)
		},
	}
	for n := 3; n <= 5; n++ {
		if !ok {
			skip(n, 5, n-1)
			break
		}
		ok = checkStep(rec, scaleByCommitID, n, scaleByCommitSteps[n], steps[n])
	}
	// Step 6 runs whatever steps 2 to 5 did: step 2 may have committed.
	checkStep(rec, scaleByCommitID, 6, scaleByCommitSteps[6], func(ev Evidence) error { return w.remove(ctx, ev) })
	if w.bounds {
		w.byNeed(ctx, rec, skip)
	}
	return nil
}

// inputs is step 1.
func (w *scaleByCommitWalk) inputs(ctx context.Context, now time.Time, ev Evidence) error {
	var l scaleByCommitList
	if _, err := w.api.Get(ctx, scaleByCommitRoute, &l); err != nil {
		return err
	}
	w.bounds = l.Bounds
	ev["pack"], ev["primary"], ev["regions"], ev["bounds"] = l.Pack, l.Primary, l.Regions, l.Bounds
	if l.FlavorRule == "" {
		return fmt.Errorf("the route offers no node pool for the pack %q: it names no flavor rule", l.Pack)
	}
	ks, err := w.g.object(ctx, w.region, "get", cldG04Kustom, "sovereign-region", "-n", "flux-system", "-o", "json")
	if err != nil {
		return err
	}
	folder := ks.Str("spec", "path")
	m := cldG04Folder.FindStringSubmatch(folder)
	if m == nil {
		return fmt.Errorf("the Kustomization flux-system/sovereign-region applies %q, want ./clusters/<fqdn>/regions/<region-id>", folder)
	}
	w.pool.fqdn, w.pool.regionID = m[1], m[2]
	if l.Primary != w.pool.regionID || !slices.Contains(l.Regions, w.pool.regionID) {
		return fmt.Errorf("the route names the primary region %q of the regions %q; the first region of the run applies the folder of the region %s", l.Primary, l.Regions, w.pool.regionID)
	}
	if w.pool.flavor, err = w.flavor(ctx, l); err != nil {
		return err
	}
	w.pool.name = scaleByCommitName(NewRunID(now))
	w.pool.path = "clusters/" + w.pool.fqdn + "/regions/" + w.pool.regionID + "/platform/infrastructure/nodepools/" + w.pool.name + ".yaml"
	ev["region_id"], ev["flavor"], ev["pool"], ev["path"] = w.pool.regionID, w.pool.flavor, w.pool.name, w.pool.path
	ws, err := w.g.object(ctx, w.region, "get", cldG04Workspaces, w.pool.name, "-n", cldG04NS, "--ignore-not-found", "-o", "json")
	if err != nil {
		return err
	}
	if err := cldG04Free(w.pool.name, ws); err != nil {
		return err
	}
	p, err := w.listed(ctx)
	if err == nil && p != nil {
		err = fmt.Errorf("the route lists the pool %s of the region %s already, at %s", w.pool.name, w.pool.regionID, p.Path)
	}
	return err
}

// flavor is the flavor of the walk's pool: the first the pack offers, else
// the flavor of the bootstrap workers of the region (cldG04WorkerFlavor),
// which the pack's rule takes.
func (w *scaleByCommitWalk) flavor(ctx context.Context, l scaleByCommitList) (string, error) {
	if len(l.Flavors) > 0 {
		return l.Flavors[0], nil
	}
	facts, err := w.g.document(ctx, w.region, "infrastructure-facts", "facts.auto.tfvars.json")
	if err != nil {
		return "", err
	}
	code, _ := facts["region_code"].(string)
	if code == "" {
		return "", errors.New("the facts of ConfigMap catalyst-infra/infrastructure-facts have no region_code")
	}
	inputs, err := w.g.document(ctx, w.region, "sovereign-base-inputs", "inputs.auto.tfvars.json")
	if err != nil {
		return "", err
	}
	return cldG04WorkerFlavor(inputs, code)
}

// scaleByCommitName is the pool's name for a run identifier: the time and the
// random part of it, at most 20 characters, as the route's name rule.
func scaleByCommitName(runID string) string {
	id := strings.ToLower(runID) // 20060102t150405z-abcd
	return "s10-" + id[9:15] + "-" + id[17:]
}

// path is the route of the walk's pool.
func (w *scaleByCommitWalk) path() string {
	return scaleByCommitRoute + "/" + w.pool.regionID + "/" + w.pool.name
}

// listed is the walk's pool as the route lists it; nil when it lists none.
func (w *scaleByCommitWalk) listed(ctx context.Context) (*scaleByCommitPool, error) {
	var l scaleByCommitList
	if _, err := w.api.Get(ctx, scaleByCommitRoute, &l); err != nil {
		return nil, err
	}
	for i, p := range l.Pools {
		if p.Region == w.pool.regionID && p.Name == w.pool.name {
			return &l.Pools[i], nil
		}
	}
	return nil, nil
}

// set sets the pool's count through the route, with the pool's flavor when it
// adds the pool, and checks the answer and the pool the route lists next.
func (w *scaleByCommitWalk) set(ctx context.Context, replicas int, add bool, ev Evidence) error {
	body := map[string]any{"replicas": replicas}
	if add {
		body["flavor"] = w.pool.flavor
	}
	res, err := w.api.Do(ctx, http.MethodPut, w.path(), body)
	if err != nil {
		return err
	}
	var out struct {
		Commit string   `json:"commit"`
		Paths  []string `json:"paths"`
	}
	ev["status"] = res.Status
	if res.Status != http.StatusAccepted {
		return fmt.Errorf("PUT %s with %d replicas answered HTTP %d %s; want 202", w.path(), replicas, res.Status, api.Snippet(res.Body))
	}
	if err := res.JSON(&out); err != nil {
		return err
	}
	ev["commit"], ev["paths"] = out.Commit, out.Paths
	if !commitSHA.MatchString(out.Commit) || !slices.Equal(out.Paths, []string{w.pool.path}) {
		return fmt.Errorf("PUT %s answered the commit %q of the files %q; want a commit of %s alone", w.path(), out.Commit, out.Paths, w.pool.path)
	}
	p, err := w.listed(ctx)
	if err != nil {
		return err
	}
	if p == nil || p.Path != w.pool.path || p.Replicas != replicas || p.Flavor != w.pool.flavor || p.Error != "" {
		return fmt.Errorf("after the commit the route lists %s; want the pool %s at %s, %d replicas of %s", scaleByCommitShow(p), w.pool.name, w.pool.path, replicas, w.pool.flavor)
	}
	return nil
}

// scaleByCommitShow describes a pool the route lists.
func scaleByCommitShow(p *scaleByCommitPool) string {
	if p == nil {
		return "no such pool"
	}
	s := fmt.Sprintf("the pool %s at %s, %d replicas of %q", p.Name, p.Path, p.Replicas, p.Flavor)
	if p.Error != "" {
		s += ", unreadable: " + p.Error
	}
	return s
}

// applied reads the NodePool: Flux applied it from the region folder, with the
// label managed-by flux and a change identifier other than before. It returns
// that change identifier.
func (w *scaleByCommitWalk) applied(ctx context.Context, before string, ev Evidence) (string, error) {
	// Without --ignore-not-found: kubectl answers an absent NodePool with its
	// NotFound error.
	np, err := w.g.object(ctx, w.region, "get", cldG04Pools, w.pool.name, "-n", cldG04NS, "-o", "json")
	if err != nil {
		return "", err
	}
	managed, flux := np.Str("metadata", "labels", scaleByCommitManaged), np.Str("metadata", "labels", scaleByCommitFlux)
	change := np.Str("metadata", "annotations", scaleByCommitChange)
	ev["change_id"] = change
	switch {
	case managed != "flux" || flux != "sovereign-region":
		return change, fmt.Errorf("the NodePool %s/%s has the labels %s=%q and %s=%q; want flux and sovereign-region: the Kustomization sovereign-region applies the region folder", cldG04NS, w.pool.name, scaleByCommitManaged, managed, scaleByCommitFlux, flux)
	case change == "":
		return change, fmt.Errorf("the NodePool %s/%s has no annotation %s", cldG04NS, w.pool.name, scaleByCommitChange)
	case change == before:
		return change, fmt.Errorf("the NodePool %s/%s still has the change identifier %s of the step before: the new commit was not applied", cldG04NS, w.pool.name, change)
	}
	return change, nil
}

// refused is step 4: the route refuses to remove the pool of replicas
// replicas, and the pool stays as it was.
func (w *scaleByCommitWalk) refused(ctx context.Context, replicas int, ev Evidence) error {
	res, err := w.api.Do(ctx, http.MethodDelete, w.path(), nil)
	if err != nil {
		return err
	}
	ev["status"] = res.Status
	var out struct {
		Error string `json:"error"`
	}
	if res.Status != http.StatusConflict || res.JSON(&out) != nil || out.Error != "pool-not-empty" {
		return fmt.Errorf("DELETE %s of a pool of %d replicas answered HTTP %d %s; want 409 pool-not-empty", w.path(), replicas, res.Status, api.Snippet(res.Body))
	}
	p, err := w.listed(ctx)
	if err != nil {
		return err
	}
	if p == nil || p.Replicas != replicas {
		return fmt.Errorf("after the refusal the route lists %s; want the pool of %d replicas", scaleByCommitShow(p), replicas)
	}
	return nil
}

// empty is the wait of step 5: the NodePool and its Workspace stay, Synced
// and Ready, the Workspace composed by the NodePool, and the pool has no node.
func (w *scaleByCommitWalk) empty(ctx context.Context, ev Evidence) error {
	start, failed := time.Now(), 0
	last, err := poll(ctx, w.g.wait, w.g.interval, func() (bool, string, error) {
		np, ws, nodes, err := w.g.observe(ctx, w.region, w.pool.name)
		if err != nil {
			failed++
			return false, "a read failed: " + err.Error(), nil
		}
		pool := []cldG04Node{}
		for _, n := range nodes {
			if n.pool == w.pool.name {
				pool = append(pool, n)
			}
		}
		// An absent NodePool or Workspace has no condition True.
		detail, _ := cldG04State(w.pool.name, np, ws, pool, 0, "")
		_, npOK := cldG04Conditions(np)
		_, wsOK := cldG04Conditions(ws)
		named, _ := np.Get("status", "nodeNames").([]any)
		done := npOK && wsOK && ws.Str("metadata", "labels", cldG04Composite) == w.pool.name && len(named) == 0 && len(pool) == 0
		return done, detail, nil
	})
	ev["after"], ev["observed"], ev["failed_reads"] = time.Since(start).Round(time.Second).String(), last, failed
	return err
}

// remove is step 6: the pool's count set to zero when it is not, the file
// removed through the route, and the wait until the pool is gone. The calls
// of the route run on past the end of the run's context, for a while. The route
// refuses to remove a pool whose nodes are still there, so the removal is asked
// for again until they are drained.
func (w *scaleByCommitWalk) remove(ctx context.Context, ev Evidence) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.g.wait+cldG04Cleanup)
	defer cancel()
	p, err := w.listed(cleanup)
	if err != nil {
		return err
	}
	ev["listed"] = scaleByCommitShow(p)
	if p != nil {
		if p.Replicas != 0 {
			if err := w.set(cleanup, 0, false, ev); err != nil {
				return err
			}
		}
		if _, err := poll(cleanup, w.g.wait, w.g.interval, func() (bool, string, error) {
			res, err := w.api.Do(cleanup, http.MethodDelete, w.path(), nil)
			if err != nil {
				return false, "", err
			}
			ev["status"] = res.Status
			said := fmt.Sprintf("DELETE %s answered HTTP %d %s; want 202", w.path(), res.Status, api.Snippet(res.Body))
			var refusal struct{ Error, Field string }
			if res.Status == http.StatusConflict && res.JSON(&refusal) == nil && refusal.Error == "pool-not-empty" && refusal.Field == "name" {
				return false, said, nil
			}
			if res.Status != http.StatusAccepted {
				return false, "", errors.New(said)
			}
			return true, "", nil
		}); err != nil {
			return err
		}
	}
	if _, err := w.g.await(ctx, w.region, w.pool, 0, "", ev); err != nil {
		return err
	}
	if p, err = w.listed(cleanup); err == nil && p != nil {
		err = fmt.Errorf("after the removal the route lists %s", scaleByCommitShow(p))
	}
	return err
}

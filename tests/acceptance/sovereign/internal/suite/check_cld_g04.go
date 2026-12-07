package suite

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/retry"
)

// Check CLD-G04, a node pool from Git: add, scale, remove (CLD-174, CLD-175;
// contract C6, docs/contracts/c6-crossplane-conventions.md, sections
// Compositions and selection, Workspace object, Errors and polling and Single
// writer; contract C4, docs/contracts/C4-git-layout-and-commit-library.md,
// section 2.1).
//
// The Workspaces of the ClusterProviderConfig cloud run in the primary region
// (as for CLD-G05), so the walk runs in the first region of the run. The check
// stands in for the writer of node pools: it renders the pack's template
// infra/providers/<PROVIDER>/workspaces/nodepool.yaml of the tree under test,
// a NodePool (platform/crossplane-claims/chart/templates/xrds/nodepool.yaml),
// the whole file for every change, and commits it through the Git host and
// token of catalyst-api to the region's folder of the fleet repository
// openova/sovereign-regions, which the Kustomization sovereign-region applies
// and prunes. The pack's Composition nodepool-native makes of the pool a unit
// Workspace of the pool's name. The steps are cldG04Steps. Each wait fails
// after cldG04Wait, the time after which a Workspace that is not Synced is a
// failure (contract C6); a read that fails during a wait is reported as what
// was observed, and the wait goes on. Steps 5 and 6 run whenever step 1
// passed: a failed walk leaves no pool.
const cldG04ID = "CLD-G04"

const (
	cldG04NS           = "catalyst-infra"
	cldG04API          = "compose.openova.io/v1alpha1"
	cldG04Pools        = "nodepools.compose.openova.io"
	cldG04XRDs         = "compositeresourcedefinitions.apiextensions.crossplane.io"
	cldG04Compositions = "compositions.apiextensions.crossplane.io"
	cldG04Workspaces   = "workspaces.opentofu.m.upbound.io"
	cldG04Kustom       = "kustomizations.kustomize.toolkit.fluxcd.io"
	cldG04PoolLabel    = "catalyst.openova.io/pool"
	cldG04Composite    = "crossplane.io/composite" // the label Crossplane puts on a composed resource: the composite's name
	cldG04Wait         = 30 * time.Minute
	cldG04Interval     = 15 * time.Second
	cldG04Cleanup      = 5 * time.Minute        // the longest removal of step 5, retries included
	cldG04Robot        = "acceptance-sovereign" // the Requested-By of the commits: no person asks
	// In catalyst-api, with its Git host and token, cldG04Write commits the
	// change on stdin to the fleet repository (Gitea's change-files route) and
	// cldG04Read reads the file $1 of it on main; each prints the answer, then a
	// line with the HTTP status.
	cldG04Write = `curl -sS -w '\n%{http_code}' -X POST -H "Authorization: token $CATALYST_GITEA_TOKEN" -H 'Content-Type: application/json' --data-binary @- "$CATALYST_GITEA_URL/api/v1/repos/openova/sovereign-regions/contents"`
	cldG04Read  = `curl -sS -w '\n%{http_code}' -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/openova/sovereign-regions/contents/$1?ref=main"`
	// cldG04Address is what the Git address and the revision of a module
	// source may hold.
	cldG04Address = `[A-Za-z0-9._:/@+=,~-]+`
	// cldG04RepoURL is the default of GITOPS_REPO_URL (contract C5,
	// docs/contracts/c5-upstream-variables.schema.json); gate check INF-G03
	// reads it.
	cldG04RepoURL = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack"
)

var (
	cldG04Pack   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	cldG04FQDN   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
	cldG04Folder = regexp.MustCompile(`^\./clusters/([^/]+)/regions/([a-z0-9]([a-z0-9-]*[a-z0-9])?)$`)
	// cldG04Safe is a whole value of cldG04Address, as gate check INF-G03
	// writes it unquoted into a module address; cldG04FlavorForm is what the
	// quoted flavor may hold.
	cldG04Safe       = regexp.MustCompile(`^` + cldG04Address + `$`)
	cldG04FlavorForm = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	cldG04Left       = regexp.MustCompile(`__[A-Z_]+__|\$\{[^}]*\}`)
	// cldG04NoAnswer is the error curl prints when no answer of the Git host
	// reached it: the host's name did not resolve (6), the connection failed
	// (7) or timed out (28), or it ended without an answer (52, 55, 56).
	cldG04NoAnswer = regexp.MustCompile(`curl: \((6|7|28|52|55|56)\) `)
)

// cldG04Reserved are the names of the Workspaces of catalyst-infra that the
// bootstrap writes. A pool's Workspace takes the pool's name, and a Workspace
// has one writer (contract C6, Single writer): no pool takes one of them,
// whether that Workspace exists yet or not.
var cldG04Reserved = []string{"sovereign-base", "state-canary"}

// cldG04Steps are the names of the steps, by number.
var cldG04Steps = [...]string{
	1: "the inputs of a node pool commit in the primary region: the pack, the region folder, the flavor of the bootstrap workers, the module the pool's Composition runs, a free pool name and the nodes",
	2: "a pool of one replica committed to Git becomes one Ready node with the pool's label, named by the pool's status.nodeNames",
	3: "the pool scaled to two replicas in Git has two Ready nodes, the node of step 2 one of them",
	4: "the pool scaled back to one replica in Git has the node of step 2 alone",
	5: "the pool's file deleted in Git: the NodePool, its Workspace and every node of the pool are gone",
	6: "the nodes without the pool's label are the nodes of step 1: the pool never touched the bootstrap pool",
}

type cldG04Check struct {
	kubectl  kubectlFunc
	wait     time.Duration // the longest wait for the pool to reach a state
	interval time.Duration // between two reads of the pool
	git      *retry.Policy // the retry of the removal of step 5
}

func init() {
	RegisterCheck(cldG04Check{kubectl: kube.Region.Run, wait: cldG04Wait, interval: cldG04Interval, git: retry.Default()})
}

func (cldG04Check) ID() string { return cldG04ID }

// cldG04Pool is what step 1 read: everything a commit of the pool needs.
type cldG04Pool struct {
	provider, fqdn, regionID, regionCode, flavor string
	composition, module                          string // the Composition of the pool and the module of its Workspace
	name, path, template                         string
	others                                       map[string]string // uid to name of every node without the pool's label
}

// cldG04Node is one node of the region.
type cldG04Node struct {
	name, uid, pool string // pool: the value of the pool label, "" without it
	ready           bool
}

func (c cldG04Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	if cc.RepoRoot == "" {
		return errors.New("the run has no checkout of the tree to read the node pool template from")
	}
	region := cc.Regions[0]
	skip := func(from, to, after int) {
		for n := from; n <= to; n++ {
			rec.Skip(fmt.Sprintf("%s.%d", cldG04ID, n), cldG04Steps[n], fmt.Sprintf("step %d must pass first", after))
		}
	}
	var p cldG04Pool
	if !checkStep(rec, cldG04ID, 1, cldG04Steps[1], func(ev Evidence) (err error) {
		p, err = c.inputs(ctx, cc.RepoRoot, region, time.Now(), ev)
		return err
	}) {
		skip(2, 6, 1)
		return nil
	}
	// sha is the blob of the pool's file on main, the base of the next
	// update; first the uid of the node of step 2.
	sha, first := "", ""
	ok := checkStep(rec, cldG04ID, 2, cldG04Steps[2], func(ev Evidence) (err error) {
		if sha, err = c.write(ctx, region, p, 1, "", ev); err != nil {
			return err
		}
		pool, err := c.await(ctx, region, p, 1, "", ev)
		if err == nil {
			first = pool[0].uid
			ev["node"] = pool[0].name
		}
		return err
	})
	for _, s := range []struct{ n, replicas int }{{3, 2}, {4, 1}} {
		if !ok {
			skip(s.n, 4, s.n-1)
			break
		}
		ok = checkStep(rec, cldG04ID, s.n, cldG04Steps[s.n], func(ev Evidence) (err error) {
			if sha, err = c.write(ctx, region, p, s.replicas, sha, ev); err != nil {
				return err
			}
			_, err = c.await(ctx, region, p, s.replicas, first, ev)
			return err
		})
	}
	// Steps 5 and 6 run whatever steps 2 to 4 did: step 2 may have committed.
	checkStep(rec, cldG04ID, 5, cldG04Steps[5], func(ev Evidence) error {
		if err := c.remove(ctx, region, p, ev); err != nil {
			return err
		}
		_, err := c.await(ctx, region, p, 0, "", ev)
		return err
	})
	checkStep(rec, cldG04ID, 6, cldG04Steps[6], func(ev Evidence) error { return c.untouched(ctx, region, p, ev) })
	return nil
}

// inputs is step 1.
func (c cldG04Check) inputs(ctx context.Context, root string, region kube.Region, now time.Time, ev Evidence) (cldG04Pool, error) {
	vars, err := c.data(ctx, region, "flux-system", "sovereign-variables")
	if err != nil {
		return cldG04Pool{}, err
	}
	p := cldG04Pool{provider: vars["PROVIDER"], fqdn: vars["SOVEREIGN_FQDN"]}
	ev["provider"], ev["fqdn"] = p.provider, p.fqdn
	switch {
	case !cldG04Pack.MatchString(p.provider):
		return p, fmt.Errorf("PROVIDER of ConfigMap flux-system/sovereign-variables is %q, not the name of a provider pack", p.provider)
	case !cldG04FQDN.MatchString(p.fqdn):
		return p, fmt.Errorf("SOVEREIGN_FQDN of ConfigMap flux-system/sovereign-variables is %q, not a domain name", p.fqdn)
	}
	ks, err := c.object(ctx, region, "get", cldG04Kustom, "sovereign-region", "-n", "flux-system", "-o", "json")
	if err != nil {
		return p, err
	}
	folder := ks.Str("spec", "path")
	m := cldG04Folder.FindStringSubmatch(folder)
	if m == nil || m[1] != p.fqdn {
		return p, fmt.Errorf("the Kustomization flux-system/sovereign-region applies %q, want ./clusters/%s/regions/<region-id>", folder, p.fqdn)
	}
	p.regionID = m[2]
	facts, err := c.document(ctx, region, "infrastructure-facts", "facts.auto.tfvars.json")
	if err != nil {
		return p, err
	}
	if p.regionCode, _ = facts["region_code"].(string); p.regionCode == "" {
		return p, errors.New("the facts of ConfigMap catalyst-infra/infrastructure-facts have no region_code")
	}
	inputs, err := c.document(ctx, region, "sovereign-base-inputs", "inputs.auto.tfvars.json")
	if err != nil {
		return p, err
	}
	if p.flavor, err = cldG04WorkerFlavor(inputs, p.regionCode); err != nil {
		return p, err
	}
	p.composition, p.module, err = c.module(ctx, region, p.provider)
	ev["composition"], ev["module"] = p.composition, p.module
	if err != nil {
		return p, err
	}
	file := filepath.Join(root, "infra", "providers", p.provider, "workspaces", "nodepool.yaml")
	b, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return p, fmt.Errorf("the pack %s has no node pool template: %v", p.provider, err)
	}
	p.template = string(b)
	p.name = cldG04Name(NewRunID(now))
	p.path = "clusters/" + p.fqdn + "/regions/" + p.regionID + "/platform/infrastructure/nodepools/" + p.name + ".yaml"
	ev["region_id"], ev["region_code"], ev["flavor"], ev["pool"], ev["path"] = p.regionID, p.regionCode, p.flavor, p.name, p.path
	ws, err := c.object(ctx, region, "get", cldG04Workspaces, p.name, "-n", cldG04NS, "--ignore-not-found", "-o", "json")
	if err != nil {
		return p, err
	}
	if err := cldG04Free(p.name, ws); err != nil {
		return p, err
	}
	if _, err := p.render(1, cldG04ChangeID(now)); err != nil {
		return p, err
	}
	nodes, err := c.nodes(ctx, region)
	if err != nil {
		return p, err
	}
	p.others = map[string]string{}
	for _, n := range nodes {
		if n.pool != p.name {
			p.others[n.uid] = n.name
		}
	}
	ev["nodes"] = len(p.others)
	if len(p.others) == 0 {
		return p, errors.New("the region lists no node")
	}
	return p, nil
}

// cldG04WorkerFlavor is the flavor of the bootstrap workers of the region
// code in the inputs of the bootstrap module, by the rule of the module:
// regions[].worker_size, else default_worker_flavor.
func cldG04WorkerFlavor(inputs map[string]any, code string) (string, error) {
	regions, _ := inputs["regions"].([]any)
	for _, r := range regions {
		entry, _ := r.(map[string]any)
		if entry["code"] != code {
			continue
		}
		flavor, _ := entry["worker_size"].(string)
		if flavor == "" {
			flavor, _ = inputs["default_worker_flavor"].(string)
		}
		if !cldG04FlavorForm.MatchString(flavor) {
			return "", fmt.Errorf("the bootstrap inputs give the workers of region %s the flavor %q, not a flavor name", code, flavor)
		}
		return flavor, nil
	}
	return "", fmt.Errorf("the regions of the bootstrap inputs have no entry with the code %s of the facts", code)
}

// module is the Composition a pool of the template runs and the module it
// gives the pool's Workspace. The template selects no Composition, so the
// default of the definition nodepools.compose.openova.io applies. That
// Composition must compose NodePools and make one Workspace, of the module
// day2/nodepool of the pack at a revision: the Kustomization provider-pack
// substitutes GITOPS_REPO_URL and GITOPS_REVISION in it.
func (c cldG04Check) module(ctx context.Context, region kube.Region, provider string) (string, string, error) {
	xrd, err := c.object(ctx, region, "get", cldG04XRDs, cldG04Pools, "-o", "json")
	if err != nil {
		return "", "", err
	}
	name := xrd.Str("spec", "defaultCompositionRef", "name")
	if name == "" {
		return "", "", fmt.Errorf("the definition %s names no default Composition", cldG04Pools)
	}
	comp, err := c.object(ctx, region, "get", cldG04Compositions, name, "-o", "json")
	if err != nil {
		return name, "", err
	}
	if api, kind := comp.Str("spec", "compositeTypeRef", "apiVersion"), comp.Str("spec", "compositeTypeRef", "kind"); api != cldG04API || kind != "NodePool" {
		return name, "", fmt.Errorf("the Composition %s, the default of %s, composes %q of %q, not NodePool of %s", name, cldG04Pools, kind, api, cldG04API)
	}
	modules := []string{}
	for _, step := range comp.Objects("spec", "pipeline") {
		for _, r := range step.Objects("input", "resources") {
			base, _ := r.Get("base").(map[string]any)
			if kube.Object(base).Str("kind") == "Workspace" {
				modules = append(modules, kube.Object(base).Str("spec", "forProvider", "module"))
			}
		}
	}
	if len(modules) != 1 {
		return name, "", fmt.Errorf("the Composition %s makes %d Workspaces, modules %q; want one", name, len(modules), modules)
	}
	want := regexp.MustCompile(`^git::` + cldG04Address + `//infra/providers/` + regexp.QuoteMeta(provider) + `/day2/nodepool\?ref=` + cldG04Address + `$`)
	if !want.MatchString(modules[0]) {
		return name, modules[0], fmt.Errorf("the Composition %s gives the pool's Workspace the module %q, want git::<Git address>//infra/providers/%s/day2/nodepool?ref=<revision>", name, modules[0], provider)
	}
	return name, modules[0], nil
}

// cldG04Free refuses a pool name that is not the writer's to take: a name of
// cldG04Reserved, and the name of a Workspace that exists in the namespace
// (ws; nil when none does). The Composition names the pool's Workspace as the
// pool, and a Workspace has one writer.
func cldG04Free(name string, ws kube.Object) error {
	if slices.Contains(cldG04Reserved, name) {
		return fmt.Errorf("the pool name %s is reserved: the bootstrap writes the Workspace %s/%s, and a pool's Workspace takes the pool's name", name, cldG04NS, name)
	}
	if ws != nil {
		return fmt.Errorf("a Workspace %s/%s exists: a pool's Workspace takes the pool's name, so no pool is named as a Workspace of the namespace", cldG04NS, name)
	}
	return nil
}

// cldG04Name is the pool's name for a run identifier: the time and the
// random part of it, at most 20 characters, as the module's pool_name rule.
func cldG04Name(runID string) string {
	id := strings.ToLower(runID) // 20060102t150405z-abcd
	return "g04-" + id[9:15] + "-" + id[17:]
}

// cldG04ChangeID is a change identifier of the form the commit library makes
// (contract C4, NewChangeID): a ULID, 26 characters of Crockford's base 32
// holding 48 bits of milliseconds and 80 random bits.
func cldG04ChangeID(now time.Time) string {
	const digits = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	var b [16]byte
	ms := uint64(now.UnixMilli()) //nolint:gosec // a time after 1970
	for i := 5; i >= 0; i-- {
		b[i], ms = byte(ms), ms>>8
	}
	_, _ = rand.Read(b[6:])
	n := new(big.Int).SetBytes(b[:])
	out := make([]byte, 26)
	for i := 25; i >= 0; i-- {
		out[i] = digits[n.Uint64()&31]
		n.Rsh(n, 5)
	}
	return string(out)
}

// render is the file of the pool with replicas: the template's four
// placeholders replaced, and the label app.kubernetes.io/managed-by: flux and
// the annotation catalyst.openova.io/change-id added under metadata (contract
// C4, section 2.1). It refuses, before any commit, a template that leaves a
// placeholder or a variable, and a file that is not the NodePool of this pool
// with the flavor and replicas asked or that gives one taint, one key and
// effect, twice: the definition refuses such a pool, and the Kustomization of
// the region would fail with it, not only the pool.
func (p cldG04Pool) render(replicas int, changeID string) (string, error) {
	out := strings.NewReplacer("__NAME__", p.name, "__FLAVOR__", p.flavor, "__REPLICAS__", strconv.Itoa(replicas), "__ZONE__", "").Replace(p.template)
	const head = "\nmetadata:\n"
	if n := strings.Count(out, head); n != 1 {
		return "", fmt.Errorf("the template of the pack %s has %d lines %q, want 1", p.provider, n, strings.TrimSpace(head))
	}
	out = strings.Replace(out, head, head+"  labels:\n    app.kubernetes.io/managed-by: flux\n  annotations:\n    catalyst.openova.io/change-id: \""+changeID+"\"\n", 1)
	if left := cldG04Left.FindString(out); left != "" {
		return "", fmt.Errorf("the template of the pack %s holds %s, which the writer does not replace", p.provider, left)
	}
	if err := p.check(out, replicas); err != nil {
		return "", fmt.Errorf("the template of the pack %s makes a file the writer refuses: %w", p.provider, err)
	}
	return out, nil
}

// check reads the rendered file as the API server would take it.
func (p cldG04Pool) check(file string, replicas int) error {
	tree, err := bornLocalYAML([]byte(file))
	if err != nil {
		return fmt.Errorf("it is not one YAML document the writer reads (%v)", err)
	}
	doc, _ := tree.(map[string]any)
	o := kube.Object(doc)
	switch {
	case o.Str("apiVersion") != cldG04API || o.Str("kind") != "NodePool":
		return fmt.Errorf("it is a %q of %q, not a NodePool of %s", o.Str("kind"), o.Str("apiVersion"), cldG04API)
	case o.Name() != p.name || o.Namespace() != cldG04NS:
		return fmt.Errorf("it names the pool %q in %q, not %s in %s", o.Name(), o.Namespace(), p.name, cldG04NS)
	case o.Str("spec", "flavor") != p.flavor || o.Str("spec", "replicas") != strconv.Itoa(replicas):
		return fmt.Errorf("it gives flavor %q and replicas %q, not %q and %d", o.Str("spec", "flavor"), o.Str("spec", "replicas"), p.flavor, replicas)
	}
	taints, isList := o.Get("spec", "taints").([]any)
	if !isList && o.Get("spec", "taints") != nil {
		return errors.New("its spec.taints is not a list")
	}
	seen := map[[2]string]bool{}
	for _, t := range taints {
		taint, _ := t.(map[string]any)
		k := [2]string{kube.Object(taint).Str("key"), kube.Object(taint).Str("effect")}
		if seen[k] {
			return fmt.Errorf("it gives the taint of key %q and effect %q twice: a pool has one taint of a key and an effect", k[0], k[1])
		}
		seen[k] = true
	}
	return nil
}

// write commits the file of the pool with replicas on main: a create when sha
// is empty, else an update of the blob sha. It returns the blob written.
func (c cldG04Check) write(ctx context.Context, region kube.Region, p cldG04Pool, replicas int, sha string, ev Evidence) (string, error) {
	id := cldG04ChangeID(time.Now())
	file, err := p.render(replicas, id)
	if err != nil {
		return "", err
	}
	change := map[string]string{"operation": "create", "path": p.path, "content": base64.StdEncoding.EncodeToString([]byte(file))}
	if sha != "" {
		change["operation"], change["sha"] = "update", sha
	}
	summary := fmt.Sprintf("Set node pool %s of gate check %s to %d replicas", p.name, cldG04ID, replicas)
	ev["change_id"], ev["replicas"] = id, replicas
	answer, err := c.commit(ctx, region, change, summary, id, ev)
	if err != nil {
		return "", err
	}
	var out struct {
		Files []*struct {
			SHA string `json:"sha"`
		} `json:"files"`
	}
	if err := json.Unmarshal(answer, &out); err != nil || len(out.Files) != 1 || out.Files[0] == nil || out.Files[0].SHA == "" {
		return "", fmt.Errorf("the Git host's answer names no blob of %s: %s", p.path, cldG04Short(answer))
	}
	return out.Files[0].SHA, nil
}

// remove deletes the file of the pool on main, if it is there. It runs also
// when the run is cancelled: a walk that fails leaves no pool behind. Each
// attempt reads the file and deletes the blob it read. c.git retries an
// attempt that got no answer or an answer that means "try again"
// (cldG04Again), and the next attempt reads again: a delete whose answer was
// lost ends at the read's 404.
func (c cldG04Check) remove(ctx context.Context, region kube.Region, p cldG04Pool, ev Evidence) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cldG04Cleanup)
	defer cancel()
	attempts := 0
	err := c.git.Do(cleanup, func() (retry.Kind, error) {
		attempts++
		return c.removeOnce(cleanup, region, p, ev)
	})
	ev["attempts"] = attempts
	return err
}

// removeOnce is one attempt of remove and how it failed.
func (c cldG04Check) removeOnce(ctx context.Context, region kube.Region, p cldG04Pool, ev Evidence) (retry.Kind, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", cldG04Read, "sh", p.path)
	if err != nil {
		return cldG04Failed(err), err
	}
	body, status := cldG04Status(out)
	ev["read_status"] = status
	switch {
	case status == "404":
		return retry.Final, nil // no commit of step 2 reached the Git host, or the delete is made
	case status != "200":
		return cldG04Again(status), fmt.Errorf("reading %s, the Git host answers %s: %s", p.path, status, cldG04Short(body))
	}
	var file struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(body, &file); err != nil || file.SHA == "" {
		return retry.Final, fmt.Errorf("the Git host's answer for %s names no blob: %s", p.path, cldG04Short(body))
	}
	id := cldG04ChangeID(time.Now())
	ev["change_id"] = id
	_, kind, err := c.commitKind(ctx, region, map[string]string{"operation": "delete", "path": p.path, "sha": file.SHA},
		fmt.Sprintf("Remove node pool %s of gate check %s", p.name, cldG04ID), id, ev)
	return kind, err
}

// commit is commitKind without the kind of its failure; gate check INF-G03
// commits through it too.
func (c cldG04Check) commit(ctx context.Context, region kube.Region, change map[string]string, summary, id string, ev Evidence) ([]byte, error) {
	answer, _, err := c.commitKind(ctx, region, change, summary, id, ev)
	return answer, err
}

// commitKind sends one change of one file to the change-files route and
// returns the answer; a status other than 201 is an error with the Git host's
// words. The kind says how it failed. The message has the form of the commit
// library (contract C4).
func (c cldG04Check) commitKind(ctx context.Context, region kube.Region, change map[string]string, summary, id string, ev Evidence) ([]byte, retry.Kind, error) {
	message := summary + "\n\nChange-Id: " + id + "\nRequested-By: " + cldG04Robot + "\nRequested-Via: api\n"
	body, err := json.Marshal(map[string]any{"branch": "main", "files": []map[string]string{change}, "message": message})
	if err != nil {
		return nil, retry.Final, err
	}
	out, err := c.kubectl(region, ctx, bytes.NewReader(body), "-n", "catalyst-system", "exec", "-i", "deploy/catalyst-api", "--", "sh", "-c", cldG04Write)
	if err != nil {
		return nil, cldG04Failed(err), err
	}
	answer, status := cldG04Status(out)
	ev["status"] = status
	if status != "201" {
		return nil, cldG04Again(status), fmt.Errorf("the Git host answers %s to the %s of %s, want 201: %s", status, change["operation"], change["path"], cldG04Short(answer))
	}
	var done struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(answer, &done); err != nil || done.Commit.SHA == "" {
		return nil, retry.Final, fmt.Errorf("the Git host answers 201 to the %s of %s but names no commit: %s", change["operation"], change["path"], cldG04Short(answer))
	}
	ev["commit"] = done.Commit.SHA
	return answer, retry.Final, nil
}

// cldG04Again is how an answer of the Git host other than the one wanted
// failed: 429 and a 5xx mean "try again", and 409, a change of a file that
// changed after it was read, is worth another read; every other is final.
func cldG04Again(status string) retry.Kind {
	if status == "409" || status == "429" || (len(status) == 3 && status[0] == '5') {
		return retry.Answered
	}
	return retry.Final
}

// cldG04Failed is how a kubectl exec of a curl failed: unanswered when curl
// got no answer of the Git host (cldG04NoAnswer), else as retry.Classify reads
// kubectl's words.
func cldG04Failed(err error) retry.Kind {
	if cldG04NoAnswer.MatchString(err.Error()) {
		return retry.Unanswered
	}
	return retry.Classify(err.Error())
}

// cldG04Status splits what the curl of cldG04Write and cldG04Read prints into
// the answer and the HTTP status of its last line.
func cldG04Status(out []byte) ([]byte, string) {
	s := strings.TrimRight(string(out), "\n")
	i := strings.LastIndexByte(s, '\n')
	return []byte(s[:max(i, 0)]), s[i+1:]
}

// cldG04Short is an answer cut to a length an error may quote.
func cldG04Short(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return strconv.Quote(s)
}

// await polls until the pool reaches the state of want replicas
// (cldG04State) and returns the pool's nodes as last read. A read that fails
// is what that poll observed, and the wait goes on: only the end of the wait
// fails the step.
func (c cldG04Check) await(ctx context.Context, region kube.Region, p cldG04Pool, want int, keep string, ev Evidence) ([]cldG04Node, error) {
	start, failed := time.Now(), 0
	var pool []cldG04Node
	last, err := poll(ctx, c.wait, c.interval, func() (bool, string, error) {
		np, ws, nodes, err := c.observe(ctx, region, p.name)
		if err != nil {
			failed++
			return false, "a read failed: " + err.Error(), nil
		}
		pool = pool[:0]
		for _, n := range nodes {
			if n.pool == p.name {
				pool = append(pool, n)
			}
		}
		detail, done := cldG04State(p.name, np, ws, pool, want, keep)
		return done, detail, nil
	})
	ev["after"], ev["observed"], ev["failed_reads"] = time.Since(start).Round(time.Second).String(), last, failed
	return pool, err
}

// observe reads the NodePool and the Workspace of the name (nil: absent) and
// the nodes of the region.
func (c cldG04Check) observe(ctx context.Context, region kube.Region, name string) (np, ws kube.Object, nodes []cldG04Node, err error) {
	if np, err = c.object(ctx, region, "get", cldG04Pools, name, "-n", cldG04NS, "--ignore-not-found", "-o", "json"); err != nil {
		return nil, nil, nil, err
	}
	if ws, err = c.object(ctx, region, "get", cldG04Workspaces, name, "-n", cldG04NS, "--ignore-not-found", "-o", "json"); err != nil {
		return nil, nil, nil, err
	}
	nodes, err = c.nodes(ctx, region)
	return np, ws, nodes, err
}

// cldG04State describes the NodePool np and the Workspace ws of the pool name
// (nil: absent) and the pool's nodes, and says whether they are in the state
// of want replicas. 0: all are gone. Else the NodePool and the Workspace are
// Synced and Ready, the Workspace is the one the NodePool composed, the
// NodePool's status.nodeNames names exactly the pool's nodes, want of them,
// each Ready, the node of uid keep, if set, among them.
func cldG04State(name string, np, ws kube.Object, pool []cldG04Node, want int, keep string) (string, bool) {
	sorted := slices.Clone(pool)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].name < sorted[j].name })
	names, described := make([]string, 0, len(pool)), make([]string, 0, len(pool))
	ready, kept := 0, keep == ""
	for _, n := range sorted {
		state := "NotReady"
		if n.ready {
			state, ready = "Ready", ready+1
		}
		names = append(names, n.name)
		described = append(described, n.name+" ("+state+")")
		kept = kept || n.uid == keep
	}
	named := []string{}
	pd, npOK := "the NodePool does not exist", false
	if np != nil {
		list, _ := np.Get("status", "nodeNames").([]any)
		for _, x := range list {
			s, _ := x.(string)
			named = append(named, s)
		}
		var conditions string
		conditions, npOK = cldG04Conditions(np)
		pd = fmt.Sprintf("the NodePool is %s, status.nodeNames %q", conditions, named)
	}
	wd, wsOK, composite := "the Workspace does not exist", false, ""
	if ws != nil {
		var conditions string
		conditions, wsOK = cldG04Conditions(ws)
		composite = ws.Str("metadata", "labels", cldG04Composite)
		wd = fmt.Sprintf("the Workspace is %s, composed by %q", conditions, composite)
	}
	detail := fmt.Sprintf("%s; %s; the pool has %d nodes [%s]", pd, wd, len(pool), strings.Join(described, ", "))
	if !kept {
		detail += "; the node of step 2 is not one of them"
	}
	if want == 0 {
		return detail, np == nil && ws == nil && len(pool) == 0
	}
	sort.Strings(named)
	done := npOK && wsOK && composite == name && slices.Equal(named, names) && len(pool) == want && ready == want && kept
	return detail, done
}

// cldG04Conditions describes the conditions Synced and Ready of a managed or
// composite resource and says whether both are True.
func cldG04Conditions(o kube.Object) (string, bool) {
	synced, sReason, sMessage, _ := o.Condition("Synced")
	ready, rReason, rMessage, _ := o.Condition("Ready")
	return fmt.Sprintf("Synced=%s (%s: %s), Ready=%s (%s: %s)", nonEmpty(synced, "absent"), sReason, sMessage, nonEmpty(ready, "absent"), rReason, rMessage),
		synced == "True" && ready == "True"
}

// untouched is step 6.
func (c cldG04Check) untouched(ctx context.Context, region kube.Region, p cldG04Pool, ev Evidence) error {
	nodes, err := c.nodes(ctx, region)
	if err != nil {
		return err
	}
	now := map[string]string{}
	for _, n := range nodes {
		if n.pool != p.name {
			now[n.uid] = n.name
		}
	}
	var gone, added []string
	for uid, name := range p.others {
		if _, ok := now[uid]; !ok {
			gone = append(gone, name)
		}
	}
	for uid, name := range now {
		if _, ok := p.others[uid]; !ok {
			added = append(added, name)
		}
	}
	sort.Strings(gone)
	sort.Strings(added)
	ev["nodes"], ev["gone"], ev["added"] = len(now), gone, added
	if len(gone)+len(added) > 0 {
		return fmt.Errorf("the nodes without the label %s=%s changed during the walk: gone %q, added %q", cldG04PoolLabel, p.name, gone, added)
	}
	return nil
}

// object runs kubectl get for one object: nil when kubectl prints nothing, as
// with --ignore-not-found for an object that does not exist.
func (c cldG04Check) object(ctx context.Context, region kube.Region, args ...string) (kube.Object, error) {
	out, err := c.kubectl(region, ctx, nil, args...)
	if err != nil || len(bytes.TrimSpace(out)) == 0 {
		return nil, err
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return nil, fmt.Errorf("kubectl %s did not print JSON: %v", strings.Join(args, " "), err)
	}
	return o, nil
}

// data is the data of a ConfigMap.
func (c cldG04Check) data(ctx context.Context, region kube.Region, ns, name string) (map[string]string, error) {
	o, err := c.object(ctx, region, "get", "configmap", name, "-n", ns, "-o", "json")
	if err != nil {
		return nil, err
	}
	data := map[string]string{}
	m, _ := o.Get("data").(map[string]any)
	for k, v := range m {
		data[k], _ = v.(string)
	}
	return data, nil
}

// document is the JSON document under key of a ConfigMap of catalyst-infra.
func (c cldG04Check) document(ctx context.Context, region kube.Region, name, key string) (map[string]any, error) {
	data, err := c.data(ctx, region, cldG04NS, name)
	if err != nil {
		return nil, err
	}
	doc := map[string]any{}
	if err := json.Unmarshal([]byte(data[key]), &doc); err != nil {
		return nil, fmt.Errorf("the key %s of ConfigMap %s/%s is not a JSON document: %v", key, cldG04NS, name, err)
	}
	return doc, nil
}

// nodes are the nodes of the region.
func (c cldG04Check) nodes(ctx context.Context, region kube.Region) ([]cldG04Node, error) {
	out, err := c.kubectl(region, ctx, nil, "get", "nodes", "-o", "json")
	if err != nil {
		return nil, err
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("kubectl get nodes did not print JSON: %v", err)
	}
	nodes := make([]cldG04Node, 0, len(l.Items))
	for _, o := range l.Items {
		status, _, _, _ := o.Condition("Ready")
		nodes = append(nodes, cldG04Node{name: o.Name(), uid: o.Str("metadata", "uid"), pool: o.Str("metadata", "labels", cldG04PoolLabel), ready: status == "True"})
	}
	return nodes, nil
}

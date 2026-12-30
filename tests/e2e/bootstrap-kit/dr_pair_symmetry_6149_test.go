// ADR-0027 R5 — NO DR PAIR RENDERS AN ACTOR OF ITS OWN. The Continuum moves
// every group as desired state; a chart-side promoter or failback races it.
//
// WHAT THIS REPLACES
// ------------------
// #6149 (hw293 G12 region-kill, 2026-08-11) measured four region-B dr-promoter
// Deployments against one region-A dr-failback, and two databases left
// permanently dual-writable on divergent timelines. The first answer was a
// pairing invariant: promoters == failbacks, per pair and in aggregate.
//
// ADR-0027 retired both actors instead. R5: the Continuum moves every group of
// a region as desired state, so an automatic promoter in a chart is a second
// writer of the same decision, and 61(c) rejects keeping it as a fallback.
// CTL-810 deleted the four templates (bp-cnpg-pair and bp-postgres, dr-promoter
// and dr-failback) and the values only they read. The symmetric census is now
// 0 and 0, and this file holds that.
//
// WHY THE ASSERTIONS LOOK LIKE THIS
// ---------------------------------
//  1. Every pair renders BOTH sides (side=primary on cluster-A, side=replica on
//     cluster-B) under the exact value set that rendered the actors before
//     CTL-810: the promoter lived on the replica half, the failback on the
//     primary half, so a test that renders one side sees half of the census.
//     The two shapes a pair is delivered in are both rendered: the legacy
//     side/region values, and the openova.topology contract (ADR-0015 D8) that
//     slots 16a-16d merge from the region file — the production shape.
//  2. An actor is recognised by its rendered `catalyst.openova.io/role` LABEL
//     VALUE or by its NAME, on an object of ANY kind (Deployment, StatefulSet,
//     Job, CronJob, and the ServiceAccount, RBAC and policy objects an actor
//     brings), parsed as YAML off the object — never a grep of the text, which a
//     comment satisfies (#5639).
//  3. Absence proves nothing on an empty render. Each side must also render its
//     CNPG `Cluster` (postgresql.cnpg.io), or the case fails as vacuous.
//  4. The detector is itself tested: TestDRPairSymmetry_DetectorSeesAnActor feeds
//     it hand-built actors (each actor by label and by name, on several kinds)
//     and requires it to report them. A detector observed only passing is not
//     yet known to be a detector.
//  5. The registry cannot rot: every chart template in the catalog that emits a
//     CNPG `bootstrap.pg_basebackup` stanza (the structural signature of a standby
//     half) must be registered with mechanism `continuum` in the REGISTRY of
//     scripts/check-dr-pairs-declare-promotion.sh, read from that file.
//
// Run: go test ./tests/e2e/bootstrap-kit/ -run 'DRPair' -count=1 -v
// (-count=1 always: a cached green is indistinguishable from a real one.)
//
// Refs #6149 #5623 #5639, ADR-0027, CTL-810
package bootstrapkit

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	drRoleLabel    = "catalyst.openova.io/role"
	drRolePromoter = "dr-promoter"
	drRoleFailback = "dr-failback"

	drRegionA = "hz-fsn-rtz-prod"
	drRegionB = "hz-hel-rtz-prod"
)

// ensureChartDeps runs `helm dependency build` once per chart that declares
// dependencies: bp-postgres and bp-cnpg-pair consume platform/topology-lib via
// file://, and charts/ is gitignored, so an unbuilt render fails "missing in
// charts/ directory" — which every case below would misread (Refs #7067).
var chartDepsBuilt sync.Map

func ensureChartDeps(t *testing.T, helmBin, dir string) {
	t.Helper()
	if _, done := chartDepsBuilt.LoadOrStore(dir, true); done {
		return
	}
	raw, err := os.ReadFile(filepath.Join(dir, "Chart.yaml"))
	if err != nil || !strings.Contains(string(raw), "\ndependencies:") {
		return
	}
	// Through scripts/helm-dep.sh, which retries a download that fails (the release
	// files of github.com answer the runners "618 jwt:expired" in bursts).
	build := exec.Command(filepath.Join(repoRoot(t), "scripts", "helm-dep.sh"), "build", dir) //nolint:gosec // G204: the script of the tree, the chart folder from the kit
	build.Env = append(os.Environ(), "HELM_BIN="+helmBin)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("helm dependency build %s: %v\n%s", dir, err, out)
	}
}

// drHelm renders a chart and returns the parsed docs. A render ERROR is returned,
// not fataled, so the caller names the case that failed.
func drHelm(t *testing.T, chartDir string, args ...string) ([]map[string]any, string, error) {
	t.Helper()

	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}

	root := repoRoot(t)
	ensureChartDeps(t, helmBin, filepath.Join(root, chartDir))
	full := append([]string{"template", "dr", filepath.Join(root, chartDir)}, args...)
	full = append(full, "--api-versions", "postgresql.cnpg.io/v1")

	cmd := exec.Command(helmBin, full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, string(out), err
	}

	var docs []map[string]any
	dec := yaml.NewDecoder(strings.NewReader(string(out)))
	for {
		var doc map[string]any
		if derr := dec.Decode(&doc); derr != nil {
			break
		}
		if doc != nil {
			docs = append(docs, doc)
		}
	}
	return docs, string(out), nil
}

// drActors returns `<kind>/<name>` of every rendered object, of ANY kind, that
// is a chart-side DR actor: the rendered `catalyst.openova.io/role` label VALUE
// is dr-promoter or dr-failback, or the object name carries either. Not only
// Deployments: an actor re-added as a StatefulSet, Job or CronJob, or the
// ServiceAccount, Role or policy it brings, is an actor too. Parsed off the
// object, so a comment can never satisfy it, and a renamed label cannot hide an
// actor that kept its name.
func drActors(docs []map[string]any) []string {
	var names []string
	for _, d := range docs {
		md, _ := d["metadata"].(map[string]any)
		if md == nil {
			continue
		}
		k, _ := d["kind"].(string)
		n, _ := md["name"].(string)
		labels, _ := md["labels"].(map[string]any)
		role, _ := labels[drRoleLabel].(string)
		for _, actor := range []string{drRolePromoter, drRoleFailback} {
			if role == actor || strings.Contains(n, actor) {
				names = append(names, k+"/"+n)
				break
			}
		}
	}
	sort.Strings(names)
	return names
}

// cnpgClusters counts the rendered CNPG Cluster objects — the non-vacuity
// witness: a side that rendered no Cluster proves nothing by rendering no actor.
func cnpgClusters(docs []map[string]any) int {
	n := 0
	for _, d := range docs {
		k, _ := d["kind"].(string)
		av, _ := d["apiVersion"].(string)
		if k == "Cluster" && strings.HasPrefix(av, "postgresql.cnpg.io/") {
			n++
		}
	}
	return n
}

// drPairCase is one DR pair and the two per-side renders that make it up.
type drPairCase struct {
	pair string
	// chart dir, relative to the repo root
	chart string
	// helm args for the REGION-A (primary) half — where the failback lived
	primaryArgs []string
	// helm args for the REGION-B (replica) half — where the promoter lived
	replicaArgs []string
}

// bpPostgresArgs builds the shared-pg value set for one instance name + side.
func bpPostgresArgs(instance, side string, extra ...string) []string {
	a := []string{
		"--namespace", "shared-data",
		"--set", "enabled=true",
		"--set", "instance.name=" + instance,
		"--set", "instance.namespace=shared-data",
		"--set", "topology.mode=active-hot-standby",
		"--set", "topology.side=" + side,
		"--set", "topology.primary.region=" + drRegionA,
		"--set", "topology.replica.region=" + drRegionB,
		"--set", "topology.networkPolicy.crossRegionPeerClusters={peer-mesh}",
		"--set", "databases[0].name=keycloak",
		"--set", "databases[0].owner=keycloak",
	}
	return append(a, extra...)
}

func cnpgPairArgs(side string, extra ...string) []string {
	a := []string{
		"--set", "cnpgPair.enabled=true",
		"--set", "cnpgPair.side=" + side,
		"--set", "cnpgPair.primary.region=" + drRegionA,
		"--set", "cnpgPair.replica.region=" + drRegionB,
		"--set", "cnpgPair.image.tag=16.3-23",
		"--set", "cnpgPair.networkPolicy.crossRegionPeerClusters={peer-mesh}",
	}
	return append(a, extra...)
}

// topologyContract is the openova.topology contract (ADR-0015 D8) a region file
// carries and slots 16a-16d merge through valuesFrom: the region renders its own
// half (self), region-A holds the primary, the peer is the other region.
func topologyContract(self string) []string {
	peer := drRegionA
	if self == drRegionA {
		peer = drRegionB
	}
	return []string{
		"--set", "openova.topology.mode=active-hot-standby",
		"--set", "openova.topology.self=" + self,
		"--set", "openova.topology.primary=" + drRegionA,
		"--set", "openova.topology.peers={" + peer + "}",
	}
}

// drPairs is the catalog of DR pairs this guard renders. Kept honest by
// TestDRPairSymmetry_RegistryCoversEveryStandbyHalf below. Each value set is the
// one that rendered both actors before CTL-810; the `(openova.topology)` cases
// add the contract on top, as the slots deliver it in production.
func drPairs() []drPairCase {
	return []drPairCase{
		{
			pair:        "bp-cnpg-pair",
			chart:       "platform/cnpg-pair/chart",
			primaryArgs: cnpgPairArgs("primary"),
			replicaArgs: cnpgPairArgs("replica"),
		},
		{
			pair:        "bp-cnpg-pair (openova.topology)",
			chart:       "platform/cnpg-pair/chart",
			primaryArgs: cnpgPairArgs("primary", topologyContract(drRegionA)...),
			replicaArgs: cnpgPairArgs("replica", topologyContract(drRegionB)...),
		},
		{
			pair:        "bp-postgres/shared-pg (openova.topology)",
			chart:       "platform/postgres/chart",
			primaryArgs: bpPostgresArgs("shared-pg", "primary", topologyContract(drRegionA)...),
			replicaArgs: bpPostgresArgs("shared-pg", "replica", topologyContract(drRegionB)...),
		},
		{
			// Carries keycloak, the authoritative identity store.
			pair:        "bp-postgres/shared-pg",
			chart:       "platform/postgres/chart",
			primaryArgs: bpPostgresArgs("shared-pg", "primary"),
			replicaArgs: bpPostgresArgs("shared-pg", "replica"),
		},
		{
			// The `secondary` side alias is exercised here because that is the
			// literal value cloud-init stamps.
			pair:        "bp-postgres/shared-pg-b",
			chart:       "platform/postgres/chart",
			primaryArgs: bpPostgresArgs("shared-pg-b", "primary"),
			replicaArgs: bpPostgresArgs("shared-pg-b", "secondary"),
		},
		{
			pair:        "bp-postgres/shared-pg-c",
			chart:       "platform/postgres/chart",
			primaryArgs: bpPostgresArgs("shared-pg-c", "primary"),
			replicaArgs: bpPostgresArgs("shared-pg-c", "secondary"),
		},
	}
}

// TestDRPairSymmetry_NoPairRendersAnActorOfItsOwn is the primary assertion:
// both halves of every pair render their CNPG Cluster and ZERO chart-side DR
// actors (ADR-0027 R5).
//
// BEFORE CTL-810 the four legacy-values pairs report the 4-and-4 census of the
// #6149 invariant and fail on all eight halves (the contract already switched
// the actors off, so the two contract pairs rendered none). AFTER, 0 and 0.
func TestDRPairSymmetry_NoPairRendersAnActorOfItsOwn(t *testing.T) {
	halves := 0
	for _, c := range drPairs() {
		for _, half := range []struct {
			side string
			args []string
		}{
			{"region-A (primary)", c.primaryArgs},
			{"region-B (replica)", c.replicaArgs},
		} {
			docs, out, err := drHelm(t, c.chart, half.args...)
			if err != nil {
				t.Fatalf("%s: %s render failed: %v\n%s", c.pair, half.side, err, tailLines(out, 6))
			}
			if n := cnpgClusters(docs); n == 0 {
				t.Errorf("%s: %s rendered NO postgresql.cnpg.io Cluster — the absence of an actor "+
					"on an empty render proves nothing", c.pair, half.side)
				continue
			}
			halves++
			if got := drActors(docs); len(got) != 0 {
				t.Errorf("%s: %s renders a DR actor of its own %v. ADR-0027 R5: the Continuum moves "+
					"the group as desired state, and a chart-side promoter or failback races it "+
					"(the #6149 dual-writable geometry). CTL-810 deleted these templates.",
					c.pair, half.side, got)
			}
		}
	}
	if halves == 0 {
		t.Fatal("ZERO halves rendered a Cluster — the guard is vacuous. Fix the case table before trusting a green run.")
	}
}

// TestDRPairSymmetry_DetectorSeesAnActor — THE VACUITY CHECK. A detector that
// returned nil unconditionally would make the primary assertion pass forever.
// Feed it every shape an actor could take — each of the two actors by role
// label alone and by name alone, on each kind an actor could be rendered as —
// and require each is seen on its own; then a clean set must report nothing.
func TestDRPairSymmetry_DetectorSeesAnActor(t *testing.T) {
	kinds := []string{"Deployment", "StatefulSet", "Job", "CronJob", "ServiceAccount", "NetworkPolicy"}
	seen := 0
	for _, kind := range kinds {
		for _, actor := range []string{drRolePromoter, drRoleFailback} {
			for _, shape := range []struct {
				by  string
				doc map[string]any
			}{
				// The label alone: a name that says nothing about the role.
				{"label", map[string]any{"kind": kind, "metadata": map[string]any{
					"name":   "shared-pg-relabelled",
					"labels": map[string]any{drRoleLabel: actor},
				}}},
				// The name alone: no role label at all.
				{"name", map[string]any{"kind": kind, "metadata": map[string]any{
					"name": "cnpg-pair-" + actor,
				}}},
			} {
				md, _ := shape.doc["metadata"].(map[string]any)
				name, _ := md["name"].(string)
				want := kind + "/" + name
				got := drActors([]map[string]any{shape.doc})
				if len(got) != 1 || got[0] != want {
					t.Errorf("VACUOUS DETECTOR: a %s %s by %s only was not seen: want [%s], got %v — every "+
						"other assertion in this file is worthless until this is fixed", kind, actor, shape.by, want, got)
					continue
				}
				seen++
			}
		}
	}
	if want := len(kinds) * 2 * 2; seen != want {
		t.Errorf("detector saw %d of the %d hand-built actors", seen, want)
	}

	clean := []map[string]any{
		{"kind": "Deployment", "metadata": map[string]any{"name": "shared-pg-hub-sentinel"}},
		{"kind": "Deployment", "metadata": map[string]any{
			"name":   "shared-pg-failover-readiness",
			"labels": map[string]any{drRoleLabel: "failover-readiness-probe"},
		}},
		{"kind": "Service", "metadata": map[string]any{
			"name":   "shared-pg-replica-mesh",
			"labels": map[string]any{drRoleLabel: "failback-source"},
		}},
		{"kind": "Cluster", "apiVersion": "postgresql.cnpg.io/v1", "metadata": map[string]any{"name": "shared-pg"}},
		{"kind": "Cluster", "apiVersion": "example.io/v1", "metadata": map[string]any{"name": "not-cnpg"}},
	}
	if n := cnpgClusters(clean); n != 1 {
		t.Errorf("the Cluster witness counted %d CNPG Clusters, want 1 (a non-CNPG Cluster must not count)", n)
	}
	if got := drActors(clean); len(got) != 0 {
		t.Errorf("detector is always-red: a set with no actor reported %v", got)
	}
}

// TestDRPairSymmetry_SingletonRendersNoDRActors — non-regression for the
// overwhelming majority of installs. A single-region prov must be untouched.
func TestDRPairSymmetry_SingletonRendersNoDRActors(t *testing.T) {
	docs, out, err := drHelm(t, "platform/postgres/chart",
		"--namespace", "shared-data",
		"--set", "enabled=true",
		"--set", "instance.name=shared-pg",
		"--set", "instance.namespace=shared-data",
		"--set", "databases[0].name=keycloak",
		"--set", "databases[0].owner=keycloak",
	)
	if err != nil {
		t.Fatalf("singleton render errored: %v\n%s", err, tailLines(out, 6))
	}
	if n := cnpgClusters(docs); n == 0 {
		t.Fatalf("singleton rendered NO postgresql.cnpg.io Cluster — the checks below would be vacuous")
	}
	if got := drActors(docs); len(got) != 0 {
		t.Errorf("singleton rendered a DR actor: %v", got)
	}
	if strings.Contains(out, "-replica-mesh") {
		t.Errorf("singleton leaked the reverse-direction `-replica-mesh` alias — a single-region " +
			"install has no peer region and must stay byte-identical")
	}
}

// drGuardRegistry reads the REGISTRY of scripts/check-dr-pairs-declare-promotion.sh
// — the lines between `REGISTRY="` and the closing `"`, each
// `<template path>|<chart dir>|<mechanism>` — keyed by template path. Read from
// the guard itself, so this test and the guard cannot hold two registries.
func drGuardRegistry(t *testing.T, root string) map[string][2]string {
	t.Helper()
	guard := filepath.Join("scripts", "check-dr-pairs-declare-promotion.sh")
	raw, err := os.ReadFile(filepath.Join(root, guard)) //nolint:gosec // G304: a fixed file of the tree
	if err != nil {
		t.Fatalf("read %s: %v", guard, err)
	}
	reg := map[string][2]string{}
	in, closed := false, false
	for _, line := range strings.Split(string(raw), "\n") {
		if !in {
			in = line == `REGISTRY="`
			continue
		}
		if line == `"` {
			closed = true
			break
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Split(line, "|")
		if len(f) != 3 {
			t.Fatalf("%s REGISTRY line %q is not <template path>|<chart dir>|<mechanism>", guard, line)
		}
		reg[f[0]] = [2]string{f[1], f[2]}
	}
	if !closed || len(reg) == 0 {
		t.Fatalf("%s: no REGISTRY block (`REGISTRY=\"` ... `\"`) with an entry — this registry "+
			"check would be vacuous", guard)
	}
	return reg
}

// TestDRPairSymmetry_RegistryCoversEveryStandbyHalf keeps the registry honest:
// any chart template in the catalog that emits a CNPG `bootstrap.pg_basebackup`
// stanza renders one half of a pair. Each must be registered in the guard's
// REGISTRY with mechanism `continuum` (ADR-0027 R5), and every pair rendered
// here must be a registered chart. A chart this file does not render
// (bp-wordpress-tenant) is proven by the guard's own Phase-2 case.
func TestDRPairSymmetry_RegistryCoversEveryStandbyHalf(t *testing.T) {
	root := repoRoot(t)
	reg := drGuardRegistry(t, root)

	registeredCharts := map[string]bool{}
	for path, e := range reg {
		registeredCharts[e[0]] = true
		if e[1] != "continuum" {
			t.Errorf("guard REGISTRY declares mechanism %q for %s, want continuum: ADR-0027 R5 gives every "+
				"group to the Continuum, and the dr-promoter is deleted (CTL-810)", e[1], path)
		}
		if _, err := os.Stat(filepath.Join(root, path)); err != nil {
			t.Errorf("guard REGISTRY path does not exist: %s (registry rot)", path)
		}
	}

	covered := map[string]bool{}
	for _, c := range drPairs() {
		covered[c.chart] = true
		if !registeredCharts[c.chart] {
			t.Errorf("%s: chart %s is rendered here as a DR pair but is not in the guard's REGISTRY", c.pair, c.chart)
		}
	}

	var found []string
	for _, dir := range []string{"platform", "products"} {
		walkErr := filepath.Walk(filepath.Join(root, dir), func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			if ext := filepath.Ext(path); ext != ".yaml" && ext != ".tpl" {
				return nil
			}
			b, rerr := os.ReadFile(path)
			if rerr != nil {
				return nil
			}
			for _, line := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "pg_basebackup:") {
					rel, _ := filepath.Rel(root, path)
					found = append(found, rel)
					return nil
				}
			}
			return nil
		})
		if walkErr != nil {
			t.Fatalf("walk %s: %v", dir, walkErr)
		}
	}

	if len(found) == 0 {
		t.Fatal("detector matched ZERO templates — the pg_basebackup signature changed and this " +
			"registry check is now vacuous. Fix the detector before trusting a green run.")
	}
	sort.Strings(found)
	t.Logf("standby-half renderers: %v", found)

	for _, f := range found {
		chart := f
		if i := strings.Index(f, "/templates/"); i > 0 {
			chart = f[:i]
		}
		e, ok := reg[f]
		if !ok {
			t.Errorf("UNREGISTERED DR pair: %s (chart %s). It renders a CNPG standby half, so the Continuum "+
				"moves it on a region kill — register it (mechanism continuum) in the REGISTRY of "+
				"scripts/check-dr-pairs-declare-promotion.sh and assert its halves render no actor of "+
				"their own (ADR-0027 R5).", f, chart)
			continue
		}
		if e[0] != chart {
			t.Errorf("guard REGISTRY files %s under chart %s, but it lives in %s", f, e[0], chart)
		}
		if !covered[chart] {
			t.Logf("%s: not rendered here; the guard's Phase-2 case for %s proves it renders no actor", f, chart)
		}
	}
}

func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

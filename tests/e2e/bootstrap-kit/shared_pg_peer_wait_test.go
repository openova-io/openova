package bootstrapkit

// The shared database's releases do not wait on what only the peer region can
// make ready (the pre-merge install on main, 3 December 2026).
//
// Flux 2.8 (helm-controller 1.5) waits on every object of a release with
// kstatus, the default `poller` wait strategy: "Health checks now default to
// using kstatus for assessing readiness and failures of applied resources"
// (fluxcd/helm-controller CHANGELOG, 1.5.0). The Helm v3 wait of Flux 2.4 read
// no custom resource. Kit slots 16a, 16c and 16d keep Helm's wait, and
// bp-postgres renders the objects of SEC-231: in the primary of two regions a
// PushSecret per role password that writes only into each peer's store
// (ClusterSecretStore vault-<peer>), in a secondary an ExternalSecret per
// Secret that reads what the primary pushed. Both are ready only once the
// cluster mesh connects the regions, and the parent connects it after the
// primary's kit is Ready. On that install region A's release timed out on
// "PushSecret/shared-data/shared-pg-harbor-e1 status: 'InProgress'", region
// B's on its ExternalSecrets, and the mesh never came.
//
// Each slot gives spec.healthCheckExprs for those two kinds. The tests judge
// objects with the slot's expressions as the helm-controller does
// (fluxcd/pkg runtime/cel, StatusEvaluator), under the status External
// Secrets 0.16.2 gives them before the mesh:
//
//	P1  the slot keeps Helm's wait: no install or upgrade disableWait, and the
//	    wait strategy is the poller (unset, or poller).
//	P2  primary: a PushSecret that writes only into peers' stores is Current
//	    while it is not Ready (Errored: connection refused), and before
//	    External Secrets wrote any status.
//	P3  primary: an ExternalSecret is still waited on: InProgress while not
//	    Ready or without status, Current once Ready.
//	P4  secondary: an ExternalSecret is Current while not Ready (its value is
//	    born in the peer), and Current once Ready.
//	P5  narrow: a PushSecret that also writes into the region's own store
//	    (SecretStore openbao) and is not Ready stays InProgress, and a kind
//	    without an expression keeps the kstatus reading the install measured
//	    (Ready False is InProgress).
//
// TestSharedPgPeerWait_ExpressionsJudge applies P1 to P5 to objects of the
// shape the chart renders and needs no helm; TestSharedPgPeerWait_OnTheRender
// renders bp-postgres with each slot's values for both sides and applies P2 to
// P4 to every PushSecret and ExternalSecret of the render.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/ext"
	"gopkg.in/yaml.v3"
)

// pgwSlots are the kit slots that install bp-postgres into shared-data.
var pgwSlots = []string{"16a-bp-postgres-shared.yaml", "16c-bp-postgres-shared-b.yaml", "16d-bp-postgres-shared-c.yaml"}

// pgwRegions: two regions, as the local pack names them; self per side.
const pgwRegions = `[{"cloudRegion":"local-region-a-rtz-prod"},{"cloudRegion":"local-region-b-rtz-prod"}]`

var pgwSelf = map[string]string{"primary": "local-region-a-rtz-prod", "secondary": "local-region-b-rtz-prod"}

const pgwPeerStore = "vault-local-region-b-rtz-prod"

// pgwVars are the variables of the kit Kustomization of one side.
func pgwVars(side string) map[string]string {
	// Every other variable of the slots takes its default: a fresh install,
	// before the parent's database-pair switch.
	return map[string]string{
		"SOVEREIGN_ENABLE_SHARED_PG":       "true",
		"SOVEREIGN_REGION_ROLE":            side,
		"SOVEREIGN_REGION_CANONICAL_LABEL": pgwSelf[side],
		"SOVEREIGN_REGIONS_JSON":           pgwRegions,
	}
}

// pgwVariable is a variable of Flux's post-build substitution.
var pgwVariable = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?:(:?[=-])([^}]*))?\}`)

// pgwSubstitute applies Flux's post-build substitution with vars: a variable
// that is set and not empty gives its value, else a default gives the default;
// a variable without a default that is not set is left, for
// ftbWithoutBareVariables.
func pgwSubstitute(s string, vars map[string]string) string {
	for i := 0; i < 5; i++ {
		next := pgwVariable.ReplaceAllStringFunc(s, func(m string) string {
			p := pgwVariable.FindStringSubmatch(m)
			if v := vars[p[1]]; v != "" {
				return v
			}
			if p[2] == "" {
				return m
			}
			return p[3]
		})
		if next == s {
			break
		}
		s = next
	}
	return s
}

// pgwRelease reads the HelmRelease of a slot file, substituted for one side.
func pgwRelease(t *testing.T, slot, side string) map[string]any {
	t.Helper()
	return pgwReleaseWith(t, slot, pgwVars(side))
}

// pgwReleaseWith reads the HelmRelease of a slot file, substituted with vars.
func pgwReleaseWith(t *testing.T, slot string, vars map[string]string) map[string]any {
	t.Helper()
	path := filepath.Join(repoRoot(t), "clusters", "_template", "bootstrap-kit", slot)
	raw, err := os.ReadFile(path) //nolint:gosec // a slot file of this repository
	if err != nil {
		t.Fatalf("read %s: %v", slot, err)
	}
	dec := yaml.NewDecoder(strings.NewReader(pgwSubstitute(string(raw), vars)))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("%s: %v", slot, err)
		}
		if doc != nil && doc["kind"] == "HelmRelease" {
			return doc
		}
	}
	t.Fatalf("%s holds no HelmRelease", slot)
	return nil
}

// pgwCheck is one entry of spec.healthCheckExprs.
type pgwCheck struct {
	group, kind                 string
	current, inProgress, failed string
}

func pgwGroup(apiVersion string) string {
	if i := strings.Index(apiVersion, "/"); i >= 0 {
		return apiVersion[:i]
	}
	return ""
}

// pgwChecks reads spec.healthCheckExprs; like the controller it refuses an
// entry without current and two entries for one group and kind.
func pgwChecks(hr map[string]any) ([]pgwCheck, error) {
	raw, _ := ftbDig(hr, "spec", "healthCheckExprs").([]any)
	var out []pgwCheck
	seen := map[string]bool{}
	for i, e := range raw {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("healthCheckExprs[%d] is not a map", i)
		}
		var c pgwCheck
		av, _ := m["apiVersion"].(string)
		c.group = pgwGroup(av)
		c.kind, _ = m["kind"].(string)
		c.current, _ = m["current"].(string)
		c.inProgress, _ = m["inProgress"].(string)
		c.failed, _ = m["failed"].(string)
		if c.current == "" {
			return nil, fmt.Errorf("healthCheckExprs[%d] (%s %s) has no current expression", i, av, c.kind)
		}
		if seen[c.group+"/"+c.kind] {
			return nil, fmt.Errorf("healthCheckExprs[%d]: a second entry for %s %s", i, c.group, c.kind)
		}
		seen[c.group+"/"+c.kind] = true
		out = append(out, c)
	}
	return out, nil
}

// pgwEval evaluates one expression on an object as fluxcd/pkg runtime/cel
// NewExpression does for a health check: the same environment, the
// expression parsed (not compiled, so the object's top-level fields are its
// variables), and a result that must be a bool.
func pgwEval(expr string, obj map[string]any) (bool, error) {
	env, err := cel.NewEnv(
		cel.HomogeneousAggregateLiterals(),
		cel.EagerlyValidateDeclarations(true),
		cel.DefaultUTCTimeZone(true),
		cel.CrossTypeNumericComparisons(true),
		cel.OptionalTypes(),
		ext.Strings(),
		ext.Sets(),
		ext.Encoders(),
	)
	if err != nil {
		return false, err
	}
	ast, iss := env.Parse(expr)
	if iss != nil && iss.Err() != nil {
		return false, fmt.Errorf("parse %q: %w", expr, iss.Err())
	}
	prg, err := env.Program(ast, cel.EvalOptions(cel.OptOptimize), cel.InterruptCheckFrequency(100))
	if err != nil {
		return false, err
	}
	out, _, err := prg.Eval(obj)
	if err != nil {
		return false, err
	}
	b, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("%q gives %v, not a bool", expr, out)
	}
	return b, nil
}

// pgwVerdict is the status the helm-controller's wait gives an object:
// with an expression for its group and kind (a kind-less entry for the
// group otherwise), the StatusEvaluator's order inProgress, failed, current,
// InProgress when none holds and Unknown (not ready) when one cannot be
// evaluated; without one the kstatus reading the install measured for these
// kinds, Current only with condition Ready True.
func pgwVerdict(checks []pgwCheck, obj map[string]any) string {
	av, _ := obj["apiVersion"].(string)
	kind, _ := obj["kind"].(string)
	g := pgwGroup(av)
	var hc *pgwCheck
	for i := range checks {
		if checks[i].group == g && checks[i].kind == kind {
			hc = &checks[i]
		}
	}
	for i := range checks {
		if hc == nil && checks[i].group == g && checks[i].kind == "" {
			hc = &checks[i]
		}
	}
	if hc == nil {
		conds, _ := ftbDig(obj, "status", "conditions").([]any)
		for _, c := range conds {
			if m, _ := c.(map[string]any); m["type"] == "Ready" && m["status"] == "True" {
				return "Current"
			}
		}
		return "InProgress"
	}
	if og, ok := ftbDig(obj, "status", "observedGeneration").(int); ok {
		if gen, ok := ftbDig(obj, "metadata", "generation").(int); ok && og != gen {
			return "InProgress"
		}
	}
	for _, e := range []struct{ expr, status string }{{hc.inProgress, "InProgress"}, {hc.failed, "Failed"}, {hc.current, "Current"}} {
		if e.expr == "" {
			continue
		}
		ok, err := pgwEval(e.expr, obj)
		if err != nil {
			return "Unknown (" + err.Error() + ")"
		}
		if ok {
			return e.status
		}
	}
	return "InProgress"
}

// pgwReady is a status with condition Ready of the given status and reason.
func pgwReady(status, reason, message string) map[string]any {
	return map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": status, "reason": reason, "message": message}}}
}

// The statuses External Secrets writes before the mesh, as the install
// measured them under 0.10.7 (0.16.2 keeps those reasons and messages), and
// once synced (0.16.2's message).
var (
	pgwPushRefused = pgwReady("False", "Errored", "set secret failed: could not get secrets client for store "+pgwPeerStore+
		": Put \"http://openbao-local-region-b-rtz-prod.openbao.svc.cluster.local:8200/v1/auth/jwt-peer-local-region-a-rtz-prod/login\": dial tcp 10.96.82.192:8200: connect: connection refused")
	pgwExternalAbsent = pgwReady("False", "SecretSyncedError", "could not get secret data from provider")
	pgwSynced         = pgwReady("True", "SecretSynced", "secret synced")
)

// pgwWithStatus is a copy of obj with status st (none when st is nil).
func pgwWithStatus(obj, st map[string]any) map[string]any {
	out := make(map[string]any, len(obj)+1)
	for k, v := range obj {
		if k != "status" {
			out[k] = v
		}
	}
	if st != nil {
		out["status"] = st
	}
	return out
}

// pgwPush is a PushSecret of the library's shape writing into the given stores.
func pgwPush(refs ...[2]string) map[string]any {
	var r []any
	for _, x := range refs {
		r = append(r, map[string]any{"kind": x[0], "name": x[1]})
	}
	return map[string]any{
		"apiVersion": "external-secrets.io/v1alpha1", "kind": "PushSecret",
		"metadata": map[string]any{"name": "shared-pg-harbor-e1", "namespace": "shared-data"},
		"spec":     map[string]any{"updatePolicy": "IfNotExists", "deletionPolicy": "None", "secretStoreRefs": r},
	}
}

// pgwExternal is an ExternalSecret of the library's shape.
var pgwExternal = map[string]any{
	"apiVersion": "external-secrets.io/v1", "kind": "ExternalSecret",
	"metadata": map[string]any{"name": "shared-pg-harbor", "namespace": "shared-data"},
	"spec":     map[string]any{"secretStoreRef": map[string]any{"kind": "SecretStore", "name": "openbao"}},
}

// pgwKeepsWait applies P1 to a slot's HelmRelease.
func pgwKeepsWait(hr map[string]any) []string {
	var out []string
	for _, a := range []string{"install", "upgrade"} {
		if ftbDig(hr, "spec", a, "disableWait") == true {
			out = append(out, fmt.Sprintf("P1 spec.%s.disableWait is true: the release no longer waits on its own objects", a))
		}
	}
	if s, _ := ftbDig(hr, "spec", "waitStrategy", "name").(string); s != "" && s != "poller" {
		out = append(out, fmt.Sprintf("P1 spec.waitStrategy.name is %q: the kstatus wait on the Cluster and the region's own ExternalSecrets is gone", s))
	}
	return out
}

// pgwJudge applies P2 to P5 to a slot's checks for one side, on objects of
// the chart's shape.
func pgwJudge(checks []pgwCheck, side string) []string {
	var out []string
	want := func(rule, what string, obj map[string]any, status string) {
		if got := pgwVerdict(checks, obj); got != status {
			out = append(out, fmt.Sprintf("%s %s: the wait reads %s, want %s", rule, what, got, status))
		}
	}
	peer := pgwPush([2]string{"ClusterSecretStore", pgwPeerStore})
	own := pgwPush([2]string{"SecretStore", "openbao"}, [2]string{"ClusterSecretStore", pgwPeerStore})
	if side == "primary" {
		want("P2", "a PushSecret into the peer's store, refused before the mesh", pgwWithStatus(peer, pgwPushRefused), "Current")
		want("P2", "a PushSecret into the peer's store, before any status", pgwWithStatus(peer, nil), "Current")
		want("P3", "an ExternalSecret of this region's own value, not synced yet", pgwWithStatus(pgwExternal, pgwExternalAbsent), "InProgress")
		want("P3", "an ExternalSecret of this region's own value, synced", pgwWithStatus(pgwExternal, pgwSynced), "Current")
		if got := pgwVerdict(checks, pgwWithStatus(pgwExternal, nil)); got == "Current" {
			out = append(out, "P3 an ExternalSecret of this region's own value without any status: the wait reads Current, want not ready")
		}
	} else {
		want("P4", "an ExternalSecret of a value born in the peer, before the mesh", pgwWithStatus(pgwExternal, pgwExternalAbsent), "Current")
		want("P4", "an ExternalSecret of a value born in the peer, synced", pgwWithStatus(pgwExternal, pgwSynced), "Current")
	}
	want("P5", "a PushSecret that also writes into this region's store, not Ready", pgwWithStatus(own, pgwPushRefused), "InProgress")
	want("P5", "a PushSecret that also writes into this region's store, synced", pgwWithStatus(own, pgwSynced), "Current")
	cluster := map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "metadata": map[string]any{"name": "shared-pg"},
		"status": pgwReady("False", "ClusterIsNotReady", "Cluster Is Not Ready")}
	want("P5", "a CNPG Cluster (no expression), not Ready", cluster, "InProgress")
	return out
}

// TestSharedPgPeerWait_ExpressionsJudge applies P1 to P5 to each slot, for
// both sides, on objects of the chart's shape.
func TestSharedPgPeerWait_ExpressionsJudge(t *testing.T) {
	for _, slot := range pgwSlots {
		for _, side := range []string{"primary", "secondary"} {
			hr := pgwRelease(t, slot, side)
			checks, err := pgwChecks(hr)
			if err != nil {
				t.Errorf("%s (%s): %v", slot, side, err)
				continue
			}
			for _, p := range append(pgwKeepsWait(hr), pgwJudge(checks, side)...) {
				t.Errorf("%s (%s): %s", slot, side, p)
			}
		}
	}
}

// TestSharedPgPeerWait_ExpressionsCanFail proves the judge is not vacuous:
// a slot without the expressions, the shape before this repair, breaks P2
// and P4, and one that switches the wait off breaks P1.
func TestSharedPgPeerWait_ExpressionsCanFail(t *testing.T) {
	if len(pgwJudge(nil, "primary")) == 0 || len(pgwJudge(nil, "secondary")) == 0 {
		t.Error("without expressions the judge finds nothing: it cannot tell the waited-on install from the repaired one")
	}
	off := map[string]any{"spec": map[string]any{"install": map[string]any{"disableWait": true}, "waitStrategy": map[string]any{"name": "legacy"}}}
	if len(pgwKeepsWait(off)) != 2 {
		t.Errorf("P1 does not see a release that switched its wait off: %v", pgwKeepsWait(off))
	}
	broad := []pgwCheck{{group: "external-secrets.io", kind: "PushSecret", current: "true"}}
	if len(pgwJudge(broad, "primary")) == 0 {
		t.Error("P5 does not see an expression that stops waiting on every PushSecret")
	}
}

// TestSharedPgPeerWait_OnTheRender renders bp-postgres with each slot's values
// for both sides and applies P2 to P4 to every PushSecret and ExternalSecret
// of the render.
func TestSharedPgPeerWait_OnTheRender(t *testing.T) {
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	dir := filepath.Join(repoRoot(t), "platform", "postgres", "chart")
	ftbChartDeps(t, helmBin, dir)
	for _, slot := range pgwSlots {
		for _, side := range []string{"primary", "secondary"} {
			hr := pgwRelease(t, slot, side)
			checks, err := pgwChecks(hr)
			if err != nil {
				t.Errorf("%s (%s): %v", slot, side, err)
				continue
			}
			docs, err := pgwRender(t, helmBin, dir, hr)
			if err != nil {
				t.Errorf("%s (%s): %v", slot, side, err)
				continue
			}
			var pushes, externals int
			for _, d := range docs {
				name, _ := ftbDig(d, "metadata", "name").(string)
				switch d["kind"] {
				case "PushSecret":
					pushes++
					refs, _ := ftbDig(d, "spec", "secretStoreRefs").([]any)
					for _, r := range refs {
						if k, _ := ftbDig(r, "kind").(string); k != "ClusterSecretStore" {
							t.Errorf("%s (%s): PushSecret %s writes into %v, not only a peer's store: the render is not the one this test measures", slot, side, name, r)
						}
					}
					if got := pgwVerdict(checks, pgwWithStatus(d, pgwPushRefused)); got != "Current" {
						t.Errorf("%s (%s): P2 PushSecret %s, refused before the mesh: the wait reads %s, want Current", slot, side, name, got)
					}
				case "ExternalSecret":
					externals++
					rule, want := "P3", "InProgress"
					if side == "secondary" {
						rule, want = "P4", "Current"
					}
					if got := pgwVerdict(checks, pgwWithStatus(d, pgwExternalAbsent)); got != want {
						t.Errorf("%s (%s): %s ExternalSecret %s, not synced: the wait reads %s, want %s", slot, side, rule, name, got, want)
					}
					if got := pgwVerdict(checks, pgwWithStatus(d, pgwSynced)); got != "Current" {
						t.Errorf("%s (%s): %s ExternalSecret %s, synced: the wait reads %s, want Current", slot, side, rule, name, got)
					}
				}
			}
			switch {
			case side == "primary" && (pushes == 0 || externals == 0):
				t.Errorf("%s (primary): %d PushSecrets and %d ExternalSecrets rendered: nothing to measure (two regions should render both)", slot, pushes, externals)
			case side == "secondary" && (pushes != 0 || externals == 0):
				t.Errorf("%s (secondary): %d PushSecrets and %d ExternalSecrets rendered, want none and some", slot, pushes, externals)
			}
			t.Logf("%s (%s): %d PushSecrets, %d ExternalSecrets judged", slot, side, pushes, externals)
		}
	}
}

// pgwRender renders the slot's chart with its values, as the release does, on
// a cluster that serves the CNPG API and the given ones.
func pgwRender(t *testing.T, helmBin, dir string, hr map[string]any, apis ...string) ([]map[string]any, error) {
	t.Helper()
	values, _ := ftbDig(hr, "spec", "values").(map[string]any)
	text, err := yaml.Marshal(ftbWithoutBareVariables(values))
	if err != nil {
		return nil, err
	}
	file := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(file, text, 0o600); err != nil {
		return nil, err
	}
	release, _ := ftbDig(hr, "spec", "releaseName").(string)
	ns, _ := ftbDig(hr, "spec", "targetNamespace").(string)
	args := []string{"template", release, dir, "--namespace", ns, "--api-versions", "postgresql.cnpg.io/v1", "-f", file}
	for _, a := range apis {
		args = append(args, "--api-versions", a)
	}
	out, err := exec.Command(helmBin, args...).Output() //nolint:gosec // helm on PATH or HELM_BIN, arguments from the kit
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return nil, fmt.Errorf("helm template %s: %v\n%s", dir, err, ee.Stderr)
		}
		return nil, fmt.Errorf("helm template %s: %v", dir, err)
	}
	var docs []map[string]any
	dec := yaml.NewDecoder(strings.NewReader(string(out)))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("the render is not YAML: %v", err)
		}
		if doc != nil {
			docs = append(docs, doc)
		}
	}
	return docs, nil
}

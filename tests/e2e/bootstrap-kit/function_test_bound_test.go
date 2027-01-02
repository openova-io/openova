package bootstrapkit

// The bound of a function test in the kit (docs/RUNBOOKS.md section 4.5).
//
// Flux runs the test of a HelmRelease that sets spec.test.enable once after
// each install or upgrade, and a release whose test failed with
// spec.test.ignoreFailures counts as tested: Flux does not run the test again
// until the next upgrade. On a fresh install the releases arrive over about an
// hour, most install without waiting for their workloads
// (install.disableWait), and some components come up hours later, so one run
// of a test may end before its subject is up. The test is therefore a Job that
// runs again by itself until it passes, for seven days (B5), and Flux waits
// for it only for the test timeout (B2): the kit goes on, and a component that
// came up late is tested then, without a hand. One run of the test waits for
// its subject within a bound T. Every release of the kit that enables its test
// obeys:
//
//	B1  T is the install timeout of the release. T is
//	    spec.values.functionTest.timeoutSeconds, else the chart default of
//	    300 seconds; the install timeout is spec.install.timeout, else
//	    spec.timeout, else Flux's 5 minutes.
//	B2  Flux waits for the test no longer than for the install: the test
//	    timeout (spec.test.timeout, else spec.timeout, else 5 minutes) is at
//	    most the install timeout, and a failed test is ignored
//	    (spec.test.ignoreFailures): it neither holds the releases that depend
//	    on this one nor uninstalls or rolls back the component.
//	B3  A release whose test judges what another release delivers, and that
//	    cannot depend on it, has an install timeout no shorter than that
//	    release's (testNeeds).
//	B4  T is stated as a whole number of seconds, not as text.
//	B5  The test the chart renders with the release's values is one Job that
//	    runs again until it passes (restartPolicy OnFailure,
//	    activeDeadlineSeconds of seven days, a backoffLimit those days do not
//	    reach, no deadline of its Pod, no ttlSecondsAfterFinished), and no Pod
//	    is a test: a Pod that failed once would stand failed for ever. Where
//	    the release states T the chart reads it: another T gives another Job.
//	    (Each chart's render test proves that the wait ends 60 seconds before
//	    T.) Every targetPath of the release's valuesFrom, which Flux reads
//	    from the cluster at install, gets a stand-in value in the render, and
//	    a value that is only a variable without a default, which the
//	    cluster's variables supply, is left to the chart's default.
//	B6  A test that judges what a later release or Kustomization brings
//	    (testNeeds, testAsksLater) makes Flux wait at most one minute
//	    (spec.test.timeout): a wait holds one of the few places of
//	    helm-controller, and the release waited for may need that place. The
//	    Job goes on asking until it passes, so nothing is judged less.
//
// owed lists the releases that break B1 to B3 and that a later change repairs.
// The list only shrinks: a release on it that breaks no rule any more fails
// the test until it is removed, and a name that is not a tested release of the
// kit fails it too. A release that is not on it and breaks a rule fails it.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// The chart default of T (docs/RUNBOOKS.md section 4.5) and Flux's
// default of spec.timeout, which spec.install.timeout and spec.test.timeout
// fall back to.
const (
	ftbChartDefault = 300 * time.Second
	ftbFluxDefault  = 5 * time.Minute
)

// testNeeds names, for a release whose function test judges what another
// release delivers, that release. bp-plane-isolation's test needs a ready
// address of bp-keycloak's Service (functionTest.target of
// platform/plane-isolation/chart/templates/tests/function-test.yaml), and a
// dependsOn on bp-keycloak would put the isolation policies behind the identity
// service.
var testNeeds = map[string]string{
	"bp-plane-isolation": "bp-keycloak",
}

// testAsksLater names, for a release whose function test judges what a later
// object that is no HelmRelease brings, that object. The routes of
// bp-catalyst-secondary-edge are judged by the Gateway that accepts
// them, which the Flux Kustomization sovereign-tls applies, and that one waits
// for the kit.
var testAsksLater = map[string]string{
	"bp-catalyst-secondary-edge": "Kustomization/sovereign-tls",
}

// ftbPlace is the longest wait of B6.
const ftbPlace = time.Minute

// owed: the tested releases of the kit whose function test is still bounded by
// the chart default of 300 seconds under a longer install timeout. They have
// not been measured failing for that reason. bp-openbao, bp-reloader and
// bp-valkey, which did fail their test on the fresh two-region installs of
// 20 November 2026 (a role written a minute late, a change made before
// Reloader watched, a primary that answered after the deadline), left the list
// with SVC-139; bp-catalyst-platform left it with SVC-138, which gave the
// umbrella its first function test.
var owed = map[string]bool{
	"bp-cert-manager":           true,
	"bp-cert-manager-issuers":   true,
	"bp-cilium":                 true,
	"bp-cnpg":                   true,
	"bp-cnpg-pair":              true,
	"bp-continuum":              true,
	"bp-crossplane":             true,
	"bp-crossplane-claims":      true,
	"bp-external-dns":           true,
	"bp-external-secrets":       true,
	"bp-flux":                   true,
	"bp-gateway-api":            true,
	"bp-gitea":                  true,
	"bp-harbor":                 true,
	"bp-keycloak":               true,
	"bp-kyverno":                true,
	"bp-kyverno-policies":       true,
	"bp-oidc-gate":              true,
	"bp-postgres-shared":        true,
	"bp-postgres-shared-b":      true,
	"bp-postgres-shared-c":      true,
	"bp-powerdns":               true,
	"bp-reflector":              true,
	"bp-self-sovereign-cutover": true,
	"bp-sovereign-tls-vars":     true,
}

// ftbRelease is one HelmRelease of the kit that enables its test, with the
// values rule B1 to B5 read and where each came from.
type ftbRelease struct {
	File, Name, Chart, ReleaseName, Namespace string
	Install, Test                             time.Duration
	InstallFrom, TestFrom                     string
	Ignore                                    bool // B2: spec.test.ignoreFailures
	Bound                                     time.Duration
	BoundFrom                                 string
	BoundBad                                  string // B4: the stated value when it is not a whole number
	Values                                    map[string]any
	StandIns                                  []string        // B5: the targetPath of every valuesFrom entry
	Excluded                                  map[string]bool // B5: the hooks spec.test.filters takes out
}

func ftbDig(v any, path ...string) any {
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

// ftbDuration reads the first of the given fields that is set, else the
// fallback. It returns the value and the field it came from.
func ftbDuration(doc map[string]any, fallback time.Duration, fields ...[]string) (time.Duration, string, error) {
	for _, f := range fields {
		raw := ftbDig(doc, f...)
		if raw == nil {
			continue
		}
		s, ok := raw.(string)
		if !ok {
			return 0, "", fmt.Errorf("%s is %v, not a duration", strings.Join(f, "."), raw)
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return 0, "", fmt.Errorf("%s: %w", strings.Join(f, "."), err)
		}
		return d, strings.Join(f, "."), nil
	}
	return fallback, "Flux's default", nil
}

// ftbParse reads every HelmRelease of a kit text that enables its test, and
// adds the install timeout of every HelmRelease of the text to installs.
func ftbParse(file string, raw []byte, installs map[string]time.Duration) ([]ftbRelease, error) {
	var out []ftbRelease
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		if doc == nil || doc["kind"] != "HelmRelease" {
			continue
		}
		r := ftbRelease{File: file}
		r.Name, _ = ftbDig(doc, "metadata", "name").(string)
		var err error
		if r.Install, r.InstallFrom, err = ftbDuration(doc, ftbFluxDefault, []string{"spec", "install", "timeout"}, []string{"spec", "timeout"}); err != nil {
			return nil, fmt.Errorf("%s %s: %w", file, r.Name, err)
		}
		installs[r.Name] = r.Install
		if ftbDig(doc, "spec", "test", "enable") != true {
			continue
		}
		r.Ignore = ftbDig(doc, "spec", "test", "ignoreFailures") == true
		r.Chart, _ = ftbDig(doc, "spec", "chart", "spec", "chart").(string)
		r.ReleaseName, _ = ftbDig(doc, "spec", "releaseName").(string)
		r.Namespace, _ = ftbDig(doc, "spec", "targetNamespace").(string)
		r.Values, _ = ftbDig(doc, "spec", "values").(map[string]any)
		filters, _ := ftbDig(doc, "spec", "test", "filters").([]any)
		for _, f := range filters {
			if name, _ := ftbDig(f, "name").(string); name != "" && ftbDig(f, "exclude") == true {
				if r.Excluded == nil {
					r.Excluded = map[string]bool{}
				}
				r.Excluded[name] = true
			}
		}
		entries, _ := ftbDig(doc, "spec", "valuesFrom").([]any)
		for _, e := range entries {
			if p, _ := ftbDig(e, "targetPath").(string); p != "" {
				r.StandIns = append(r.StandIns, p)
			}
		}
		if r.Test, r.TestFrom, err = ftbDuration(doc, ftbFluxDefault, []string{"spec", "test", "timeout"}, []string{"spec", "timeout"}); err != nil {
			return nil, fmt.Errorf("%s %s: %w", file, r.Name, err)
		}
		r.Bound, r.BoundFrom = ftbChartDefault, "the chart default"
		if raw := ftbDig(r.Values, "functionTest", "timeoutSeconds"); raw != nil {
			if n, ok := raw.(int); ok {
				r.Bound, r.BoundFrom = time.Duration(n)*time.Second, "spec.values.functionTest.timeoutSeconds"
			} else {
				r.BoundBad = fmt.Sprintf("%v", raw)
			}
		}
		out = append(out, r)
	}
	return out, nil
}

func ftbSeconds(d time.Duration) string { return fmt.Sprintf("%d s", int(d.Seconds())) }

// ftbFindings applies B1 to B4 and B6 to the tested releases: release name ->
// findings. installs holds the install timeout of every release of the kit.
func ftbFindings(rels []ftbRelease, installs map[string]time.Duration, needs, later map[string]string) map[string][]string {
	out := map[string][]string{}
	add := func(r ftbRelease, format string, a ...any) {
		out[r.Name] = append(out[r.Name], fmt.Sprintf("%s (%s): ", r.Name, r.File)+fmt.Sprintf(format, a...))
	}
	for _, r := range rels {
		if r.BoundBad != "" {
			add(r, "B4 spec.values.functionTest.timeoutSeconds is %q, not a whole number of seconds", r.BoundBad)
		} else if r.Bound != r.Install {
			add(r, "B1 T is %s (%s) but the install timeout is %s (%s): the test gives up before the release may still be installing",
				ftbSeconds(r.Bound), r.BoundFrom, ftbSeconds(r.Install), r.InstallFrom)
		}
		if r.Test > r.Install {
			add(r, "B2 the test timeout is %s (%s), longer than the install timeout %s (%s)",
				ftbSeconds(r.Test), r.TestFrom, ftbSeconds(r.Install), r.InstallFrom)
		}
		if !r.Ignore {
			add(r, "B2 spec.test.ignoreFailures is not true: a failed test holds the kit and starts the remediation of a component that is up")
		}
		for _, asks := range []map[string]string{needs, later} {
			if other, ok := asks[r.Name]; ok && r.Test > ftbPlace {
				add(r, "B6 its test judges what %s brings later, and Flux waits %s (%s) for it: the wait holds a place of helm-controller; at most %s",
					other, ftbSeconds(r.Test), r.TestFrom, ftbSeconds(ftbPlace))
			}
		}
		if other, ok := needs[r.Name]; ok {
			install, found := installs[other]
			switch {
			case !found:
				add(r, "B3 its test needs %s, which is not a release of the kit", other)
			case r.Install < install:
				add(r, "B3 its test needs what %s delivers, whose install timeout is %s, but its own is %s",
					other, ftbSeconds(install), ftbSeconds(r.Install))
			}
		}
	}
	return out
}

// ftbOwed checks the findings against the owed list: the problems that fail
// the test, and the findings of owed releases, which are reported only.
func ftbOwed(rels []ftbRelease, findings map[string][]string, owedList map[string]bool) (problems, reported []string) {
	tested := map[string]bool{}
	for _, r := range rels {
		tested[r.Name] = true
	}
	for name, f := range findings {
		if owedList[name] {
			reported = append(reported, f...)
		} else {
			problems = append(problems, f...)
		}
	}
	for name := range owedList {
		switch {
		case !tested[name]:
			problems = append(problems, fmt.Sprintf("%s is owed but is not a release of the kit that enables its test: remove it from owed", name))
		case len(findings[name]) == 0:
			problems = append(problems, fmt.Sprintf("%s is owed but breaks no rule any more: remove it from owed (the list only shrinks)", name))
		}
	}
	sort.Strings(problems)
	sort.Strings(reported)
	return problems, reported
}

// ftbKit reads every tested HelmRelease of clusters/_template/bootstrap-kit,
// and the install timeout of every HelmRelease of the kit.
func ftbKit(t *testing.T) ([]ftbRelease, map[string]time.Duration) {
	t.Helper()
	root := repoRoot(t)
	files, err := filepath.Glob(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no slot file of the kit: %v", err)
	}
	var rels []ftbRelease
	installs := map[string]time.Duration{}
	for _, f := range files {
		raw, err := os.ReadFile(f) //nolint:gosec // a slot file of this repository
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		got, err := ftbParse(filepath.Base(f), raw, installs)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		rels = append(rels, got...)
	}
	if len(rels) < 30 {
		t.Fatalf("the kit has %d HelmReleases that enable their test; expected the 39 or so the kit carries: the reader is broken", len(rels))
	}
	return rels, installs
}

// TestFunctionTestBound_KitHoldsTheBound applies B1 to B4 and B6 to every tested
// release of the kit, with the owed list.
func TestFunctionTestBound_KitHoldsTheBound(t *testing.T) {
	rels, installs := ftbKit(t)
	findings := ftbFindings(rels, installs, testNeeds, testAsksLater)
	tested := map[string]bool{}
	for _, r := range rels {
		tested[r.Name] = true
	}
	for name := range testAsksLater {
		if !tested[name] {
			t.Errorf("testAsksLater names %s, which is not a tested release of the kit", name)
		}
	}
	problems, reported := ftbOwed(rels, findings, owed)
	for _, line := range reported {
		t.Logf("owed: %s", line)
	}
	t.Logf("%d tested releases; %d owed with %d findings", len(rels), len(owed), len(reported))
	for _, p := range problems {
		t.Error(p)
	}
}

// ftbSovereign holds the variables every Sovereign has and that a chart may
// refuse to render without, where ftbWithoutBareVariables does not reach:
// inside a longer value (bp-model-gateway checks meter.eventSource,
// model-gateway/<sovereign-fqdn>/<region-id>) or inside a list (bp-seaweedfs
// refuses a StorageClass without a provisioner). It also switches on what an
// installation may leave off (the database pair, the models), so that the test
// of such a component is rendered and read too. A release that installs only
// where the Sovereign uses it has no variable: ftbSwitchedOn holds it.
var ftbSovereign = map[string]string{
	"SOVEREIGN_FQDN":                   "t1.example.org",
	"SOVEREIGN_REGION_KEY":             "region-a",
	"CLOUD_STORAGE_DRIVER":             "csi.example.org",
	"CLUSTER_MESH_NAME":                "region-a",
	"PARENT_DOMAINS_YAML":              `[{name: "t1.example.org", role: "primary"}]`,
	"SOVEREIGN_ENABLE_CNPG_PAIR":       "true",
	"SOVEREIGN_ENABLE_SHARED_PG":       "true",
	"SOVEREIGN_REGION_CANONICAL_LABEL": "region-a",
	"SOVEREIGN_REGIONS_JSON":           `["region-a", "region-b"]`,
	"SOVEREIGN_PRIMARY_REGION":         "region-a",
	"SOVEREIGN_REPLICA_REGION":         "region-b",
	"CONTINUUM_ENABLED":                "true",
	"MODEL_PLANE_CHAT":                 "true",
	"MODEL_PLANE_EMBEDDINGS":           "true",
	"MODEL_PLANE_TRANSCRIPTION":        "true",
}

// TestFunctionTestBound_ModelServersHaveTimeForTheirFirstStart: the first
// start of a model server pulls an image of 0.8 to 1.4 GB and fetches its
// models before it can answer. B1 alone would accept 5 minutes on both sides,
// which such a start does not meet: the release would be uninstalled and start
// again while the hand-over waits for it.
func TestFunctionTestBound_ModelServersHaveTimeForTheirFirstStart(t *testing.T) {
	const need = 30 * time.Minute
	rels, _ := ftbKit(t)
	seen := map[string]bool{}
	for _, r := range rels {
		if r.Name != "bp-bge" && r.Name != "bp-speech" {
			continue
		}
		seen[r.Name] = true
		if r.Install < need {
			t.Errorf("%s (%s): the install timeout is %s, and the first start of a model server needs %s", r.Name, r.File, r.Install, need)
		}
		if r.Bound < need {
			t.Errorf("%s (%s): the function test waits %s for the server, and its first start needs %s", r.Name, r.File, r.Bound, need)
		}
	}
	for _, name := range []string{"bp-bge", "bp-speech"} {
		if !seen[name] {
			t.Errorf("the kit has no tested release %s", name)
		}
	}
}

// ftbSwitchedOn names the releases that install nothing with the kit's own
// values: the switch and the literal the slot sets it to, which is false for a
// release an overlay switches on, and true for one that installs only where the
// Sovereign uses it. The chart is rendered with the other value, so that its
// function test is read too. The chat model is not among them any more: a
// variable of the Sovereign switches it on (MODEL_PLANE_CHAT in ftbSovereign).
var ftbSwitchedOn = map[string]struct {
	key  string
	slot bool
}{"bp-notification": {"onlyWhenUsed", true}}

// ftbSwitchOn returns values with the switch of the release name turned, and
// values itself for a release that has none. It fails where the slot does not
// hold the literal listed: a switch a variable sets belongs in ftbSovereign,
// and only while a program of the Sovereign sets that variable.
func ftbSwitchOn(name string, values map[string]any) (map[string]any, error) {
	s, ok := ftbSwitchedOn[name]
	if !ok {
		return values, nil
	}
	if on, isBool := values[s.key].(bool); !isBool || on != s.slot {
		return nil, fmt.Errorf("ftbSwitchedOn lists %s as installed switched off, but its slot sets %s: %v, not the literal %v", name, s.key, values[s.key], s.slot)
	}
	out := ftbCopy(values)
	out[s.key] = !s.slot
	return out, nil
}

// ftbSubstitute applies Flux's post-build substitution with the variables of
// ftbSovereign set and no other: ${NAME:=default}, ${NAME:-default},
// ${NAME=default} and ${NAME-default} give the default, ${NAME} gives the empty
// text.
var ftbVariable = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::?[=-]((?:[^{}]|\$?\{[^{}]*\})*))?\}`)

func ftbSubstitute(s string) string {
	// A default may hold a further ${...}: the inner one is left by the first
	// pass, so substitute until nothing changes.
	for i := 0; i < 5; i++ {
		next := ftbVariable.ReplaceAllStringFunc(s, func(m string) string {
			f := ftbVariable.FindStringSubmatch(m)
			if v, ok := ftbSovereign[f[1]]; ok {
				return v
			}
			return f[2]
		})
		if next == s {
			break
		}
		s = next
	}
	return s
}

// ftbServed are the kinds an installation serves and a chart asks for before it
// renders: bp-postgres the database operator's, bp-cilium the Gateway API's.
var ftbServed = []string{
	"postgresql.cnpg.io/v1",
	"gateway.networking.k8s.io/v1/GatewayClass",
	"gateway.networking.k8s.io/v1/Gateway",
	"gateway.networking.k8s.io/v1/HTTPRoute",
	"gateway.networking.k8s.io/v1/GRPCRoute",
	"gateway.networking.k8s.io/v1/TLSRoute",
	"gateway.networking.k8s.io/v1/ReferenceGrant",
	"gateway.networking.k8s.io/v1/BackendTLSPolicy",
}

// ftbBareVariable is a value that is only a variable without a default.
var ftbBareVariable = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$`)

// ftbWithoutBareVariables returns a copy of values without every key whose
// value is only a variable without a default that ftbSovereign lacks. The cluster's variables supply
// such a value at install, as a ConfigMap supplies a valuesFrom target, and a
// render has not got them: the empty text would be null, which removes the
// chart's default of the key. Without the key the chart's default holds.
func ftbWithoutBareVariables(values map[string]any) map[string]any {
	out := make(map[string]any, len(values))
	for k, x := range values {
		switch v := x.(type) {
		case map[string]any:
			x = ftbWithoutBareVariables(v)
		case string:
			if f := ftbBareVariable.FindStringSubmatch(v); f != nil && ftbSovereign[f[1]] == "" {
				continue
			}
		}
		out[k] = x
	}
	return out
}

// ftbStandIn is the value B5 gives a valuesFrom target. Flux reads the value
// from a ConfigMap or Secret of the cluster at install, which a render has
// not got, and a chart's test may render only when it is set: bp-openbao's
// needs seal.stanza, which slot 08 takes from the ConfigMap
// sovereign-seal-profile. It is an address, because bp-network-policies reads
// one from its target objectStorageEndpoint.
const ftbStandIn = "https://stand-in.example.org"

func ftbCopy(v map[string]any) map[string]any {
	out := make(map[string]any, len(v))
	for k, x := range v {
		if m, ok := x.(map[string]any); ok {
			x = ftbCopy(m)
		}
		out[k] = x
	}
	return out
}

// ftbWithStandIns returns a copy of values in which every target path that
// values does not set holds ftbStandIn. Flux merges spec.values over
// valuesFrom, so a value the release sets wins. A key may name the first entry
// of a list, "list[0]". A path that is not a plain dotted one otherwise (another
// index or an escape of Helm's --set syntax) is refused.
func ftbWithStandIns(values map[string]any, paths []string) (map[string]any, error) {
	out := ftbCopy(values)
	for _, p := range paths {
		keys := strings.Split(p, ".")
		for _, k := range keys {
			if k = strings.TrimSuffix(k, "[0]"); k == "" || strings.ContainsAny(k, `[]\=,`) {
				return nil, fmt.Errorf("B5 the valuesFrom targetPath %q is not a plain dotted path: the render cannot give it a stand-in value", p)
			}
		}
		m := out
		for i, k := range keys {
			name, first := strings.CutSuffix(k, "[0]")
			at, set := m[name], func(v any) { m[name] = v }
			if first {
				list, ok := at.([]any)
				if !ok && at != nil {
					return nil, fmt.Errorf("B5 the valuesFrom targetPath %q: %s is set in spec.values and is not a list", p, name)
				}
				if list = slices.Clone(list); len(list) == 0 {
					list = []any{nil}
				}
				m[name] = list
				at, set = list[0], func(v any) { list[0] = v }
			}
			if i == len(keys)-1 {
				if at == nil {
					set(ftbStandIn)
				}
				break
			}
			next, ok := at.(map[string]any)
			if !ok && at != nil {
				return nil, fmt.Errorf("B5 the valuesFrom targetPath %q: %s is set in spec.values and is not a map", p, k)
			}
			if first || !ok {
				next = ftbCopy(next)
				set(next)
			}
			m = next
		}
	}
	return out, nil
}

// The days a function test goes on, and the runs those days cannot reach: the
// kubelet waits up to five minutes between two runs of a container, so seven
// days hold about 2016 (scripts/check-function-test.py rule FT8).
const (
	ftbDeadline = 7 * 24 * 60 * 60
	ftbBackoff  = 2100
)

// ftbTestJob applies B5 to a render: the one function test Job, or what is
// wrong with it. excluded holds the names the release's test filters take out:
// Flux does not run them.
func ftbTestJob(docs []map[string]any, excluded map[string]bool) (job map[string]any, finding string) {
	var jobs []map[string]any
	for _, d := range docs {
		if name, _ := ftbDig(d, "metadata", "name").(string); excluded[name] {
			continue
		}
		hooks, _ := ftbDig(d, "metadata", "annotations", "helm.sh/hook").(string)
		isTest := false
		for _, h := range strings.Split(hooks, ",") {
			isTest = isTest || strings.TrimSpace(h) == "test"
		}
		labelled := ftbDig(d, "metadata", "labels", "catalyst.openova.io/function-test") == "true"
		switch {
		case d["kind"] == "Pod" && (isTest || labelled):
			return nil, fmt.Sprintf("B5 the test %v is a Pod: it runs once and a late component leaves it failed for ever", ftbDig(d, "metadata", "name"))
		case d["kind"] == "Job" && isTest && labelled:
			jobs = append(jobs, d)
		}
	}
	if len(jobs) != 1 {
		return nil, fmt.Sprintf("B5 the chart renders %d function test Jobs with the release's values, not 1", len(jobs))
	}
	spec := []string{"spec", "template", "spec"}
	if got := ftbDig(jobs[0], append(spec, "restartPolicy")...); got != "OnFailure" {
		return nil, fmt.Sprintf("B5 the test's restartPolicy is %v, not OnFailure: a late component leaves failed Pods behind", got)
	}
	if got := ftbDig(jobs[0], append(spec, "activeDeadlineSeconds")...); got != nil {
		return nil, fmt.Sprintf("B5 the test's Pod has a deadline of its own (%v): it ends the test before a late component is up", got)
	}
	if got := ftbDig(jobs[0], "spec", "activeDeadlineSeconds"); got != ftbDeadline {
		return nil, fmt.Sprintf("B5 the test Job's activeDeadlineSeconds is %v, not %d (seven days)", got, ftbDeadline)
	}
	if got := ftbDig(jobs[0], "spec", "backoffLimit"); got != ftbBackoff {
		return nil, fmt.Sprintf("B5 the test Job's backoffLimit is %v, not %d", got, ftbBackoff)
	}
	if got := ftbDig(jobs[0], "spec", "ttlSecondsAfterFinished"); got != nil {
		return nil, fmt.Sprintf("B5 the test Job has ttlSecondsAfterFinished %v: its result would vanish", got)
	}
	return jobs[0], ""
}

// ftbChartDeps builds the dependencies of a chart once, and only when its
// charts/ holds no archive. `helm dependency build` without a Chart.lock
// fetches from a chart repository that was never added, but with the
// Chart.lock an earlier build wrote (a render test of the same chart) it
// refuses one: "no repository definition". A charts/ that holds an archive
// may still lack a file:// library (bp-keycloak vendors its upstream chart and
// takes platform/secrets-lib by its path, SEC-221): each such library is
// packaged from its folder, as the source build does.
func ftbChartDeps(t *testing.T, helmBin, dir string) {
	t.Helper()
	if archives, _ := filepath.Glob(filepath.Join(dir, "charts", "*.tgz")); len(archives) > 0 {
		chartDepsBuilt.Store(dir, true)
		ftbPackLibraries(t, helmBin, dir)
		return
	}
	ensureChartDeps(t, helmBin, dir)
}

// ftbPackLibraries packages into charts/ each file:// dependency of the chart
// that charts/ holds neither as <name>-*.tgz nor as <name>/Chart.yaml.
func ftbPackLibraries(t *testing.T, helmBin, dir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "Chart.yaml")) //nolint:gosec // a Chart.yaml of this repository
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Dependencies []struct {
			Name       string `yaml:"name"`
			Repository string `yaml:"repository"`
		} `yaml:"dependencies"`
	}
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("%s/Chart.yaml: %v", dir, err)
	}
	for _, d := range c.Dependencies {
		path, local := strings.CutPrefix(d.Repository, "file://")
		if !local {
			continue
		}
		archives, _ := filepath.Glob(filepath.Join(dir, "charts", d.Name+"-*.tgz"))
		if _, err := os.Stat(filepath.Join(dir, "charts", d.Name, "Chart.yaml")); len(archives) > 0 || err == nil {
			continue
		}
		if out, err := exec.Command(helmBin, "package", filepath.Join(dir, filepath.FromSlash(path)), "-d", filepath.Join(dir, "charts")).CombinedOutput(); err != nil { //nolint:gosec // helm on PATH or HELM_BIN, a library folder of this repository
			t.Fatalf("helm package of %s, a file:// dependency of %s: %v\n%s", d.Name, dir, err, out)
		}
	}
}

// ftbChartDirs maps the name of every chart of platform/ and products/ to its
// folder.
func ftbChartDirs(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, pattern := range []string{"platform/*/chart/Chart.yaml", "products/*/chart/Chart.yaml"} {
		files, _ := filepath.Glob(filepath.Join(root, pattern))
		for _, f := range files {
			raw, err := os.ReadFile(f) //nolint:gosec // a Chart.yaml of this repository
			if err != nil {
				continue
			}
			var c struct {
				Name string `yaml:"name"`
			}
			if yaml.Unmarshal(raw, &c) == nil && c.Name != "" {
				out[c.Name] = filepath.Dir(f)
			}
		}
	}
	return out
}

// ftbNoTest names the tested releases of the kit whose chart ships no function
// test yet: Flux finds nothing to run. Their render must hold no test at all.
var ftbNoTest = map[string]bool{
	"bp-kyverno":                true,
	"bp-reflector":              true,
	"bp-self-sovereign-cutover": true,
}

// ftbRender renders the chart in dir with the release's values, and with
// functionTest.timeoutSeconds bound where bound is not 0. sets are "path=value",
// set last and in order, as Flux sets the valuesFrom entries with a targetPath.
func ftbRender(t *testing.T, helmBin, dir string, r ftbRelease, bound int, sets ...string) ([]map[string]any, error) {
	t.Helper()
	given, err := ftbSwitchOn(r.Name, r.Values)
	if err != nil {
		return nil, err
	}
	given, err = ftbWithStandIns(ftbWithoutBareVariables(given), r.StandIns)
	if err != nil {
		return nil, err
	}
	text, err := yaml.Marshal(given)
	if err != nil {
		return nil, err
	}
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte(ftbSubstitute(string(text))), 0o600); err != nil {
		return nil, err
	}
	release := r.ReleaseName
	if release == "" {
		release = r.Name
	}
	args := []string{"template", release, dir, "--namespace", r.Namespace, "-f", values}
	for _, api := range ftbServed {
		args = append(args, "--api-versions", api)
	}
	if bound != 0 {
		args = append(args, "--set", fmt.Sprintf("functionTest.timeoutSeconds=%d", bound))
	}
	for _, s := range sets {
		args = append(args, "--set", s)
	}
	out, err := exec.Command(helmBin, args...).Output() //nolint:gosec // helm on PATH or HELM_BIN, arguments from the kit
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			err = fmt.Errorf("%w: %s", err, exit.Stderr)
		}
		return nil, fmt.Errorf("helm template %s: %w", dir, err)
	}
	var docs []map[string]any
	dec := yaml.NewDecoder(strings.NewReader(string(out)))
	for {
		var doc map[string]any
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("the render of %s: %w", dir, err)
		}
		if doc != nil {
			docs = append(docs, doc)
		}
	}
}

// TestFunctionTestBound_EveryTestRunsAgainUntilItPasses applies B5 to every
// tested release of the kit: its chart, rendered with the release's values,
// gives one test Job that runs again until its component answers, and reads
// the T the release states.
func TestFunctionTestBound_EveryTestRunsAgainUntilItPasses(t *testing.T) {
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	dirs := ftbChartDirs(t, repoRoot(t))
	stated, without := 0, 0
	rels, _ := ftbKit(t)
	for _, r := range rels {
		dir, ok := dirs[r.Chart]
		if !ok {
			t.Errorf("%s (%s): its chart %s is not a chart of platform/ or products/", r.Name, r.File, r.Chart)
			continue
		}
		ftbChartDeps(t, helmBin, dir)
		docs, err := ftbRender(t, helmBin, dir, r, 0)
		if err != nil {
			t.Errorf("%s (%s): %v", r.Name, r.File, err)
			continue
		}
		job, finding := ftbTestJob(docs, r.Excluded)
		if ftbNoTest[r.Name] {
			without++
			if !strings.HasPrefix(finding, "B5 the chart renders 0 ") {
				t.Errorf("%s (%s) is listed as a release without a function test, but its render holds one (%s): remove it from ftbNoTest", r.Name, r.File, finding)
			}
			continue
		}
		if finding != "" {
			t.Errorf("%s (%s): %s", r.Name, r.File, finding)
			continue
		}
		if r.BoundFrom != "spec.values.functionTest.timeoutSeconds" {
			continue
		}
		stated++
		docs, err = ftbRender(t, helmBin, dir, r, int(r.Bound.Seconds())+60)
		if err != nil {
			t.Errorf("%s (%s): %v", r.Name, r.File, err)
			continue
		}
		if other, _ := ftbTestJob(docs, r.Excluded); reflect.DeepEqual(job, other) {
			t.Errorf("%s (%s): B5 the test Job is the same with another functionTest.timeoutSeconds: the chart does not read T", r.Name, r.File)
		}
	}
	if stated == 0 {
		t.Error("no tested release of the kit states spec.values.functionTest.timeoutSeconds")
	}
	t.Logf("%d tested releases: %d without a function test, %d that state T", len(rels), without, stated)
}

// TestFunctionTestBound_EachRuleCanFail shows that each rule fails on a kit
// that breaks it, and passes the one that keeps them.
func TestFunctionTestBound_EachRuleCanFail(t *testing.T) {
	const good = `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-a
spec:
  test:
    enable: true
    timeout: 1m
    ignoreFailures: true
  install:
    timeout: 15m
  values:
    functionTest:
      timeoutSeconds: 900
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-b
spec:
  test:
    enable: true
    timeout: 60s
    ignoreFailures: true
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-needed
spec:
  install:
    timeout: 15m
`
	needs := map[string]string{"bp-a": "bp-needed"}
	parse := func(text string) ([]ftbRelease, map[string]time.Duration) {
		installs := map[string]time.Duration{}
		rels, err := ftbParse("fixture.yaml", []byte(text), installs)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		return rels, installs
	}
	findingsOf := func(text string, needs map[string]string) map[string][]string {
		rels, installs := parse(text)
		return ftbFindings(rels, installs, needs, map[string]string{"bp-b": "Kustomization/later"})
	}
	if f := findingsOf(good, needs); len(f) != 0 {
		t.Fatalf("the good kit has findings: %v", f)
	}
	cases := []struct{ name, from, to, rule string }{
		{"B1 a stated T that is not the install timeout", "timeoutSeconds: 900", "timeoutSeconds: 600", "B1"},
		{"B1 no T under a longer install timeout", "    functionTest:\n      timeoutSeconds: 900\n", "    functionTest: {}\n", "B1"},
		{"B2 a test timeout longer than the install timeout", "    enable: true\n    timeout: 1m", "    enable: true\n    timeout: 16m", "B2"},
		{"B2 a failed test that is not ignored", "    timeout: 1m\n    ignoreFailures: true\n  install:", "    timeout: 1m\n  install:", "B2"},
		{"B3 an install timeout shorter than the needed release's", "  install:\n    timeout: 15m\n  values:", "  install:\n    timeout: 10m\n  values:", "B3"},
		{"B4 T stated as text", "timeoutSeconds: 900", "timeoutSeconds: \"900\"", "B4"},
		{"B6 a place held for a later release", "    timeout: 1m\n", "    timeout: 2m\n", "B6"},
		{"B6 a place held for a later release by Flux's default", "    enable: true\n    timeout: 1m\n", "    enable: true\n", "B6"},
	}
	for _, c := range cases {
		if strings.Count(good, c.from) != 1 {
			t.Fatalf("%s: the fixture text to change occurs %d times", c.name, strings.Count(good, c.from))
		}
		f := findingsOf(strings.Replace(good, c.from, c.to, 1), needs)
		joined := strings.Join(f["bp-a"], "\n")
		if !strings.Contains(joined, ": "+c.rule+" ") {
			t.Errorf("%s: no %s finding for bp-a; findings: %v", c.name, c.rule, f)
		}
	}
	if f := findingsOf(strings.Replace(good, "    timeout: 60s\n", "", 1), needs); !strings.Contains(strings.Join(f["bp-b"], "\n"), ": B6 ") {
		t.Errorf("B6 a place held for a later Kustomization: no finding for bp-b; findings: %v", f)
	}
	if f := findingsOf(good, map[string]string{"bp-a": "bp-missing"}); !strings.Contains(strings.Join(f["bp-a"], "\n"), ": B3 ") {
		t.Errorf("B3 a needed release that is not in the kit: no finding; findings: %v", f)
	}

	// The owed list: a breaking release on it is reported, one off it fails,
	// one on it that breaks nothing fails, and a name outside the kit fails.
	broken, brokenInstalls := parse(strings.Replace(good, "timeoutSeconds: 900", "timeoutSeconds: 600", 1))
	findings := ftbFindings(broken, brokenInstalls, needs, nil)
	if p, r := ftbOwed(broken, findings, map[string]bool{"bp-a": true}); len(p) != 0 || len(r) != 1 {
		t.Errorf("an owed release that breaks a rule: problems %v, reported %v; want none and one", p, r)
	}
	if p, _ := ftbOwed(broken, findings, map[string]bool{}); len(p) != 1 {
		t.Errorf("a release off the list that breaks a rule: problems %v; want one", p)
	}
	goodRels, _ := parse(good)
	if p, _ := ftbOwed(goodRels, findingsOf(good, needs), map[string]bool{"bp-a": true}); len(p) != 1 || !strings.Contains(p[0], "breaks no rule") {
		t.Errorf("an owed release that breaks nothing: problems %v; want one that says so", p)
	}
	if p, _ := ftbOwed(goodRels, findingsOf(good, needs), map[string]bool{"bp-gone": true}); len(p) != 1 || !strings.Contains(p[0], "not a release of the kit") {
		t.Errorf("an owed name outside the kit: problems %v; want one that says so", p)
	}

	// B5 on renders: the Job that runs again passes; no test, a bare Pod and
	// each field that ends the test early or hides its result fail.
	job := func(change func(job, jobSpec, podSpec map[string]any)) []map[string]any {
		podSpec := map[string]any{"restartPolicy": "OnFailure"}
		jobSpec := map[string]any{"activeDeadlineSeconds": ftbDeadline, "backoffLimit": ftbBackoff, "template": map[string]any{"spec": podSpec}}
		j := map[string]any{"kind": "Job", "metadata": map[string]any{
			"labels":      map[string]any{"catalyst.openova.io/function-test": "true"},
			"annotations": map[string]any{"helm.sh/hook": "test"}}, "spec": jobSpec}
		change(j, jobSpec, podSpec)
		return []map[string]any{j}
	}
	if _, p := ftbTestJob(job(func(_, _, _ map[string]any) {}), nil); p != "" {
		t.Errorf("B5 a Job that runs again: %s", p)
	}
	for name, change := range map[string]func(j, jobSpec, podSpec map[string]any){
		"a bare Pod":                    func(j, _, _ map[string]any) { j["kind"] = "Pod" },
		"a Job that is no test hook":    func(j, _, _ map[string]any) { ftbDig(j, "metadata").(map[string]any)["annotations"] = nil },
		"restartPolicy Never":           func(_, _, p map[string]any) { p["restartPolicy"] = "Never" },
		"a deadline of the Pod":         func(_, _, p map[string]any) { p["activeDeadlineSeconds"] = 300 },
		"a Job that ends in minutes":    func(_, s, _ map[string]any) { s["activeDeadlineSeconds"] = 300 },
		"a Job without a deadline":      func(_, s, _ map[string]any) { delete(s, "activeDeadlineSeconds") },
		"the default backoffLimit":      func(_, s, _ map[string]any) { delete(s, "backoffLimit") },
		"a Job that deletes its result": func(_, s, _ map[string]any) { s["ttlSecondsAfterFinished"] = 60 },
	} {
		if _, p := ftbTestJob(job(change), nil); !strings.HasPrefix(p, "B5 ") {
			t.Errorf("B5 %s: no finding", name)
		}
	}
	// B5 filters: an upstream test Pod is a finding, and none once the release's
	// own filter takes it out.
	upstream := append(job(func(_, _, _ map[string]any) {}), map[string]any{"kind": "Pod", "metadata": map[string]any{
		"name": "upstream-check", "annotations": map[string]any{"helm.sh/hook": "test"}}})
	if _, p := ftbTestJob(upstream, nil); !strings.HasPrefix(p, "B5 ") {
		t.Errorf("B5 an upstream test Pod beside the Job: no finding")
	}
	filtered, _ := parse(strings.Replace(good, "ignoreFailures: true", "ignoreFailures: true\n    filters:\n      - name: upstream-check\n        exclude: true", 1))
	if _, p := ftbTestJob(upstream, filtered[0].Excluded); p != "" {
		t.Errorf("B5 an upstream test Pod the release filters out: %s", p)
	}
	if got := ftbSubstitute("a: ${X:=1}\nb: ${Y:-x.${Z}}\nc: ${W}\nd: ${V=on}\n"); got != "a: 1\nb: x.\nc: \nd: on\n" {
		t.Errorf("the substitution gives %q", got)
	}

	// B5 stand-ins: every valuesFrom targetPath is read, an unset target gets
	// the stand-in, a value the release sets wins, the release's values are not
	// changed, and a path that is not plain dotted is refused.
	from, _ := parse(strings.Replace(good, "  values:\n", "  valuesFrom:\n    - kind: ConfigMap\n      name: profile\n      valuesKey: stanza\n      targetPath: seal.stanza\n    - kind: ConfigMap\n      name: whole\n      valuesKey: values.yaml\n  values:\n", 1))
	if len(from) != 2 || len(from[0].StandIns) != 1 || from[0].StandIns[0] != "seal.stanza" {
		t.Fatalf("B5 the valuesFrom targetPath of bp-a is not read: %+v", from)
	}
	vals := map[string]any{"functionTest": map[string]any{"timeoutSeconds": 900}, "a": map[string]any{"b": "kept"},
		"list": []any{map[string]any{"b": "kept"}, "second"}}
	got, err := ftbWithStandIns(vals, []string{"seal.stanza", "a.b", "a.c", "list[0].b", "list[0].c", "a.new[0].name"})
	switch {
	case err != nil:
		t.Errorf("B5 stand-ins: %v", err)
	case ftbDig(got, "seal", "stanza") != ftbStandIn || ftbDig(got, "a", "c") != ftbStandIn:
		t.Errorf("B5 an unset valuesFrom target gets no stand-in: %v", got)
	case ftbDig(got, "a", "b") != "kept" || ftbDig(got, "functionTest", "timeoutSeconds") != 900:
		t.Errorf("B5 the stand-in replaces a value the release sets: %v", got)
	case ftbDig(vals, "a", "c") != nil || ftbDig(vals, "seal") != nil || ftbDig(vals, "a", "new") != nil ||
		!reflect.DeepEqual(vals["list"], []any{map[string]any{"b": "kept"}, "second"}):
		t.Errorf("B5 the stand-ins change the release's own values: %v", vals)
	case !reflect.DeepEqual(got["list"], []any{map[string]any{"b": "kept", "c": ftbStandIn}, "second"}) ||
		!reflect.DeepEqual(ftbDig(got, "a", "new"), []any{map[string]any{"name": ftbStandIn}}):
		t.Errorf("B5 the first entry of a list gets no stand-in: %v", got)
	}
	for _, bad := range []string{"list[1].b", "[0].b", "a[0].b", "list[0].b.c", "a\\.b", "a..b", "a.b.c"} {
		if _, err := ftbWithStandIns(vals, []string{bad}); err == nil || !strings.HasPrefix(err.Error(), "B5 ") {
			t.Errorf("B5 the targetPath %q is not refused: %v", bad, err)
		}
	}

	// B5 bare variables: a value that is only a variable without a default is
	// left out at any depth, a variable with a default or inside a text stays,
	// and the release's values are not changed.
	withVars := map[string]any{"parentZones": "${ZONES}", "known": "${SOVEREIGN_FQDN}", "keep": "${X:=1}", "host": "console.${FQDN}",
		"global": map[string]any{"sovereignFQDN": "${FQDN}", "n": 2}}
	bare := ftbWithoutBareVariables(withVars)
	switch _, zones := bare["parentZones"]; {
	case zones || ftbDig(bare, "global", "sovereignFQDN") != nil:
		t.Errorf("B5 a value that is only a variable without a default is kept: %v", bare)
	case bare["known"] != "${SOVEREIGN_FQDN}":
		t.Errorf("B5 a bare variable ftbSovereign holds is left out: %v", bare)
	case bare["keep"] != "${X:=1}" || bare["host"] != "console.${FQDN}" || ftbDig(bare, "global", "n") != 2:
		t.Errorf("B5 a value that is not only a variable without a default is left out: %v", bare)
	case withVars["parentZones"] != "${ZONES}" || ftbDig(withVars, "global", "sovereignFQDN") != "${FQDN}":
		t.Errorf("B5 leaving out the bare variables changes the release's own values: %v", withVars)
	}

	// B5 a release that installs only where the Sovereign uses it: its switch is
	// a literal in the slot, never a variable, and only the copy is turned.
	slot := map[string]any{"onlyWhenUsed": true, "n": 2}
	if on, err := ftbSwitchOn("bp-notification", slot); err != nil || on["onlyWhenUsed"] != false || on["n"] != 2 || slot["onlyWhenUsed"] != true {
		t.Errorf("B5 a release that installs only where it is used is not rendered installed: %v %v (the slot's values: %v)", on, err, slot)
	}
	for _, bad := range []any{"${ANY_SWITCH:=true}", "true", false, nil} {
		if _, err := ftbSwitchOn("bp-notification", map[string]any{"onlyWhenUsed": bad}); err == nil {
			t.Errorf("B5 a slot that sets onlyWhenUsed: %v passes as installed switched off", bad)
		}
	}
	// The chat model has a variable of the Sovereign now and no entry: its
	// values stay the slot's own, as those of every release without an entry.
	off := map[string]any{"enabled": false, "n": 2}
	for _, name := range []string{"bp-vllm", "bp-other"} {
		if same, err := ftbSwitchOn(name, off); err != nil || same["enabled"] != false {
			t.Errorf("B5 %s, a release without an entry in ftbSwitchedOn, is switched on: %v %v", name, same, err)
		}
	}
}

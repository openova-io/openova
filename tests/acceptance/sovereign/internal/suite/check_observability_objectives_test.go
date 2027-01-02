package suite

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The platform's own objectives (FND-205; ADR-0035 O9): every file of
// clusters/_template/sovereign-region/observability/ is one PrometheusRule
// that declares one objective, its folder crds/ holds the CRD of that kind,
// and every region applies the folder through the Flux Kustomization
// sovereign-observability of clusters/_template/sovereign-region/base/. The
// files are YAML in flow style that is JSON once the comment lines are left
// out, so this test reads them with the standard library, as ReadDialTable
// reads the dial table.

const (
	obsRepo        = "../../../../../"
	obsObjectives  = "clusters/_template/sovereign-region/observability"
	obsBaseIndex   = "clusters/_template/sovereign-region/base/kustomization.yaml"
	obsBaseApplier = "clusters/_template/sovereign-region/base/observability-kustomization.yaml"
	obsCRDFile     = obsObjectives + "/crds/prometheusrules.yaml"
	obsCRDFetch    = "scripts/fetch-prometheusrule-crd.sh"
)

// obsObjective is what this test declares for one objective: its name (the
// file name without .yaml), its objective, its indicator (the selector of the
// series of good scrapes), the entity its alerts name, and the label by which
// the absence of the indicator is told (empty: the indicator as a whole).
type obsObjective struct {
	name, objective, sli, namespace, kind, entity, by string
}

// obsWant are the platform's first objectives.
var obsWant = []obsObjective{
	{"catalyst-api-availability", "0.995", "up{job='catalyst-api'}", "catalyst-system", "Deployment", "catalyst-api", ""},
	{"telemetry-node-scrape", "0.99", "up{job='kubelet-cadvisor'}", "opentelemetry", "DaemonSet", "opentelemetry-opentelemetry-collector-agent", "node"},
}

// obsWindows are the windows of the error ratio; obsBurns the two alerts:
// name, long window, short window, burn factor, for, severity. obsAbsent is the
// alert that fires when the indicator, which the region wrote within the
// look-back, has reached the store for none of the last minutes (FND-209): no
// ratio has a series then, so no burn alert can fire. Its fields: name,
// look-back, for, severity, and the words its summary holds.
var (
	obsWindows = []string{"5m", "30m", "1h", "6h"}
	obsBurns   = [][6]string{
		{"SLOErrorBudgetBurnFast", "1h", "5m", "14.4", "2m", "critical"},
		{"SLOErrorBudgetBurnSlow", "6h", "30m", "6", "15m", "warning"},
	}
	obsAbsent = [5]string{"SLOIndicatorAbsent", "1d", "5m", "critical", "has reached the metric store for 10 minutes"}
)

// obsAbsentExpr is the expression of the absent alert of objective w.
func obsAbsentExpr(w obsObjective) string {
	agg := "count"
	if w.by != "" {
		agg = "count by (" + w.by + ") "
	}
	return fmt.Sprintf("%s(last_over_time(%s[%s])) unless %s(%s)", agg, w.sli, obsAbsent[1], agg, w.sli)
}

type obsRuleFile struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name      string            `json:"name"`
		Namespace string            `json:"namespace"`
		Labels    map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Groups []struct {
			Name     string `json:"name"`
			Interval string `json:"interval"`
			Rules    []struct {
				Record      string            `json:"record,omitempty"`
				Alert       string            `json:"alert,omitempty"`
				Expr        string            `json:"expr"`
				For         string            `json:"for,omitempty"`
				Labels      map[string]string `json:"labels,omitempty"`
				Annotations map[string]string `json:"annotations,omitempty"`
			} `json:"rules"`
		} `json:"groups"`
	} `json:"spec"`
}

// obsStrip leaves out the comment lines of a file.
func obsStrip(data []byte) *bytes.Buffer {
	var kept bytes.Buffer
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(strings.TrimLeft(line, " \t"), "#") {
			kept.WriteString(line + "\n")
		}
	}
	return &kept
}

// checkObjective judges the file of objective w.
func checkObjective(w obsObjective, data []byte) error {
	dec := json.NewDecoder(obsStrip(data))
	dec.DisallowUnknownFields()
	var f obsRuleFile
	if err := dec.Decode(&f); err != nil {
		return fmt.Errorf("not JSON once its comment lines are left out: %v", err)
	}
	if dec.More() {
		return errors.New("more than one document")
	}
	m := f.Metadata
	switch {
	case f.APIVersion != "monitoring.coreos.com/v1" || f.Kind != "PrometheusRule":
		return fmt.Errorf("%s %s, want monitoring.coreos.com/v1 PrometheusRule", f.APIVersion, f.Kind)
	case m.Name != "slo-"+w.name || m.Namespace != "mimir":
		return fmt.Errorf("the object %s/%s, want mimir/slo-%s", m.Namespace, m.Name, w.name)
	case len(m.Labels) != 2 || m.Labels["catalyst.openova.io/component"] != "objective" || m.Labels["catalyst.openova.io/slo"] != w.name:
		return fmt.Errorf("the labels %v, want catalyst.openova.io/component=objective and catalyst.openova.io/slo=%s", m.Labels, w.name)
	case len(f.Spec.Groups) != 1 || f.Spec.Groups[0].Name != "slo-"+w.name || f.Spec.Groups[0].Interval != "1m":
		return fmt.Errorf("want one rule group slo-%s evaluated every 1m", w.name)
	}
	want := map[string]string{"slo:objective:ratio": "vector(" + w.objective + ")"}
	for _, win := range obsWindows {
		want["slo:sli_error:ratio_rate"+win] = fmt.Sprintf("1 - avg(avg_over_time(%s[%s]))", w.sli, win)
	}
	alerts := map[string][6]string{}
	for _, b := range obsBurns {
		alerts[b[0]] = b
		threshold := fmt.Sprintf("(%s * (1 - %s))", b[3], w.objective)
		want[b[0]] = fmt.Sprintf("slo:sli_error:ratio_rate%s{slo='%s'} > %s and slo:sli_error:ratio_rate%s{slo='%s'} > %s", b[1], w.name, threshold, b[2], w.name, threshold)
	}
	want[obsAbsent[0]] = obsAbsentExpr(w)
	seen := map[string]bool{}
	for _, r := range f.Spec.Groups[0].Rules {
		name := r.Record + r.Alert
		expr, known := want[name]
		switch {
		case r.Record != "" && r.Alert != "":
			return fmt.Errorf("a rule is both the record %s and the alert %s", r.Record, r.Alert)
		case !known:
			return fmt.Errorf("the rule %q is not one of the objective's rules", name)
		case seen[name]:
			return fmt.Errorf("the rule %s is there twice", name)
		case r.Expr != expr:
			return fmt.Errorf("the rule %s computes %q, want %q", name, r.Expr, expr)
		case r.Labels["slo"] != w.name:
			return fmt.Errorf("the rule %s has the label slo=%q, want %s", name, r.Labels["slo"], w.name)
		}
		seen[name] = true
		b, alert := alerts[name]
		if name == obsAbsent[0] {
			wantLabels := map[string]string{"slo": w.name, "severity": obsAbsent[3], "namespace": w.namespace, "entity_kind": w.kind, "entity_name": w.entity}
			switch {
			case r.For != obsAbsent[2]:
				return fmt.Errorf("the alert %s fires after %q, want %s", name, r.For, obsAbsent[2])
			case !maps.Equal(r.Labels, wantLabels):
				return fmt.Errorf("the alert %s has the labels %v, want %v", name, r.Labels, wantLabels)
			case len(r.Annotations) != 1 || !strings.Contains(r.Annotations["summary"], obsAbsent[4]):
				return fmt.Errorf("the alert %s has the annotations %v, want one summary that says the indicator %s", name, r.Annotations, obsAbsent[4])
			}
			continue
		}
		if !alert {
			if len(r.Labels) != 1 || r.For != "" || r.Annotations != nil {
				return fmt.Errorf("the record %s has more than the label slo", name)
			}
			continue
		}
		wantLabels := map[string]string{"slo": w.name, "severity": b[5], "namespace": w.namespace, "entity_kind": w.kind, "entity_name": w.entity}
		switch {
		case r.For != b[4]:
			return fmt.Errorf("the alert %s fires after %q, want %s", name, r.For, b[4])
		case !maps.Equal(r.Labels, wantLabels):
			return fmt.Errorf("the alert %s has the labels %v, want %v", name, r.Labels, wantLabels)
		case len(r.Annotations) != 1 || !strings.Contains(r.Annotations["summary"], b[3]+" times too fast"):
			return fmt.Errorf("the alert %s has the annotations %v, want one summary that names the burn of %s times", name, r.Annotations, b[3])
		}
	}
	if len(seen) != len(want) {
		missing := []string{}
		for name := range want {
			if !seen[name] {
				missing = append(missing, name)
			}
		}
		slices.Sort(missing)
		return fmt.Errorf("the rules %v are missing", missing)
	}
	return nil
}

// TestObservabilityObjectives: the folder holds exactly the files of the
// declared objectives, the alerts on the databases' archives
// (check_database_archive_rules_test.go), the one on the object store's places
// (check_object_store_places_rules_test.go), the alert on a waiting audit record
// (check_audit_record_rules_test.go) and the folder crds, and each objective
// passes checkObjective.
func TestObservabilityObjectives(t *testing.T) {
	entries, err := os.ReadDir(obsRepo + obsObjectives)
	if err != nil {
		t.Fatal(err)
	}
	files := []string{}
	for _, e := range entries {
		files = append(files, e.Name())
	}
	names := []string{"crds", databaseArchiveRules, auditRecordRules, regionLossRules, eventOutboxRules, provisioningOutboxRules, objectStorePlacesRules, cloudDriftRules}
	for _, w := range obsWant {
		names = append(names, w.name+".yaml")
	}
	slices.Sort(names)
	if !slices.Equal(files, names) {
		t.Fatalf("%s holds %v, want %v", obsObjectives, files, names)
	}
	for _, w := range obsWant {
		data, err := os.ReadFile(filepath.Join(obsRepo, obsObjectives, w.name+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if err := checkObjective(w, data); err != nil {
			t.Errorf("%s: %v", w.name, err)
		}
	}
}

// TestObservabilityObjectiveCheckFails: each defect of an objective file fails
// the judgement.
func TestObservabilityObjectiveCheckFails(t *testing.T) {
	w := obsWant[0]
	good, err := os.ReadFile(filepath.Join(obsRepo, obsObjectives, w.name+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := checkObjective(w, good); err != nil {
		t.Fatalf("the file as it is: %v", err)
	}
	for _, tc := range []struct{ name, old, new, want string }{
		{"a burn threshold off its objective", "(14.4 * (1 - 0.995)) and", "(14 * (1 - 0.995)) and", "the rule SLOErrorBudgetBurnFast computes"},
		{"another objective", `"vector(0.995)"`, `"vector(0.95)"`, "the rule slo:objective:ratio computes"},
		{"a window that differs from its name", "[6h]", "[5h]", "the rule slo:sli_error:ratio_rate6h computes"},
		{"a window missing", `"slo:sli_error:ratio_rate30m"`, `"slo:sli_error:ratio_rate31m"`, `the rule "slo:sli_error:ratio_rate31m" is not one of`},
		{"another kind", `"PrometheusRule"`, `"PrometheusRules"`, "want monitoring.coreos.com/v1 PrometheusRule"},
		{"another namespace", `"namespace": "mimir"`, `"namespace": "default"`, "want mimir/slo-catalyst-api-availability"},
		{"a slow alert", `"for": "2m"`, `"for": "20m"`, "fires after \"20m\", want 2m"},
		{"another entity", `"entity_name": "catalyst-api"`, `"entity_name": "catalyst-ui"`, "the alert SLOErrorBudgetBurnFast has the labels"},
		{"an unknown field", `"for": "15m"`, `"for": "15m", "keep_firing_for": "1h"`, "not JSON once its comment lines are left out"},
		{"two documents", "}\n}\n", "}\n}\n{}\n", "more than one document"},
		{"an absent alert without its look-back", "count(last_over_time(up{job='catalyst-api'}[1d])) unless", "count(up{job='catalyst-api'}) unless", "the rule SLOIndicatorAbsent computes"},
		{"a slow absent alert", `"for": "5m"`, `"for": "15m"`, "the alert SLOIndicatorAbsent fires after \"15m\", want 5m"},
		{"an absent alert of another severity", `"severity": "critical",
              "namespace": "catalyst-system",
              "entity_kind": "Deployment",
              "entity_name": "catalyst-api"
            },
            "annotations": {
              "summary": "No scrape`, `"severity": "warning",
              "namespace": "catalyst-system",
              "entity_kind": "Deployment",
              "entity_name": "catalyst-api"
            },
            "annotations": {
              "summary": "No scrape`, "the alert SLOIndicatorAbsent has the labels"},
		{"no absent alert", `"alert": "SLOIndicatorAbsent"`, `"alert": "SLOIndicatorGone"`, `the rule "SLOIndicatorGone" is not one of`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := strings.Replace(string(good), tc.old, tc.new, 1)
			if bad == string(good) {
				t.Fatalf("%q is not in the file", tc.old)
			}
			if err := checkObjective(w, []byte(bad)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want one with %q", err, tc.want)
			}
		})
	}
}

// TestObservabilityObjectivesApplied: the base of every region lists the
// Kustomization of the objectives once, and that Kustomization applies the
// folder from the platform repository with prune.
func TestObservabilityObjectivesApplied(t *testing.T) {
	index, err := os.ReadFile(obsRepo + obsBaseIndex)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(index), "\n") {
		if line == "  - observability-kustomization.yaml" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%s lists observability-kustomization.yaml %d times, want once", obsBaseIndex, n)
	}
	applier, err := os.ReadFile(obsRepo + obsBaseApplier)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, line := range strings.Split(string(applier), "\n") {
		if s := strings.TrimSpace(line); s != "" && !strings.HasPrefix(s, "#") {
			got = append(got, line)
		}
	}
	want := []string{
		"apiVersion: kustomize.toolkit.fluxcd.io/v1",
		"kind: Kustomization",
		"metadata:",
		"  name: sovereign-observability",
		"  namespace: flux-system",
		"spec:",
		"  interval: 10m",
		"  retryInterval: 5m",
		"  timeout: 3m",
		"  path: ./" + obsObjectives,
		"  prune: true",
		"  wait: false",
		"  sourceRef:",
		"    kind: OCIRepository",
		"    name: catalog",
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s is\n%s\nwant\n%s", obsBaseApplier, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// obsObject is one object of a build and the file it is in.
type obsObject struct {
	file string
	obj  map[string]any
}

// obsBuild is what Flux applies from dir. With no kustomization file in it,
// kustomize-controller generates one over every .yaml and .yml file under dir,
// its folders included (the generator of fluxcd/pkg/kustomize); a folder that
// holds a kustomization file would be built on its own, which this folder does
// not do. Each file here is one object, JSON once its comment lines are left out.
func obsBuild(dir string) ([]obsObject, error) {
	out := []obsObject{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if d.IsDir() {
			for _, k := range []string{"kustomization.yaml", "kustomization.yml", "Kustomization"} {
				if _, err := os.Stat(filepath.Join(p, k)); err == nil {
					return fmt.Errorf("%s holds a kustomization file", rel)
				}
			}
			return nil
		}
		if ext := filepath.Ext(p); ext != ".yaml" && ext != ".yml" {
			return nil
		}
		data, err := os.ReadFile(filepath.Clean(p))
		if err != nil {
			return err
		}
		dec := json.NewDecoder(obsStrip(data))
		dec.UseNumber()
		var obj map[string]any
		if err := dec.Decode(&obj); err != nil || dec.More() {
			return fmt.Errorf("%s is not one JSON object once its comment lines are left out (%v)", rel, err)
		}
		out = append(out, obsObject{rel, obj})
		return nil
	})
	return out, err
}

// obsGet walks the fields of a decoded object; nil when one is not there.
func obsGet(v any, fields ...string) any {
	for _, f := range fields {
		m, _ := v.(map[string]any)
		v = m[f]
	}
	return v
}

// obsRuleSchema finds, among the objects of a build, the one CRD of the
// kind PrometheusRule and returns the schema of its version v1, which must be
// served and stored.
func obsRuleSchema(objs []obsObject) (map[string]any, error) {
	crds := []obsObject{}
	for _, o := range objs {
		if o.obj["kind"] == "CustomResourceDefinition" {
			crds = append(crds, o)
		}
	}
	if len(crds) != 1 {
		return nil, fmt.Errorf("the build holds %d CRDs, want the one of PrometheusRule", len(crds))
	}
	c := crds[0].obj
	got := fmt.Sprint(c["apiVersion"], " ", obsGet(c, "metadata", "name"), " ", obsGet(c, "spec", "group"), " ", obsGet(c, "spec", "names", "kind"), " ", obsGet(c, "spec", "scope"))
	if want := "apiextensions.k8s.io/v1 prometheusrules.monitoring.coreos.com monitoring.coreos.com PrometheusRule Namespaced"; got != want {
		return nil, fmt.Errorf("%s defines %q, want %q", crds[0].file, got, want)
	}
	versions, _ := obsGet(c, "spec", "versions").([]any)
	for _, v := range versions {
		if obsGet(v, "name") == "v1" && obsGet(v, "served") == true && obsGet(v, "storage") == true {
			if s, ok := obsGet(v, "schema", "openAPIV3Schema").(map[string]any); ok {
				return s, nil
			}
		}
	}
	return nil, fmt.Errorf("%s has no served and stored version v1 with a schema", crds[0].file)
}

// obsValidate judges the value v at path p by the structural schema s of a
// CRD: type, properties, required, additionalProperties, items, enum, pattern,
// minLength, anyOf and x-kubernetes-int-or-string. A field that the schema of
// its object does not name is refused, as a strict apply refuses it.
func obsValidate(p string, v any, s map[string]any) error {
	if s["x-kubernetes-int-or-string"] == true {
		if n, ok := v.(json.Number); ok && !strings.ContainsAny(n.String(), ".eE") {
			return nil
		}
		if _, ok := v.(string); ok {
			return nil
		}
		return fmt.Errorf("%s: %v is neither an integer nor a string", p, v)
	}
	if enum, ok := s["enum"].([]any); ok && !slices.ContainsFunc(enum, func(e any) bool { return fmt.Sprint(e) == fmt.Sprint(v) }) {
		return fmt.Errorf("%s: %v is not one of %v", p, v, enum)
	}
	switch s["type"] {
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: %v is not an object", p, v)
		}
		req, _ := s["required"].([]any)
		for _, r := range req {
			if _, ok := m[fmt.Sprint(r)]; !ok {
				return fmt.Errorf("%s: the field %v is missing", p, r)
			}
		}
		props, named := s["properties"].(map[string]any)
		for _, k := range slices.Sorted(maps.Keys(m)) {
			sub, ok := props[k].(map[string]any)
			if !ok {
				sub, ok = s["additionalProperties"].(map[string]any)
			}
			if !ok {
				if named && s["additionalProperties"] != true && s["x-kubernetes-preserve-unknown-fields"] != true {
					return fmt.Errorf("%s: the field %s is not in the schema", p, k)
				}
				continue
			}
			if err := obsValidate(p+"."+k, m[k], sub); err != nil {
				return err
			}
		}
	case "array":
		a, ok := v.([]any)
		if !ok {
			return fmt.Errorf("%s: %v is not a list", p, v)
		}
		items, _ := s["items"].(map[string]any)
		for i, e := range a {
			if err := obsValidate(fmt.Sprintf("%s[%d]", p, i), e, items); err != nil {
				return err
			}
		}
	case "string":
		str, ok := v.(string)
		if !ok {
			return fmt.Errorf("%s: %v is not a string", p, v)
		}
		if n, ok := s["minLength"].(json.Number); ok && n.String() != "0" && len(str) == 0 {
			return fmt.Errorf("%s: the string is empty", p)
		}
		if pat, ok := s["pattern"].(string); ok {
			re, err := regexp.Compile(pat)
			if err != nil {
				return fmt.Errorf("%s: the pattern %q does not compile: %v", p, pat, err)
			}
			if !re.MatchString(str) {
				return fmt.Errorf("%s: %q does not match %s", p, str, pat)
			}
		}
	case "integer":
		if n, ok := v.(json.Number); !ok || strings.ContainsAny(n.String(), ".eE") {
			return fmt.Errorf("%s: %v is not an integer", p, v)
		}
	case "number":
		if _, ok := v.(json.Number); !ok {
			return fmt.Errorf("%s: %v is not a number", p, v)
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("%s: %v is not a boolean", p, v)
		}
	case nil:
		if alts, ok := s["anyOf"].([]any); ok {
			for _, alt := range alts {
				if m, ok := alt.(map[string]any); ok && obsValidate(p, v, m) == nil {
					return nil
				}
			}
			return fmt.Errorf("%s: %v matches none of %v", p, v, alts)
		}
	default:
		return fmt.Errorf("%s: the schema has the type %v, which this check does not know", p, s["type"])
	}
	return nil
}

// checkRuleBuild judges a build: it holds the CRD of PrometheusRule and at
// least one PrometheusRule, nothing else, and every PrometheusRule passes the
// schema of that CRD.
func checkRuleBuild(objs []obsObject) error {
	schema, err := obsRuleSchema(objs)
	if err != nil {
		return err
	}
	rules := 0
	for _, o := range objs {
		switch fmt.Sprint(o.obj["apiVersion"], " ", o.obj["kind"]) {
		case "apiextensions.k8s.io/v1 CustomResourceDefinition":
		case "monitoring.coreos.com/v1 PrometheusRule":
			rules++
			if err := obsValidate(o.file, o.obj, schema); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s is a %v %v, want only the CRD and PrometheusRule objects", o.file, o.obj["apiVersion"], o.obj["kind"])
		}
	}
	if rules == 0 {
		return errors.New("the build holds no PrometheusRule")
	}
	return nil
}

// checkCRDPinned judges the CRD file by the fetch script: its second line
// names the script's release, file and checksum, and the bytes below its
// leading comment lines have that checksum, so the body is the release's file
// unchanged.
func checkCRDPinned(crd, script []byte) error {
	vars := map[string]string{}
	for _, line := range strings.Split(string(script), "\n") {
		for _, k := range []string{"RELEASE", "SHA256", "FILE"} {
			if v, ok := strings.CutPrefix(line, k+"="); ok {
				vars[k] = v
			}
		}
	}
	if len(vars) != 3 {
		return fmt.Errorf("the fetch script sets %v, want RELEASE, SHA256 and FILE", vars)
	}
	lines := strings.SplitAfter(string(crd), "\n")
	head := 0
	for head < len(lines) && strings.HasPrefix(lines[head], "#") {
		head++
	}
	if want := fmt.Sprintf("# release %s, file %s, sha256 %s.\n", vars["RELEASE"], vars["FILE"], vars["SHA256"]); len(lines) < 2 || lines[1] != want {
		return fmt.Errorf("the second line of the CRD file is not %q", want)
	}
	if sum := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(lines[head:], "")))); sum != vars["SHA256"] {
		return fmt.Errorf("the body of the CRD file has the checksum %s, want %s: run %s", sum, vars["SHA256"], obsCRDFetch)
	}
	return nil
}

// TestObservabilityRuleCRD: the build of the folder that sovereign-observability
// applies holds the CRD of PrometheusRule, as the fetch script wrote it, and
// every objective passes that CRD's schema.
func TestObservabilityRuleCRD(t *testing.T) {
	objs, err := obsBuild(obsRepo + obsObjectives)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkRuleBuild(objs); err != nil {
		t.Error(err)
	}
	crd, err := os.ReadFile(obsRepo + obsCRDFile)
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(obsRepo + obsCRDFetch)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkCRDPinned(crd, script); err != nil {
		t.Error(err)
	}
}

// TestObservabilityRuleCRDFails: a build without the CRD, with two, or with an
// objective that the schema refuses fails; so does a CRD file edited by hand.
func TestObservabilityRuleCRDFails(t *testing.T) {
	objective := obsWant[0].name + ".yaml"
	crd, err := os.ReadFile(obsRepo + obsCRDFile)
	if err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(filepath.Clean(filepath.Join(obsRepo, obsObjectives, objective)))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, old, new, extra, want string }{
		{"the CRD left out", "", "", "-", "the build holds 0 CRDs"},
		{"a second CRD", "", "", "crds/again.yaml", "the build holds 2 CRDs"},
		{"a field the schema does not name", `"for": "2m"`, `"for": "2m", "fire_after": "2m"`, "", "the field fire_after is not in the schema"},
		{"a duration the schema refuses", `"for": "2m"`, `"for": "2 minutes"`, "", `"2 minutes" does not match`},
		{"an interval that is no string", `"interval": "1m"`, `"interval": 60`, "", "60 is not a string"},
		{"a rule without its expression", `"expr": "vector(0.995)",`, "", "", "the field expr is missing"},
		{"another object in the folder", "", "", "configmap.yaml", "want only the CRD and PrometheusRule objects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "crds"), 0o750); err != nil {
				t.Fatal(err)
			}
			files := map[string][]byte{}
			for _, w := range obsWant[1:] {
				data, err := os.ReadFile(filepath.Join(obsRepo, obsObjectives, w.name+".yaml"))
				if err != nil {
					t.Fatal(err)
				}
				files[w.name+".yaml"] = data
			}
			bad := strings.Replace(string(good), tc.old, tc.new, 1)
			if tc.old != "" && bad == string(good) {
				t.Fatalf("%q is not in %s", tc.old, objective)
			}
			files[objective] = []byte(bad)
			switch tc.extra {
			case "-":
			case "configmap.yaml":
				files["crds/prometheusrules.yaml"] = crd
				files[tc.extra] = []byte(`{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "x", "namespace": "mimir"}}`)
			default:
				files["crds/prometheusrules.yaml"] = crd
				if tc.extra != "" {
					files[tc.extra] = crd
				}
			}
			for name, data := range files {
				if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			objs, err := obsBuild(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := checkRuleBuild(objs); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want one with %q", err, tc.want)
			}
		})
	}
	script, err := os.ReadFile(obsRepo + obsCRDFetch)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, old, new, want string }{
		{"a description edited by hand", `"description": "groups defines`, `"description": "the groups define`, "the body of the CRD file has the checksum"},
		{"another release named", "release v", "release w", "the second line of the CRD file is not"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := strings.Replace(string(crd), tc.old, tc.new, 1)
			if bad == string(crd) {
				t.Fatalf("%q is not in the CRD file", tc.old)
			}
			if err := checkCRDPinned([]byte(bad), script); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want one with %q", err, tc.want)
			}
		})
	}
}

// Package adapters turns informer events into findings of the compliance read
// model: one adapter per source kind. An adapter reads only the event and the
// resolver; it keeps no state and never calls an API server.
package adapters

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// ReportGroup is the only API group whose reports PolicyReport reads.
const ReportGroup = "wgpolicyk8s.io"

// maxMessage is the longest Finding.Message an adapter keeps.
const maxMessage = 500

// PolicyReport reads the results of the PolicyReport and ClusterPolicyReport
// objects of group wgpolicyk8s.io: one finding per result, judged on the top
// controller of the object the result names. The results of the machine
// controller, in a report whose scope is a Machine, are read as the findings
// of that Machine (machineFindings).
type PolicyReport struct{}

// Kinds returns the informer kinds of the two report objects.
func (PolicyReport) Kinds() []string { return []string{"policyreport", "clusterpolicyreport"} }

// ReadsModel marks the adapter as a compliance.ModelReader: the findings of a
// machine vulnerability report read the deadlines of the cluster's model.
func (PolicyReport) ReadsModel() {}

// Apply returns one finding per result of the report, and the findings of the
// Machine of a machine report; nil for a deletion or a report of another group.
func (PolicyReport) Apply(ev k8scache.Event, r compliance.Resolver) []compliance.Finding {
	obj := ev.Object
	if obj == nil || ev.Type == k8scache.EventDeleted || groupOf(obj.GetAPIVersion()) != ReportGroup {
		return nil
	}
	evidence := compliance.ObjectRef{APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(), Namespace: obj.GetNamespace(), Name: obj.GetName()}
	results, _, _ := unstructured.NestedSlice(obj.Object, "results")
	machine, onMachine := machineScope(obj)
	machineRows := map[compliance.Source][]map[string]any{}
	var out []compliance.Finding
	for _, ri := range results {
		res, ok := ri.(map[string]any)
		if !ok {
			continue
		}
		policy, _, _ := unstructured.NestedString(res, "policy")
		rule, _, _ := unstructured.NestedString(res, "rule")
		result, _, _ := unstructured.NestedString(res, "result")
		message, _, _ := unstructured.NestedString(res, "message")
		source, _, _ := unstructured.NestedString(res, "source")
		if policy == "" || result == "" {
			continue
		}
		if sourceOf(source) == compliance.SourceConformance {
			out = append(out, conformanceFinding(ev, evidence, res, policy, result, message))
			continue
		}
		if src := sourceOf(source); machineSourceRank[src] > 0 {
			if onMachine {
				machineRows[src] = append(machineRows[src], res)
			}
			continue
		}
		kind, ns, name := ResourceFor(obj, res)
		if name == "" {
			continue
		}
		f := compliance.Finding{
			Check:      policy,
			Source:     sourceOf(source),
			Subject:    r.TopOwner(ev.Cluster, ns, kind, name),
			Result:     ResultOf(result),
			Message:    truncate(message),
			Evidence:   evidence,
			ObservedAt: resultTime(ev, res),
		}
		if rule != "" {
			f.Properties = map[string]string{"rule": rule}
		}
		out = append(out, f)
	}
	if len(machineRows) > 0 {
		subject := compliance.SubjectKey{Cluster: ev.Cluster, Namespace: obj.GetNamespace(), Kind: MachineKind, Name: machine}
		out = append(out, machineFindings(ev, r, obj, subject, evidence, machineRows)...)
	}
	return out
}

// The scope of a report of the machine controller: a Machine of group
// MachineGroup. TruncatedAnnotation marks a report the controller cut at its
// longest list of results.
const (
	MachineGroup        = "machines.openova.io"
	MachineKind         = "Machine"
	TruncatedAnnotation = "machines.openova.io/results-truncated"
)

// machineSourceRank holds the four sources of the machine controller, in the
// order their findings are returned.
var machineSourceRank = map[compliance.Source]int{
	compliance.SourceMachineHardening: 1, compliance.SourceMachineVulnerability: 2,
	compliance.SourceMachinePatch: 3, compliance.SourceMachineTest: 4,
}

// machineRunChecks is the check of each source whose results fold into one
// finding: the worst result of the report.
var machineRunChecks = map[compliance.Source]string{
	compliance.SourceMachineHardening: compliance.CheckMachineHardening,
	compliance.SourceMachinePatch:     compliance.CheckMachinePatch,
	compliance.SourceMachineTest:      compliance.CheckMachineTest,
}

// machineVulnerabilityChecks are the checks of rule V of a Machine and the
// severity of each, in this order.
var machineVulnerabilityChecks = []struct{ check, severity string }{
	{compliance.CheckMachineVulnerabilityCritical, "critical"},
	{compliance.CheckMachineVulnerabilityHigh, "high"},
}

// resultOrder orders the results from the worst: the result of a folded
// finding is the worst of its rows.
var resultOrder = map[compliance.Result]int{compliance.Fail: 0, compliance.Warn: 1, compliance.NotMeasured: 2, compliance.Pass: 3, compliance.NA: 4}

// machineScope returns the name of the Machine a report is scoped to; ok is
// false for a report whose scope is not a named Machine of group MachineGroup
// in the report's own namespace (a scope of no namespace included). The
// subject is then in the report's namespace. Apply drops the machine results
// of a refused report, as of a report scoped to another group: no finding,
// no log, no count.
func machineScope(report *unstructured.Unstructured) (name string, ok bool) {
	scope, _, _ := unstructured.NestedMap(report.Object, "scope")
	apiVersion, _ := scope["apiVersion"].(string)
	kind, _ := scope["kind"].(string)
	ns, _ := scope["namespace"].(string)
	name, _ = scope["name"].(string)
	return name, groupOf(apiVersion) == MachineGroup && kind == MachineKind && name != "" && ns != "" && ns == report.GetNamespace()
}

// resultTime is when the result was observed: its own timestamp when it has
// one, else the event's time. A model event applies a report again with its
// own time; the evidence keeps the time it was observed.
func resultTime(ev k8scache.Event, res map[string]any) time.Time {
	if s, ok, _ := unstructured.NestedInt64(res, "timestamp", "seconds"); ok {
		return time.Unix(s, 0).UTC()
	}
	return ev.At
}

// newestResultTime is the newest resultTime of the rows of one source: the
// time a folded finding was observed.
func newestResultTime(ev k8scache.Event, rows []map[string]any) time.Time {
	var at time.Time
	for _, res := range rows {
		if t := resultTime(ev, res); t.After(at) {
			at = t
		}
	}
	return at
}

// machineFindings are the findings of a Machine from the results of a report
// of the machine controller, by source: hardening, patch and test fold into
// one finding each, the worst result of their rows; the vulnerability results
// give the two findings of rule V.
func machineFindings(ev k8scache.Event, r compliance.Resolver, report *unstructured.Unstructured, subject compliance.SubjectKey,
	evidence compliance.ObjectRef, rows map[compliance.Source][]map[string]any) []compliance.Finding {
	sources := make([]compliance.Source, 0, len(rows))
	for s := range rows {
		sources = append(sources, s)
	}
	sort.Slice(sources, func(i, j int) bool { return machineSourceRank[sources[i]] < machineSourceRank[sources[j]] })
	var out []compliance.Finding
	for _, s := range sources {
		base := compliance.Finding{Source: s, Subject: subject, Evidence: evidence, ObservedAt: newestResultTime(ev, rows[s])}
		if s == compliance.SourceMachineVulnerability {
			out = append(out, machineVulnerabilityFindings(ev, r, report, base, rows[s])...)
			continue
		}
		out = append(out, machineRunFinding(base, machineRunChecks[s], rows[s]))
	}
	return out
}

// machineRunFinding folds the results of one run into the finding of check:
// the worst result, how many rows have it, and the first of them.
func machineRunFinding(f compliance.Finding, check string, rows []map[string]any) compliance.Finding {
	f.Check = check
	worst, count, failed, first := compliance.NA, 0, 0, ""
	for i, res := range rows {
		result, _, _ := unstructured.NestedString(res, "result")
		policy, _, _ := unstructured.NestedString(res, "policy")
		rule, _, _ := unstructured.NestedString(res, "rule")
		x := ResultOf(result)
		if x == compliance.Fail {
			failed++
		}
		switch {
		case i == 0 || resultOrder[x] < resultOrder[worst]:
			worst, count, first = x, 1, strings.TrimSuffix(policy+"/"+rule, "/")
		case x == worst:
			count++
		}
	}
	f.Result = worst
	f.Properties = map[string]string{"total": strconv.Itoa(len(rows)), "failed": strconv.Itoa(failed), "first": first}
	f.Message = truncate(fmt.Sprintf("%d of %d results are %s; the first is %s", count, len(rows), worst, first))
	return f
}

// machineVulnerabilityFindings are the two findings of rule V of a Machine:
// the critical and the high results fail of the report, each judged by the
// deadline of its severity and of the exposure the result names, from its
// publication date and fixed version. The result database-age and the results
// pass, advisories fixed since the last report, are not vulnerabilities. nil
// when the cluster has no model with a vulnerability block; not-measured when
// no vulnerability is past its deadline but the report is cut.
func machineVulnerabilityFindings(ev k8scache.Event, r compliance.Resolver, report *unstructured.Unstructured, base compliance.Finding,
	rows []map[string]any) []compliance.Finding {
	w, _ := r.(interface {
		Model(cluster string) *compliance.Model
	})
	if w == nil {
		return nil
	}
	m := w.Model(ev.Cluster)
	if m == nil || m.Vulnerability == nil {
		return nil
	}
	now := r.Now()
	tallies := map[string]*compliance.VulnerabilityTally{}
	for _, c := range machineVulnerabilityChecks {
		tallies[c.severity] = &compliance.VulnerabilityTally{}
	}
	named := ""
	for _, res := range rows {
		p, _, _ := unstructured.NestedStringMap(res, "properties")
		exposure := p[compliance.PropertyExposure]
		named = compliance.StricterExposure(named, exposure)
		result, _, _ := unstructured.NestedString(res, "result")
		severity, _, _ := unstructured.NestedString(res, "severity")
		t := tallies[strings.ToLower(severity)]
		if t == nil || ResultOf(result) != compliance.Fail {
			continue
		}
		if exposure == "" { // unknown is judged by the strictest deadline
			exposure = compliance.ExposureInternet
		}
		policy, _, _ := unstructured.NestedString(res, "policy")
		rule, _, _ := unstructured.NestedString(res, "rule")
		x := compliance.Vulnerability{ID: policy, Resource: rule, Severity: strings.ToLower(severity),
			InstalledVersion: p["installedVersion"], FixedVersion: p["fixedVersion"], PublishedDate: p["publishedAt"]}
		t.Add(m.Vulnerability.Clock(x, exposure, now), report.GetName(), now)
	}
	cut := report.GetAnnotations()[TruncatedAnnotation] == "true"
	out := make([]compliance.Finding, 0, len(machineVulnerabilityChecks))
	for _, c := range machineVulnerabilityChecks {
		t := tallies[c.severity]
		f := base
		f.Check, f.Properties, f.NextChange = c.check, t.Properties(), t.NextChange
		if named != "" { // the Machine's exposure on its row: the strictest its results name
			f.Properties[compliance.PropertyExposure] = named
		}
		switch {
		case t.Overdue > 0:
			f.Result = compliance.Fail
			f.Message = fmt.Sprintf("%d of %d %s vulnerabilities are past their deadline; the oldest by %d days", t.Overdue, t.Total, c.severity, t.OldestOverdueDays)
		case cut:
			f.Result = compliance.NotMeasured
			f.Message = fmt.Sprintf("the report is cut: none of the %d %s vulnerabilities it holds is past its deadline", t.Total, c.severity)
		default:
			f.Result = compliance.Pass
			f.Message = fmt.Sprintf("none of %d %s vulnerabilities is past its deadline", t.Total, c.severity)
		}
		out = append(out, f)
	}
	return out
}

// ResourceFor returns the object one result of a report names: the first
// entry of the result's resources, else the report's scope, else the report
// itself.
func ResourceFor(report *unstructured.Unstructured, result map[string]any) (kind, ns, name string) {
	if rs, ok, _ := unstructured.NestedSlice(result, "resources"); ok && len(rs) > 0 {
		if r, ok := rs[0].(map[string]any); ok {
			kind, _, _ = unstructured.NestedString(r, "kind")
			ns, _, _ = unstructured.NestedString(r, "namespace")
			name, _, _ = unstructured.NestedString(r, "name")
			if name != "" {
				return
			}
		}
	}
	scope, _, _ := unstructured.NestedMap(report.Object, "scope")
	if len(scope) > 0 {
		kind, _ = scope["kind"].(string)
		ns, _ = scope["namespace"].(string)
		name, _ = scope["name"].(string)
		if name != "" {
			return
		}
	}
	return "PolicyReport", report.GetNamespace(), report.GetName()
}

// ResultOf maps a producer result to a Result: skip is na, error and any
// unknown word are not-measured.
func ResultOf(result string) compliance.Result {
	switch strings.ToLower(strings.TrimSpace(result)) {
	case "pass":
		return compliance.Pass
	case "fail":
		return compliance.Fail
	case "warn":
		return compliance.Warn
	case "skip", "na":
		return compliance.NA
	}
	return compliance.NotMeasured
}

// sourceOf maps the source field of a report result: empty or "kyverno" (a
// legacy ClusterPolicy) and "KyvernoValidatingPolicy" (a ValidatingPolicy,
// measured by spike CMP-S1) are the engine; any other producer keeps its own
// name, which counts only for a check whose source in the cluster's model is
// that name.
func sourceOf(s string) compliance.Source {
	if s == "" || strings.EqualFold(s, "kyverno") || strings.EqualFold(s, "KyvernoValidatingPolicy") {
		return compliance.SourceKyverno
	}
	return compliance.Source(s)
}

func groupOf(apiVersion string) string {
	if i := strings.Index(apiVersion, "/"); i >= 0 {
		return apiVersion[:i]
	}
	return ""
}

func truncate(s string) string {
	if len(s) <= maxMessage {
		return s
	}
	return s[:maxMessage]
}

// conformanceFinding is a result of the conformance report of the suite
// (CMP-150): its subject is the gate check it names, the result's policy, of
// kind ConformanceKind in the event's cluster, in the group ConformanceGroup,
// observed at the result's own time when it has one. The read model never
// scores it; route R18 lists it.
func conformanceFinding(ev k8scache.Event, evidence compliance.ObjectRef, res map[string]any, policy, result, message string) compliance.Finding {
	severity, _, _ := unstructured.NestedString(res, "severity")
	return compliance.Finding{
		Check:      policy,
		Source:     compliance.SourceConformance,
		Subject:    compliance.SubjectKey{Cluster: ev.Cluster, Kind: compliance.ConformanceKind, Name: policy},
		Result:     ResultOf(result),
		Message:    truncate(message),
		Evidence:   evidence,
		Properties: map[string]string{"group": compliance.ConformanceGroup, "severity": severity},
		ObservedAt: resultTime(ev, res),
	}
}

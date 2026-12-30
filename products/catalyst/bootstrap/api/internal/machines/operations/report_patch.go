package operations

import (
	"fmt"
	"sort"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// The fixed parts of a patch report.
const (
	SourcePatch       = "machine-patch"
	ReportPatch       = "patch"
	RulePatchAge      = "patch-age"
	RulePatchLastRun  = "last-run"
	patchReportPolicy = "patch"
)

// PatchReportName is the name of the patch report of a Machine.
func PatchReportName(machine string) string { return "machine-" + machine + "-patch" }

// PatchOutcome is what the last patch run did on one Machine, as the report reads it.
type PatchOutcome struct {
	Run           string
	Outcome       runresult.Outcome // the outcome of the target in the run
	Message       string
	RebootPending bool
	EvidenceKey   string
}

// PatchReport builds the patch report of one Machine: the rule patch-age fails when the
// Machine has no successful patch run or its last one is older than maxAgeDays; the rule
// last-run passes when the last run succeeded, warns when it succeeded and a reboot is
// still pending, and fails otherwise. Results are worst first.
func PatchReport(m *v1alpha1.Machine, last PatchOutcome, lastSuccess *time.Time, maxAgeDays int, at time.Time) *unstructured.Unstructured {
	type row struct {
		rule, result, severity, message string
		rank                            int
	}
	age := row{rule: RulePatchAge, result: "pass", severity: "info", rank: 2}
	switch limit := time.Duration(maxAgeDays) * 24 * time.Hour; {
	case lastSuccess == nil:
		age.result, age.severity, age.rank, age.message = "fail", "high", 0, "the machine has no successful patch run"
	case at.Sub(*lastSuccess) > limit:
		age.result, age.severity, age.rank = "fail", "high", 0
		age.message = fmt.Sprintf("the last successful patch run is older than %d days", maxAgeDays)
	default:
		age.message = fmt.Sprintf("the last successful patch run is within %d days", maxAgeDays)
	}
	run := row{rule: RulePatchLastRun, result: "pass", severity: "info", rank: 2, message: "the last patch run succeeded"}
	switch {
	case !succeeded(last.Outcome):
		run.result, run.severity, run.rank, run.message = "fail", "medium", 0, "the last patch run ended "+string(last.Outcome)
		if last.Message != "" {
			run.message += ": " + last.Message
		}
	case last.RebootPending:
		run.result, run.severity, run.rank, run.message = "warn", "medium", 1, "the last patch run succeeded and a reboot is pending"
	}
	rows := []row{age, run}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].rank < rows[j].rank })
	summary := map[string]interface{}{"pass": int64(0), "fail": int64(0), "warn": int64(0), "error": int64(0), "skip": int64(0)}
	results := make([]interface{}, 0, len(rows))
	for _, r := range rows {
		summary[r.result] = summary[r.result].(int64) + 1
		properties := map[string]interface{}{"runName": last.Run}
		if last.EvidenceKey != "" {
			properties["evidenceKey"] = last.EvidenceKey
		}
		results = append(results, map[string]interface{}{
			"source": SourcePatch, "policy": patchReportPolicy, "rule": r.rule, "result": r.result, "severity": r.severity,
			"message": r.message, "timestamp": map[string]interface{}{"seconds": at.Unix(), "nanos": int64(0)}, "properties": properties,
		})
	}
	scope := map[string]interface{}{"apiVersion": v1alpha1.GroupVersion.String(), "kind": v1alpha1.MachineKind.Kind, "namespace": m.Namespace, "name": m.Name, "uid": string(m.UID)}
	u := &unstructured.Unstructured{Object: map[string]interface{}{"scope": scope, "summary": summary, "results": results}}
	u.SetGroupVersionKind(PolicyReportKind)
	u.SetNamespace(m.Namespace)
	u.SetName(PatchReportName(m.Name))
	u.SetLabels(map[string]string{LabelReportMachine: m.Name, LabelReport: ReportPatch})
	owner := map[string]interface{}{"apiVersion": scope["apiVersion"], "kind": scope["kind"], "name": m.Name, "uid": string(m.UID)}
	_ = unstructured.SetNestedSlice(u.Object, []interface{}{owner}, "metadata", "ownerReferences")
	return u
}

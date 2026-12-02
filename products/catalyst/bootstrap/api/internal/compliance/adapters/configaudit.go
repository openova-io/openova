package adapters

import (
	"fmt"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// The sources of the scanner's configuration audit, exposed-secret and role
// assessment reports (CMP-092). A check of the model counts their findings
// only when its source names them (rule 1).
const (
	SourceTrivyConfigAudit   = compliance.Source("trivy-configaudit")
	SourceTrivyExposedSecret = compliance.Source("trivy-exposedsecret")
	SourceTrivyRBAC          = compliance.Source("trivy-rbac")
)

// The checks of those reports: two on axis hardening for the configuration
// audit, one on axis secrets, one on axis hardening for the roles.
const (
	CheckConfigAuditCritical = "config-audit-critical"
	CheckConfigAuditHigh     = "config-audit-high"
	CheckExposedSecretNone   = "exposed-secret-none"
	CheckRBACNoCritical      = "rbac-no-critical"
)

// maxListed is how many identifiers the properties of a finding list.
const maxListed = 20

// auditedKinds are the workload kinds whose configuration audit is judged.
// The scanner also audits Services, ConfigMaps, roles and other objects that
// are no workload; their reports give no finding.
var auditedKinds = map[string]bool{"Pod": true, "ReplicaSet": true, "ReplicationController": true,
	"Deployment": true, "StatefulSet": true, "DaemonSet": true, "Job": true, "CronJob": true}

// ConfigAudit reads the ConfigAuditReport objects of the scanner, one per
// audited object. The report of a workload gives one finding of each of
// config-audit-critical and config-audit-high on its top owner: fail when the
// report lists a failed check of that severity, pass otherwise. The report
// covers the whole object, so no container can be left unscanned.
type ConfigAudit struct{}

// Kinds returns the informer kind of the configuration audit reports.
func (ConfigAudit) Kinds() []string { return []string{"configauditreport"} }

// ReadsModel makes the read model apply the cached reports again after a
// model event: a report that arrived before the model, whose findings no
// check owned yet, then counts.
func (ConfigAudit) ReadsModel() {}

// Apply returns the two findings of the report; nil for a deletion, a report
// of another group, one that names no object or one of an object that is no
// workload.
func (ConfigAudit) Apply(ev k8scache.Event, r compliance.Resolver) []compliance.Finding {
	kind, ns, name, ok := scannedBy(ev)
	if !ok || !auditedKinds[kind] {
		return nil
	}
	failed := failedChecks(ev.Object)
	subject := r.TopOwner(ev.Cluster, ns, kind, name)
	return []compliance.Finding{
		judged(ev, CheckConfigAuditCritical, SourceTrivyConfigAudit, subject, failed["critical"], "critical checks of the configuration audit"),
		judged(ev, CheckConfigAuditHigh, SourceTrivyConfigAudit, subject, failed["high"], "high checks of the configuration audit"),
	}
}

// scannedBy returns the object the event's report of the scanner names; false
// for a deletion, a report of another group or one without the labels.
func scannedBy(ev k8scache.Event) (kind, ns, name string, ok bool) {
	if ev.Object == nil || ev.Type == k8scache.EventDeleted || groupOf(ev.Object.GetAPIVersion()) != compliance.ScannerGroup {
		return "", "", "", false
	}
	kind, ns, name, _ = compliance.ScannedObject(ev.Object)
	return kind, ns, name, kind != "" && name != ""
}

// failedChecks returns the identifiers of the failed entries of
// report.checks by lower-cased severity, in their order. An entry without
// success true is failed: the scanner writes failed checks only by default,
// and a missing field never makes a pass.
func failedChecks(report *unstructured.Unstructured) map[string][]string {
	items, _, _ := unstructured.NestedFieldNoCopy(report.Object, "report", "checks")
	list, _ := items.([]any)
	out := map[string][]string{}
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if success, _ := m["success"].(bool); success {
			continue
		}
		id, _ := m["checkID"].(string)
		severity, _ := m["severity"].(string)
		out[strings.ToLower(severity)] = append(out[strings.ToLower(severity)], id)
	}
	return out
}

// judged is the finding of one check on the subject from the identifiers that
// failed in the event's report: fail when there is one or more, else pass.
// The report is the evidence.
func judged(ev k8scache.Event, check string, source compliance.Source, subject compliance.SubjectKey, ids []string, what string) compliance.Finding {
	f := compliance.Finding{Check: check, Source: source, Subject: subject, Result: compliance.Pass,
		Message: "none of the " + what + " failed", Properties: listed("failed", "checkIDs", ids), ObservedAt: ev.At,
		Evidence: compliance.ObjectRef{APIVersion: ev.Object.GetAPIVersion(), Kind: ev.Object.GetKind(), Namespace: ev.Object.GetNamespace(), Name: ev.Object.GetName()}}
	if len(ids) > 0 {
		f.Result = compliance.Fail
		f.Message = truncate(fmt.Sprintf("%d %s failed: %s", len(ids), what, f.Properties["checkIDs"]))
	}
	return f
}

// listed is the properties of a finding: under count how many identifiers
// there are, under key the first maxListed distinct non-empty ones, joined by
// commas.
func listed(count, key string, ids []string) map[string]string {
	seen := map[string]bool{}
	var shown []string
	for _, id := range ids {
		if id != "" && !seen[id] && len(shown) < maxListed {
			seen[id] = true
			shown = append(shown, id)
		}
	}
	return map[string]string{count: strconv.Itoa(len(ids)), key: strings.Join(shown, ",")}
}

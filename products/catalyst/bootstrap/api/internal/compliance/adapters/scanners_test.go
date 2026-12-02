package adapters

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// The three report adapters are applied again after a model event; the benchmark reader is no adapter.
var (
	_ compliance.ModelReader = ConfigAudit{}
	_ compliance.ModelReader = ExposedSecret{}
	_ compliance.ModelReader = RBAC{}
	_ compliance.SourceKeyer = ExposedSecret{}
)

// scannerReport is a report of the scanner of kind on the object kind/name of
// namespace ns (container "" for none), with the list body under report.
func scannerReport(kind, name, onKind, onName, container, list string, entries ...map[string]any) *unstructured.Unstructured {
	l := map[string]any{compliance.ScannedKindLabel: onKind, compliance.ScannedNameLabel: onName}
	ns := "ns"
	if kind == "ClusterRbacAssessmentReport" {
		ns = ""
	}
	if container != "" {
		l[compliance.ScannedContainerLabel] = container
	}
	es := []any{}
	for _, e := range entries {
		es = append(es, e)
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "aquasecurity.github.io/v1alpha1", "kind": kind,
		"metadata": map[string]any{"namespace": ns, "name": name, "labels": l}, "report": map[string]any{list: es}}}
}

func check(id, severity string, success any) map[string]any {
	c := map[string]any{"checkID": id, "severity": severity}
	if success != nil {
		c["success"] = success
	}
	return c
}

// verdicts is a finding as "check result count/ids evidence subject[ ownerSide]".
func verdicts(fs []compliance.Finding, count, ids string) []string {
	out := []string{}
	for _, f := range fs {
		s := fmt.Sprintf("%s %s %s/%s %s %s/%s/%s", f.Check, f.Result, f.Properties[count], f.Properties[ids], f.Evidence.Name, f.Subject.Namespace, f.Subject.Kind, f.Subject.Name)
		if o := f.Properties["ownerSide"]; o != "" {
			s += " " + o
		}
		out = append(out, s)
	}
	return out
}

func added(o *unstructured.Unstructured) k8scache.Event {
	return k8scache.Event{Cluster: "c", Type: k8scache.EventAdded, Object: o, At: at}
}

func TestConfigAuditFindings(t *testing.T) {
	// A privileged container (KSV017) and a writable root file system fail the high check; a passed critical entry is no failure.
	rep := scannerReport("ConfigAuditReport", "replicaset-web-1", "ReplicaSet", "web-1", "", "checks",
		check("KSV017", "HIGH", false), check("KSV001", "CRITICAL", true), check("KSV014", "high", false), check("KSV012", "MEDIUM", false))
	fs := ConfigAudit{}.Apply(added(rep), resolver())
	want := []string{"config-audit-critical pass 0/ replicaset-web-1 ns/Deployment/web", "config-audit-high fail 2/KSV017,KSV014 replicaset-web-1 ns/Deployment/web"}
	if got := verdicts(fs, "failed", "checkIDs"); !reflect.DeepEqual(got, want) {
		t.Fatalf("findings %v, want %v", got, want)
	}
	if fs[1].Source != SourceTrivyConfigAudit || fs[1].Message != "2 high checks of the configuration audit failed: KSV017,KSV014" || fs[1].Evidence.Kind != "ConfigAuditReport" || !fs[1].ObservedAt.Equal(at) {
		t.Fatalf("the high finding: %+v", fs[1])
	}
	// An entry without success is failed; 25 failed entries list the first 20 distinct identifiers.
	many := []map[string]any{check("KSV099", "CRITICAL", nil)}
	for i := 0; i < 25; i++ {
		many = append(many, check(fmt.Sprintf("H%02d", i%22), "HIGH", false))
	}
	fs = ConfigAudit{}.Apply(added(scannerReport("ConfigAuditReport", "replicaset-web-1", "ReplicaSet", "web-1", "", "checks", many...)), resolver())
	if got := verdicts(fs, "failed", "checkIDs"); got[0] != "config-audit-critical fail 1/KSV099 replicaset-web-1 ns/Deployment/web" ||
		fs[1].Properties["failed"] != "25" || strings.Count(fs[1].Properties["checkIDs"], ",") != 19 || strings.Contains(fs[1].Properties["checkIDs"], "H20") {
		t.Fatalf("an entry without success and 25 failures: %v", got)
	}
	// A Service, a deletion, another group and a report without labels give no finding.
	other := rep.DeepCopy()
	other.SetAPIVersion("wgpolicyk8s.io/v1alpha2")
	unlabelled := rep.DeepCopy()
	unlabelled.SetLabels(nil)
	gone := added(rep)
	gone.Type = k8scache.EventDeleted
	for name, ev := range map[string]k8scache.Event{"a Service": added(scannerReport("ConfigAuditReport", "service-web", "Service", "web", "", "checks", check("KSV017", "HIGH", false))),
		"a deletion": gone, "another group": added(other), "no labels": added(unlabelled)} {
		if got := (ConfigAudit{}).Apply(ev, resolver()); got != nil {
			t.Errorf("%s: %v, want nil", name, verdicts(got, "failed", "checkIDs"))
		}
	}
}

func TestRBACFindings(t *testing.T) {
	role := scannerReport("RbacAssessmentReport", "role-reader", "Role", "reader", "", "checks", check("KSV041", "CRITICAL", false), check("KSV049", "MEDIUM", false))
	cluster := scannerReport("ClusterRbacAssessmentReport", "clusterrole-view", "ClusterRole", "view", "", "checks", check("KSV049", "MEDIUM", false), check("KSV045", "HIGH", true))
	got := append(RBAC{}.Apply(added(role), resolver()), RBAC{}.Apply(added(cluster), resolver())...)
	want := []string{"rbac-no-critical fail 1/KSV041 role-reader ns/Role/reader", "rbac-no-critical pass 0/ clusterrole-view /ClusterRole/view sovereign"}
	if v := verdicts(got, "failed", "checkIDs"); !reflect.DeepEqual(v, want) || got[0].Source != SourceTrivyRBAC {
		t.Fatalf("findings %v, want %v", v, want)
	}
	if got := (RBAC{}).Apply(added(scannerReport("RbacAssessmentReport", "rb", "RoleBinding", "rb", "", "checks", check("KSV041", "CRITICAL", false))), resolver()); got != nil {
		t.Fatalf("a report of a RoleBinding: %v, want nil", verdicts(got, "failed", "checkIDs"))
	}
}

// The matched text and the title of a secret, as an untrimmed report holds them.
const (
	matchedText = "AKIAQWERTYUIOPASDFGH-matched-secret-text"
	ruleTitle   = "AWS Access Key ID title"
)

func secret(rule string) map[string]any {
	return map[string]any{"ruleID": rule, "category": "AWS", "severity": "CRITICAL", "target": "/app/.env", "match": "KEY=" + matchedText, "title": ruleTitle}
}

func TestExposedSecretFindings(t *testing.T) {
	nginx := scannerReport("ExposedSecretReport", "replicaset-web-1-nginx", "ReplicaSet", "web-1", "nginx", "secrets", secret("aws-access-key-id"), secret("aws-access-key-id"), secret("github-pat"))
	clean := scannerReport("ExposedSecretReport", "replicaset-web-1-nginx", "ReplicaSet", "web-1", "nginx", "secrets")
	sidecar := scannerReport("ExposedSecretReport", "replicaset-web-1-sidecar", "ReplicaSet", "web-1", "sidecar", "secrets")
	apply := func(ev k8scache.Event, reports ...*unstructured.Unstructured) []string {
		s := webStore()
		s[k8scache.KindExposedSecretReport] = reports
		return verdicts(ExposedSecret{Store: s}.Apply(ev, compliance.NewCacheResolver(s)), "secrets", "ruleIDs")
	}
	gone := added(clean)
	gone.Type = k8scache.EventDeleted
	for name, c := range map[string]struct {
		got  []string
		want string
	}{
		"secrets in one container fail, even with the other unscanned": {apply(added(nginx), nginx), "exposed-secret-none fail 3/aws-access-key-id,github-pat replicaset-web-1-nginx ns/Deployment/web"},
		"one of two containers reported, no secret: not measured":      {apply(added(clean), clean), "exposed-secret-none not-measured 0/ replicaset-web-1-nginx ns/Deployment/web"},
		"both containers reported, no secret: pass":                    {apply(added(sidecar), clean, sidecar), "exposed-secret-none pass 0/ replicaset-web-1-nginx ns/Deployment/web"},
		"the nginx report deleted: made from the sidecar's alone":      {apply(gone, sidecar), "exposed-secret-none not-measured 0/ replicaset-web-1-sidecar ns/Deployment/web"},
		"the evidence is the report that holds the secret":             {apply(added(sidecar), nginx, sidecar), "exposed-secret-none fail 3/aws-access-key-id,github-pat replicaset-web-1-nginx ns/Deployment/web"},
	} {
		if len(c.got) != 1 || c.got[0] != c.want {
			t.Errorf("%s: %v, want %s", name, c.got, c.want)
		}
	}
	if got := apply(gone); len(got) != 0 {
		t.Errorf("the last report deleted: %v, want none", got)
	}
	if a, b := (ExposedSecret{}).SourceKey(added(nginx)), (ExposedSecret{}).SourceKey(added(sidecar)); a != b || a.Name != "web-1" {
		t.Fatalf("source keys %v and %v", a, b)
	}
}

// TestExposedSecretMatchedTextAbsent: the matched secret text is absent from
// every Finding, whatever the cache kept of the report (guard 10 of the
// compliance plane).
func TestExposedSecretMatchedTextAbsent(t *testing.T) {
	t.Run("the matched secret text is absent from every Finding", func(t *testing.T) {
		nginx := scannerReport("ExposedSecretReport", "replicaset-web-1-nginx", "ReplicaSet", "web-1", "nginx", "secrets", secret("aws-access-key-id"))
		s := webStore()
		s[k8scache.KindExposedSecretReport] = []*unstructured.Unstructured{nginx}
		fs := ExposedSecret{Store: s}.Apply(added(nginx), compliance.NewCacheResolver(s))
		b, err := json.Marshal(fs)
		text := string(b) + fmt.Sprintf("%#v", fs)
		if err != nil || len(fs) != 1 || fs[0].Result != compliance.Fail {
			t.Fatalf("the finding of a report with a secret: %v %v", verdicts(fs, "secrets", "ruleIDs"), err)
		}
		for _, banned := range []string{matchedText, ruleTitle, "match"} {
			if strings.Contains(text, banned) {
				t.Errorf("a finding holds %q: %s", banned, text)
			}
		}
	})
}

func TestBenchmarkControls(t *testing.T) {
	control := func(id string, totalFail any) map[string]any {
		c := map[string]any{"id": id, "name": "control " + id, "severity": "HIGH"}
		if totalFail != nil {
			c["totalFail"] = totalFail
		}
		return c
	}
	cis := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "aquasecurity.github.io/v1alpha1", "kind": "ClusterComplianceReport",
		"metadata": map[string]any{"name": "k8s-cis-1.23"}, "status": map[string]any{"summaryReport": map[string]any{
			"controlCheck": []any{control("1.1.1", int64(0)), control("1.2.1", int64(3)), control("5.1.1", nil), control("5.2.2", float64(1))}}}}}
	nsa := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "aquasecurity.github.io/v1alpha1", "kind": "ClusterComplianceReport", "metadata": map[string]any{"name": "k8s-nsa-1.0"}}}
	got, err := Benchmark{Store: store{kindClusterComplianceReport: {nsa, cis}}}.Reports("c")
	var lines []string
	for _, r := range got {
		lines = append(lines, fmt.Sprintf("%s measured=%v", r.Name, r.Measured))
		for _, c := range r.Controls {
			lines = append(lines, fmt.Sprintf("%s %s %s %d", c.ID, c.Severity, c.Result, c.Failures))
		}
	}
	want := []string{"k8s-cis-1.23 measured=true", "1.1.1 high pass 0", "1.2.1 high fail 3", "5.1.1 high not-measured 0", "5.2.2 high fail 1", "k8s-nsa-1.0 measured=false"}
	if err != nil || !reflect.DeepEqual(lines, want) {
		t.Fatalf("reports %v %v, want %v", lines, err, want)
	}
	if _, err := (Benchmark{Store: store{}}).Reports("c"); err == nil {
		t.Fatal("a store without the kind: no error")
	}
	if _, isAdapter := any(Benchmark{}).(compliance.Adapter); isAdapter {
		t.Fatal("the benchmark reader is an adapter: it would feed the workload score")
	}
}

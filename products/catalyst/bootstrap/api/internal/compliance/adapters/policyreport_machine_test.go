package adapters

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/operations"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
)

// The read model applies every report again after a model event: the
// findings of a machine vulnerability report read the model's deadlines.
var _ compliance.ModelReader = PolicyReport{}

// m1 is the scope of a report of the machine controller on the Machine ns/m1.
var m1 = map[string]any{"apiVersion": "machines.openova.io/v1alpha1", "kind": "Machine", "namespace": "ns", "name": "m1", "uid": "u1"}

// vuln is a result fail of the machine vulnerability source; an empty fixed,
// published or exposure leaves the property out.
func vuln(id, severity, fixed, published, exposure string) map[string]any {
	p := map[string]any{"installedVersion": "1"}
	for k, v := range map[string]string{"fixedVersion": fixed, "publishedAt": published, "exposure": exposure} {
		if v != "" {
			p[k] = v
		}
	}
	return map[string]any{"source": "machine-vulnerability", "policy": id, "rule": "openssl", "result": "fail", "severity": severity, "properties": p}
}

// run is a result of one run of the source on rule r of the policy p.
func run(source, result, r string) map[string]any {
	return map[string]any{"source": source, "policy": "p", "rule": r, "result": result}
}

// withResult is x with the result replaced.
func withResult(x map[string]any, result string) map[string]any {
	y := map[string]any{}
	for k, v := range x {
		y[k] = v
	}
	y["result"] = result
	return y
}

// cut marks the report with the annotation of a report the controller cut.
func cut(u *unstructured.Unstructured, value string) *unstructured.Unstructured {
	u.SetAnnotations(map[string]string{TruncatedAnnotation: value})
	return u
}

// machineBrief is a finding as "check source result subject evidence
// properties | message | next change"; the exposure a finding names is left
// out here and asserted by TestMachineFindingsNameTheMachinesExposure.
func machineBrief(fs []compliance.Finding) []string {
	out := []string{}
	for _, f := range fs {
		next := "-"
		if !f.NextChange.IsZero() {
			next = f.NextChange.Format("2006-01-02")
		}
		p := map[string]string{}
		for k, v := range f.Properties {
			if k != compliance.PropertyExposure {
				p[k] = v
			}
		}
		out = append(out, fmt.Sprintf("%s %s %s %s/%s/%s/%s %s %v | %s | %s", f.Check, f.Source, f.Result,
			f.Subject.Cluster, f.Subject.Namespace, f.Subject.Kind, f.Subject.Name, f.Evidence.Name, p, f.Message, next))
	}
	return out
}

// worstRun is the finding of a hardening run of total results on m1 whose
// worst is result, held by count of them, the first being rule r.
func worstRun(result string, count, failed, total int, r string) string {
	return fmt.Sprintf("machine-hardening-passes machine-hardening %s%smap[failed:%d first:p/%s total:%d] | %d of %d results are %s; the first is p/%s | -",
		result, onM1, failed, r, total, count, total, result, r)
}

// tally is the properties of a finding of rule V, as machineBrief prints them.
func tally(total, fixable, overdue, oldest int) string {
	return "map[fixable:" + strconv.Itoa(fixable) + " oldestOverdueDays:" + strconv.Itoa(oldest) +
		" overdue:" + strconv.Itoa(overdue) + " total:" + strconv.Itoa(total) + "]"
}

const (
	critical = "machine-vuln-critical-within-deadline machine-vulnerability "
	high     = "machine-vuln-high-within-deadline machine-vulnerability "
	onM1     = " c/ns/Machine/m1 rep "
)

var (
	noCritical = critical + "pass" + onM1 + tally(0, 0, 0, 0) + " | none of 0 critical vulnerabilities is past its deadline | -"
	noHigh     = high + "pass" + onM1 + tally(0, 0, 0, 0) + " | none of 0 high vulnerabilities is past its deadline | -"
	// a critical, fixed, published 2026-11-20 on a machine of the internet: due 2026-11-27 (7 days), 3 days late on 2026-11-30
	criticalLate     = vuln("CVE-1", "critical", "2", "2026-11-20T00:00:00Z", "internet")
	criticalLateWant = critical + "fail" + onM1 + tally(1, 1, 1, 3) + " | 1 of 1 critical vulnerabilities are past their deadline; the oldest by 3 days | -"
	// a critical, fixed, published 2026-11-25 with no exposure, judged as the internet: due 2026-12-02 (7 days)
	criticalDue = vuln("CVE-3", "critical", "2", "2026-11-25T00:00:00Z", "")
)

// The results of the machine controller on a Machine are the findings of
// that Machine: rule V for the vulnerabilities, by the deadline of their
// severity and of the exposure each result names, and the worst result of a
// hardening, patch or test run. The clock is at 2026-11-30, the model is the
// loader's sample (critical 7/14/30 days, high 15/30/60 for internet,
// production, other; only fixable vulnerabilities count).
func TestPolicyReportMachineFindings(t *testing.T) {
	r := scanResolver(t, store{})
	for _, c := range []struct {
		name string
		rep  *unstructured.Unstructured
		want []string
	}{
		{"a critical past the deadline of the internet fails", reportObj("wgpolicyk8s.io/v1alpha2", m1, criticalLate),
			[]string{criticalLateWant, noHigh}},
		{"the severity is read in any case", reportObj("wgpolicyk8s.io/v1alpha2", m1, vuln("CVE-1", "CRITICAL", "2", "2026-11-20T00:00:00Z", "internet")),
			[]string{criticalLateWant, noHigh}},
		{"the same critical on a machine of no exposure is in time", reportObj("wgpolicyk8s.io/v1alpha2", m1, vuln("CVE-1", "critical", "2", "2026-11-20T00:00:00Z", "other")),
			[]string{critical + "pass" + onM1 + tally(1, 1, 0, 0) + " | none of 1 critical vulnerabilities is past its deadline | 2026-12-20", noHigh}},
		{"production has its own deadline", reportObj("wgpolicyk8s.io/v1alpha2", m1, vuln("CVE-1", "critical", "2", "2026-11-20T00:00:00Z", "production")),
			[]string{critical + "pass" + onM1 + tally(1, 1, 0, 0) + " | none of 1 critical vulnerabilities is past its deadline | 2026-12-04", noHigh}},
		{"an exposure the deadlines do not name is other", reportObj("wgpolicyk8s.io/v1alpha2", m1, vuln("CVE-1", "critical", "2", "2026-11-20T00:00:00Z", "moon")),
			[]string{critical + "pass" + onM1 + tally(1, 1, 0, 0) + " | none of 1 critical vulnerabilities is past its deadline | 2026-12-20", noHigh}},
		{"no exposure is judged by the strictest deadline, the internet's", reportObj("wgpolicyk8s.io/v1alpha2", m1, vuln("CVE-1", "critical", "2", "2026-11-20T00:00:00Z", "")),
			[]string{criticalLateWant, noHigh}},
		{"a high past its deadline fails the check of high", reportObj("wgpolicyk8s.io/v1alpha2", m1, vuln("CVE-2", "high", "2", "2026-11-10T00:00:00Z", "internet")),
			[]string{noCritical, high + "fail" + onM1 + tally(1, 1, 1, 5) + " | 1 of 1 high vulnerabilities are past their deadline; the oldest by 5 days | -"}},
		{"the oldest late one and the earliest deadline to come", reportObj("wgpolicyk8s.io/v1alpha2", m1, criticalLate,
			vuln("CVE-4", "critical", "2", "2026-11-01T00:00:00Z", "internet"), criticalDue,
			vuln("CVE-5", "high", "2", "2026-11-28T00:00:00Z", "internet"), vuln("CVE-6", "high", "2", "2026-11-20T00:00:00Z", "other")),
			[]string{critical + "fail" + onM1 + tally(3, 3, 2, 22) + " | 2 of 3 critical vulnerabilities are past their deadline; the oldest by 22 days | 2026-12-02",
				high + "pass" + onM1 + tally(2, 2, 0, 0) + " | none of 2 high vulnerabilities is past its deadline | 2026-12-13"}},
		{"a fixable critical with no publication date is late from the start", reportObj("wgpolicyk8s.io/v1alpha2", m1, vuln("CVE-1", "critical", "2", "", "internet")),
			[]string{critical + "fail" + onM1 + tally(1, 1, 1, 0) + " | 1 of 1 critical vulnerabilities are past their deadline; the oldest by 0 days | -", noHigh}},
		{"a critical no release fixes has no deadline", reportObj("wgpolicyk8s.io/v1alpha2", m1, vuln("CVE-1", "critical", "", "2026-11-01T00:00:00Z", "internet")),
			[]string{critical + "pass" + onM1 + tally(1, 0, 0, 0) + " | none of 1 critical vulnerabilities is past its deadline | -", noHigh}},
		{"the database age, a fixed advisory, an error, a medium and a low are not vulnerabilities of rule V", reportObj("wgpolicyk8s.io/v1alpha2", m1,
			map[string]any{"source": "machine-vulnerability", "policy": "vulnerability-database", "rule": "database-age", "result": "warn"},
			withResult(criticalLate, "pass"), withResult(criticalLate, "error"),
			vuln("CVE-7", "medium", "2", "2026-01-01T00:00:00Z", "internet"), vuln("CVE-8", "low", "2", "2026-01-01T00:00:00Z", "internet")),
			[]string{noCritical, noHigh}},
		{"a cut report with nothing past its deadline is not measured", cut(reportObj("wgpolicyk8s.io/v1alpha2", m1, criticalDue), "true"),
			[]string{critical + "not-measured" + onM1 + tally(1, 1, 0, 0) + " | the report is cut: none of the 1 critical vulnerabilities it holds is past its deadline | 2026-12-02",
				high + "not-measured" + onM1 + tally(0, 0, 0, 0) + " | the report is cut: none of the 0 high vulnerabilities it holds is past its deadline | -"}},
		{"a cut report with one past its deadline fails", cut(reportObj("wgpolicyk8s.io/v1alpha2", m1, criticalLate), "true"),
			[]string{criticalLateWant, high + "not-measured" + onM1 + tally(0, 0, 0, 0) + " | the report is cut: none of the 0 high vulnerabilities it holds is past its deadline | -"}},
		{"an annotation other than true does not cut", cut(reportObj("wgpolicyk8s.io/v1alpha2", m1, criticalDue), "false"),
			[]string{critical + "pass" + onM1 + tally(1, 1, 0, 0) + " | none of 1 critical vulnerabilities is past its deadline | 2026-12-02", noHigh}},
		{"a hardening run is its worst result", reportObj("wgpolicyk8s.io/v1alpha2", m1,
			run("machine-hardening", "pass", "r1"), run("machine-hardening", "fail", "r2"), run("machine-hardening", "fail", "r3"), run("machine-hardening", "skip", "r4")),
			[]string{"machine-hardening-passes machine-hardening fail" + onM1 + "map[failed:2 first:p/r2 total:4] | 2 of 4 results are fail; the first is p/r2 | -"}},
		{"a hardening run that passes; a result with no rule is named by its policy", reportObj("wgpolicyk8s.io/v1alpha2", m1,
			run("machine-hardening", "pass", ""), run("machine-hardening", "pass", "r2")),
			[]string{"machine-hardening-passes machine-hardening pass" + onM1 + "map[failed:0 first:p total:2] | 2 of 2 results are pass; the first is p | -"}},
		{"an error is worse than a skip and is not measured", reportObj("wgpolicyk8s.io/v1alpha2", m1,
			run("machine-hardening", "skip", "r1"), run("machine-hardening", "error", "r2")),
			[]string{"machine-hardening-passes machine-hardening not-measured" + onM1 + "map[failed:0 first:p/r2 total:2] | 1 of 2 results are not-measured; the first is p/r2 | -"}},
		{"a run of skips only is na and names its first result", reportObj("wgpolicyk8s.io/v1alpha2", m1,
			run("machine-hardening", "skip", "r1"), run("machine-hardening", "skip", "r2")),
			[]string{"machine-hardening-passes machine-hardening na" + onM1 + "map[failed:0 first:p/r1 total:2] | 2 of 2 results are na; the first is p/r1 | -"}},
		// the order of the results, each pair the better one first
		{"a fail is worse than a warn", reportObj("wgpolicyk8s.io/v1alpha2", m1, run("machine-hardening", "warn", "r1"), run("machine-hardening", "fail", "r2")),
			[]string{worstRun("fail", 1, 1, 2, "r2")}},
		{"a warn is worse than an error", reportObj("wgpolicyk8s.io/v1alpha2", m1, run("machine-hardening", "error", "r1"), run("machine-hardening", "warn", "r2")),
			[]string{worstRun("warn", 1, 0, 2, "r2")}},
		{"an error is worse than a pass", reportObj("wgpolicyk8s.io/v1alpha2", m1, run("machine-hardening", "pass", "r1"), run("machine-hardening", "error", "r2")),
			[]string{worstRun("not-measured", 1, 0, 2, "r2")}},
		{"a pass is worse than a skip", reportObj("wgpolicyk8s.io/v1alpha2", m1, run("machine-hardening", "skip", "r1"), run("machine-hardening", "pass", "r2")),
			[]string{worstRun("pass", 1, 0, 2, "r2")}},
		{"the four sources, in their order", reportObj("wgpolicyk8s.io/v1alpha2", m1,
			run("machine-test", "pass", "t1"), run("machine-patch", "fail", "k1"), criticalLate, run("machine-hardening", "warn", "r1")),
			[]string{"machine-hardening-passes machine-hardening warn" + onM1 + "map[failed:0 first:p/r1 total:1] | 1 of 1 results are warn; the first is p/r1 | -",
				criticalLateWant, noHigh,
				"machine-patch-current machine-patch fail" + onM1 + "map[failed:1 first:p/k1 total:1] | 1 of 1 results are fail; the first is p/k1 | -",
				"machine-test-passes machine-test pass" + onM1 + "map[failed:0 first:p/t1 total:1] | 1 of 1 results are pass; the first is p/t1 | -"}},
		// refused: the scope is not a named Machine of the machine controller's group
		{"a Machine of another group is not read", reportObj("wgpolicyk8s.io/v1alpha2",
			map[string]any{"apiVersion": "cluster.x-k8s.io/v1beta1", "kind": "Machine", "namespace": "ns", "name": "m1"}, run("machine-hardening", "fail", "r1"), criticalLate),
			[]string{}},
		{"another kind of the group is not read", reportObj("wgpolicyk8s.io/v1alpha2",
			map[string]any{"apiVersion": "machines.openova.io/v1alpha1", "kind": "MachinePool", "namespace": "ns", "name": "m1"}, run("machine-hardening", "fail", "r1")),
			[]string{}},
		{"a Machine with no name is not read", reportObj("wgpolicyk8s.io/v1alpha2",
			map[string]any{"apiVersion": "machines.openova.io/v1alpha1", "kind": "Machine", "namespace": "ns"}, run("machine-hardening", "fail", "r1")),
			[]string{}},
		{"a Machine of another namespace is not read", reportObj("wgpolicyk8s.io/v1alpha2",
			map[string]any{"apiVersion": "machines.openova.io/v1alpha1", "kind": "Machine", "namespace": "other", "name": "m1"}, run("machine-hardening", "fail", "r1"), criticalLate),
			[]string{}},
		{"a Machine scope with no namespace is not read", reportObj("wgpolicyk8s.io/v1alpha2",
			map[string]any{"apiVersion": "machines.openova.io/v1alpha1", "kind": "Machine", "name": "m1"}, run("machine-hardening", "fail", "r1"), criticalLate),
			[]string{}},
		{"a report with no scope is not read as a Machine's", reportObj("wgpolicyk8s.io/v1alpha2", nil, run("machine-test", "fail", "t1"), criticalLate),
			[]string{}},
		{"a machine result on a Deployment is not read, the engine's is", reportObj("wgpolicyk8s.io/v1alpha2",
			map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "namespace": "ns", "name": "web"},
			run("machine-hardening", "fail", "r1"), res("latest-tag", "fail", "kyverno", "", "")),
			[]string{"latest-tag kyverno fail c/ns/Deployment/web rep map[rule:latest-tag-rule] | m | -"}},
		{"the engine's result on a Machine is read as any other", reportObj("wgpolicyk8s.io/v1alpha2", m1,
			res("latest-tag", "fail", "kyverno", "", ""), run("machine-hardening", "pass", "r1")),
			[]string{"latest-tag kyverno fail" + onM1 + "map[rule:latest-tag-rule] | m | -",
				"machine-hardening-passes machine-hardening pass" + onM1 + "map[failed:0 first:p/r1 total:1] | 1 of 1 results are pass; the first is p/r1 | -"}},
	} {
		fs := PolicyReport{}.Apply(k8scache.Event{Cluster: "c", Kind: "policyreport", Type: k8scache.EventAdded, Object: c.rep, At: at}, r)
		if got := machineBrief(fs); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
		for _, f := range fs {
			if !f.ObservedAt.Equal(at) || f.Evidence.Kind != "PolicyReport" || f.Evidence.Namespace != "ns" || f.Evidence.APIVersion != "wgpolicyk8s.io/v1alpha2" {
				t.Errorf("%s: %s is observed at %s on %+v", c.name, f.Check, f.ObservedAt, f.Evidence)
			}
		}
	}
}

// noModels is a resolver that cannot answer the model of a cluster.
type noModels struct{ compliance.Resolver }

// With no model to read the deadlines from, a vulnerability report gives no
// finding of rule V; the other sources of the report are read.
func TestPolicyReportMachineVulnerabilityNeedsTheModel(t *testing.T) {
	sample := sampleModel(t)
	bare := *sample
	bare.Vulnerability = nil
	rep := reportObj("wgpolicyk8s.io/v1alpha2", m1, criticalLate, run("machine-hardening", "fail", "r1"))
	hardening := "machine-hardening-passes machine-hardening fail" + onM1 + "map[failed:1 first:p/r1 total:1] | 1 of 1 results are fail; the first is p/r1 | -"
	for _, c := range []struct {
		name string
		r    compliance.Resolver
		want []string
	}{
		{"the model of the cluster", scanResolver(t, store{}), []string{hardening, criticalLateWant, noHigh}},
		{"a resolver with no model", noModels{scanResolver(t, store{})}, []string{hardening}},
		{"a cluster with no model", fixedClock{compliance.NewCacheResolver(store{})}, []string{hardening}},
		{"a model with no vulnerability block", fixedClock{compliance.NewCacheResolver(store{}).ModelsFrom(func(string) *compliance.Model { return &bare })}, []string{hardening}},
	} {
		fs := PolicyReport{}.Apply(k8scache.Event{Cluster: "c", Kind: "policyreport", Type: k8scache.EventAdded, Object: rep, At: at}, c.r)
		if got := machineBrief(fs); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

// machine is the Machine ns/m1 with the addresses of the types.
func machine(types ...string) *v1alpha1.Machine {
	m := &v1alpha1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "m1", UID: "u1"}}
	for i, ty := range types {
		m.Status.Addresses = append(m.Status.Addresses, v1alpha1.Address{Type: ty, IP: "192.0.2." + strconv.Itoa(i+1)})
	}
	return m
}

// decoded is the report as the informer holds it: through JSON and the
// decoder of unstructured objects, which keeps a whole number an int64.
func decoded(t *testing.T, u *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	b, err := json.Marshal(u.Object)
	out := &unstructured.Unstructured{}
	if err == nil {
		err = out.UnmarshalJSON(b)
	}
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The reports the machine controller writes are the reports this adapter
// reads: the scope, the source, the severity and the properties of a result,
// and the annotation of a cut report.
func TestPolicyReportReadsTheMachineControllersReports(t *testing.T) {
	r := scanResolver(t, store{})
	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	findings := runner.Findings{DatabaseVersion: "2026-11-29T00:00:00Z", Vulnerabilities: []runner.Finding{
		{ID: "CVE-2026-1", Package: "openssl", InstalledVersion: "3.0.1", FixedVersion: "3.0.2", Severity: "critical", PublishedAt: "2026-11-20T00:00:00Z"},
		{ID: "CVE-2026-2", Package: "curl", InstalledVersion: "8.0", FixedVersion: "8.1", Severity: "high", PublishedAt: "2026-11-20T00:00:00Z"},
	}}
	on := " c/ns/Machine/m1 machine-m1-vulnerability "
	apply := func(u *unstructured.Unstructured) []string {
		return machineBrief(PolicyReport{}.Apply(k8scache.Event{Cluster: "c", Kind: "policyreport", Type: k8scache.EventAdded, Object: decoded(t, u), At: at}, r))
	}
	// a public address: internet, critical due 2026-11-27 (3 days late), high due 2026-12-05
	public := operations.VulnerabilityReport(machine("Private", "Public"), "run-1", findings, "key", nil, now)
	if got, want := apply(public), []string{
		critical + "fail" + on + tally(1, 1, 1, 3) + " | 1 of 1 critical vulnerabilities are past their deadline; the oldest by 3 days | -",
		high + "pass" + on + tally(1, 1, 0, 0) + " | none of 1 high vulnerabilities is past its deadline | 2026-12-05",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("a Machine with a public address:\n got %q\nwant %q", got, want)
	}
	// private addresses only: other, critical due 2026-12-20, high due 2027-01-19
	private := operations.VulnerabilityReport(machine("Private"), "run-1", findings, "key", nil, now)
	if got, want := apply(private), []string{
		critical + "pass" + on + tally(1, 1, 0, 0) + " | none of 1 critical vulnerabilities is past its deadline | 2026-12-20",
		high + "pass" + on + tally(1, 1, 0, 0) + " | none of 1 high vulnerabilities is past its deadline | 2027-01-19",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("a Machine with private addresses:\n got %q\nwant %q", got, want)
	}
	// the critical is fixed since the public report: its result is pass and no longer counts
	fixed := runner.Findings{DatabaseVersion: findings.DatabaseVersion, Vulnerabilities: findings.Vulnerabilities[1:]}
	if got, want := apply(operations.VulnerabilityReport(machine("Public"), "run-2", fixed, "key", decoded(t, public), now)), []string{
		critical + "pass" + on + tally(0, 0, 0, 0) + " | none of 0 critical vulnerabilities is past its deadline | -",
		high + "pass" + on + tally(1, 1, 0, 0) + " | none of 1 high vulnerabilities is past its deadline | 2026-12-05",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("a critical fixed since the last report:\n got %q\nwant %q", got, want)
	}
	// 201 criticals in time on a private Machine: the report holds the database age and 199 of them
	many := runner.Findings{DatabaseVersion: findings.DatabaseVersion}
	for i := 0; i < 201; i++ {
		many.Vulnerabilities = append(many.Vulnerabilities, runner.Finding{ID: fmt.Sprintf("CVE-2026-%04d", i), Package: "p", FixedVersion: "2", Severity: "critical", PublishedAt: "2026-11-29T00:00:00Z"})
	}
	if got, want := apply(operations.VulnerabilityReport(machine("Private"), "run-3", many, "key", nil, now)), []string{
		critical + "not-measured" + on + tally(199, 199, 0, 0) + " | the report is cut: none of the 199 critical vulnerabilities it holds is past its deadline | 2026-12-29",
		high + "not-measured" + on + tally(0, 0, 0, 0) + " | the report is cut: none of the 0 high vulnerabilities it holds is past its deadline | -",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("a cut report:\n got %q\nwant %q", got, want)
	}
	// a hardening run with a rule that fails
	hardening := operations.HardeningReport(machine("Private"), "run-1", runner.HardeningResults{ProfileID: "cis",
		Rules: []runner.RuleResult{{ID: "r-b", Result: "pass"}, {ID: "r-a", Result: "fail"}}}, "key", now)
	if got, want := apply(hardening), []string{
		"machine-hardening-passes machine-hardening fail c/ns/Machine/m1 machine-m1-hardening map[failed:1 first:cis/r-a total:2] | 1 of 2 results are fail; the first is cis/r-a | -",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("a hardening report:\n got %q\nwant %q", got, want)
	}
	// the exposure the controller writes on each result is the one the findings
	// name; the time it writes on each result is when the findings were observed
	for _, c := range []struct {
		u    *unstructured.Unstructured
		want string
	}{{public, compliance.ExposureInternet}, {private, compliance.ExposureOther}} {
		for _, f := range (PolicyReport{}).Apply(k8scache.Event{Cluster: "c", Kind: "policyreport", Type: k8scache.EventAdded, Object: decoded(t, c.u), At: at}, r) {
			if got := f.Properties[compliance.PropertyExposure]; got != c.want || !f.ObservedAt.Equal(now) {
				t.Errorf("%s names the exposure %q at %s, want %q at %s", f.Check, got, f.ObservedAt, c.want, now)
			}
		}
	}
}

// The two findings of rule V name the Machine's exposure, the strictest any
// vulnerability result names; the Machine's row reads it
// (compliance.TestAMachineReportReachesItsRow). No exposure, or one the
// deadlines do not name, names none; the finding of a run never names one.
func TestMachineFindingsNameTheMachinesExposure(t *testing.T) {
	r := scanResolver(t, store{})
	in, prod, other := compliance.ExposureInternet, compliance.ExposureProduction, compliance.ExposureOther
	for _, c := range []struct {
		name string
		rep  *unstructured.Unstructured
		want []string // the exposure each finding names, "-" for none
	}{
		{"the internet over none", reportObj("wgpolicyk8s.io/v1alpha2", m1, criticalDue, criticalLate), []string{in, in}},
		{"production over other", reportObj("wgpolicyk8s.io/v1alpha2", m1, vuln("CVE-1", "critical", "2", "2026-11-25T00:00:00Z", other),
			vuln("CVE-2", "high", "2", "2026-11-25T00:00:00Z", prod)), []string{prod, prod}},
		{"the internet over production", reportObj("wgpolicyk8s.io/v1alpha2", m1, vuln("CVE-1", "critical", "2", "2026-11-25T00:00:00Z", in),
			vuln("CVE-2", "high", "2", "2026-11-25T00:00:00Z", prod)), []string{in, in}},
		{"other alone", reportObj("wgpolicyk8s.io/v1alpha2", m1, vuln("CVE-1", "critical", "2", "2026-11-25T00:00:00Z", other)), []string{other, other}},
		{"no exposure names none", reportObj("wgpolicyk8s.io/v1alpha2", m1, criticalDue), []string{"-", "-"}},
		{"an exposure the deadlines do not name names none", reportObj("wgpolicyk8s.io/v1alpha2", m1, vuln("CVE-1", "critical", "2", "2026-11-25T00:00:00Z", "moon")), []string{"-", "-"}},
		{"a run names none", reportObj("wgpolicyk8s.io/v1alpha2", m1, run("machine-hardening", "fail", "r1"), criticalLate), []string{"-", in, in}},
	} {
		got := []string{}
		for _, f := range (PolicyReport{}).Apply(k8scache.Event{Cluster: "c", Kind: "policyreport", Type: k8scache.EventAdded, Object: c.rep, At: at}, r) {
			e := f.Properties[compliance.PropertyExposure]
			if e == "" {
				e = "-"
			}
			got = append(got, e)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// A finding is observed when its results were: at the timestamp the machine
// controller and the engine write on a result, the newest of the rows a
// finding folds; a result with no timestamp is observed at the event. The
// read model applies the report again on a model event with that event's
// time; the findings keep their time (compliance.TestAModelEventKeepsWhenAMachineWasObserved).
func TestMachineFindingsAreObservedWhenTheirResultsWere(t *testing.T) {
	stamp := func(x map[string]any, when time.Time) map[string]any {
		y := withResult(x, x["result"].(string))
		y["timestamp"] = map[string]any{"seconds": when.Unix(), "nanos": int64(0)}
		return y
	}
	older, newer := at.Add(-2*time.Hour), at.Add(-time.Hour)
	rep := reportObj("wgpolicyk8s.io/v1alpha2", m1, stamp(run("machine-hardening", "pass", "r1"), older), stamp(run("machine-hardening", "fail", "r2"), newer),
		stamp(criticalLate, older), res("latest-tag", "fail", "kyverno", "", ""), stamp(res("pinned-tag", "fail", "kyverno", "", ""), older))
	got := map[string]string{}
	for _, f := range (PolicyReport{}).Apply(k8scache.Event{Cluster: "c", Kind: "policyreport", Type: k8scache.EventAdded, Object: rep, At: at}, scanResolver(t, store{})) {
		got[f.Check] = f.ObservedAt.Format(time.RFC3339)
	}
	o, n := older.Format(time.RFC3339), newer.Format(time.RFC3339)
	want := map[string]string{"latest-tag": at.Format(time.RFC3339), "pinned-tag": o, "machine-hardening-passes": n,
		"machine-vuln-critical-within-deadline": o, "machine-vuln-high-within-deadline": o}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("observed:\n got %v\nwant %v", got, want)
	}
}

// The names this adapter matches are the names the machine controller writes.
func TestMachineReportNamesAreTheControllers(t *testing.T) {
	for _, c := range []struct{ name, reader, writer string }{
		{"the group of the scope", MachineGroup, v1alpha1.GroupVersion.Group},
		{"the kind of the scope", MachineKind, v1alpha1.MachineKind.Kind},
		{"the annotation of a cut report", TruncatedAnnotation, operations.AnnotationResultsTruncated},
		{"the hardening source", string(compliance.SourceMachineHardening), operations.SourceHardening},
		{"the vulnerability source", string(compliance.SourceMachineVulnerability), operations.SourceVulnerability},
		{"the report label", compliance.MachineReportLabel, operations.LabelReport},
		{"the exposure of the internet", compliance.ExposureInternet, operations.ExposureInternet},
		{"the exposure of no address", compliance.ExposureOther, operations.ExposureOther},
		{"the group of the reports", ReportGroup, operations.PolicyReportKind.Group},
	} {
		if c.reader != c.writer {
			t.Errorf("%s: the reader matches %q, the controller writes %q", c.name, c.reader, c.writer)
		}
	}
}

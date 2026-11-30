// trim_cmp091_test.go — CMP-091: the scanner's report kinds are in the
// registry, and the two kinds with long findings are trimmed by the
// informer's transform before an object enters the store.
package k8scache

import (
	"context"
	"io"
	"log/slog"
	"reflect"
	"sort"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
)

// scannerReport is a vulnerability report with one finding that carries
// every field the scanner writes, and an exposed-secret report with one
// matched secret.
func scannerReport() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "aquasecurity.github.io/v1alpha1",
		"kind":       "VulnerabilityReport",
		"metadata":   map[string]any{"namespace": "ns-a", "name": "replicaset-web-1-nginx"},
		"report": map[string]any{
			"artifact": map[string]any{"repository": "library/nginx", "tag": "1.21.6"},
			"summary":  map[string]any{"criticalCount": int64(1)},
			"vulnerabilities": []any{map[string]any{
				"vulnerabilityID": "CVE-2022-0001", "resource": "openssl", "installedVersion": "1.1.1k",
				"fixedVersion": "1.1.1n", "severity": "CRITICAL", "score": 9.8, "publishedDate": "2022-04-03T21:15:08Z",
				"title": "openssl: loop", "primaryLink": "https://avd.example/CVE-2022-0001",
				"description": "a long text", "links": []any{"https://a", "https://b"}, "lastModifiedDate": "2022-05-01T00:00:00Z",
				"target": "library/nginx:1.21.6", "class": "os-pkgs",
			}},
		},
	}}
}

func secretReport() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "aquasecurity.github.io/v1alpha1",
		"kind":       "ExposedSecretReport",
		"metadata":   map[string]any{"namespace": "ns-a", "name": "replicaset-web-1-nginx"},
		"report": map[string]any{"secrets": []any{map[string]any{
			"ruleID": "aws-access-key-id", "category": "AWS", "severity": "CRITICAL", "target": "/app/env",
			"title": "AWS Access Key ID", "match": "AWS_ACCESS_KEY_ID=AKIA0123456789ABCDEF",
		}}},
	}}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func firstEntry(t *testing.T, u *unstructured.Unstructured, list string) map[string]any {
	t.Helper()
	items, _, _ := unstructured.NestedSlice(u.Object, "report", list)
	if len(items) != 1 {
		t.Fatalf("report.%s has %d entries, want 1", list, len(items))
	}
	return items[0].(map[string]any)
}

func TestTrimScannerReports(t *testing.T) {
	v := scannerReport()
	TrimVulnerabilityReport(v)
	want := []string{"fixedVersion", "installedVersion", "primaryLink", "publishedDate", "resource", "score", "severity", "title", "vulnerabilityID"}
	if got := keysOf(firstEntry(t, v, "vulnerabilities")); !reflect.DeepEqual(got, want) {
		t.Fatalf("a trimmed vulnerability keeps %v, want %v", got, want)
	}
	if e := firstEntry(t, v, "vulnerabilities"); e["vulnerabilityID"] != "CVE-2022-0001" || e["publishedDate"] != "2022-04-03T21:15:08Z" || e["score"] != 9.8 {
		t.Fatalf("a kept field changed its value: %v", e)
	}
	if repo, _, _ := unstructured.NestedString(v.Object, "report", "artifact", "repository"); repo != "library/nginx" {
		t.Fatalf("the trim changed report.artifact: %q", repo)
	}

	s := secretReport()
	TrimExposedSecretReport(s)
	if got := keysOf(firstEntry(t, s, "secrets")); !reflect.DeepEqual(got, []string{"category", "ruleID", "severity", "target"}) {
		t.Fatalf("a trimmed secret keeps %v, want category, ruleID, severity and target", got)
	}

	// A report with no list, or a list of something else, is left as it is.
	empty := &unstructured.Unstructured{Object: map[string]any{"report": map[string]any{"vulnerabilities": "x"}}}
	TrimVulnerabilityReport(empty)
	TrimVulnerabilityReport(nil)
	if empty.Object["report"].(map[string]any)["vulnerabilities"] != "x" {
		t.Fatal("the trim changed a list that is not a list")
	}
}

func TestScannerReportKinds(t *testing.T) {
	want := map[string]struct {
		resource   string
		namespaced bool
		trim       bool
	}{
		KindVulnerabilityReport:       {"vulnerabilityreports", true, true},
		"configauditreport":           {"configauditreports", true, false},
		KindExposedSecretReport:       {"exposedsecretreports", true, true},
		"rbacassessmentreport":        {"rbacassessmentreports", true, false},
		"clusterrbacassessmentreport": {"clusterrbacassessmentreports", false, false},
		"clustercompliancereport":     {"clustercompliancereports", false, false},
	}
	// The trim a kind is registered with is the one of its own report: run
	// on that kind's report it keeps exactly these fields of the entry. The
	// other trim would leave the entry whole (the matched secret text too).
	trimmed := map[string]struct {
		report func() *unstructured.Unstructured
		list   string
		keep   []string
	}{
		KindVulnerabilityReport: {scannerReport, "vulnerabilities", []string{"fixedVersion", "installedVersion", "primaryLink", "publishedDate", "resource", "score", "severity", "title", "vulnerabilityID"}},
		KindExposedSecretReport: {secretReport, "secrets", []string{"category", "ruleID", "severity", "target"}},
	}
	found := 0
	for _, k := range DefaultKinds {
		w, ok := want[k.Name]
		if !ok {
			continue
		}
		found++
		gvr := schema.GroupVersionResource{Group: "aquasecurity.github.io", Version: "v1alpha1", Resource: w.resource}
		if k.GVR != gvr || k.Namespaced != w.namespaced || !k.Optional || (k.Trim != nil) != w.trim {
			t.Errorf("kind %s: GVR %v namespaced %v optional %v trim %v; want %v %v true %v", k.Name, k.GVR, k.Namespaced, k.Optional, k.Trim != nil, gvr, w.namespaced, w.trim)
		}
		if tc, ok := trimmed[k.Name]; ok && k.Trim != nil {
			u := tc.report()
			k.Trim(u)
			if got := keysOf(firstEntry(t, u, tc.list)); !reflect.DeepEqual(got, tc.keep) {
				t.Errorf("kind %s: its trim keeps %v of a report.%s entry, want %v", k.Name, got, tc.list, tc.keep)
			}
		}
	}
	if found != len(want) {
		t.Fatalf("DefaultKinds holds %d of the %d scanner report kinds", found, len(want))
	}
}

// TestTrimAppliedByInformer: the object in the store and in the fanout
// event is the trimmed one.
func TestTrimAppliedByInformer(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "aquasecurity.github.io", Version: "v1alpha1", Resource: "vulnerabilityreports"}
	r := NewRegistry()
	_ = r.Add(Kind{Name: KindVulnerabilityReport, GVR: gvr, Namespaced: true, Trim: TrimVulnerabilityReport})
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gvr: "VulnerabilityReportList"}, []runtime.Object{scannerReport()}...)
	f, err := NewFactory(Config{
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Registry: r,
		Clusters: []ClusterRef{{ID: "alpha", DynamicClient: dyn, CoreClient: kfake.NewSimpleClientset()}},
	})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	t.Cleanup(f.Stop)
	ch, unsub := f.Subscribe("operator", map[string]struct{}{KindVulnerabilityReport: {}})
	t.Cleanup(unsub)
	if err := f.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case ev := <-ch:
		if _, kept := firstEntry(t, ev.Object, "vulnerabilities")["description"]; kept {
			t.Fatal("the fanout event carries the untrimmed finding")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event for the report within 5s")
	}
	items, _, err := f.List("alpha", KindVulnerabilityReport, labels.Everything())
	if err != nil || len(items) != 1 {
		t.Fatalf("List: %d items, err %v; want 1", len(items), err)
	}
	e := firstEntry(t, items[0], "vulnerabilities")
	if _, kept := e["description"]; kept || e["vulnerabilityID"] != "CVE-2022-0001" {
		t.Fatalf("the stored finding is not the trimmed one: %v", keysOf(e))
	}
}

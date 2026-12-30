package adapters

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// namespaceObj is the namespace name with the labels.
func namespaceObj(name string, labels map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name}}}
	u.SetLabels(labels)
	return u
}

func TestPodSecurityFindings(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	org := func(level string) map[string]string {
		l := map[string]string{"openova.io/organization": "acme"}
		if level != "-" {
			l["pod-security.kubernetes.io/enforce"] = level
		}
		return l
	}
	for _, c := range []struct {
		name    string
		labels  map[string]string
		typ     k8scache.EventType
		result  compliance.Result // "" when the namespace gives no finding
		message string
	}{
		{"baseline passes", org("baseline"), k8scache.EventAdded, compliance.Pass, "the namespace enforces the pod security level baseline"},
		{"restricted passes", org("restricted"), k8scache.EventModified, compliance.Pass, "the namespace enforces the pod security level restricted"},
		{"privileged fails", org("privileged"), k8scache.EventModified, compliance.Fail, "the namespace enforces the pod security level privileged, below baseline: a privileged Pod is admitted"},
		{"an empty level fails", org(""), k8scache.EventAdded, compliance.Fail, "the namespace's label pod-security.kubernetes.io/enforce is empty: a privileged Pod is admitted"},
		{"no label fails", org("-"), k8scache.EventAdded, compliance.Fail, "the namespace has no label pod-security.kubernetes.io/enforce: a privileged Pod is admitted"},
		{"no Organization is not measured", map[string]string{"pod-security.kubernetes.io/enforce": "privileged"}, k8scache.EventAdded, "", ""},
		{"an empty Organization is not measured", map[string]string{"openova.io/organization": ""}, k8scache.EventAdded, "", ""},
		{"a deletion gives none", org("baseline"), k8scache.EventDeleted, "", ""},
	} {
		ev := k8scache.Event{Cluster: "c", Kind: "namespace", Type: c.typ, Object: namespaceObj("acme", c.labels), At: at}
		fs := PodSecurity{}.Apply(ev, resolver())
		if c.result == "" {
			if fs != nil {
				t.Errorf("%s: %+v, want none", c.name, fs)
			}
			continue
		}
		if len(fs) != 1 {
			t.Fatalf("%s: %d findings, want 1", c.name, len(fs))
		}
		f := fs[0]
		want := compliance.SubjectKey{Cluster: "c", Kind: "Namespace", Name: "acme"}
		if f.Check != CheckNamespacePodSecurityEnforced || f.Source != compliance.SourceEvaluator || f.Subject != want ||
			f.Result != c.result || f.Message != c.message || !f.ObservedAt.Equal(at) ||
			f.Evidence != (compliance.ObjectRef{APIVersion: "v1", Kind: "Namespace", Name: "acme"}) ||
			f.Properties["enforce"] != c.labels["pod-security.kubernetes.io/enforce"] {
			t.Errorf("%s: %+v", c.name, f)
		}
	}
	if fs := (PodSecurity{}).Apply(k8scache.Event{Cluster: "c", Kind: "namespace", Type: k8scache.EventAdded}, resolver()); fs != nil {
		t.Fatalf("an event without an object: %+v", fs)
	}
}

// The read model keeps the finding of an Organization namespace, moves it when
// the level changes and drops it when the namespace is deleted.
func TestPodSecurityInTheReadModel(t *testing.T) {
	rm := compliance.NewReadModel(nil, resolver(), PodSecurity{})
	if !rm.Handles("namespace") {
		t.Fatal("the read model does not handle the kind namespace")
	}
	key := compliance.SubjectKey{Cluster: "c", Kind: "Namespace", Name: "acme"}
	ev := func(typ k8scache.EventType, level string) k8scache.Event {
		return k8scache.Event{Cluster: "c", Kind: "namespace", Type: typ, At: time.Unix(0, 0).UTC(),
			Object: namespaceObj("acme", map[string]string{"openova.io/organization": "acme", "pod-security.kubernetes.io/enforce": level})}
	}
	if current, gone := rm.Apply(ev(k8scache.EventAdded, "baseline")); len(current) != 1 || current[0].Key != key || gone != nil {
		t.Fatalf("added: current %+v, gone %+v", current, gone)
	}
	if current, _ := rm.Apply(ev(k8scache.EventModified, "privileged")); len(current) != 1 || current[0].Key != key {
		t.Fatalf("modified: current %+v", current)
	}
	if rm.Dropped("c") != 0 {
		t.Fatalf("the evaluator's finding was dropped %d times", rm.Dropped("c"))
	}
	if current, gone := rm.Apply(ev(k8scache.EventDeleted, "privileged")); current != nil || len(gone) != 1 || gone[0].Key != key {
		t.Fatalf("deleted: current %+v, gone %+v", current, gone)
	}
}

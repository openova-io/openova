package adapters

import (
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// ExposedSecret reads the ExposedSecretReport objects of the scanner, one per
// container like the vulnerability reports, and gives the scanned object's
// top owner one finding of exposed-secret-none, made from every report of the
// object the store holds (keyed by SourceKey, as Vulnerability): fail when a
// report lists a secret; pass when every container of the object's Pod
// template has a report and none lists one; not-measured otherwise (rule 5).
//
// Of a secret it reads the rule identifier alone. The cache keeps rule
// identifier, category, severity and file path (k8scache.TrimExposedSecretReport);
// the matched text is never read, so no finding can copy it.
type ExposedSecret struct {
	Store compliance.Lister // the informer store; nil: the event's report alone
}

// Kinds returns the informer kind of the exposed-secret reports.
func (ExposedSecret) Kinds() []string { return []string{k8scache.KindExposedSecretReport} }

// ReadsModel: the reports are applied again after a model event (ConfigAudit).
func (ExposedSecret) ReadsModel() {}

// SourceKey is the key of the finding of every report of one scanned object.
func (ExposedSecret) SourceKey(ev k8scache.Event) compliance.ObjectRef {
	kind, ns, name, _ := compliance.ScannedObject(ev.Object)
	return compliance.ObjectRef{APIVersion: compliance.ScannerGroup + "/v1alpha1", Kind: "ExposedSecretReport/" + kind, Namespace: ns, Name: name}
}

// Apply returns the finding of the object the event's report names; nil when
// no report of it is left, or the report names no object or is of another group.
func (e ExposedSecret) Apply(ev k8scache.Event, r compliance.Resolver) []compliance.Finding {
	obj := ev.Object
	if obj == nil || groupOf(obj.GetAPIVersion()) != compliance.ScannerGroup {
		return nil
	}
	kind, ns, name, _ := compliance.ScannedObject(obj)
	reports := e.reports(ev, kind, ns, name)
	if kind == "" || name == "" || len(reports) == 0 {
		return nil
	}
	var containers []string
	known := false
	if w, ok := r.(interface {
		Containers(compliance.SubjectKey) ([]string, bool)
	}); ok {
		containers, known = w.Containers(compliance.SubjectKey{Cluster: ev.Cluster, Namespace: ns, Kind: kind, Name: name})
	}
	covered, have := coverage(reports, containers)
	var rules []string
	evidence := reports[0].GetName()
	for _, rep := range reports {
		found := secretRules(rep)
		if len(found) > 0 && len(rules) == 0 {
			evidence = rep.GetName()
		}
		rules = append(rules, found...)
	}
	f := compliance.Finding{Check: CheckExposedSecretNone, Source: SourceTrivyExposedSecret, Subject: r.TopOwner(ev.Cluster, ns, kind, name),
		Result: compliance.NotMeasured, Properties: listed("secrets", "ruleIDs", rules), ObservedAt: ev.At,
		Evidence: compliance.ObjectRef{APIVersion: obj.GetAPIVersion(), Kind: "ExposedSecretReport", Namespace: ns, Name: evidence}}
	switch {
	case len(rules) > 0:
		f.Result = compliance.Fail
		f.Message = truncate(fmt.Sprintf("%d secrets found in the images of %s %s, by the rules %s", len(rules), kind, name, f.Properties["ruleIDs"]))
	case known && covered:
		f.Result = compliance.Pass
		f.Message = fmt.Sprintf("no secret found in the images of the %d containers of %s %s", len(containers), kind, name)
	case !known:
		f.Message = fmt.Sprintf("the containers of %s %s are not known: the cache does not hold it", kind, name)
	default:
		f.Message = fmt.Sprintf("the reports cover %d of the %d containers of %s %s", have, len(containers), kind, name)
	}
	return []compliance.Finding{f}
}

// secretRules returns the rule identifier of each entry of report.secrets.
func secretRules(report *unstructured.Unstructured) []string {
	items, _, _ := unstructured.NestedFieldNoCopy(report.Object, "report", "secrets")
	list, _ := items.([]any)
	out := make([]string, 0, len(list))
	for _, it := range list {
		if m, ok := it.(map[string]any); ok {
			id, _ := m["ruleID"].(string)
			out = append(out, id)
		}
	}
	return out
}

// reports returns every exposed-secret report of the scanned object, in name
// order: those the store holds, with the event's report as the event has it
// (left out when the event deletes it).
func (e ExposedSecret) reports(ev k8scache.Event, kind, ns, name string) []*unstructured.Unstructured {
	byName := map[string]*unstructured.Unstructured{}
	if e.Store != nil && kind != "" && name != "" {
		sel := labels.SelectorFromSet(labels.Set{compliance.ScannedKindLabel: kind, compliance.ScannedNameLabel: name})
		if items, _, err := e.Store.List(ev.Cluster, k8scache.KindExposedSecretReport, sel); err == nil {
			for _, it := range items {
				if k, n, s, _ := compliance.ScannedObject(it); k == kind && s == name && n == ns {
					byName[it.GetName()] = it
				}
			}
		}
	}
	if ev.Type == k8scache.EventDeleted {
		delete(byName, ev.Object.GetName())
	} else {
		byName[ev.Object.GetName()] = ev.Object
	}
	out := make([]*unstructured.Unstructured, 0, len(byName))
	for _, it := range byName {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })
	return out
}

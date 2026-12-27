package compliance

import (
	"cmp"
	"slices"
)

// subjectFindings are the findings of one subject in the order of
// compareFindings. Apply builds it again when an event touches the subject,
// so a reader sorts nothing. It is never changed after it is stored: a view
// shares its slices after the lock is released.
type subjectFindings struct {
	findings []Finding
	from     []ObjectRef // the source object of each finding, same index
	exposure string      // the strictest exposure a finding names, "" when none does
}

// with returns the findings of the subject after the source object ref gave
// new ones for it, which replace those it gave before.
func (sf subjectFindings) with(ref ObjectRef, given []Finding) subjectFindings {
	type owned struct {
		f   Finding
		ref ObjectRef
	}
	all := make([]owned, 0, len(sf.findings)+len(given))
	for i, f := range sf.findings {
		if sf.from[i] != ref {
			all = append(all, owned{f, sf.from[i]})
		}
	}
	for _, f := range given {
		all = append(all, owned{f, ref})
	}
	slices.SortStableFunc(all, func(a, b owned) int {
		return cmp.Or(compareFindings(&a.f, &b.f), compareRefs(a.ref, b.ref))
	})
	out := subjectFindings{findings: make([]Finding, len(all)), from: make([]ObjectRef, len(all))}
	for i, o := range all {
		out.findings[i], out.from[i] = o.f, o.ref
		out.exposure = StricterExposure(out.exposure, o.f.Properties[PropertyExposure])
	}
	return out
}

// compareFindings orders the findings of one subject by check, evidence and
// message.
func compareFindings(a, b *Finding) int {
	return cmp.Or(cmp.Compare(a.Check, b.Check), compareRefs(a.Evidence, b.Evidence), cmp.Compare(a.Message, b.Message))
}

func compareRefs(a, b ObjectRef) int {
	return cmp.Or(cmp.Compare(a.APIVersion, b.APIVersion), cmp.Compare(a.Kind, b.Kind),
		cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
}

// compareKeys orders subjects by cluster, kind, namespace and name.
func compareKeys(a, b SubjectKey) int {
	return cmp.Or(cmp.Compare(a.Cluster, b.Cluster), cmp.Compare(a.Kind, b.Kind),
		cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
}

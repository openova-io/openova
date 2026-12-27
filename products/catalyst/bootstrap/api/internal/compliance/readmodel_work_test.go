package compliance

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// manyFindings gives n source objects, r0 to r(n-1), each with four findings
// on a subject of its own, d0 to d(n-1).
func manyFindings(n int) map[string][]Finding {
	by := map[string][]Finding{}
	for i := range n {
		k := key("Deployment", fmt.Sprintf("d%d", i))
		name := fmt.Sprintf("r%d", i)
		for _, c := range []string{"z", "b", "latest-tag", "a"} {
			f := finding(k, c, SourceKyverno, Fail)
			f.Evidence = ObjectRef{APIVersion: "wgpolicyk8s.io/v1alpha2", Kind: "PolicyReport", Namespace: "ns", Name: name}
			by[name] = append(by[name], f)
		}
	}
	return by
}

func filled(t testing.TB, n int) *ReadModel {
	t.Helper()
	rm := bare(manyFindings(n))
	if _, err := rm.ApplyModel(modelEvent(t, "c", k8scache.EventAdded, rigModel)); err != nil {
		t.Fatalf("load the test model: %v", err)
	}
	for i := range n {
		rm.Apply(report(fmt.Sprintf("r%d", i), k8scache.EventAdded))
	}
	return rm
}

// The change frames of one event ask for the view of each subject it touched.
// That view reads the findings of the subject alone: its work is the same in a
// cluster of 10 subjects and in one of 1000.
func TestTheViewOfOneSubjectDoesNotReadTheOthers(t *testing.T) {
	k := key("Deployment", "d3")
	work := func(n int) float64 {
		rm := filled(t, n)
		return testing.AllocsPerRun(5, func() {
			if v, ok := rm.Subject(k); !ok || len(v.Results) == 0 {
				t.Fatalf("subject %+v: in view %v, results %d", k, ok, len(v.Results))
			}
		})
	}
	small, large := work(10), work(1000)
	if large > small+5 {
		t.Fatalf("the view of one subject takes %.0f allocations among 10 subjects and %.0f among 1000", small, large)
	}
}

// The rollups of a cluster score every subject, but they sort no finding: the
// order is kept when an event is applied. Sorting them by a key text built in
// each comparison took 95 allocations per finding.
func TestTheRollupsDoNotSortTheFindings(t *testing.T) {
	const n = 1000
	rm := filled(t, n)
	per := testing.AllocsPerRun(3, func() { rm.Rollups("c") }) / (4 * n)
	if per > 5 {
		t.Fatalf("the rollups take %.1f allocations per finding, want at most 5", per)
	}
}

// After any sequence of events the view is the one a read model has that saw
// only the last state of each source object.
func TestTheKeptOrderEqualsAFreshBuild(t *testing.T) {
	rnd := rand.New(rand.NewSource(1)) //nolint:gosec // G404: the same steps in every run, nothing secret
	checks, exposures := []string{"a", "b", "latest-tag", "z"}, []string{"", "", ExposureOther, ExposureProduction, ExposureInternet}
	by := map[string][]Finding{}
	rm := rig(t, by)
	for step := range 400 {
		name := fmt.Sprintf("r%d", rnd.Intn(8))
		typ := k8scache.EventModified
		if by[name] = nil; rnd.Intn(4) == 0 {
			typ = k8scache.EventDeleted
		} else {
			for i := range rnd.Intn(6) {
				f := finding(key("Deployment", []string{"web", "db", "x"}[rnd.Intn(3)]), checks[rnd.Intn(4)], SourceKyverno, []Result{Pass, Fail}[rnd.Intn(2)])
				f.Evidence = ObjectRef{Kind: "PolicyReport", Name: fmt.Sprintf("e%d", rnd.Intn(3))}
				f.Message = fmt.Sprintf("%d of %s", i, name)
				f.Properties = map[string]string{PropertyExposure: exposures[rnd.Intn(5)]}
				by[name] = append(by[name], f)
			}
		}
		rm.Apply(report(name, typ))

		fresh := rig(t, by)
		for i := 7; i >= 0; i-- { // another order of arrival
			fresh.Apply(report(fmt.Sprintf("r%d", i), k8scache.EventAdded))
		}
		if got, want := rm.view("c"), fresh.view("c"); !reflect.DeepEqual(got.bySubject, want.bySubject) || !reflect.DeepEqual(got.subjects, want.subjects) {
			t.Fatalf("step %d: the view differs from a fresh one\n got %+v\nwant %+v", step, got.bySubject, want.bySubject)
		}
		all := rm.Subjects("c")
		for _, want := range all {
			if got, ok := rm.Subject(want.Subject.Key); !ok || !reflect.DeepEqual(got, want) {
				t.Fatalf("step %d: Subject %+v is not its row of Subjects:\n got %+v\nwant %+v", step, want.Subject.Key, got, want)
			}
			fs := rm.view("c").bySubject[want.Subject.Key]
			for i := 1; i < len(fs); i++ {
				a, b := fs[i-1], fs[i]
				if a.Check+"\x00"+a.Evidence.Name+"\x00"+a.Message > b.Check+"\x00"+b.Evidence.Name+"\x00"+b.Message {
					t.Fatalf("step %d: finding %+v stands before %+v", step, a, b)
				}
			}
		}
	}
}

// A view that a reader holds does not change when the next event is applied.
func TestAHeldViewDoesNotChange(t *testing.T) {
	web := key("Deployment", "web")
	by := map[string][]Finding{"r1": {finding(web, "b", SourceKyverno, Fail)}, "r2": {finding(web, "z", SourceKyverno, Fail)}}
	rm := rig(t, by)
	rm.Apply(report("r1", k8scache.EventAdded))
	rm.Apply(report("r2", k8scache.EventAdded))
	held := rm.view("c")
	by["r1"] = []Finding{finding(web, "a", SourceKyverno, Pass)}
	rm.Apply(report("r1", k8scache.EventModified))
	if fs := held.bySubject[web]; len(fs) != 2 || fs[0].Check != "b" || fs[1].Check != "z" {
		t.Fatalf("the held view changed: %+v", fs)
	}
}

// BenchmarkOneEvent is what one event costs: the change, the view of the one
// subject it touched and the rollups of the cluster.
func BenchmarkOneEvent(b *testing.B) {
	for _, n := range []int{100, 500, 2000} {
		b.Run(fmt.Sprintf("subjects-%d", n), func(b *testing.B) {
			rm := filled(b, n)
			ev := report("r3", k8scache.EventModified)
			b.ReportAllocs()
			for b.Loop() {
				current, _ := rm.Apply(ev)
				for _, s := range current {
					rm.Subject(s.Key)
				}
				rm.Rollups("c")
			}
		})
	}
}

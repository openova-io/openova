package suite

import (
	"slices"
	"testing"
)

func TestRecordComplete(t *testing.T) {
	saved := registry
	t.Cleanup(func() { registry = saved })
	registry = map[string]Check{}
	for _, id := range []string{"FND-G01", "FND-G02", "FND-G03", "FND-G04"} {
		RegisterCheck(fakeCheck{id: id})
	}
	const goFile, browser = suiteRoot + "internal/suite/check_x.go", "products/catalyst/bootstrap/ui/e2e/gate/access/x.spec.ts"
	m := &Manifest{Schema: ManifestSchema, Checks: []ManifestCheck{
		{ID: "FND-G01", State: StateRequired, RunsIn: []string{"local", "cloud", "self"}, Implementation: goFile},
		{ID: "ACC-G04", State: StateRequired, RunsIn: []string{"local", "cloud"}, Implementation: browser},
		{ID: "FND-G02", State: StateRequired, RunsIn: []string{"local", "self"}, Implementation: goFile},
		{ID: "FND-G03", State: StateExpectedFail, RunsIn: []string{"local", "cloud", "self"}, Implementation: goFile},
		{ID: "FND-G04", State: StateRequired, RunsIn: []string{"self", "cloud"}, Destructive: true, Implementation: goFile},
		{ID: "FND-G05", State: "not-built", RunsIn: []string{"local", "cloud", "self"}},
	}}
	for _, c := range []struct {
		name, runIn, result string
		named, want         []string
	}{
		{"cloud: a passed record that lacks a required check is refused by the name of the check", "cloud", Pass, []string{"ACC-G04", "FND-G04"}, []string{"FND-G01"}},
		{"cloud: a required check of another program is owed too", "cloud", Pass, []string{"FND-G01", "FND-G04"}, []string{"ACC-G04"}},
		{"cloud: a check that does not list cloud is not owed", "cloud", Pass, nil, []string{"FND-G01", "ACC-G04", "FND-G04"}},
		{"cloud: a passed record with every required check is complete", "cloud", Pass, []string{"FND-G04", "ACC-G04", "FND-G01"}, nil},
		{"a failed record need not name every check", "cloud", Fail, nil, nil},
		{"local: only the checks of the Go suite are owed", "local", Pass, nil, []string{"FND-G01", "FND-G02"}},
		{"self: a destructive check is not owed", "self", Pass, nil, []string{"FND-G01", "FND-G02"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := &Run{RunIn: c.runIn, Result: c.result}
			for _, id := range c.named {
				rec.Checks = append(rec.Checks, CheckResult{ID: id, StateAtRun: StateRequired, Status: Pass})
			}
			got, err := RecordComplete(m, rec)
			if err != nil || !slices.Equal(got, c.want) {
				t.Errorf("missing %v, error %v, want %v", got, err, c.want)
			}
		})
	}
	// A place that the rule does not know owes nothing that could be judged: never complete.
	if _, err := RecordComplete(m, &Run{RunIn: "elsewhere", Result: Pass}); err == nil {
		t.Error("a record of an unknown place was judged")
	}
	// A selected check without code is an error, as in the run itself.
	delete(registry, "FND-G02")
	if _, err := RecordComplete(m, &Run{RunIn: "local", Result: Pass}); err == nil {
		t.Error("a required check that is not registered was judged")
	}
}

package handler

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/wipereport"
)

// TestWipeReport_SaysForEachCloudWhatIsLeft: a wipe on two clouds ends with one
// verdict for each: verified empty, something left, or not known. A cloud whose
// search did not run is never passed over in silence.
func TestWipeReport_SaysForEachCloudWhatIsLeft(t *testing.T) {
	s5Reset()
	root := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", root)
	dep := s5Dep("dep-s5-remains", true)
	s5Seed(t, filepath.Join(root, dep.ID), `{"a":1}`)
	s5Seed(t, filepath.Join(root, dep.ID+"~r1"), `{"b":1}`)
	s5Wipe(t, dep)

	dep.mu.Lock()
	report := dep.lastWipeReport
	dep.mu.Unlock()
	if report == nil || len(report.Groups) != 2 || !report.VerifiedZeroOrphans {
		t.Fatalf("report = %+v, want two clouds, both verified empty", report)
	}
	for _, g := range report.Groups {
		if !g.VerifiedZeroOrphans || len(g.ResidualOrphans) != 0 {
			t.Errorf("%s: %+v, want an empty list that was verified", g.Provider, g)
		}
	}
	for _, provider := range []string{s5A, s5B} {
		said := 0
		for _, ev := range dep.snapshotEvents() {
			if strings.HasPrefix(ev.Message, provider+" G103 verification: zero orphans") {
				said++
			}
		}
		if said != 1 {
			t.Errorf("%s: the log says %d times that nothing is left, want once", provider, said)
		}
	}

	for name, tc := range map[string]struct {
		group       providergroup.Report
		level, want string
	}{
		"left":    {providergroup.Report{Provider: s5B, Wiped: true, ResidualOrphans: map[string][]string{"volumes": {"vol-1"}}}, "error", "volumes"},
		"unknown": {providergroup.Report{Provider: s5B, Wiped: true}, "warn", "not known"},
	} {
		var level, line string
		wipereport.Summary(func(_, l, msg string) {
			if strings.Contains(msg, "G103 verification") {
				level, line = l, msg
			}
		}, tc.group)
		if level != tc.level || !strings.HasPrefix(line, s5B) || !strings.Contains(line, tc.want) {
			t.Errorf("%s: %q %q, want a %s line of %s that says %q", name, level, line, tc.level, s5B, tc.want)
		}
	}
}

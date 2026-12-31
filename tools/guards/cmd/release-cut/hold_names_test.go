package main

import (
	"strings"
	"testing"
)

// testWorkflow is the build workflow the holds of the tests name.
const testWorkflow = ".github/workflows/build-app.yaml"

// A pin says which commit its image was built from and which workflow writes it; a hold that is not
// told one of them writes nothing.
func TestHoldNamesItsSourceAndItsWorkflow(t *testing.T) {
	const site = "services/a/values.yaml"
	for name, c := range map[string]struct {
		args  []string
		wants string // the refusal, or "" and the entry's workflow is testWorkflow
	}{
		"as the runner names it":    {[]string{"-source", "HEAD", "-workflow", "openova-io/openova/" + testWorkflow + "@refs/heads/main"}, ""},
		"the workflow's path alone": {[]string{"-source", "HEAD", "-workflow", testWorkflow}, ""},
		"no source":                 {[]string{"-workflow", testWorkflow}, "-source is needed"},
		"no workflow":               {[]string{"-source", "HEAD"}, "-workflow is needed"},
		"a file that is no workflow": {
			[]string{"-source", "HEAD", "-workflow", "scripts/build.yaml"}, "-workflow is needed"},
	} {
		t.Run(name, func(t *testing.T) {
			setGitEnv(t)
			origin, work := scratchRemote(t)
			writeFile(t, work, site, "tag: \"1.0.0\"\n")
			head := commitAll(t, work, "a service")
			mustGit(t, work, "push", "--quiet", "origin", "main")
			writeFile(t, work, site, "tag: \"1.0.1\"\n")
			code, _, errs := runBuf(append(append([]string{"hold", "-repo", work, "-message", "deploy: a"}, c.args...), "--", site)...)
			if c.wants != "" {
				if code == 0 || !strings.Contains(errs, c.wants) || mustGit(t, work, "ls-remote", origin, pendingRef) != "" {
					t.Fatalf("exit %d, want a refusal with %q and nothing written:\n%s", code, c.wants, errs)
				}
				return
			}
			_, held, err := fetchPending(gitRepo{dir: work}, "origin")
			if code != 0 || err != nil || len(held.pins) != 1 || held.pins[0].Source != head || held.pins[0].Workflow != testWorkflow {
				t.Fatalf("exit %d, held %+v (%v), want one pin built from %s by %s\n%s", code, held.pins, err, head, testWorkflow, errs)
			}
		})
	}
}

// The cut's refusal of a pin names the workflow that writes it, also of a direct pin, whose commit
// on main carries both names; a line held before the writer named its workflow stays readable.
func TestTheRefusalOfAPinNamesItsWorkflow(t *testing.T) {
	f := cutFixture(t, appPR, "1.0.0")
	f.writer(t)
	f.onMain(t, "a manifest of the kit", map[string]string{kitSync: directManifest("1.0.0")})
	base := mustGit(t, f.work, "rev-parse", "main")
	f.onMain(t, "merged after the base", map[string]string{"core/x.go": "package x\n"})
	later := mustGit(t, f.work, "rev-parse", "main")
	now := f.directPinned(t, "1.0.1", later)
	g := gitRepo{dir: f.work}
	pins, err := directSince(g, base, now)
	if err != nil || len(pins) != 1 {
		t.Fatalf("direct pins %+v (%v), want one", pins, err)
	}
	if err := builtFromBase(g, base, pins); err == nil || !strings.Contains(err.Error(), "(the pin is written by "+testWorkflow+")") {
		t.Errorf("the refusal is %v, want it to name %s", err, testWorkflow)
	}
	pins[0].Source = ""
	if err := builtFromBase(g, base, pins); err == nil || !strings.Contains(err.Error(), testWorkflow) {
		t.Errorf("the refusal of a pin without a source is %v, want it to name %s", err, testWorkflow)
	}
	old, why := readLine(`{"site":"a.yaml","key":"tag","from":"tag: 1","value":"tag: 2","source":"","time":"2026-12-18T00:00:00Z"}`)
	if why != "" || old.Workflow != "" {
		t.Errorf("a line without a workflow reads as %+v, %q", old, why)
	}
	if err := builtFromBase(g, base, []pin{old}); err == nil || strings.Contains(err.Error(), "written by") {
		t.Errorf("the refusal of a line without a workflow is %v", err)
	}
}

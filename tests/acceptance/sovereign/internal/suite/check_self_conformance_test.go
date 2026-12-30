package suite

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// selfCandidate is the candidate of the check tests, an id as the gate names
// it, and selfRelease is its release version: the RELEASE_RUNNING_VERSION of
// the kit the release train builds of it, which slot 99 passes as --release.
const (
	selfCandidate = "20261120T060000Z-4be7a11"
	selfRelease   = "1.20261120.60000"
)

// selfReport is a fixture report as BuildReport writes it. An empty label
// value leaves the label out; each result is "<policy>=<result>".
func selfReport(name, managedBy, release, result string, results ...string) obj {
	labels := obj{"catalyst.openova.io/run-id": "20261120T061500Z-ab12"}
	for k, v := range map[string]string{"app.kubernetes.io/managed-by": managedBy,
		"catalyst.openova.io/release": release, "catalyst.openova.io/result": result} {
		if v != "" {
			labels[k] = v
		}
	}
	list := []any{}
	for _, r := range results {
		policy, res, _ := strings.Cut(r, "=")
		list = append(list, obj{"source": "catalyst-conformance", "policy": policy, "rule": policy, "result": res})
	}
	return obj{"apiVersion": "wgpolicyk8s.io/v1alpha2", "kind": "ClusterPolicyReport",
		"metadata": obj{"name": name, "labels": labels}, "results": list}
}

func init() {
	const q = "a clusterpolicyreports.wgpolicyk8s.io"
	good := selfReport("conformance", "catalyst-conformance", selfRelease, "PASS", "FND-G05=pass", "SVC-G02=warn", "NET-G01=skip")
	fakeAnswers["self-ok"] = map[string]string{q: kubeList(selfReport("other", "kyverno", "", ""), good)}
	fakeAnswers["self-absent"] = map[string]string{q: kubeList(selfReport("other", "catalyst-conformance", selfRelease, "PASS"))}
	fakeAnswers["self-earlier"] = map[string]string{q: kubeList(selfReport("conformance", "catalyst-conformance", "1.20261119.60000", "PASS"))}
	fakeAnswers["self-candidate-id"] = map[string]string{q: kubeList(selfReport("conformance", "catalyst-conformance", selfCandidate, "PASS"))}
	fakeAnswers["self-no-release"] = map[string]string{q: kubeList(selfReport("conformance", "catalyst-conformance", "", "PASS"))}
	fakeAnswers["self-other-writer"] = map[string]string{q: kubeList(selfReport("conformance", "kyverno", selfRelease, "PASS"))}
	// The result label and the results are read apart: a FAIL label over
	// results that all passed, and a PASS label over a failed result.
	fakeAnswers["self-result-fail"] = map[string]string{q: kubeList(selfReport("conformance", "catalyst-conformance", selfRelease, "FAIL", "FND-G05=pass"))}
	fakeAnswers["self-pass-over-a-fail"] = map[string]string{q: kubeList(selfReport("conformance", "catalyst-conformance", selfRelease, "PASS",
		"FND-G04=pass", "FND-G05=fail"))}
	fakeAnswers["self-no-result"] = map[string]string{q: kubeList(selfReport("conformance", "catalyst-conformance", selfRelease, "", "FND-G05=pass"))}
	fakeAnswers["self-required-failed"] = map[string]string{q: kubeList(selfReport("conformance", "catalyst-conformance", selfRelease, "FAIL",
		"NET-G01=fail", "FND-G05=fail", "SVC-G02=warn"))}
	fakeAnswers["self-not-served"] = map[string]string{q: fakeNotServed}
	// Region b is a follower: it runs no conformance Job and is not judged.
	fakeAnswers["self-follower-empty"] = map[string]string{q: kubeList(good), "b clusterpolicyreports.wgpolicyk8s.io": kubeList()}
	fakeAnswers["self-follower-only"] = map[string]string{q: kubeList(), "b clusterpolicyreports.wgpolicyk8s.io": kubeList(good)}
}

// selfReads runs the check against a stand-in kubectl that logs its arguments
// and gives its n-th read the n-th answer, every later read the last one. An
// answer that starts with "error:" is what kubectl writes on stderr when it
// fails (exit 1). It returns the runner, the number of reads and the
// arguments of the reads, one line each.
func selfReads(t *testing.T, wait time.Duration, answers ...string) (*runner, string, string) {
	t.Helper()
	dir := t.TempDir()
	script := `#!/usr/bin/env bash
d='` + dir + `'
printf '%s\n' "$*" >> "$d/args"
n=0; [ -f "$d/reads" ] && n=$(cat "$d/reads")
n=$((n+1)); echo "$n" > "$d/reads"
f="$d/$n.answer"; [ -f "$f" ] || f="$d/last.answer"
if grep -q '^error:' "$f"; then cat "$f" >&2; exit 1; fi
cat "$f"
`
	hostFile(t, dir, "kubectl", 0o700, []byte(script))
	for i, a := range answers {
		hostFile(t, dir, strconv.Itoa(i+1)+".answer", 0o600, []byte(a))
	}
	hostFile(t, dir, "last.answer", 0o600, []byte(answers[len(answers)-1]))
	selfReportWait, selfReportEvery = wait, time.Millisecond
	cc := &CheckContext{Candidate: Candidate{ID: selfCandidate},
		Regions: []kube.Region{{ID: "region-a", Kubeconfig: "a", Kubectl: filepath.Join(dir, "kubectl")}}}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(selfConformanceID, StateExpectedFail)}},
		[]Check{selfConformanceCheck{}}, cc, true)
	var read [2]string
	for i, f := range []string{"reads", "args"} {
		b, err := os.ReadFile(filepath.Clean(filepath.Join(dir, f)))
		if err != nil {
			t.Fatal(err)
		}
		read[i] = string(b)
	}
	return r, strings.TrimSpace(read[0]), read[1]
}

// The release of a candidate is the version tools/guards/cmd/release-publish
// gives the candidate's kit: its command verdict, built from the tree, prints
// version=<versionOf> for a candidate whose verdict passed and refuses an id
// of another form. candidateRelease must give the same for every id.
func TestCandidateReleaseIsTheVersionOfReleasePublish(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "release-publish")
	build := exec.Command("go", "build", "-o", bin, "./cmd/release-publish") //nolint:gosec // G204: the go of PATH, with arguments of the test
	build.Dir = "../../../../../tools/guards"
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build of tools/guards/cmd/release-publish: %v\n%s", err, out)
	}
	for _, id := range []string{selfCandidate, "20261120T000000Z-4be7a11", "20261120T000105Z-4be7a11", "20261120T235959Z-4be7a11",
		"20261231T100000Z-0000000", "1.20261120.60000", "20261120T060000Z-4BE7A11", "20261120T060000Z-4be7a11x", "rc/" + selfCandidate, ""} {
		verdict := filepath.Join(t.TempDir(), "verdict.json")
		hostFile(t, filepath.Dir(verdict), "verdict.json", 0o600, []byte(`{"checks":[{"ID":"FND-G15","State":"required","Green":true,`+
			`"Reason":"PASS in 2 of 2 records of the pair, candidate `+id+`"}]}`))
		out, err := exec.Command(bin, "verdict", "-verdict", verdict, "-candidate", id).Output() //nolint:gosec // G204: the program the test built, with arguments of the test
		want := ""
		if v, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "version="); ok && err == nil {
			want = v
		}
		if got := candidateRelease(id); got != want || (want == "" && err == nil) {
			t.Errorf("the candidate %q: candidateRelease gives %q, release-publish verdict gives %q (%v)", id, got, want, err)
		}
	}
}

func TestSelfConformanceCheck(t *testing.T) {
	if _, ok := registry[selfConformanceID]; !ok || selfConformanceID != "FND-G15" {
		t.Fatalf("check %s is not registered", selfConformanceID)
	}
	// Step 2 reads every 15 seconds for 10 minutes.
	if selfReportWait != 10*time.Minute || selfReportEvery != 15*time.Second {
		t.Fatalf("step 2 reads every %s for %s, not every 15s for 10m", selfReportEvery, selfReportWait)
	}
	// The release of a candidate is the version the release train gives its kit.
	for id, want := range map[string]string{selfCandidate: selfRelease, "20261120T000000Z-4be7a11": "1.20261120.0",
		"20261120T000105Z-4be7a11": "1.20261120.105", "20261120T235959Z-4be7a11": "1.20261120.235959",
		"1.20261120.60000": "", "20261120T060000Z-4BE7A11": "", "20261120T060000Z-4be7a11x": ""} {
		if got := candidateRelease(id); got != want {
			t.Errorf("the release of the candidate %q is %q, want %q", id, got, want)
		}
	}
	wait, every := selfReportWait, selfReportEvery
	selfReportWait = 0
	t.Cleanup(func() { selfReportWait, selfReportEvery = wait, every })
	for name, c := range map[string]struct {
		scenario, candidate string
		want                string // "" = PASS, else a part of the reason of the FAIL
	}{
		"the report of the candidate passed":   {"self-ok", selfCandidate, ""},
		"the run names no candidate":           {"self-ok", "", "the run names no candidate (--candidate-id)"},
		"a candidate of another form":          {"self-ok", "rc-1", `the candidate "rc-1" is not <yyyymmdd>T<hhmmss>Z-<7 hex>`},
		"no report":                            {"self-absent", selfCandidate, "region region-a holds no report conformance"},
		"a report of an earlier release":       {"self-earlier", selfCandidate, `names the release "1.20261119.60000", not 1.20261120.60000, the release of the candidate 20261120T060000Z-4be7a11`},
		"a report that names the candidate id": {"self-candidate-id", selfCandidate, `names the release "20261120T060000Z-4be7a11", not 1.20261120.60000`},
		"a report without a release":           {"self-no-release", selfCandidate, `names the release "", not 1.20261120.60000`},
		"a report another writer manages":      {"self-other-writer", selfCandidate, `is managed by "kyverno", not by catalyst-conformance`},
		"the run failed":                       {"self-result-fail", selfCandidate, `the result of the run in self on 20261120T060000Z-4be7a11 is "FAIL", not PASS`},
		"a PASS label over a failed check":     {"self-pass-over-a-fail", selfCandidate, "failed 1 required checks: FND-G05"},
		"the report has no result":             {"self-no-result", selfCandidate, `is "", not PASS`},
		"required checks failed":               {"self-required-failed", selfCandidate, "failed 2 required checks: FND-G05, NET-G01"},
		"the kind is not served":               {"self-not-served", selfCandidate, "the report conformance could not be read: [region-a] kubectl get clusterpolicyreports.wgpolicyk8s.io -o json -A --field-selector metadata.name=conformance: exit status 1: error: the server doesn't have a resource type"},
		"only the primary region is judged":    {"self-follower-empty", selfCandidate, ""},
		"a follower's report does not count":   {"self-follower-only", selfCandidate, "region region-a holds no report conformance"},
	} {
		r := runCheck(t, c.scenario, selfConformanceCheck{}, &CheckContext{Candidate: Candidate{ID: c.candidate}})
		got := r.run.Checks[0]
		switch {
		case c.want == "" && got.Status != Pass:
			t.Errorf("%s: want PASS, got %+v", name, got)
		case c.want != "" && (got.Status != Fail || !strings.Contains(got.Reason, c.want)):
			t.Errorf("%s: want FAIL with %q, got %+v", name, c.want, got)
		}
	}

	// Three steps, and the evidence holds what was compared.
	r := runCheck(t, "self-ok", selfConformanceCheck{}, &CheckContext{Candidate: Candidate{ID: selfCandidate}})
	if len(r.run.Steps) != 3 {
		t.Fatalf("want three steps, got %d", len(r.run.Steps))
	}
	s1, s2, s3 := r.run.Steps[0], r.run.Steps[1], r.run.Steps[2]
	if s1.ID != "FND-G15.1" || s1.Evidence["candidate"] != selfCandidate || s1.Evidence["candidate_release"] != selfRelease {
		t.Errorf("step 1 does not hold the candidate and its release: %+v", s1)
	}
	if s2.ID != "FND-G15.2" || s2.Evidence["release"] != selfRelease || s2.Evidence["run_id"] != "20261120T061500Z-ab12" {
		t.Errorf("step 2 does not hold the release and the run of the report: %+v", s2)
	}
	if s3.ID != "FND-G15.3" || s3.Evidence["result"] != "PASS" || s3.Evidence["results"] != 3 || len(s3.Evidence["failed"].([]string)) != 0 {
		t.Errorf("step 3 does not hold the result: %+v", s3)
	}
	r = runCheck(t, "self-required-failed", selfConformanceCheck{}, &CheckContext{Candidate: Candidate{ID: selfCandidate}})
	if s3 := r.run.Steps[2]; s3.Status != Fail || strings.Join(s3.Evidence["failed"].([]string), ",") != "FND-G05,NET-G01" || s3.Evidence["result"] != "FAIL" {
		t.Errorf("step 3 does not hold the failed checks: %+v", s3)
	}

	// The report of the candidate appears on the third read: one read alone
	// fails, and the reads that step 2 repeats find it. Each read asks for the
	// report by its name.
	none := kubeList()
	earlier := kubeList(selfReport("conformance", "catalyst-conformance", "1.20261119.60000", "PASS"))
	report := kubeList(selfReport("conformance", "catalyst-conformance", selfRelease, "PASS", "FND-G05=pass"))
	byName := "--kubeconfig a get clusterpolicyreports.wgpolicyk8s.io -o json -A --field-selector metadata.name=conformance\n"
	if r, reads, args := selfReads(t, 0, none, earlier, report); r.run.Checks[0].Status != Fail || reads != "1" || args != byName ||
		!strings.Contains(r.run.Checks[0].Reason, "holds no report conformance") {
		t.Errorf("a single read: want FAIL after 1 read, got %+v after %s reads of %q", r.run.Checks[0], reads, args)
	}
	if r, reads, args := selfReads(t, time.Minute, none, earlier, report); r.run.Checks[0].Status != Pass || reads != "3" ||
		args != strings.Repeat(byName, 3) {
		t.Errorf("repeated reads: want PASS on the third read, got %+v after %s reads of %q", r.run.Checks[0], reads, args)
	}
	// A read that fails (the API server did not answer, the kind is not
	// served yet) is read again within the same bound, as an absent report
	// is; when the bound runs out, the failure names what the read gave.
	refused := "error: the server doesn't have a resource type \"clusterpolicyreports\"\n"
	if r, reads, _ := selfReads(t, time.Minute, refused, report); r.run.Checks[0].Status != Pass || reads != "2" {
		t.Errorf("a failed read, then the report: want PASS on the second read, got %+v after %s reads", r.run.Checks[0], reads)
	}
	if r, reads, _ := selfReads(t, 0, refused, report); r.run.Checks[0].Status != Fail || reads != "1" ||
		!strings.Contains(r.run.Checks[0].Reason, `the report conformance could not be read: [region-a] kubectl get clusterpolicyreports.wgpolicyk8s.io`) ||
		!strings.Contains(r.run.Checks[0].Reason, `doesn't have a resource type "clusterpolicyreports"`) {
		t.Errorf("a failed read alone: want FAIL that names the read after 1 read, got %+v after %s reads", r.run.Checks[0], reads)
	}
}

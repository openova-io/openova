package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The tests of a run in self. Its kubectl gets no --kubeconfig argument, so
// the fake of fake_kubectl_test.go, which needs one, cannot stand in for it.

const selfDigest = "sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// selfKubectl writes the stand-in kubectl into dir. It logs every call in
// dir/calls, answers `get <resource>` with dir/<resource>.json and keeps the
// input of `apply` in dir/applied.json.
func selfKubectl(t *testing.T, dir string) string {
	t.Helper()
	script := `#!/usr/bin/env bash
d='` + dir + `'
printf '%s\n' "$*" >> "$d/calls"
if [ "$1" = apply ]; then cat > "$d/applied.json"; exit 0; fi
if [ "$1" = get ] && [ -f "$d/$2.json" ]; then cat "$d/$2.json"; exit 0; fi
echo "error: no answer for $*" >&2
exit 1
`
	hostFile(t, dir, "kubectl", 0o700, []byte(script))
	return filepath.Join(dir, "kubectl")
}

// writeAnswer stores the answer of `get <resource>`.
func writeAnswer(t *testing.T, dir, resource, list string) {
	t.Helper()
	hostFile(t, dir, resource+".json", 0o600, []byte(list))
}

// pinnedRelease is a fixture HelmRelease whose spec names want and whose
// newest deployed history entry is got ("" for none).
func pinnedRelease(namespace, name, want, got string) obj {
	hr := fakeRelease(namespace, name, false, "Ready", "True")
	hr["spec"] = obj{"chart": obj{"spec": obj{"chart": name, "version": want}}}
	if got != "" {
		hr["status"].(obj)["history"] = []obj{{"status": "deployed", "chartVersion": got}}
	}
	return hr
}

func TestReleasesBehind(t *testing.T) {
	suspended := pinnedRelease("flux-system", "bp-velero", "1.0.0", "0.9.0")
	suspended["spec"].(obj)["suspend"] = true
	unpinned := pinnedRelease("flux-system", "bp-oci", "", "2.0.0")
	// A range names no single version: `*` is what the API writes for a chart from a GitRepository.
	anyVersion := pinnedRelease("flux-system", "local-path", "*", "0.0.30")
	atLeast := pinnedRelease("flux-system", "bp-range", ">=1.0.0", "0.9.0")
	var list struct{ Items []kube.Object }
	if err := json.Unmarshal([]byte(kubeList(
		pinnedRelease("flux-system", "bp-cilium", "1.4.20", "1.4.20"),
		pinnedRelease("flux-system", "bp-harbor", "1.2.0", "1.1.0"),
		pinnedRelease("gitea", "bp-gitea", "3.0.0", ""),
		suspended, unpinned, anyVersion, atLeast)), &list); err != nil {
		t.Fatal(err)
	}
	compared, behind := releasesBehind(list.Items)
	want := []string{"flux-system/bp-harbor runs 1.1.0 and its spec names 1.2.0", "gitea/bp-gitea runs no deployed version and its spec names 3.0.0"}
	if compared != 3 || strings.Join(behind, "|") != strings.Join(want, "|") {
		t.Fatalf("compared %d, behind %q; want 3, %q", compared, behind, want)
	}
}

func TestWaitForReleases(t *testing.T) {
	for _, tc := range []struct {
		name, list, status string
	}{
		{"every release runs its version", kubeList(pinnedRelease("flux-system", "bp-cilium", "1.4.20", "1.4.20")), Pass},
		{"a release runs another version", kubeList(pinnedRelease("flux-system", "bp-cilium", "1.4.20", "1.4.19")), Fail},
		{"a release whose spec names the range *", kubeList(pinnedRelease("flux-system", "bp-cilium", "1.4.20", "1.4.20"),
			pinnedRelease("flux-system", "local-path", "*", "0.0.30")), Pass},
		{"a pre-release runs another version", kubeList(pinnedRelease("flux-system", "bp-cilium", "1.4.20-rc.1", "1.4.19")), Fail},
		{"no release is found", kubeList(), Fail},
		{"the releases cannot be read", "", Fail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			region := kube.Region{ID: "region-a", Kubectl: selfKubectl(t, dir)}
			if tc.list != "" {
				writeAnswer(t, dir, hrResource, tc.list)
			}
			r := &runner{out: io.Discard, run: &Run{}}
			r.waitForReleases(context.Background(), region, 0)
			if len(r.run.Steps) != 1 || r.run.Steps[0].ID != "D0.12" || r.run.Steps[0].Status != tc.status {
				t.Fatalf("steps %+v, want one step D0.12 with status %s", r.run.Steps, tc.status)
			}
		})
	}
}

func TestBuildReport(t *testing.T) {
	finished := time.Date(2026, 11, 20, 10, 15, 0, 0, time.UTC)
	run := &Run{RunID: "20261120T101500Z-9c0d", Result: "FAIL", FinishedAt: finished, Checks: []CheckResult{
		{ID: "FND-G04", StateAtRun: StateRequired, Status: Pass},
		{ID: "FND-G05", StateAtRun: StateRequired, Status: Fail, Reason: "a node port"},
		{ID: "FND-G01", StateAtRun: StateExpectedFail, Status: Fail, Reason: "a digest"},
		{ID: "FND-G08", StateAtRun: StateExpectedFail, Status: Skip, Reason: "the run does not declare multi-region"},
	}}
	b, err := json.Marshal(BuildReport("conformance", selfRelease, run))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		APIVersion, Kind string
		Metadata         struct {
			Name   string
			Labels map[string]string
		}
		Summary map[string]int
		Results []struct {
			Source, Policy, Rule, Result, Severity, Message string
			Timestamp                                       struct{ Seconds int64 }
			Properties                                      map[string]string
		}
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	l, want := got.Metadata.Labels, []string{"FND-G04 pass high", "FND-G05 fail high", "FND-G01 warn low", "FND-G08 skip low"}
	if got.APIVersion != "wgpolicyk8s.io/v1alpha2" || got.Kind != "ClusterPolicyReport" || got.Metadata.Name != "conformance" ||
		len(l) != 4 || l["app.kubernetes.io/managed-by"] != "catalyst-conformance" || l["catalyst.openova.io/run-id"] != "20261120T101500Z-9c0d" ||
		l["catalyst.openova.io/release"] != selfRelease || l["catalyst.openova.io/result"] != "FAIL" ||
		len(got.Results) != len(want) || fmt.Sprint(got.Summary) != "map[error:0 fail:1 pass:1 skip:1 warn:1]" {
		t.Fatalf("the report is %s", b)
	}
	// A run that names no release writes no release label.
	labels := BuildReport("conformance", "", run)["metadata"].(map[string]any)["labels"].(map[string]any)
	if _, ok := labels["catalyst.openova.io/release"]; ok || len(labels) != 3 || labels["catalyst.openova.io/result"] != "FAIL" {
		t.Fatalf("the labels of a run without a release are %v", labels)
	}
	for i, res := range got.Results {
		if res.Policy+" "+res.Result+" "+res.Severity != want[i] || res.Rule != res.Policy || res.Source != "catalyst-conformance" ||
			res.Timestamp.Seconds != finished.Unix() || res.Properties["state"] != run.Checks[i].StateAtRun || res.Message == "" {
			t.Fatalf("result %d is %+v, want %s", i, res, want[i])
		}
	}
	// The label result is the result of the run, not a summary of its
	// results: a run that failed while every check passed (its releases did
	// not converge, step D0.12) is labelled FAIL over a result pass, and a run
	// that passed is labelled PASS over whatever its results hold.
	for _, c := range []struct{ run, check, label, result string }{{Fail, Pass, "FAIL", "pass"}, {Pass, Fail, "PASS", "fail"}} {
		r := &Run{RunID: run.RunID, Result: c.run, Checks: []CheckResult{{ID: "FND-G04", StateAtRun: StateRequired, Status: c.check, Reason: "x"}}}
		rep := BuildReport("conformance", selfRelease, r)
		label := rep["metadata"].(map[string]any)["labels"].(map[string]any)["catalyst.openova.io/result"]
		if result := rep["results"].([]any)[0].(map[string]any)["result"]; label != c.label || result != c.result {
			t.Errorf("a run %s with a check %s: the label is %v over the result %v, want %s over %s", c.run, c.check, label, result, c.label, c.result)
		}
	}
}

func TestSelfProducer(t *testing.T) {
	env := map[string]string{"ACCEPT_JOB_NAMESPACE": "catalyst-conformance", "ACCEPT_JOB_NAME": "conformance-1"}
	if p := selfProducer(func(k string) string { return env[k] }); p.Kind != "manual" || p.Job != nil {
		t.Fatalf("a Job without its uid gave %+v", p)
	}
}

// selfManifest writes a manifest in which FND-G04 lists self, FND-G05 lists
// cloud only and FND-G13 lists self but is destructive.
func selfManifest(t *testing.T, dir string) string {
	t.Helper()
	m := Manifest{Schema: ManifestSchema, Checks: []ManifestCheck{
		{ID: "FND-G04", State: StateExpectedFail, RunsIn: []string{"self"}, Needs: []string{}, Implementation: suiteRoot + "internal/suite/check_releases.go"},
		{ID: "FND-G05", State: StateExpectedFail, RunsIn: []string{"cloud"}, Needs: []string{}, Implementation: suiteRoot + "internal/suite/check_nodeport.go"},
		{ID: "FND-G13", State: StateExpectedFail, RunsIn: []string{"self"}, Destructive: true, Needs: []string{}, Implementation: suiteRoot + "internal/suite/check_wipe.go"},
	}}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	hostFile(t, dir, "gates.json", 0o600, b)
	return filepath.Join(dir, "gates.json")
}

// appliedReport is the report that a run in self applied, as the stand-in
// kubectl kept it.
type appliedReport struct {
	Kind     string
	Metadata struct{ Labels map[string]string }
	Results  []struct{ Policy, Result string }
}

// executeSelfOn runs the suite in self, with no wait, against the stand-in
// kubectl in dir, whose HelmReleases are the one release hr, and writes the
// record into records. It returns the run and the report it applied.
func executeSelfOn(t *testing.T, dir string, hr obj, records string) (*Run, appliedReport) {
	t.Helper()
	selfKubectl(t, dir) // found on the PATH as kubectl: the region of a run in self names no binary
	writeAnswer(t, dir, hrResource, kubeList(hr))
	writeAnswer(t, dir, "namespaces", kubeList())
	writeAnswer(t, dir, "pods", kubeList(fakePod("kube-system", "cilium-1", 0, "")))
	for k, v := range map[string]string{"PATH": dir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"ACCEPT_JOB_NAMESPACE": "catalyst-conformance", "ACCEPT_JOB_NAME": "conformance-1", "ACCEPT_JOB_UID": "u-1",
		"SUITE_GIT_SHA": strings.Repeat("4be7a11c0d", 4)} {
		t.Setenv(k, v)
	}
	cfg := Config{Env: "sample", RunIn: string(RunInSelf), Manifest: selfManifest(t, dir), RegionA: "region-a",
		SuiteImageDigest: selfDigest, ReportName: "conformance", Release: selfRelease, Journeys: "J1,J2,J3,J4,J5",
		Record: true, RecordDir: records}
	run, err := Execute(context.Background(), cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	var report appliedReport
	b, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "applied.json")))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &report); err != nil {
		t.Fatalf("the applied report is %s (%v)", b, err)
	}
	return run, report
}

// TestExecuteSelf runs the suite in self against the stand-in kubectl. When
// ACCEPT_SAMPLE_RECORD_DIR is set the record stays there, so that
// `scripts/acceptance-gate.py validate-record` can prove that a record of a run
// in self and the schema of that tool agree.
func TestExecuteSelf(t *testing.T) {
	dir := t.TempDir()
	records := os.Getenv("ACCEPT_SAMPLE_RECORD_DIR")
	if records == "" {
		records = t.TempDir()
	}
	run, report := executeSelfOn(t, dir, pinnedRelease("flux-system", "bp-cilium", "1.4.20", "1.4.20"), records)
	if run.RunIn != "self" || run.SuiteImageDigest != selfDigest || run.Candidate != (Candidate{}) || run.Result != Pass ||
		run.Producer.Kind != "job" || run.Producer.Job.UID != "u-1" || run.SuiteGitSHA != strings.Repeat("4be7a11c0d", 4) {
		t.Fatalf("the record of a run in self is %+v", run)
	}
	if len(run.Checks) != 1 || run.Checks[0].ID != "FND-G04" || run.Checks[0].Status != Pass || len(run.Journeys) != 0 {
		t.Fatalf("checks %+v, journeys %v: want FND-G04 alone and no journey", run.Checks, run.Journeys)
	}
	if run.Steps[0].ID != "D0.12" || run.Steps[0].Status != Pass {
		t.Fatalf("the first step is %+v, want D0.12 PASS", run.Steps[0])
	}
	calls, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "calls")))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "--kubeconfig") || !strings.HasSuffix(string(calls), "apply -f -\n") {
		t.Fatalf("kubectl was called with\n%s", calls)
	}
	if report.Kind != "ClusterPolicyReport" || len(report.Results) != 1 ||
		report.Results[0].Policy != "FND-G04" || report.Results[0].Result != "pass" ||
		report.Metadata.Labels["catalyst.openova.io/release"] != selfRelease ||
		report.Metadata.Labels["catalyst.openova.io/result"] != "PASS" {
		t.Fatalf("the applied report is %+v", report)
	}
	files, err := filepath.Glob(filepath.Join(records, "sample-*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no record was written in %s (%v)", records, err)
	}
}

// A run in self whose releases did not converge (step D0.12 failed) is FAIL,
// and its report says so in its result label while its one check passed:
// FND-G15 reads that label apart from the results.
func TestExecuteSelfReleasesBehind(t *testing.T) {
	run, report := executeSelfOn(t, t.TempDir(), pinnedRelease("flux-system", "bp-cilium", "1.4.20", "1.4.19"), t.TempDir())
	if run.Result != Fail || run.Steps[0].ID != "D0.12" || run.Steps[0].Status != Fail || len(run.Checks) != 1 || run.Checks[0].Status != Pass {
		t.Fatalf("the run is %s with the steps %+v and the checks %+v; want FAIL, D0.12 FAIL and FND-G04 PASS", run.Result, run.Steps, run.Checks)
	}
	if len(report.Results) != 1 || report.Results[0].Result != "pass" || report.Metadata.Labels["catalyst.openova.io/result"] != "FAIL" ||
		report.Metadata.Labels["catalyst.openova.io/release"] != selfRelease {
		t.Fatalf("the applied report is %+v, want the label FAIL over the result pass", report)
	}
}

// The Job of bp-conformance (platform/conformance/chart/templates/job.yaml)
// gives the run in self every input as an environment variable. The binary
// cmd/sovereign-acceptance, built from the tree and run with the flags of the
// Job's command and exactly the variables the Job sets, carries each into the
// run: ACCEPT_RELEASE becomes the report's release label, and
// ACCEPT_WAIT_FOR_RELEASE 0 ends the wait for releases that do not converge,
// where the default of 30 minutes would run into the deadline of the test.
func TestTheBinaryReadsTheVariablesOfTheJob(t *testing.T) {
	dir, records := t.TempDir(), t.TempDir()
	bin := filepath.Join(t.TempDir(), "sovereign-acceptance")
	build := exec.Command("go", "build", "-o", bin, "./cmd/sovereign-acceptance") //nolint:gosec // G204: the go of PATH, with arguments of the test
	build.Dir = "../.."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build of cmd/sovereign-acceptance: %v\n%s", err, out)
	}
	selfKubectl(t, dir)
	writeAnswer(t, dir, hrResource, kubeList(pinnedRelease("flux-system", "bp-cilium", "1.4.20", "1.4.19")))
	writeAnswer(t, dir, "namespaces", kubeList())
	writeAnswer(t, dir, "pods", kubeList(fakePod("kube-system", "cilium-1", 0, "")))
	values := map[string]string{"ACCEPT_ENV": "t1.example.test", "ACCEPT_CONSOLE": "https://console.t1.example.test",
		"ACCEPT_REGION_A": "region-x", "ACCEPT_SUITE_IMAGE_DIGEST": selfDigest, "ACCEPT_WAIT_FOR_RELEASE": "0",
		"ACCEPT_RELEASE": selfRelease, "ACCEPT_JOB_NAMESPACE": "catalyst-system", "ACCEPT_JOB_NAME": "conformance-0123456789",
		"ACCEPT_JOB_UID": "u-1"}
	job, err := os.ReadFile("../../../../../platform/conformance/chart/templates/job.yaml")
	if err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + dir, "SUITE_GIT_SHA=" + strings.Repeat("4be7a11c0d", 4)}
	set := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^\s*- name: (ACCEPT_\w+)$`).FindAllStringSubmatch(string(job), -1) {
		v, ok := values[m[1]]
		if !ok {
			t.Fatalf("the Job sets %s, which this test gives no value", m[1])
		}
		set[m[1]] = true
		env = append(env, m[1]+"="+v)
	}
	if len(set) != len(values) {
		t.Fatalf("the Job sets %v, the test gives %v", set, values)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "run", "--run-in", "self", "--report-name", "conformance", "--manifest", selfManifest(t, dir), //nolint:gosec // G204: the program the test built, with arguments of the test
		"--repo-root", dir, "--record", "--record-dir", records)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "acceptance run in self env=t1.example.test run=") || !strings.Contains(string(out), " region=region-x\n") {
		t.Fatalf("the run in self: %v\n%s", err, out)
	}
	var report appliedReport
	if b, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "applied.json"))); err != nil || json.Unmarshal(b, &report) != nil ||
		report.Metadata.Labels["catalyst.openova.io/release"] != selfRelease || report.Metadata.Labels["catalyst.openova.io/result"] != "FAIL" {
		t.Fatalf("the applied report is %+v (%v)", report, err)
	}
	files, err := filepath.Glob(filepath.Join(records, "t1.example.test-*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("the records are %v (%v), want one", files, err)
	}
	var rec Run
	if b, err := os.ReadFile(files[0]); err != nil || json.Unmarshal(b, &rec) != nil || rec.Console != "https://console.t1.example.test" ||
		rec.SuiteImageDigest != selfDigest || rec.Producer.Job == nil ||
		*rec.Producer.Job != (ProducerJob{Namespace: "catalyst-system", Name: "conformance-0123456789", UID: "u-1"}) {
		t.Fatalf("the record is %+v (%v)", rec, err)
	}
}

func TestExecuteSelfRefuses(t *testing.T) {
	dir := t.TempDir()
	good := Config{Env: "sample", RunIn: string(RunInSelf), Manifest: selfManifest(t, dir), RegionA: "region-a",
		SuiteImageDigest: selfDigest, ReportName: "conformance"}
	for _, tc := range []struct {
		name, want string
		change     func(*Config)
	}{
		{"a digest that is a tag", "--suite-image-digest", func(c *Config) { c.SuiteImageDigest = "latest" }},
		{"no region", "--region-a", func(c *Config) { c.RegionA = "" }},
		{"no manifest", "--manifest", func(c *Config) { c.Manifest = "" }},
		{"no report name", "--report-name", func(c *Config) { c.ReportName = "" }},
		{"a release that is no label value", "--release", func(c *Config) { c.Release = "1.4.0+build.7" }},
		{"a release of 64 characters", "--release", func(c *Config) { c.Release = "1." + strings.Repeat("0", 62) }},
		// A label value starts and ends with a letter or a digit.
		{"a release that starts with -", "--release", func(c *Config) { c.Release = "-1.4.0" }},
		{"a release that ends with -", "--release", func(c *Config) { c.Release = "1.4.0-" }},
		{"a release that starts with _", "--release", func(c *Config) { c.Release = "_1.4.0" }},
		{"a release that ends with _", "--release", func(c *Config) { c.Release = "1.4.0_" }},
		{"a release that starts with .", "--release", func(c *Config) { c.Release = ".1.4.0" }},
		{"a release that ends with .", "--release", func(c *Config) { c.Release = "1.4.0." }},
		{"a release of one -", "--release", func(c *Config) { c.Release = "-" }},
		{"a negative wait", "--wait-for-release", func(c *Config) { c.WaitForReleaseMinutes = -1 }},
		{"a discover run", "discover", func(c *Config) { c.ReadOnly = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := good
			tc.change(&cfg)
			if _, err := Execute(context.Background(), cfg, io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error about %s", err, tc.want)
			}
		})
	}
	// A release version, a release of one character, one with - _ and . inside
	// and one of 63 characters are label values; TestExecuteSelf runs on a release version.
	for _, v := range []string{selfRelease, "1.4.0", "1", "1.4.0-rc_1", "1." + strings.Repeat("0", 61)} {
		if !labelValue.MatchString(v) {
			t.Errorf("the release %q (%d characters) is refused", v, len(v))
		}
	}
}

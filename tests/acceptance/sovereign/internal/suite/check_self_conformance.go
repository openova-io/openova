package suite

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check FND-G15, Self-conformance: the run in self of the Sovereign finished
// on the candidate, and its report shows no failed required check.
//
// A run in self (--run-in self, with --release naming the release the
// Sovereign runs) writes the ClusterPolicyReport selfReportName (report.go,
// BuildReport) with the labels catalyst.openova.io/release, the release it
// ran on, and catalyst.openova.io/result, PASS or FAIL. It runs as the
// account catalyst-conformance of bp-catalyst-platform, which runs in the
// primary region only (a follower region suspends it), so only the primary
// region is judged.
//
// The release a Sovereign of the candidate runs is not the candidate id but
// its release version (candidateRelease): the release train builds the kit of
// the candidate <yyyymmdd>T<hhmmss>Z-<7 hex> once, at the version
// 1.<yyyymmdd>.<hhmmss without its leading zeros>
// (tools/guards/cmd/release-publish, versionOf), the kit writes that version
// as RELEASE_RUNNING_VERSION (core/cmd/sovereign-ops/internal/releasebuild/
// kit.go), and slot 99 passes it to the run in self as --release.
//
//  1. The run names a candidate of that form. Without one there is nothing to
//     compare the report with, and the check fails.
//  2. The primary region holds the report, written by the suite (label
//     app.kubernetes.io/managed-by catalyst-conformance), whose release label
//     is the release of the candidate. The report is read by its name (kubectl
//     get with --field-selector metadata.name=conformance). A run in self
//     first waits until every HelmRelease runs its version (step D0.12), so a
//     report that is absent, or that names an earlier release, and a read
//     that fails (the API server did not answer, the kind is not served yet)
//     are read again every selfReportEvery until selfReportWait has passed;
//     the failure then names what the last read saw.
//  3. The result label of that report is PASS, and none of its results is
//     fail (a required check that failed).
//
// The check only runs kubectl get.
const selfConformanceID = "FND-G15"

// selfReportName is the report of the run in self: the default of
// --report-name (ACCEPT_REPORT_NAME).
const selfReportName = "conformance"

// selfReportResource is the resource of the report.
const selfReportResource = "clusterpolicyreports.wgpolicyk8s.io"

// How long step 2 waits for the report of the candidate, and how often it reads.
var selfReportWait, selfReportEvery = 10 * time.Minute, 15 * time.Second

// candidateForm is the form of a candidate id of the release train.
var candidateForm = regexp.MustCompile(`^([0-9]{8})T([0-9]{6})Z-[0-9a-f]{7}$`)

// candidateRelease is the release version of the candidate id, as
// tools/guards/cmd/release-publish (versionOf) gives it to the candidate's
// kit: 1.<yyyymmdd>.<hhmmss without its leading zeros>. It is "" when the id
// is not of candidateForm.
func candidateRelease(id string) string {
	m := candidateForm.FindStringSubmatch(id)
	if m == nil {
		return ""
	}
	hms := strings.TrimLeft(m[2], "0")
	if hms == "" {
		hms = "0"
	}
	return "1." + m[1] + "." + hms
}

type selfConformanceCheck struct{}

func init() { RegisterCheck(selfConformanceCheck{}) }

func (selfConformanceCheck) ID() string { return selfConformanceID }

func (selfConformanceCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	primary := cc.Regions[0]
	candidate := cc.Candidate.ID
	want := candidateRelease(candidate)
	rec.Step(selfConformanceID+".1", "the run names the candidate whose release the report must name", func(ev Evidence) error {
		ev["candidate"], ev["candidate_release"] = candidate, want
		switch {
		case candidate == "":
			return errors.New("the run names no candidate (--candidate-id): no report can be compared with it")
		case want == "":
			return fmt.Errorf("the candidate %q is not <yyyymmdd>T<hhmmss>Z-<7 hex>, so it has no release version to compare the report with", candidate)
		}
		return nil
	})

	var report kube.Object
	rec.Step(selfConformanceID+".2", "region "+primary.ID+" holds the report "+selfReportName+" of the run in self on the release of the candidate", func(ev Evidence) error {
		if want == "" {
			return errors.New("the run names no candidate with a release version")
		}
		start := time.Now()
		release, runID := "", ""
		_, err := poll(ctx, selfReportWait, selfReportEvery, func() (bool, string, error) {
			release, runID, report = "", "", nil
			o, found, err := getNamed(ctx, primary, selfReportResource, "", selfReportName)
			switch {
			case err != nil:
				return false, fmt.Sprintf("the report %s could not be read: %v", selfReportName, err), nil
			case !found:
				return false, "region " + primary.ID + " holds no report " + selfReportName, nil
			}
			if by := o.Str("metadata", "labels", "app.kubernetes.io/managed-by"); by != ReportSource {
				return false, fmt.Sprintf("the report %s is managed by %q, not by %s", selfReportName, by, ReportSource), nil
			}
			release, runID = o.Str("metadata", "labels", reportReleaseLabel), o.Str("metadata", "labels", reportRunIDLabel)
			if release != want {
				return false, fmt.Sprintf("the report %s names the release %q, not %s, the release of the candidate %s", selfReportName, release, want, candidate), nil
			}
			report = o
			return true, "", nil
		})
		ev["release"], ev["run_id"] = release, runID
		ev["waited_seconds"] = int(time.Since(start).Seconds())
		return err
	})

	rec.Step(selfConformanceID+".3", "the report's result is PASS and no required check failed", func(ev Evidence) error {
		if report == nil {
			return errors.New("no report of the candidate was read")
		}
		result := report.Str("metadata", "labels", reportResultLabel)
		failed := []string{}
		results := report.Objects("results")
		for _, r := range results {
			if r.Str("result") == "fail" {
				failed = append(failed, r.Str("policy"))
			}
		}
		sort.Strings(failed)
		ev["result"], ev["results"], ev["failed"] = result, len(results), failed
		switch {
		case len(failed) > 0:
			return fmt.Errorf("the run in self on %s failed %d required checks: %s", candidate, len(failed), strings.Join(failed, ", "))
		case result != Pass:
			return fmt.Errorf("the result of the run in self on %s is %q, not %s", candidate, result, Pass)
		}
		return nil
	})
	return nil
}

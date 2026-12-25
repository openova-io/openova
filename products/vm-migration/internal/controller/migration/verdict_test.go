package migration

import (
	"testing"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/probe"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// probeVerdicts is every reason vmcopy probe can print and whether it is a
// verdict on the address: it answered, or nothing answered from the probe's
// own network. A reason added to package probe fails this test until it is
// classified here.
var probeVerdicts = map[result.Reason]bool{
	probe.Answered:     true,
	probe.Refused:      true,
	probe.NoRoute:      true,
	probe.TimedOut:     true,
	probe.BadArguments: false,
	probe.NoNetwork:    false,
	probe.NotResolved:  false,
	probe.DialFailed:   false,
	probe.Stopped:      false,
	probe.SourceUnread: false,
	probe.NotTheSource: false,
}

// fenceVerdicts is every reason vmcopy fence and unfence can print and
// whether it is a verdict: the provider answered and the action failed.
var fenceVerdicts = map[result.Reason]bool{
	result.NotFencedByOwner:   true,
	result.FenceRecordMissing: true,
	result.ThumbprintMismatch: true,
	result.LoginFailed:        true,
	result.WriteFailed:        true,
	result.ReadFailed:         false,
	result.Timeout:            false,
}

// Every reason the worker can print is classified, as the worker's own last
// line classifies it: only a verdict moves the rollback on; every other end
// is tried again.
func TestEveryReasonTheWorkerPrintsIsClassified(t *testing.T) {
	reasons := probe.Reasons()
	if len(reasons) != len(probeVerdicts) {
		t.Fatalf("package probe has the reasons %q; the controller classifies %d", reasons, len(probeVerdicts))
	}
	for _, r := range reasons {
		verdict, ok := probeVerdicts[r]
		if !ok {
			t.Fatalf("the probe reason %q is not classified by the controller", r)
		}
		if probe.Verdict(r) != verdict {
			t.Errorf("the worker says %q is a verdict %v; the controller %v", r, probe.Verdict(r), verdict)
		}
		if r == probe.Answered {
			continue
		}
		// What a failed probe tells the rollback.
		for _, c := range []struct {
			phase migrationv1alpha1.RollbackPhase
			data  string
			want  bool
		}{
			{rbProbing, "", !verdict},
			{rbProbing, `{"poweredOn":true}`, !verdict},
			{rbCheckingSourceOff, `{"poweredOn":false}`, !verdict},
			{rbCheckingSourceOff, `{"poweredOn":true}`, true},
			{rbCheckingSourceOff, "", true},
		} {
			res := &jobResult{Result: result.Result{Command: "probe", Error: result.Fail(r, "m")}, read: true}
			if c.data != "" {
				res.Data = []byte(c.data)
			}
			if got := unreached(c.phase, res); got != c.want {
				t.Errorf("%s with %s %s: no verdict %v; want %v", c.phase, r, c.data, got, c.want)
			}
		}
	}
	for r, verdict := range fenceVerdicts {
		if result.Unreached(r) == verdict {
			t.Errorf("result.Unreached(%q) is %v; the fence's verdict is %v", r, result.Unreached(r), verdict)
		}
		for _, phase := range []migrationv1alpha1.RollbackPhase{rbUnfencingSource, rbUndoingRefencingSource, rbNeedsAPerson} {
			res := &jobResult{Result: result.Result{Command: "fence", Error: result.Fail(r, "m")}, read: true}
			if got := unreached(phase, res); got != !verdict {
				t.Errorf("%s with %s: no verdict %v; want %v", phase, r, got, !verdict)
			}
		}
	}
	// A probe result without an error is no verdict either.
	if !unreached(rbProbing, &jobResult{read: true}) {
		t.Error("a probe that failed without a reason is taken as a verdict")
	}
}

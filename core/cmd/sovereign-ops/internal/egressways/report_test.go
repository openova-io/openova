package egressways

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/proof"
)

// recording is kubectl with a status ConfigMap that keeps what is written; with
// refused it takes no write.
func recording(regions map[string]cluster, status map[string]string, refused bool) proof.Kubectl {
	read := kubectl(regions)
	return func(ctx context.Context, kubeconfig string, stdin []byte, args ...string) ([]byte, error) {
		if !slices.Contains(args, "patch") {
			return read(ctx, kubeconfig, stdin, args...)
		}
		if refused {
			return nil, errors.New("Forbidden")
		}
		if len(args) != 8 || kubeconfig != "" || strings.Join(args[:7], " ") != "-n catalyst patch configmap status --type=merge -p" {
			return nil, errors.New("not the step's status: " + kubeconfig + " " + strings.Join(args, " "))
		}
		var p struct {
			Data map[string]string `json:"data"`
		}
		if err := json.Unmarshal([]byte(args[7]), &p); err != nil {
			return nil, err
		}
		maps.Copy(status, p.Data)
		return nil, nil
	}
}

// ended runs what the step runs at the end of its window.
func ended(t *testing.T, k proof.Kubectl, args ...string) (log string, err error) {
	t.Helper()
	t.Setenv("CUTOVER_NAMESPACE", "catalyst")
	t.Setenv("STATUS_CONFIGMAP", "status")
	var out strings.Builder
	_, err = run(context.Background(), append([]string{"--run", "7", "--fqdn", own, "--secondary-kubeconfigs", folder(t)}, args...), &out, k)
	return out.String(), err
}

// TestTheLastCheckRecordsItsSource: only the check that ends the window writes
// from what it knows that the hold stood, per region, and only where it did.
func TestTheLastCheckRecordsItsSource(t *testing.T) {
	c := sovereign()
	_, hold, err := closed(t, map[string]cluster{".": c}, "primary")
	if err != nil {
		t.Fatal(err)
	}
	silent, valid := c, c
	silent.hold = hold
	valid.hold = strings.Replace(hold, `"metadata"`, `"status":{"conditions":[{"type":"Valid","status":"True"}]},"metadata"`, 1)
	status := map[string]string{}
	log, err := ended(t, recording(map[string]cluster{".": valid, second: silent}, status, false), "--phase", "check", "--last")
	if err == nil || !strings.HasPrefix(err.Error(), "region "+second+": ") {
		t.Errorf("a hold without Cilium's word: %v", err)
	}
	got := status["proof.hold.primary.knownFrom"]
	if len(status) != 1 || !strings.HasPrefix(got, "7:region primary: ") || !strings.Contains(got, "Cilium's operator calls it valid") {
		t.Errorf("the status is %q, want the source of region primary alone", status)
	}
	if want := "[egress-block-test] at the end of the window: " + strings.TrimPrefix(got, "7:") + "\n"; log != want {
		t.Errorf("the log says %q, want %q", log, want)
	}
}

// TestTheReportNamesAllThatWasNotJudged: the record of each region is the list
// its hold gave and every thing the step's own files say this run left out.
func TestTheReportNamesAllThatWasNotJudged(t *testing.T) {
	const (
		fresh = "; a fresh pull by a workload that the step did not roll before the hold (its log names each)"
		door  = "; the front door (no host of it is named, or it did not answer clean before the hold)"
		far   = "; the front door as this region reaches it (it is asked from the first region alone)"
	)
	files := map[string]string{
		"not_proven_primary.txt":           "Pods on the host network; port 53\n",
		"not_proven_" + second + ".txt":    "Pods on the host network\n",
		"ws_not_measured.txt":              second + " (3 exist, 0 in the baseline)\n" + second + "-2 (1 of 2 judged)\n",
		"baseline_hr.txt":                  "apps/old=False\napps/both=False\n",
		"baseline_ks.txt":                  "apps/both=False\n",
		"baseline_hr_" + second + ".txt":   "\n",
		"baseline_ks_" + second + ".txt":   "flux-system/broken=False\n",
		"baseline_hr_" + second + "-2.txt": "apps/other=False\n",
	}
	folderOf := func(without string) string {
		dir := t.TempDir()
		for n, text := range files {
			if n != without {
				if err := os.WriteFile(filepath.Join(dir, n), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		return dir
	}
	for judged, front := range map[string]string{"": door, "yes": ""} {
		status := map[string]string{}
		log, err := ended(t, recording(nil, status, false), "--phase", "report", "--regions", "primary  "+second, "--work", folderOf(""), "--front-door", judged)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			"step.egress-block-test.region.primary.notProven":        "7:Pods on the host network; port 53" + fresh + front + "; what was not Ready before the window: apps/both apps/old",
			"step.egress-block-test.region." + second + ".notProven": "7:Pods on the host network" + fresh + far + "; cloud Workspaces: 3 exist, 0 in the baseline; what was not Ready before the window: flux-system/broken",
		}
		if !maps.Equal(status, want) {
			t.Errorf("front door %q: the status is\n%q, want\n%q", judged, status, want)
		}
		for region, v := range map[string]string{"primary": want["step.egress-block-test.region.primary.notProven"], second: want["step.egress-block-test.region."+second+".notProven"]} {
			if line := "[egress-block-test] region " + region + ": not judged: " + strings.TrimPrefix(v, "7:") + "\n"; !strings.Contains(log, line) {
				t.Errorf("the log does not hold %q:\n%s", line, log)
			}
		}
	}

	// A region whose own list is lost has no whole report; the other still gets its own.
	status := map[string]string{}
	if _, err := ended(t, recording(nil, status, false), "--phase", "report", "--work", folderOf("not_proven_primary.txt")); err == nil || !strings.HasPrefix(err.Error(), "region primary: ") || len(status) != 1 {
		t.Errorf("a list that is lost: %v, status %q", err, status)
	}
	// A status that takes no write is a warning, as for each line of the step.
	log, err := ended(t, recording(nil, nil, true), "--phase", "report", "--regions", "primary", "--work", folderOf(""))
	if err != nil || !strings.Contains(log, "WARNING: could not write step.egress-block-test.region.primary.notProven to catalyst/status: Forbidden") {
		t.Errorf("a refused write: %v: %s", err, log)
	}
}

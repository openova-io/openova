package latehandover

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

// script runs the loop over a fixed list of looks ("skip" = the loops pause for
// this pass) and returns how many looks had been taken at each hand-over.
func script(t *testing.T, stopAtHandover bool, looks ...string) (handovers []int, log string) {
	t.Helper()
	var out bytes.Buffer
	at, done := 0, false
	Loop{
		Loops: &lifecycle.Loops{}, Log: slog.New(slog.NewTextHandler(&out, nil)), ID: "d1", Interval: time.Millisecond,
		Candidate: func() bool { return !done && at < len(looks) },
		Pass: func(string) lifecycle.Pass {
			if looks[at] == "skip" {
				at++
				return lifecycle.PassSkip
			}
			return lifecycle.PassRun
		},
		Short:    func() string { at++; return looks[at-1] },
		HandOver: func() bool { handovers = append(handovers, at); done = stopAtHandover; return done },
	}.Run()
	return handovers, out.String()
}

func TestRun_NeedsTwoConvergedLooksInARow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		looks []string
		want  int // looks taken at the hand-over; 0 = none
	}{
		{"one look alone", []string{""}, 0},
		{"two in a row", []string{"", ""}, 2},
		{"never two in a row", []string{"", "short", "", "short", ""}, 0},
		{"a pause between them", []string{"", "skip", ""}, 0},
		{"after a setback", []string{"", "short", "", ""}, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := script(t, true, tc.looks...)
			if tc.want == 0 && len(got) != 0 || tc.want != 0 && (len(got) != 1 || got[0] != tc.want) {
				t.Errorf("handed over after looks %v, want %d (0 = never)", got, tc.want)
			}
		})
	}
}

// A hand-over that did not complete is tried again, after two looks of its own.
func TestRun_TriesAgainWhenTheHandoverDidNotComplete(t *testing.T) {
	if got, _ := script(t, false, "", "", "", ""); len(got) != 2 || got[0] != 2 || got[1] != 4 {
		t.Errorf("handed over after looks %v, want 2 and 4", got)
	}
}

// The pause grows with every failure, stays under the cap, and is not the same
// for every record.
func TestPauseAfter_DoublesUpToTheCap(t *testing.T) {
	for failures, base := range map[int]time.Duration{1: 10 * time.Minute, 2: 20 * time.Minute, 3: 40 * time.Minute, 9: maxPause, 5000: maxPause} {
		seen := map[time.Duration]bool{}
		for range 50 {
			got := pauseAfter(DefaultInterval, failures)
			if got < base || got > base+base/5 {
				t.Fatalf("after %d failures: %s, want %s and up to a fifth more", failures, got, base)
			}
			seen[got] = true
		}
		if len(seen) < 2 {
			t.Errorf("after %d failures: always the same pause", failures)
		}
	}
}

func TestRun_WaitsLongerAfterEveryFailure(t *testing.T) {
	_, log := script(t, false, "", "", "", "", "", "")
	for _, want := range []string{"failures=1", "failures=2", "failures=3"} {
		if !strings.Contains(log, want) {
			t.Errorf("no %s in:\n%s", want, log)
		}
	}
	began := time.Now()
	at := 0
	Loop{
		Loops: &lifecycle.Loops{}, Log: slog.New(slog.DiscardHandler), ID: "d1", Interval: 20 * time.Millisecond,
		Candidate: func() bool { return at < 5 },
		Pass:      func(string) lifecycle.Pass { return lifecycle.PassRun },
		Short:     func() string { at++; return "" },
		HandOver:  func() bool { return false },
	}.Run()
	// Pauses of 20, 40, 20 and 80 ms; without the back-off 80 ms in all.
	if took := time.Since(began); took < 160*time.Millisecond {
		t.Errorf("five looks with two failures took %s, want at least 160ms", took)
	}
}

func TestRun_SwitchedOffLooksAtNothing(t *testing.T) {
	t.Setenv(EnabledEnv, "false")
	if got, log := script(t, true, "", ""); len(got) != 0 || !strings.Contains(log, EnabledEnv) {
		t.Errorf("handed over after looks %v; log:\n%s", got, log)
	}
	t.Setenv(EnabledEnv, "")
	if got, _ := script(t, true, "", ""); len(got) != 1 {
		t.Error("an empty switch turned the loop off")
	}
}

func TestRun_LogsOnChangeOnly(t *testing.T) {
	_, log := script(t, true, "a", "a", "a", "b", "b", "", "")
	if n := strings.Count(log, "looked at the cluster"); n != 3 {
		t.Errorf("%d lines for three states:\n%s", n, log)
	}
}

func TestRun_EndsWithTheHandoverState(t *testing.T) {
	asked := false
	Loop{
		Loops: &lifecycle.Loops{}, Log: slog.New(slog.DiscardHandler), ID: "d1", Interval: time.Hour,
		Candidate: func() bool { return true },
		Pass:      func(string) lifecycle.Pass { return lifecycle.PassEnd },
		Short:     func() string { asked = true; return "" },
		HandOver:  func() bool { t.Error("handed over"); return true },
	}.Run()
	if asked {
		t.Error("the cluster was asked after the parent's loops had ended")
	}
}

func TestMissing(t *testing.T) {
	for _, tc := range []struct {
		ready, total int
		want         bool
	}{{66, 66, false}, {45, 45, false}, {65, 66, true}, {44, 44, true}, {0, 0, true}} {
		if got := Missing(tc.ready, tc.total) != ""; got != tc.want {
			t.Errorf("Missing(%d, %d) names a gap: %v, want %v", tc.ready, tc.total, got, tc.want)
		}
	}
}

func TestCensus_SuspendedReleaseCountsNowhere(t *testing.T) {
	release := func(name, ready string, suspend bool) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
			"metadata": map[string]any{"name": name, "namespace": helmwatch.FluxNamespace},
			"spec":     map[string]any{"suspend": suspend},
			"status":   map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": ready}}},
		}}
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{helmwatch.HelmReleaseGVR: "HelmReleaseList"},
		release("bp-cilium", "True", false), release("bp-gitea", "False", false),
		release("bp-velero", "False", true), release("bp-harbor", "True", true))
	ready, total, ids, err := CensusWithClient(context.Background(), dyn)
	if err != nil || ready != 1 || total != 2 || len(ids) != 1 || !ids["cilium"] {
		t.Errorf("ready=%d total=%d ids=%v err=%v, want 1 of 2 and cilium alone", ready, total, ids, err)
	}
}

func TestAwaitClusters_ReturnsWhenEveryRegionIsListed(t *testing.T) {
	asked := 0
	AwaitClusters(func() []string { asked++; return []string{"d1", "d1-region-b", "other"} }, "d1", 2)
	if asked != 1 {
		t.Errorf("the cache was asked %d times", asked)
	}
}

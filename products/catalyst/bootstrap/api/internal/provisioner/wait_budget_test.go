package provisioner

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// runWithin returns a run's context with its budget, limit of time left at now.
func runWithin(t *testing.T, limit time.Duration, now time.Time) context.Context {
	t.Helper()
	ctx, cancel := context.WithDeadline(context.Background(), now.Add(limit))
	t.Cleanup(cancel)
	return WithWaitBudget(ctx, now)
}

// pausesOf asks for one thing that never comes, and returns its pauses.
func pausesOf(ctx context.Context, now time.Time) (got []time.Duration) {
	for tried := 1; ; tried++ {
		pause, again := NextTry(ctx, tried, now)
		if !again {
			return got
		}
		got, now = append(got, pause), now.Add(pause)
	}
}

// CLD-608: the waiting of a run fits the time the run has: the first run's 180
// minutes hold the whole schedule, a second try's 30 minutes wait for 10, and a
// run with next to no time does not wait.
func TestWaitBudget_FitsTheTimeOfTheRun(t *testing.T) {
	now := time.Now()
	const m = time.Minute
	for _, tc := range []struct {
		limit time.Duration
		want  []time.Duration
	}{
		{180 * m, []time.Duration{90 * time.Second, 3 * m, 6 * m, 12 * m, 24 * m}},
		{30 * m, []time.Duration{90 * time.Second, 3 * m, 5*m + 30*time.Second}},
		{4 * m, nil},
		{0, nil},
		{-m, nil},
	} {
		if got := pausesOf(runWithin(t, tc.limit, now), now); !slices.Equal(got, tc.want) {
			t.Errorf("a run of %v pauses %v; want %v", tc.limit, got, tc.want)
		}
	}
}

// What one step waited the next has no more, also when both ask at once, and a
// second WithWaitBudget on the way down opens no second budget.
func TestWaitBudget_IsOneForTheWholeRun(t *testing.T) {
	now := time.Now()
	ctx := runWithin(t, 180*time.Minute, now)
	sums := make([]time.Duration, 4)
	var wg sync.WaitGroup
	for i := range sums {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, p := range pausesOf(WithWaitBudget(ctx, now), now) {
				sums[i] += p
			}
		}()
	}
	wg.Wait()
	var all time.Duration
	for _, s := range sums {
		all += s
	}
	if limit := schedule(); all > limit || all <= limit-firstPause {
		t.Errorf("four steps waited %v in all (%v); want the one budget of %v spent", all, sums, limit)
	}
	if again := pausesOf(ctx, now); again != nil {
		t.Errorf("a fifth step still waits %v", again)
	}
}

// The notice states the number of tries and the time of the last one that this
// run can have.
func TestNextTryNotice_StatesTheEnd(t *testing.T) {
	now := time.Date(2026, 5, 4, 10, 0, 0, 0, time.UTC)
	ctx := WithWaitBudget(context.Background(), now)
	if b := ctx.Value(waitBudgetKey{}).(*waitBudget); b.left != schedule() {
		t.Fatalf("a run without an end has a budget of %v; want the schedule", b.left)
	}
	ctx.Value(waitBudgetKey{}).(*waitBudget).left = 10 * time.Minute
	pause, _ := NextTry(ctx, 1, now)
	got := NextTryNotice(ctx, "no address", "none free", 1, now, pause)
	for _, want := range []string{"The cloud answered: none free", "Try 1 of 4", "the next try is at 10:01:30 UTC", "the last one is at 10:10:00 UTC"} {
		if !strings.Contains(got, want) {
			t.Errorf("notice %q lacks %q", got, want)
		}
	}
}

// waitingRun runs Provision for two provider groups. The apply of the first
// group is refused first times, that of the second always; the cloud's answer
// names both projects.
func waitingRun(t *testing.T, limit time.Duration, first int) (total time.Duration, page string, res *Result, names []string, err error) {
	t.Helper()
	f := newTwoGroupFixture(t)
	overlaySitePacks(t, "huawei", "hetzner")
	f.p.ModulePath = filepath.Join(ProvidersDir, "hetzner")
	f.outA = tofuOutputDocument(t, map[string]any{
		"control_plane_ip": "192.0.2.10", "load_balancer_ip": "192.0.2.20", "console_load_balancer_ip": "192.0.2.30",
		"control_plane_ips_per_region": map[string]string{"zone-tag-a": "192.0.2.10"}, "network_registry": e2eRegistryA,
	})
	f.req.BcpTopology = BcpTopologyActiveActive
	f.req.Credentials["project_id"] = "0a1b2c3d4e5f60718293a4b5c6d7e8f9"
	names = []string{"0a1b2c3d4e5f60718293a4b5c6d7e8f9", "test-project"}
	f.p.tofu = f.runner(nil, func(dir string, args []string) error {
		if args[0] != "apply" {
			return nil
		}
		if f.groupOf(dir) == "A" {
			if first--; first < 0 {
				return nil
			}
		}
		return errors.New("exit status 1 | stderr: \nError: Provider produced inconsistent result after apply: no address in project " + strings.Join(names, " or ") + "\n")
	})
	f.p.pause = func(_ context.Context, d time.Duration) error { total += d; return nil }
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	events := make(chan Event, 4096)
	res, err = f.p.Provision(ctx, f.req, events)
	close(events)
	for ev := range events {
		page += ev.Message + "\n"
	}
	return total, page, res, names, err
}

// CLD-608: the groups of one installation share its budget, in a first run and
// in a second try, and a run without the time to wait ends at the first refusal
// with the cloud's words. No text that leaves the run names a project.
func TestProvision_WaitsOnceForAllItsGroupsAndNamesNoProject(t *testing.T) {
	// A second try of 30 minutes may wait for 10. Each of the two groups takes
	// 1.5 and 3 minutes of them; the minute that is left is shorter than the
	// first pause, so it is not waited.
	for _, tc := range []struct {
		limit time.Duration
		want  time.Duration
	}{{180 * time.Minute, schedule()}, {30 * time.Minute, 9 * time.Minute}, {3 * time.Minute, 0}} {
		t.Run(tc.limit.String(), func(t *testing.T) {
			first := 2
			if tc.want == 0 {
				first = 0
			}
			total, page, res, names, err := waitingRun(t, tc.limit, first)
			var partial *PartialRegionMaterialisationError
			if !errors.As(err, &partial) || res == nil || len(res.Groups) != 2 {
				t.Fatalf("limit %v: result %+v, error %v; want the partial failure of group 1", tc.limit, res, err)
			}
			if total > tc.want || total < tc.want-time.Second {
				t.Errorf("limit %v: waited %v; want %v", tc.limit, total, tc.want)
			}
			if tc.want > 0 && !strings.Contains(page, "the last one is at ") {
				t.Errorf("limit %v: no line states the end: %s", tc.limit, page)
			}
			for what, text := range map[string]string{"error": err.Error(), "group status": res.Groups[1].Error} {
				if !strings.Contains(text, "no address in project [project]") {
					t.Errorf("limit %v: the %s lacks the cloud's words without the project: %s", tc.limit, what, text)
				}
			}
			for _, name := range names {
				if strings.Contains(page+err.Error()+res.Groups[1].Error, name) {
					t.Errorf("limit %v: a text names the project %s", tc.limit, name)
				}
			}
		})
	}
}

// A short value is not cut out: it would take other words apart.
func TestProjectNames_LeavesShortValuesAlone(t *testing.T) {
	req := Request{Provider: "addressless", Credentials: map[string]string{"project_id": " P ", "cloud_project_id": "abc-project", "region": "region-1"}}
	if got := (&Provisioner{}).projectNames(req); !slices.Equal(got, []string{"abc-project"}) {
		t.Errorf("projectNames = %q; want abc-project alone", got)
	}
	plain := errors.New("nothing to cut")
	if got := withoutProjectNames([]string{"abc-project"}, plain); got != plain {
		t.Errorf("an error without the name became %v", got)
	}
	if withoutProjectNames([]string{"abc-project"}, nil) != nil {
		t.Error("no error became one")
	}
}

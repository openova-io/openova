package egresshold

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"
)

// cluster is a Sovereign in memory: which regions are closed, how far the
// step's Job is, and the cutover's status.
type cluster struct {
	mu        sync.Mutex
	regions   []string
	closed    map[string]bool
	refuse    map[string]bool
	phase     Phase
	status    map[string]string
	noRecord  bool // the status can be read but not written
	noStatus  bool // the status cannot be read
	noList    bool // the list of the regions cannot be read
	said      []string
	openCalls int
}

func newCluster(regions ...string) *cluster {
	c := &cluster{regions: regions, closed: map[string]bool{}, refuse: map[string]bool{}, status: map[string]string{LeftKey: join(regions)}}
	for _, r := range regions {
		c.closed[r] = true
	}
	return c
}

func (c *cluster) set(change func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change()
}

func (c *cluster) installation() Installation {
	return Installation{
		Regions: func(context.Context) (names []string, err error) {
			c.set(func() {
				names = slices.Clone(c.regions)
				if c.noList {
					names, err = []string{Primary}, errors.New("the Secret does not answer")
				}
			})
			return names, err
		},
		Open: func(_ context.Context, region string) (err error) {
			c.set(func() {
				c.openCalls++
				if c.refuse[region] {
					err = errors.New("refused")
					return
				}
				c.closed[region] = false
			})
			return err
		},
		Phase: func(context.Context) (p Phase, err error) { c.set(func() { p = c.phase }); return p, nil },
		Read: func(context.Context) (status map[string]string, err error) {
			c.set(func() {
				status = maps.Clone(c.status)
				if c.noStatus {
					status, err = nil, errors.New("no answer")
				}
			})
			return status, err
		},
		Record: func(_ context.Context, patch map[string]string) (err error) {
			c.set(func() {
				if c.noRecord {
					err = errors.New("no answer")
					return
				}
				maps.Copy(c.status, patch)
			})
			return err
		},
		Say: func(level, _ string) { c.set(func() { c.said = append(c.said, level) }) },
		Log: slog.New(slog.DiscardHandler),
	}
}

func (c *cluster) until(t *testing.T, what string, holds func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		ok := false
		c.set(func() { ok = holds() })
		if ok {
			return
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t.Fatalf("never: %s (closed %v, status %v)", what, c.closed, c.status)
}

func keeper() *Keeper {
	return &Keeper{Times: Times{Call: 200 * time.Millisecond, Pause: 10 * time.Millisecond, PauseMax: 20 * time.Millisecond, Wait: 300 * time.Millisecond, Watch: 20 * time.Millisecond}}
}

func TestStepEnded_OpensEveryRegionAndClearsTheRecord(t *testing.T) {
	c := newCluster(Primary, "b", "c")
	keeper().StepEnded(t.Context(), t.Context(), c.installation())
	c.until(t, "every region open and none recorded", func() bool {
		return !c.closed[Primary] && !c.closed["b"] && !c.closed["c"] && c.status[LeftKey] == ""
	})
	if !slices.Equal(c.said, []string{"info"}) {
		t.Errorf("said %v", c.said)
	}
}

func TestBegin_NamesTheRegionsBeforeTheyCloseAndEndsAnOlderRelease(t *testing.T) {
	c := newCluster(Primary, "b")
	c.refuse["b"] = true
	c.status[LeftKey] = "gone"
	k := keeper()
	k.StepEnded(t.Context(), t.Context(), c.installation())
	patch := map[string]string{}
	if err := k.Begin(t.Context(), c.installation(), patch); err != nil {
		t.Fatal(err)
	}
	if got := patch[LeftKey]; got != "b,gone,primary" && got != "b,primary" {
		t.Errorf("Begin = %q, want every region of the step", got)
	}
	// The new Job closes b: the older release must not open it.
	c.set(func() { c.refuse["b"] = false; c.phase = Running; c.status[LeftKey] = "b,primary" })
	ctx, stop := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer stop()
	k.Watch(ctx, func() (Installation, bool) { return c.installation(), true })
	c.until(t, "b keeps its hold while its step runs", func() bool { return c.closed["b"] })
}

func TestWatch_KeepsTheRecordUntilTheJobHasEnded(t *testing.T) {
	c := newCluster(Primary)
	c.phase = Ending // its Pod may still close the region again
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go keeper().Watch(ctx, func() (Installation, bool) { return c.installation(), true })
	c.until(t, "opened", func() bool { return !c.closed[Primary] })
	c.set(func() { c.closed[Primary] = true })
	c.until(t, "opened again after the Pod closed it once more", func() bool { return !c.closed[Primary] })
	c.set(func() {
		if c.status[LeftKey] != Primary {
			t.Errorf("the record is %q while the Job may still close the region", c.status[LeftKey])
		}
		c.phase = Ended
	})
	c.until(t, "record cleared after the Job's end", func() bool { return c.status[LeftKey] == "" })
}

func TestRelease_AStatusWithoutAnswerDelaysNoRegionAndIsWrittenLater(t *testing.T) {
	c := newCluster(Primary, "b")
	c.noStatus = true
	keeper().StepEnded(t.Context(), t.Context(), c.installation())
	c.until(t, "open without a status", func() bool { return !c.closed[Primary] && !c.closed["b"] })
	c.set(func() { c.noStatus, c.noRecord = false, true })
	time.Sleep(60 * time.Millisecond)
	c.set(func() {
		if c.status[LeftKey] != "b,primary" {
			t.Errorf("the record is %q", c.status[LeftKey])
		}
		c.noRecord = false
	})
	c.until(t, "record cleared once it can be written", func() bool { return c.status[LeftKey] == "" })
}

func TestStepEnded_AnEngineThatYieldsLeavesTheRunningProof(t *testing.T) {
	c := newCluster(Primary)
	c.phase = Running
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	k := keeper()
	k.StepEnded(ended, ended, c.installation())
	if !c.closed[Primary] || c.status[LeftKey] != Primary {
		t.Fatalf("the hold of a running proof was touched: closed %v, status %v", c.closed, c.status)
	}
	c.phase = Ended
	k.StepEnded(ended, ended, c.installation())
	if c.closed[Primary] {
		t.Fatal("an engine that yields after the Job's end left the region closed")
	}
}

func TestWatch_WithoutARecordCallsNoRegion(t *testing.T) {
	c := newCluster(Primary)
	c.status[LeftKey] = ""
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	keeper().Watch(ctx, func() (Installation, bool) { return c.installation(), true })
	if c.openCalls != 0 {
		t.Errorf("%d calls to the region", c.openCalls)
	}
}

// SOV-733: the record says why a region is left, and no longer than it is left.
func TestRelease_TheStatusSaysWhyARegionIsLeft(t *testing.T) {
	c := newCluster(Primary, "b")
	c.refuse["b"] = true
	keeper().StepEnded(t.Context(), t.Context(), c.installation())
	c.until(t, "b left with its reason", func() bool {
		return c.status[LeftKey] == "b" && c.status[WhyKey] == "b: refused"
	})
	c.set(func() { c.refuse["b"] = false })
	c.until(t, "neither region nor reason", func() bool { return c.status[LeftKey] == "" && c.status[WhyKey] == "" })
}

func TestRelease_TheReasonIsWrittenWhileTheJobEnds(t *testing.T) {
	c := newCluster(Primary, "b")
	c.refuse["b"], c.phase = true, Ending
	keeper().StepEnded(t.Context(), t.Context(), c.installation())
	c.until(t, "the reason beside the whole record", func() bool {
		return c.status[LeftKey] == "b,primary" && c.status[WhyKey] == "b: refused"
	})
}

func TestUnreadList_IsNotAnEmptyOne(t *testing.T) {
	c := newCluster(Primary, "b")
	c.noList = true
	c.status[LeftKey] = ""
	k := keeper()
	patch := map[string]string{}
	if err := k.Begin(t.Context(), c.installation(), patch); err == nil {
		t.Error("a proof begins although its regions are not measured")
	}
	if got, want := patch[LeftKey], Unread+","+Primary; got != want {
		t.Errorf("the record of a proof that runs already = %q, want %q", got, want)
	}
	c.set(func() { maps.Copy(c.status, patch) })
	k.StepEnded(t.Context(), t.Context(), c.installation())
	c.until(t, "the primary open, the rest not measured", func() bool {
		return !c.closed[Primary] && c.closed["b"] && c.status[LeftKey] == Unread && c.status[WhyKey] == Unread+": the Secret does not answer"
	})
	if !slices.Equal(c.said, []string{"warn"}) {
		t.Errorf("said %v, want a warning and not that every region is open", c.said)
	}
	c.set(func() { c.noList = false })
	c.until(t, "b opened once the list is read", func() bool { return !c.closed["b"] && c.status[LeftKey] == "" && c.status[WhyKey] == "" })
}

func TestBegin_AnUnreadRecordIsNotAnEmptyOne(t *testing.T) {
	c := newCluster(Primary)
	c.noStatus = true
	if err := keeper().Begin(t.Context(), c.installation(), map[string]string{}); err == nil {
		t.Error("a proof begins although what an earlier one left is not known")
	}
}

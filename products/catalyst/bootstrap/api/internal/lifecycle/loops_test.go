package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// TestLoopsStandingIsTheListOfRunningLoops covers the one list: a loop is
// listed from Start to Stop, under its own deployment only, once.
func TestLoopsStandingIsTheListOfRunningLoops(t *testing.T) {
	var l Loops
	if got := l.Standing("a"); got == nil || len(got) != 0 {
		t.Fatalf("zero value: Standing = %#v, want an empty non-nil list", got)
	}
	if _, ok := l.Start("a", "mesh"); !ok {
		t.Fatal("first Start of a/mesh refused")
	}
	if _, ok := l.Start("a", "mesh"); ok {
		t.Fatal("second Start of a/mesh accepted: a deployment must never run two copies of one loop")
	}
	if _, ok := l.Start("a", "retry"); !ok {
		t.Fatal("Start of a/retry refused")
	}
	if _, ok := l.Start("b", "mesh"); !ok {
		t.Fatal("Start of b/mesh refused: another deployment's loop of the same name")
	}
	if got, want := l.Standing("a"), []string{"mesh", "retry"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Standing(a) = %v, want %v", got, want)
	}
	l.Stop("a", "mesh")
	if got, want := l.Standing("a"), []string{"retry"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after Stop(a, mesh): Standing(a) = %v, want %v", got, want)
	}
	if got, want := l.Standing("b"), []string{"mesh"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Stop(a, mesh) touched b: Standing(b) = %v, want %v", got, want)
	}
	l.Stop("a", "retry")
	if got := l.Standing("a"); len(got) != 0 {
		t.Fatalf("after both Stops: Standing(a) = %v, want empty", got)
	}
	if _, ok := l.Start("a", "mesh"); !ok {
		t.Fatal("Start after Stop refused: a stopped loop must be startable again")
	}
}

// TestLoopsWakeReachesOnlyItsOwnDeployment: the hand-over of one child wakes
// that child's loops and no other's, and Wake never blocks.
func TestLoopsWakeReachesOnlyItsOwnDeployment(t *testing.T) {
	var l Loops
	wakeA, _ := l.Start("a", "mesh")
	wakeB, _ := l.Start("b", "mesh")
	l.Wake("a")
	l.Wake("a") // the buffer holds one signal; the second must not block
	l.Wake("absent")
	select {
	case <-wakeA:
	default:
		t.Fatal("Wake(a) did not signal a's loop")
	}
	select {
	case <-wakeB:
		t.Fatal("Wake(a) signalled b's loop")
	default:
	}
}

// TestReadHandover is the table of every combination of the two stamps, and
// of a record with no result.
func TestReadHandover(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name string
		res  *provisioner.Result
		want HandoverState
		text string
	}{
		{name: "no result", res: nil, want: HandoverNotKnown, text: "not-known"},
		{name: "no stamp", res: &provisioner.Result{}, want: HandoverNotDone, text: "not-handed-over"},
		{name: "fired, not completed", res: &provisioner.Result{HandoverFiredAt: &now}, want: HandoverNotKnown, text: "not-known"},
		{name: "completed only", res: &provisioner.Result{HandoverCompletedAt: &now}, want: HandoverDone, text: "handed-over"},
		{name: "fired and completed", res: &provisioner.Result{HandoverFiredAt: &now, HandoverCompletedAt: &now}, want: HandoverDone, text: "handed-over"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ReadHandover(c.res)
			if got != c.want {
				t.Fatalf("ReadHandover = %v, want %v", got, c.want)
			}
			if got.String() != c.text {
				t.Fatalf("String = %q, want %q", got.String(), c.text)
			}
		})
	}
}

// TestNextPass: handed over ends the loop and says so, not handed over runs
// it silently, not known skips it with a warning, never ends it.
func TestNextPass(t *testing.T) {
	cases := []struct {
		state HandoverState
		want  Pass
		level string
		msg   string
	}{
		{state: HandoverDone, want: PassEnd, level: "level=INFO", msg: "standing loop ended"},
		{state: HandoverNotDone, want: PassRun},
		{state: HandoverNotKnown, want: PassSkip, level: "level=WARN", msg: "standing loop pass skipped"},
	}
	for _, c := range cases {
		t.Run(c.state.String(), func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, nil))
			if got := NextPass(log, "dep-1", "mesh", c.state); got != c.want {
				t.Fatalf("NextPass = %v, want %v", got, c.want)
			}
			out := buf.String()
			if c.msg == "" {
				if out != "" {
					t.Fatalf("a pass that runs logs nothing, got %q", out)
				}
				return
			}
			for _, want := range []string{c.level, c.msg, "id=dep-1", "loop=mesh", "handover=" + c.state.String()} {
				if !strings.Contains(out, want) {
					t.Fatalf("log %q lacks %q", out, want)
				}
			}
		})
	}
}

// TestWaitReturnsOnWakeTimerOrContext covers the three ways out of a wait.
func TestWaitReturnsOnWakeTimerOrContext(t *testing.T) {
	wake := make(chan struct{}, 1)
	wake <- struct{}{}
	start := time.Now()
	if err := Wait(context.Background(), time.Hour, wake); err != nil {
		t.Fatalf("woken: err = %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("a wake did not cut the wait short")
	}
	if err := Wait(context.Background(), time.Millisecond, nil); err != nil {
		t.Fatalf("timer: err = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Wait(ctx, time.Hour, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ended ctx: err = %v, want context.Canceled", err)
	}
}

// TestEndStopsTheNamedLoopsAndLetsNoneStart: End ends Context, waits for the
// loops of its names and for no other, says when one outlives its wait, and no
// loop starts after it.
func TestEndStopsTheNamedLoopsAndLetsNoneStart(t *testing.T) {
	var l Loops
	ctx := l.Context()
	for _, loop := range [][2]string{{"a", "mesh"}, {"b", "mesh"}, {"a", "other"}} {
		if _, ok := l.Start(loop[0], loop[1]); !ok {
			t.Fatalf("Start of %v refused", loop)
		}
	}
	if ctx.Err() != nil {
		t.Fatal("Context ended before End")
	}
	go func() {
		<-ctx.Done()
		l.Stop("a", "mesh")
	}()
	over, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if l.End(over, "mesh") {
		t.Fatal("End = true while the loop of b still runs")
	}
	l.Stop("b", "mesh")
	if !l.End(over, "mesh") {
		t.Fatal("End = false although every loop of the name has returned; only a/other runs")
	}
	if _, ok := l.Start("c", "mesh"); ok {
		t.Fatal("a loop started after End")
	}
	if got, want := l.Standing("a"), []string{"other"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Standing(a) = %v, want %v", got, want)
	}
}

// TestLoopsEndEndsTheContext: Context has no deadline; End ends it for the loops
// that wait under it and for one that starts later.
func TestLoopsEndEndsTheContext(t *testing.T) {
	var l Loops
	wakeA, _ := l.Start("a", "mesh")
	wakeB, _ := l.Start("b", "mesh")
	if _, bounded := l.Context().Deadline(); bounded || l.Context().Err() != nil {
		t.Fatal("the context of the loops must have no deadline and be alive before End")
	}
	ended := make(chan error, 2)
	for _, wake := range []<-chan struct{}{wakeA, wakeB} {
		ctx := l.Context()
		go func() { ended <- Wait(ctx, time.Hour, wake) }()
	}
	l.End(context.Background())
	for range 2 {
		select {
		case err := <-ended:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Wait after End = %v, want %v", err, context.Canceled)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a loop still waits after End")
		}
	}

	var unused Loops
	unused.End(context.Background())
	if unused.Context().Err() == nil {
		t.Fatal("End before the first loop left the context of later loops alive")
	}
}

// TestCaught_APanicIsThePassesError: a pass that panics fails like any other
// pass, and the caller goes on.
func TestCaught_APanicIsThePassesError(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	if err := Caught(log, "d1", "clustermesh", func() error { panic("no client") }); err == nil || !strings.Contains(err.Error(), "no client") {
		t.Fatalf("err = %v, want the panic's own words", err)
	}
	if out := buf.String(); !strings.Contains(out, "id=d1") || !strings.Contains(out, "loop=clustermesh") || !strings.Contains(out, "no client") {
		t.Fatalf("log = %q, want the deployment, the loop and the panic", out)
	}
	buf.Reset()
	want := errors.New("not yet")
	if err := Caught(log, "d1", "clustermesh", func() error { return want }); err != want || buf.Len() != 0 {
		t.Fatalf("err = %v, log = %q, want the pass's own error and no line", err, buf.String())
	}
}

// TestLogPanic_APanicOutsideAPassNeverLeavesTheLoop: the deferred call itself
// recovers.
func TestLogPanic_APanicOutsideAPassNeverLeavesTheLoop(t *testing.T) {
	var buf bytes.Buffer
	func() {
		defer LogPanic(slog.New(slog.NewTextHandler(&buf, nil)), "d1", "clustermesh")
		panic("outside")
	}()
	if out := buf.String(); !strings.Contains(out, "id=d1") || !strings.Contains(out, "outside") {
		t.Fatalf("log = %q, want the deployment and the panic", out)
	}
}

package writerlease

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/controller"
)

// lasts is how long a hold of testHolder lasts without a renewal.
const lasts = 60*time.Second - Margin

func writerIs(t *testing.T, h *Holder, region string, term uint64, when string) {
	t.Helper()
	if got, want := h.Writer(), (controller.WriterHold{Region: region, Term: term}); got != want {
		t.Errorf("%s: %s says the writer is %+v, want %+v", when, h.Region, got, want)
	}
}

func witness(t *testing.T) (*worker, *clock, *httptest.Server) {
	clk := newClock()
	w := newWorker(clk.Now)
	srv := httptest.NewServer(w)
	t.Cleanup(srv.Close)
	return w, clk, srv
}

// A region whose clock runs behind the witness: the times the witness writes
// all lie in its future. Neither its own hold nor that of another region lasts
// longer for it than on a right clock.
func TestWriter_AClockThatIsBehind(t *testing.T) {
	_, clk, srv := witness(t)
	ctx := context.Background()
	behind := &clock{t: clk.Now().Add(-time.Hour)}
	pass := func(d time.Duration) { clk.Add(d); behind.Add(d) }
	fsn, hel := testHolder(srv, clk, "fsn"), testHolder(srv, behind, "hel")

	if err := fsn.Acquire(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hel.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	writerIs(t, hel, "fsn", 0, "read")
	pass(lasts)
	writerIs(t, hel, "", 0, "fsn wrote nothing for as long as it may act")

	pass(Margin)
	if err := hel.Acquire(ctx); err != nil {
		t.Fatal(err)
	}
	writerIs(t, hel, "hel", 1, "taken")
	pass(lasts)
	writerIs(t, hel, "", 0, "not renewed")
	if hel.Holds() {
		t.Error("the hold lasts longer than Writer says")
	}
}

// A read that fails names nobody: never this region, and the holder last read
// only for as long as that one may still act.
func TestWriter_AFailedReadNeverMakesThisRegionTheWriter(t *testing.T) {
	w, clk, srv := witness(t)
	ctx := context.Background()
	fsn, hel := testHolder(srv, clk, "fsn"), testHolder(srv, clk, "hel")
	refresh := func(h *Holder) {
		t.Helper()
		if _, _, err := h.Refresh(ctx); (err != nil) != w.down {
			t.Fatalf("refresh with the witness down=%t: %v", w.down, err)
		}
	}
	w.down = true
	refresh(hel)
	writerIs(t, hel, "", 0, "nothing was ever read")

	w.down = false
	refresh(hel)
	writerIs(t, hel, "", 0, "nobody ever held it")
	if err := fsn.Acquire(ctx); err != nil {
		t.Fatal(err)
	}
	refresh(hel)
	w.down = true
	clk.Add(20 * time.Second)
	refresh(hel)
	writerIs(t, hel, "fsn", 0, "one read failed")
	clk.Add(30 * time.Second)
	refresh(hel)
	writerIs(t, hel, "", 0, "every read failed for as long as fsn may act")
	writerIs(t, fsn, "", 0, "fsn could not renew")

	// The slot still names fsn, and fsn started anew: it has not taken it.
	w.down = false
	again := testHolder(srv, clk, "fsn")
	refresh(again)
	writerIs(t, again, "", 0, "the slot names this region from before its restart")
}

// The same answer again and again, from a cache or because nobody writes the
// slot, says nothing new. A holder that renews is named without a break.
func TestWriter_AStaleReadRunsOut(t *testing.T) {
	w, clk, srv := witness(t)
	ctx := context.Background()
	fsn, hel := testHolder(srv, clk, "fsn"), testHolder(srv, clk, "hel")
	if err := fsn.Acquire(ctx); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		if _, _, err := hel.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		writerIs(t, hel, "fsn", 0, "fsn renews")
		clk.Add(20 * time.Second)
		writerIs(t, hel, "fsn", 0, "before the next read")
		if err := fsn.Renew(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// From here on the answer is always this one; the expiry in it lies far
	// ahead, as a clock that is wrong would write it.
	l := w.slots[slot]
	l.ExpiresAt, l.Generation = "2027-12-01T00:00:00Z", l.Generation+1
	w.slots[slot] = l
	for i := range 6 {
		if _, _, err := hel.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		want := "fsn"
		if i >= 5 {
			want = ""
		}
		writerIs(t, hel, want, 0, "the same answer after "+(time.Duration(i)*10*time.Second).String())
		clk.Add(10 * time.Second)
	}

	// A slot that ran out before it was ever read here.
	late := testHolder(srv, clk, "hel")
	l.ExpiresAt = clk.Now().Add(-time.Second).Format(time.RFC3339Nano)
	w.slots[slot] = l
	if _, _, err := late.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	writerIs(t, late, "", 0, "the slot had run out")
}

// A hold that ended and began again is another term: what was decided in the
// first one is not committed in the second.
func TestWriter_EachHoldIsATermOfItsOwn(t *testing.T) {
	_, clk, srv := witness(t)
	ctx := context.Background()
	fsn, hel := testHolder(srv, clk, "fsn"), testHolder(srv, clk, "hel")
	do := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	do("acquire", fsn.Acquire(ctx))
	for range 5 {
		clk.Add(20 * time.Second)
		do("renew", fsn.Renew(ctx))
		writerIs(t, fsn, "fsn", 1, "renewed in time")
	}
	do("release", fsn.Release(ctx))
	writerIs(t, fsn, "", 0, "given up")
	_, _, err := hel.Refresh(ctx)
	do("refresh", err)
	writerIs(t, hel, "", 0, "nobody holds it")
	do("acquire", hel.Acquire(ctx))
	do("release", hel.Release(ctx))
	_, _, err = fsn.Refresh(ctx)
	do("refresh", err)
	do("acquire", fsn.Acquire(ctx))
	writerIs(t, fsn, "fsn", 2, "lost and taken back")

	// The witness still takes a renewal in the last seconds before the expiry,
	// when this region has stopped acting: that is a new term too.
	clk.Add(55 * time.Second)
	writerIs(t, fsn, "", 0, "stopped")
	do("renew", fsn.Renew(ctx))
	writerIs(t, fsn, "fsn", 3, "renewed after it had stopped")
}

// Both regions take a free slot in the same moment: exactly one is the writer,
// and the other one names it.
func TestWriter_TwoRegionsAtOnce(t *testing.T) {
	_, clk, srv := witness(t)
	hs := []*Holder{testHolder(srv, clk, "fsn"), testHolder(srv, clk, "hel")}
	var wg sync.WaitGroup
	for _, h := range hs {
		wg.Add(1)
		go func() { defer wg.Done(); _ = h.Acquire(context.Background()) }()
	}
	wg.Wait()
	winner, loser := hs[0], hs[1]
	if loser.Holds() {
		winner, loser = loser, winner
	}
	writerIs(t, winner, winner.Region, 1, "won")
	writerIs(t, loser, winner.Region, 0, "refused")
}

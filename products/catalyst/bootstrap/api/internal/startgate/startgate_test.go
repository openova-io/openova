package startgate

import (
	"slices"
	"sync"
	"testing"
)

// The zero Gate is open: Do calls at once, Go starts at once.
func TestZeroGateIsOpen(t *testing.T) {
	var g Gate
	called := false
	g.Do(func() { called = true })
	if !called {
		t.Fatal("Do on the zero Gate did not call fn at once")
	}
	done := make(chan struct{})
	g.Go(func() { close(done) })
	<-done
}

// A held Gate calls nothing until Open, then calls the queued work in order, and later work
// goes through at once.
func TestHeldGateQueuesUntilOpen(t *testing.T) {
	var g Gate
	g.Hold()
	var mu sync.Mutex
	var got []string
	add := func(s string) {
		mu.Lock()
		got = append(got, s)
		mu.Unlock()
	}
	g.Do(func() { add("first") })
	started := make(chan struct{})
	g.Go(func() { close(started) })
	g.Do(func() { add("second") })
	select {
	case <-started:
		t.Fatal("Go started work while the gate was held")
	default:
	}
	mu.Lock()
	if len(got) != 0 {
		t.Fatalf("Do called work while the gate was held: %v", got)
	}
	mu.Unlock()

	g.Open()
	<-started
	if want := []string{"first", "second"}; !slices.Equal(got, want) {
		t.Fatalf("Open called %v, want %v", got, want)
	}
	g.Do(func() { add("after") })
	if got[len(got)-1] != "after" {
		t.Fatalf("Do after Open did not call fn at once: %v", got)
	}
}

// Wait joins GoJoined work, also work that was queued while the gate was held.
func TestWaitJoinsQueuedWork(t *testing.T) {
	var g Gate
	g.Hold()
	release := make(chan struct{})
	finished := false
	g.GoJoined(func() {
		<-release
		finished = true
	})
	waited := make(chan struct{})
	go func() {
		g.Wait()
		close(waited)
	}()
	g.Open()
	select {
	case <-waited:
		t.Fatal("Wait returned before the joined work returned")
	default:
	}
	close(release)
	<-waited
	if !finished {
		t.Fatal("Wait returned before the joined work finished")
	}
}

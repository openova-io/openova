package compliance

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// manualStream is a stream whose windows end only when the test fires them; a
// timer stopped is nil.
func manualStream(buffer int) (*Stream, *[]func()) {
	s := NewStream(buffer)
	var fire []func()
	s.after = func(_ time.Duration, f func()) func() bool {
		i := len(fire)
		fire = append(fire, f)
		return func() bool { fire[i] = nil; return true }
	}
	return s, &fire
}

// drain returns the frames the channel holds, as "<seq> <event> <data>".
func drain(ch <-chan Frame) []string {
	var out []string
	for {
		select {
		case f := <-ch:
			out = append(out, strings.Join([]string{strconv.FormatUint(f.Seq, 10), f.Event, string(f.Data)}, " "))
		default:
			return out
		}
	}
}

func TestChangeFramesGatherTheScopesOfOneWindow(t *testing.T) {
	s, fire := manualStream(8)
	ch, unsub := s.Subscribe("c")
	defer unsub()
	other, unsubOther := s.Subscribe("d")
	defer unsubOther()
	sov := ScopeRef{ScopeSovereign, ""}
	web := ScopesOf(Subject{Key: wl("acme", "web"), Organization: "acme", Environment: "acme-prod", Application: "web"})
	s.Changed("c", KindFinding, web)
	s.Changed("c", KindFinding, []ScopeRef{sov, {ScopeOrganization, "acme"}})
	s.Changed("c", KindModel, []ScopeRef{sov})
	s.Changed("c", KindPolicy, nil) // nothing changed: no window, no kind
	if len(*fire) != 1 || len(drain(ch)) != 0 {
		t.Fatalf("%d windows open and a frame before the window ended; want one window and no frame", len(*fire))
	}
	(*fire)[0]()
	want := []string{`1 change {"seq":1,"cluster":"c","scopes":[{"scope":"workload","id":"c/acme/Deployment/web"},{"scope":"namespace","id":"c/acme"},` +
		`{"scope":"application","id":"acme/web"},{"scope":"environment","id":"acme-prod"},{"scope":"organization","id":"acme"},{"scope":"sovereign","id":""}],"kinds":["finding","model"]}`}
	if got := drain(ch); !reflect.DeepEqual(got, want) {
		t.Errorf("frames %q, want %q", got, want)
	}
	if got := drain(other); len(got) != 0 {
		t.Errorf("a subscriber of another cluster got %q", got)
	}
	s.Changed("c", KindFinding, []ScopeRef{sov})
	if len(*fire) != 2 {
		t.Errorf("a change after the window ended opened %d windows in all, want 2", len(*fire))
	}
}

func TestAFullBufferGetsOneResync(t *testing.T) {
	s, fire := manualStream(2)
	ch, unsub := s.Subscribe("")
	defer unsub()
	frame := func(cluster string) { // one change frame of the cluster
		s.Changed(cluster, KindFinding, []ScopeRef{{ScopeSovereign, ""}})
		(*fire)[len(*fire)-1]()
	}
	for _, c := range []string{"a", "b", "c"} {
		frame(c)
	}
	if got, want := drain(ch), []string{`4 resync {"seq":4}`}; !reflect.DeepEqual(got, want) {
		t.Errorf("after 3 frames into a buffer of 2: %q, want %q (the frames it held go, a resync comes)", got, want)
	}
	frame("d")
	if got, want := drain(ch), []string{`5 change {"seq":5,"cluster":"d","scopes":[{"scope":"sovereign","id":""}],"kinds":["finding"]}`}; !reflect.DeepEqual(got, want) {
		t.Errorf("the next frame: %q, want %q", got, want)
	}
}

// TestStreamRouteWritesIDsAndOnlyChangeFrames — the stream starts with its
// connected comment and sends no snapshot frame: the first frame it writes is
// the change frame of id 1, of its own cluster (CMP-053).
func TestStreamRouteWritesIDsAndOnlyChangeFrames(t *testing.T) {
	s, fire := manualStream(8)
	r := chi.NewRouter()
	Register(r, Deps{Target: func(*http.Request) (Target, bool) {
		return Target{Cluster: "c", Model: NewReadModel(nil, factsResolver{}), Stream: s, Heartbeat: time.Hour}, true
	}})
	srv := httptest.NewServer(r)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second) // a frame that never comes fails the read, not the run
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/sovereigns/s1/compliance/stream", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("HTTP %d %q, want 200 text/event-stream", res.StatusCode, res.Header.Get("Content-Type"))
	}
	lines := bufio.NewReader(res.Body)
	read := func(n int) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			line, err := lines.ReadString('\n')
			if err != nil {
				t.Fatalf("read: %v after %q", err, b.String())
			}
			b.WriteString(line)
		}
		return b.String()
	}
	if got := read(2); got != ": connected cluster=c\n\n" {
		t.Fatalf("the stream starts with %q", got)
	}
	s.Changed("c", KindFinding, []ScopeRef{{ScopeNamespace, "c/ns1"}, {ScopeSovereign, ""}})
	(*fire)[0]()
	want := "id: 1\nevent: change\ndata: {\"seq\":1,\"cluster\":\"c\",\"scopes\":[{\"scope\":\"namespace\",\"id\":\"c/ns1\"},{\"scope\":\"sovereign\",\"id\":\"\"}],\"kinds\":[\"finding\"]}\n\n"
	if got := read(4); got != want {
		t.Errorf("frames %q, want %q", got, want)
	}
}

// TestStreamRouteSendsTheFramesOfEveryRegion — the stream of a Sovereign of
// two regions sends the change frames of both, whose figures routes R1 to R4
// sum, and none of a cluster of another Sovereign (CMP-150).
func TestStreamRouteSendsTheFramesOfEveryRegion(t *testing.T) {
	s, fire := manualStream(8)
	r := chi.NewRouter()
	Register(r, Deps{Target: func(*http.Request) (Target, bool) {
		return Target{Cluster: "c1", Model: NewReadModel(nil, factsResolver{}), Stream: s, Heartbeat: time.Hour, Clusters: func() []string { return []string{"c1", "c2"} }}, true
	}})
	srv := httptest.NewServer(r)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second) // a frame that never comes fails the read, not the run
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/sovereigns/s1/compliance/stream", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	lines := bufio.NewReader(res.Body)
	if line, err := lines.ReadString('\n'); err != nil || line != ": connected cluster=c1\n" {
		t.Fatalf("the stream starts with %q %v", line, err)
	}
	_, _ = lines.ReadString('\n')
	for _, c := range []string{"other", "c2"} {
		s.Changed(c, KindFinding, []ScopeRef{{ScopeSovereign, ""}})
	}
	for _, f := range *fire {
		f()
	}
	var got strings.Builder
	for i := 0; i < 4; i++ {
		line, err := lines.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		got.WriteString(line)
	}
	if want := "id: 2\nevent: change\ndata: {\"seq\":2,\"cluster\":\"c2\",\"scopes\":[{\"scope\":\"sovereign\",\"id\":\"\"}],\"kinds\":[\"finding\"]}\n\n"; got.String() != want {
		t.Errorf("frames %q, want only c2's %q", got.String(), want)
	}
}

// TestWakeKeepsTheEarliestInstant — of the instants R18 sets (each the earliest
// of a region), the last stands: its timer alone fires and sends a change frame
// of kind producer; the same one pending sets no second timer; a moved or a
// dropped one stops its timer.
func TestWakeKeepsTheEarliestInstant(t *testing.T) {
	s, fire := manualStream(8)
	ch, unsub := s.Subscribe("c")
	defer unsub()
	fired := func() (n int) { // fires every timer set and neither stopped nor fired
		for i, f := range *fire {
			if f != nil {
				(*fire)[i], n = nil, n+1
				f()
			}
		}
		return n
	}
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s.Wake("c", now.Add(2*time.Hour), now)
	s.Wake("c", now.Add(2*time.Hour), now) // pending already: no timer
	s.Wake("c", now.Add(time.Hour), now)   // earlier: moved
	s.Wake("c", now.Add(3*time.Hour), now) // later, a producer reported again: moved
	if len(*fire) != 3 {
		t.Fatalf("%d timers set, want 3", len(*fire))
	}
	if n := fired(); n != 1 { // the instant that stands ends: the change is noted, its window opens
		t.Fatalf("%d timers fired after two moves, want the one of the instant that stands", n)
	}
	if n := fired(); n != 1 || len(*fire) != 4 { // the window ends: one change frame is sent
		t.Fatalf("%d timers fired of %d, want the window of the one change", n, len(*fire))
	}
	s.Wake("c", now.Add(4*time.Hour), now)
	s.Wake("c", time.Time{}, now) // no producer reports: dropped
	if n := fired(); n != 0 {
		t.Fatalf("%d timers fired: a dropped instant's timer was not stopped", n)
	}
	if got, want := drain(ch), []string{`1 change {"seq":1,"cluster":"c","scopes":[{"scope":"sovereign","id":""}],"kinds":["producer"]}`}; !reflect.DeepEqual(got, want) {
		t.Errorf("frames %q, want %q", got, want)
	}
}

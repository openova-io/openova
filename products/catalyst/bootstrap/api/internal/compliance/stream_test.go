package compliance

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// manualStream is a stream whose windows end only when the test fires them.
func manualStream(buffer int) (*Stream, *[]func()) {
	s := NewStream(buffer)
	var fire []func()
	s.after = func(_ time.Duration, f func()) { fire = append(fire, f) }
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
	s, _ := manualStream(2)
	ch, unsub := s.Subscribe("")
	defer unsub()
	for i := 0; i < 3; i++ {
		if err := s.Publish("c", "score", ScopeSovereign, map[string]int{"n": i}); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := drain(ch), []string{`4 resync {"seq":4}`}; !reflect.DeepEqual(got, want) {
		t.Errorf("after 3 frames into a buffer of 2: %q, want %q (the frames it held go, a resync comes)", got, want)
	}
	_ = s.Publish("c", "score", ScopeSovereign, map[string]int{"n": 3})
	if got, want := drain(ch), []string{`5 score {"n":3}`}; !reflect.DeepEqual(got, want) {
		t.Errorf("the next frame: %q, want %q", got, want)
	}
}

func TestStreamRouteWritesIDsAndFilters(t *testing.T) {
	s, fire := manualStream(8)
	r := chi.NewRouter()
	Register(r, Deps{Target: func(*http.Request) (Target, bool) {
		return Target{Cluster: "c", Model: NewReadModel(nil, factsResolver{}), Stream: s, Heartbeat: time.Hour,
			Snapshot: func() any { return map[string]string{"type": "snapshot"} }}, true
	}})
	srv := httptest.NewServer(r)
	defer srv.Close()
	res, err := http.Get(srv.URL + "/api/v1/sovereigns/s1/compliance/stream?scope=application")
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
	if got := read(6); got != ": connected cluster=c\n\nid: 1\nevent: snapshot\ndata: {\"type\":\"snapshot\"}\n\n" {
		t.Fatalf("the stream starts with %q", got)
	}
	_ = s.Publish("c", "score", "resource", map[string]string{"scope": "resource"}) // not of the scope asked for
	_ = s.Publish("d", "score", "application", map[string]string{"cluster": "d"})   // another cluster
	_ = s.Publish("c", "score", "application", map[string]string{"scope": "application"})
	s.Changed("c", KindFinding, []ScopeRef{{ScopeSovereign, ""}})
	(*fire)[0]()
	want := "id: 4\nevent: score\ndata: {\"scope\":\"application\"}\n\n" +
		"id: 5\nevent: change\ndata: {\"seq\":5,\"cluster\":\"c\",\"scopes\":[{\"scope\":\"sovereign\",\"id\":\"\"}],\"kinds\":[\"finding\"]}\n\n"
	if got := read(8); got != want {
		t.Errorf("frames %q, want %q", got, want)
	}
}

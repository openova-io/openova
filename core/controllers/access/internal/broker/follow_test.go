package broker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/recording/recordingtest"
)

// observed is the route of the observation of typescript-0 of jane's session s-1.
const observed = "/api/v1/recordings/" + recUID + "/streams/typescript-0?follow=true"

// liveSession is jane's session s-1, Active, its recording streaming.
func liveSession() *accessv1.AccessSession {
	s := sessionIn(accessv1.RecordingStreaming)
	s.Status.Phase = accessv1.PhaseActive
	return s
}

// liveRig is the rig with jane's session s-1 recording: typescript-0 holds
// "hello ", the broker reads the bucket through the rig's log, and in, the
// ingest of the same process, stores the chunks the session's pod puts.
func liveRig(t *testing.T) (*rig, *watched, *Internal) {
	t.Helper()
	g := newRig(t)
	g.put(liveSession())
	st := &recordingtest.Store{}
	_, meta := link(recording.Seed(recUID, "typescript-0"), "hello ")
	if err := st.Put(context.Background(), recording.ChunkKey(recPrefix, "typescript-0", 1), []byte("hello "), meta, time.Now().AddDate(1, 0, 0)); err != nil {
		t.Fatal(err)
	}
	ing := &Ingest{Store: st, Wake: make(chan event.GenericEvent, 8), Every: time.Second}
	w := &watched{Store: st, g: g}
	g.b.Store, g.b.Live = w, ing
	return g, w, &Internal{Reader: g.c, Signals: NewSignals(), Ingest: ing}
}

// ingest is the answer to the pod's put of a chunk of the stream.
func ingest(h *Internal, stream, seq, body string) int {
	req := httptest.NewRequest(http.MethodPut, "/internal/v1/sessions/"+recUID+"/streams/"+stream+"/chunks/"+seq, strings.NewReader(body))
	req.RemoteAddr = "10.0.0.7:40000"
	req.Header.Set(HeaderDigest, digestOf(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// follower reads an observation as it comes: each read of the body on got,
// which is closed at the body's end, err then its error.
type follower struct {
	resp *http.Response
	got  chan string
	err  error
}

func (g *rig) follow(t *testing.T, path, who, groups string) *follower {
	t.Helper()
	f := &follower{resp: g.request(t, path, who, groups, ""), got: make(chan string, 16)}
	t.Cleanup(func() { _ = f.resp.Body.Close() })
	go func() {
		defer close(f.got)
		b := make([]byte, 4096)
		for {
			n, err := f.resp.Body.Read(b)
			if n > 0 {
				f.got <- string(b[:n])
			}
			if err != nil {
				f.err = err
				return
			}
		}
	}()
	return f
}

// read is the bytes read within d, until want is read; the body's end before
// that, or the time running out, fails the test.
func (f *follower) read(t *testing.T, want string, d time.Duration) {
	t.Helper()
	timeout, got := time.After(d), ""
	for got != want {
		select {
		case b, open := <-f.got:
			if !open {
				t.Fatalf("the stream ended (%v) after %q, want %q", f.err, got, want)
			}
			got += b
		case <-timeout:
			t.Fatalf("after %s the follower read %q, want %q", d, got, want)
		}
	}
}

// ends fails the test unless the body ends complete within d, no byte more.
func (f *follower) ends(t *testing.T, d time.Duration) {
	t.Helper()
	if err := f.end(t, d); !errors.Is(err, io.EOF) {
		t.Fatalf("the stream ended with %v, want its end", err)
	}
}

// cut fails the test unless the body ends unfinished within d, no byte more.
func (f *follower) cut(t *testing.T, d time.Duration) {
	t.Helper()
	if err := f.end(t, d); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("the stream ended with %v, want it cut", err)
	}
}

// end is the error the body ends with within d, no byte more.
func (f *follower) end(t *testing.T, d time.Duration) error {
	t.Helper()
	select {
	case b, open := <-f.got:
		if open {
			t.Fatalf("a byte more %q, want the end of the stream", b)
		}
	case <-time.After(d):
		t.Fatalf("the stream did not end within %s", d)
	}
	return f.err
}

// TestFollow_ChunkWithinASecond: a reviewer who follows a session still
// recording gets the chunks stored so far, then each chunk within a second of
// its ingest; while nothing of the stream is stored the bucket is not read; the
// observation is an event that says live true; the stream ends complete once
// the recording takes no more chunks.
func TestFollow_ChunkWithinASecond(t *testing.T) {
	g, _, h := liveRig(t)
	f := g.follow(t, observed, omar, admins)
	hd := f.resp.Header
	if got, want := []any{f.resp.StatusCode, f.resp.ContentLength, hd.Get("Content-Type"), hd.Get("Cache-Control"), hd.Get("X-Content-Type-Options")},
		[]any{200, int64(-1), "application/octet-stream", "no-store", "nosniff"}; !slices.Equal(got, want) {
		t.Fatalf("the answer %v, want %v", got, want)
	}
	f.read(t, "hello ", time.Second)
	sent := g.ev.data(replayed)
	if len(sent) != 1 {
		t.Fatalf("%d replay events, want 1", len(sent))
	}
	delete(sent[0], "@id")
	want := map[string]any{"sessionUID": recUID, "namespace": "acme", "session": "s-1", "prefix": recPrefix, "stream": "typescript-0",
		"by": omar, "clientAddress": "203.0.113.24", "live": true}
	if b1, _ := json.Marshal(sent[0]); string(b1) != string(must(json.Marshal(want))) {
		t.Fatalf("the replay event %s, want %v", b1, want)
	}
	// Another stream stored, and time passing, read nothing of the bucket.
	if code := ingest(h, "screen-0", "1", screen); code != http.StatusNoContent {
		t.Fatalf("the put of screen-0: %d", code)
	}
	time.Sleep(1500 * time.Millisecond) // longer than the second within which a chunk comes: a reader polling the bucket shows
	g.set(func() {
		if want := []string{"list typescript-0/", "send " + replayed, "get typescript-0/00000001.chunk"}; !slices.Equal(g.log, want) {
			t.Errorf("the calls %q, want %q: a read while nothing of the stream is stored", g.log, want)
		}
		g.log = nil
	})
	for i, chunk := range []string{"world", "!"} {
		start := time.Now()
		if code := ingest(h, "typescript-0", []string{"2", "3"}[i], chunk); code != http.StatusNoContent {
			t.Fatalf("the put of %q: %d", chunk, code)
		}
		f.read(t, chunk, time.Second)
		if d := time.Since(start); d >= time.Second {
			t.Fatalf("the chunk %q came %s after its ingest", chunk, d)
		}
	}
	h.Ingest.Close(recUID)
	f.ends(t, time.Second)
	if n := len(g.ev.data(replayed)); n != 1 {
		t.Fatalf("%d replay events, want 1", n)
	}
	waitUnwatched(t, h.Ingest)
}

// waitUnwatched fails the test unless every watch of the ingest is gone
// within a second, as each handler returns.
func waitUnwatched(t *testing.T, x *Ingest) {
	t.Helper()
	for deadline := time.Now().Add(time.Second); ; time.Sleep(10 * time.Millisecond) {
		x.mu.Lock()
		n := len(x.watches)
		x.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d sessions still watched", n)
		}
	}
}

// TestFollow_EveryCaller: only a reviewer who is not the subject observes, only
// a session whose recording is streaming, each observation recorded before
// the first byte; a refusal reads no chunk and sends no event, and a watcher
// sends nothing to the session.
func TestFollow_EveryCaller(t *testing.T) {
	sealedAt := metav1.NewTime(time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC))
	for _, c := range []struct {
		name, path, who, groups, method string
		set                             func(g *rig, w *watched)
		status                          int
		code                            string
	}{
		{name: "a reviewer", status: 200},
		{name: "the subject, a reviewer", who: jane, status: 403, code: "own-session"},
		{name: "not a reviewer", groups: viewers, status: 403, code: "not-reviewer"},
		{name: "no reviewer group of the target", status: 403, code: "not-reviewer",
			set: func(g *rig, _ *watched) {
				s := liveSession()
				s.Spec.ReviewerGroups = []string{viewers + "-x"}
				g.put(s)
			}},
		{name: "the recording sealed", status: 409, code: "not-live",
			set: func(g *rig, _ *watched) { g.put(sessionIn(accessv1.RecordingSealed)) }},
		{name: "the recording failed", status: 409, code: "not-live",
			set: func(g *rig, _ *watched) { g.put(sessionIn(accessv1.RecordingFailed)) }},
		{name: "the seal written, the state not yet", status: 409, code: "not-live",
			set: func(g *rig, _ *watched) { s := liveSession(); s.Status.Recording.SealedAt = &sealedAt; g.put(s) }},
		{name: "another place of the recording", path: strings.Replace(observed, "?", "?prefix="+otherPrefix+"&", 1), status: 409, code: "not-live"},
		{name: "a session no longer kept", status: 404, code: "not-found",
			set: func(g *rig, _ *watched) { _ = g.c.Delete(context.Background(), liveSession()) }},
		{name: "no such stream", path: strings.Replace(observed, "typescript-0", "audio-0", 1), status: 404, code: "no-stream"},
		{name: "no ingest in this process", status: 503, code: "unavailable", set: func(g *rig, _ *watched) { g.b.Live = nil }},
		{name: "no bucket bound", status: 503, code: "unavailable", set: func(g *rig, _ *watched) { g.b.Store = nil }},
		{name: "the bucket not answering", status: 503, code: "unavailable", set: func(_ *rig, w *watched) { w.Fail = errors.New("connection refused") }},
		{name: "the event not acknowledged", status: 503, code: "audit-unavailable",
			set: func(g *rig, _ *watched) { g.ev.fail[replayed] = errors.New("no stream") }},
		{name: "input from the watcher", method: http.MethodPost, status: 405},
	} {
		t.Run(c.name, func(t *testing.T) {
			g, w, h := liveRig(t)
			if c.set != nil {
				c.set(g, w)
			}
			path, who, groups, method := c.path, c.who, c.groups, c.method
			if path == "" {
				path = observed
			}
			if who == "" {
				who = omar
			}
			if groups == "" {
				groups = admins
			}
			if method == "" {
				method = http.MethodGet
			}
			g.set(func() { g.log = nil })
			if c.status == 200 {
				f := g.follow(t, path, who, groups)
				f.read(t, "hello ", time.Second)
				h.Ingest.Forget(recUID)
				f.ends(t, time.Second)
				return
			}
			from := "" // the page of the broker's own site sends a POST with its Origin
			if method != http.MethodGet {
				from = origin
			}
			resp := g.requestAs(t, method, path, who, groups, from)
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			var e struct{ Error, Message string }
			switch {
			case c.code == "": // the mux answers a method the route does not serve, before any handler
				if resp.StatusCode != c.status || !strings.Contains(resp.Header.Get("Allow"), http.MethodGet) {
					t.Fatalf("%d %s Allow %q, want %d", resp.StatusCode, b, resp.Header.Get("Allow"), c.status)
				}
			case resp.StatusCode != c.status || json.Unmarshal(b, &e) != nil || e.Error != c.code || e.Message == "":
				t.Fatalf("%d %s, want %d %s", resp.StatusCode, b, c.status, c.code)
			}
			if n := len(g.ev.data(replayed)); n != 0 || strings.Contains(string(b), "hello") {
				t.Fatalf("a refusal sent %d events or bytes of the recording: %q", n, b)
			}
			g.set(func() {
				if slices.ContainsFunc(g.log, func(call string) bool { return strings.HasPrefix(call, "get ") }) {
					t.Errorf("a refused observation read a chunk: %q", g.log)
				}
			})
			waitUnwatched(t, h.Ingest)
		})
	}
}

// TestFollow_Ends: an observation begun after the recording took its last
// chunk sends what is stored and ends; one whose session is forgotten ends;
// one the reader leaves stops watching; a chunk that does not give its chain,
// or the bucket failing after a wake, cuts the stream unfinished.
func TestFollow_Ends(t *testing.T) {
	t.Run("a chunk that does not give its chain", func(t *testing.T) {
		g, w, h := liveRig(t)
		f := g.follow(t, observed, omar, admins)
		f.read(t, "hello ", time.Second)
		_, bad := link(recording.Seed(recUID, "typescript-0"), "world") // linked to the seed, not to chunk 1
		if err := w.Put(context.Background(), recording.ChunkKey(recPrefix, "typescript-0", 2), []byte("world"), bad, time.Now().AddDate(1, 0, 0)); err != nil {
			t.Fatal(err)
		}
		h.Ingest.notify(recUID, "typescript-0")
		f.cut(t, time.Second)
		waitUnwatched(t, h.Ingest)
	})
	t.Run("the bucket failing after a wake", func(t *testing.T) {
		g, w, h := liveRig(t)
		lists := 0
		w.on = func(call string) { // the handler's own goroutine: the second list, after the wake, fails
			if strings.HasPrefix(call, "list ") {
				if lists++; lists == 2 {
					w.Fail = errors.New("connection reset")
				}
			}
		}
		f := g.follow(t, observed, omar, admins)
		f.read(t, "hello ", time.Second)
		h.Ingest.notify(recUID, "typescript-0")
		f.cut(t, time.Second)
		waitUnwatched(t, h.Ingest)
	})
	t.Run("closed before the observation", func(t *testing.T) {
		g, _, h := liveRig(t)
		if code := ingest(h, "typescript-0", "2", "world"); code != http.StatusNoContent {
			t.Fatalf("the put: %d", code)
		}
		h.Ingest.Close(recUID)
		f := g.follow(t, observed, omar, admins)
		f.read(t, "hello world", time.Second)
		f.ends(t, time.Second)
	})
	t.Run("forgotten while observed", func(t *testing.T) {
		g, _, h := liveRig(t)
		f := g.follow(t, observed, omar, admins)
		f.read(t, "hello ", time.Second)
		h.Ingest.Forget(recUID)
		f.ends(t, time.Second)
		waitUnwatched(t, h.Ingest)
	})
	t.Run("the reader leaves", func(t *testing.T) {
		g, _, h := liveRig(t)
		f := g.follow(t, observed, omar, admins)
		f.read(t, "hello ", time.Second)
		_ = f.resp.Body.Close()
		waitUnwatched(t, h.Ingest)
	})
}

// TestFollow_InABrowser: the player page with ?follow=true draws the screen of
// a session still recording as each chunk is stored, says "live" then "ended";
// a key pressed and a click in it send nothing to the broker; it says a stream
// cut after its first read in its own sentence; and it refuses the subject and
// a session not recording with the broker's sentence.
func TestFollow_InABrowser(t *testing.T) {
	g, w, h := liveRig(t)
	g.b.Now = time.Now
	g.clk.now = time.Now() // the stand-in gate's tokens live a minute from now
	var who atomic.Value
	who.Store(omar)
	var reads, others atomic.Int32 // the reads of the broker's API, and every request that is not a GET
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			reads.Add(1)
		}
		if r.Method != http.MethodGet {
			others.Add(1)
		}
		r.Header.Set("Authorization", "Bearer "+g.mint(who.Load().(string), admins, ""))
		g.b.ServeHTTP(w, r)
	}))
	t.Cleanup(gate.Close)
	g.b.Origin = gate.URL
	p := browser(t, gate.URL+"/replay/"+recUID+"?follow=true")
	p.state(t, "live")
	width := func(want string) {
		t.Helper()
		got := ""
		for deadline := time.Now().Add(5 * time.Second); got != want && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			got = p.eval(t, `(function () { var d = document.getElementById('display').firstChild; return d ? d.style.width : 'none'; })()`)
		}
		if got != want {
			t.Fatalf("the screen is %q wide, want %q", got, want)
		}
	}
	for i, chunk := range []string{"4.size,1.0,3.640,3.480;4.sync,4.1000;", "4.size,1.0,3.800,3.600;4.sync,4.2000;"} {
		if code := ingest(h, "screen-1", strconv.Itoa(i+1), chunk); code != http.StatusNoContent {
			t.Fatalf("the put of chunk %d: %d", i+1, code)
		}
		width([]string{"640px", "800px"}[i])
	}
	if got, want := p.eval(t, `(function () { var $ = function (id) { return document.getElementById(id); };
		return [$('play').hidden, $('seek').hidden, $('stream').hidden, $('display').childElementCount]; })()`), "true,true,true,1"; got != want {
		t.Fatalf("live: play, the range and the choice hidden, the screens: %q, want %q", got, want)
	}

	// The watcher types and clicks: nothing reaches the broker.
	for _, ev := range []map[string]any{{"type": "keyDown", "key": "a", "text": "a"}, {"type": "keyUp", "key": "a"}} {
		p.call(t, "Input.dispatchKeyEvent", ev)
	}
	for _, kind := range []string{"mousePressed", "mouseReleased"} {
		p.call(t, "Input.dispatchMouseEvent", map[string]any{"type": kind, "x": 100, "y": 100, "button": "left", "clickCount": 1})
	}
	time.Sleep(500 * time.Millisecond)
	if n, o := reads.Load(), others.Load(); n != 1 || o != 0 {
		t.Fatalf("the watcher's page made %d reads of the API and %d requests not GET, want the one observation and none", n, o)
	}
	h.Ingest.Close(recUID)
	p.state(t, "ended")
	var sent []map[string]any
	g.set(func() { sent = g.ev.data(replayed) })
	// No ?stream: the screen of the session's first connection, which the agent numbers 1.
	if len(sent) != 1 || sent[0]["by"] != omar || sent[0]["stream"] != "screen-1" || sent[0]["live"] != true {
		t.Fatalf("the replay events %v, want the one observation of screen-1 by %s, live", sent, omar)
	}

	// A third chunk that does not give its chain: the screens before it are read, then the stream is cut.
	_, bad := link(recording.Seed(recUID, "screen-1"), "4.sync,4.3000;")
	if err := w.Put(context.Background(), recording.ChunkKey(recPrefix, "screen-1", 3), []byte("4.sync,4.3000;"), bad, time.Now().AddDate(1, 0, 0)); err != nil {
		t.Fatal(err)
	}
	p.call(t, "Page.navigate", map[string]any{"url": gate.URL + "/replay/" + recUID + "?follow=true"})
	p.state(t, "refused: the observation was cut before the recording ended")

	who.Store(jane)
	p.call(t, "Page.navigate", map[string]any{"url": gate.URL + "/replay/" + recUID + "?follow=true"})
	p.state(t, "refused: the recording is of your own session; no person replays their own")
	who.Store(omar)
	g.put(sessionIn(accessv1.RecordingSealed))
	p.call(t, "Page.navigate", map[string]any{"url": gate.URL + "/replay/" + recUID + "?follow=true"})
	p.state(t, "refused: the session is not recording now; a recording is replayed once it is sealed")
	if got := p.eval(t, `document.getElementById('display').childElementCount`); got != "0" {
		t.Fatalf("refused: %s screens, want none", got)
	}
}

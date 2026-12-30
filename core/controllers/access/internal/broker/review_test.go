package broker

import (
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/review"
)

// reviewRules is a rule file of one rule, which reads typed lines and the
// terminal both.
const reviewRules = `schema: openova.io/access-review-rules/v1
rules:
- id: history-wiped
  title: Shell history cleared
  severity: medium
  kinds: [pod]
  match: {stream: keys, pattern: 'history\s+-c\b', anchor: command}
`

func reviewMatcher(t *testing.T, now func() time.Time) *review.Matcher {
	t.Helper()
	rules, err := review.Parse([]byte(reviewRules))
	if err != nil {
		t.Fatal(err)
	}
	return review.New(rules, now)
}

// reviewed is the chunk rig's session as the tunnel read it: active one
// minute after it was created, its keys recorded or not.
func reviewed(keys bool) *accessv1.AccessSession {
	started := metav1.NewTime(created.Add(time.Minute))
	return &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Name: "s-1", Namespace: "acme", UID: uid},
		Spec: accessv1.AccessSessionSpec{Controls: accessv1.SessionControls{Keystrokes: keys}}, Status: accessv1.AccessSessionStatus{StartedAt: &started}}
}

// woken takes the wake-ups queued and returns how many there were; each
// names the session.
func (g *chunkRig) woken(t *testing.T) int {
	t.Helper()
	n := len(g.wake)
	for range n {
		if ev := <-g.wake; ev.Object.GetUID() != uid || ev.Object.GetName() != "s-1" || ev.Object.GetNamespace() != "acme" {
			t.Fatalf("a wake-up of %s/%s %s", ev.Object.GetNamespace(), ev.Object.GetName(), ev.Object.GetUID())
		}
	}
	return n
}

// TestReview_Terminal: what a reviewed session's terminal prints is read once
// each chunk is stored, never twice for a chunk sent again, never from the
// timing or the screen stream; a new finding wakes the reconciler at once.
func TestReview_Terminal(t *testing.T) {
	streaming := &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix}
	g := newChunkRig(t, streaming)
	at := nowRec
	g.h.Ingest.Review = reviewMatcher(t, func() time.Time { return at })
	g.h.Ingest.BeginReview(reviewed(false), accessv1.KindPod)
	put := func(stream, seq, body string) {
		t.Helper()
		if rec := g.put(http.MethodPut, chunkPath(stream, seq), "10.0.0.7", digestOf(body), body); rec.Code != http.StatusNoContent {
			t.Fatalf("%s %s: %d %s", stream, seq, rec.Code, rec.Body.String())
		}
	}
	put("typescript-0", "2", "$ ls\r\n")
	if n := g.woken(t); n != 1 {
		t.Fatalf("the first progress: %d wake-ups", n)
	}
	put("typescript-0", "3", "$ history -c\r\n") // progress within Every: no wake-up but the finding's
	want := []accessv1.ReviewFinding{{ID: "history-wiped-540", RuleID: "history-wiped", Severity: "medium", OffsetSeconds: 540,
		Evidence: review.EvidenceTerminal, Source: review.SourceRule, Excerpt: "$ history -c", Action: review.ActionNone}}
	if got, n := g.h.Ingest.Review.Findings(uid), g.woken(t); !reflect.DeepEqual(got, want) || n != 1 {
		t.Fatalf("the finding: %d wake-ups, %+v", n, got)
	}
	at = at.Add(30 * time.Second) // a line read again later would be a second finding
	put("typescript-0", "3", "$ history -c\r\n")
	put("typescript-timing-0", "1", "$ history -c\r\n")
	put("screen-0", "1", "$ history -c\r\n")
	if got, n := g.h.Ingest.Review.Findings(uid), g.woken(t); !reflect.DeepEqual(got, want) || n != 0 {
		t.Fatalf("a chunk sent again, the timing and the screen: %d wake-ups, %+v", n, got)
	}
	g.h.Ingest.Forget(uid)
	if got := g.h.Ingest.Review.Findings(uid); got != nil {
		t.Fatalf("a session forgotten keeps %+v", got)
	}
}

// TestReview_NotBegun: a session whose review did not begin is not read.
func TestReview_NotBegun(t *testing.T) {
	g := newChunkRig(t, &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix})
	g.h.Ingest.Review = reviewMatcher(t, func() time.Time { return nowRec })
	body := "$ history -c\r\n"
	if rec := g.put(http.MethodPut, chunkPath("typescript-0", "2"), "10.0.0.7", digestOf(body), body); rec.Code != http.StatusNoContent {
		t.Fatalf("the put: %d %s", rec.Code, rec.Body.String())
	}
	g.h.Ingest.Key(reviewed(true), 'x', true)
	if got, n := g.h.Ingest.Review.Findings(uid), g.woken(t); got != nil || n != 1 {
		t.Fatalf("a session not begun: %d wake-ups, %+v", n, got)
	}
}

// TestReview_Keys: the keys a reviewed session types make a finding, which
// wakes the reconciler though no chunk came yet; only when its keys are
// recorded. No matcher reviews nothing.
func TestReview_Keys(t *testing.T) {
	for _, keys := range []bool{true, false} {
		g := newChunkRig(t, nil)
		g.h.Ingest.Review = reviewMatcher(t, func() time.Time { return nowRec })
		s := reviewed(keys)
		g.h.Ingest.BeginReview(s, accessv1.KindPod)
		for _, c := range "history -c" {
			g.h.Ingest.Key(s, int(c), true)
			g.h.Ingest.Key(s, int(c), false)
		}
		g.h.Ingest.Key(s, 0xff0d, true)
		var want []accessv1.ReviewFinding
		if keys {
			want = []accessv1.ReviewFinding{{ID: "history-wiped-540", RuleID: "history-wiped", Severity: "medium", OffsetSeconds: 540,
				Evidence: review.EvidenceTyped, Source: review.SourceRule, Excerpt: "history -c", Action: review.ActionNone}}
		}
		if got, n := g.h.Ingest.Review.Findings(uid), g.woken(t); !reflect.DeepEqual(got, want) || n != len(want) {
			t.Fatalf("keys recorded %v: %d wake-ups, %+v", keys, n, got)
		}
	}
	g := newChunkRig(t, nil)
	g.h.Ingest.BeginReview(reviewed(true), accessv1.KindPod)
	g.h.Ingest.Key(reviewed(true), 0xff0d, true)
	if n := g.woken(t); n != 0 {
		t.Fatalf("no matcher: %d wake-ups", n)
	}
}

// TestReview_Tunnel: the tunnel begins the review of a session of a reviewed
// target only (no mode is advisory), and feeds it each key once guacd has it;
// a key held as a tunnel drops is not held in the next one.
func TestReview_Tunnel(t *testing.T) {
	for _, mode := range []string{accessv1.ReviewAdvisory, accessv1.ReviewEnforce, "", accessv1.ReviewOff} {
		tg := target(true)
		tg.Spec.Policy.Review.Mode = mode
		s := session("s-1", jane, accessv1.PhaseActive)
		s.Spec.Controls.Keystrokes = true
		g := newRig(t, tg, grant("g", jane, accessv1.PhaseActive), s)
		relayed, early := make(chan struct{}), &atomic.Bool{}
		now := func() time.Time { // the line is matched while its keys are on their way to guacd, or after
			select {
			case <-relayed:
			case <-time.After(2 * time.Second):
				early.Store(true)
			}
			return g.clk.Now()
		}
		g.b.Live = &Ingest{Review: reviewMatcher(t, now), Now: g.clk.Now}
		ws, _ := g.tunnel(t)
		if got := read(t, ws); got != "0.,7.uid-s-1;" {
			t.Fatalf("review %q: the first tunnel sent %q", mode, got)
		}
		_ = ws.WriteMessage(websocket.TextMessage, []byte("3.key,5.65507,1.1;")) // Control_L held as the tunnel drops
		_ = ws.Close()
		g.waitTunnel(t)
		ws, ag := g.tunnel(t)
		typed := ""
		for _, c := range "history -c" {
			sym := strconv.Itoa(int(c))
			typed += "3.key," + strconv.Itoa(len(sym)) + "." + sym + ",1.1;"
		}
		_ = ws.WriteMessage(websocket.TextMessage, []byte(typed+"3.key,5.65293,1.1;"))
		_ = ws.WriteMessage(websocket.TextMessage, []byte("4.sync,4.1000;"))
		for got, done := "", false; !strings.HasSuffix(got, "4.sync,4.1000;"); { // the keys before it are fed by then
			msg := read(t, ag)
			if msg == "" || strings.HasPrefix(msg, "close:") {
				t.Fatalf("review %q: the agent read %q after %q", mode, msg, got)
			}
			if got += msg; !done && strings.Contains(got, "3.key,5.65293,1.1;") {
				close(relayed)
				done = true
			}
		}
		var want []accessv1.ReviewFinding
		if mode != accessv1.ReviewOff {
			want = []accessv1.ReviewFinding{{ID: "history-wiped-0", RuleID: "history-wiped", Severity: "medium", OffsetSeconds: 0,
				Evidence: review.EvidenceTyped, Source: review.SourceRule, Excerpt: "history -c", Action: review.ActionNone}}
		}
		if got := g.b.Live.Review.Findings(types.UID("uid-s-1")); !reflect.DeepEqual(got, want) || early.Load() {
			t.Fatalf("review %q: matched before guacd had the keys: %v; findings %+v", mode, early.Load(), got)
		}
	}
}

// TestReview_Bound: the review's bound counts live terminal streams only
// (ACC-202): the terminals of nine tunnels one after another are all
// reviewed, each stream freed when its tunnel ends, and a new tunnel while
// eight streams are live is refused with a named reason, never unreviewed.
func TestReview_Bound(t *testing.T) {
	g := newRig(t, target(true), grant("g", jane, accessv1.PhaseActive), session("s-1", jane, accessv1.PhaseActive))
	g.b.Live = &Ingest{Review: reviewMatcher(t, g.clk.Now), Now: g.clk.Now}
	uid := types.UID("uid-s-1")
	for i := range 9 {
		ws, _ := g.tunnel(t)
		if got := read(t, ws); got != "0.,7.uid-s-1;" {
			t.Fatalf("tunnel %d sent %q", i+1, got)
		}
		if !g.b.Live.Review.Terminal(uid, fmt.Sprintf("typescript-%d", i), []byte("$ history -c\r\n")) {
			t.Fatalf("the terminal of tunnel %d of 9 one after another was not reviewed", i+1)
		}
		_ = ws.Close()
		g.waitTunnel(t)
		g.clk.Advance(11 * time.Second) // past the window in which the same rule is one finding
	}
	for i := range 8 { // streams whose first chunk came after their tunnel ended
		g.b.Live.Review.Terminal(uid, fmt.Sprintf("typescript-late-%d", i), []byte("ok\r\n"))
	}
	if status, code, ws := g.do(t, req{path: "/api/v1/sessions/acme/s-1" + tunnelQ, who: jane, origin: origin}); ws != nil || status != http.StatusConflict || code != "not-reviewable" {
		t.Fatalf("a tunnel while eight terminal streams are live: %d %s", status, code)
	}
	if got := len(g.b.Live.Review.Findings(uid)); got != 9 {
		t.Fatalf("%d findings, want one per tunnel: 9", got)
	}
}

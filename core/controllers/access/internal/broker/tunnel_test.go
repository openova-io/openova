package broker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"k8s.io/apimachinery/pkg/types"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
)

// TestOpen_WriteAhead: the events are acknowledged before the session exists,
// which carries their opening id, the target's controls, the client's address
// and the right end; a refused event creates nothing, a refused create closes.
func TestOpen_WriteAhead(t *testing.T) {
	opened, used, closed := "send "+events.SubjectSessionOpened, "send "+events.SubjectBreakGlassUsed, "send "+events.SubjectSessionClosed
	for _, c := range []struct {
		name, body, groups, failSend string
		failCreate, glass, written   bool
		log                          []string
	}{
		{"under a grant", `{"namespace":"acme","grant":"g"}`, "", "", false, false, false, []string{opened, "create"}},
		{"break-glass", `{"namespace":"acme","target":"shell","breakGlassReason":"  the database is down  "}`, admins, "", false, true, false, []string{opened, used, "create"}},
		{"break-glass, its event refused", `{"namespace":"acme","target":"shell","breakGlassReason":"the database is down"}`, admins, events.SubjectBreakGlassUsed, false, true, false, []string{opened, closed}},
		{"the create refused", `{"namespace":"acme","grant":"g"}`, "", "", true, false, false, []string{opened, closed}},
		// the session is read back: it exists, so the reconciler sends its one closing record
		{"the create answered an error, though it was written", `{"namespace":"acme","grant":"g"}`, "", "", false, false, true, []string{opened, "create"}},
	} {
		tg, yes := target(true), true
		tg.Spec.Policy.Controls.ClipboardCopy = &yes
		if c.glass { // a target that names its retention; the others take the defaults
			tg.Spec.Policy.Recording.RetentionDays, tg.Spec.Policy.Recording.ReviewerGroups = 90, []string{"auditors"}
		}
		g := newRig(t, tg, grant("g", jane, accessv1.PhaseActive))
		g.ev.fail[c.failSend] = errors.New("no ack")
		if c.failCreate {
			g.fail = errors.New("refused")
		}
		if c.written {
			g.written = errors.New("the API server's answer was lost")
		}
		status, _, _ := g.do(t, req{method: "POST", path: "/api/v1/sessions", who: jane, groups: c.groups, origin: origin, notice: true, body: c.body})
		var list accessv1.AccessSessionList
		_ = g.c.List(context.Background(), &list)
		if !slices.Equal(g.log, c.log) || (status == 201) != (len(list.Items) == 1) || (status == 201) != slices.Contains(c.log, "create") {
			t.Errorf("%s: %d, %v, want %v", c.name, status, g.log, c.log)
			continue
		}
		if status != 201 {
			if cl := g.ev.data(events.SubjectSessionClosed); len(cl) > 0 && (cl[0]["openingID"] != g.ev.data(events.SubjectSessionOpened)[0]["@id"] || cl[0]["endReason"] != "start-failed") {
				t.Errorf("%s: the closing record %v", c.name, cl[0])
			}
			continue
		}
		s, op, end := list.Items[0], g.ev.data(events.SubjectSessionOpened)[0], map[bool]time.Duration{false: 30 * time.Minute, true: time.Hour}[c.glass]
		if s.Spec.Controls != (accessv1.SessionControls{Keystrokes: c.glass, ClipboardCopy: true, ClipboardPaste: true}) || s.Annotations[AnnotationOpening] != op["@id"] ||
			op["openingID"] != op["@id"] || s.Spec.ClientAddress != "203.0.113.24" || op["clientAddress"] != "203.0.113.24" || !s.Spec.NotAfter.Time.Equal(t0.Add(end)) ||
			op["notAfter"] != events.Time(t0.Add(end)) || op["breakGlass"] != c.glass || op["subject"] != jane || op["target"] != "shell" ||
			s.Spec.RetentionDays != map[bool]int32{false: 365, true: 90}[c.glass] ||
			!slices.Equal(s.Spec.ReviewerGroups, map[bool][]string{false: {"sovereign-admins"}, true: {"auditors"}}[c.glass]) {
			t.Errorf("%s: session %+v, opened %v", c.name, s.Spec, op)
		}
		if bg := g.ev.data(events.SubjectBreakGlassUsed); c.glass && (s.Spec.GrantRef != nil || s.Spec.BreakGlass == nil || s.Spec.BreakGlass.Reason != "the database is down" ||
			bg[0]["reason"] != "the database is down" || bg[0]["subject"] != jane || bg[0]["target"] != "shell" || bg[0]["openingID"] != op["@id"] || bg[0]["clientAddress"] != "203.0.113.24") {
			t.Errorf("%s: session %+v, break_glass_used %v", c.name, s.Spec, bg)
		}
	}
}

// first is the answer of a cell: the first refusal that holds, else ok.
func first(ok string, refusals ...any) string {
	for i := 0; i < len(refusals); i += 2 {
		if refusals[i].(bool) {
			return refusals[i+1].(string)
		}
	}
	return ok
}

// TestOpen_EveryCombination: each combination of the open rule's inputs (the
// notice; the grant's subject and phase, or none; the target the body names;
// the target Ready; the grant's sessions; the stream) answers its first refusal.
func TestOpen_EveryCombination(t *testing.T) {
	for cell := range 192 {
		v := []int{cell % 2, cell / 2 % 4, cell / 8 % 3, cell / 24 % 2, cell / 48 % 2, cell / 96 % 2}
		g := newRig(t, target(v[3] == 0))
		if who, phase := []string{jane, jane, omar, ""}[v[1]], []string{accessv1.PhaseActive, accessv1.PhasePending}[v[1]%2]; who != "" {
			g.put(grant("g", who, phase))
		}
		if v[4] == 1 {
			g.put(session("s-1", jane, accessv1.PhaseActive), session("s-2", jane, accessv1.PhasePending))
		}
		if v[5] == 1 {
			g.ev.fail[events.SubjectSessionOpened] = errors.New("no ack")
		}
		named := []string{"", `,"target":"shell"`, `,"target":"db"`}[v[2]]
		status, code, _ := g.do(t, req{method: "POST", path: "/api/v1/sessions", who: jane, origin: origin, notice: v[0] == 0, body: `{"namespace":"acme","grant":"g"` + named + `}`})
		want := first("201 ", v[0] == 1, "400 notice-not-accepted", v[1] >= 1, "403 no-active-grant", v[2] == 2, "403 not-in-grant",
			v[3] == 1, "503 target-not-ready", v[4] == 1, "409 session-limit", v[5] == 1, "503 audit-unavailable")
		if got := fmt.Sprint(status, " ", code); got != want {
			t.Errorf("cell %v: %s, want %s", v, got, want)
		}
	}
}

// TestOpen_OneAtATime: two openings at once with room for one give 201 and 409.
func TestOpen_OneAtATime(t *testing.T) {
	g := newRig(t, target(true), grant("g", jane, accessv1.PhaseActive), session("s-1", jane, accessv1.PhaseActive))
	g.ev.hold = make(chan struct{})
	got := make(chan int, 2)
	for range 2 {
		go func() {
			status, _, _ := g.do(t, req{method: "POST", path: "/api/v1/sessions", who: jane, origin: origin, notice: true, body: `{"namespace":"acme","grant":"g"}`})
			got <- status
		}()
	}
	time.Sleep(300 * time.Millisecond) // both are in; the first waits in its event
	close(g.ev.hold)
	if a, b := <-got, <-got; a+b != 201+409 {
		t.Fatalf("two openings at once: %d and %d", a, b)
	}
}

// tunnel opens jane's tunnel on s-1: the browser's socket and the agent's.
func (g *rig) tunnel(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	status, code, ws := g.do(t, req{path: "/api/v1/sessions/acme/s-1" + tunnelQ, who: jane, origin: origin})
	if ws == nil {
		t.Fatalf("the tunnel: %d %s", status, code)
	}
	if got := <-g.asked; got != "uid-s-1 dpi=96&height=768&timezone=Asia%2FMuscat&width=1024" {
		t.Fatalf("the agent was asked %q", got)
	}
	t.Cleanup(func() { _ = ws.Close() })
	return ws, <-g.conns
}

// read returns the next message, or the status of the close frame as close:<status>.
func read(t *testing.T, c *websocket.Conn) string {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, msg, err := c.ReadMessage()
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		return "close:" + ce.Text
	}
	return string(msg)
}

// TestTunnel_Frames: the tunnel's id first, pings echoed, internal ones
// dropped, split instructions whole, one tunnel at a time, bad frames closing.
func TestTunnel_Frames(t *testing.T) {
	g := newRig(t, target(true), grant("g", jane, accessv1.PhaseActive), session("s-1", jane, accessv1.PhaseActive))
	ws, ag := g.tunnel(t)
	for _, m := range []string{"0.,4.ping,13.1765011111111;", "3.key,", "5.65307,1.1;0.,4.drop;5.mouse,1.1,1.2,1.0;", "4.sync,4.1000;", "4.name,2.日本;"} {
		_ = ws.WriteMessage(websocket.TextMessage, []byte(m))
	}
	if got := read(t, ws) + read(t, ws); got != "0.,7.uid-s-1;0.,4.ping,13.1765011111111;" {
		t.Fatalf("the browser got %q", got)
	}
	got := ""
	for !strings.HasSuffix(got, "4.name,2.日本;") {
		got += read(t, ag)
	}
	if _ = ag.WriteMessage(websocket.TextMessage, []byte("4.size,1.0,4.1024,3.768;")); got != "3.key,5.65307,1.1;5.mouse,1.1,1.2,1.0;4.sync,4.1000;4.name,2.日本;" || read(t, ws) != "4.size,1.0,4.1024,3.768;" {
		t.Fatalf("guacd got %q", got)
	}
	if status, code, _ := g.do(t, req{path: "/api/v1/sessions/acme/s-1" + tunnelQ, who: jane, origin: origin}); status != 409 || code != "tunnel-open" {
		t.Fatalf("a second tunnel: %d %s", status, code)
	}
	if _ = ws.WriteMessage(websocket.TextMessage, []byte("4.key,x;")); g.b.Signals.Get("uid-s-1").Connections != 1 || read(t, ws) != "close:"+statusBad {
		t.Fatalf("the report %+v, or the bad frame did not close the tunnel", g.b.Signals.Get("uid-s-1"))
	}
}

// TestTunnel_EveryCombination: each combination of the tunnel rule's inputs
// (the caller; the phase; the grant Active, Suspended, deleted or on another
// target) answers its first refusal.
func TestTunnel_EveryCombination(t *testing.T) {
	for cell := range 24 {
		v := []int{cell % 2, cell / 2 % 3, cell / 6 % 4}
		phase := map[bool]string{true: accessv1.PhaseSuspended, false: accessv1.PhaseActive}[v[2] == 1]
		g := newRig(t, target(true), grant("g", jane, phase))
		s := session("s-1", jane, []string{accessv1.PhaseActive, accessv1.PhaseStarting, accessv1.PhaseClosed}[v[1]])
		if v[2] == 3 {
			s.Spec.TargetRef.Name = "db"
		}
		if g.put(s); v[2] == 2 {
			_ = g.c.Delete(context.Background(), grant("g", jane, ""))
		}
		status, code, ws := g.do(t, req{path: "/api/v1/sessions/acme/s-1" + tunnelQ, who: map[int]string{0: jane, 1: omar}[v[0]], origin: origin})
		if ws != nil {
			_ = ws.Close()
		}
		want := first("101 ", v[0] == 1, "403 not-subject", v[1] == 2, "410 closed", v[1] == 1, "409 not-ready", v[2] == 1, "403 grant-ended",
			v[2] == 2, "403 grant-ended", v[2] == 3, "403 not-in-grant")
		if got := fmt.Sprint(status, " ", code); got != want {
			t.Errorf("cell %v: %s, want %s", v, got, want)
		}
	}
}

// TestEndings_TheBrokersOwn: each way the broker ends a session or its tunnel:
// the reason it reports to the reconciler, the status the tunnel closes with.
func TestEndings_TheBrokersOwn(t *testing.T) {
	end := func(who, groups string) func(*rig, *websocket.Conn, *websocket.Conn) {
		return func(g *rig, _, _ *websocket.Conn) {
			g.do(t, req{method: "POST", path: "/api/v1/sessions/acme/s-1/end", who: who, groups: groups, origin: origin})
		}
	}
	quiet := func(g *rig, max time.Duration) { // max passes with no report, then the next second ends it
		if g.clk.Advance(max - time.Second); g.b.Signals.Get("uid-s-1").Closed || !g.hasTunnel() {
			t.Fatalf("ended before %s", max)
		}
		g.clk.Advance(time.Second)
	}
	for _, c := range []struct {
		name           string
		act            func(g *rig, ws, ag *websocket.Conn)
		reason, status string // reported to the reconciler; the browser's close frame ("" none)
	}{
		{"the user ends it", end(jane, ""), "user", statusClosed},
		{"a member of the break-glass group ends it", end(omar, admins), accessv1.EndOperator, statusClosed},
		{"idle: no key or mouse for 15 minutes", func(g *rig, ws, _ *websocket.Conn) {
			_ = ws.WriteMessage(websocket.TextMessage, []byte("4.sync,4.1000;3.nop;")) // neither key nor mouse
			quiet(g, 15*time.Minute)
		}, "idle", statusIdle},
		{"idle: a key, then a mouse move, moves the limit", func(g *rig, ws, ag *websocket.Conn) {
			for _, in := range []string{"3.key,5.65307,1.1;", "5.mouse,1.1,1.2,1.0;"} {
				g.clk.Advance(14 * time.Minute)
				_ = ws.WriteMessage(websocket.TextMessage, []byte(in))
				read(t, ag)
			}
			quiet(g, 15*time.Minute)
		}, "idle", statusIdle},
		{"the network lost: no tunnel for 60 seconds", func(g *rig, ws, _ *websocket.Conn) {
			_ = ws.Close()
			g.waitTunnel(t)
			g.clk.Advance(59 * time.Second)
			if g.b.Signals.Get("uid-s-1").Closed {
				t.Fatal("ended before 60 seconds")
			}
			g.clk.Advance(time.Second)
		}, "user", ""},
		{"a reconnect within 60 seconds keeps it", func(g *rig, ws, _ *websocket.Conn) {
			_ = ws.Close()
			g.waitTunnel(t)
			g.clk.Advance(50 * time.Second)
			g.tunnel(t)
			// The agent has its connection before the broker counts the tunnel: the count is
			// posted after the upgrade (tunnel.go). Reading it at once raced that post on a
			// loaded machine (16 December, twice on one head).
			if g.waitConnections(2); g.b.Signals.Get("uid-s-1").Connections != 2 {
				t.Fatalf("after a reconnect: %+v", g.b.Signals.Get("uid-s-1"))
			}
			if g.clk.Advance(time.Minute); g.b.Signals.Get("uid-s-1").Closed {
				t.Fatalf("a reconnected session ended: %+v", g.b.Signals.Get("uid-s-1"))
			}
		}, "", ""},
		{"an expired sign-in mid-tunnel: no event stream for 30 seconds", func(g *rig, _, _ *websocket.Conn) {
			g.b.leave("uid-s-1") // the stream ended, and the gate refused the next
			quiet(g, Presence)
		}, "", statusSignIn},
		{"the reconciler ends it (the grant's end, the pod gone, its time)", func(g *rig, _, _ *websocket.Conn) {
			s := session("s-1", jane, accessv1.PhaseClosing)
			s.Status.EndReason = accessv1.EndGrantSuspended
			g.b.Changed(s, false)
		}, "", statusClosed},
		{"guacd ends the connection", func(_ *rig, _, ag *websocket.Conn) { _ = ag.Close() }, "", statusClosed},
	} {
		g := newRig(t, target(true), grant("g", jane, accessv1.PhaseActive), session("s-1", jane, accessv1.PhaseActive))
		g.b.Changed(session("s-1", jane, accessv1.PhaseActive), false)
		g.b.join("uid-s-1") // the page's event stream
		ws, ag := g.tunnel(t)
		read(t, ws)
		c.act(g, ws, ag)
		if sig := g.b.Signals.Get("uid-s-1"); map[bool]string{true: sig.Reason}[sig.Closed] != c.reason {
			t.Errorf("%s: reported %+v, want %q", c.name, sig, c.reason)
		}
		got := read(t, ws)
		for c.status != "" && got != "" && !strings.HasPrefix(got, "close:") {
			got = read(t, ws)
		}
		if c.status != "" && got != "close:"+c.status {
			t.Errorf("%s: the tunnel ended with %q, want close:%s", c.name, got, c.status)
		}
	}
}

// TestTunnel_TokenExpiry: no timer cuts the tunnel at its token's exp (the rig's tokens live 60 s): while
// the page opens its event stream each StreamFor with a fresh token, it relays for five token lives; once
// the stream is refused, it closes 769 within Presence of the last stream's end, StreamFor plus Presence
// after the last valid token; the session goes on (the reconnect rule decides its end).
func TestTunnel_TokenExpiry(t *testing.T) {
	g := newRig(t, target(true), grant("g", jane, accessv1.PhaseActive), session("s-1", jane, accessv1.PhaseActive))
	g.b.Changed(session("s-1", jane, accessv1.PhaseActive), false)
	ws, ag := g.tunnel(t)
	ev := req{method: "GET", path: "/api/v1/sessions/acme/s-1/events", who: jane}
	stream := func(bad string) int { ev.bad = bad; status, _, _ := g.do(t, ev); return status }
	for range 5 {
		done := make(chan int, 1)
		go func() { done <- stream("") }()
		g.clk.waitFor(t, StreamFor)
		g.clk.Advance(StreamFor)
		if status := <-done; status != 200 {
			t.Fatalf("the event stream: %d", status)
		}
	}
	if _ = ag.WriteMessage(websocket.TextMessage, []byte("4.sync,1.0;")); read(t, ws)+read(t, ws) != "0.,7.uid-s-1;4.sync,1.0;" || stream("expired") != 401 {
		t.Fatal("the tunnel does not relay after five token lives, or an expired token opened the stream")
	}
	if g.clk.Advance(Presence - time.Second); !g.hasTunnel() {
		t.Fatal("the tunnel ended before Presence")
	}
	g.clk.Advance(time.Second)
	if got := read(t, ws); got != "close:"+statusSignIn || g.b.Signals.Get("uid-s-1").Closed {
		t.Fatalf("Presence after the last stream: %q, %+v", got, g.b.Signals.Get("uid-s-1"))
	}
}

// TestEvents_NoFlusher: a server that cannot stream answers 500 at the start.
func TestEvents_NoFlusher(t *testing.T) {
	g, w := newRig(t), httptest.NewRecorder()
	g.b.events(struct{ http.ResponseWriter }{w}, httptest.NewRequest("GET", "/", nil), Identity{}, session("s-1", jane, accessv1.PhaseActive))
	if w.Code != 500 || !strings.Contains(w.Body.String(), `"no-stream"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// TestEndings_BrokerRestart: after a restart an Active session the informer lists ends, reason user.
func TestEndings_BrokerRestart(t *testing.T) {
	g := newRig(t)
	for _, phase := range []string{accessv1.PhaseActive, accessv1.PhaseClosing, accessv1.PhaseStarting} {
		g.b.Changed(session("s-"+phase, jane, phase), false)
	}
	g.clk.Advance(Reconnect)
	for phase, want := range map[string]bool{accessv1.PhaseActive: true, accessv1.PhaseClosing: false, accessv1.PhaseStarting: false} {
		if sig := g.b.Signals.Get(types.UID("uid-s-" + phase)); sig.Closed != want || want && sig.Reason != "user" {
			t.Errorf("%s: %+v", phase, sig)
		}
	}
}

func (g *rig) hasTunnel() bool {
	g.b.mu.Lock()
	defer g.b.mu.Unlock()
	return g.b.live["uid-s-1"] != nil && g.b.live["uid-s-1"].tunnel != nil
}

// waitConnections waits, at most 5 seconds, until the broker has counted n tunnels of the session.
func (g *rig) waitConnections(n int32) {
	for deadline := time.Now().Add(5 * time.Second); g.b.Signals.Get("uid-s-1").Connections != n && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
}

func (g *rig) waitTunnel(t *testing.T) {
	for deadline := time.Now().Add(5 * time.Second); g.hasTunnel() && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
}

// TestEvents_Stream: a frame per change of phase, a comment each 20 s, the end at 60 s. Each step begins
// when the stream has armed the keep-alive of its round: it waits for that, never for a time.
func TestEvents_Stream(t *testing.T) {
	g := newRig(t, target(true), grant("g", jane, accessv1.PhaseActive), session("s-1", jane, accessv1.PhaseStarting))
	after, armed := g.b.After, make(chan struct{}, 8)
	g.b.After = func(d time.Duration, f func()) func() bool {
		stop := after(d, f)
		if d == keepAlive {
			armed <- struct{}{}
		}
		return stop
	}
	hr, _ := http.NewRequest("GET", g.srv.URL+"/api/v1/sessions/acme/s-1/events", nil)
	hr.Header.Set("Authorization", "Bearer "+g.mint(jane, "", ""))
	resp, _ := http.DefaultClient.Do(hr)
	defer func() { _ = resp.Body.Close() }()
	got, buf := "", make([]byte, 4096)
	for _, step := range []func(){func() {}, func() { <-armed; s := session("s-1", jane, accessv1.PhaseActive); g.put(s); g.b.Changed(s, false) },
		func() { <-armed; g.clk.Advance(keepAlive) }, func() { <-armed; g.clk.Advance(keepAlive) },
		func() { <-armed; g.clk.Advance(StreamFor - 2*keepAlive) }} {
		step()
		n, _ := resp.Body.Read(buf)
		got += string(buf[:n])
	}
	rest, _ := io.ReadAll(resp.Body)
	if got += string(rest); got != "event: phase\ndata: {\"endReason\":\"\",\"phase\":\"Starting\"}\n\nevent: phase\ndata: {\"endReason\":\"\",\"phase\":\"Active\"}\n\n"+
		": keep-alive\n\n: keep-alive\n\nretry: 1000\n\n" || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("the stream %q", got)
	}
}

// flushHook is a recorder that calls flushed at each flush, inside the handler that flushes.
type flushHook struct {
	*httptest.ResponseRecorder
	flushed func()
}

func (f flushHook) Flush() { f.flushed() }

// TestEvents_EndWhileFlushing: StreamFor runs out while a comment is being flushed: the stream
// still says when to come back before it ends.
func TestEvents_EndWhileFlushing(t *testing.T) {
	g := newRig(t, target(true), grant("g", jane, accessv1.PhaseActive), session("s-1", jane, accessv1.PhaseActive))
	after, ticked := g.b.After, false
	g.b.After = func(d time.Duration, f func()) func() bool {
		stop := after(d, f)
		if d == keepAlive && !ticked {
			ticked = true
			g.clk.Advance(keepAlive)
		}
		return stop
	}
	w, ended := httptest.NewRecorder(), false
	hr := httptest.NewRequest("GET", "/api/v1/sessions/acme/s-1/events", nil)
	hr.Header.Set("Authorization", "Bearer "+g.mint(jane, "", ""))
	g.b.ServeHTTP(flushHook{w, func() {
		if !ended && strings.HasSuffix(w.Body.String(), ": keep-alive\n\n") {
			ended = true
			g.clk.Advance(StreamFor - keepAlive)
		}
	}}, hr)
	if got := w.Body.String(); !ended || got != "event: phase\ndata: {\"endReason\":\"\",\"phase\":\"Active\"}\n\n: keep-alive\n\nretry: 1000\n\n" {
		t.Fatalf("the stream %q", got)
	}
}

// TestSplit: instructions by their length in characters, internal ones out, bad ones refused.
func TestSplit(t *testing.T) {
	for in, want := range map[string][2]string{"4.sync,4.1000;": {"4.sync,4.1000;", ""}, "4.sync,4.10": {"", "4.sync,4.10"},
		"4.name,2.日本;3.nop;4.na": {"4.name,2.日本;3.nop;", "4.na"}, "4.name,2.日\xe6\x9c": {"", "4.name,2.日\xe6\x9c"}, "0.,4.ping,1.1;0.,3.foo;3.nop;": {"3.nop;", ""}} {
		if fwd, _, _, _, rest, err := split([]byte(in)); err != nil || string(fwd) != want[0] || string(rest) != want[1] {
			t.Errorf("%q: %q %q %v", in, fwd, rest, err)
		}
	}
	for _, bad := range []string{"x.sync;", "3.sync;", "4.syncX", ".sync;", "4.sync,1234567890.x;"} {
		if _, _, _, _, _, err := split([]byte(bad)); err == nil {
			t.Errorf("%q is taken", bad)
		}
	}
}

// TestSplitKeys: the key events of whole instructions, in order, by keysym
// and pressed; a key instruction not yet whole, a mouse event and a key whose
// keysym is not a number give none.
func TestSplitKeys(t *testing.T) {
	_, _, input, keys, rest, err := split([]byte("3.key,3.104,1.1;5.mouse,2.10,2.20,1.1;3.key,3.104,1.0;3.key,1.x,1.1;3.key,5.65293,1.1;3.key,2.10"))
	want := []key{{sym: 104, pressed: true}, {sym: 104}, {sym: 65293, pressed: true}}
	if err != nil || !input || !reflect.DeepEqual(keys, want) || string(rest) != "3.key,2.10" {
		t.Fatalf("keys %+v, rest %q, input %v, err %v", keys, rest, input, err)
	}
}

package broker

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// page is one page of a headless browser, driven over its DevTools protocol.
type page struct {
	c       *websocket.Conn
	id      int
	session string
}

func (p *page) call(t *testing.T, method string, params map[string]any) json.RawMessage {
	t.Helper()
	p.id++
	if err := p.c.WriteJSON(map[string]any{"id": p.id, "method": method, "params": params, "sessionId": p.session}); err != nil {
		t.Fatal(err)
	}
	for {
		var r struct {
			ID     int
			Result json.RawMessage
			Error  *struct{ Message string }
		}
		if err := p.c.ReadJSON(&r); err != nil || r.Error != nil {
			t.Fatalf("%s: %v %v", method, err, r.Error)
		}
		if r.ID == p.id {
			return r.Result
		}
	}
}

// eval returns the value of a JavaScript expression in the page, as text.
func (p *page) eval(t *testing.T, expr string) string {
	var r struct{ Result struct{ Value any } }
	_ = json.Unmarshal(p.call(t, "Runtime.evaluate", map[string]any{"expression": "String(" + expr + ")", "returnByValue": true}), &r)
	s, _ := r.Result.Value.(string)
	return s
}

// state waits until the page's state line reads want.
func (p *page) state(t *testing.T, want string) {
	t.Helper()
	got := ""
	for deadline := time.Now().Add(15 * time.Second); got != want && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		got = p.eval(t, `document.getElementById('state').textContent`)
	}
	if got != want {
		t.Fatalf("the page says %q, want %q", got, want)
	}
}

// browser opens url in ACCESS_PAGE_BROWSER, else a browser on PATH; without one the
// test is skipped, unless ACCESS_PAGE_REQUIRED is 1 (the job test of access-controller-build).
func browser(t *testing.T, url string) *page {
	bin := os.Getenv("ACCESS_PAGE_BROWSER")
	for _, name := range []string{"google-chrome", "chromium", "chromium-browser"} {
		if bin == "" {
			bin, _ = exec.LookPath(name)
		}
	}
	if bin == "" && os.Getenv("ACCESS_PAGE_REQUIRED") == "1" {
		t.Fatal("no browser: set ACCESS_PAGE_BROWSER")
	} else if bin == "" {
		t.Skip("no browser here; the job test of access-controller-build runs this test")
	}
	cmd := &exec.Cmd{Path: bin, Args: []string{bin, "--headless=new", "--remote-debugging-port=0", "--no-sandbox", "--no-first-run", "--disable-gpu",
		"--user-data-dir=" + t.TempDir(), "about:blank"}, SysProcAttr: &syscall.SysProcAttr{Setpgid: true}} // the browser of this machine, for this test alone
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The whole group: a helper of the browser left alive writes to its folder, and t.TempDir's removal fails.
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
	sc, listening := bufio.NewScanner(stderr), regexp.MustCompile(`DevTools listening on (ws://\S+)`)
	for sc.Scan() && !listening.MatchString(sc.Text()) {
	}
	c, _, err := websocket.DefaultDialer.Dial(listening.FindStringSubmatch(sc.Text() + " DevTools listening on ws://none")[1], nil)
	if err != nil {
		t.Fatalf("the browser's DevTools: %v", err)
	}
	go func() {
		for sc.Scan() {
		}
	}()
	t.Cleanup(func() { _ = c.Close() })
	p := &page{c: c}
	var ids struct{ TargetID, SessionID string }
	_ = json.Unmarshal(p.call(t, "Target.createTarget", map[string]any{"url": url}), &ids)
	_ = json.Unmarshal(p.call(t, "Target.attachToTarget", map[string]any{"targetId": ids.TargetID, "flatten": true}), &ids)
	p.session = ids.SessionID
	return p
}

// TestPage_InABrowser: the page in a headless browser against the broker; the
// text it renders through the notice, connecting, connected, a lost tunnel and
// the next, the end, a refusal, and an event stream refused 401 (as when the
// gate's renewal failed): once, retried; twice, signed out.
func TestPage_InABrowser(t *testing.T) {
	g := newRig(t, target(true), grant("g", jane, accessv1.PhaseActive))
	g.b.Now, g.b.After = time.Now, func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }
	g.clk.now = time.Now()  // the stand-in gate's tokens live a minute from now, longer than a run
	var expire atomic.Int32 // the next requests of the event stream carry an expired token
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bad := map[bool]string{true: "expired"}[strings.HasSuffix(r.URL.Path, "/events") && expire.Add(-1) >= 0]
		r.Header.Set("Authorization", "Bearer "+g.mint(jane, "", bad))
		g.b.ServeHTTP(w, r)
	}))
	t.Cleanup(gate.Close)
	g.b.Origin = gate.URL
	p := browser(t, gate.URL+"/connect?namespace=acme&grant=g")
	p.state(t, "not connected")
	if got := p.eval(t, `[document.getElementById('notice').hidden, document.getElementById('notice').innerText]`); !regexp.MustCompile(`^false,This session is recorded and reviewed\.`).MatchString(got) {
		t.Fatalf("the notice: %q", got)
	}
	expire.Store(1)
	p.eval(t, `document.getElementById('accept').click()`)
	p.state(t, "connecting")
	var list accessv1.AccessSessionList
	for deadline := time.Now().Add(10 * time.Second); len(list.Items) == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		_ = g.c.List(context.Background(), &list)
	}
	if len(list.Items) != 1 {
		t.Fatalf("%d sessions", len(list.Items))
	}
	s := &list.Items[0]
	set := func(phase, reason string) {
		s.Status.Phase, s.Status.EndReason = phase, reason
		_ = g.c.Status().Update(context.Background(), s)
		g.b.Changed(s, false)
	}
	set(accessv1.PhaseActive, "")
	for i := range 3 {
		var ag *websocket.Conn
		select {
		case ag = <-g.conns:
		case <-time.After(15 * time.Second): // a page that never reopened its stream never opens a tunnel
			t.Fatalf("no tunnel in 15 s; the page says %q", p.eval(t, `document.getElementById('state').textContent`))
		}
		_ = ag.WriteMessage(websocket.TextMessage, []byte("4.sync,1.0;"))
		p.state(t, "connected")
		if got := p.eval(t, `[document.getElementById('display').hidden, /^time left \d+:\d\d$/.test(document.getElementById('left').textContent)]`); got != "false,true" {
			t.Fatalf("connected: the screen hidden, the time left shown: %q", got)
		}
		if i < 2 { // the tunnel is lost; the page opens the next
			_ = ag.Close()
			if p.state(t, "connecting"); p.eval(t, `document.getElementById('display').hidden`) != "true" {
				t.Fatal("a lost tunnel left the screen shown")
			}
		}
	}
	p.eval(t, `document.getElementById('end').click()`)
	for deadline := time.Now().Add(10 * time.Second); !g.b.Signals.Get(s.UID).Closed && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
	}
	if sig := g.b.Signals.Get(s.UID); sig.Reason != "user" {
		t.Fatalf("End session reported %+v", sig)
	}
	set(accessv1.PhaseClosing, "user")
	if p.state(t, "ended: user"); p.eval(t, `[document.getElementById('display').hidden, document.getElementById('end').hidden]`) != "true,true" {
		t.Fatal("ended: the screen or the button is shown")
	}
	p.call(t, "Page.navigate", map[string]any{"url": gate.URL + "/connect?namespace=acme&grant=nope"})
	p.state(t, "not connected")
	p.eval(t, `document.getElementById('accept').click()`)
	p.state(t, "refused: you hold no grant acme/nope")
	p.call(t, "Page.navigate", map[string]any{"url": gate.URL + "/connect?namespace=acme"})
	p.state(t, "refused: the address names no namespace and grant")
	expire.Store(2)
	p.call(t, "Page.navigate", map[string]any{"url": gate.URL + "/connect?namespace=acme&grant=g"})
	p.state(t, "not connected")
	p.eval(t, `document.getElementById('accept').click()`)
	p.state(t, "ended: signed out")
}

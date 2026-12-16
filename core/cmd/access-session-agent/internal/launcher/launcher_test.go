package launcher

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// wait is one wait the launcher asked its clock for; the test fires c.
type wait struct {
	d time.Duration
	c chan time.Time
}

// clock hands every wait of the launcher to the test: no test waits on time.
type clock chan wait

func (k clock) after(d time.Duration) <-chan time.Time {
	c := make(chan time.Time, 1)
	k <- wait{d, c}
	return c
}

// What the fake browser does once the policy holds DeveloperToolsAvailability=2.
const (
	// chromium158: the commands of the browser itself answer for ever, the
	// attach to the page is refused and the page's session is detached, as
	// Chromium 158 does.
	chromium158 = "chromium 158"
	// chrome148: the browser answers nothing on the pipe any more, as Chrome
	// 148 and 152 do.
	chrome148 = "chrome 148"
	// reachable: the policy changes nothing; the page answers.
	reachable = "reachable"
	// noEvaluate: the attach gives a session, the evaluate over it goes
	// unanswered.
	noEvaluate = "no evaluate"
	// mute: the browser answers none of the launcher's commands, from the
	// control on.
	mute = "mute"
	// refuse: the browser refuses the control's attach.
	refuse = "refuse"
)

// peer is the fake browser's behaviour.
type peer struct {
	mode string
	// grace: the first grace attaches under the policy are answered as on an
	// open page, as by a browser that takes a moment to apply the policy.
	grace int
	// flap: under the policy every flap-th attach is answered as on an open
	// page; 0 for none.
	flap int
	// die: the browser ends when it reads the launcher's command with this
	// id; 0 for never.
	die int64
	// slow: under the policy the first slow evaluates on a page that is not
	// open go unanswered within their step; the browser sends the result of
	// each just before it answers the launcher's next command, so after the
	// launcher's 400 ms ran out, as a page that answers late.
	slow int
}

// heard is one command of the launcher the fake browser read under the
// policy: its method, and whether the browser answers it.
type heard struct {
	method   string
	answered bool
}

// command is what the fake browser reads of a message.
type command struct {
	ID        *int64          `json:"id"`
	Method    string          `json:"method"`
	SessionID string          `json:"sessionId"`
	Params    json.RawMessage `json:"params"`
}

// browser is a fake browser at the far end of the pipe. It echoes the fill's
// messages and answers the launcher's commands as peer says. Before it
// answers a command of the launcher read under the policy, it reports it on
// heard.
type browser struct {
	peer
	managed string
	in      io.Reader // the browser's fd 3, written by the launcher
	out     io.Writer // the browser's fd 4, read by the launcher
	exited  chan struct{}
	heard   chan heard

	mu sync.Mutex
	// methods are the launcher's commands in the order read; those read
	// under the policy begin with "closed ".
	methods  []string
	attaches int
	// open: the last attach under the policy is answered as on an open page.
	open     bool
	sessions int
	detached bool
	dead     bool
	// held is the result of a slow evaluate, not sent yet.
	held any
}

func (b *browser) run() {
	br := bufio.NewReader(b.in)
	for {
		msg, err := next(br)
		if err != nil {
			return
		}
		var m command
		if json.Unmarshal(msg, &m) != nil || m.ID == nil {
			continue
		}
		if *m.ID <= probeBase {
			if !b.send(map[string]any{"id": *m.ID, "result": map[string]string{"echo": string(msg)}}) {
				return
			}
			continue
		}
		closed := b.closed()
		late := b.late()
		event, reply := b.answer(m, closed)
		if closed {
			b.heard <- heard{m.Method, reply != nil}
		}
		for _, v := range []any{late, event, reply} {
			if v != nil && !b.send(v) {
				return
			}
		}
	}
}

// closed tells whether the managed policy holds DeveloperToolsAvailability=2.
func (b *browser) closed() bool {
	data, err := os.ReadFile(filepath.Clean(filepath.Join(b.managed, "session.json")))
	if err != nil {
		return false
	}
	var m map[string]any
	return json.Unmarshal(data, &m) == nil && m[devtools] == float64(2)
}

// late takes the result of a slow evaluate the browser holds; nil for none.
func (b *browser) late() any {
	b.mu.Lock()
	defer b.mu.Unlock()
	v := b.held
	b.held = nil
	return v
}

// answer is the browser's event and reply to the launcher's command m; nil
// for none.
func (b *browser) answer(m command, closed bool) (event, reply any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	name := m.Method
	if closed {
		name = "closed " + name
	}
	b.methods = append(b.methods, name)
	if *m.ID == b.die {
		b.dead = true
		close(b.exited)
	}
	switch {
	case b.dead:
		return nil, nil
	case !closed && b.mode == mute:
		return nil, nil
	case !closed && b.mode == refuse && m.Method == "Target.attachToTarget":
		return nil, refusal(*m.ID, "Not allowed")
	case !closed:
		return nil, b.page(m)
	}
	if m.Method == "Target.attachToTarget" {
		b.attaches++
		b.open = b.attaches <= b.grace || (b.flap > 0 && b.attaches%b.flap == 0)
	}
	if b.open || b.mode == reachable {
		return nil, b.page(m)
	}
	if m.Method == "Runtime.evaluate" && b.slow > 0 {
		b.slow--
		b.held = b.page(m)
		return nil, nil
	}
	switch {
	case b.mode == noEvaluate && m.Method != "Runtime.evaluate":
		return nil, b.page(m)
	case b.mode == chromium158 && m.Method == "Target.attachToTarget":
		if !b.detached {
			b.detached = true
			event = map[string]any{"method": "Target.detachedFromTarget", "params": map[string]string{"sessionId": "S" + strconv.Itoa(b.sessions), "targetId": "P"}}
		}
		return event, refusal(*m.ID, "Not allowed")
	case b.mode == chromium158 && m.Method != "Runtime.evaluate":
		return nil, b.page(m) // the browser's own commands answer for ever
	}
	return nil, nil
}

// page is the reply of a browser whose page is open: the targets, of which P
// is the first page, a session on P, the result of the evaluate of 1 over
// the last session, and any other command of the browser itself.
func (b *browser) page(m command) any {
	var p struct {
		TargetID   string `json:"targetId"`
		Flatten    bool   `json:"flatten"`
		Expression string `json:"expression"`
	}
	_ = json.Unmarshal(m.Params, &p)
	switch m.Method {
	case "Target.getTargets":
		return result(*m.ID, map[string]any{"targetInfos": []map[string]string{
			{"targetId": "W", "type": "service_worker"}, {"targetId": "P", "type": "page"}, {"targetId": "Q", "type": "page"},
		}})
	case "Target.attachToTarget":
		if p.TargetID != "P" || !p.Flatten {
			return refusal(*m.ID, "No target with given id found")
		}
		b.sessions++
		return result(*m.ID, map[string]string{"sessionId": "S" + strconv.Itoa(b.sessions)})
	case "Runtime.evaluate":
		if m.SessionID != "S"+strconv.Itoa(b.sessions) || p.Expression != "1" {
			return refusal(*m.ID, "Cannot find context with specified id")
		}
		return result(*m.ID, map[string]any{"result": map[string]any{"type": "number", "value": 1, "description": "1"}})
	}
	return result(*m.ID, map[string]string{"product": "Fake/1"})
}

func result(id int64, v any) any { return map[string]any{"id": id, "result": v} }

func refusal(id int64, why string) any {
	return map[string]any{"id": id, "error": map[string]any{"code": -32000, "message": why}}
}

func (b *browser) send(v any) bool {
	data, err := json.Marshal(v)
	if err != nil {
		return false
	}
	_, err = b.out.Write(append(data, 0))
	return err == nil
}

func (b *browser) commands() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.methods...)
}

// counter counts the bytes that reach the browser's fd 3.
type counter struct {
	mu sync.Mutex
	w  io.Writer
	n  int
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.mu.Lock()
	c.n += n
	c.mu.Unlock()
	return n, err
}

func (c *counter) bytes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// logs is the launcher's log.
type logs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type rig struct {
	l     *Launcher
	k     clock
	b     *browser
	fd3   io.Writer // the browser's fd 3 itself
	count *counter
	to    *Pipe
	log   *logs
	ended chan error
	bound wait
}

// start runs Fill against a fake browser and takes its bound.
func start(t *testing.T, p peer) *rig {
	t.Helper()
	dir, err := os.MkdirTemp("", "fill") // short: a socket path holds at most 107 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	policy := filepath.Join(dir, "session.json")
	if err := os.WriteFile(policy, []byte(`{"DeveloperToolsAvailability":2,"PrintingEnabled":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &rig{k: make(clock, 64), log: &logs{}, ended: make(chan error, 1)}
	r.l = &Launcher{
		Socket: filepath.Join(dir, "fill", "fill.sock"), Policy: policy, Managed: filepath.Join(dir, "managed"),
		After: r.k.after, Bound: time.Minute, Log: slog.New(slog.NewTextHandler(r.log, nil)),
	}
	if err := WritePolicy(policy, r.l.Managed, false); err != nil {
		t.Fatal(err)
	}
	if err := r.l.Listen(); err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() { _ = inR.Close(); _ = outW.Close() })
	r.b = &browser{peer: p, managed: r.l.Managed, in: inR, out: outW, exited: make(chan struct{}), heard: make(chan heard, 256)}
	go r.b.run()
	r.fd3, r.count = inW, &counter{w: inW}
	r.to = NewPipe(r.count)
	go func() { r.ended <- r.l.Fill(context.Background(), r.to, outR, r.b.exited) }()
	r.bound = r.take(t, time.Minute)
	return r
}

// take returns the launcher's next wait, which must last d.
func (r *rig) take(t *testing.T, d time.Duration) wait {
	t.Helper()
	select {
	case w := <-r.k:
		if w.d != d {
			t.Fatalf("the launcher waits %v; want %v", w.d, d)
		}
		return w
	case err := <-r.ended:
		t.Fatalf("Fill ended early: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatalf("the launcher does not wait for %v", d)
	}
	return wait{}
}

// script says which of the launcher's long waits the test fires.
type script struct {
	// control fires the 5 s of the control.
	control bool
	// late fires the 15 s when the launcher asks for the tick of probe cycle
	// late, so it shows from cycle late+1 on; 0 for never.
	late int
	// limit does the same for the 20 s.
	limit int
}

// drive serves the launcher's clock after the bound. Every tick fires at
// once. The 400 ms of a probe step fires only when the browser does not
// answer the step's command, so the reply and the end of the wait never
// race. The 5 s, 15 s and 20 s fire as s says. The waits are written out
// here, not taken from the launcher's constants, so that a changed wait
// fails the test.
func (r *rig) drive(t *testing.T, s script) {
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		var late, limit chan time.Time
		ticks := 0
		for {
			var w wait
			select {
			case w = <-r.k:
			case <-done:
				return
			}
			switch w.d {
			case 5 * time.Second: // the control
				if r.b.closed() {
					t.Error("the control runs after the policy is rewritten")
				}
				if s.control {
					w.c <- time.Time{}
				}
			case 15 * time.Second: // a later evaluate result fails the fill
				if !r.b.closed() {
					t.Error("the 15 s begin before the policy is rewritten")
				}
				late = w.c
			case 20 * time.Second: // the unreachable run must have begun by then
				limit = w.c
			case 500 * time.Millisecond: // a probe cycle
				ticks++
				if ticks == s.late && late != nil {
					late <- time.Time{}
				}
				if ticks == s.limit && limit != nil {
					limit <- time.Time{}
				}
				w.c <- time.Time{}
			case 400 * time.Millisecond: // a probe step's reply
				select {
				case h := <-r.b.heard:
					if !h.answered {
						w.c <- time.Time{}
					}
				case <-done:
					return
				case <-time.After(30 * time.Second):
					t.Error("the browser did not read the command of a probe step")
					return
				}
			default:
				t.Errorf("the launcher waits %v", w.d)
			}
		}
	}()
}

func (r *rig) result(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.ended:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("Fill does not return")
	}
	return nil
}

// policy returns DeveloperToolsAvailability of the managed policy, nil when absent.
func (r *rig) policy(t *testing.T) any {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(filepath.Join(r.l.Managed, "session.json")))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["PrintingEnabled"] != false {
		t.Errorf("the managed policy lost a key: %s", b)
	}
	return m[devtools]
}

// commands checks the launcher's commands the browser read, in order.
func (r *rig) commands(t *testing.T, want []string) {
	t.Helper()
	if got := r.b.commands(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the launcher's commands to the browser:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// logged checks that the launcher's log holds every line part.
func (r *rig) logged(t *testing.T, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(r.log.String(), part) {
			t.Errorf("the log lacks %s:\n%s", part, r.log.String())
		}
	}
}

// dropped checks that the launcher's write half of the pipe is dropped: a
// write fails in the launcher and no byte reaches the browser's fd 3, which
// is still open.
func (r *rig) dropped(t *testing.T) {
	t.Helper()
	before := r.count.bytes()
	n, err := r.to.Write([]byte(`{"id":1,"method":"Runtime.evaluate","params":{"expression":"1"}}` + "\x00"))
	if n != 0 || !errors.Is(err, ErrDropped) {
		t.Errorf("a write after the pipe is closed = %d, %v; want 0, %v", n, err, ErrDropped)
	}
	if got := r.count.bytes(); got != before {
		t.Errorf("%d bytes reached the browser after the pipe is closed", got-before)
	}
	if _, err := r.fd3.Write([]byte("{}\x00")); err != nil {
		t.Errorf("the browser's fd 3 is closed: %v; the launcher must keep it open", err)
	}
}

// control is what the launcher sends before the rewrite.
var control = []string{"Target.getTargets", "Target.attachToTarget", "Runtime.evaluate"}

// under returns n times methods, as read under the policy, after the control.
func under(n int, methods ...string) []string {
	out := append([]string(nil), control...)
	for i := 0; i < n; i++ {
		for _, m := range methods {
			out = append(out, "closed "+m)
		}
	}
	return out
}

type agent struct {
	c  net.Conn
	br *bufio.Reader
}

func dial(t *testing.T, path string) *agent {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &agent{c, bufio.NewReader(c)}
}

func (a *agent) send(t *testing.T, msg string) {
	t.Helper()
	if _, err := a.c.Write([]byte(msg + "\x00")); err != nil {
		t.Fatal(err)
	}
}

type reply struct {
	ID     int64 `json:"id"`
	Result struct {
		Echo   string `json:"echo"`
		Closed bool   `json:"closed"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (a *agent) recv(t *testing.T) reply {
	t.Helper()
	_ = a.c.SetReadDeadline(time.Now().Add(30 * time.Second))
	msg, err := next(a.br)
	if err != nil {
		t.Fatalf("read a reply: %v", err)
	}
	var r reply
	if err := json.Unmarshal(msg, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// closedBy checks the agent's Close reply: closed, or an error that holds want.
func (a *agent) closedBy(t *testing.T, id int64, want string) {
	t.Helper()
	got := a.recv(t)
	switch {
	case got.ID != id:
		t.Errorf("the Close reply = %+v; want id %d", got, id)
	case want == "" && (!got.Result.Closed || got.Error != nil):
		t.Errorf("the Close reply = %+v; want closed", got)
	case want != "" && (got.Result.Closed || got.Error == nil || !strings.Contains(got.Error.Message, want)):
		t.Errorf("the Close reply = %+v; want the launcher's reason %q", got, want)
	}
}

func gone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the socket is still there: %v", err)
	}
	if c, err := net.Dial("unix", path); err == nil {
		_ = c.Close()
		t.Error("the socket accepts a second connection")
	}
}

// TestListenMakesAnOwnerOnlySocket: the socket the agent connects to is mode
// 0600 in a folder of mode 0700, whatever the process's umask leaves.
func TestListenMakesAnOwnerOnlySocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "fill")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l := &Launcher{Socket: filepath.Join(dir, "fill", "fill.sock")}
	if err := l.Listen(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.ln.Close() })
	for path, want := range map[string]os.FileMode{l.Socket: os.ModeSocket | 0o600, filepath.Dir(l.Socket): os.ModeDir | 0o700} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode() != want {
			t.Errorf("%s: mode %v; want %v", path, st.Mode(), want)
		}
	}
}

// TestFillClosesThePipeOnChromium158: under the policy Chromium 158 still
// answers the commands of the browser itself but refuses the attach to the
// page. The page answers in the first two cycles, as the policy takes a
// moment; the pipe is closed after cycles 3 to 9 found the page unreachable.
func TestFillClosesThePipeOnChromium158(t *testing.T) {
	r := start(t, peer{mode: chromium158, grace: 2})
	r.drive(t, script{})
	a := dial(t, r.l.Socket)
	a.send(t, `{"id":4,"method":"`+Close+`"}`)
	if err := r.result(t); err != nil {
		t.Fatalf("Fill = %v; want nil", err)
	}
	a.closedBy(t, 4, "")
	if v := r.policy(t); v != float64(2) {
		t.Errorf("the policy holds %s=%v; want 2", devtools, v)
	}
	want := under(2, "Target.attachToTarget", "Runtime.evaluate")
	r.commands(t, append(want, under(7, "Target.attachToTarget")[len(control):]...))
	r.logged(t,
		`msg="page probe" cycle=2 attach=session evaluate=result`,
		`msg="page probe" cycle=3 attach="refused: Not allowed" evaluate="not sent"`,
		`msg="page probe" cycle=9 attach="refused: Not allowed" evaluate="not sent"`,
		"the browser detached its target after the policy",
		`msg="the page is unreachable" cycles=7`,
	)
	if strings.Contains(r.log.String(), "cycle=10") {
		t.Errorf("the launcher probed after the pipe was closed:\n%s", r.log.String())
	}
	r.dropped(t)
}

// TestFillClosesThePipeOnChrome148: under the policy Chrome 148 answers
// nothing any more; the pipe is closed after 7 unanswered attaches.
func TestFillClosesThePipeOnChrome148(t *testing.T) {
	r := start(t, peer{mode: chrome148})
	r.drive(t, script{})
	a := dial(t, r.l.Socket)
	a.send(t, `{"id":4,"method":"`+Close+`"}`)
	if err := r.result(t); err != nil {
		t.Fatalf("Fill = %v; want nil", err)
	}
	a.closedBy(t, 4, "")
	r.commands(t, under(7, "Target.attachToTarget"))
	r.logged(t, `msg="page probe" cycle=1 attach=unanswered evaluate="not sent"`, `msg="the page is unreachable" cycles=7`)
	r.dropped(t)
}

// TestFillClosesThePipeWhenTheEvaluateGoesUnanswered: the attach still gives
// a session but the page answers no evaluate over it.
func TestFillClosesThePipeWhenTheEvaluateGoesUnanswered(t *testing.T) {
	r := start(t, peer{mode: noEvaluate})
	r.drive(t, script{})
	a := dial(t, r.l.Socket)
	a.send(t, `{"id":4,"method":"`+Close+`"}`)
	if err := r.result(t); err != nil {
		t.Fatalf("Fill = %v; want nil", err)
	}
	a.closedBy(t, 4, "")
	r.commands(t, under(7, "Target.attachToTarget", "Runtime.evaluate"))
	r.logged(t, `msg="page probe" cycle=7 attach=session evaluate=unanswered`)

	// The results of the evaluates of cycles 1 to 3 arrive only after their
	// 400 ms, while the launcher reads the attach of the next cycle: each is
	// the page answering and begins the run again, so the run of 7 is cycles
	// 4 to 10, not 1 to 7.
	t.Run("answered late", func(t *testing.T) {
		r := start(t, peer{mode: noEvaluate, slow: 3})
		r.drive(t, script{})
		a := dial(t, r.l.Socket)
		a.send(t, `{"id":4,"method":"`+Close+`"}`)
		if err := r.result(t); err != nil {
			t.Fatalf("Fill = %v; want nil", err)
		}
		a.closedBy(t, 4, "")
		r.commands(t, under(10, "Target.attachToTarget", "Runtime.evaluate"))
		r.logged(t,
			`msg="page probe" cycle=1 attach=session evaluate=unanswered`,
			`msg="page probe" cycle=10 attach=session evaluate=unanswered`,
			`msg="the page is unreachable" cycles=7`,
		)
		r.dropped(t)
	})
}

// TestFillDoesNotCloseAPageThatStillAnswers: the page answers the evaluate in
// a probe cycle begun more than 15 s after the policy: the pipe is not
// closed, and the agent gets the launcher's reason.
func TestFillDoesNotCloseAPageThatStillAnswers(t *testing.T) {
	r := start(t, peer{mode: reachable})
	r.drive(t, script{late: 3})
	a := dial(t, r.l.Socket)
	a.send(t, `{"id":7,"method":"`+Close+`"}`)
	err := r.result(t)
	if err == nil || !strings.Contains(err.Error(), "probe cycle 4, which began more than 15 s after the policy") {
		t.Fatalf("Fill = %v; want the failure of cycle 4", err)
	}
	a.closedBy(t, 7, "more than 15 s after the policy")
	if strings.Contains(r.log.String(), "the page is unreachable") {
		t.Errorf("the log calls the page unreachable:\n%s", r.log.String())
	}
	r.dropped(t)

	// Every evaluate's result arrives only after its 400 ms, while the
	// launcher reads the attach of the next cycle: the result of cycle 4,
	// begun more than 15 s after the policy, fails the fill in cycle 5.
	t.Run("answered late", func(t *testing.T) {
		r := start(t, peer{mode: noEvaluate, slow: 10})
		r.drive(t, script{late: 3})
		a := dial(t, r.l.Socket)
		a.send(t, `{"id":7,"method":"`+Close+`"}`)
		err := r.result(t)
		if err == nil || !strings.Contains(err.Error(), "probe cycle 4, which began more than 15 s after the policy") {
			t.Fatalf("Fill = %v; want the failure of cycle 4", err)
		}
		a.closedBy(t, 7, "more than 15 s after the policy")
		r.commands(t, append(under(4, "Target.attachToTarget", "Runtime.evaluate"), "closed Target.attachToTarget"))
		r.logged(t, `msg="page probe" cycle=4 attach=session evaluate=unanswered`)
		if strings.Contains(r.log.String(), "the page is unreachable") || strings.Contains(r.log.String(), "cycle=5") {
			t.Errorf("the launcher went on after the late result of cycle 4:\n%s", r.log.String())
		}
		r.dropped(t)
	})
}

// TestFillFailsWithoutAnUnreachableRunWithin20s: the page answers every
// fourth cycle, so no run of 7 unreachable cycles comes before the 20 s.
func TestFillFailsWithoutAnUnreachableRunWithin20s(t *testing.T) {
	r := start(t, peer{mode: chromium158, flap: 4})
	r.drive(t, script{limit: 13})
	a := dial(t, r.l.Socket)
	a.send(t, `{"id":7,"method":"`+Close+`"}`)
	if err := r.result(t); err == nil || !strings.Contains(err.Error(), "not unreachable for 3 s in a row within 20 s") {
		t.Fatalf("Fill = %v; want the 20 s failure", err)
	}
	a.closedBy(t, 7, "within 20 s")
	r.logged(t, `msg="page probe" cycle=4 attach=session evaluate=result`, `msg="page probe" cycle=8 attach=session evaluate=result`)
}

// TestFillRelaysOnceAndRefusesAReservedID: the fill's messages pass both ways
// before Close, a message with a reserved id never reaches the browser, and
// the policy is rewritten only after Close.
func TestFillRelaysOnceAndRefusesAReservedID(t *testing.T) {
	r := start(t, peer{mode: chrome148})
	r.drive(t, script{})
	a := dial(t, r.l.Socket)
	data := `{"id":1,"method":"Runtime.callFunctionOn","params":{"arguments":[{"value":"\"'</script>"}]}}`
	a.send(t, data)
	if got := a.recv(t); got.ID != 1 || got.Result.Echo != data {
		t.Fatalf("relayed reply = %+v; want the browser's echo of %s", got, data)
	}
	gone(t, r.l.Socket)
	for _, id := range []int64{probeBase + 500, -1} {
		a.send(t, `{"id":`+strconv.FormatInt(id, 10)+`,"method":"Target.attachToTarget","params":{"targetId":"P","flatten":true}}`)
		if got := a.recv(t); got.ID != id || got.Error == nil {
			t.Errorf("a message with the reserved id %d got %+v; want an error", id, got)
		}
	}
	if v := r.policy(t); v != nil {
		t.Errorf("before Close the policy holds %s=%v; want the key absent", devtools, v)
	}
	a.send(t, `{"id":2,"method":"`+Close+`"}`)
	if err := r.result(t); err != nil {
		t.Fatalf("Fill = %v; want nil", err)
	}
	a.closedBy(t, 2, "")
	if _, err := a.br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Errorf("read after the Close reply = %v; want io.EOF", err)
	}
	r.commands(t, under(7, "Target.attachToTarget"))
}

// TestFillFailsWhenTheBrowserDies: the browser ends while it is probed.
func TestFillFailsWhenTheBrowserDies(t *testing.T) {
	r := start(t, peer{mode: chromium158, die: probeBase + 5})
	r.drive(t, script{})
	a := dial(t, r.l.Socket)
	a.send(t, `{"id":3,"method":"`+Close+`"}`)
	if err := r.result(t); !errors.Is(err, errEnded) {
		t.Fatalf("Fill = %v; want %v", err, errEnded)
	}
	a.closedBy(t, 3, errEnded.Error())
	if strings.Contains(r.log.String(), "the page is unreachable") {
		t.Errorf("the log calls the page of a dead browser unreachable:\n%s", r.log.String())
	}
}

// TestFillClosesThePipeWhenNobodyConnects: at the bound with no connection
// the launcher removes the socket and still closes the pipe.
func TestFillClosesThePipeWhenNobodyConnects(t *testing.T) {
	r := start(t, peer{mode: chrome148})
	r.drive(t, script{})
	r.bound.c <- time.Time{}
	if err := r.result(t); err == nil || !strings.Contains(err.Error(), "no fill connected") {
		t.Fatalf("Fill = %v; want the no-connection failure", err)
	}
	gone(t, r.l.Socket)
	if v := r.policy(t); v != float64(2) {
		t.Errorf("the policy holds %s=%v; want 2", devtools, v)
	}
	r.dropped(t)
}

// TestFillClosesThePipeWhenTheAgentLeaves: a fill that leaves without Close
// is a failure, and the pipe is closed all the same.
func TestFillClosesThePipeWhenTheAgentLeaves(t *testing.T) {
	r := start(t, peer{mode: chrome148})
	r.drive(t, script{})
	a := dial(t, r.l.Socket)
	_ = a.c.Close()
	if err := r.result(t); err == nil || !strings.Contains(err.Error(), "left before") {
		t.Fatalf("Fill = %v; want the left-before-Close failure", err)
	}
	if v := r.policy(t); v != float64(2) {
		t.Errorf("the policy holds %s=%v; want 2", devtools, v)
	}
	r.logged(t, `msg="the page is unreachable" cycles=7`)
}

// TestFillFailsWhenTheControlGoesUnanswered: no answered control, no rewrite.
func TestFillFailsWhenTheControlGoesUnanswered(t *testing.T) {
	r := start(t, peer{mode: mute})
	r.drive(t, script{control: true})
	a := dial(t, r.l.Socket)
	a.send(t, `{"id":4,"method":"`+Close+`"}`)
	if err := r.result(t); err == nil || !strings.Contains(err.Error(), "did not answer the control within 5 s") {
		t.Fatalf("Fill = %v; want the control failure", err)
	}
	a.closedBy(t, 4, "did not answer the control")
	if v := r.policy(t); v != nil {
		t.Errorf("the policy holds %s=%v without an answered control; want the key absent", devtools, v)
	}
	r.dropped(t)
}

// TestFillFailsWhenTheControlIsRefused: a page the control cannot attach to
// is no page the probe can prove closed: no rewrite.
func TestFillFailsWhenTheControlIsRefused(t *testing.T) {
	r := start(t, peer{mode: refuse})
	r.drive(t, script{})
	a := dial(t, r.l.Socket)
	a.send(t, `{"id":4,"method":"`+Close+`"}`)
	if err := r.result(t); err == nil || !strings.Contains(err.Error(), "refused the control's Target.attachToTarget: Not allowed") {
		t.Fatalf("Fill = %v; want the refused control", err)
	}
	a.closedBy(t, 4, "refused the control's")
	if v := r.policy(t); v != nil {
		t.Errorf("the policy holds %s=%v after a refused control; want the key absent", devtools, v)
	}
	r.commands(t, control[:2])
}

func TestWritePolicy(t *testing.T) {
	dir := t.TempDir()
	policy := filepath.Join(dir, "in.json")
	managed := filepath.Join(dir, "managed")
	if err := os.WriteFile(policy, []byte(`{"DeveloperToolsAvailability":1,"URLBlocklist":["file://*"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, closed := range []bool{false, true} {
		if err := WritePolicy(policy, managed, closed); err != nil {
			t.Fatal(err)
		}
		entries, _ := os.ReadDir(managed)
		if len(entries) != 1 || entries[0].Name() != "session.json" {
			t.Errorf("the managed folder holds %v; want session.json alone", entries)
		}
		b, _ := os.ReadFile(filepath.Clean(filepath.Join(managed, "session.json")))
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if v, has := m[devtools]; has != closed || (closed && v != float64(2)) || m["URLBlocklist"] == nil {
			t.Errorf("closed=%v: the policy is %s", closed, b)
		}
	}
	if err := os.WriteFile(policy, []byte(`[`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WritePolicy(policy, managed, true); err == nil {
		t.Error("WritePolicy accepted a policy that is not JSON")
	}
}

func TestNextRefusesAnOverlongMessage(t *testing.T) {
	if _, err := next(bufio.NewReader(bytes.NewReader(bytes.Repeat([]byte("a"), maxFrame+1)))); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Errorf("next = %v; want the length failure", err)
	}
	msg, err := next(bufio.NewReader(strings.NewReader("{}\x00")))
	if err != nil || string(msg) != "{}" {
		t.Errorf("next = %q, %v; want {}", msg, err)
	}
}

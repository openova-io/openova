package webfill

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/launcher"
)

// The markers of the two values: no frame but the fill's and no error may
// hold them.
const (
	markerA = "alpha-7"
	markerB = "omega-9"
)

// Selectors and values that hold quotes and script: they must reach the page
// as the arguments of the constant functions, unchanged.
var (
	userSel    = `input[name="user'"]</script><script>alert('u')</script>`
	hiddenSel  = `input[name='p"w']`
	submitSel  = `button[data-x="</script>"]`
	successSel = `#ok[data-y="'"]`
	user       = markerA + `"'</script><script>alert(1)</script>`
	second     = markerB + `\"');alert(2);//` + "`${x}`"
)

// got is one frame the fake launcher read.
type got struct {
	ID      int64           `json:"id"`
	Method  string          `json:"method"`
	Session string          `json:"sessionId"`
	Params  json.RawMessage `json:"params"`
	raw     string
}

// call is the decoded params of Runtime.callFunctionOn.
type call struct {
	FunctionDeclaration string `json:"functionDeclaration"`
	ObjectID            string `json:"objectId"`
	Arguments           []struct {
		Value string `json:"value"`
	} `json:"arguments"`
	ReturnByValue bool `json:"returnByValue"`
}

// Answers of a fake launcher, by step: the body of the reply ("result":… or
// "error":…), leave to close the socket, silent to never answer.
const (
	leave  = "leave"
	silent = "silent"
)

// peer is a fake launcher with a browser behind it.
type peer struct {
	t      *testing.T
	socket string
	answer map[string]func(n int) string

	mu     sync.Mutex
	frames []got
	counts map[string]int
	done   chan struct{}
}

func newPeer(t *testing.T) *peer {
	t.Helper()
	dir, err := os.MkdirTemp("", "wf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return &peer{
		t:      t,
		socket: filepath.Join(dir, "fill.sock"),
		counts: map[string]int{},
		done:   make(chan struct{}),
		answer: map[string]func(int) string{
			"Target.getTargets": func(n int) string {
				if n == 0 {
					return `"result":{"targetInfos":[]}`
				}
				return `"result":{"targetInfos":[{"targetId":"W1","type":"service_worker"},{"targetId":"T1","type":"page"}]}`
			},
			"Target.attachToTarget": func(int) string { return `"result":{"sessionId":"S1"}` },
			"Runtime.evaluate":      func(int) string { return `"result":{"result":{"type":"object","objectId":"D1"}}` },
			"fill": func(n int) string {
				if n == 0 {
					return `"result":{"result":{"type":"string","value":"wait"}}`
				}
				return `"result":{"result":{"type":"string","value":"sent"}}`
			},
			"check": func(n int) string {
				if n == 0 {
					return `"result":{"result":{"type":"boolean","value":false}}`
				}
				return `"result":{"result":{"type":"boolean","value":true}}`
			},
			launcher.Close: func(int) string { return `"result":{"closed":true}` },
		},
	}
}

// listen starts the fake launcher; it serves one connection.
func (p *peer) listen() {
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: p.socket, Net: "unix"})
	if err != nil {
		p.t.Error(err)
		return
	}
	go func() {
		defer close(p.done)
		c, err := ln.AcceptUnix()
		_ = ln.Close()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		stop := make(chan struct{})
		defer close(stop)
		w := bufio.NewWriter(c)
		send := func(s string) { _, _ = w.WriteString(s + "\x00") }
		for msg := range launcher.Frames(c, stop) {
			var f got
			if err := json.Unmarshal(msg, &f); err != nil {
				p.t.Errorf("a frame is not JSON: %v", err)
				return
			}
			f.raw = string(msg)
			step := f.Method
			if f.Method == callFunction {
				var cf call
				_ = json.Unmarshal(f.Params, &cf)
				step = "check"
				if cf.FunctionDeclaration == fillPage {
					step = "fill"
				}
			}
			p.mu.Lock()
			p.frames = append(p.frames, f)
			n := p.counts[step]
			p.counts[step]++
			p.mu.Unlock()
			body := p.answer[step](n)
			switch body {
			case leave:
				return
			case silent:
				continue
			}
			id := strconv.FormatInt(f.ID, 10)
			// An event and the late reply to another call come first: the
			// fill must skip both.
			send(`{"method":"Target.targetInfoChanged","params":{"targetInfo":{"targetId":"T1"}}}`)
			send(`{"id":` + strconv.FormatInt(f.ID+1000, 10) + `,"result":{}}`)
			if f.Method == "Target.attachToTarget" {
				send(`{"method":"Target.attachedToTarget","params":{"sessionId":"S1"}}`)
			}
			send(`{"id":` + id + `,` + body + `}`)
			if err := w.Flush(); err != nil {
				return
			}
		}
	}()
}

func (p *peer) got() []got {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.frames)
}

// clock is the fake clock: a poll has passed at once, a bound passes when
// fired.
type clock struct {
	mu     sync.Mutex
	bounds map[time.Duration]chan time.Time
	polls  int
	polled func(n int)
}

func newClock() *clock { return &clock{bounds: map[time.Duration]chan time.Time{}} }

func (c *clock) after(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	if d != poll {
		c.bounds[d] = ch
		c.mu.Unlock()
		return ch
	}
	c.polls++
	n, hook := c.polls, c.polled
	c.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	ch <- time.Time{}
	return ch
}

func (c *clock) fire(d time.Duration) {
	c.mu.Lock()
	ch := c.bounds[d]
	c.mu.Unlock()
	select {
	case ch <- time.Time{}:
	default:
	}
}

func fill(p *peer, clk *clock, success string) Fill {
	return Fill{
		Socket:           p.socket,
		UsernameSelector: userSel,
		PasswordSelector: hiddenSel,
		SubmitSelector:   submitSel,
		SuccessSelector:  success,
		Username:         user,
		Password:         second,
		After:            clk.after,
	}
}

func run(t *testing.T, p *peer, f Fill) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := Run(ctx, f)
	if ctx.Err() != nil {
		t.Fatal("Run did not end: the test's own minute passed")
	}
	select {
	case <-p.done:
	case <-ctx.Done():
		t.Fatal("the fake launcher did not end")
	}
	return err
}

func TestFillPassesSelectorsAndValuesAsData(t *testing.T) {
	p := newPeer(t)
	p.listen()
	clk := newClock()
	if err := run(t, p, fill(p, clk, "")); err != nil {
		t.Fatalf("Run: %v", err)
	}
	frames := p.got()
	var methods []string
	for _, f := range frames {
		methods = append(methods, f.Method)
	}
	want := []string{
		"Target.getTargets", "Target.getTargets", "Target.attachToTarget",
		"Runtime.evaluate", callFunction, "Runtime.evaluate", callFunction,
		"Runtime.evaluate", callFunction, "Runtime.evaluate", callFunction,
		launcher.Close,
	}
	if !slices.Equal(methods, want) {
		t.Fatalf("methods = %q, want %q", methods, want)
	}
	for i, f := range frames {
		if f.ID != int64(i+1) {
			t.Errorf("frame %d id = %d, want %d", i, f.ID, i+1)
		}
		inPage := strings.HasPrefix(f.Method, "Runtime.")
		if inPage != (f.Session == "S1") || (!inPage && f.Session != "") {
			t.Errorf("%s carries session %q", f.Method, f.Session)
		}
		var cf call
		if f.Method == callFunction {
			if err := json.Unmarshal(f.Params, &cf); err != nil {
				t.Fatal(err)
			}
			if cf.ObjectID != "D1" || !cf.ReturnByValue {
				t.Errorf("%s objectId %q returnByValue %v", f.Method, cf.ObjectID, cf.ReturnByValue)
			}
		}
		holds := strings.Contains(f.raw, markerA) || strings.Contains(f.raw, markerB)
		if holds != (cf.FunctionDeclaration == fillPage) {
			t.Errorf("frame %d (%s) holds a value: %v", i, f.Method, holds)
		}
		var args []string
		for _, a := range cf.Arguments {
			args = append(args, a.Value)
		}
		switch cf.FunctionDeclaration {
		case fillPage:
			if w := []string{userSel, hiddenSel, submitSel, user, second}; !slices.Equal(args, w) {
				t.Errorf("fill arguments = %q, want %q", args, w)
			}
		case signedIn:
			if w := []string{hiddenSel, ""}; !slices.Equal(args, w) {
				t.Errorf("check arguments = %q, want %q", args, w)
			}
		case "":
		default:
			t.Errorf("frame %d calls a function that is not one of the two constants", i)
		}
	}
	var attach struct {
		TargetID string `json:"targetId"`
		Flatten  bool   `json:"flatten"`
	}
	if err := json.Unmarshal(frames[2].Params, &attach); err != nil || attach.TargetID != "T1" || !attach.Flatten {
		t.Errorf("attach params = %s", frames[2].Params)
	}
	if e := string(frames[3].Params); e != `{"expression":"document"}` {
		t.Errorf("evaluate params = %s", e)
	}
	if len(frames[11].Params) != 0 {
		t.Errorf("%s carries params %s", launcher.Close, frames[11].Params)
	}
}

func TestSuccessSelectorIsPassed(t *testing.T) {
	p := newPeer(t)
	p.listen()
	if err := run(t, p, fill(p, newClock(), successSel)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, f := range p.got() {
		var cf call
		_ = json.Unmarshal(f.Params, &cf)
		if cf.FunctionDeclaration != signedIn {
			continue
		}
		var args []string
		for _, a := range cf.Arguments {
			args = append(args, a.Value)
		}
		if w := []string{hiddenSel, successSel}; !slices.Equal(args, w) {
			t.Errorf("check arguments = %q, want %q", args, w)
		}
	}
}

func TestFillFailures(t *testing.T) {
	forever := func(body string) func(int) string { return func(int) string { return body } }
	for _, tc := range []struct {
		name string
		set  func(p *peer, clk *clock)
		want string
	}{{
		name: "the launcher refuses to close",
		set: func(p *peer, _ *clock) {
			p.answer[launcher.Close] = forever(`"error":{"code":-32000,"message":"the browser answered after the policy applied"}`)
		},
		want: "the launcher did not close the pipe: the browser answered after the policy applied",
	}, {
		name: "the launcher answers close without closing",
		set:  func(p *peer, _ *clock) { p.answer[launcher.Close] = forever(`"result":{"closed":false}`) },
		want: "the launcher answered Launcher.close without closing the pipe",
	}, {
		name: "the launcher never answers close",
		set: func(p *peer, clk *clock) {
			p.answer[launcher.Close] = func(int) string { clk.fire(CloseBound); return silent }
		},
		want: "the launcher did not answer Launcher.close within 30s",
	}, {
		name: "the page throws",
		set: func(p *peer, _ *clock) {
			p.answer["fill"] = forever(`"result":{"result":{"type":"object"},"exceptionDetails":{"text":"omega-9 SyntaxError"}}`)
		},
		want: "the page threw on the sign-in: a selector is not valid, or names a field that takes no text",
	}, {
		name: "the launcher leaves",
		set:  func(p *peer, _ *clock) { p.answer["fill"] = forever(leave) },
		want: "the launcher closed the socket",
	}, {
		name: "the fields never show",
		set: func(p *peer, clk *clock) {
			p.answer["fill"] = forever(`"result":{"result":{"type":"string","value":"wait"}}`)
			clk.polled = func(n int) {
				if n == 3 {
					clk.fire(Bound)
				}
			}
		},
		want: "the sign-in did not complete within 1m30s: the page did not show the fields of the sign-in",
	}, {
		name: "the page refuses the call, naming a value",
		set: func(p *peer, clk *clock) {
			p.answer["fill"] = forever(`"error":{"code":-32000,"message":"omega-9 alpha-7"}`)
			clk.polled = func(n int) {
				if n == 3 {
					clk.fire(Bound)
				}
			}
		},
		want: "the sign-in did not complete within 1m30s: the page did not show the fields of the sign-in; the browser refused Runtime.callFunctionOn",
	}, {
		name: "the sign-in never succeeds",
		set: func(p *peer, clk *clock) {
			p.answer["check"] = forever(`"result":{"result":{"type":"boolean","value":false}}`)
			clk.polled = func(n int) {
				if n == 4 {
					clk.fire(Bound)
				}
			}
		},
		want: "the sign-in did not complete within 1m30s: the page did not show that the sign-in succeeded",
	}, {
		name: "no page shows",
		set: func(p *peer, clk *clock) {
			p.answer["Target.getTargets"] = forever(`"result":{"targetInfos":[{"targetId":"W1","type":"service_worker"}]}`)
			clk.polled = func(n int) {
				if n == 2 {
					clk.fire(Bound)
				}
			}
		},
		want: "the sign-in did not complete within 1m30s: no page of the browser could be attached",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPeer(t)
			clk := newClock()
			tc.set(p, clk)
			p.listen()
			err := run(t, p, fill(p, clk, ""))
			if err == nil || err.Error() != tc.want {
				t.Fatalf("Run = %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), markerA) || strings.Contains(err.Error(), markerB) {
				t.Errorf("the error holds a value: %v", err)
			}
			closes := 0
			for _, f := range p.got() {
				if f.Method == launcher.Close {
					closes++
				}
			}
			// A failed fill never sends Launcher.close: the launcher sees
			// it leave and ends the browser.
			if want := map[bool]int{true: 1, false: 0}[strings.Contains(tc.name, "close")]; closes != want {
				t.Errorf("the fill sent %s %d times, want %d", launcher.Close, closes, want)
			}
		})
	}
}

func TestFillWaitsForTheSocket(t *testing.T) {
	p := newPeer(t)
	clk := newClock()
	clk.polled = func(n int) {
		if n == 2 {
			p.listen()
		}
	}
	if err := run(t, p, fill(p, clk, "")); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if frames := p.got(); len(frames) == 0 || frames[len(frames)-1].Method != launcher.Close {
		t.Errorf("the fill did not run to %s", launcher.Close)
	}
}

func TestFillGivesUpOnAMissingSocket(t *testing.T) {
	p := newPeer(t)
	clk := newClock()
	clk.polled = func(n int) {
		if n == 2 {
			clk.fire(Bound)
		}
	}
	err := Run(context.Background(), fill(p, clk, ""))
	if err == nil || !strings.HasPrefix(err.Error(), "the sign-in did not complete within 1m30s: the launcher's socket did not accept the fill: ") {
		t.Fatalf("Run = %v", err)
	}
}

func TestValue(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if v, err := Value(write("a", markerA+"\n")); err != nil || v != markerA {
		t.Errorf("Value = %q, %v", v, err)
	}
	if v, err := Value(write("b", second)); err != nil || v != second {
		t.Errorf("Value = %q, %v", v, err)
	}
	for _, tc := range []struct{ path, want string }{
		{write("c", markerB+"\n\n"), "the sign-in value c holds a control character"},
		{write("d", ""), "the sign-in value d is empty"},
		{write("e", "\n"), "the sign-in value e is empty"},
		{write("f", markerB+strings.Repeat("x", MaxValue)), "the sign-in value f is longer than 1024 characters"},
		{write("g", markerB+"\x1b"), "the sign-in value g holds a control character"},
		{filepath.Join(dir, "h"), "read the sign-in value h: "},
	} {
		v, err := Value(tc.path)
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) || v != "" {
			t.Errorf("Value(%s) = %q, %v; want %q", filepath.Base(tc.path), v, err, tc.want)
			continue
		}
		if strings.Contains(err.Error(), markerB) {
			t.Errorf("the error holds the value: %v", err)
		}
	}
}

// The values of the image job's proof page (TestBrowserArgs in the
// controller's kinds package writes the page): keep the two in step.
const (
	proofUser   = `fill-"user"`
	proofSecond = `p'w</b>`
)

// TestProof runs the fill against the real browser in the image job: the
// browser container is up with its /tmp mounted here at /run/browser, and
// ACCESS_FILL_PROOF names the folder of the two value files. The page adds
// #ok once the values are right, so the fill waits for that success selector.
func TestProof(t *testing.T) {
	dir := os.Getenv("ACCESS_FILL_PROOF")
	if dir == "" {
		t.Skip("ACCESS_FILL_PROOF is not set: the image job runs this against the browser")
	}
	u, err := Value(filepath.Join(dir, "username"))
	if err != nil {
		t.Fatal(err)
	}
	pw, err := Value(filepath.Join(dir, "password"))
	if err != nil {
		t.Fatal(err)
	}
	if u != proofUser || pw != proofSecond {
		t.Fatal("the value files are not the proof page's values")
	}
	const socket = "/run/browser/fill/fill.sock"
	start := time.Now()
	err = Run(context.Background(), Fill{
		Socket:           socket,
		UsernameSelector: "#u",
		PasswordSelector: "#p",
		SubmitSelector:   "#s",
		SuccessSelector:  "#ok",
		Username:         u,
		Password:         pw,
	})
	if err != nil {
		t.Fatalf("the fill against the browser: %v", err)
	}
	t.Logf("the fill and the close took %s", time.Since(start))
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the socket is still there: %v", err)
	}
	b, err := os.ReadFile("/run/browser/policies/session.json")
	if err != nil {
		t.Fatal(err)
	}
	var policy struct {
		DeveloperToolsAvailability *int
	}
	if err := json.Unmarshal(b, &policy); err != nil || policy.DeveloperToolsAvailability == nil || *policy.DeveloperToolsAvailability != 2 {
		t.Errorf("the policy after the fill does not hold DeveloperToolsAvailability 2: %v", err)
	}
	c, err := net.DialTimeout("tcp", "127.0.0.1:5900", 10*time.Second)
	if err != nil {
		t.Fatalf("the display does not answer: %v", err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	greeting := make([]byte, 12)
	if _, err := c.Read(greeting); err != nil || !strings.HasPrefix(string(greeting), "RFB ") {
		t.Errorf("the display's greeting = %q, %v", greeting, err)
	}
}

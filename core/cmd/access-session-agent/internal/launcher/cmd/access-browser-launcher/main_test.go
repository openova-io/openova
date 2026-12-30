package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeEnv makes the test binary the browser: its value is the managed
// policy folder the fake reads.
const fakeEnv = "ACCESS_FAKE_BROWSER"

func TestMain(m *testing.M) {
	if managed := os.Getenv(fakeEnv); managed != "" {
		os.Exit(fakeBrowser(managed))
	}
	os.Exit(m.Run())
}

// closed reports whether the managed policy carries DeveloperToolsAvailability=2.
func closed(managed string) bool {
	b, err := os.ReadFile(filepath.Clean(filepath.Join(managed, "session.json")))
	if err != nil {
		return false
	}
	var p map[string]any
	return json.Unmarshal(b, &p) == nil && p["DeveloperToolsAvailability"] == float64(2)
}

// fakeBrowser stands in for the browser. Without --remote-debugging-pipe it
// exits 7 when the policy closes the protocol and 9 otherwise. With it, it
// exits 9 when the policy already closes the protocol at start; else it
// answers the commands on fd 3 on fd 4 until the policy closes the protocol,
// with one page target P whose session S evaluates 1, and is silent then,
// like Chrome 148. It exits 7 on SIGTERM and 8 when its pipe closes.
func fakeBrowser(managed string) int {
	if !slices.Contains(os.Args[1:], "--remote-debugging-pipe") {
		if closed(managed) {
			return 7
		}
		return 9
	}
	if closed(managed) {
		return 9
	}
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	go func() { <-term; os.Exit(7) }()
	in, out := bufio.NewReader(os.NewFile(3, "in")), os.NewFile(4, "out")
	for {
		msg, err := in.ReadBytes(0)
		if err != nil {
			return 8
		}
		if closed(managed) {
			continue
		}
		var m struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(msg[:len(msg)-1], &m) != nil {
			return 9
		}
		var result any = map[string]string{"product": "Fake/1"}
		switch m.Method {
		case "Fake.args":
			result = map[string]any{"args": os.Args[1:], "pid": os.Getpid()}
		case "Target.getTargets":
			result = map[string]any{"targetInfos": []map[string]string{{"targetId": "P", "type": "page"}}}
		case "Target.attachToTarget":
			result = map[string]string{"sessionId": "S"}
		case "Runtime.evaluate":
			result = map[string]any{"result": map[string]any{"type": "number", "value": 1}}
		}
		b, _ := json.Marshal(map[string]any{"id": m.ID, "result": result})
		if _, err := out.Write(append(b, 0)); err != nil {
			return 8
		}
	}
}

// instant is the clock: a wait of up to 1 s passes at once, a longer one
// never.
func instant(d time.Duration) <-chan time.Time {
	c := make(chan time.Time, 1)
	if d <= time.Second {
		c <- time.Time{}
	}
	return c
}

type rig struct {
	policy, managed, socket string
	logs                    bytes.Buffer
	code                    chan int
	listening               chan struct{}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir, err := os.MkdirTemp("", "fill") // short: a socket path has at most 107 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	r := &rig{
		policy:    filepath.Join(dir, "session.json"),
		managed:   filepath.Join(dir, "managed"),
		socket:    filepath.Join(dir, "fill", "fill.sock"),
		code:      make(chan int, 1),
		listening: make(chan struct{}),
	}
	if err := os.WriteFile(r.policy, []byte(`{"DeveloperToolsAvailability":2,"PrintingEnabled":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeEnv, r.managed)
	return r
}

// run runs the launcher with the fake browser and the extra flags.
func (r *rig) run(t *testing.T, flags ...string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := append([]string{"-socket=" + r.socket, "-policy=" + r.policy, "-managed=" + r.managed}, flags...)
	args = append(args, exe, "--kiosk", "https://portal.example/")
	go func() { r.code <- run(args, &r.logs, instant, func() { close(r.listening) }) }()
}

func (r *rig) exit(t *testing.T) int {
	t.Helper()
	select {
	case c := <-r.code:
		return c
	case <-time.After(30 * time.Second): // a safety bound only
		t.Fatal("the launcher did not end")
		return 0
	}
}

func (r *rig) dial(t *testing.T) (net.Conn, *bufio.Reader) {
	t.Helper()
	select {
	case <-r.listening:
	case <-time.After(30 * time.Second): // a safety bound only
		t.Fatal("the launcher did not listen")
	}
	c, err := net.Dial("unix", r.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, bufio.NewReader(c)
}

func send(t *testing.T, c net.Conn, br *bufio.Reader, msg string) map[string]json.RawMessage {
	t.Helper()
	if _, err := io.WriteString(c, msg+"\x00"); err != nil {
		t.Fatal(err)
	}
	b, err := br.ReadBytes(0)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b[:len(b)-1], &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestFillThenTheBrowserRunsOnWithThePipeClosed(t *testing.T) {
	r := newRig(t)
	r.run(t, "-fill")
	c, br := r.dial(t)
	value, _ := json.Marshal(`pa"ss'</script><script>alert(1)</script>`)
	m := send(t, c, br, `{"id":1,"method":"Fake.args","params":{"value":`+string(value)+`}}`)
	var res struct {
		Args []string `json:"args"`
		Pid  int      `json:"pid"`
	}
	if err := json.Unmarshal(m["result"], &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Args) < 3 || res.Args[0] != "--kiosk" || res.Args[len(res.Args)-1] != "--remote-debugging-pipe" {
		t.Fatalf("browser arguments %q: want the Plan's, then --remote-debugging-pipe", res.Args)
	}
	if _, err := net.Dial("unix", r.socket); err == nil {
		t.Fatal("a second connection was accepted")
	}
	if closed(r.managed) {
		t.Fatal("the policy closed the protocol during the fill")
	}
	m = send(t, c, br, `{"id":2,"method":"Launcher.close"}`)
	if string(m["result"]) != `{"closed":true}` {
		t.Fatalf("Close: %s", m["error"])
	}
	if !closed(r.managed) {
		t.Fatal("the policy does not close the protocol after the fill")
	}
	if _, err := os.Lstat(r.socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket is still there: %v", err)
	}
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("the connection stays open: %v", err)
	}
	// The browser lives on with its pipe open: it ends only when stopped.
	if err := syscall.Kill(res.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := r.exit(t); code != 7 {
		t.Fatalf("exit %d, want the browser's 7 (8: its pipe was closed); logs:\n%s", code, r.logs.String())
	}
	if strings.Contains(r.logs.String(), "alert(1)") || strings.Contains(r.logs.String(), "Fake.args") {
		t.Fatalf("the logs carry the fill's value:\n%s", r.logs.String())
	}
	if !strings.Contains(r.logs.String(), "attach=unanswered") || !strings.Contains(r.logs.String(), "the page is unreachable") {
		t.Fatalf("the logs do not show the page probe:\n%s", r.logs.String())
	}
}

func TestNoFillStartsTheBrowserClosed(t *testing.T) {
	r := newRig(t)
	r.run(t)
	if code := r.exit(t); code != 7 {
		t.Fatalf("exit %d, want 7: the browser starts with the protocol closed and no pipe", code)
	}
	if _, err := os.Lstat(filepath.Dir(r.socket)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a socket folder exists without a fill: %v", err)
	}
}

func TestFillThatLeavesEndsTheBrowser(t *testing.T) {
	r := newRig(t)
	r.run(t, "-fill")
	c, _ := r.dial(t)
	_ = c.Close()
	if code := r.exit(t); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(r.logs.String(), "left before Launcher.close") {
		t.Fatalf("logs:\n%s", r.logs.String())
	}
	if !closed(r.managed) {
		t.Fatal("the policy does not close the protocol")
	}
}

func TestUsage(t *testing.T) {
	r := newRig(t)
	for _, args := range [][]string{
		{"-policy=" + r.policy, "-managed=" + r.managed},
		{"-policy=" + r.policy, "-managed=" + r.managed, "chromium"},
		{"-policy=" + r.policy, "-managed=" + r.managed, "-fill", "/usr/lib/chromium/chromium"},
		{"-managed=" + r.managed, "/usr/lib/chromium/chromium"},
		{"-unknown", "/usr/lib/chromium/chromium"},
	} {
		var logs bytes.Buffer
		if code := run(args, &logs, instant, func() {}); code != 2 {
			t.Errorf("%q: exit %d, want 2", args, code)
		}
	}
	var logs bytes.Buffer
	missing := []string{"-policy=" + filepath.Join(r.managed, "none.json"), "-managed=" + r.managed, "/usr/lib/chromium/chromium"}
	if code := run(missing, &logs, instant, func() {}); code != 1 || !strings.Contains(logs.String(), "not started") {
		t.Errorf("a missing policy: exit %d, logs %s; want 1, not started", code, logs.String())
	}
}

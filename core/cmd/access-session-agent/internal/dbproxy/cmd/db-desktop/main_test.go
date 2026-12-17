package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestMain runs the test binary as a fake server or client when DESKTOP_FAKE
// is set: run starts the binary itself, with the role as its first argument.
func TestMain(m *testing.M) {
	if os.Getenv("DESKTOP_FAKE") != "" {
		os.Exit(fake(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fake plays one role and prints what it does, prefixed by "server:" or
// "client:", to its output, which run writes to its logs. It prints "up" once
// it handles signals (and listens, for the roles that listen).
func fake(args []string) int {
	role := args[0]
	name := strings.SplitN(role, "-", 2)[0] + ":"
	sig := make(chan os.Signal, 1)
	if role == "server-stubborn" {
		signal.Ignore(syscall.SIGTERM)
	} else {
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	}
	var ln net.Listener
	if len(args) > 1 {
		var err error
		if ln, err = net.Listen("tcp", args[1]); err != nil {
			fmt.Println(name, err)
			return 9
		}
	}
	fmt.Println(name, "up")
	switch role {
	case "server-die":
		return 3
	case "client-exit":
		return 4
	case "server-once":
		c, err := ln.Accept()
		if err == nil {
			_ = c.Close()
		}
		return 5
	case "server-stubborn":
		for {
			c, err := ln.Accept()
			if err != nil {
				return 6
			}
			_ = c.Close()
		}
	}
	select {
	case s := <-sig:
		fmt.Println(name, "got", s)
		return 0
	case <-time.After(2 * time.Minute):
		// a run that never stops this side leaves no process behind
		return 7
	}
}

// logs is what run writes, shared by the children's output.
type logs struct {
	mu      sync.Mutex
	changed *sync.Cond
	b       strings.Builder
}

func newLogs() *logs {
	l := &logs{}
	l.changed = sync.NewCond(&l.mu)
	return l
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	defer l.changed.Broadcast()
	return l.b.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// await returns once s has been written.
func (l *logs) await(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for !strings.Contains(l.b.String(), s) {
		l.changed.Wait()
	}
}

// gate passes on what is written to logs, but holds back a write that holds
// trigger until the logs hold await.
type gate struct {
	*logs
	trigger, await string
}

func (g gate) Write(p []byte) (int, error) {
	if strings.Contains(string(p), g.trigger) {
		g.logs.await(g.await)
	}
	return g.logs.Write(p)
}

// free is n distinct addresses on the loopback that nothing listens on.
func free(t *testing.T, n int) []string {
	var addrs []string
	for range n {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		addrs = append(addrs, ln.Addr().String())
	}
	return addrs
}

// closed fails the test when something still accepts on addr.
func closed(t *testing.T, side, addr string) {
	t.Helper()
	if c, err := net.Dial("tcp", addr); err == nil {
		_ = c.Close()
		t.Errorf("the %s still accepts on %s after the command ended", side, addr)
	}
}

// clock fires at once for the durations named, and never for any other.
func clock(fire ...time.Duration) func(time.Duration) <-chan time.Time {
	now := make(chan time.Time)
	close(now)
	return func(d time.Duration) <-chan time.Time {
		if slices.Contains(fire, d) {
			return now
		}
		return nil
	}
}

type rig struct {
	t      *testing.T
	logs   *logs
	exe    string
	serve  string
	client string
	sig    chan os.Signal
	held   net.Addr
	dials  int
}

func newRig(t *testing.T) *rig {
	t.Setenv("DESKTOP_FAKE", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	addrs := free(t, 2)
	return &rig{t: t, logs: newLogs(), exe: exe, serve: addrs[0], client: addrs[1], sig: make(chan os.Signal, 1)}
}

// args runs the test binary as both sides, with no -wait, so the default
// holds; a server that listens is given the address -serve names, and a
// client that listens an address of its own.
func (r *rig) args(server, client string) []string {
	side := func(role string) []string {
		switch role {
		case "server-serve", "server-once", "server-stubborn":
			return []string{r.exe, role, r.serve}
		case "client-serve":
			return []string{r.exe, role, r.client}
		}
		return []string{r.exe, role}
	}
	args := append([]string{"-serve=" + r.serve}, side(server)...)
	return append(append(args, separator), side(client)...)
}

// env dials after the server is up; it fails the first two dials, so that
// run must try again after a pause. listening runs on with the address held.
func (r *rig) env(after func(time.Duration) <-chan time.Time, listening func(net.Addr)) env {
	return env{
		logs:  r.logs,
		sig:   r.sig,
		after: after,
		dial: func(addr string) (net.Conn, error) {
			r.logs.await("server: up")
			if r.dials++; r.dials < 3 {
				return nil, errors.New("not yet")
			}
			return net.Dial("tcp", addr)
		},
		hold: "127.0.0.1:0",
		listening: func(a net.Addr) {
			r.held = a
			if listening != nil {
				listening(a)
			}
		},
	}
}

func (r *rig) want(code, got int, has []string, hasNot []string) {
	r.t.Helper()
	out := r.logs.String()
	if got != code {
		r.t.Errorf("exit %d, want %d; logs:\n%s", got, code, out)
	}
	for _, s := range has {
		if !strings.Contains(out, s) {
			r.t.Errorf("the logs lack %q:\n%s", s, out)
		}
	}
	for _, s := range hasNot {
		if strings.Contains(out, s) {
			r.t.Errorf("the logs hold %q:\n%s", s, out)
		}
	}
}

func TestRefusesItsUsage(t *testing.T) {
	cases := map[string][]string{
		"no -serve":                {"/bin/server", ":::", "/bin/client"},
		"-serve with no port":      {"-serve=127.0.0.1", "/bin/server", ":::", "/bin/client"},
		"-serve with no host":      {"-serve=:6434", "/bin/server", ":::", "/bin/client"},
		"a -wait of zero":          {"-serve=127.0.0.1:6434", "-wait=0s", "/bin/server", ":::", "/bin/client"},
		"an unknown flag":          {"-serve=127.0.0.1:6434", "-x", "/bin/server", ":::", "/bin/client"},
		"no separator":             {"-serve=127.0.0.1:6434", "/bin/server", "/bin/client"},
		"no server":                {"-serve=127.0.0.1:6434", ":::", "/bin/client"},
		"no client":                {"-serve=127.0.0.1:6434", "/bin/server", ":::"},
		"a server by its own name": {"-serve=127.0.0.1:6434", "server", ":::", "/bin/client"},
		"a client by its own name": {"-serve=127.0.0.1:6434", "/bin/server", ":::", "client"},
	}
	for name, args := range cases {
		out := newLogs()
		e := env{logs: out, after: clock(), dial: func(string) (net.Conn, error) {
			t.Errorf("%s: dialled", name)
			return nil, errors.New("no")
		}}
		if got := run(args, e); got != 2 || !strings.Contains(out.String(), "usage: access-db-desktop") {
			t.Errorf("%s: exit %d, logs %q", name, got, out.String())
		}
	}
}

func TestServerThatEndsBeforeItListensStartsNothingElse(t *testing.T) {
	r := newRig(t)
	got := run(r.args("server-die", "client-wait"), r.env(clock(pause), nil))
	r.want(1, got, []string{"ended before it accepted"}, []string{"client:"})
	if r.held != nil {
		t.Errorf("held %v before the server listened", r.held)
	}
}

func TestServerThatCannotStartStartsNothingElse(t *testing.T) {
	r := newRig(t)
	args := r.args("server-serve", "client-wait")
	args[1] = "/nonexistent/server"
	got := run(args, r.env(clock(), nil))
	r.want(1, got, []string{"the server:"}, []string{"client:"})
	if r.dials != 0 || r.held != nil {
		t.Errorf("dialled %d times and held %v with no server", r.dials, r.held)
	}
}

// The args name no -wait: the deadline is the default, a minute.
func TestServerThatNeverListensIsStoppedAtTheDeadline(t *testing.T) {
	r := newRig(t)
	args := r.args("server-silent", "client-wait")
	if c, err := parse(args); err != nil || c.wait != time.Minute {
		t.Fatalf("with no -wait the deadline is %v (%v), want %v", c.wait, err, time.Minute)
	}
	got := run(args, r.env(clock(time.Minute), nil))
	r.want(1, got, []string{"did not accept", "server: got terminated"}, []string{"client:"})
	if r.held != nil {
		t.Errorf("held %v before the server listened", r.held)
	}
}

func TestSignalWhileWaitingStopsTheServer(t *testing.T) {
	r := newRig(t)
	r.sig <- syscall.SIGINT
	got := run(r.args("server-silent", "client-wait"), r.env(clock(), nil))
	r.want(0, got, []string{"server: got interrupt"}, []string{"client:"})
}

func TestReadyStartsTheClientHoldsAndPassesASignalToBoth(t *testing.T) {
	r := newRig(t)
	var conn net.Conn
	got := run(r.args("server-serve", "client-wait"), r.env(clock(pause), func(a net.Addr) {
		var err error
		if conn, err = net.Dial("tcp", a.String()); err != nil {
			t.Errorf("the tool port does not accept: %v", err)
		}
		r.logs.await("client: up")
		r.sig <- syscall.SIGHUP
	}))
	r.want(0, got, []string{"server: got hangup", "client: got hangup"}, nil)
	if r.dials < 3 {
		t.Errorf("dialled %d times, want a try after each failure", r.dials)
	}
	if conn == nil {
		t.Fatal("the tool port was never held")
	}
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("the held connection is not closed when the command ends: %v", err)
	}
}

func TestClientThatEndsStopsTheServer(t *testing.T) {
	r := newRig(t)
	got := run(r.args("server-serve", "client-exit"), r.env(clock(pause), nil))
	r.want(4, got, []string{"client ended", "server: got terminated"}, nil)
	if r.held == nil {
		t.Error("the tool port was never held")
	}
}

func TestServerThatEndsStopsTheClient(t *testing.T) {
	r := newRig(t)
	got := run(r.args("server-once", "client-wait"), r.env(clock(pause), func(net.Addr) {
		r.logs.await("client: up")
	}))
	r.want(5, got, []string{"server ended", "client: got terminated"}, nil)
}

func TestServerThatIgnoresTheSignalIsKilledAfterTheGrace(t *testing.T) {
	r := newRig(t)
	got := run(r.args("server-stubborn", "client-exit"), r.env(clock(pause, grace), nil))
	r.want(4, got, []string{"client ended"}, nil)
	closed(t, "server", r.serve)
}

func TestClientThatCannotStartStopsTheServer(t *testing.T) {
	r := newRig(t)
	args := r.args("server-serve", "client-wait")
	args[len(args)-2] = "/nonexistent/client"
	got := run(args, r.env(clock(pause), nil))
	r.want(1, got, []string{"the client:", "server: got terminated"}, nil)
	if r.held != nil {
		t.Errorf("held %v with no client", r.held)
	}
}

func TestToolPortTakenStopsBoth(t *testing.T) {
	r := newRig(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	e := r.env(clock(pause), nil)
	e.hold = taken.Addr().String()
	// run reports the taken port before it stops both; that report waits
	// until the client is up, so the client answers the signal it is sent.
	e.logs = gate{logs: r.logs, trigger: "address already in use", await: "client: up"}
	got := run(r.args("server-serve", "client-serve"), e)
	r.want(1, got, []string{"address already in use", "server: got terminated", "client: got terminated"}, nil)
	closed(t, "server", r.serve)
	closed(t, "client", r.client)
}

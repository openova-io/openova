// Command access-db-desktop is the client xinit runs in the tool container of
// a database session whose target names the tool desktop (ACC-213). It starts
// a server, the graphical database client, which connects to the session's
// pooler on the loopback before it listens; waits until the server accepts on
// -serve; starts a client, the browser that shows the server; and only then
// holds dbproxy.ListenAddr:ToolPort as the command hold does for psql, so the
// session agent's bounded wait for the tool covers the start of both. A signal
// goes to both. When one ends, the other is stopped, and the command exits
// with the status of the one that ended.
//
//	access-db-desktop -serve=HOST:PORT [-wait=DURATION] /SERVER [ARGUMENT...] ::: /CLIENT [ARGUMENT...]
//
// The sides are separated by ::: because xinit takes -- for its own.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/dbproxy"
)

const separator = ":::"

const usage = "usage: access-db-desktop -serve=HOST:PORT [-wait=DURATION] /SERVER [ARGUMENT...] ::: /CLIENT [ARGUMENT...]"

const (
	// pause is the time between two tries to reach the server.
	pause = 100 * time.Millisecond
	// grace is the time a process has to end after a signal before it is killed.
	grace = 5 * time.Second
)

// env is what run reads from outside the arguments.
type env struct {
	logs      io.Writer
	sig       <-chan os.Signal
	after     func(time.Duration) <-chan time.Time
	dial      func(addr string) (net.Conn, error)
	hold      string
	listening func(net.Addr)
}

func main() {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	os.Exit(run(os.Args[1:], env{
		logs:  os.Stderr,
		sig:   sig,
		after: time.After,
		dial: func(addr string) (net.Conn, error) {
			return net.DialTimeout("tcp", addr, time.Second)
		},
		hold:      net.JoinHostPort(dbproxy.ListenAddr, dbproxy.ToolPort),
		listening: func(net.Addr) {},
	}))
}

type config struct {
	serve  string
	wait   time.Duration
	server []string
	client []string
}

func parse(args []string) (config, error) {
	var c config
	fs := flag.NewFlagSet("access-db-desktop", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.serve, "serve", "", "the address the server listens on")
	fs.DurationVar(&c.wait, "wait", time.Minute, "the longest time the server has to listen")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if host, port, err := net.SplitHostPort(c.serve); err != nil || host == "" || port == "" {
		return c, errors.New("-serve names the host and port the server listens on")
	}
	if c.wait <= 0 {
		return c, errors.New("-wait is a positive duration")
	}
	rest := fs.Args()
	i := slices.Index(rest, separator)
	if i < 0 {
		return c, errors.New("no " + separator + " separates the server from the client")
	}
	c.server, c.client = rest[:i], rest[i+1:]
	for _, side := range [][]string{c.server, c.client} {
		if len(side) == 0 || !filepath.IsAbs(side[0]) {
			return c, errors.New("the server and the client are each a program named by its absolute path")
		}
	}
	return c, nil
}

func run(args []string, e env) int {
	c, err := parse(args)
	if err != nil {
		_, _ = fmt.Fprintf(e.logs, "access-db-desktop: %v\n%s\n", err, usage)
		return 2
	}
	server, err := start(c.server, e.logs)
	if err != nil {
		_, _ = fmt.Fprintf(e.logs, "access-db-desktop: the server: %v\n", err)
		return 1
	}
	if code, ok := ready(c, server, e); !ok {
		return code
	}
	client, err := start(c.client, e.logs)
	if err != nil {
		_, _ = fmt.Fprintf(e.logs, "access-db-desktop: the client: %v\n", err)
		stop(syscall.SIGTERM, e.after, server)
		return 1
	}
	ln, err := net.Listen("tcp", e.hold)
	if err != nil {
		_, _ = fmt.Fprintf(e.logs, "access-db-desktop: %v\n", err)
		stop(syscall.SIGTERM, e.after, server, client)
		return 1
	}
	release := hold(ln)
	defer release()
	e.listening(ln.Addr())
	select {
	case s := <-e.sig:
		_, _ = fmt.Fprintf(e.logs, "access-db-desktop: %v, stopping the server and the client\n", s)
		stop(s, e.after, server, client)
		return 0
	case <-server.done:
		_, _ = fmt.Fprintf(e.logs, "access-db-desktop: the server ended: %v\n", server.err)
		stop(syscall.SIGTERM, e.after, client)
		return code(server.err)
	case <-client.done:
		_, _ = fmt.Fprintf(e.logs, "access-db-desktop: the client ended: %v\n", client.err)
		stop(syscall.SIGTERM, e.after, server)
		return code(client.err)
	}
}

// ready waits until the server accepts on c.serve. When the server ends
// first, c.wait passes or a signal comes, it reports false with the status
// to exit with, and the server has ended.
func ready(c config, server *proc, e env) (int, bool) {
	deadline := e.after(c.wait)
	for {
		if conn, err := e.dial(c.serve); err == nil {
			_ = conn.Close()
			return 0, true
		}
		select {
		case <-server.done:
			_, _ = fmt.Fprintf(e.logs, "access-db-desktop: the server ended before it accepted on %s: %v\n", c.serve, server.err)
			return 1, false
		case <-deadline:
			_, _ = fmt.Fprintf(e.logs, "access-db-desktop: the server did not accept on %s within %v\n", c.serve, c.wait)
			stop(syscall.SIGTERM, e.after, server)
			return 1, false
		case s := <-e.sig:
			_, _ = fmt.Fprintf(e.logs, "access-db-desktop: %v, stopping the server\n", s)
			stop(s, e.after, server)
			return 0, false
		case <-e.after(pause):
		}
	}
}

type proc struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func start(argv []string, logs io.Writer) (*proc, error) {
	cmd := exec.Command(argv[0], argv[1:]...) // #nosec G204 -- the server or the client of the Plan's argument list
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &proc{cmd: cmd, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// stop sends s to each process and waits for them to end; those that have
// not ended grace after are killed.
func stop(s os.Signal, after func(time.Duration) <-chan time.Time, ps ...*proc) {
	for _, p := range ps {
		_ = p.cmd.Process.Signal(s)
	}
	deadline := after(grace)
	for _, p := range ps {
		select {
		case <-p.done:
		case <-deadline:
			for _, q := range ps {
				_ = q.cmd.Process.Kill()
			}
			<-p.done
		}
	}
}

// code is the status a process ended with; one that a signal ended, or that
// did not run, counts as 1.
func code(err error) int {
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		return exit.ExitCode()
	default:
		return 1
	}
}

// hold accepts on ln and keeps each connection until its peer closes it. The
// function it returns closes ln and every connection it holds.
func hold(ln net.Listener) func() {
	var mu sync.Mutex
	conns := map[net.Conn]struct{}{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns[c] = struct{}{}
			mu.Unlock()
			go func() {
				_, _ = io.Copy(io.Discard, c)
				mu.Lock()
				delete(conns, c)
				mu.Unlock()
				_ = c.Close()
			}()
		}
	}()
	return func() {
		_ = ln.Close()
		<-done
		mu.Lock()
		defer mu.Unlock()
		for c := range conns {
			_ = c.Close()
		}
	}
}

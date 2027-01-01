package natstest

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"
)

// anyPort asks the server to take a free port itself.
const anyPort = -1

// startLimit is the longest wait for a server that neither gets ready nor ends.
const startLimit = time.Minute

var listensOn = regexp.MustCompile(`Listening for client connections on 127\.0\.0\.1:(\d+)`)

// Server is one server of the chart's version, run by a test on 127.0.0.1. Its
// methods are called by one goroutine at a time.
type Server struct {
	URL string // the same after a Restart

	bin, store string
	config     string   // the file given with -c, empty without one
	env        []string // added to the environment of the test for the server
	port       int
	log        *serverLog
	cmd        *exec.Cmd
	ended      chan struct{} // closed when the process has ended
	hold       int           // the socket that keeps the port while no server runs, -1 without
}

// Start runs a server and returns once it is ready for connections; it is
// killed at the end of the test. With a store it runs JetStream in that folder.
//
// The server takes its port itself and names it in its log. A port that the
// test takes and gives back for the server can be another program's by the
// time the server listens. A start that fails ends the test with the output of
// the server.
func Start(t testing.TB, store string) *Server {
	t.Helper()
	s := &Server{bin: Binary(t), store: store, hold: -1}
	t.Cleanup(s.end)
	if err := s.start(anyPort); err != nil {
		t.Fatal(err)
	}
	return s
}

// StartConfig runs a server as Start does, with a configuration file and
// variables (NAME=value) that the file reads. A Restart gives it both again.
func StartConfig(t testing.TB, store, config string, env ...string) *Server {
	t.Helper()
	s := &Server{bin: Binary(t), store: store, hold: -1, config: config, env: env}
	t.Cleanup(s.end)
	if err := s.start(anyPort); err != nil {
		t.Fatal(err)
	}
	return s
}

// Reload lets the running server read its configuration file again.
func (s *Server) Reload() error { return s.cmd.Process.Signal(syscall.SIGHUP) }

// Kill ends the server as a crash does. Its port stays taken for Restart, and
// refuses connections until then.
func (s *Server) Kill() { s.halt(syscall.SIGKILL) }

// Stop lets the server end by itself: it writes the state of its streams and
// consumers. The port stays taken as after Kill.
func (s *Server) Stop() { s.halt(syscall.SIGTERM) }

// Restart kills the server if it runs, and starts it again on its port and its
// store. It returns once the server is ready for connections.
func (s *Server) Restart(t testing.TB) {
	t.Helper()
	s.Kill()
	if err := s.start(s.port); err != nil {
		t.Fatal(err)
	}
	s.release()
}

func (s *Server) start(port int) error {
	args := []string{s.bin, "-a", "127.0.0.1", "-p", strconv.Itoa(port)}
	if s.store != "" {
		args = append(args, "-js", "-sd", s.store)
	}
	if s.config != "" {
		args = append(args, "-c", s.config)
	}
	log := &serverLog{ready: make(chan struct{})}
	cmd := &exec.Cmd{Path: s.bin, Args: args, Stdout: log, Stderr: log}
	if len(s.env) > 0 {
		cmd.Env = append(os.Environ(), s.env...)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start the NATS server: %w", err)
	}
	ended := make(chan struct{})
	go func() { _ = cmd.Wait(); close(ended) }()
	s.log, s.cmd, s.ended = log, cmd, ended
	select {
	case <-log.ready:
	case <-ended:
		return fmt.Errorf("the NATS server ended before it was ready: %s; its output:\n%s", cmd.ProcessState, log)
	case <-time.After(startLimit):
		return fmt.Errorf("the NATS server was not ready within %s; its output:\n%s", startLimit, log)
	}
	m := listensOn.FindStringSubmatch(log.String())
	if m == nil {
		return fmt.Errorf("the NATS server is ready and names no port; its output:\n%s", log)
	}
	var err error
	if s.port, err = strconv.Atoi(m[1]); err != nil {
		return err
	}
	s.URL = "nats://127.0.0.1:" + m[1]
	return nil
}

func (s *Server) halt(sig syscall.Signal) {
	if s.cmd == nil {
		return
	}
	_ = s.cmd.Process.Signal(sig)
	<-s.ended
	if s.hold < 0 && s.port != 0 {
		s.hold, _ = holdPort(s.port) // without it Restart still says who failed, and why
	}
}

func (s *Server) end() {
	s.Kill()
	s.release()
}

func (s *Server) release() {
	if s.hold >= 0 {
		_ = syscall.Close(s.hold)
		s.hold = -1
	}
}

// holdPort binds a socket to the port and does not listen on it. The system
// then gives the port to nobody who asks for a free one, and a server that asks
// for this very port still gets it: both sockets allow the reuse of the address
// and only one of them listens.
func holdPort(port int) (int, error) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		return -1, err
	}
	syscall.CloseOnExec(fd)
	err = errors.Join(
		syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1),
		syscall.Bind(fd, &syscall.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}),
	)
	if err != nil {
		_ = syscall.Close(fd)
		return -1, err
	}
	return fd, nil
}

// serverLog keeps the output of a server and closes ready at the line that the
// server writes once it accepts connections.
type serverLog struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	once  sync.Once
	ready chan struct{}
}

func (l *serverLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.buf.Write(p)
	if bytes.Contains(l.buf.Bytes(), []byte("Server is ready")) {
		l.once.Do(func() { close(l.ready) })
	}
	return n, err
}

func (l *serverLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

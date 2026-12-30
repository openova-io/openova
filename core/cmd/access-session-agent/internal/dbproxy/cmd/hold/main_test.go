package main

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/dbproxy"
)

// TestMain runs main when the test starts the test binary with HOLD_MAIN=1.
func TestMain(m *testing.M) {
	if os.Getenv("HOLD_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// open reports whether c is still open: a read that waits d times out.
func open(t *testing.T, c net.Conn, d time.Duration) bool {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(d))
	_, err := c.Read(make([]byte, 1))
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// closed waits up to 10s for c to read the end of the stream.
func closed(t *testing.T, c net.Conn) error {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, err := c.Read(make([]byte, 1))
	return err
}

// TestHoldKeepsEveryConnectionUntilStop runs hold in the process: it keeps
// every connection open until the stop signal, then closes them and stops
// accepting.
func TestHoldKeepsEveryConnectionUntilStop(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan os.Signal, 1)
	done := make(chan struct{})
	go func() { hold(ln, stop); close(done) }()

	first, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	gone, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = gone.Close() // a peer that leaves does not end hold
	if !open(t, first, 300*time.Millisecond) {
		t.Fatal("hold closed a connection before stop")
	}
	stop <- syscall.SIGTERM
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("hold did not return within 10s of stop")
	}
	if err := closed(t, first); !errors.Is(err, io.EOF) {
		t.Errorf("read after stop = %v; want io.EOF, the connection closed by hold", err)
	}
	if c, err := net.Dial("tcp", ln.Addr().String()); err == nil {
		_ = c.Close()
		t.Error("hold still accepts after stop")
	}
}

func TestHoldRunsUntilSIGTERMAndExitsZero(t *testing.T) {
	addr := net.JoinHostPort(dbproxy.ListenAddr, dbproxy.ToolPort)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^$") // #nosec G204 -- the test binary itself, run as hold
			cmd.Env = append(os.Environ(), "HOLD_MAIN=1")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			var c net.Conn
			for deadline := time.Now().Add(10 * time.Second); c == nil; time.Sleep(50 * time.Millisecond) {
				var err error
				if c, err = net.Dial("tcp", addr); err != nil && time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					t.Fatalf("hold does not accept on %s: %v", addr, err)
				}
			}
			defer func() { _ = c.Close() }()
			select {
			case err := <-done:
				t.Fatalf("hold ended before a signal: %v", err)
			case <-time.After(time.Second):
			}
			if !open(t, c, 300*time.Millisecond) {
				t.Fatal("hold closed the connection before a signal")
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			if err := closed(t, c); !errors.Is(err, io.EOF) {
				t.Errorf("read after %s = %v; want io.EOF", sig, err)
			}
			select {
			case err := <-done:
				var exit *exec.ExitError
				if errors.As(err, &exit) {
					t.Errorf("hold ended with %v (exit code %d) after %s; want exit code 0", err, exit.ExitCode(), sig)
				} else if err != nil {
					t.Errorf("wait for hold: %v", err)
				}
			case <-time.After(20 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("hold did not end within 20s of %s", sig)
			}
		})
	}
}

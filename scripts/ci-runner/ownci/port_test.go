package main

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"syscall"
	"testing"
)

func portOf(t *testing.T, args []string) int {
	t.Helper()
	for i, a := range args {
		if a == "--artifact-server-port" && i+1 < len(args) {
			p, err := strconv.Atoi(args[i+1])
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
	}
	t.Fatalf("no --artifact-server-port in %q", args)
	return 0
}

// plainBind binds 127.0.0.1:port without SO_REUSEADDR, as a program that picked the same number
// would: it must fail while the port is reserved.
func plainBind(port int) error {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(fd) }()
	return syscall.Bind(fd, &syscall.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}})
}

// 20 December, pull request 11137, ci-runner-1: foundation-gate's act failed twice in one second
// with "listen tcp 127.0.0.1:39328: bind: address already in use": the scripts had picked 39328
// (34700 + (pid % 50) * 100 + 28) and found nothing listening there, and something had the port
// when act bound it. Two runs start at once: each gets a port of its own from the kernel, held
// until act ends; in the time before act binds, neither another program's bind nor the kernel's
// choice for a listener of port 0 (act's cache server) gets it; then act's artifact server binds it.
func TestTwoRunsAtOnceGetArtifactPortsNobodyElseHas(t *testing.T) {
	act := []string{"act", "pull_request", "--artifact-server-addr", "127.0.0.1", "--artifact-server-port", "0", "--cache-server-addr", "127.0.0.1"}
	type run struct {
		args    []string
		release func()
		err     error
	}
	runs := make([]run, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range runs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			args, _, release, err := reserveArtifactPort(act)
			runs[i] = run{args, release, err}
		}(i)
	}
	close(start)
	wg.Wait()
	ports := map[int]bool{}
	for i, r := range runs {
		if r.err != nil {
			t.Fatalf("run %d: %v", i, r.err)
		}
		defer r.release()
		p := portOf(t, r.args)
		if p == 0 || ports[p] {
			t.Fatalf("run %d got the port %d (the ports so far: %v)", i, p, ports)
		}
		ports[p] = true
	}
	// The time before act binds: another program that binds the number fails, and 300 listeners
	// of port 0 never get it.
	for p := range ports {
		if err := plainBind(p); !errors.Is(err, syscall.EADDRINUSE) {
			t.Errorf("another program bound the port %d of a run before its act did: %v", p, err)
		}
	}
	var others []net.Listener
	for k := 0; k < 300; k++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		others = append(others, l)
		if ports[l.Addr().(*net.TCPAddr).Port] {
			t.Errorf("the kernel gave a listener of port 0 the reserved port %s", l.Addr())
		}
	}
	for _, l := range others {
		_ = l.Close()
	}
	// act's artifact server binds its port (Go's listener, as act's is).
	for p := range ports {
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			t.Fatalf("act's artifact server could not bind its reserved port %d: %v", p, err)
		}
		_ = l.Close()
	}
}

func TestACommandLineWithoutPortZeroStaysAsItIs(t *testing.T) {
	in := []string{"act", "--artifact-server-port", "34601"}
	out, port, release, err := reserveArtifactPort(in)
	defer release()
	if err != nil || port != 0 || fmt.Sprint(out) != fmt.Sprint(in) {
		t.Fatalf("%q %d %v", out, port, err)
	}
	out, port, release2, err := reserveArtifactPort([]string{"act", "--artifact-server-port=0"})
	defer release2()
	if err != nil || port == 0 || out[1] != "--artifact-server-port="+strconv.Itoa(port) {
		t.Fatalf("the = form: %q %d %v", out, port, err)
	}
}

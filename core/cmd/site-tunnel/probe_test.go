package main

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestDialProbeReachesAListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	accepted := make(chan struct{}, 1)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
			accepted <- struct{}{}
		}
	}()

	if err := dialProbe(2*time.Second)(context.Background(), ln.Addr().String()); err != nil {
		t.Fatalf("probe of a listening port: %v", err)
	}
	// The connection is accepted before the dial returns; the test's own
	// timeout ends a run where it never is.
	<-accepted
}

func TestDialProbeFailsOnAClosedPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if err := dialProbe(2*time.Second)(context.Background(), addr); err == nil {
		t.Fatal("a probe of a closed port succeeded")
	}
}

func TestDialProbeStopsWithItsContext(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := dialProbe(2*time.Second)(ctx, ln.Addr().String()); err == nil {
		t.Fatal("a probe with a cancelled context succeeded")
	}
}

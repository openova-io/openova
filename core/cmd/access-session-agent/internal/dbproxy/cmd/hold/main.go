// Command hold is the process of the tool container of a session of kind
// database (ADR-0033, ACC-132): it keeps the container running until the
// kubelet stops it with SIGTERM or SIGINT, and then exits 0. While it runs it
// accepts on the loopback port dbproxy.ToolPort and keeps every connection
// open, sending nothing: the agent holds one to know that the container runs,
// and its closing tells the agent that the container ended. guacd execs psql
// beside it (exec-command /usr/bin/psql,
// core/controllers/access/internal/kinds/database.go); the image has no shell.
package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/dbproxy"
)

func main() {
	ln, err := net.Listen("tcp", net.JoinHostPort(dbproxy.ListenAddr, dbproxy.ToolPort))
	if err != nil {
		fmt.Fprintf(os.Stderr, "hold: listen on %s:%s: %v\n", dbproxy.ListenAddr, dbproxy.ToolPort, err)
		os.Exit(1)
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	hold(ln, stop)
}

// hold accepts on ln and keeps each connection open until its peer closes it
// or stop receives; then it closes ln and every connection it holds.
func hold(ln net.Listener, stop <-chan os.Signal) {
	var (
		mu      sync.Mutex
		stopped bool
		held    = map[net.Conn]struct{}{}
	)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if stopped {
				mu.Unlock()
				_ = c.Close()
				return
			}
			held[c] = struct{}{}
			mu.Unlock()
			go func() {
				_, _ = io.Copy(io.Discard, c)
				mu.Lock()
				delete(held, c)
				mu.Unlock()
				_ = c.Close()
			}()
		}
	}()
	<-stop
	mu.Lock()
	stopped = true
	_ = ln.Close()
	for c := range held {
		_ = c.Close()
	}
	mu.Unlock()
}

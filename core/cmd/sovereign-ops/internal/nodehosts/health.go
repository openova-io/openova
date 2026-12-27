package nodehosts

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

// maxSilence is how long the program may go without beginning a watch: one
// watch with its time limit, one pause, and a minute to spare.
const maxSilence = (watchSeconds + 30 + 10 + 60) * time.Second

// state is what the two probes of the DaemonSet answer from.
type state struct {
	host, file string

	mu      sync.Mutex
	began   time.Time // the last watch
	address string    // the Service's address as this watch gave it, "" before that
}

// begin notes a new watch: until it answers, the Service's address is unknown.
func (s *state) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.began, s.address = time.Now(), ""
}

// see notes the Service's present address, "" for none.
func (s *state) see(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.address = ip
}

// alive fails when the watch loop stands still.
func (s *state) alive() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if silent := time.Since(s.began); silent > maxSilence {
		return fmt.Errorf("no watch began for %s", silent.Round(time.Second))
	}
	return nil
}

// ready fails unless the node's hosts file, read now, gives the host the
// Service's present address and nothing else.
func (s *state) ready() error {
	s.mu.Lock()
	ip := s.address
	s.mu.Unlock()
	if ip == "" {
		return errors.New("the gateway Service has shown no load balancer address")
	}
	text, err := os.ReadFile(s.file)
	if err != nil {
		return err
	}
	if !pinned(string(text), s.host, ip) {
		return fmt.Errorf("%s does not give %s the address %s", s.file, s.host, ip)
	}
	return nil
}

// serve answers GET /livez and GET /readyz on address until the returned
// function is called.
func (s *state) serve(ctx context.Context, address string) (func(), error) {
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	answer := func(check func() error) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			if err := check(); err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
			}
		}
	}
	mux := http.NewServeMux()
	mux.Handle("GET /livez", answer(s.alive))
	mux.Handle("GET /readyz", answer(s.ready))
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	return func() { _ = server.Close() }, nil
}

package nodehosts

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"testing"
	"time"
)

// said hands each line the program writes to the test.
type said chan string

func (s said) Write(p []byte) (int, error) {
	s <- string(p)
	return len(p), nil
}

func TestReady(t *testing.T) {
	const own = "127.0.0.1 localhost\n"
	for name, c := range map[string]struct {
		file, address string
		ready         bool
	}{
		"the line at the present address":      {own + line(first), first, true},
		"other lines after it":                 {line(first) + own, first, true},
		"no address seen, the line stands":     {own + line(first), "", false},
		"no line":                              {own, first, false},
		"an empty file":                        {"", first, false},
		"the line at an address that moved on": {own + line(first), second, false},
		"a second line for the name":           {own + line(first) + "198.51.100.7 " + host + "\n", first, false},
		"the name at the address, not ours":    {own + first + " " + host + "\n", first, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := &state{host: host, file: hostsFile(t, c.file)}
			s.begin()
			s.see(c.address)
			if err := s.ready(); (err == nil) != c.ready {
				t.Fatalf("ready: %v, want %v", err, c.ready)
			}
			s.begin()
			if s.ready() == nil {
				t.Fatal("ready before the new watch has answered")
			}
		})
	}
}

func TestAlive(t *testing.T) {
	s := &state{}
	s.begin()
	if err := s.alive(); err != nil {
		t.Fatal(err)
	}
	s.began = time.Now().Add(-maxSilence - time.Second)
	if s.alive() == nil {
		t.Fatal("alive although no watch began for too long")
	}
}

// TestMain_Probes follows one Service through its life with the probes of the
// running program: no address, an address, a line taken out, the Service gone.
func TestMain_Probes(t *testing.T) {
	file := hostsFile(t, "127.0.0.1 localhost\n")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var lc net.ListenConfig
	free, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	_ = free.Close()

	events := make(chan string)
	serve(t, func(w http.ResponseWriter, r *http.Request) {
		for {
			select {
			case e := <-events:
				_, _ = io.WriteString(w, e)
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
				return
			case <-ctx.Done():
				return
			}
		}
	})
	stderr := make(said, 16)
	done := make(chan error, 1)
	go func() {
		_, err := Main(ctx, []string{"--host", host, "--service", "kube-system/gateway", "--hosts-file", file, "--health-address", address}, stderr)
		done <- err
	}()

	probe := func(path string) int {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	reaches := func(what string, want int) {
		t.Helper()
		for probe("/readyz") != want {
			if ctx.Err() != nil {
				t.Fatalf("%s: /readyz never answers %d", what, want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	send := func(e string) {
		select {
		case events <- e:
		case <-ctx.Done():
			t.Fatal("no watch takes the event")
		}
	}

	// The program has finished with one event: only then may the test touch the
	// file, and a line that tells of a failed watch is not the one it waits for.
	says := func(want string) {
		t.Helper()
		select {
		case got := <-stderr:
			if got != want+"\n" {
				t.Fatalf("the program says %q, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("the program never says %q", want)
		}
	}
	none := "kube-system/gateway has no load balancer address: " + file + " stays as it is"

	send(event("ADDED"))
	says(none)
	reaches("a Service without an address", http.StatusServiceUnavailable)
	send(event("MODIFIED", first))
	says(file + ": " + host + " is " + first)
	reaches("the line is written", http.StatusOK)
	if err := os.WriteFile(file, []byte("127.0.0.1 localhost\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reaches("the line is taken out", http.StatusServiceUnavailable)
	send(event("MODIFIED", second))
	says(file + ": " + host + " is " + second)
	reaches("the address moved and the line with it", http.StatusOK)
	send(event("DELETED", second))
	says(none)
	reaches("the Service is gone", http.StatusServiceUnavailable)
	if got := probe("/livez"); got != http.StatusOK {
		t.Fatalf("/livez answers %d", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

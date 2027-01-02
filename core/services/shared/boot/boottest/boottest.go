// Package boottest starts a service's own main while every store it needs is
// away, and wants a process that waits.
package boottest

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const child = "BOOTTEST_RUNS_MAIN"

// Away is an address nothing listens on: a connection to it is refused.
const Away = "127.0.0.1:1"

// limit ends a process that neither waits nor exits. The longest are the two
// attempts at the document store: each takes the whole limit of an attempt.
const limit = time.Minute

// again is in the line boot.Until logs after a failed attempt.
const again = "trying again"

// MainWaits runs main in a process of its own, with env, which points the
// service's stores at Away. It reads what the process logs: once the process
// has said twice that it tries a store again, /healthz must answer 503. A process that
// ends before, a refused port and a 200 are each a failure.
func MainWaits(t *testing.T, main func(), env ...string) {
	t.Helper()
	if os.Getenv(child) != "" {
		os.Args = os.Args[:1] // the flags of the test binary are not the service's
		main()
		os.Exit(0)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	// The binary is this test binary, the argument the name of this test.
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$") //nolint:gosec // see the line above
	cmd.Env = append(append(os.Environ(), child+"=1", "PORT="+port), env...)
	log, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = cmd.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The kill closes the log, so a reader that still waits ends too.
	defer func() { cancel(); _ = cmd.Wait() }()

	var out strings.Builder
	failed := 0
	for lines := bufio.NewScanner(log); failed < 2 && lines.Scan(); {
		out.WriteString(lines.Text() + "\n")
		if strings.Contains(lines.Text(), again) {
			failed++
		}
	}
	if failed < 2 {
		t.Fatalf("the service ended while its stores are away, or did not try them again within %s; Kubernetes restarts it with back-off:\n%s", limit, out.String())
	}
	go func() { _, _ = io.Copy(io.Discard, log) }()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		t.Fatalf("/healthz does not answer while the stores are away (%v), so the liveness probe restarts the Pod:\n%s", err, out.String())
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("/healthz answers %d while the stores are away, want 503:\n%s", resp.StatusCode, out.String())
	}
}

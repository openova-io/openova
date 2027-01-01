package provisioner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The error of a failed tofu command carries ALL of its standard error: runTofu
// reads both pipes to their end before Wait, which closes them when it sees the
// exit, so no machine load can build the error before the text was read.

// A tofu that exits 1 at once while a child it forked keeps the standard error
// open and writes the reason there 200 ms later: the error holds the reason.
func TestRunTofu_StderrWrittenAfterTheExitIsInTheError(t *testing.T) {
	dir := t.TempDir()
	writeScript(t, filepath.Join(dir, "tofu"), "#!/bin/sh\n( sleep 0.2; echo 'Error: refused late' >&2 ) &\nexit 1\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var mu sync.Mutex
	var lines []string
	err := (&Provisioner{}).runTofu(ctx, dir, []string{"init", "-input=false", "-no-color"}, func(_, _, msg string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, msg)
	})
	want := "tofu init -input=false -no-color failed: exit status 1 | stderr: Error: refused late"
	if err == nil || err.Error() != want {
		t.Fatalf("err %v, want %q", err, want)
	}
	if fmt.Sprint(lines) != "[Error: refused late]" {
		t.Errorf("the events %q, not the one line of the standard error", lines)
	}
}

// A standard error of 100 KB, more than a pipe buffer, every line holding both
// minted secrets: every line arrives as an event, whole and redacted, and the
// error holds the head of the text in whole lines, redacted after it was read.
func TestCloudIdentity_LargeStderrIsWholeAndRedacted(t *testing.T) {
	dir := fakeTofuEnv(t)
	var raw, redacted []string
	for i := range 900 {
		pad := strings.Repeat("x", 64)
		raw = append(raw, fmt.Sprintf("Error: line %04d refused %s %s %s", i, mintSK, mintAK, pad))
		redacted = append(redacted, fmt.Sprintf("Error: line %04d refused [redacted] [redacted] %s", i, pad))
	}
	text := strings.Join(raw, "\n") + "\n"
	if len(text) < 100*1024 {
		t.Fatalf("the standard error is %d bytes, not more than 100 KB", len(text))
	}
	writeScript(t, filepath.Join(dir, "stderr.txt"), text)
	writeScript(t, filepath.Join(dir, "tofu"), "#!/bin/sh\n[ \"$1\" = init ] && { cat '"+dir+"'/stderr.txt >&2; exit 1; }\nexit 0\n")
	events, _, err := provision(t, mintedRequest(), &fakeIdentity{})
	var got []string
	for _, ev := range events {
		if ev.Phase == "tofu" && ev.Level == "warn" {
			got = append(got, ev.Message)
		}
	}
	if strings.Join(got, "\n") != strings.Join(redacted, "\n") {
		t.Errorf("the events hold %d of the %d lines, or a line not whole and redacted", len(got), len(redacted))
	}
	head := "tofu init: tofu init -input=false -no-color failed: exit status 1 | stderr: "
	if err == nil || !strings.HasPrefix(err.Error(), head) {
		t.Fatalf("err %v, want the prefix %q", err, head)
	}
	tail := strings.Split(strings.TrimPrefix(err.Error(), head), "\n")
	if len(tail) < 2 || strings.Join(tail, "\n") != strings.Join(redacted[:len(tail)], "\n") {
		t.Errorf("the error holds %d lines, not the head of the text in whole redacted lines", len(tail))
	}
}

// A line longer than the scanner can hold ends the scan; the rest of the pipe is
// still read to its end, so the command never blocks on a full pipe.
func TestStreamLinesTee_ReadsPastALineTooLongToScan(t *testing.T) {
	r, w := io.Pipe()
	wrote := make(chan error, 1)
	go func() {
		_, err := w.Write([]byte(strings.Repeat("x", 2<<20) + "\nError: after\n"))
		wrote <- errors.Join(err, w.Close())
	}()
	var buf bytes.Buffer
	streamLinesTee(r, "tofu", "warn", func(string, string, string) {}, &buf, 32*1024)
	select {
	case err := <-wrote:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the writer still blocks: the pipe was not read to its end")
	}
}

// CLD-605: when the run ends, OpenTofu gets an interrupt and the time to write
// its state; one that does not end is killed after tofuStopTime.
func TestRunTofu_AnEndedRunInterruptsThenKills(t *testing.T) {
	stop := tofuStopTime
	t.Cleanup(func() { tofuStopTime = stop })
	for _, row := range []struct {
		name, trap string
		stop       time.Duration
		state      bool
	}{
		{"writes its state", "trap 'echo state > state; exit 1' INT", time.Minute, true},
		{"does not end", "trap '' INT", 200 * time.Millisecond, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			tofuStopTime = row.stop
			dir := t.TempDir()
			writeScript(t, filepath.Join(dir, "tofu"), "#!/bin/sh\n"+row.trap+"\necho ready\nwhile :; do sleep 0.05; done\n")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			began := time.Now()
			err := (&Provisioner{}).runTofu(ctx, dir, []string{"apply"}, func(_, _, msg string) {
				if msg == "ready" {
					cancel()
				}
			})
			if err == nil || time.Since(began) > 30*time.Second {
				t.Fatalf("err %v after %s", err, time.Since(began))
			}
			if _, err := os.Stat(filepath.Join(dir, "state")); (err == nil) != row.state {
				t.Errorf("state written: %v; want %v", err == nil, row.state)
			}
		})
	}
}

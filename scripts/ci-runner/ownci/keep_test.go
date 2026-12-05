package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// keep drops act's debug log but the skip line, on act's recorded output.
func TestKeepDropsTheDebugLogButTheSkip(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "act", "needs-failed.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	w := &watcher{}
	debug, skips, kept := 0, 0, 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		var l actLine
		isJSON := json.Unmarshal(sc.Bytes(), &l) == nil
		k := w.keep(sc.Bytes())
		switch {
		case isJSON && l.Level == "debug" && l.JobResult == "skipped":
			skips++
			if !k {
				t.Errorf("dropped the skip line: %s", sc.Text())
			}
		case isJSON && l.Level == "debug":
			debug++
			if k {
				t.Errorf("kept a debug line: %s", sc.Text())
			}
		default:
			if k {
				kept++
			}
		}
	}
	if debug == 0 || skips != 1 || kept == 0 {
		t.Errorf("debug %d, skip lines %d, kept %d: the recording is not act's --verbose output", debug, skips, kept)
	}
	if w.actErr == "" {
		t.Error("act's own last error was not kept")
	}
}

// Third review of pull request 9653, finding 2: a write of a kept line that fails half way (a
// full disk) leaves no part of the line, so every line of the file stays JSON: leak-check.sh
// reads a kept file jq cannot parse as a leak, and its failure took the place of the requeue.
func TestAKeptLineThatFailsHalfWayLeavesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kept-w.jsonl")
	if err := appendKept(path, keptJob{Job: "detect", Context: "which charts changed"}); err != nil {
		t.Fatal(err)
	}
	defer func(w func(*os.File, []byte) (int, error)) { keptWrite = w }(keptWrite)
	keptWrite = func(f *os.File, b []byte) (int, error) {
		n, _ := f.Write(b[:len(b)/2])
		return n, os.ErrDeadlineExceeded // stands for ENOSPC
	}
	if err := appendKept(path, keptJob{Job: "build", Context: "build", Outputs: map[string]map[string]string{"s": {"o": "v"}}}); err == nil {
		t.Fatal("the failed write was not reported")
	}
	f, err := os.Open(path) //nolint:gosec // G304: the test's own temporary file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	n := 0
	for sc := bufio.NewScanner(f); sc.Scan(); n++ {
		var k keptJob
		if err := json.Unmarshal(sc.Bytes(), &k); err != nil || k.Job != "detect" {
			t.Fatalf("line %d %q: %v; want only the whole line of detect", n+1, sc.Text(), err)
		}
	}
	if n != 1 {
		t.Fatalf("%d lines, want the one of detect", n)
	}
}

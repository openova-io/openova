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

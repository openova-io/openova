package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The end of a round reads the statuses of its head eight times (ownci restate and ownci gate, twice
// each, two reads each), and most of the reads find what the read before found. GitHub names each
// answer with a tag (ETag) and answers a read that hands the tag back (If-None-Match) with 304 and no
// body when nothing has changed: such an answer costs nothing of the hourly budget. So the last answer
// is kept beside the budget file, for all ownci processes of the machine, and it counts only when
// GitHub has just said that it is still the answer. The page a caller sees is the same, byte for byte.
//
// The kept page is a convenience: without it, or when it cannot be read, the read is a whole one.

// pageKeep is how long a page nobody wrote again is kept; a page has some 30 KB for 50 checks.
const pageKeep = 3 * time.Hour

const pagePrefix = "github-status-"

func pageFile(url string) string {
	return filepath.Join(filepath.Dir(budgetFile()), fmt.Sprintf("%s%x", pagePrefix, sha256.Sum256([]byte(url))))
}

// keptPage is the last answer to a read of url, and its tag; no tag: none is kept.
func keptPage(url string) (tag string, body []byte) {
	b, err := os.ReadFile(pageFile(url))
	if err != nil {
		return "", nil
	}
	line, body, _ := bytes.Cut(b, []byte("\n"))
	if !json.Valid(body) {
		return "", nil
	}
	return string(line), body
}

// keepPage keeps an answer and its tag. A failure is no error: the next read is a whole one.
func keepPage(url, tag string, body []byte) {
	if tag == "" || strings.ContainsAny(tag, "\r\n") {
		return
	}
	path := pageFile(url)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return
	}
	sweepPages(dir, time.Now().Add(-pageKeep))
	f, err := os.CreateTemp(dir, pagePrefix+"new-")
	if err != nil {
		return
	}
	_, werr := f.Write(append([]byte(tag+"\n"), body...))
	if cerr := f.Close(); werr != nil || cerr != nil || os.Rename(f.Name(), path) != nil {
		_ = os.Remove(f.Name())
	}
}

// sweepPages removes the pages nobody wrote since before.
func sweepPages(dir string, before time.Time) {
	old, _ := filepath.Glob(filepath.Join(dir, pagePrefix+"*"))
	for _, f := range old {
		if st, err := os.Stat(f); err == nil && st.ModTime().Before(before) {
			_ = os.Remove(f)
		}
	}
}

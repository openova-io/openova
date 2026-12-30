package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// busyForge takes statuses, each in a little time, and counts how many are written at once. The first
// posting of the context limited meets GitHub's secondary rate limit, that of refused a final 403.
type busyForge struct {
	mu               sync.Mutex
	now, most        int
	posts            map[string]int
	marked           map[string]string
	limited, refused string
}

func (f *busyForge) RoundTrip(r *http.Request) (*http.Response, error) {
	var s map[string]string
	if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
		return nil, err
	}
	name := s["context"]
	f.mu.Lock()
	f.now++
	f.most = max(f.most, f.now)
	f.posts[name]++
	first := f.posts[name] == 1
	f.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now--
	code, msg := http.StatusCreated, "{}"
	switch {
	case name == f.limited && first:
		code, msg = http.StatusForbidden, `{"message":"You have exceeded a secondary rate limit."}`
	case name == f.refused:
		code, msg = http.StatusForbidden, `{"message":"Resource not accessible"}`
	default:
		f.marked[name] = s["state"] + ": " + s["description"]
	}
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(msg))}, nil
}

func TestSupersedeMarksThePendingStatusesAFewAtATime(t *testing.T) {
	f := &busyForge{posts: map[string]int{}, marked: map[string]string{}, limited: "job 3", refused: "job 5"}
	token := filepath.Join(t.TempDir(), "t")
	write(t, token, "none", 0)
	p := newPoster("o/r", "old", token, false)
	p.client = &http.Client{Transport: f}
	all := []commitStatus{{Context: "green", State: "success"}, {Context: "red", State: "failure"}}
	for i := range 40 {
		all = append(all, commitStatus{Context: fmt.Sprintf("job %d", i), State: "pending"})
	}
	supersede(p, all, "0123456789abcdef")

	if f.most < 2 || f.most > supersedeWriters {
		t.Errorf("%d statuses were written at once, want 2 to %d", f.most, supersedeWriters)
	}
	want := "error: superseded by the new head 0123456789ab: this run was cancelled"
	for i := range 40 {
		name, posts := fmt.Sprintf("job %d", i), 1
		if name == f.limited {
			posts = 2
		}
		if f.posts[name] != posts {
			t.Errorf("%s was posted %d times, want %d", name, f.posts[name], posts)
		}
		if name != f.refused && f.marked[name] != want {
			t.Errorf("%s: %q", name, f.marked[name])
		}
	}
	if f.posts["green"]+f.posts["red"] != 0 {
		t.Error("a status that had ended was written")
	}
	if n := p.refused.Load(); n != 1 {
		t.Errorf("%d statuses count as refused, want 1", n)
	}
}

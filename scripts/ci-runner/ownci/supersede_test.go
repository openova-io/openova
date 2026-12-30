package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

// oldHead is a commit with many pending statuses; it keeps what is asked of it. With refuse set it
// takes no status.
type oldHead struct {
	reads  int
	writes []map[string]string
	refuse bool
}

func (h *oldHead) RoundTrip(r *http.Request) (*http.Response, error) {
	code, body := http.StatusOK, ""
	if r.Method == http.MethodGet {
		h.reads++
		all := []commitStatus{{Context: "ci-gate", State: "pending"}, {Context: "green", State: "success"}}
		for i := range 40 {
			all = append(all, commitStatus{Context: fmt.Sprintf("job %d", i), State: "pending"})
		}
		b, err := json.Marshal(map[string]any{"total_count": len(all), "statuses": all})
		if err != nil {
			return nil, err
		}
		body = string(b)
	} else {
		var s map[string]string
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			return nil, err
		}
		h.writes = append(h.writes, s)
		code, body = http.StatusCreated, "{}"
		if h.refuse {
			code = http.StatusNotFound
		}
	}
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func supersedeOn(t *testing.T, h *oldHead) error {
	t.Helper()
	token := filepath.Join(t.TempDir(), "t")
	write(t, token, "none", 0)
	before := http.DefaultTransport
	http.DefaultTransport = h
	defer func() { http.DefaultTransport = before }()
	return runSupersede([]string{"-repo", "o/r", "-sha", "old", "-by", "0123456789abcdef", "-token-file", token})
}

// About a hundred writes for each old head spent the hourly budget of the runner's login.
func TestSupersedeWritesOneStatusOnTheOldHead(t *testing.T) {
	h := &oldHead{}
	if err := supersedeOn(t, h); err != nil {
		t.Fatal(err)
	}
	if len(h.writes) != 1 || h.reads != 0 {
		t.Fatalf("%d writes and %d reads for one old head, want 1 and 0", len(h.writes), h.reads)
	}
	s := h.writes[0]
	if s["context"] != "ci-gate" || s["state"] != "error" || s["description"] != "superseded by the new head 0123456789ab: this run was cancelled" {
		t.Errorf("the status is %v", s)
	}
}

func TestSupersedeSaysWhenTheStatusWasRefused(t *testing.T) {
	if supersedeOn(t, &oldHead{refuse: true}) == nil {
		t.Error("a refused status was no error")
	}
}

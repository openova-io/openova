package retrycall

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestRound_Reason: the client keeps what an error answer says, and the caller
// still reads the whole answer.
func TestRound_Reason(t *testing.T) {
	for body, want := range map[string]string{
		`{"error":"save-failed","detail":"no space left on device"}`: "save-failed: no space left on device",
		`{"error":"not-ready"}`:          "not-ready",
		"no healthy upstream\n":          "no healthy upstream",
		`{"error":{"code":1}}`:           `{"error":{"code":1}}`,
		strings.Repeat("x", 2*maxReason): strings.Repeat("x", maxReason),
		" ":                              "",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, body)
		}))
		var round Round
		resp, err := round.Client().Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		read, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		srv.Close()
		if err != nil || string(read) != body {
			t.Errorf("the caller reads %.60q (%v), want %.60q", read, err, body)
		}
		got := ""
		if round.reason != nil {
			got = round.reason.Error()
		}
		if got != want {
			t.Errorf("reason of %.60q = %.60q, want %.60q", body, got, want)
		}
	}
}

// TestRound_Refused: only an answer of the Sovereign itself ends the sending.
func TestRound_Refused(t *testing.T) {
	for status, want := range map[int]bool{
		0: false, http.StatusOK: false, http.StatusBadGateway: false, http.StatusServiceUnavailable: false, http.StatusGatewayTimeout: false,
		http.StatusInternalServerError: true, http.StatusForbidden: true,
	} {
		var round Round
		round.Attempt(1, "5xx", http.StatusInternalServerError, nil)
		round.Attempt(2, "", status, nil) // the last answer decides
		if got := round.refused(); got != want {
			t.Errorf("last status %d: refused = %v, want %v", status, got, want)
		}
	}
}

package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// issueForAddress posts one code request and returns the status and the body.
func issueForAddress(t *testing.T, h *Handler, address string) (int, map[string]any) {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"email": address})
	if err != nil {
		t.Fatalf("marshal the request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/pin/issue", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandlePinIssue(w, req)
	var body map[string]any
	if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
		t.Fatalf("decode the answer: %v", err)
	}
	return w.Code, body
}

// TestPinIssue_MalformedAddressIsRefusedBeforeAnythingHappens: the endpoint is
// open to everyone, so a string that is no address must cost nothing: no code
// is stored, no cooldown is taken and the mail sender is not called.
func TestPinIssue_MalformedAddressIsRefusedBeforeAnythingHappens(t *testing.T) {
	cases := map[string]string{
		"no at sign":           "abc",
		"no local part":        "@example.test",
		"no domain":            "person@",
		"domain without a dot": "person@example",
		"two at signs":         "person@one@example.test",
		"a space inside":       "per son@example.test",
		"empty domain label":   "person@example..test",
		"a display name":       "Person <person@example.test>",
		"angle brackets":       "<person@example.test>",
		"a comment":            "person@example.test (work)",
		"a quoted local part":  `"per son"@example.test`,
		"two addresses":        "one@example.test, two@example.test",
		"a second header line": "person@example.test\r\nBcc: other@example.test",
		"a control character":  "per\x00son@example.test",
		"an address literal":   "person@[192.0.2.1]",
		"local part too long":  strings.Repeat("a", 65) + "@example.test",
		"address too long":     "person@" + strings.Repeat("a.", 130) + "test",
		"mixed directions":     "person@\u0645\u062b\u0627\u06441.example.test",
	}
	for name, address := range cases {
		t.Run(name, func(t *testing.T) {
			h := testPinSetup(t)
			sent := 0
			defer withSendPinEmail(func(_, _ string) error { sent++; return nil })()

			status, body := issueForAddress(t, h, address)

			if status != http.StatusBadRequest || body["error"] != "email-invalid" {
				t.Errorf("got %d %v, want 400 email-invalid", status, body["error"])
			}
			if n := h.pinStore.size(); n != 0 {
				t.Errorf("%d entries in the code store, want none", n)
			}
			if sent != 0 {
				t.Errorf("the mail sender was called %d times, want never", sent)
			}
		})
	}
}

// TestPinIssue_WellFormedAddressGetsACode: what people really use still works,
// and spaces around the address are dropped as before.
func TestPinIssue_WellFormedAddressGetsACode(t *testing.T) {
	cases := map[string]string{
		"person@example.test":                          "person@example.test",
		"  person@example.test ":                       "person@example.test",
		"First.Last+tag@mail.example.test":             "First.Last+tag@mail.example.test",
		"o'brien_1@example-one.test":                   "o'brien_1@example-one.test",
		"person@\u0645\u062b\u0627\u0644.example.test": "person@\u0645\u062b\u0627\u0644.example.test",
		strings.Repeat("a", 64) + "@example.test":      strings.Repeat("a", 64) + "@example.test",
	}
	for address, wantTo := range cases {
		t.Run(address, func(t *testing.T) {
			h := testPinSetup(t)
			var sentTo []string
			defer withSendPinEmail(func(to, _ string) error { sentTo = append(sentTo, to); return nil })()

			status, body := issueForAddress(t, h, address)

			if status != http.StatusOK || body["ok"] != true {
				t.Fatalf("got %d %v, want 200 ok", status, body)
			}
			if len(sentTo) != 1 || sentTo[0] != wantTo {
				t.Errorf("mail sent to %q, want one to %q", sentTo, wantTo)
			}
			if n := h.pinStore.size(); n != 1 {
				t.Errorf("%d entries in the code store, want 1", n)
			}
		})
	}
}

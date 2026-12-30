package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

const maxBodyBytes = 4 << 20

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if v == nil {
		return
	}
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Warn("write response", "error", err)
	}
}

type errorBody struct {
	Error   string `json:"error"`
	Details any    `json:"details,omitempty"`
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorBody{Error: msg})
}

func writeErrDetails(w http.ResponseWriter, status int, msg string, details any) {
	writeJSON(w, status, errorBody{Error: msg, Details: details})
}

// storeErr maps store sentinels to HTTP statuses.
func storeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not found")
	case errors.Is(err, store.ErrWalletOwnedByCommerce):
		// The store refused an operation that would put credit on the
		// engine's account of an Organization, or hand it money back, beside
		// its wallet in billing (postAccountCreditTx and its siblings); the
		// code is stable, the sentence says what to do.
		writeErrDetails(w, http.StatusConflict, errWalletOwnedByCommerce, map[string]string{
			"message": store.WalletOwnedByCommerceMessage,
			"reason":  strings.TrimPrefix(err.Error(), store.ErrWalletOwnedByCommerce.Error()+": "),
		})
	case errors.Is(err, store.ErrConflict):
		// The 409 status already says "conflict"; repeating it in front of
		// the sentence makes a readable message read like a machine
		// ("conflict: that cost-centre code is already used by this
		// customer"). Strip the sentinel prefix, exactly as ErrInvalid does.
		writeErr(w, http.StatusConflict, conflictMessage(err))
	case errors.Is(err, store.ErrInvalid):
		// A value the store validated and refused is the caller's mistake,
		// not a server fault; handlers that want a tailored message check
		// ErrInvalid themselves before reaching here.
		writeErr(w, http.StatusBadRequest, invalidMessage(err))
	default:
		slog.Error("store error", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
	}
}

// decode reads a JSON body into v, rejecting unknown fields and oversized bodies.
func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	return nil
}

// decodeKeys is decode plus the set of top-level keys the caller actually
// SENT. A PATCH needs the difference between an absent key ("leave it") and
// an explicit null ("clear it"): `minimum_commitment: null` removes a
// contract's minimum, while omitting it keeps whatever is there.
func decodeKeys(r *http.Request, v any) (map[string]bool, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	sent := make(map[string]bool, len(raw))
	for k := range raw {
		sent[k] = true
	}
	return sent, nil
}

func normEmail(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func validEmail(s string) bool {
	s = normEmail(s)
	at := strings.Index(s, "@")
	return at > 0 && at < len(s)-1 && !strings.ContainsAny(s, " \t\n") && strings.Contains(s[at:], ".")
}

var slugChars = "abcdefghijklmnopqrstuvwxyz0123456789-"

func validSlug(s string) bool {
	if len(s) < 2 || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune(slugChars, c) {
			return false
		}
	}
	return true
}

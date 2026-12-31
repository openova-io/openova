// Package httpanswer writes the JSON answers of the API and reads the body of a
// request that changes something, so the packages behind the routes answer in
// one shape: the same error fields, the same status and code in the body.
package httpanswer

import (
	"encoding/json"
	"net/http"
	"strconv"
)

// JSON serializes v as JSON with the given status code.
//
// For error responses (code >= 400), the body is enriched at the seam with
// two extra fields — `status` (numeric, e.g. 403) and `code` (string token,
// e.g. "403") — so debuggers, non-Playwright clients, and assertion frameworks
// that scan the body for the literal status code (matrix tests, curl pipes,
// log greps) can find it without parsing HTTP headers separately. This is API
// best-practice: the status code belongs in BOTH the header and the body.
//
// Backward-compat: existing fields (`error`, `detail`, etc.) are preserved
// untouched. Enrichment only adds `status` / `code` when they are not already
// present and only applies to map[string]any / map[string]string / structs.
// Non-object bodies (slices, scalars) are left unchanged — those have no key
// space to enrich without breaking the JSON shape.
//
// 2xx/3xx responses are NEVER enriched (they typically carry domain payloads
// where injecting an HTTP status field would be confusing).
func JSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if code >= 400 {
		v = enrichErrorBody(code, v)
	}
	_ = json.NewEncoder(w).Encode(v) // the status line is sent; a reader that left cannot be told
}

// enrichErrorBody injects `status` (int) and `code` (string) fields into the
// JSON body for error responses, when the body is a map or convertible to one.
// If the body is already a map containing those keys, the original values win
// (caller intent is preserved). Non-object bodies pass through unchanged.
func enrichErrorBody(code int, v any) any {
	codeStr := strconv.Itoa(code)
	switch m := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(m)+2)
		for k, val := range m {
			out[k] = val
		}
		if _, ok := out["status"]; !ok {
			out["status"] = code
		}
		if _, ok := out["code"]; !ok {
			out["code"] = codeStr
		}
		return out
	case map[string]string:
		out := make(map[string]any, len(m)+2)
		for k, val := range m {
			out[k] = val
		}
		if _, ok := out["status"]; !ok {
			out["status"] = code
		}
		if _, ok := out["code"]; !ok {
			out["code"] = codeStr
		}
		return out
	case nil:
		return map[string]any{"status": code, "code": codeStr}
	default:
		// Struct or other shape — round-trip through JSON to inject fields.
		// If marshalling fails or the result is not an object, fall back to
		// the original value (don't break existing contracts).
		raw, err := json.Marshal(v)
		if err != nil {
			return v
		}
		var asMap map[string]any
		if err := json.Unmarshal(raw, &asMap); err != nil || asMap == nil {
			return v
		}
		if _, ok := asMap["status"]; !ok {
			asMap["status"] = code
		}
		if _, ok := asMap["code"]; !ok {
			asMap["code"] = codeStr
		}
		return asMap
	}
}

// DecodeBody reads + decodes the body. Returns false (after writing
// a 400) when decode fails so the caller can early-return.
func DecodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		BadRequest(w, "empty-body", "request body is required")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		BadRequest(w, "invalid-body", err.Error())
		return false
	}
	return true
}

// DeploymentNotFound answers 404 for a deployment id nobody knows.
func DeploymentNotFound(w http.ResponseWriter, depID string) {
	JSON(w, http.StatusNotFound, map[string]string{
		"error":  "deployment-not-found",
		"detail": "no deployment with id " + depID,
	})
}

// BadRequest answers 400 with an error code and the detail of what is wrong.
func BadRequest(w http.ResponseWriter, code, detail string) {
	JSON(w, http.StatusBadRequest, map[string]string{
		"error":  code,
		"detail": detail,
	})
}

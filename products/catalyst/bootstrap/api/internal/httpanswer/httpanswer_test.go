package httpanswer

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

type refusal struct {
	Error string `json:"error"`
}

type ownStatus struct {
	Status string `json:"status"`
}

// An error answer carries its status as a number and its code as text in the
// body, whatever its shape; what the caller set stays, and a success is not
// touched.
func TestJSON(t *testing.T) {
	for _, c := range []struct {
		name string
		code int
		body any
		want string
	}{
		{"a success stays as it is", 200, map[string]any{"items": []string{}}, `{"items":[]}`},
		{"a redirect stays as it is", 302, map[string]string{"to": "x"}, `{"to":"x"}`},
		{"text fields", 400, map[string]string{"error": "x"}, `{"error":"x","status":400,"code":"400"}`},
		{"any fields", 404, map[string]any{"error": "x", "n": 1}, `{"error":"x","n":1,"status":404,"code":"404"}`},
		{"a struct", 403, refusal{Error: "x"}, `{"error":"x","status":403,"code":"403"}`},
		{"no body", 503, nil, `{"status":503,"code":"503"}`},
		{"a list has no place for fields", 500, []string{"x"}, `["x"]`},
		{"text fields of the caller stay", 409, map[string]string{"status": "held", "code": "busy"}, `{"status":"held","code":"busy"}`},
		{"any fields of the caller stay", 409, map[string]any{"status": "held", "code": "busy"}, `{"status":"held","code":"busy"}`},
		{"a struct's own status stays", 409, ownStatus{Status: "held"}, `{"status":"held","code":"409"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			JSON(w, c.code, c.body)
			if w.Code != c.code || w.Header().Get("Content-Type") != "application/json" {
				t.Errorf("status %d, content type %q", w.Code, w.Header().Get("Content-Type"))
			}
			sameJSON(t, w.Body.String(), c.want)
		})
	}
}

// The body the caller hands over is not changed: it may be shared.
func TestJSONLeavesTheCallersBodyAlone(t *testing.T) {
	body := map[string]any{"error": "x"}
	JSON(httptest.NewRecorder(), 500, body)
	if len(body) != 1 {
		t.Errorf("the caller's body became %v", body)
	}
}

func TestDecodeBody(t *testing.T) {
	long := `{"error":"` + strings.Repeat("a", 1<<16) + `"}`
	for _, c := range []struct {
		name, body string
		ok         bool
	}{
		{"a body of the shape", `{"error":"x"}`, true},
		{"a field nobody knows", `{"error":"x","more":1}`, false},
		{"not JSON", `error`, false},
		{"empty", ``, false},
		{"longer than 64 KiB", long, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			var got refusal
			ok := DecodeBody(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body)), &got)
			if ok != c.ok {
				t.Fatalf("accepted: %t, want %t", ok, c.ok)
			}
			if ok {
				if got.Error != "x" || w.Body.Len() != 0 {
					t.Errorf("read %+v, answered %q", got, w.Body)
				}
				return
			}
			wantError(t, w, http.StatusBadRequest, "invalid-body")
		})
	}

	t.Run("no body", func(t *testing.T) {
		w := httptest.NewRecorder()
		if DecodeBody(w, &http.Request{}, &refusal{}) {
			t.Fatal("a request without a body was accepted")
		}
		wantError(t, w, http.StatusBadRequest, "empty-body")
	})
}

func TestTheNamedErrors(t *testing.T) {
	w := httptest.NewRecorder()
	DeploymentNotFound(w, "d1")
	sameJSON(t, w.Body.String(), `{"error":"deployment-not-found","detail":"no deployment with id d1","status":404,"code":"404"}`)
	wantError(t, w, http.StatusNotFound, "deployment-not-found")

	w = httptest.NewRecorder()
	BadRequest(w, "missing-id", "an id is required")
	sameJSON(t, w.Body.String(), `{"error":"missing-id","detail":"an id is required","status":400,"code":"400"}`)
}

func wantError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var got refusal
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if w.Code != status || got.Error != code {
		t.Errorf("answered %d %q, want %d %q", w.Code, got.Error, status, code)
	}
}

func sameJSON(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("%v: %s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("answered %s, want %s", got, want)
	}
}

package pivot

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// kvServer is a KV version 2 engine with one path, secret/x: a write with a
// check-and-set of another version is refused, and a DELETE of the metadata
// takes every version.
func kvServer(t *testing.T) (*bao, *[]map[string]interface{}) {
	t.Helper()
	versions := &[]map[string]interface{}{}
	answer := func(rw http.ResponseWriter, code int, v interface{}) {
		rw.WriteHeader(code)
		_ = json.NewEncoder(rw).Encode(v)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/secret/metadata/denied" && r.Method == http.MethodDelete:
			answer(rw, http.StatusForbidden, map[string]interface{}{"errors": []string{"permission denied"}})
		case r.URL.Path == "/v1/secret/metadata/x" && r.Method == http.MethodDelete:
			if len(*versions) == 0 {
				rw.WriteHeader(http.StatusNotFound)
				return
			}
			*versions = nil
			rw.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/v1/secret/data/x" && r.Method == http.MethodGet:
			n := len(*versions)
			if n == 0 {
				answer(rw, http.StatusNotFound, map[string]interface{}{"errors": []string{}})
				return
			}
			answer(rw, http.StatusOK, map[string]interface{}{"data": map[string]interface{}{"data": (*versions)[n-1], "metadata": map[string]interface{}{"version": n}}})
		case r.URL.Path == "/v1/secret/data/x" && r.Method == http.MethodPost:
			var in struct {
				Data    map[string]interface{}
				Options struct{ CAS *int }
			}
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.Options.CAS != nil && *in.Options.CAS != len(*versions) {
				answer(rw, http.StatusBadRequest, map[string]interface{}{"errors": []string{"check-and-set parameter did not match the current version"}})
				return
			}
			*versions = append(*versions, in.Data)
			answer(rw, http.StatusOK, map[string]interface{}{})
		default:
			t.Errorf("%s %s", r.Method, r.URL.Path)
			rw.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	return &bao{addr: srv.URL, token: "t", client: srv.Client()}, versions
}

// TestStoreVersions: a write with the version that was read passes, one with an
// older version is errVersion and changes nothing, and remove takes the path
// with every version; an absent path is removed, a refused delete is an error.
func TestStoreVersions(t *testing.T) {
	ctx := context.Background()
	b, versions := kvServer(t)
	var s versionedStore = b
	if v, n, err := s.getVersion(ctx, "x"); v != nil || n != 0 || err != nil {
		t.Fatalf("an absent path: %v %d %v", v, n, err)
	}
	must(t, s.putVersion(ctx, "x", map[string]interface{}{"a": "1"}, 0))
	must(t, s.putVersion(ctx, "x", map[string]interface{}{"a": "2"}, 1))
	if err := s.putVersion(ctx, "x", map[string]interface{}{"a": "3"}, 1); !errors.Is(err, errVersion) {
		t.Errorf("a write with an older version: %v", err)
	}
	if v, n, err := s.getVersion(ctx, "x"); v["a"] != "2" || n != 2 || err != nil {
		t.Errorf("after the refused write: %v %d %v", v, n, err)
	}
	must(t, s.remove(ctx, "x"))
	if len(*versions) != 0 {
		t.Errorf("an older version stays: %v", *versions)
	}
	must(t, s.remove(ctx, "x"))
	wantErr(t, s.remove(ctx, "denied"), "HTTP 403", "permission denied")
}

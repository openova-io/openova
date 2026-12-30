package registrar

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
)

// TestOpenBaoCallCarriesTheTokenAndTheAnswer checks the exported Call: it signs in, posts the
// body with the token to the path, decodes the answer, and returns a refusal as a *StatusError.
func TestOpenBaoCallCarriesTheTokenAndTheAnswer(t *testing.T) {
	var gotPath, gotToken, gotInput string
	s, o := newStub(t, reply(http.StatusOK, signedIn), func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotToken = r.URL.Path, r.Header.Get("X-Vault-Token")
		var body struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotInput = body.Input
		if body.Input == "refuse" {
			reply(http.StatusBadRequest, `{"errors":["no"]}`)(w, r)
			return
		}
		reply(http.StatusOK, `{"data":{"signature":"vault:v1:abc"}}`)(w, r)
	})
	var out struct {
		Data struct {
			Signature string `json:"signature"`
		} `json:"data"`
	}
	if err := o.Call(context.Background(), "/v1/transit/sign/k", map[string]string{"input": "aGk="}, &out); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/transit/sign/k" || gotToken != "t" || gotInput != "aGk=" || out.Data.Signature != "vault:v1:abc" {
		t.Fatalf("path %q token %q input %q answer %q", gotPath, gotToken, gotInput, out.Data.Signature)
	}
	err := o.Call(context.Background(), "/v1/transit/sign/k", map[string]string{"input": "refuse"}, &out)
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusBadRequest {
		t.Fatalf("a refused call: %v", err)
	}
	if s.logins.Load() != 1 {
		t.Fatalf("%d sign-ins for two calls within the lease", s.logins.Load())
	}
}

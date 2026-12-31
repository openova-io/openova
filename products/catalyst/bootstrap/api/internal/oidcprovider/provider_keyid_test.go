package oidcprovider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
)

// TestTokensNameTheServedKeyAcrossARenewal: the tokens of the exchange and
// the served key set name the same key identifier, before and after the
// signer's key is renewed, so a verifier knows when to read the set again.
func TestTokensNameTheServedKeyAcrossARenewal(t *testing.T) {
	signer, err := handoverjwt.LoadOrGenerate(filepath.Join(t.TempDir(), "private.pem"), "", testAPI, 0)
	if err != nil {
		t.Fatal(err)
	}
	p := testProvider(testAPI)
	p.Signer = signer

	exchange := func() string {
		t.Helper()
		_, loc := authAt(t, p, testAPI+"/oidc/auth?"+authQuery(), &http.Cookie{Name: "catalyst_session", Value: "valid"})
		back, err := url.Parse(loc)
		if err != nil {
			t.Fatal(err)
		}
		form := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "redirect_uri": {testBack}, "client_id": {"catalyst-pin"}}
		r := httptest.NewRequest(http.MethodPost, testAPI+"/oidc/token", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		p.Token(w, r)
		var tokens map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &tokens); err != nil || w.Code != http.StatusOK {
			t.Fatalf("token = %d %s", w.Code, w.Body)
		}
		served := servedKeyID(t, p)
		for _, k := range []string{"id_token", "access_token"} {
			parsed, _, err := jwt.NewParser().ParseUnverified(tokens[k].(string), jwt.MapClaims{})
			if err != nil {
				t.Fatal(err)
			}
			if parsed.Header["kid"] != served {
				t.Fatalf("the %s names the key %v, the served set %s", k, parsed.Header["kid"], served)
			}
		}
		return served
	}

	before := exchange()
	if _, _, err := signer.Renew(nil); err != nil {
		t.Fatal(err)
	}
	if after := exchange(); after == before || after != signer.KeyID() {
		t.Fatalf("the served key is %s after the renewal of %s", after, before)
	}
}

func servedKeyID(t *testing.T, p *Provider) string {
	t.Helper()
	w := httptest.NewRecorder()
	p.Certs(w, httptest.NewRequest(http.MethodGet, testAPI+"/oidc/certs", nil))
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &set); err != nil || len(set.Keys) != 1 || set.Keys[0].Kid == "" {
		t.Fatalf("certs = %d %s", w.Code, w.Body)
	}
	return set.Keys[0].Kid
}

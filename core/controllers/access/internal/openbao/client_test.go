package openbao_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/access/internal/openbao"
)

var ctx = context.Background()

// bao answers login, sign and verify as OpenBao does, and counts them.
type bao struct {
	logins, calls int
	refuse        bool // answer 403 to the next sign or verify
	jwt, sig      string
	valid         string
	body          string // the last request's body
}

func (o *bao) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	o.body = string(raw)
	var in map[string]string
	_ = json.Unmarshal(raw, &in) // a number (key_version) is left out of in
	switch r.URL.Path {
	case "/v1/auth/kubernetes/login":
		o.logins++
		if in["role"] != "access-binder" || in["jwt"] != o.jwt {
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"auth":{"client_token":"s.tok` + string(rune('0'+o.logins)) + `","lease_duration":900}}`))
		return
	case "/v1/transit/sign/access-recordings", "/v1/transit/verify/access-recordings":
	default:
		http.NotFound(w, r)
		return
	}
	o.calls++
	if raw, _ := base64.StdEncoding.DecodeString(in["input"]); o.refuse || r.Header.Get("X-Vault-Token") != "s.tok"+string(rune('0'+o.logins)) ||
		string(raw) != "the manifest\n" {
		o.refuse = false
		http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/sign/access-recordings") {
		_, _ = w.Write([]byte(`{"data":{"signature":"` + o.sig + `"}}`))
		return
	}
	if in["signature"] != o.sig {
		http.Error(w, `{"errors":["unexpected signature"]}`, http.StatusBadRequest)
		return
	}
	_, _ = w.Write([]byte(`{"data":{` + o.valid + `}}`))
}

func transit(t *testing.T, o *bao, now *time.Time) openbao.Transit {
	t.Helper()
	srv := httptest.NewServer(o)
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(o.jwt+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return openbao.Transit{Client: &openbao.Client{Addr: srv.URL + "/", Role: "access-binder", TokenFile: file, Now: func() time.Time { return *now }}, Key: "access-recordings"}
}

func TestTransit(t *testing.T) {
	now := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	o := &bao{jwt: "eyJhbGciOi.sa.token", sig: "vault:v1:MEUCIQ+abc/==", valid: `"valid":true`}
	tr := transit(t, o, &now)
	data := []byte("the manifest\n")
	sig, err := tr.Sign(ctx, data)
	if err != nil || sig != o.sig {
		t.Fatalf("Sign: %q %v", sig, err)
	}
	if strings.Contains(o.body, "key_version") {
		t.Errorf("a sign of version 0 named a key version: %s", o.body)
	}
	if ok, err := tr.Verify(ctx, data, sig); !ok || err != nil || o.logins != 1 {
		t.Fatalf("Verify: %v %v after %d logins", ok, err, o.logins)
	}
	o.valid = `"valid":false`
	if ok, err := tr.Verify(ctx, data, sig); ok || err != nil {
		t.Errorf("an invalid signature: %v %v", ok, err)
	}
	// Half the lease of 900 s later the token is renewed by a new login.
	now = now.Add(451 * time.Second)
	tr.Version = 1
	if _, err := tr.Sign(ctx, data); err != nil || o.logins != 2 {
		t.Errorf("after half the lease: %v, %d logins", err, o.logins)
	}
	if !strings.Contains(o.body, `"key_version":1`) {
		t.Errorf("a sign of version 1 did not name it: %s", o.body)
	}
	// A refused token is dropped: the call fails, the next one logs in.
	o.refuse = true
	if _, err := tr.Sign(ctx, data); err == nil || !strings.Contains(err.Error(), "transit/sign/access-recordings answered 403") {
		t.Errorf("a refused sign: %v", err)
	}
	if _, err := tr.Sign(ctx, data); err != nil || o.logins != 3 {
		t.Errorf("after a refusal: %v, %d logins", err, o.logins)
	}
	// A signature not of the transit form is not valid, and OpenBao is not asked.
	calls := o.calls
	for _, bad := range []string{"", "AAAA", "vault:v1:", "vault:v1:AA AA", "vault:x:AAAA"} {
		if ok, err := tr.Verify(ctx, data, bad); ok || err != nil {
			t.Errorf("Verify(%q): %v %v", bad, ok, err)
		}
	}
	if o.calls != calls {
		t.Errorf("OpenBao was asked of a malformed signature")
	}
	// No verdict, or an error answer, is an error, never a verdict.
	o.valid = ``
	if ok, err := tr.Verify(ctx, data, sig); ok || err == nil {
		t.Errorf("no verdict: %v %v", ok, err)
	}
	if ok, err := tr.Verify(ctx, data, "vault:v1:BBBB"); ok || err == nil || !strings.Contains(err.Error(), "answered 400") {
		t.Errorf("a 400: %v %v", ok, err)
	}
}

func TestTransitLogin(t *testing.T) {
	now := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	o := &bao{jwt: "eyJhbGciOi.sa.token", sig: "vault:v1:AAAA"}
	tr := transit(t, o, &now)
	o.jwt = "another.token"
	if _, err := tr.Sign(ctx, []byte("the manifest\n")); err == nil || !strings.Contains(err.Error(), "openbao login as role access-binder") {
		t.Errorf("a refused login: %v", err)
	}
	tr.Client.TokenFile = filepath.Join(t.TempDir(), "none")
	if _, err := tr.Sign(ctx, []byte("the manifest\n")); err == nil || !strings.Contains(err.Error(), "read the service-account token") {
		t.Errorf("no token file: %v", err)
	}
	o.sig = "not a signature"
	o.jwt = "eyJhbGciOi.sa.token"
	tr = transit(t, o, &now)
	if _, err := tr.Sign(ctx, []byte("the manifest\n")); err == nil || !strings.Contains(err.Error(), "answered no signature") {
		t.Errorf("no signature: %v", err)
	}
}

// TestRevokeAccessor (ACC-132): the revoke of a session's token is a logged-in
// write of the accessor to auth/token/revoke-accessor; OpenBao's answer to an
// accessor it does not know (200 and a warning) is no error, a refusal is.
func TestRevokeAccessor(t *testing.T) {
	now := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var in map[string]string
		_ = json.Unmarshal(raw, &in)
		switch {
		case r.URL.Path == "/v1/auth/kubernetes/login":
			_, _ = w.Write([]byte(`{"auth":{"client_token":"s.tok1","lease_duration":900}}`))
		case r.Method != http.MethodPost || r.URL.Path != "/v1/auth/token/revoke-accessor" || r.Header.Get("X-Vault-Token") != "s.tok1":
			http.NotFound(w, r)
		case in["accessor"] == "known":
			seen = append(seen, in["accessor"])
			w.WriteHeader(http.StatusNoContent)
		case in["accessor"] == "gone":
			seen = append(seen, in["accessor"])
			_, _ = w.Write([]byte(`{"warnings":["No token found with this accessor"]}`))
		default:
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
		}
	}))
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("eyJ.sa.token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &openbao.Client{Addr: srv.URL, Role: "access-binder", TokenFile: file, Now: func() time.Time { return now }}
	for _, a := range []string{"known", "gone"} {
		if err := c.RevokeAccessor(ctx, a); err != nil {
			t.Errorf("revoke %s: %v", a, err)
		}
	}
	if err := c.RevokeAccessor(ctx, "other"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("a refused revoke: %v; want the 403", err)
	}
	if strings.Join(seen, ",") != "known,gone" {
		t.Errorf("OpenBao saw the revokes %v", seen)
	}
}

// TestLookupAccessor (ACC-132): the lookup of a reported accessor is a
// logged-in write to auth/token/lookup-accessor and gives the token's
// metadata (data.meta, as OpenBao v2.7.2 answers it for a Kubernetes login);
// an accessor OpenBao does not know (400, "invalid accessor") is unknown and
// no error; a refusal (403) is an error, so the controller asks again.
func TestLookupAccessor(t *testing.T) {
	now := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var in map[string]string
		_ = json.Unmarshal(raw, &in)
		switch {
		case r.URL.Path == "/v1/auth/kubernetes/login":
			_, _ = w.Write([]byte(`{"auth":{"client_token":"s.tok1","lease_duration":900}}`))
		case r.Method != http.MethodPost || r.URL.Path != "/v1/auth/token/lookup-accessor" || r.Header.Get("X-Vault-Token") != "s.tok1":
			http.NotFound(w, r)
		case in["accessor"] == "known":
			_, _ = w.Write([]byte(`{"data":{"accessor":"known","creation_time":1795183200,"id":"","policies":["default","workload","access-session"],` +
				`"meta":{"role":"access-session-db","service_account_name":"access-session","service_account_namespace":"alpha",` +
				`"service_account_uid":"u-1","service_account_secret_name":""}}}`))
		case in["accessor"] == "unknown":
			http.Error(w, `{"errors":["invalid accessor"]}`, http.StatusBadRequest)
		default:
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
		}
	}))
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("eyJ.sa.token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &openbao.Client{Addr: srv.URL, Role: "access-binder", TokenFile: file, Now: func() time.Time { return now }}
	meta, created, known, err := c.LookupAccessor(ctx, "known")
	if err != nil || !known || meta["role"] != "access-session-db" || meta["service_account_name"] != "access-session" || meta["service_account_namespace"] != "alpha" {
		t.Errorf("a known accessor: %v %v %v", meta, known, err)
	}
	if !created.Equal(now) {
		t.Errorf("the token's creation time %v; want %v (data.creation_time)", created, now)
	}
	if meta, _, known, err := c.LookupAccessor(ctx, "unknown"); err != nil || known || meta != nil {
		t.Errorf("an unknown accessor: %v %v %v; want unknown and no error", meta, known, err)
	}
	if _, _, known, err := c.LookupAccessor(ctx, "other"); err == nil || known || !strings.Contains(err.Error(), "403") {
		t.Errorf("a refused lookup: %v %v; want the 403", known, err)
	}
}

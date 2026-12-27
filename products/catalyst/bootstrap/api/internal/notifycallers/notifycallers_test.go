package notifycallers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFromEnv(t *testing.T) {
	env := map[string]string{}
	get := func(k string) string { return env[k] }
	if FromEnv(get) != nil {
		t.Fatal("no address, but a client")
	}
	env[EnvURL] = " http://notification.example.org:8080/ "
	c := FromEnv(get)
	if c.BaseURL != "http://notification.example.org:8080" || c.TokenFile != DefaultTokenFile || c.HTTP.Timeout == 0 {
		t.Errorf("client = %+v", c)
	}
	env[EnvTokenFile] = "/other/token"
	if got := FromEnv(get).TokenFile; got != "/other/token" {
		t.Errorf("token file = %q", got)
	}
}

// TestIsCaller: the address alone, which is what the chart gives a parent, makes
// no caller.
func TestIsCaller(t *testing.T) {
	const address, file = "http://notification.example.org:8080", "/other/token"
	for name, c := range map[string]struct {
		url, file string
		want      bool
	}{
		"both":                  {address, file, true},
		"both with spaces":      {" " + address + " ", " " + file + "\n", true},
		"address only":          {address, "", false},
		"address, blank file":   {address, "  ", false},
		"token file only":       {"", file, false},
		"blank address, a file": {" ", file, false},
		"nothing":               {"", "", false},
	} {
		env := map[string]string{EnvURL: c.url, EnvTokenFile: c.file}
		if got := IsCaller(func(k string) string { return env[k] }); got != c.want {
			t.Errorf("%s: IsCaller = %v, want %v", name, got, c.want)
		}
	}
}

func TestKeysOf(t *testing.T) {
	keys, err := KeysOf("primary", []byte(`{"keys":[{"kid":"a","x":1},{"kid":"b"}]}`))
	if err != nil || len(keys) != 2 || keys[0].Cluster != "primary" || string(keys[0].JWK) != `{"kid":"a","x":1}` {
		t.Errorf("KeysOf = %v, %v", keys, err)
	}
	if _, err := KeysOf("primary", []byte(`{"keys":[]}`)); !errors.Is(err, ErrNoKeys) {
		t.Errorf("an empty set: %v", err)
	}
	if _, err := KeysOf("primary", []byte(`<html>`)); err == nil {
		t.Error("a page was read as a key set")
	}
}

func TestPutAndRemove(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	write := func(s string) {
		if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	status, answer := http.StatusNoContent, ""
	var method, path, bearer string
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path, bearer = r.Method, r.URL.Path, r.Header.Get("Authorization")
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, TokenFile: file, HTTP: srv.Client()}
	reg := Registration{DisplayName: "child.example.org", Subject: Subject, Keys: []Key{{Cluster: "primary", JWK: json.RawMessage(`{"kid":"a"}`)}}}

	write("one\n")
	if err := c.Put(context.Background(), "d1", reg); err != nil {
		t.Fatal(err)
	}
	want := `{"displayName":"child.example.org","subject":"` + Subject + `","keys":[{"cluster":"primary","jwk":{"kid":"a"}}]}`
	if method != http.MethodPut || path != "/v1/callers/d1" || bearer != "Bearer one" || string(body) != want {
		t.Errorf("sent %s %s %q %s", method, path, bearer, body)
	}
	// The token is read again at each call.
	write("two")
	if err := c.Remove(context.Background(), "d1"); err != nil || method != http.MethodDelete || bearer != "Bearer two" {
		t.Errorf("delete: %v, %s with %q", err, method, bearer)
	}

	status = http.StatusNotFound
	if err := c.Remove(context.Background(), "d1"); err != nil {
		t.Errorf("an unknown caller is removed: %v", err)
	}
	if err := c.Put(context.Background(), "d1", reg); err == nil {
		t.Error("404 on a PUT is a failure")
	}
	status, answer = http.StatusConflict, `{"error":"key-taken","message":"long text"}`
	if err := c.Put(context.Background(), "d1", reg); err == nil || !strings.HasSuffix(err.Error(), "status 409 key-taken") {
		t.Errorf("refusal = %v", err)
	}
	if err := c.Put(context.Background(), "d1", Registration{}); !errors.Is(err, ErrNoKeys) {
		t.Errorf("a registration without keys: %v", err)
	}
	write("")
	if err := c.Remove(context.Background(), "d1"); err == nil {
		t.Error("an empty token was sent")
	}
}

func TestWord(t *testing.T) {
	for in, want := range map[string]string{"quota-exceeded": "quota-exceeded", "code 000000": "", "": "", strings.Repeat("a", 41): ""} {
		if got := Word(in); got != want {
			t.Errorf("Word(%q) = %q, want %q", in, got, want)
		}
	}
}

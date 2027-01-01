package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound/outboundtest"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// tryBodies is a complete request per pack whose caller names the address.
func tryBodies(t *testing.T, address string) map[string]string {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(private, "")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for pack, credentials := range map[string]map[string]string{
		"local": {"runner_socket": "tcp://" + address},
		"given-server": {
			"server_address": address, "server_host_key": "SHA256:" + strings.Repeat("a", 43), "server_key": string(pem.EncodeToMemory(block)), "server_disks": "nvme-one",
			"object_storage_endpoint": "https://s3.example.test", "object_storage_region": "r", "object_storage_bucket": "b", "object_storage_access_key": "a", "object_storage_secret_key": "s",
		},
	} {
		b, err := json.Marshal(map[string]any{"provider": pack, "credentials": credentials})
		if err != nil {
			t.Fatal(err)
		}
		out[pack] = string(b)
	}
	return out
}

// TestTryingAGivenAddress goes through the router. A pack whose caller names
// the address is tried by a signed-in person alone, never at an address of
// this installation, and the answer for such an address is the one for a
// machine that is silent.
func TestTryingAGivenAddress(t *testing.T) {
	before := provisioner.ProvidersDir
	provisioner.ProvidersDir = filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers")
	t.Cleanup(func() { provisioner.ProvidersDir = before })

	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	open, closed := goldenDeps(), goldenDeps() // open is an installation that signs nobody in
	open.h, closed.h = handler.New(quiet), handler.New(quiet)
	closed.h.SetAuthConfig(&auth.Config{})
	call := func(d routeDeps, body string, claims *auth.Claims) (int, string) {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/credentials/validate", strings.NewReader(body))
		if claims != nil {
			r = r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, claims))
		}
		w := httptest.NewRecorder()
		buildRouter(d).ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	admin := &auth.Claims{Email: "admin@example.com", Tier: "admin"}

	l := outboundtest.Listen(t)
	_, port, _ := net.SplitHostPort(l.Addr)
	t.Run("nobody is signed in", func(t *testing.T) {
		outboundtest.StandIns(t) // the address itself would be allowed
		for pack, body := range tryBodies(t, l.Addr) {
			for name, d := range map[string]routeDeps{"sign-in": closed, "no sign-in": open} {
				for _, b := range []string{body, strings.Replace(body, `"`+pack+`"`, `" `+strings.ToUpper(pack)+` "`, 1)} {
					if code, answer := call(d, b, nil); code != http.StatusUnauthorized {
						t.Errorf("%s, %s: %d %s, want 401", pack, name, code, answer)
					}
				}
			}
		}
		l.Untouched(t)
	})
	t.Run("a viewer", func(t *testing.T) {
		outboundtest.StandIns(t)
		t.Setenv("SOVEREIGN_FQDN", "otech.example")
		for pack, body := range tryBodies(t, l.Addr) {
			if code, answer := call(open, body, &auth.Claims{Email: "viewer@example.com", Tier: "viewer"}); code != http.StatusForbidden {
				t.Errorf("%s: %d %s, want 403", pack, code, answer)
			}
		}
		l.Untouched(t)
	})
	t.Run("an address of this installation", func(t *testing.T) {
		outboundtest.StandIns(t, "127.0.0.1/32", "10.244.0.0/16", "10.43.0.0/16", "192.168.1.10/32")
		silent := tryBodies(t, "127.0.0.2:1")
		for _, host := range []string{"127.0.0.1", "169.254.10.10", "0.0.0.0", "224.0.0.5", "10.244.0.5", "10.43.0.1", "192.168.1.10"} {
			for pack, body := range tryBodies(t, host+":"+port) {
				code, answer := call(open, body, admin)
				wantCode, want := call(open, silent[pack], admin)
				if code != http.StatusServiceUnavailable || code != wantCode || answer != want {
					t.Errorf("%s at %s: %d %s, a silent machine: %d %s", pack, host, code, answer, wantCode, want)
				}
			}
		}
		l.Untouched(t)
	})
	t.Run("the pack of a cloud stays open", func(t *testing.T) {
		if code, answer := call(closed, `{"provider":"hetzner","credentials":{"hcloud_token":"0123456789"}}`, nil); code != http.StatusBadRequest {
			t.Errorf("%d %s, want 400 on the field", code, answer)
		}
	})
}

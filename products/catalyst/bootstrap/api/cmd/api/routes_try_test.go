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
	"sync"
	"testing"
	"time"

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
	call := func(router http.Handler, body string, claims *auth.Claims) (int, string) {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/credentials/validate", strings.NewReader(body))
		if claims != nil {
			r = r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, claims))
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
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
					if code, answer := call(buildRouter(d), b, nil); code != http.StatusUnauthorized {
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
			if code, answer := call(buildRouter(open), body, &auth.Claims{Email: "viewer@example.com", Tier: "viewer"}); code != http.StatusForbidden {
				t.Errorf("%s: %d %s, want 403", pack, code, answer)
			}
		}
		l.Untouched(t)
	})
	t.Run("an address of this installation", func(t *testing.T) {
		outboundtest.StandIns(t, "127.0.0.1/32", "10.244.0.0/16", "10.43.0.0/16", "192.168.1.10/32")
		router := buildRouter(open) // one for all the tries, as the API has
		type answer struct {
			code int
			body string
			took time.Duration
		}
		// At once, all of them: a given server has its whole time to answer.
		hosts := []string{"127.0.0.1", "169.254.10.10", "0.0.0.0", "224.0.0.5", "10.244.0.5", "10.43.0.1", "192.168.1.10"}
		got, answers, tries := map[string]map[string]answer{}, sync.Mutex{}, sync.WaitGroup{}
		for _, address := range append([]string{"127.0.0.2:1"}, hosts...) {
			if !strings.Contains(address, ":") {
				address += ":" + port
			}
			got[address] = map[string]answer{}
			for pack, body := range tryBodies(t, address) {
				tries.Go(func() {
					began := time.Now()
					code, text := call(router, body, admin)
					answers.Lock()
					defer answers.Unlock()
					got[address][pack] = answer{code, text, time.Since(began)}
				})
			}
		}
		tries.Wait()
		for _, host := range hosts {
			for pack, a := range got[host+":"+port] {
				silent := got["127.0.0.2:1"][pack]
				if a.code != http.StatusServiceUnavailable || a.code != silent.code || a.body != silent.body || (a.took-silent.took).Abs() > 10*time.Second {
					t.Errorf("%s at %s: %+v, a silent machine: %+v", pack, host, a, silent)
				}
			}
		}
		l.Untouched(t)
	})
	t.Run("the pack of a cloud stays open", func(t *testing.T) {
		if code, answer := call(buildRouter(closed), `{"provider":"hetzner","credentials":{"hcloud_token":"0123456789"}}`, nil); code != http.StatusBadRequest {
			t.Errorf("%d %s, want 400 on the field", code, answer)
		}
	})
}

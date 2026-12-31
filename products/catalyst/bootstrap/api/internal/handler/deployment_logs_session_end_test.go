package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/sessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sessionend"
)

// TestStreamLogsEndsWithTheKey: the live log of a deployment that still runs
// ends when the key of its reader's session is renewed. The other streams are
// in cmd/api, session_end_test.go; this one needs a deployment in flight.
func TestStreamLogsEndsWithTheKey(t *testing.T) {
	signer, err := handoverjwt.LoadOrGenerate(filepath.Join(t.TempDir(), "private.pem"), "", "https://console.site.example", 0)
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithPDM(silentLogger(), &fakePDM{})
	dep := &Deployment{ID: "dep-1", Status: "provisioning", StartedAt: time.Now(),
		eventsCh: make(chan provisioner.Event, 1), done: make(chan struct{})}
	h.deployments.Store(dep.ID, dep)
	r := chi.NewRouter()
	r.Use(auth.RequireSession(&auth.Config{LocalSigner: signer, LocalIssuer: "https://console.site.example"}, h.log))
	r.Get("/api/v1/deployments/{id}/logs", h.StreamLogs)
	srv := httptest.NewServer(r)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	session := func() string {
		token, err := signer.SignCustomClaims(jwt.MapClaims{"iss": "https://console.site.example", "sub": "op@site.example",
			"email": "op@site.example", "tier": "owner", "typ": sessions.TypSession, "exp": time.Now().Add(time.Hour).Unix()})
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	open := func(token string) *http.Response {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/deployments/dep-1/logs", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	old := session()
	resp := open(old)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	dep.eventsCh <- provisioner.Event{Phase: "tofu", Message: "a live line"}
	first := make([]byte, 4096)
	if n, err := resp.Body.Read(first); err != nil || !strings.Contains(string(first[:n]), "a live line") {
		t.Fatalf("the live log: %q %v", first[:n], err)
	}
	if _, _, err := signer.Renew(nil); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(resp.Body)
	if err != nil || !strings.Contains(string(rest), "event: "+sessionend.Event) || strings.Contains(string(rest), "event: done") {
		t.Fatalf("the log ends with %q, %v", rest, err)
	}
	for token, want := range map[string]int{old: http.StatusUnauthorized, session(): http.StatusOK} {
		again := open(token)
		if again.StatusCode != want {
			t.Errorf("opened again: %d, want %d", again.StatusCode, want)
		}
		_ = again.Body.Close()
	}
}

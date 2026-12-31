package signinapp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/keycloak"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/secretfile"
)

const (
	id = "3f2b8c1e-5a4d-4e6f-9b70-1c2d3e4f5a6b"
	// part is id as the realm writes it into its state: the 16 bytes, base64url.
	part = "PyuMHlpNTm-bcBwtPk9aaw"
)

// ask sends the request and returns the name of the answer.
func ask(t *testing.T, h *Handler, state string) string {
	t.Helper()
	return answer(t, h, state)["name"]
}

// answer sends the request and returns the whole answer.
func answer(t *testing.T, h *Handler, state string) map[string]string {
	t.Helper()
	w := httptest.NewRecorder()
	h.HandleName(w, httptest.NewRequest(http.MethodGet, "/api/v1/auth/application?state="+url.QueryEscape(state), nil))
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("answer = %d %v", w.Code, w.Header())
	}
	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got) != 2 {
		t.Fatalf("body %q (%v), want name and address alone", w.Body, err)
	}
	return got
}

func registered(c keycloak.OIDCClient, err error) *Handler {
	return newHandler(func(_ context.Context, asked string) (keycloak.OIDCClient, error) {
		if asked != id {
			return keycloak.OIDCClient{}, keycloak.ErrClientNotFound
		}
		return c, err
	})
}

func TestNamesTheRegisteredClient(t *testing.T) {
	h := registered(keycloak.OIDCClient{Name: " Agenity ", Enabled: true}, nil)
	for _, state := range []string{"random.tab." + part, "random.tab." + part + ".data", "random.tab." + part + ".da.ta"} {
		if got := ask(t, h, state); got != "Agenity" {
			t.Errorf("state %q: name %q, want Agenity", state, got)
		}
	}
}

// The names the charts register pass the limit on a name's form.
func TestNamesOfTheChartsAreShown(t *testing.T) {
	for _, name := range []string{"PowerDNS-Admin", "Apache Guacamole", "Langfuse (acme)", "WordPress (site.acme.example.com)", "Bücher & Co.", strings.Repeat("é", maxName)} {
		if got := ask(t, registered(keycloak.OIDCClient{Name: name, Enabled: true}, nil), "random.tab."+part); got != name {
			t.Errorf("name %q, want %q", got, name)
		}
	}
}

// Whoever writes a link writes its state, so nothing of the state is ever a
// name, and one that holds no id does not reach the realm.
func TestAStateWithoutAnIDIsNotLookedUp(t *testing.T) {
	h := newHandler(func(_ context.Context, asked string) (keycloak.OIDCClient, error) {
		t.Errorf("the realm was asked for %q", asked)
		return keycloak.OIDCClient{Name: asked, Enabled: true}, nil
	})
	for _, state := range []string{
		"", "random", "random.tab", "random.tab.", part, "random." + part + ".tab",
		"random.tab.Agenity", "random.tab." + id, "random.tab." + part + "==", "random.tab." + part + "AAAA",
		"random.tab.YWdlbml0eQ", // "agenity": the client's own id is not accepted
	} {
		if got := ask(t, h, state); got != "" {
			t.Errorf("state %q: name %q, want none", state, got)
		}
	}
}

func TestNamesNothing(t *testing.T) {
	for reason, h := range map[string]*Handler{
		"unknown client":  registered(keycloak.OIDCClient{}, keycloak.ErrClientNotFound),
		"disabled client": registered(keycloak.OIDCClient{Name: "Agenity"}, nil),
		"no name":         registered(keycloak.OIDCClient{ClientID: "agenity", Enabled: true}, nil),
		"too long":        registered(keycloak.OIDCClient{Name: strings.Repeat("a", maxName+1), Enabled: true}, nil),
		"an address":      registered(keycloak.OIDCClient{Name: "Go to https://example.com", Enabled: true}, nil),
		"two lines":       registered(keycloak.OIDCClient{Name: "Agenity\nexpired", Enabled: true}, nil),
		"turned text":     registered(keycloak.OIDCClient{Name: "Agenity\u202e", Enabled: true}, nil),
		"message key":     registered(keycloak.OIDCClient{Name: "${client_account}", Enabled: true}, nil),
		"realm is down":   registered(keycloak.OIDCClient{Name: "Agenity", Enabled: true}, errors.New("no answer")),
	} {
		if got := ask(t, h, "random.tab."+part); got != "" {
			t.Errorf("%s: name %q, want none", reason, got)
		}
	}
}

func TestTheLookupHasADeadlineAndALimit(t *testing.T) {
	h := newHandler(func(ctx context.Context, _ string) (keycloak.OIDCClient, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("the lookup may last for ever")
		}
		return keycloak.OIDCClient{Name: "Agenity", Enabled: true}, nil
	})
	state := "random.tab." + part
	for range maxLookups {
		h.slots <- struct{}{}
	}
	if got := ask(t, h, state); got != "" {
		t.Errorf("beyond the limit: name %q, want none", got)
	}
	<-h.slots
	for range 2 { // a finished lookup gives its place back
		if got := ask(t, h, state); got != "Agenity" {
			t.Errorf("name %q, want Agenity", got)
		}
	}
}

// The handler of the route asks the realm's admin API for the client with the
// id, as the server's own client.
func TestAsksTheRealm(t *testing.T) {
	attributes := `{}`
	realm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/realms/sovereign/protocol/openid-connect/token":
			if user, pass, ok := r.BasicAuth(); r.FormValue("client_id") != "catalyst-api-server" && (!ok || user != "catalyst-api-server" || pass == "") {
				t.Errorf("token request by %q", r.FormValue("client_id"))
			}
			_, _ = w.Write([]byte(`{"access_token":"made-up"}`))
		case "/admin/realms/sovereign/clients/" + id:
			_, _ = w.Write([]byte(`{"id":"` + id + `","clientId":"grafana","name":"Grafana","enabled":true,"redirectUris":["https://grafana.example.com/*"],"attributes":` + attributes + `}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer realm.Close()
	t.Setenv("CATALYST_KC_ADDR", realm.URL)
	t.Setenv("CATALYST_KC_REALM", "")
	t.Setenv("CATALYST_KC_SA_CLIENT_ID", "")
	t.Setenv("SOVEREIGN_FQDN", "example.com")
	old := secretfile.ServerDir
	secretfile.ServerDir = t.TempDir()
	t.Cleanup(func() { secretfile.ServerDir = old })

	if got := ask(t, New(), "random.tab."+part); got != "" {
		t.Errorf("without the server's secret: name %q, want none", got)
	}
	if err := os.WriteFile(filepath.Join(secretfile.ServerDir, secretfile.ClientSecretKey), []byte("made-up"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := answer(t, New(), "random.tab."+part); got["name"] != "Grafana" || got["address"] != "" {
		t.Errorf("no public page is named: answer %q, want the name alone", got)
	}
	attributes = `{"bp-sso-bridge.public-page":"https://grafana.example.com/public"}`
	if got := answer(t, New(), "random.tab."+part); got["name"] != "Grafana" || got["address"] != "https://grafana.example.com/public" {
		t.Errorf("a public page is named: answer %q, want Grafana and that page", got)
	}
	attributes = `{"bp-sso-bridge.public-page":"https://grafana.example.com/public","bp-sso-bridge.owner-namespace":"acme"}`
	if got := answer(t, New(), "random.tab."+part); got["name"] != "Grafana" || got["address"] != "" {
		t.Errorf("registered by a namespace: answer %q, want the name alone", got)
	}
}

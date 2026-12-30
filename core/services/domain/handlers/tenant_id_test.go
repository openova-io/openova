package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/orgroutes"
)

const (
	ownOrg   = "3f0c1a52-7f0e-4a1b-9d53-0a6f5b1c2d3e"
	otherOrg = "8b9d2c10-1c44-4c57-a0de-6f2e7a9b4c5d"
)

// tenantServiceRoutes answers as the tenant service does: an Organization to
// its member only, and a route that asks for no membership to everybody. asked
// collects the paths of every request.
func tenantServiceRoutes(t *testing.T, asked *[]string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+orgroutes.Organization, func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != ownOrg {
			w.WriteHeader(http.StatusForbidden)
		}
	})
	mux.HandleFunc("GET /tenant/check-slug/{slug}", func(http.ResponseWriter, *http.Request) {})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*asked = append(*asked, r.URL.Path)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// tenantIDRoutes are the three routes that take the Organization from the
// request. Each call carries nothing else that is valid, so that an authorised
// one ends before (400) or at (panic) the store, of which there is none here.
var tenantIDRoutes = map[string]func(id string) *http.Request{
	"POST /domain/subdomains": func(id string) *http.Request {
		return jsonRequest("/domain/subdomains", map[string]string{"tenant_id": id, "subdomain": "-", "tld": "-"})
	},
	"POST /domain/byod": func(id string) *http.Request {
		return jsonRequest("/domain/byod", map[string]string{"tenant_id": id, "domain": ""})
	},
	"GET /domain/domains/{tenantId}": func(id string) *http.Request {
		return httptest.NewRequest(http.MethodGet, "/domain/domains/"+url.PathEscape(id), nil)
	},
}

func jsonRequest(path string, body map[string]string) *http.Request {
	b, _ := json.Marshal(body)
	return httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(b)))
}

// refused calls the route as a signed-in user and says whether the caller was
// turned away before the handler went on with the id.
func refused(h *Handler, req *http.Request) (turnedAway bool, answer string) {
	rec := httptest.NewRecorder()
	defer func() {
		if recover() != nil {
			turnedAway, answer = false, "the store was asked"
		}
	}()
	req.Header.Set("Authorization", "Bearer x")
	h.Routes().ServeHTTP(rec, req.WithContext(ctxWithClaims("user-A", "member")))
	answer = strings.TrimSpace(rec.Body.String())
	if rec.Code == http.StatusMovedPermanently || rec.Code == http.StatusTemporaryRedirect {
		return true, answer // the mux: "." and ".." are no id of the path route
	}
	return rec.Code == http.StatusForbidden || strings.Contains(answer, "tenant id is not valid"), answer
}

func testTenantIDRoute(t *testing.T, route string) {
	var asked []string
	h := &Handler{TenantURL: tenantServiceRoutes(t, &asked).URL, TenantClient: http.DefaultClient}
	call := tenantIDRoutes[route]

	if away, answer := refused(h, call(ownOrg)); away {
		t.Errorf("a member's own Organization: refused with %s", answer)
	}
	if away, answer := refused(h, call(otherOrg)); !away {
		t.Errorf("another Organization: passed with %s", answer)
	}
	for _, id := range []string{
		"../check-slug/x",
		"../../tenant/check-slug/x",
		otherOrg + "/../" + ownOrg,
		ownOrg + "?" + otherOrg,
		ownOrg + "#" + otherOrg,
		ownOrg + "/",
		ownOrg + " ",
		ownOrg + "\n",
		"..%2Fcheck-slug%2Fx",
		"..",
		".",
		"x",
		strings.ToUpper(ownOrg),
	} {
		asked = nil
		if away, answer := refused(h, call(id)); !away {
			t.Errorf("id %q: passed with %s", id, answer)
		}
		if len(asked) != 0 {
			t.Errorf("id %q: the tenant service was asked %q, want no question", id, asked)
		}
	}
}

func TestRegisterSubdomain_OnlyAnIssuedTenantID(t *testing.T) {
	testTenantIDRoute(t, "POST /domain/subdomains")
}

func TestRegisterBYOD_OnlyAnIssuedTenantID(t *testing.T) {
	testTenantIDRoute(t, "POST /domain/byod")
}

func TestListDomains_OnlyAnIssuedTenantID(t *testing.T) {
	testTenantIDRoute(t, "GET /domain/domains/{tenantId}")
}

// The membership call names the id as one part of the path, whatever it holds.
func TestCheckTenantMembership_EscapesTheID(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.RequestURI }))
	defer srv.Close()
	h := &Handler{TenantURL: srv.URL, TenantClient: http.DefaultClient}
	h.checkTenantMembership(context.Background(), "Bearer x", "a/b?c#d")
	if want := orgroutes.Path(orgroutes.Organization, "a/b?c#d"); got != want || strings.ContainsAny(got, "?#") {
		t.Errorf("the tenant service was asked for %q, want %q", got, want)
	}
}

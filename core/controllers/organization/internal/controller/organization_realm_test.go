package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// The whole life of a realm runs against a real Keycloak in
// organization_realm_integration_test.go. These tests hold the refusals, for
// which a server that answers one thing is enough.

// refusingKC answers from a table of "METHOD path" and 404 for the rest.
type refusingKC struct {
	mu      sync.Mutex
	answers map[string]kcAnswer
	seen    []string
}

type kcAnswer struct {
	status int
	body   string
}

func (r *refusingKC) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if strings.HasSuffix(req.URL.Path, "/protocol/openid-connect/token") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"t","expires_in":60}`))
		return
	}
	call := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/admin/realms")
	r.seen = append(r.seen, call)
	a, known := r.answers[call]
	if !known {
		a = kcAnswer{status: http.StatusNotFound, body: `{}`}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(a.status)
	_, _ = w.Write([]byte(a.body))
}

// sent lists the calls that change something.
func (r *refusingKC) sent() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, c := range r.seen {
		if !strings.HasPrefix(c, http.MethodGet+" ") {
			out = append(out, c)
		}
	}
	return out
}

// registrarBook is a store of registrar secrets that counts removals.
type registrarBook struct {
	deleted []string
	err     error
}

func (b *registrarBook) Version(context.Context, string) (string, error) { return "", b.err }
func (b *registrarBook) Put(context.Context, string, string, string) (string, error) {
	return "1", b.err
}
func (b *registrarBook) Delete(_ context.Context, slug string) error {
	b.deleted = append(b.deleted, slug)
	return b.err
}

func refusingRealms(t *testing.T, answers map[string]kcAnswer, book *registrarBook) (*refusingKC, *LiveOrganizationRealms) {
	t.Helper()
	kc := &refusingKC{answers: answers}
	srv := httptest.NewServer(kc)
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "client-secret")
	if err := os.WriteFile(file, []byte("for-this-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sovereign := NewLiveKeycloak(srv.URL, "sovereign", "catalyst-api-server", "for-this-test")
	return kc, NewLiveOrganizationRealms(sovereign, "organization-realms", file, "https://auth.example.com/", book)
}

func TestRealmMembersReadsTheRoster(t *testing.T) {
	org := &orgapi.Organization{}
	org.Spec.Owners = []orgapi.OrganizationOwner{
		{Email: " First@Example.com ", Role: "viewer"},
		{Email: "ops@example.com", Role: "Developer"},
		{Email: "", Role: "owner"},
		{Email: "first@example.com", Role: "admin"},
		{Email: "ops@example.com", Role: "viewer"},
		{Email: "odd@example.com", Role: "superuser"},
		{Email: "owner@example.com", Role: "owner"},
	}
	want := []RealmMember{
		{Email: "first@example.com", Group: "org-admins"},
		{Email: "ops@example.com", Group: "org-ops"},
		{Email: "odd@example.com", Group: "org-viewers"},
		{Email: "owner@example.com", Group: "org-admins"},
	}
	if got := realmMembers(org); !reflect.DeepEqual(got, want) {
		t.Errorf("members = %+v, want %+v", got, want)
	}
	if got := realmMembers(&orgapi.Organization{}); len(got) != 0 {
		t.Errorf("an Organization without a roster has members %+v", got)
	}
}

// An Organization may be called what the Sovereign calls its own realm. That
// realm is then neither written nor removed, and the removal of the
// Organization goes on.
func TestTheSovereignsOwnRealmsAreNoOrganizations(t *testing.T) {
	for _, slug := range []string{"", "master", "sovereign"} {
		book := &registrarBook{}
		kc, realms := refusingRealms(t, nil, book)
		if _, err := realms.EnsureRealm(context.Background(), OrganizationRealm{Slug: slug}); !errors.Is(err, errReservedRealm) {
			t.Errorf("realm %q: %v, want the name refused", slug, err)
		}
		if err := realms.DeleteRealm(context.Background(), slug); err != nil {
			t.Errorf("realm %q holds the removal of its Organization: %v", slug, err)
		}
		if len(kc.seen) > 0 || len(book.deleted) > 0 {
			t.Errorf("realm %q: Keycloak was called %v, the store %v", slug, kc.seen, book.deleted)
		}
	}
}

// A realm that somebody else made is reported and left as it is, whether
// Keycloak refuses the look or only the change.
func TestARealmOfSomebodyElseIsLeftAlone(t *testing.T) {
	refused := kcAnswer{http.StatusForbidden, `{"error":"HTTP 403 Forbidden"}`}
	for name, answers := range map[string]map[string]kcAnswer{
		"refused at the look":   {"GET /acme": refused, "DELETE /acme": refused},
		"refused at the change": {"GET /acme": {http.StatusOK, `{"realm":"acme"}`}, "PUT /acme": refused, "DELETE /acme": refused},
		"marked as another's": {
			"GET /acme":    {http.StatusOK, `{"realm":"acme","attributes":{"` + organizationAttribute + `":"globex"}}`},
			"DELETE /acme": {http.StatusNoContent, ``},
		},
	} {
		t.Run(name, func(t *testing.T) {
			book := &registrarBook{}
			kc, realms := refusingRealms(t, answers, book)
			got, err := realms.EnsureRealm(context.Background(), OrganizationRealm{Slug: "acme"})
			if !errors.Is(err, errRealmNotOurs) || got != "" {
				t.Errorf("EnsureRealm = %q, %v; want errRealmNotOurs and no realm name", got, err)
			}
			for _, c := range kc.sent() {
				if c != "PUT /acme" {
					t.Errorf("something was written after the refusal: %s", c)
				}
			}
			if err := realms.DeleteRealm(context.Background(), "acme"); !errors.Is(err, errRealmNotOurs) {
				t.Errorf("DeleteRealm = %v, want errRealmNotOurs", err)
			}
			if len(book.deleted) > 0 {
				t.Errorf("the registrar secret was removed although the realm stands")
			}
		})
	}
}

// A removal that was cut short is run again: what is gone already is no fault.
func TestTheRemovalOfARealmMayRunAgain(t *testing.T) {
	book := &registrarBook{}
	kc, realms := refusingRealms(t, map[string]kcAnswer{"GET /sovereign/clients": {http.StatusOK, `[]`}}, book)
	if err := realms.DeleteRealm(context.Background(), "acme"); err != nil {
		t.Errorf("the second removal failed: %v", err)
	}
	if got := kc.sent(); !reflect.DeepEqual(got, []string{"DELETE /acme"}) {
		t.Errorf("sent %v", got)
	}
	if !reflect.DeepEqual(book.deleted, []string{"acme"}) {
		t.Errorf("the store was asked to remove %v", book.deleted)
	}

	book.err = errors.New("the store does not answer")
	if err := realms.DeleteRealm(context.Background(), "acme"); err == nil {
		t.Error("the removal is reported done although the registrar secret could not be removed")
	}
}

// A client of the Sovereign's realm that carries the broker's name but is not
// this Organization's stays when the Organization goes.
func TestTheRemovalLeavesAForeignClient(t *testing.T) {
	for name, tc := range map[string]struct {
		attributes string
		want       []string
	}{
		"foreign": {`{}`, []string{"DELETE /acme"}},
		"own":     {`{"` + organizationAttribute + `":"acme"}`, []string{"DELETE /acme", "DELETE /sovereign/clients/c1"}},
	} {
		t.Run(name, func(t *testing.T) {
			kc, realms := refusingRealms(t, map[string]kcAnswer{
				"GET /sovereign/clients":       {http.StatusOK, `[{"id":"c1","clientId":"acme-broker","attributes":` + tc.attributes + `}]`},
				"DELETE /sovereign/clients/c1": {http.StatusNoContent, ``},
			}, &registrarBook{})
			if err := realms.DeleteRealm(context.Background(), "acme"); err != nil {
				t.Fatal(err)
			}
			if got := kc.sent(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("sent %v, want %v", got, tc.want)
			}
		})
	}
}

// The master client's secret is a mounted file. While it is missing or empty
// nothing is sent, and the error names the file and no secret.
func TestTheMasterSecretIsReadFromItsFileEachTime(t *testing.T) {
	kc, realms := refusingRealms(t, map[string]kcAnswer{"GET /sovereign/clients": {http.StatusOK, `[]`}}, &registrarBook{})
	file := realms.master.secretFile
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := realms.DeleteRealm(context.Background(), "acme"); err == nil || !strings.Contains(err.Error(), file) {
		t.Errorf("an empty secret file gives %v, want an error that names it", err)
	}
	if len(kc.seen) > 0 {
		t.Errorf("Keycloak was called: %v", kc.seen)
	}
	if err := os.WriteFile(file, []byte("rotated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := realms.DeleteRealm(context.Background(), "acme"); err != nil {
		t.Errorf("the rotated secret is not taken up: %v", err)
	}
}

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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

// registrarBook is the registrar secrets of every region; down is a region
// whose store does not answer.
type registrarBook struct {
	stored  map[string]string // region/slug → secret
	puts    []string
	deleted []string
	down    string
	err     error
}

func (b *registrarBook) fault(region string) error {
	if b.down != "" && region == b.down {
		return errors.New("no answer")
	}
	return b.err
}

func (b *registrarBook) Version(_ context.Context, region, slug string) (string, error) {
	if err := b.fault(region); err != nil || b.stored[region+"/"+slug] == "" {
		return "", err
	}
	return "1", nil
}

func (b *registrarBook) Put(_ context.Context, region, slug, _, secret string) (string, error) {
	if err := b.fault(region); err != nil {
		return "", err
	}
	if b.stored == nil {
		b.stored = map[string]string{}
	}
	b.stored[region+"/"+slug] = secret
	b.puts = append(b.puts, region+"/"+slug)
	return "1", nil
}

func (b *registrarBook) Delete(_ context.Context, region, slug string) error {
	b.deleted = append(b.deleted, region+"/"+slug)
	return b.fault(region)
}

func refusingRealms(t *testing.T, answers map[string]kcAnswer, book *registrarBook, peers ...string) (*refusingKC, *LiveOrganizationRealms) {
	t.Helper()
	kc := &refusingKC{answers: answers}
	srv := httptest.NewServer(kc)
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "client-secret")
	if err := os.WriteFile(file, []byte("for-this-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sovereign := NewLiveKeycloak(srv.URL, "sovereign", "catalyst-api-server", "for-this-test")
	return kc, NewLiveOrganizationRealms(sovereign, "organization-realms", file, "https://auth.example.com/", book, "region-a", append([]string{"region-a"}, peers...))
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
	if !reflect.DeepEqual(book.deleted, []string{"region-a/acme"}) {
		t.Errorf("the store was asked to remove %v", book.deleted)
	}

	book.err = errors.New("the store does not answer")
	if err := realms.DeleteRealm(context.Background(), "acme"); err == nil {
		t.Error("the removal is reported done although the registrar secret could not be removed")
	}
}

// The removal asks the store of every region, also after one did not answer,
// and is done only when all are.
func TestTheRemovalReachesEveryRegion(t *testing.T) {
	book := &registrarBook{down: "region-b"}
	_, realms := refusingRealms(t, map[string]kcAnswer{"GET /sovereign/clients": {http.StatusOK, `[]`}}, book, "region-b", "region-c")
	if err := realms.DeleteRealm(context.Background(), "acme"); err == nil || !strings.Contains(err.Error(), "region-b") {
		t.Errorf("DeleteRealm = %v, want an error that names region-b", err)
	}
	if want := []string{"region-a/acme", "region-b/acme", "region-c/acme"}; !reflect.DeepEqual(book.deleted, want) {
		t.Errorf("asked %v, want %v", book.deleted, want)
	}
	book.down = ""
	if err := realms.DeleteRealm(context.Background(), "acme"); err != nil {
		t.Error(err)
	}
}

// The registrar's secret goes into the store of every region. The own region's
// store must answer; a peer that does not is named and holds nothing else, and
// it is asked again, alone, on the next pass.
func TestTheRegistrarIsStoredInEveryRegion(t *testing.T) {
	ctx := context.Background()
	const secret = "for-this-test"
	book := &registrarBook{down: "region-b"}
	_, realms := refusingRealms(t, nil, book, "region-b", "region-c")
	pass := &realmPass{LiveOrganizationRealms: realms, want: OrganizationRealm{Slug: "acme"}, piece: "registrar"}

	marks, err := pass.storeRegistrarEverywhere(ctx, secret, nil)
	if err != nil {
		t.Fatal(err)
	}
	mark := "1:" + fingerprint(secret)
	want := map[string]any{registrarMarkName("region-a"): mark, registrarMarkName("region-c"): mark}
	if !reflect.DeepEqual(marks, want) {
		t.Errorf("marks = %v, want %v", marks, want)
	}
	if len(pass.peers) != 1 || !strings.Contains(pass.peers[0].Error(), "region-b") {
		t.Errorf("peers = %v, want region-b alone", pass.peers)
	}

	book.down, book.puts, pass.peers = "", nil, nil
	if marks, err = pass.storeRegistrarEverywhere(ctx, secret, want); err != nil || len(pass.peers) > 0 {
		t.Fatal(err, pass.peers)
	}
	if !reflect.DeepEqual(book.puts, []string{"region-b/acme"}) || !reflect.DeepEqual(marks, map[string]any{registrarMarkName("region-b"): mark}) {
		t.Errorf("wrote %v with marks %v, want region-b alone", book.puts, marks)
	}

	book.down = "region-a"
	if _, err = pass.storeRegistrarEverywhere(ctx, secret, want); err == nil {
		t.Error("the own region's store does not answer and nothing is said")
	}
}

// A region without an id has no peers: its store is asked as its own.
func TestARegionWithoutAnIDHasNoPeers(t *testing.T) {
	l := NewLiveOrganizationRealms(NewLiveKeycloak("http://keycloak.example", "sovereign", "s", ""), "c", "f", "https://auth.example.com", nil, "", []string{"region-a"})
	if !reflect.DeepEqual(l.regions, []string{""}) {
		t.Errorf("regions = %q", l.regions)
	}
}

// peerless is a Realms whose realm stands while a peer region is not served.
type peerless struct{ OrganizationRealms }

func (peerless) EnsureRealm(_ context.Context, w OrganizationRealm) (string, error) {
	return w.Slug, &RealmOpenError{errors.New("region region-b: no answer")}
}

// A pass that ends at an earlier piece still says which accounts wait for a
// person, and which piece ended it. One that could not count them says what the
// pass before it said, and no more than that.
func TestTheAccountsThatWaitAreNamedByAFailedPassToo(t *testing.T) {
	account := func(mark string) string {
		return `{"id":"` + mark + `","username":"x","enabled":false,"attributes":{"` + mark + `":["acme"]}}`
	}
	realm := kcAnswer{http.StatusOK, `{"realm":"acme","attributes":{"` + organizationAttribute + `":"acme"}}`}
	users := kcAnswer{http.StatusOK, `[` + account(setAsideAttribute) + `,` + account(switchedOffAttribute) + `]`}
	down := kcAnswer{http.StatusServiceUnavailable, `{}`}
	earlier := "realm acme: user profile: HTTP 500\n2 wait by " + setAsideAttribute + "\nsomebody: refused\n3 wait by " + switchedOffAttribute
	for name, tc := range map[string]struct {
		answers map[string]kcAnswer
		want    []string // the beginning of each line
	}{
		"a later piece fails": {
			map[string]kcAnswer{"GET /acme": realm, "PUT /acme": {http.StatusNoContent, ``}, "GET /acme/users": users, "GET /acme/users/profile": down},
			[]string{"realm acme: user profile: ", "1 of the members' accounts", "1 of the accounts that applications"}},
		"none waits any more": {
			map[string]kcAnswer{"GET /acme": realm, "PUT /acme": {http.StatusNoContent, ``}, "GET /acme/users": {http.StatusOK, `[]`}, "GET /acme/users/profile": down},
			[]string{"realm acme: user profile: "}},
		"the accounts cannot be read": {
			map[string]kcAnswer{"GET /acme": realm, "PUT /acme": {http.StatusNoContent, ``}, "GET /acme/users": down, "GET /acme/users/profile": down},
			[]string{"realm acme: user profile: ", "2 wait by", "3 wait by"}},
		"the realm cannot be read": {
			map[string]kcAnswer{"GET /acme": down, "GET /acme/users": users}, []string{"realm acme: settings: ", "2 wait by", "3 wait by"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, realms := refusingRealms(t, tc.answers, &registrarBook{})
			org := sampleOrg()
			org.Spec.Slug = "acme"
			org.Status.PerOrgRealm = orgapi.PerOrgRealmStatus{RealmName: "acme", State: "Ready", LastError: earlier}
			got, ok := (&Reconciler{PerOrgRealmEnabled: true, Realms: realms}).reconcilePerOrgRealm(context.Background(), org, nil)
			lines := strings.Split(got.LastError, "\n")
			same := slices.EqualFunc(lines, tc.want, strings.HasPrefix)
			if ok || !same {
				t.Errorf("ok %v, the status says\n%s\nwant the lines %q", ok, got.LastError, tc.want)
			}
		})
	}
}

// A message too long for the status loses whole sentences, those of the accounts
// that wait last of all, and says how many.
func TestAMessageTooLongSaysHowManyMore(t *testing.T) {
	var all []error
	for i := range 40 {
		all = append(all, fmt.Errorf("person-%d@bank.example: %s", i, strings.Repeat("ö", 200)))
	}
	all = append(all, errors.New("2 wait by "+setAsideAttribute), errors.New("3 wait by "+switchedOffAttribute))
	got := realmMessage(errors.Join(all...), "")
	lines := strings.Split(got, "\n")
	n := len(lines)
	if size := len([]rune(got)); size > realmMessageMax || n < 15 {
		t.Fatalf("%d characters in %d lines", size, n)
	}
	for i, line := range lines[:n-3] {
		if line != all[i].Error() {
			t.Errorf("line %d is %q", i, line)
		}
	}
	if want := []string{all[40].Error(), all[41].Error(), fmt.Sprintf("and %d more, which show when those above are settled", 42-(n-1))}; !slices.Equal(lines[n-3:], want) {
		t.Errorf("it ends with %q, want %q", lines[n-3:], want)
	}
	if got := realmMessage(errors.New(strings.Repeat("x", 5000)), ""); len(got) != 1024 {
		t.Errorf("one endless sentence became %d characters", len(got))
	}
	short := errors.Join(all[:3]...)
	if got := realmMessage(short, "4 wait by "+setAsideAttribute); got != short.Error() {
		t.Errorf("a short one of a pass that counted became %q", got)
	}
}

// People sign in although a peer region has not got the registrar: the realm
// is Ready, and the condition names the region.
func TestAPeerRegionThatIsNotServedLeavesTheRealmReady(t *testing.T) {
	r := &Reconciler{PerOrgRealmEnabled: true, Realms: peerless{}}
	got, ok := r.reconcilePerOrgRealm(context.Background(), sampleOrg(), nil)
	if !ok || got.State != "Ready" || got.RealmName == "" || !strings.Contains(got.LastError, "region-b") {
		t.Errorf("status = %+v, %v", got, ok)
	}
	if c := perOrgRealmCondition(got); c.Status != "True" || !strings.Contains(c.Message, "region-b") {
		t.Errorf("condition = %+v", c)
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

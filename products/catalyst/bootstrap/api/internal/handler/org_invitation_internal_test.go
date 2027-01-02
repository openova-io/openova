package handler

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgintake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// invitationFixture is an installation with the Organization zeta, whose
// record names nobody but its owner, and the log of the handler.
func invitationFixture(t *testing.T) (*intakeFixture, *bytes.Buffer) {
	t.Helper()
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ans)
	}
	installTokenReviewReactor(t, f.core, orgintake.OrganizationsServiceAccount, orgintake.Audience)
	f.h.SetSovereignDepsFactory(func() (*sovereignDeps, error) { return &sovereignDeps{dyn: f.dyn}, nil })
	var log bytes.Buffer
	f.h.log = slog.New(slog.NewTextHandler(&log, nil))
	return f, &log
}

// invitation is the last day the service's reading route gives the person.
func (f *intakeFixture) invitation(t *testing.T, slug, tenantID, email string) (day string, found bool, code int) {
	t.Helper()
	r := chi.NewRouter()
	r.Get(orgmembers.RecordSetPattern, f.rt.HandleListMembers)
	req := httptest.NewRequest(http.MethodGet, orgmembers.RecordRead(slug, tenantID), nil)
	req.Header.Set("Authorization", organizationsBearer)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	var people orgmembers.RecordPeople
	if err := json.Unmarshal(rec.Body.Bytes(), &people); err != nil {
		t.Fatalf("the answer is not JSON: %q", rec.Body)
	}
	for _, p := range people.People {
		if p.Email == email {
			return p.InvitedUntil, true, rec.Code
		}
	}
	return "", false, rec.Code
}

func (f *intakeFixture) enter(email string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/pin/verify", nil)
	if admitToOrg(f.h, w, r, orgaccess.Scope{Org: "zeta", TenantID: "tenant-zeta", Namespace: "zeta"}, email) {
		w.WriteHeader(http.StatusOK)
	}
	return w
}

// until writes the person's last day into the record's file and the running
// object, or takes it out when day is "".
func (f *intakeFixture) until(t *testing.T, email, day string) {
	t.Helper()
	zeta := f.dyn.Resource(organizationGVR())
	obj, err := zeta.Get(t.Context(), "zeta", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	owners, _, _ := unstructured.NestedSlice(obj.Object, "spec", "owners")
	for _, o := range owners {
		if m := o.(map[string]interface{}); m["email"] == email {
			if m["invitedUntil"] = day; day == "" {
				delete(m, "invitedUntil")
			}
		}
	}
	if err := unstructured.SetNestedSlice(obj.Object, owners, "spec", "owners"); err != nil {
		t.Fatal(err)
	}
	if _, err := zeta.Update(t.Context(), obj, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	putOrgFile(t, f.org, "zeta", f.dyn)
}

func TestInvitation_TheFirstSignInAcceptsItAndAnEndedOneIsRefused(t *testing.T) {
	f, log := invitationFixture(t)
	const person = "invited.person@example.test"
	invite := orgmembers.RecordChange{TenantID: "tenant-zeta", Email: person, Role: orgmembers.RoleViewer}
	send := func() {
		t.Helper()
		if code, ans := f.member(t, orgmembers.RecordSet("zeta"), organizationsBearer, invite); code != http.StatusOK && code != http.StatusAccepted {
			t.Fatalf("invite: %d %v", code, ans)
		}
	}
	send()
	if day, found, code := f.invitation(t, "zeta", "tenant-zeta", person); !found || code != http.StatusOK || day != orgmembers.LastDay(time.Now()) {
		t.Fatalf("the Team page reads %q, %v, %d", day, found, code)
	}
	if _, found, code := f.invitation(t, "zeta", "tenant-other", person); found || code != http.StatusConflict {
		t.Fatalf("another Organization's id reads the record: %v, %d", found, code)
	}

	f.until(t, person, time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly))
	refused := f.enter(person)
	wantAnswer(t, refused, http.StatusForbidden, orgmembers.InvitationEnded)
	if !strings.Contains(refused.Body.String(), orgmembers.InvitationEndedText) {
		t.Errorf("the refusal has no sentence: %s", refused.Body)
	}
	open := &auth.Claims{Email: person, Tier: orgScopedTier, Org: "zeta"}
	wantAnswer(t, guarded(f.h, orgScopeGuardTestHandler, http.MethodGet, "/api/v1/org/applications", sovereignHost, open), http.StatusForbidden, orgmembers.InvitationEnded)

	send()
	wantAnswer(t, f.enter(strings.ToUpper(person)), http.StatusOK, "")
	if day, found, _ := f.invitation(t, "zeta", "tenant-zeta", person); !found || day != "" {
		t.Fatalf("after the sign-in the invitation waits until %q, %v", day, found)
	}
	n := f.orgCommits()
	wantAnswer(t, f.enter(person), http.StatusOK, "")
	if f.orgCommits() != n {
		t.Errorf("the second sign-in committed %d times", f.orgCommits()-n)
	}
	if got := strings.ToLower(log.String()); strings.Contains(got, person) {
		t.Errorf("the address stands in a log line:\n%s", got)
	}
}

// TestInvitation_TheServiceAcceptsForThePerson: the same through the route of
// the organizations service, for a person who signs in to the storefront first.
func TestInvitation_TheServiceAcceptsForThePerson(t *testing.T) {
	f, _ := invitationFixture(t)
	const person = "dev@example.test"
	accept := func() (int, map[string]any) {
		return f.member(t, orgmembers.RecordAccept("zeta"), organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: person})
	}
	if code, ans := accept(); code != http.StatusNotFound || ans["error"] != orgmembers.NotInvited {
		t.Fatalf("not invited: %d %v", code, ans)
	}
	set := func(joined bool) {
		t.Helper()
		if code, ans := f.member(t, orgmembers.RecordSet("zeta"), organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: person, Role: orgmembers.RoleViewer, Joined: joined}); code != http.StatusOK && code != http.StatusAccepted {
			t.Fatalf("set: %d %v", code, ans)
		}
	}
	set(false)
	f.until(t, person, "2020-01-01")
	if code, ans := accept(); code != http.StatusConflict || ans["error"] != orgmembers.InvitationEnded || ans["detail"] != orgmembers.InvitationEndedText {
		t.Fatalf("ended: %d %v", code, ans)
	}
	set(false)
	if code, ans := accept(); code != http.StatusAccepted {
		t.Fatalf("accept: %d %v", code, ans)
	}
	if code, ans := accept(); code != http.StatusOK || ans["status"] != "present" {
		t.Fatalf("accept twice: %d %v", code, ans)
	}
	set(true)
	if day, found, _ := f.invitation(t, "zeta", "tenant-zeta", person); !found || day != "" {
		t.Fatalf("a person who is in waits until %q, %v", day, found)
	}
	if code, ans := f.member(t, orgmembers.RecordAccept("zeta"), organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: person, Role: "admin"}); code != http.StatusUnprocessableEntity {
		t.Fatalf("an acceptance with a role: %d %v", code, ans)
	}
}

// TestInvitation_NoAddressInARefusedBody: the decoder repeats a field name it
// does not know, and a caller may have put an address there.
func TestInvitation_NoAddressInARefusedBody(t *testing.T) {
	f, _ := invitationFixture(t)
	r := chi.NewRouter()
	r.Post(orgmembers.RecordSetPattern, f.rt.HandleSetMember)
	req := httptest.NewRequest(http.MethodPost, orgmembers.RecordSet("zeta"), strings.NewReader(`{"dev@example.test": 1}`))
	req.Header.Set("Authorization", organizationsBearer)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "dev@example.test") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

// invite sends an invitation with the role viewer, as the Team page does.
func (f *intakeFixture) invite(t *testing.T, email string) {
	t.Helper()
	if code, ans := f.member(t, orgmembers.RecordSet("zeta"), organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: email, Role: orgmembers.RoleViewer}); code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("invite: %d %v", code, ans)
	}
}

// TestInvitation_RefusesNobodyWhoIsAMemberWithoutIt: a person added through
// /org/users keeps the sign-in, whatever becomes of an invitation that the
// person also got.
func TestInvitation_RefusesNobodyWhoIsAMemberWithoutIt(t *testing.T) {
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly)
	const person = "added@example.test"
	added := func(t *testing.T, state store.UserProvisionState) *intakeFixture {
		t.Helper()
		f, _ := invitationFixture(t)
		users, err := store.NewUserProvisionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := users.Put(store.UserProvisionRecord{OrgUserUUID: "u-1", OrganizationID: "tenant-zeta", Email: person, State: state}); err != nil {
			t.Fatal(err)
		}
		f.h.orgDeps.UserProvisionStore = users
		return f
	}

	t.Run("the invitation ended", func(t *testing.T) {
		f := added(t, store.UPSDone)
		wantAnswer(t, f.enter(person), http.StatusOK, "")
		f.invite(t, person)
		f.until(t, person, yesterday)
		wantAnswer(t, f.enter(person), http.StatusOK, "")
		if day, found, _ := f.invitation(t, "zeta", "tenant-zeta", person); !found || day != yesterday {
			t.Errorf("the ended invitation was changed: %q, %v", day, found)
		}
	})
	t.Run("the invitation is open", func(t *testing.T) {
		f := added(t, store.UPSDone)
		f.invite(t, person)
		wantAnswer(t, f.enter(person), http.StatusOK, "")
		if day, found, _ := f.invitation(t, "zeta", "tenant-zeta", person); !found || day != "" {
			t.Errorf("the invitation was not accepted: %q, %v", day, found)
		}
	})
	t.Run("the invitation was withdrawn and the cluster still shows it", func(t *testing.T) {
		f := added(t, store.UPSDone)
		putOrgFile(t, f.org, "zeta", f.dyn)
		before, err := f.dyn.Resource(organizationGVR()).Get(t.Context(), "zeta", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		f.invite(t, person)
		f.until(t, person, orgmembers.LastDay(time.Now()))
		b, err := intent.Serialize(before)
		if err != nil {
			t.Fatal(err)
		}
		f.org.Put(intent.OfferRepo, intent.OrganizationPath(orgSimFQDN, "zeta"), b)
		wantAnswer(t, f.enter(person), http.StatusOK, "")
	})
	t.Run("the person was taken away again", func(t *testing.T) {
		f := added(t, store.UPSDeleted)
		f.invite(t, person)
		f.until(t, person, yesterday)
		wantAnswer(t, f.enter(person), http.StatusForbidden, orgmembers.InvitationEnded)
	})
}

// TestInvitation_AnOwnerKeepsTheSignIn: no invitation is made for an owner,
// and an ended one in a later entry of the same address takes nothing away.
func TestInvitation_AnOwnerKeepsTheSignIn(t *testing.T) {
	f, _ := invitationFixture(t)
	const owner = "owner@zeta.example"
	if code, ans := f.member(t, orgmembers.RecordSet("zeta"), organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: owner, Role: orgmembers.RoleViewer}); code < 400 {
		t.Fatalf("an owner was invited: %d %v", code, ans)
	}
	wantAnswer(t, f.enter(owner), http.StatusOK, "")

	const other = "other@example.test"
	f.invite(t, other)
	f.until(t, other, "2020-01-01")
	zeta := f.dyn.Resource(organizationGVR())
	obj, err := zeta.Get(t.Context(), "zeta", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	owners, _, _ := unstructured.NestedSlice(obj.Object, "spec", "owners")
	for _, o := range owners {
		if m := o.(map[string]interface{}); m["email"] == other {
			m["email"] = owner
		}
	}
	if err := unstructured.SetNestedSlice(obj.Object, owners, "spec", "owners"); err != nil {
		t.Fatal(err)
	}
	if _, err := zeta.Update(t.Context(), obj, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	putOrgFile(t, f.org, "zeta", f.dyn)
	wantAnswer(t, f.enter(owner), http.StatusOK, "")
}

// TestInvitation_NoAddressInALogLineOfTheStorefrontSignIn: a person who comes
// from the storefront accepts on the hand-over route, and its log names neither
// the address nor the token, for a refusal and for a sign-in.
func TestInvitation_NoAddressInALogLineOfTheStorefrontSignIn(t *testing.T) {
	f, log := invitationFixture(t)
	const person, host = "invited.person@example.test", "console.zeta.omani.homes"
	from, secret := orgHandoverTestSetup(t)
	index, err := newTestTenantIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := seedIndex(index, store.TenantRegistration{Host: host, TenantID: "tenant-zeta", TenantKind: store.TenantKindOrg, OrganizationNamespace: "zeta"}); err != nil {
		t.Fatal(err)
	}
	f.h.handoverSigner, f.h.orgJWTSecret, f.h.tenants = from.handoverSigner, secret, index
	token := mintMemberToken(t, secret, person, time.Now().Add(15*time.Minute))
	arrive := func(want int, code string) {
		t.Helper()
		req, w := orgHandoverRequest(token), httptest.NewRecorder()
		req.Header.Set("X-Forwarded-Host", host)
		f.h.AuthOrgHandover(w, req)
		wantAnswer(t, w, want, code)
	}
	f.invite(t, person)
	f.until(t, person, "2020-01-01")
	arrive(http.StatusForbidden, orgmembers.InvitationEnded)
	f.invite(t, person)
	arrive(http.StatusFound, "")
	if day, found, _ := f.invitation(t, "zeta", "tenant-zeta", person); !found || day != "" {
		t.Fatalf("after the sign-in the invitation waits until %q, %v", day, found)
	}
	got := strings.ToLower(log.String())
	if !strings.Contains(got, "session established") || !strings.Contains(got, "org=zeta") {
		t.Errorf("the log does not say which Organization was entered:\n%s", got)
	}
	if strings.Contains(got, person) || strings.Contains(got, strings.ToLower(token)) {
		t.Errorf("the address or the token stands in a log line:\n%s", got)
	}
}

// TestInvitation_OneWithoutALastDayGetsItWhenItIsWithdrawnAndMadeAgain: an
// invitation of the release before this one looks like a member, so sending it
// again must not give a member a last day.
func TestInvitation_OneWithoutALastDayGetsItWhenItIsWithdrawnAndMadeAgain(t *testing.T) {
	f, _ := invitationFixture(t)
	const person = "old@example.test"
	f.invite(t, person)
	f.until(t, person, "")
	f.invite(t, person)
	if day, found, _ := f.invitation(t, "zeta", "tenant-zeta", person); !found || day != "" {
		t.Fatalf("a person without a last day got %q, %v", day, found)
	}
	wantAnswer(t, f.enter(person), http.StatusOK, "")
	if code, ans := f.member(t, orgmembers.RecordRemove("zeta"), organizationsBearer, orgmembers.RecordChange{TenantID: "tenant-zeta", Email: person}); code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("withdraw: %d %v", code, ans)
	}
	f.invite(t, person)
	if day, found, _ := f.invitation(t, "zeta", "tenant-zeta", person); !found || day != orgmembers.LastDay(time.Now()) {
		t.Errorf("withdrawn and invited, the last day is %q, %v", day, found)
	}
}

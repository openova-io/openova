package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

// gitPeopleStub is the part of the Git server that knows accounts and teams,
// with the rules of the shipped version: one name space, one account per
// address, and an organization member is whoever is in one of its teams.
type gitPeopleStub struct {
	users  []gitea.AdminUser
	teams  map[string][]*stubTeam // by organization
	nextID int64
	writes []string        // every changing call
	fail   map[string]bool // "METHOD path-suffix" answers 500
}

type stubTeam struct {
	gitea.Team
	members []string
	repos   []string
}

func newGitPeopleStub() *gitPeopleStub {
	return &gitPeopleStub{teams: map[string][]*stubTeam{}, fail: map[string]bool{}}
}

func (s *gitPeopleStub) id() int64 { s.nextID++; return s.nextID }

// person makes an account that signs in through the source.
func (s *gitPeopleStub) person(source int64, subject, name, email string) {
	s.users = append(s.users, gitea.AdminUser{ID: s.id(), Username: name, Email: email, SourceID: source, LoginName: subject})
}

// org returns the teams of the organization with Gitea's own team Owners.
func (s *gitPeopleStub) org(slug string) []*stubTeam {
	if s.teams[slug] == nil {
		s.teams[slug] = []*stubTeam{{
			Team:    gitea.Team{ID: s.id(), Name: "Owners", Permission: "owner", IncludesAllRepositories: true},
			members: []string{"gitea_admin"},
		}}
		s.users = append(s.users, gitea.AdminUser{ID: s.id(), Username: "gitea_admin", Email: "admin@cluster.local"})
	}
	return s.teams[slug]
}

func (s *gitPeopleStub) team(slug, name string) *stubTeam {
	for _, t := range s.org(slug) {
		if t.Name == name {
			return t
		}
	}
	return nil
}

// where names the teams of each member of the organization.
func (s *gitPeopleStub) where(slug string) map[string]string {
	out := map[string]string{}
	for _, t := range s.org(slug) {
		for _, m := range t.members {
			out[m] = strings.TrimPrefix(out[m]+"+"+t.Name, "+")
		}
	}
	return out
}

func (s *gitPeopleStub) handle(w http.ResponseWriter, r *http.Request) bool {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
	at := func(i int) string {
		if i < len(parts) {
			return parts[i]
		}
		return ""
	}
	admin := at(0) == "admin" && at(1) == "users" && len(parts) == 2
	orgs := at(0) == "orgs" && (at(2) == "teams" || at(2) == "members")
	if !admin && !orgs && at(0) != "teams" {
		return false
	}
	for f := range s.fail {
		method, suffix, _ := strings.Cut(f, " ")
		if r.Method == method && strings.HasSuffix(r.URL.Path, suffix) {
			http.Error(w, "down", http.StatusInternalServerError)
			return true
		}
	}
	if r.Method != http.MethodGet {
		s.writes = append(s.writes, r.Method+" "+r.URL.Path)
	}
	first := r.URL.Query().Get("page") == "" || r.URL.Query().Get("page") == "1"
	switch {
	case admin && r.Method == http.MethodGet:
		out := []gitea.AdminUser{}
		for _, u := range s.users {
			if u.LoginName == r.URL.Query().Get("login_name") && strconv.FormatInt(u.SourceID, 10) == r.URL.Query().Get("source_id") {
				out = append(out, u)
			}
		}
		writeJSON(w, http.StatusOK, out)
	case admin && r.Method == http.MethodPost:
		var u gitea.AdminUser
		_ = json.NewDecoder(r.Body).Decode(&u)
		for _, have := range s.users {
			if have.Username == u.Username || strings.EqualFold(have.Email, u.Email) {
				http.Error(w, "user already exists", http.StatusUnprocessableEntity)
				return true
			}
		}
		u.ID = s.id()
		s.users = append(s.users, u)
		writeJSON(w, http.StatusCreated, u)
	case orgs && at(2) == "teams" && r.Method == http.MethodGet:
		out := []gitea.Team{}
		for _, t := range s.org(at(1)) {
			if first {
				out = append(out, t.Team)
			}
		}
		writeJSON(w, http.StatusOK, out)
	case orgs && at(2) == "teams" && r.Method == http.MethodPost:
		s.org(at(1))
		t := &stubTeam{}
		_ = json.NewDecoder(r.Body).Decode(&t.Team)
		t.ID = s.id()
		s.teams[at(1)] = append(s.teams[at(1)], t)
		writeJSON(w, http.StatusCreated, t.Team)
	case orgs && at(2) == "members" && r.Method == http.MethodDelete:
		for _, t := range s.org(at(1)) {
			t.members = without(t.members, at(3))
		}
		w.WriteHeader(http.StatusNoContent)
	case at(0) == "teams":
		s.handleTeam(w, r, at, first)
	default:
		http.Error(w, "not in the stub", http.StatusNotImplemented)
	}
	return true
}

func (s *gitPeopleStub) handleTeam(w http.ResponseWriter, r *http.Request, at func(int) string, first bool) {
	var t *stubTeam
	for _, teams := range s.teams {
		for _, have := range teams {
			if strconv.FormatInt(have.ID, 10) == at(1) {
				t = have
			}
		}
	}
	if t == nil {
		http.Error(w, "no team", http.StatusNotFound)
		return
	}
	switch r.Method + " " + at(2) {
	case "PATCH ":
		id := t.ID
		t.Team = gitea.Team{}
		_ = json.NewDecoder(r.Body).Decode(&t.Team)
		t.ID = id
		writeJSON(w, http.StatusOK, t.Team)
		return
	case "GET members":
		out := []gitea.AdminUser{}
		for _, u := range s.users {
			if first && slices.Contains(t.members, u.Username) {
				out = append(out, u)
			}
		}
		writeJSON(w, http.StatusOK, out)
		return
	case "GET repos":
		out := []gitea.Repo{}
		for _, n := range t.repos {
			if first {
				out = append(out, gitea.Repo{Name: n})
			}
		}
		writeJSON(w, http.StatusOK, out)
		return
	case "PUT members":
		t.members = append(without(t.members, at(3)), at(3))
	case "DELETE members":
		t.members = without(t.members, at(3))
	case "PUT repos":
		t.repos = append(without(t.repos, at(4)), at(4))
	case "DELETE repos":
		t.repos = without(t.repos, at(4))
	default:
		http.Error(w, "not in the stub", http.StatusNotImplemented)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func without(list []string, name string) []string {
	return slices.DeleteFunc(slices.Clone(list), func(s string) bool { return s == name })
}

// membersFixture is an Organization with one person of each role.
func membersFixture(t *testing.T, owners ...orgapi.OrganizationOwner) (*Reconciler, *giteaServer, *fakeKeycloak, *orgapi.Organization) {
	t.Helper()
	org := sampleOrg()
	org.Spec.Owners = owners
	r, gs, kc := makeReconciler(t)
	gs.orgs["acme"] = gitea.Org{Username: "acme"}
	return r, gs, kc, org
}

// syncMembers runs the step after the group was made equal to the list, as
// the reconcile does.
func syncMembers(t *testing.T, r *Reconciler, kc *fakeKeycloak, org *orgapi.Organization) (orgapi.Condition, bool, error) {
	t.Helper()
	if err := kc.EnsureGroupMembers(context.Background(), "g", ownerEmails(org)); err != nil {
		t.Fatalf("group: %v", err)
	}
	return r.gitMembersCondition(context.Background(), org, "g", "acme")
}

func wantSynced(t *testing.T, r *Reconciler, kc *fakeKeycloak, org *orgapi.Organization) {
	t.Helper()
	cond, waiting, err := syncMembers(t, r, kc, org)
	if err != nil || waiting || cond.Status != "True" {
		t.Fatalf("condition = %+v waiting=%v err=%v, want all people synced", cond, waiting, err)
	}
}

func wantWhere(t *testing.T, gs *giteaServer, slug string, want map[string]string) {
	t.Helper()
	want["gitea_admin"] = "Owners"
	if got := gs.people.where(slug); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("members of %s = %v\nwant %v", slug, got, want)
	}
}

func owner(email, role string) orgapi.OrganizationOwner {
	return orgapi.OrganizationOwner{Email: email, Role: role}
}

func nameOf(email string) string { return gitUsername(email, subjectOf(email)) }

func TestGitMembers_NewMembersGetTheRightsOfTheirRoleOnTheWorkRepositoryAlone(t *testing.T) {
	r, gs, kc, org := membersFixture(t,
		owner("o@x.test", "owner"), owner("a@x.test", "admin"), owner("d@x.test", "developer"), owner("v@x.test", "viewer"))
	wantSynced(t, r, kc, org)
	wantWhere(t, gs, "acme", map[string]string{
		nameOf("o@x.test"): "administrators", nameOf("a@x.test"): "administrators",
		nameOf("d@x.test"): "developers", nameOf("v@x.test"): "viewers",
	})
	rights := map[string]string{}
	for _, name := range []string{"administrators", "developers", "viewers"} {
		team := gs.people.team("acme", name)
		if fmt.Sprint(team.repos) != "[work]" || team.IncludesAllRepositories || team.CanCreateOrgRepo {
			t.Errorf("team %s holds %v (all=%v create=%v), want the work repository alone", name, team.repos, team.IncludesAllRepositories, team.CanCreateOrgRepo)
		}
		rights[name] = team.UnitsMap["repo.code"] + " " + team.UnitsMap["repo.issues"] + " " + team.UnitsMap["repo.releases"]
	}
	if got := fmt.Sprint(rights); got != "map[administrators:write write write developers:write write read viewers:read read read]" {
		t.Errorf("rights = %s", got)
	}
	if repo, ok := gs.repos["acme/work"]; !ok || !repo.Private {
		t.Errorf("work repository = %+v, want a private one", repo)
	}

	// A second pass changes nothing.
	gs.people.writes = nil
	wantSynced(t, r, kc, org)
	if len(gs.people.writes) != 0 {
		t.Errorf("a steady state wrote %v", gs.people.writes)
	}
}

func TestGitMembers_AMemberWithoutAnAccountGetsOneBoundToTheSignIn(t *testing.T) {
	r, gs, kc, org := membersFixture(t, owner("New.Person@X.test", "developer"))
	r.GitSignInSource = 7
	wantSynced(t, r, kc, org)
	u, err := r.GiteaClient.FindSourceUser(context.Background(), 7, subjectOf("New.Person@X.test"))
	if err != nil || u.Email != "new.person@x.test" || !strings.HasPrefix(u.Username, "new-person.") {
		t.Fatalf("account = %+v, %v", u, err)
	}
	wantWhere(t, gs, "acme", map[string]string{u.Username: "developers"})
}

func TestGitMembers_AnAccountOfAnEarlierSignInIsUsedUnderItsOwnName(t *testing.T) {
	r, gs, kc, org := membersFixture(t, owner("d@x.test", "developer"))
	gs.people.person(1, subjectOf("d@x.test"), "dee", "old-address@x.test")
	wantSynced(t, r, kc, org)
	wantWhere(t, gs, "acme", map[string]string{"dee": "developers"})
}

func TestGitMembers_AChangedRoleMovesThePerson(t *testing.T) {
	r, gs, kc, org := membersFixture(t, owner("o@x.test", "owner"), owner("d@x.test", "admin"))
	wantSynced(t, r, kc, org)
	org.Spec.Owners[1].Role = "viewer"

	// The new team refuses: the person keeps the old place, nothing is half done.
	put := "PUT /members/" + nameOf("d@x.test")
	gs.people.fail[put] = true
	if _, _, err := syncMembers(t, r, kc, org); err == nil {
		t.Fatal("a refused add must be an error")
	}
	if got := gs.people.where("acme")[nameOf("d@x.test")]; got != "administrators" {
		t.Fatalf("after a refused add the person is in %q, want the old team", got)
	}
	delete(gs.people.fail, put)
	wantSynced(t, r, kc, org)
	wantWhere(t, gs, "acme", map[string]string{nameOf("o@x.test"): "administrators", nameOf("d@x.test"): "viewers"})
}

func TestGitMembers_WhoLeavesLosesEveryTeam(t *testing.T) {
	r, gs, kc, org := membersFixture(t, owner("o@x.test", "owner"), owner("gone@x.test", "developer"))
	wantSynced(t, r, kc, org)
	gone := nameOf("gone@x.test")
	owners := gs.people.team("acme", "Owners")
	owners.members = append(owners.members, gone, nameOf("o@x.test"))
	org.Spec.Owners = org.Spec.Owners[:1]

	// The accounts of the others are out of order: the leaver goes all the same.
	gs.people.fail["GET /admin/users"] = true
	if _, _, err := syncMembers(t, r, kc, org); err == nil {
		t.Fatal("a failed call must be an error")
	}
	if at, still := gs.people.where("acme")[gone]; still {
		t.Fatalf("the person who left is still in %s", at)
	}
	delete(gs.people.fail, "GET /admin/users")
	wantSynced(t, r, kc, org)
	wantWhere(t, gs, "acme", map[string]string{nameOf("o@x.test"): "administrators"})
}

func TestGitMembers_APersonOfAnotherOrganizationIsNoMember(t *testing.T) {
	r, gs, kc, org := membersFixture(t, owner("o@x.test", "owner"), owner("taken@x.test", "admin"))
	// Another identity holds the address of a listed person, another one was
	// put into a team by hand, and one signs in through another source with
	// the same login name.
	gs.people.person(1, "stranger", "stranger", "taken@x.test")
	gs.people.person(1, "neighbour", "neighbour", "n@y.test")
	gs.people.person(2, subjectOf("o@x.test"), "elsewhere", "e@y.test")
	gs.people.org("acme")
	hand := gs.people.team("acme", "Owners")
	hand.members = append(hand.members, "neighbour", "elsewhere")
	gs.people.org("other")

	cond, waiting, err := syncMembers(t, r, kc, org)
	if err != nil || !waiting || cond.Status != "False" || !strings.Contains(cond.Message, "taken@x.test") {
		t.Fatalf("condition = %+v waiting=%v err=%v, want the taken address named", cond, waiting, err)
	}
	wantWhere(t, gs, "acme", map[string]string{nameOf("o@x.test"): "administrators"})
	wantWhere(t, gs, "other", map[string]string{})
}

func TestGitMembers_APersonWithoutAProvenAddressOrAKnownRoleIsNoMember(t *testing.T) {
	r, gs, kc, org := membersFixture(t, owner("o@x.test", "owner"), owner("un@x.test", "admin"), owner("odd@x.test", "guest"))
	kc.unverified = map[string]bool{"un@x.test": true}
	cond, waiting, err := syncMembers(t, r, kc, org)
	if err != nil || !waiting || !strings.Contains(cond.Message, "un@x.test") || !strings.Contains(cond.Message, `"guest"`) {
		t.Fatalf("condition = %+v waiting=%v err=%v", cond, waiting, err)
	}
	wantWhere(t, gs, "acme", map[string]string{nameOf("o@x.test"): "administrators"})
}

func TestGitMembers_AListThatIsWrongAsAWholeRemovesNobody(t *testing.T) {
	r, gs, kc, org := membersFixture(t, owner("o@x.test", "owner"))
	wantSynced(t, r, kc, org)
	want := map[string]string{nameOf("o@x.test"): "administrators"}

	kc.readMembersErr = errors.New("realm down")
	if _, _, err := syncMembers(t, r, kc, org); err == nil {
		t.Error("an unread list must be an error")
	}
	wantWhere(t, gs, "acme", want)
	kc.readMembersErr = nil

	if _, _, err := r.gitMembersCondition(context.Background(), org, "empty-group", "acme"); err == nil {
		t.Error("a group that holds nobody of the list must be an error")
	}
	wantWhere(t, gs, "acme", want)

	org.Spec.Owners = nil
	cond, waiting, err := syncMembers(t, r, kc, org)
	if err != nil || waiting || cond.Reason != "NoMembersNamed" {
		t.Errorf("empty list: %+v waiting=%v err=%v", cond, waiting, err)
	}
	wantWhere(t, gs, "acme", want)
}

func TestGitMembers_AFollowerRegionHoldsNobody(t *testing.T) {
	r, gs, kc, org := membersFixture(t, owner("o@x.test", "owner"))
	follower := newGiteaServer(t)
	follower.orgs["acme"] = gitea.Org{Username: "acme"}
	follower.people.person(1, subjectOf("o@x.test"), "o", "o@x.test")
	follower.people.org("acme")
	team := follower.people.team("acme", "Owners")
	team.members = append(team.members, "o")
	wantSynced(t, r, kc, org)
	r.GiteaClient.Followers = []gitea.Follower{{Region: "b", BaseURL: follower.server.URL, Username: "gitea_admin", Password: "stub"}}

	wantSynced(t, r, kc, org)
	wantWhere(t, gs, "acme", map[string]string{nameOf("o@x.test"): "administrators"})
	wantWhere(t, follower, "acme", map[string]string{})

	// A follower that does not answer is named and holds nobody up.
	follower.people.fail["GET /orgs/acme/teams"] = true
	cond, waiting, err := syncMembers(t, r, kc, org)
	if err != nil || !waiting || !strings.Contains(cond.Message, "region b") {
		t.Fatalf("condition = %+v waiting=%v err=%v", cond, waiting, err)
	}
}

// Gitea makes the first page from the description, when it creates the
// repository; a page a person wrote is never touched.
func TestGitMembers_TheWorkRepositorySaysWhatIsNotCopiedAndStaysThePeoples(t *testing.T) {
	r, gs, kc, org := membersFixture(t, owner("o@x.test", "owner"))
	wantSynced(t, r, kc, org)
	if got := gs.repos["acme/work"].Description; !strings.Contains(got, "issues and pull requests are not copied") {
		t.Fatalf("description = %q", got)
	}
	const page = "acme/work/README.md"
	gs.files[page] = fileEntry{sha: "s1", content: []byte("# ours\n")}
	wantSynced(t, r, kc, org)
	if got := string(gs.files[page].content); got != "# ours\n" || len(gs.files) != 1 {
		t.Fatalf("files = %v", gs.files)
	}
}

// The whole reconcile: a fault at the accounts does not hold the other steps,
// is written into the status, and goes back to the work queue.
func TestGitMembers_AFaultIsReportedAndHoldsNoOtherStep(t *testing.T) {
	r, gs, _ := makeReconciler(t, sampleOrg())
	gs.people.fail["GET /admin/users"] = true
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}})
	if err == nil {
		t.Fatal("a failed call must reach the work queue")
	}
	var org orgapi.Organization
	if err := r.Get(context.Background(), types.NamespacedName{Name: "acme"}, &org); err != nil {
		t.Fatal(err)
	}
	last := conditionOf(&org, GitMembersReadyCondition)
	if last == nil || last.Status != "False" || last.Reason != "GitMembersFailed" {
		t.Errorf("condition = %+v", last)
	}
	if len(gs.files) == 0 {
		t.Error("the desired state was not written")
	}
}

// TestGitMembers_ARefusedOwnerKeepsNobodyWhoLeft: the group step refuses one
// owner, and the pass ends there.
func TestGitMembers_ARefusedOwnerKeepsNobodyWhoLeft(t *testing.T) {
	stays, unproven, gone := nameOf("stays@x.test"), nameOf("unproven@x.test"), nameOf("gone@x.test")
	all := map[string]string{stays: "administrators", unproven: "developers", gone: "developers"}
	for name, c := range map[string]struct {
		refusal, whole error
		want           map[string]string
		reason         string // of the condition; "" is none
	}{
		"an address nobody has proven": {
			refusal: errAddressNotProven, want: map[string]string{stays: "administrators"}, reason: gitMembersIncomplete,
		},
		"an account that could not be looked at": {refusal: errors.New("keycloak is down"), want: all},
		"a group that could not be looked at":    {whole: errors.New("keycloak is down"), want: all},
	} {
		t.Run(name, func(t *testing.T) {
			org := sampleOrg()
			org.Spec.Owners = []orgapi.OrganizationOwner{
				owner("stays@x.test", "owner"), owner("unproven@x.test", "developer"), owner("gone@x.test", "developer"),
			}
			r, gs, kc := makeReconciler(t, org)
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			wantWhere(t, gs, "acme", maps.Clone(all))

			now := getAcme(t, r)
			now.Spec.Owners = now.Spec.Owners[:2]
			if err := r.Update(context.Background(), &now); err != nil {
				t.Fatal(err)
			}
			kc.membersErr = c.whole
			if c.refusal != nil {
				kc.refused = map[string]error{"unproven@x.test": c.refusal}
			}
			for range 2 { // the second pass changes nothing more
				if _, err := r.Reconcile(context.Background(), req); err != nil {
					t.Fatal(err)
				}
				wantWhere(t, gs, "acme", maps.Clone(c.want))
				after := getAcme(t, r)
				if ready := conditionOf(&after, "Ready"); ready == nil || ready.Reason != "KeycloakGroupMembersFailed" {
					t.Errorf("Ready = %+v, want the refusal", ready)
				}
				reason := ""
				if cond := conditionOf(&after, GitMembersReadyCondition); cond != nil {
					reason = cond.Reason
				}
				if reason != c.reason {
					t.Errorf("reason of %s = %q, want %q", GitMembersReadyCondition, reason, c.reason)
				}
			}
		})
	}
}

// TestGitMembers_APassThatEndsEarly: the list changes while the group step
// refuses an address nobody has proven, or the Organization's realm fails.
// Whoever left the list is out at the Git server, unless the list or the group
// could not be read.
func TestGitMembers_APassThatEndsEarly(t *testing.T) {
	stays, unproven, gone := owner("stays@x.test", "owner"), owner("unproven@x.test", "owner"), owner("gone@x.test", "owner")
	type owners = []orgapi.OrganizationOwner
	for name, c := range map[string]struct {
		before, after owners
		realmFails    bool
		groupUnread   bool
		listUnread    bool // the group step looked at nobody
		want          owners
		ready, reason string // of the two conditions
	}{
		"one of two owners left, the other is unproven": {
			before: owners{unproven, gone}, after: owners{unproven},
			ready: "KeycloakGroupMembersFailed", reason: gitMembersIncomplete,
		},
		"the only owner hands over to an unproven one": {
			before: owners{gone}, after: owners{unproven},
			ready: "KeycloakGroupMembersFailed", reason: gitMembersIncomplete,
		},
		"a proven owner stays beside an unproven one": {
			before: owners{stays, unproven, gone}, after: owners{stays, unproven}, want: owners{stays},
			ready: "KeycloakGroupMembersFailed", reason: gitMembersIncomplete,
		},
		"the realm fails and nobody is refused": {
			before: owners{stays, gone}, after: owners{stays}, realmFails: true, want: owners{stays},
			ready: "PerOrgRealmFailed", reason: gitMembersSynced,
		},
		"the realm fails and the only owner is unproven": {
			before: owners{gone}, after: owners{unproven}, realmFails: true,
			ready: "KeycloakGroupMembersFailed", reason: gitMembersIncomplete,
		},
		"the group cannot be read, every owner unproven": {
			before: owners{gone}, after: owners{unproven}, groupUnread: true, want: owners{gone},
			ready: "KeycloakGroupMembersFailed", reason: "GitMembersFailed",
		},
		"the group step looked at nobody and the realm fails": {
			before: owners{gone}, after: owners{unproven}, realmFails: true, listUnread: true, want: owners{gone},
			ready: "KeycloakGroupMembersFailed",
		},
		"the group cannot be read and the realm fails": {
			before: owners{stays, gone}, after: owners{stays}, realmFails: true, groupUnread: true, want: owners{stays, gone},
			ready: "PerOrgRealmFailed", reason: "GitMembersFailed",
		},
		"the list is empty and the realm fails": {
			before: owners{stays, gone}, realmFails: true, want: owners{stays, gone},
			ready: "PerOrgRealmFailed", reason: "NoMembersNamed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			where := func(list owners) map[string]string {
				out := map[string]string{}
				for _, o := range list {
					out[nameOf(o.Email)] = "administrators"
				}
				return out
			}
			org := sampleOrg()
			org.Spec.Owners = c.before
			r, gs, kc := makeReconciler(t, org)
			r.PerOrgRealmEnabled = true
			pass := func() {
				t.Helper()
				if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}); err != nil {
					t.Fatal(err)
				}
			}
			pass() // the finalizer
			pass()
			wantWhere(t, gs, "acme", where(c.before))

			now := getAcme(t, r)
			now.Spec.Owners = c.after
			if err := r.Update(context.Background(), &now); err != nil {
				t.Fatal(err)
			}
			kc.refused = map[string]error{unproven.Email: errAddressNotProven}
			if c.realmFails {
				kc.realmEnsureErr = errors.New("realm down")
			}
			if c.groupUnread {
				kc.readMembersErr = errors.New("group down")
			}
			if c.listUnread {
				kc.membersErr = errors.New("group down")
			}
			for range 2 { // the second pass changes nothing more
				pass()
				wantWhere(t, gs, "acme", where(c.want))
				after := getAcme(t, r)
				if ready := conditionOf(&after, "Ready"); ready == nil || ready.Reason != c.ready {
					t.Errorf("Ready = %+v, want %s", ready, c.ready)
				}
				cond := conditionOf(&after, GitMembersReadyCondition)
				if (cond == nil) != (c.reason == "") || cond != nil && cond.Reason != c.reason {
					t.Errorf("%s = %+v, want %q", GitMembersReadyCondition, cond, c.reason)
				}
			}
			if _, there := gs.repos["acme/work"]; !there {
				t.Error("the work repository is gone")
			}
		})
	}
}

// TestGitMembers_ARefusedAddressProvesNoGroup: a group that holds nobody of the
// list removes nobody while a proven owner is listed, also beside a refused one.
func TestGitMembers_ARefusedAddressProvesNoGroup(t *testing.T) {
	r, gs, kc, org := membersFixture(t, owner("o@x.test", "owner"), owner("un@x.test", "owner"))
	wantSynced(t, r, kc, org)
	cond, _, err := r.gitPeopleCondition(context.Background(), org, "empty-group", "acme", map[string]bool{"un@x.test": true}, nil)
	if err == nil || cond.Reason != "GitMembersFailed" {
		t.Errorf("condition = %+v, err = %v, want an error", cond, err)
	}
	wantWhere(t, gs, "acme", map[string]string{nameOf("o@x.test"): "administrators", nameOf("un@x.test"): "administrators"})
}

// TestGitMembers_ARefusedOwnerOfANewOrganization: nothing is made or asked at
// the Git server for an Organization that has no place there yet.
func TestGitMembers_ARefusedOwnerOfANewOrganization(t *testing.T) {
	r, gs, kc := makeReconciler(t, sampleOrg())
	kc.refused = map[string]error{sampleOrg().Spec.Owners[0].Email: errAddressNotProven}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}); err != nil {
		t.Fatal(err)
	}
	after := getAcme(t, r)
	if cond := conditionOf(&after, GitMembersReadyCondition); cond != nil || gs.createOrgs != 0 || gs.createRepos != 0 {
		t.Errorf("condition = %+v, organizations made %d, repositories made %d; want nothing", cond, gs.createOrgs, gs.createRepos)
	}
}

func TestGitUsername(t *testing.T) {
	const id = "3f2a9c1e-0000-4000-8000-000000000000"
	for email, want := range map[string]string{
		"jane.doe@x.test":                 "jane-doe.3f2a9c1e",
		"J+tag@x.test":                    "j-tag.3f2a9c1e",
		"--@x.test":                       "person.3f2a9c1e",
		strings.Repeat("a", 60) + "@x.te": strings.Repeat("a", 31) + ".3f2a9c1e",
	} {
		if got := gitUsername(email, id); got != want || len(got) > 40 {
			t.Errorf("gitUsername(%q) = %q, want %q", email, got, want)
		}
	}
}

func TestGitSignInSourceFromEnv(t *testing.T) {
	for v, want := range map[string]int64{"": DefaultGitSignInSource, " 3 ": 3, "0": 0, "x": 0} {
		got, err := GitSignInSourceFromEnv(func(string) string { return v })
		if got != want || (err != nil) != (want == 0) {
			t.Errorf("%q = %d, %v", v, got, err)
		}
	}
}

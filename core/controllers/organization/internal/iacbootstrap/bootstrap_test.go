// bootstrap_test.go — unit coverage for the per-Org Gitea Org + robot
// bootstrap orchestrator. Since ADR-0021 (CTL-250) it creates no `iac`
// repository: the tests assert the exact Gitea calls it makes.
package iacbootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// fakeGitea is an in-memory Gitea client that records every call so
// tests can assert ordering + idempotency. Besides the GiteaClient
// methods it offers the repository, file, collaborator and
// branch-protection methods of *gitea.Client, so a bootstrap that used
// one of them would be recorded and refused by the exact call lists
// below.
type fakeGitea struct {
	mu sync.Mutex

	orgs              map[string]gitea.Org
	repos             map[string]gitea.Repo // key: org/name
	files             map[string][]byte     // key: org/repo/branch/path
	users             map[string]gitea.AdminUser
	passwords         map[string]string            // key: user
	tokens            map[string]gitea.AccessToken // key: user/tokenName
	collaborators     map[string]string            // key: org/repo/user → permission
	branchProtections map[string][]string          // key: org/repo → contexts

	// Failure injection knobs.
	failEnsureOrg             bool
	failCreateAdminUser       bool
	failCreateUserAccessToken bool
	failAddCollaborator       bool

	calls []string
}

func newFakeGitea() *fakeGitea {
	return &fakeGitea{
		orgs:              map[string]gitea.Org{},
		repos:             map[string]gitea.Repo{},
		files:             map[string][]byte{},
		users:             map[string]gitea.AdminUser{},
		passwords:         map[string]string{},
		tokens:            map[string]gitea.AccessToken{},
		collaborators:     map[string]string{},
		branchProtections: map[string][]string{},
	}
}

func (f *fakeGitea) record(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
}

func (f *fakeGitea) EnsureOrg(_ context.Context, slug, fullName, description, visibility string) (gitea.Org, error) {
	f.record("EnsureOrg/" + slug)
	if f.failEnsureOrg {
		return gitea.Org{}, errors.New("ensure org failed")
	}
	if existing, ok := f.orgs[slug]; ok {
		return existing, nil
	}
	o := gitea.Org{Username: slug, FullName: fullName, Description: description, Visibility: visibility}
	f.orgs[slug] = o
	return o, nil
}

func (f *fakeGitea) EnsureRepo(_ context.Context, org, name, description string, private bool) (gitea.Repo, error) {
	f.record("EnsureRepo/" + org + "/" + name)
	key := org + "/" + name
	if existing, ok := f.repos[key]; ok {
		return existing, nil
	}
	r := gitea.Repo{Name: name, FullName: key, Description: description, Private: private, DefaultBranch: "main"}
	f.repos[key] = r
	return r, nil
}

func (f *fakeGitea) PutFile(_ context.Context, org, repo, branch, path string, data []byte, _ string, _ ...gitea.PutFileOpts) (gitea.File, bool, error) {
	f.record("PutFile/" + org + "/" + repo + "/" + branch + "/" + path)
	key := strings.Join([]string{org, repo, branch, path}, "/")
	existing, found := f.files[key]
	if found && string(existing) == string(data) {
		return gitea.File{Path: path}, false, nil
	}
	f.files[key] = append([]byte(nil), data...)
	return gitea.File{Path: path}, true, nil
}

func (f *fakeGitea) CreateAdminUser(_ context.Context, username, email, password string) (gitea.AdminUser, error) {
	f.record("CreateAdminUser/" + username)
	if f.failCreateAdminUser {
		return gitea.AdminUser{}, errors.New("create user failed")
	}
	if existing, ok := f.users[username]; ok {
		return existing, nil
	}
	if password == "" {
		return gitea.AdminUser{}, errors.New("empty password")
	}
	u := gitea.AdminUser{Username: username, Email: email}
	f.users[username] = u
	f.passwords[username] = password
	return u, nil
}

// DeleteAdminUser deletes the user with its tokens, as Gitea does.
func (f *fakeGitea) DeleteAdminUser(_ context.Context, username string) error {
	f.record("DeleteAdminUser/" + username)
	delete(f.users, username)
	delete(f.passwords, username)
	for k := range f.tokens {
		if strings.HasPrefix(k, username+"/") {
			delete(f.tokens, k)
		}
	}
	return nil
}

// AsUser signs in as username by Basic auth, the only way Gitea mints a
// user's token; the fake has no token method of the administrator.
func (f *fakeGitea) AsUser(username, password string) TokenMinter {
	return fakeMinter{f: f, user: username, password: password}
}

// fakeMinter is a client signed in as user. Like Gitea it mints a token
// of the user it signs in as, and only with that user's password.
type fakeMinter struct {
	f              *fakeGitea
	user, password string
}

func (m fakeMinter) CreateUserAccessToken(_ context.Context, username, tokenName string, scopes []string) (gitea.AccessToken, error) {
	f := m.f
	f.record("CreateUserAccessToken/" + username + "/" + tokenName + " as " + m.user)
	if f.failCreateUserAccessToken {
		return gitea.AccessToken{}, errors.New("create token failed")
	}
	if pw, ok := f.passwords[m.user]; !ok || pw != m.password || m.user != username {
		return gitea.AccessToken{}, &gitea.HTTPError{Method: "POST", URL: "/api/v1/users/" + username + "/tokens", Status: 401, Body: "auth required"}
	}
	if _, ok := f.tokens[username+"/"+tokenName]; ok {
		return gitea.AccessToken{}, gitea.ErrAccessTokenExists
	}
	t := gitea.AccessToken{Name: tokenName, Sha1: "plaintext-" + username + "-" + tokenName, Scopes: scopes}
	f.tokens[username+"/"+tokenName] = t
	return t, nil
}

func (f *fakeGitea) AddCollaborator(_ context.Context, org, repo, user, permission string) error {
	f.record("AddCollaborator/" + org + "/" + repo + "/" + user)
	if f.failAddCollaborator {
		return errors.New("add collaborator failed")
	}
	f.collaborators[org+"/"+repo+"/"+user] = permission
	return nil
}

func (f *fakeGitea) RemoveCollaborator(_ context.Context, org, repo, user string) error {
	f.record("RemoveCollaborator/" + org + "/" + repo + "/" + user)
	delete(f.collaborators, org+"/"+repo+"/"+user)
	return nil
}

func (f *fakeGitea) EnsureBranchProtection(_ context.Context, org, repo string, statusCheckContexts []string) error {
	f.record("EnsureBranchProtection/" + org + "/" + repo)
	f.branchProtections[org+"/"+repo] = append([]string(nil), statusCheckContexts...)
	return nil
}

func (f *fakeGitea) DeleteBranchProtection(_ context.Context, org, repo, _ string) error {
	f.record("DeleteBranchProtection/" + org + "/" + repo)
	delete(f.branchProtections, org+"/"+repo)
	return nil
}

func (f *fakeGitea) DeleteRepo(_ context.Context, org, repo string) error {
	f.record("DeleteRepo/" + org + "/" + repo)
	delete(f.repos, org+"/"+repo)
	return nil
}

// fakeTokenStore records writes + reads so tests can assert idempotency.
type fakeTokenStore struct {
	mu     sync.Mutex
	values map[string]string
	calls  []string
}

func newFakeTokenStore() *fakeTokenStore {
	return &fakeTokenStore{values: map[string]string{}}
}

func (s *fakeTokenStore) HasToken(_ context.Context, org string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "HasToken/"+org)
	_, ok := s.values[org]
	return ok, nil
}

func (s *fakeTokenStore) PutToken(_ context.Context, org, plaintext string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "PutToken/"+org)
	s.values[org] = plaintext
	return nil
}

func (s *fakeTokenStore) DeleteToken(_ context.Context, org string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "DeleteToken/"+org)
	delete(s.values, org)
	return nil
}

// ------------------------------------------------------------------ tests --

// TestBootstrap_HappyPath_FirstRun: the first run ensures the Gitea Org,
// creates the robot, gives it write access to <slug>/catalyst-tenant and
// stores its token under the robot's name, and nothing else: no `iac`
// repository, no seeded file, no branch protection.
func TestBootstrap_HappyPath_FirstRun(t *testing.T) {
	ctx := context.Background()
	gc := newFakeGitea()
	ts := newFakeTokenStore()

	got, err := Bootstrap(ctx, gc, ts, Input{
		Slug:          "acme",
		DisplayName:   "ACME Corp",
		SovereignFQDN: "t01.omani.works",
	})
	if err != nil {
		t.Fatalf("Bootstrap: unexpected error: %v", err)
	}
	if got.RobotUsername != "acme-iac-bot" {
		t.Errorf("RobotUsername: got %q, want %q", got.RobotUsername, "acme-iac-bot")
	}
	if got.AlreadyBootstrapped {
		t.Errorf("AlreadyBootstrapped: first run should report false")
	}

	wantCalls := []string{
		"EnsureOrg/acme",
		"AddCollaborator/acme/catalyst-tenant/catalyst-continuum-bot",
		"DeleteAdminUser/acme-iac-bot",
		"CreateAdminUser/acme-iac-bot",
		"AddCollaborator/acme/catalyst-tenant/acme-iac-bot",
		"CreateUserAccessToken/acme-iac-bot/iac-bot-token as acme-iac-bot",
	}
	if !sliceEq(gc.calls, wantCalls) {
		t.Errorf("Gitea calls:\n got  %v\n want %v", gc.calls, wantCalls)
	}
	if len(gc.repos) != 0 || len(gc.files) != 0 || len(gc.branchProtections) != 0 {
		t.Errorf("Bootstrap made repository state: repos=%v files=%d branchProtections=%v",
			gc.repos, len(gc.files), gc.branchProtections)
	}
	if len(gc.collaborators) != 2 || gc.collaborators["acme/catalyst-tenant/acme-iac-bot"] != "write" || gc.collaborators["acme/catalyst-tenant/catalyst-continuum-bot"] != "write" {
		t.Errorf("collaborators: got %v, want only acme-iac-bot and catalyst-continuum-bot on acme/catalyst-tenant with write", gc.collaborators)
	}
	if u, ok := gc.users["acme-iac-bot"]; !ok || u.Email != "acme-iac-bot@gitea.t01.omani.works" {
		t.Errorf("robot user: got %+v (present=%v), want email acme-iac-bot@gitea.t01.omani.works", u, ok)
	}

	// Token persisted to the store: the plaintext the fake minted.
	if v := ts.values["acme-iac-bot"]; v != "plaintext-acme-iac-bot-iac-bot-token" {
		t.Errorf("token store: acme-iac-bot = %q, want %q", v, "plaintext-acme-iac-bot-iac-bot-token")
	}
}

func TestBootstrap_Idempotent_SecondRun(t *testing.T) {
	ctx := context.Background()
	gc := newFakeGitea()
	ts := newFakeTokenStore()

	in := Input{
		Slug:          "acme",
		DisplayName:   "ACME Corp",
		SovereignFQDN: "t01.omani.works",
	}

	if _, err := Bootstrap(ctx, gc, ts, in); err != nil {
		t.Fatalf("first run: %v", err)
	}
	gc.calls = nil

	got, err := Bootstrap(ctx, gc, ts, in)
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if !got.AlreadyBootstrapped {
		t.Errorf("AlreadyBootstrapped: second run should report true")
	}
	// Second run verifies the Org and the robot and MUST NOT mint a
	// fresh token (token already in store).
	wantCalls := []string{"EnsureOrg/acme", "AddCollaborator/acme/catalyst-tenant/catalyst-continuum-bot", "CreateAdminUser/acme-iac-bot", "AddCollaborator/acme/catalyst-tenant/acme-iac-bot"}
	if !sliceEq(gc.calls, wantCalls) {
		t.Errorf("second-run Gitea calls:\n got  %v\n want %v", gc.calls, wantCalls)
	}
}

// TestBootstrap_ExistingRobotWithoutAStoredToken: a robot that exists on
// Gitea, with a password nobody knows and a token whose plaintext the
// store lacks (an earlier try minted it and failed to store it), is
// deleted with that token and created again, and mints its token signed
// in with the new password.
func TestBootstrap_ExistingRobotWithoutAStoredToken(t *testing.T) {
	ctx := context.Background()
	gc := newFakeGitea()
	ts := newFakeTokenStore()
	gc.users["acme-iac-bot"] = gitea.AdminUser{Username: "acme-iac-bot"}
	gc.passwords["acme-iac-bot"] = "unknown"
	gc.tokens["acme-iac-bot/iac-bot-token"] = gitea.AccessToken{Name: TokenName, Sha1: "lost"}

	if _, err := Bootstrap(ctx, gc, ts, Input{
		Slug:          "acme",
		DisplayName:   "ACME Corp",
		SovereignFQDN: "t01.omani.works",
	}); err != nil {
		t.Fatalf("Bootstrap of an existing robot: %v", err)
	}
	wantCalls := []string{
		"EnsureOrg/acme",
		"AddCollaborator/acme/catalyst-tenant/catalyst-continuum-bot",
		"DeleteAdminUser/acme-iac-bot",
		"CreateAdminUser/acme-iac-bot",
		"AddCollaborator/acme/catalyst-tenant/acme-iac-bot",
		"CreateUserAccessToken/acme-iac-bot/iac-bot-token as acme-iac-bot",
	}
	if !sliceEq(gc.calls, wantCalls) {
		t.Errorf("Gitea calls:\n got  %v\n want %v", gc.calls, wantCalls)
	}
	if pw := gc.passwords["acme-iac-bot"]; pw == "unknown" || len(pw) != 32 {
		t.Errorf("robot password %q: want a new 32-character password", pw)
	}
	if v := ts.values["acme-iac-bot"]; v != "plaintext-acme-iac-bot-iac-bot-token" {
		t.Errorf("token store after re-mint: acme-iac-bot = %q, want %q", v, "plaintext-acme-iac-bot-iac-bot-token")
	}
}

func TestBootstrap_RejectsInvalidSlug(t *testing.T) {
	ctx := context.Background()
	cases := []string{"", "-acme", "acme-", "ACME", "a", "ac me", "a--b"}
	for _, slug := range cases {
		_, err := Bootstrap(ctx, newFakeGitea(), newFakeTokenStore(), Input{
			Slug:          slug,
			DisplayName:   "X",
			SovereignFQDN: "t.example",
		})
		if err == nil {
			t.Errorf("Bootstrap accepted invalid slug %q", slug)
		}
	}
}

func TestBootstrap_RejectsMissingFields(t *testing.T) {
	ctx := context.Background()
	cases := []Input{
		{Slug: "", DisplayName: "x", SovereignFQDN: "t.example"},
		{Slug: "acme", DisplayName: "", SovereignFQDN: "t.example"},
		{Slug: "acme", DisplayName: "x", SovereignFQDN: ""},
	}
	for i, in := range cases {
		if _, err := Bootstrap(ctx, newFakeGitea(), newFakeTokenStore(), in); err == nil {
			t.Errorf("case %d: Bootstrap accepted incomplete Input %+v", i, in)
		}
	}
}

func TestBootstrap_FailureModes(t *testing.T) {
	ctx := context.Background()
	in := Input{Slug: "acme", DisplayName: "ACME", SovereignFQDN: "t01.omani.works"}
	cases := []struct {
		name string
		fail func(g *fakeGitea)
	}{
		{"ensure-org", func(g *fakeGitea) { g.failEnsureOrg = true }},
		{"create-user", func(g *fakeGitea) { g.failCreateAdminUser = true }},
		{"add-collaborator", func(g *fakeGitea) { g.failAddCollaborator = true }},
		{"create-token", func(g *fakeGitea) { g.failCreateUserAccessToken = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newFakeGitea()
			tc.fail(g)
			ts := newFakeTokenStore()
			if _, err := Bootstrap(ctx, g, ts, in); err == nil {
				t.Errorf("expected error on %s failure", tc.name)
			}
			if len(ts.values) != 0 {
				t.Errorf("a failed Bootstrap stored tokens: %v", ts.values)
			}
		})
	}
}

// TestEnsureFleetRobot: the fleet robot is created with write access to
// the fleet repository and its token is stored under its own name; a
// second run mints nothing.
func TestEnsureFleetRobot(t *testing.T) {
	ctx := context.Background()
	gc := newFakeGitea()
	ts := newFakeTokenStore()

	if err := EnsureFleetRobot(ctx, gc, ts, "t01.omani.works", "openova", "sovereign-regions"); err != nil {
		t.Fatalf("EnsureFleetRobot: %v", err)
	}
	wantCalls := []string{
		"AddCollaborator/openova/sovereign-regions/catalyst-continuum-bot",
		"DeleteAdminUser/catalyst-fleet-bot",
		"CreateAdminUser/catalyst-fleet-bot",
		"AddCollaborator/openova/sovereign-regions/catalyst-fleet-bot",
		"CreateUserAccessToken/catalyst-fleet-bot/iac-bot-token as catalyst-fleet-bot",
	}
	if !sliceEq(gc.calls, wantCalls) {
		t.Errorf("Gitea calls:\n got  %v\n want %v", gc.calls, wantCalls)
	}
	if len(gc.collaborators) != 2 || gc.collaborators["openova/sovereign-regions/catalyst-fleet-bot"] != "write" || gc.collaborators["openova/sovereign-regions/catalyst-continuum-bot"] != "write" {
		t.Errorf("collaborators: got %v, want only catalyst-fleet-bot and catalyst-continuum-bot on openova/sovereign-regions with write", gc.collaborators)
	}
	if u := gc.users["catalyst-fleet-bot"]; u.Email != "catalyst-fleet-bot@gitea.t01.omani.works" {
		t.Errorf("fleet robot user: got %+v", u)
	}
	if len(ts.values) != 1 || ts.values["catalyst-fleet-bot"] != "plaintext-catalyst-fleet-bot-iac-bot-token" {
		t.Errorf("token store: got %v, want only catalyst-fleet-bot", ts.values)
	}

	gc.calls = nil
	if err := EnsureFleetRobot(ctx, gc, ts, "t01.omani.works", "openova", "sovereign-regions"); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if want := []string{wantCalls[0], wantCalls[2], wantCalls[3]}; !sliceEq(gc.calls, want) {
		t.Errorf("second-run Gitea calls:\n got  %v\n want %v", gc.calls, want)
	}

	for _, args := range [][3]string{{"", "openova", "sovereign-regions"}, {"t01.omani.works", "", "sovereign-regions"}, {"t01.omani.works", "openova", ""}} {
		g := newFakeGitea()
		if err := EnsureFleetRobot(ctx, g, newFakeTokenStore(), args[0], args[1], args[2]); err == nil || len(g.calls) != 0 {
			t.Errorf("EnsureFleetRobot%v: error %v after Gitea calls %v; want an error before any call", args, err, g.calls)
		}
	}
}

// TestContinuumRobot_ItsAccessDoesNotWaitForTheTokenStore: Continuum's robot
// gets its write access also while the token store does not answer, and
// this package never creates or deletes that user: a user made again has lost
// the token Continuum holds.
func TestContinuumRobot_ItsAccessDoesNotWaitForTheTokenStore(t *testing.T) {
	ctx := context.Background()
	gc := newFakeGitea()
	if _, err := Bootstrap(ctx, gc, downStore{}, Input{Slug: "acme", DisplayName: "ACME Corp", SovereignFQDN: "t01.omani.works"}); err == nil {
		t.Error("Bootstrap without a token store: no error")
	}
	if err := EnsureFleetRobot(ctx, gc, downStore{}, "t01.omani.works", "openova", "sovereign-regions"); err == nil {
		t.Error("EnsureFleetRobot without a token store: no error")
	}
	want := []string{"EnsureOrg/acme", "AddCollaborator/acme/catalyst-tenant/catalyst-continuum-bot", "AddCollaborator/openova/sovereign-regions/catalyst-continuum-bot"}
	if !sliceEq(gc.calls, want) {
		t.Errorf("Gitea calls:\n got  %v\n want %v", gc.calls, want)
	}
}

// downStore is a token store that does not answer.
type downStore struct{ TokenStore }

func (downStore) HasToken(context.Context, string) (bool, error) {
	return false, errors.New("store down")
}

// TestContinuumRobot_IsTheUserThePlatformChartCreates: the grants above name
// the user the hook of the platform chart creates and mints the token of. The
// chart's own test (products/catalyst/chart/tests/continuum-robot-token.sh)
// holds the hook to the same name, so neither side changes it alone.
func TestContinuumRobot_IsTheUserThePlatformChartCreates(t *testing.T) {
	if gitwrite.ContinuumRobot != "catalyst-continuum-bot" {
		t.Errorf("the robot is %q, the hook of the platform chart creates catalyst-continuum-bot", gitwrite.ContinuumRobot)
	}
}

// giteaAuthServer is an HTTP Gitea with Gitea's rules of authentication
// on the routes the bootstrap uses: the administrator's token on
// /admin/users and on the collaborators of a repository, and on
// /users/{username}/tokens Basic auth as that user with its password only
// (Gitea's reqBasicOrRevProxyAuth: a token cannot mint a token).
type giteaAuthServer struct {
	mu        sync.Mutex
	passwords map[string]string // user → password
	requests  []string
}

const adminToken = "admin-token"

func (g *giteaAuthServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.requests = append(g.requests, r.Method+" "+r.URL.Path)
	isAdmin := r.Header.Get("Authorization") == "token "+adminToken
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/admin/users" && isAdmin:
		var in struct{ Username, Password string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if _, ok := g.passwords[in.Username]; ok {
			http.Error(w, `{"message":"user already exists"}`, http.StatusUnprocessableEntity)
			return
		}
		g.passwords[in.Username] = in.Password
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"login": in.Username})
	case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "users" && isAdmin:
		if _, ok := g.passwords[parts[1]]; !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"login": parts[1]})
	case r.Method == http.MethodDelete && len(parts) == 3 && parts[0] == "admin" && parts[1] == "users" && isAdmin:
		if _, ok := g.passwords[parts[2]]; !ok {
			http.NotFound(w, r)
			return
		}
		delete(g.passwords, parts[2])
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut && len(parts) == 5 && parts[0] == "repos" && parts[3] == "collaborators" && isAdmin:
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && len(parts) == 3 && parts[0] == "users" && parts[2] == "tokens":
		user, pw, basic := r.BasicAuth()
		if want, ok := g.passwords[parts[1]]; !basic || !ok || user != parts[1] || pw != want {
			http.Error(w, `{"message":"auth required"}`, http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "name": TokenName, "sha1": "minted-by-" + user})
	default:
		http.Error(w, `{"message":"token is required"}`, http.StatusUnauthorized)
	}
}

// TestGitea_TheRobotMintsItsTokenByBasicAuth runs EnsureFleetRobot with the
// production client, Gitea over *gitea.Client and its administrator's
// token, against an HTTP Gitea that refuses that token on the token route
// of a user, as Gitea does: the robot is created with a password, mints
// its own token by Basic auth and the token is stored; a robot that
// exists already, with a password nobody knows, is created again first.
func TestGitea_TheRobotMintsItsTokenByBasicAuth(t *testing.T) {
	ctx := context.Background()
	g := &giteaAuthServer{passwords: map[string]string{}}
	srv := httptest.NewServer(g)
	defer srv.Close()
	admin := gitea.NewWithHTTP(srv.URL, adminToken, srv.Client())

	// The route refuses the administrator's token: the call the bootstrap
	// made before it minted as the robot.
	g.passwords[FleetRobot] = "unknown"
	if _, err := admin.CreateUserAccessToken(ctx, FleetRobot, TokenName, TokenScopes); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("the administrator's token on /users/%s/tokens: %v, want HTTP 401", FleetRobot, err)
	}

	g.requests = nil
	ts := newFakeTokenStore()
	if err := EnsureFleetRobot(ctx, Gitea{Client: admin}, ts, "t01.omani.works", "openova", "sovereign-regions"); err != nil {
		t.Fatalf("EnsureFleetRobot: %v", err)
	}
	want := []string{
		"PUT /api/v1/repos/openova/sovereign-regions/collaborators/catalyst-continuum-bot",
		"DELETE /api/v1/admin/users/catalyst-fleet-bot",
		"POST /api/v1/admin/users",
		"PUT /api/v1/repos/openova/sovereign-regions/collaborators/catalyst-fleet-bot",
		"POST /api/v1/users/catalyst-fleet-bot/tokens",
	}
	if !sliceEq(g.requests, want) {
		t.Errorf("requests:\n got  %v\n want %v", g.requests, want)
	}
	if v := ts.values[FleetRobot]; v != "minted-by-catalyst-fleet-bot" {
		t.Errorf("stored token of %s: %q, want minted-by-catalyst-fleet-bot", FleetRobot, v)
	}
}

// TestTeardown_RemovesTheRobotAndLeavesRepositories: Teardown deletes the
// robot, with its token, and then the store path, and leaves an `iac`
// repository an earlier version created where it is.
func TestTeardown_RemovesTheRobotAndLeavesRepositories(t *testing.T) {
	ctx := context.Background()
	gc := newFakeGitea()
	ts := newFakeTokenStore()

	if _, err := Bootstrap(ctx, gc, ts, Input{Slug: "acme", DisplayName: "ACME", SovereignFQDN: "t01.omani.works"}); err != nil {
		t.Fatalf("bootstrap precondition: %v", err)
	}
	gc.repos["acme/iac"] = gitea.Repo{Name: "iac", FullName: "acme/iac"}
	gc.calls = nil

	if err := Teardown(ctx, gc, ts, "acme"); err != nil {
		t.Fatalf("Teardown: %v", err)
	}

	wantCalls := []string{"DeleteAdminUser/acme-iac-bot"}
	if !sliceEq(gc.calls, wantCalls) {
		t.Errorf("teardown Gitea calls:\n got  %v\n want %v", gc.calls, wantCalls)
	}
	if _, ok := gc.repos["acme/iac"]; !ok {
		t.Errorf("Teardown deleted the legacy repository acme/iac")
	}
	if _, ok := gc.users["acme-iac-bot"]; ok {
		t.Errorf("robot user still present after Teardown")
	}
	if len(gc.tokens) != 0 {
		t.Errorf("robot tokens after Teardown: %v, want none", gc.tokens)
	}
	// OpenBao path deleted too, after the Gitea calls.
	if _, ok := ts.values["acme-iac-bot"]; ok {
		t.Errorf("store path should have been deleted; values=%v", ts.values)
	}
	if n := len(ts.calls); n == 0 || ts.calls[n-1] != "DeleteToken/acme-iac-bot" {
		t.Errorf("store calls: got %v, want DeleteToken/acme-iac-bot last", ts.calls)
	}
}

// TestTeardown_AfterARefusedLogin: while the organization-controller has no
// producer identity at OpenBao (no projected token, or no role
// producer-organization-controller), Teardown returns an error that wraps
// ErrLoginRefused, never nil, and the stored token stays, so the caller
// keeps its finalizer; once the login works, the same Teardown removes the
// stored token and returns nil.
func TestTeardown_AfterARefusedLogin(t *testing.T) {
	ctx := context.Background()
	const path = "catalyst-system/sa/catalyst-api-cutover-driver/gitea-robot-acme-iac-bot/e1"
	for name, refused := range map[string]func(addr string) *OpenBaoStore{
		"login refused": func(addr string) *OpenBaoStore { return newTestStore(t, addr, "workload") },
		"no token": func(addr string) *OpenBaoStore {
			return NewOpenBaoStore(OpenBaoConfig{Addr: addr, Role: Role, TokenFile: filepath.Join(t.TempDir(), "absent")})
		},
	} {
		bao, srv := newFakeBao(t)
		store := newTestStore(t, srv.URL, Role)
		gc := newFakeGitea()
		if _, err := Bootstrap(ctx, gc, store, Input{Slug: "acme", DisplayName: "ACME", SovereignFQDN: "t01.omani.works"}); err != nil {
			t.Fatalf("%s: bootstrap precondition: %v", name, err)
		}
		gc.calls = nil
		err := Teardown(ctx, gc, refused(srv.URL), "acme")
		if !errors.Is(err, ErrLoginRefused) {
			t.Errorf("%s: Teardown: %v, want an error that wraps ErrLoginRefused", name, err)
		}
		if got := bao.values[path]; len(got) != 1 {
			t.Errorf("%s: stored token after the refused Teardown: %v, want the one version Bootstrap wrote", name, got)
		}
		if err := Teardown(ctx, gc, store, "acme"); err != nil {
			t.Errorf("%s: Teardown once the login works: %v, want nil", name, err)
		}
		if got, ok := bao.values[path]; ok {
			t.Errorf("%s: stored token after the second Teardown: %v, want the path gone", name, got)
		}
		want := []string{"DeleteAdminUser/acme-iac-bot", "DeleteAdminUser/acme-iac-bot"}
		if !sliceEq(gc.calls, want) {
			t.Errorf("%s: teardown Gitea calls:\n got  %v\n want %v", name, gc.calls, want)
		}
	}
}

func TestTeardown_RejectsEmptySlug(t *testing.T) {
	if err := Teardown(context.Background(), newFakeGitea(), newFakeTokenStore(), ""); err == nil {
		t.Errorf("Teardown accepted empty slug")
	}
}

// ----------------------------------------------------------- helpers --

func sliceEq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

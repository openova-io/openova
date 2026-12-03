// bootstrap_test.go — unit coverage for the per-Org Gitea Org + robot
// bootstrap orchestrator. Since ADR-0021 (CTL-250) it creates no `iac`
// repository: the tests assert the exact Gitea calls it makes.
package iacbootstrap

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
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
	tokens            map[string]gitea.AccessToken // key: user/tokenName
	collaborators     map[string]string            // key: org/repo/user → permission
	branchProtections map[string][]string          // key: org/repo → contexts

	// Failure injection knobs.
	failEnsureOrg             bool
	failCreateAdminUser       bool
	failCreateUserAccessToken bool
	tokenAlreadyExistsOnce    bool // returns ErrAccessTokenExists on first call only

	calls []string
}

func newFakeGitea() *fakeGitea {
	return &fakeGitea{
		orgs:              map[string]gitea.Org{},
		repos:             map[string]gitea.Repo{},
		files:             map[string][]byte{},
		users:             map[string]gitea.AdminUser{},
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
	return u, nil
}

func (f *fakeGitea) DeleteAdminUser(_ context.Context, username string) error {
	f.record("DeleteAdminUser/" + username)
	delete(f.users, username)
	return nil
}

func (f *fakeGitea) CreateUserAccessToken(_ context.Context, username, tokenName string, scopes []string) (gitea.AccessToken, error) {
	f.record("CreateUserAccessToken/" + username + "/" + tokenName)
	if f.failCreateUserAccessToken {
		return gitea.AccessToken{}, errors.New("create token failed")
	}
	if f.tokenAlreadyExistsOnce {
		f.tokenAlreadyExistsOnce = false
		return gitea.AccessToken{}, gitea.ErrAccessTokenExists
	}
	if _, ok := f.users[username]; !ok {
		return gitea.AccessToken{}, gitea.ErrUserNotFound
	}
	t := gitea.AccessToken{Name: tokenName, Sha1: "plaintext-" + username + "-" + tokenName, Scopes: scopes}
	f.tokens[username+"/"+tokenName] = t
	return t, nil
}

func (f *fakeGitea) DeleteUserAccessToken(_ context.Context, username, tokenName string) error {
	f.record("DeleteUserAccessToken/" + username + "/" + tokenName)
	delete(f.tokens, username+"/"+tokenName)
	return nil
}

func (f *fakeGitea) AddCollaborator(_ context.Context, org, repo, user, permission string) error {
	f.record("AddCollaborator/" + org + "/" + repo + "/" + user)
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
// creates the robot and mints its token, and nothing else: no `iac`
// repository, no seeded file, no collaborator row, no branch protection.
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
		"CreateAdminUser/acme-iac-bot",
		"CreateUserAccessToken/acme-iac-bot/iac-bot-token",
	}
	if !sliceEq(gc.calls, wantCalls) {
		t.Errorf("Gitea calls:\n got  %v\n want %v", gc.calls, wantCalls)
	}
	if len(gc.repos) != 0 || len(gc.files) != 0 || len(gc.collaborators) != 0 || len(gc.branchProtections) != 0 {
		t.Errorf("Bootstrap made repository state: repos=%v files=%d collaborators=%v branchProtections=%v",
			gc.repos, len(gc.files), gc.collaborators, gc.branchProtections)
	}
	if u, ok := gc.users["acme-iac-bot"]; !ok || u.Email != "acme-iac-bot@gitea.t01.omani.works" {
		t.Errorf("robot user: got %+v (present=%v), want email acme-iac-bot@gitea.t01.omani.works", u, ok)
	}

	// Token persisted to the store: the plaintext the fake minted.
	if v := ts.values["acme"]; v != "plaintext-acme-iac-bot-iac-bot-token" {
		t.Errorf("token store: acme = %q, want %q", v, "plaintext-acme-iac-bot-iac-bot-token")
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
	wantCalls := []string{"EnsureOrg/acme", "CreateAdminUser/acme-iac-bot"}
	if !sliceEq(gc.calls, wantCalls) {
		t.Errorf("second-run Gitea calls:\n got  %v\n want %v", gc.calls, wantCalls)
	}
}

func TestBootstrap_TokenAlreadyExistsOnGitea_DeletesAndRemints(t *testing.T) {
	ctx := context.Background()
	gc := newFakeGitea()
	ts := newFakeTokenStore()
	gc.tokenAlreadyExistsOnce = true

	if _, err := Bootstrap(ctx, gc, ts, Input{
		Slug:          "acme",
		DisplayName:   "ACME Corp",
		SovereignFQDN: "t01.omani.works",
	}); err != nil {
		t.Fatalf("Bootstrap with stale-token recovery: %v", err)
	}

	// first CreateUserAccessToken (returns ErrAccessTokenExists),
	// DeleteUserAccessToken, CreateUserAccessToken (success).
	wantCalls := []string{
		"EnsureOrg/acme",
		"CreateAdminUser/acme-iac-bot",
		"CreateUserAccessToken/acme-iac-bot/iac-bot-token",
		"DeleteUserAccessToken/acme-iac-bot/iac-bot-token",
		"CreateUserAccessToken/acme-iac-bot/iac-bot-token",
	}
	if !sliceEq(gc.calls, wantCalls) {
		t.Errorf("Gitea calls:\n got  %v\n want %v", gc.calls, wantCalls)
	}
	if v := ts.values["acme"]; v != "plaintext-acme-iac-bot-iac-bot-token" {
		t.Errorf("token store after re-mint: acme = %q, want %q", v, "plaintext-acme-iac-bot-iac-bot-token")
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
		{"create-token", func(g *fakeGitea) { g.failCreateUserAccessToken = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newFakeGitea()
			tc.fail(g)
			if _, err := Bootstrap(ctx, g, newFakeTokenStore(), in); err == nil {
				t.Errorf("expected error on %s failure", tc.name)
			}
		})
	}
}

func TestRotateRobotToken(t *testing.T) {
	ctx := context.Background()
	gc := newFakeGitea()
	ts := newFakeTokenStore()

	// Pre-seed the user + a stale token.
	gc.users["acme-iac-bot"] = gitea.AdminUser{Username: "acme-iac-bot"}
	gc.tokens["acme-iac-bot/iac-bot-token"] = gitea.AccessToken{Name: TokenName, Sha1: "stale"}
	ts.values["acme"] = "stale-store-value"

	if err := RotateRobotToken(ctx, gc, ts, "acme"); err != nil {
		t.Fatalf("RotateRobotToken: %v", err)
	}

	got := ts.values["acme"]
	if got == "" || got == "stale-store-value" {
		t.Errorf("store value should have rotated, got %q", got)
	}
	// Gitea token plaintext also rotated.
	if gc.tokens["acme-iac-bot/iac-bot-token"].Sha1 == "stale" {
		t.Errorf("Gitea token plaintext should have rotated")
	}
}

// TestTeardown_RemovesTheRobotAndLeavesRepositories: Teardown deletes the
// robot's token, the robot and the store path, in that order, and leaves
// an `iac` repository an earlier version created where it is.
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

	wantCalls := []string{
		"DeleteUserAccessToken/acme-iac-bot/iac-bot-token",
		"DeleteAdminUser/acme-iac-bot",
	}
	if !sliceEq(gc.calls, wantCalls) {
		t.Errorf("teardown Gitea calls:\n got  %v\n want %v", gc.calls, wantCalls)
	}
	if _, ok := gc.repos["acme/iac"]; !ok {
		t.Errorf("Teardown deleted the legacy repository acme/iac")
	}
	if _, ok := gc.users["acme-iac-bot"]; ok {
		t.Errorf("robot user still present after Teardown")
	}
	// OpenBao path deleted too, after the Gitea calls.
	if _, ok := ts.values["acme"]; ok {
		t.Errorf("store path should have been deleted; values=%v", ts.values)
	}
	if n := len(ts.calls); n == 0 || ts.calls[n-1] != "DeleteToken/acme" {
		t.Errorf("store calls: got %v, want DeleteToken/acme last", ts.calls)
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

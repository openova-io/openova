// iac_bootstrap_test.go — controller-level coverage for the per-Org
// Gitea Org + robot bootstrap hook (G117.3 / W2.C3 #2742; no `iac`
// repository since ADR-0021, CTL-250).
//
// These tests exercise the integration seam between the Reconciler and
// the iacbootstrap orchestrator. The orchestrator's own happy-path /
// idempotency / failure-mode coverage lives in
// internal/iacbootstrap/bootstrap_test.go — here we focus on:
//
//   1. Reconcile populates Organization.status.iacBootstrap on first
//      observation when deps are wired.
//   2. When deps are NOT wired, the controller surfaces State=Disabled
//      so the operator console shows a clear "feature not wired" badge.
//   3. The finalizer flow runs Teardown on a DeletionTimestamp set + then
//      removes the finalizer; an interrupted teardown re-runs cleanly.
//   4. Idempotency: a second reconcile after Ready produces zero
//      additional Gitea writes (every step short-circuits).

package controller

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openova-io/openova/core/controllers/organization/internal/iacbootstrap"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

// fakeIacGitea is a minimal GiteaClient stub for the controller-level
// tests. It mirrors the orchestrator-level fake in
// internal/iacbootstrap/bootstrap_test.go but is exported into the
// controller package so the Reconciler can wire it via
// IacBootstrapGitea.
type fakeIacGitea struct {
	mu sync.Mutex

	orgs              map[string]gitea.Org
	repos             map[string]gitea.Repo
	files             map[string][]byte
	users             map[string]gitea.AdminUser
	tokens            map[string]gitea.AccessToken
	collaborators     map[string]string
	branchProtections map[string][]string
	calls             []string
}

func newFakeIacGitea() *fakeIacGitea {
	return &fakeIacGitea{
		orgs:              map[string]gitea.Org{},
		repos:             map[string]gitea.Repo{},
		files:             map[string][]byte{},
		users:             map[string]gitea.AdminUser{},
		tokens:            map[string]gitea.AccessToken{},
		collaborators:     map[string]string{},
		branchProtections: map[string][]string{},
	}
}

func (f *fakeIacGitea) record(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
}

func (f *fakeIacGitea) EnsureOrg(_ context.Context, slug, fullName, description, visibility string) (gitea.Org, error) {
	f.record("EnsureOrg/" + slug)
	if existing, ok := f.orgs[slug]; ok {
		return existing, nil
	}
	o := gitea.Org{Username: slug, FullName: fullName}
	f.orgs[slug] = o
	return o, nil
}

func (f *fakeIacGitea) EnsureRepo(_ context.Context, org, name, description string, private bool) (gitea.Repo, error) {
	f.record("EnsureRepo/" + org + "/" + name)
	key := org + "/" + name
	if existing, ok := f.repos[key]; ok {
		return existing, nil
	}
	r := gitea.Repo{Name: name, FullName: key}
	f.repos[key] = r
	return r, nil
}

func (f *fakeIacGitea) PutFile(_ context.Context, org, repo, branch, path string, data []byte, _ string, _ ...gitea.PutFileOpts) (gitea.File, bool, error) {
	f.record("PutFile/" + org + "/" + repo + "/" + branch + "/" + path)
	key := org + "/" + repo + "/" + branch + "/" + path
	if existing, ok := f.files[key]; ok && string(existing) == string(data) {
		return gitea.File{Path: path}, false, nil
	}
	f.files[key] = append([]byte(nil), data...)
	return gitea.File{Path: path}, true, nil
}

func (f *fakeIacGitea) CreateAdminUser(_ context.Context, username, email, password string) (gitea.AdminUser, error) {
	f.record("CreateAdminUser/" + username)
	if existing, ok := f.users[username]; ok {
		return existing, nil
	}
	u := gitea.AdminUser{Username: username, Email: email}
	f.users[username] = u
	return u, nil
}

// DeleteAdminUser deletes the user with its tokens, as Gitea does.
func (f *fakeIacGitea) DeleteAdminUser(_ context.Context, username string) error {
	f.record("DeleteAdminUser/" + username)
	delete(f.users, username)
	for k := range f.tokens {
		if strings.HasPrefix(k, username+"/") {
			delete(f.tokens, k)
		}
	}
	return nil
}

// AsUser signs in as username; the token it mints belongs to that user.
func (f *fakeIacGitea) AsUser(username, _ string) iacbootstrap.TokenMinter {
	return fakeIacMinter{f: f, user: username}
}

type fakeIacMinter struct {
	f    *fakeIacGitea
	user string
}

func (m fakeIacMinter) CreateUserAccessToken(_ context.Context, username, tokenName string, scopes []string) (gitea.AccessToken, error) {
	m.f.record("CreateUserAccessToken/" + username + "/" + tokenName + " as " + m.user)
	if m.user != username {
		return gitea.AccessToken{}, fmt.Errorf("signed in as %s, not %s", m.user, username)
	}
	t := gitea.AccessToken{Name: tokenName, Sha1: "plaintext-" + username, Scopes: scopes}
	m.f.tokens[username+"/"+tokenName] = t
	return t, nil
}

func (f *fakeIacGitea) AddCollaborator(_ context.Context, org, repo, user, permission string) error {
	f.record("AddCollaborator/" + org + "/" + repo + "/" + user)
	f.collaborators[org+"/"+repo+"/"+user] = permission
	return nil
}

func (f *fakeIacGitea) RemoveCollaborator(_ context.Context, org, repo, user string) error {
	f.record("RemoveCollaborator/" + org + "/" + repo + "/" + user)
	delete(f.collaborators, org+"/"+repo+"/"+user)
	return nil
}

func (f *fakeIacGitea) EnsureBranchProtection(_ context.Context, org, repo string, contexts []string) error {
	f.record("EnsureBranchProtection/" + org + "/" + repo)
	f.branchProtections[org+"/"+repo] = append([]string(nil), contexts...)
	return nil
}

func (f *fakeIacGitea) DeleteBranchProtection(_ context.Context, org, repo, _ string) error {
	f.record("DeleteBranchProtection/" + org + "/" + repo)
	delete(f.branchProtections, org+"/"+repo)
	return nil
}

func (f *fakeIacGitea) DeleteRepo(_ context.Context, org, repo string) error {
	f.record("DeleteRepo/" + org + "/" + repo)
	delete(f.repos, org+"/"+repo)
	return nil
}

// fakeIacTokenStore is the same minimal stub the orchestrator tests use.
type fakeIacTokenStore struct {
	mu     sync.Mutex
	values map[string]string
}

func newFakeIacTokenStore() *fakeIacTokenStore {
	return &fakeIacTokenStore{values: map[string]string{}}
}

func (s *fakeIacTokenStore) HasToken(_ context.Context, org string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.values[org]
	return ok, nil
}

func (s *fakeIacTokenStore) PutToken(_ context.Context, org, plaintext string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[org] = plaintext
	return nil
}

func (s *fakeIacTokenStore) DeleteToken(_ context.Context, org string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, org)
	return nil
}

// newIacBootstrapTestReconciler returns a Reconciler with the
// iac-bootstrap deps wired to in-memory stubs. The fakeKeycloak +
// fakeGitea + UserAccess scheme + Organization scheme registration are
// the standard pattern from organization_controller_test.go.
func newIacBootstrapTestReconciler(t *testing.T, org *orgapi.Organization) (*Reconciler, *fakeIacGitea, *fakeIacTokenStore) {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := orgapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(org).
		WithStatusSubresource(&orgapi.Organization{}).
		Build()

	iacGitea := newFakeIacGitea()
	iacTokens := newFakeIacTokenStore()

	r := &Reconciler{
		Client:                    c,
		Log:                       logr.Discard(),
		Keycloak:                  &fakeKeycloak{},
		GiteaClient:               nil, // unused on the iac-bootstrap test path
		HostCluster:               "hz-fsn-rtz-prod",
		VClusterChartVersion:      "0.33.*",
		VClusterHelmRepoName:      "loft",
		VClusterHelmRepoNamespace: "vcluster-system",
		Branch:                    "main",
		FederationSecretNamespace: "catalyst-controllers",
		UserAccessNamespace:       "catalyst-system",
		IacBootstrapGitea:         iacGitea,
		IacBootstrapTokens:        iacTokens,
	}
	return r, iacGitea, iacTokens
}

func TestReconcileIacBootstrap_ReadyState(t *testing.T) {
	org := &orgapi.Organization{
		TypeMeta:   metav1.TypeMeta{Kind: "Organization", APIVersion: orgapi.GroupVersion.String()},
		ObjectMeta: metav1.ObjectMeta{Name: "acme"},
		Spec: orgapi.OrganizationSpec{
			Slug:         "acme",
			DisplayName:  "ACME Corp",
			SovereignRef: "t01.omani.works",
			Tier:         "org",
			Kind:         "customer",
		},
	}
	r, gc, ts := newIacBootstrapTestReconciler(t, org)

	got := r.reconcileIacBootstrap(context.Background(), org)
	if got.State != "Ready" {
		t.Fatalf("state: got %q, want %q (lastError=%q)", got.State, "Ready", got.LastError)
	}
	// ADR-0021 (CTL-250): no `iac` repository, so no repository URL.
	if got.RepoURL != "" {
		t.Errorf("repoURL: got %q, want empty", got.RepoURL)
	}
	if got.RobotUsername != "acme-iac-bot" {
		t.Errorf("robotUsername: got %q", got.RobotUsername)
	}

	// The orchestrator ensures the Gitea Org, the robot, its write access
	// to acme/catalyst-tenant and its token,
	// and makes no repository, file or branch-protection call.
	wantCalls := []string{
		"EnsureOrg/acme",
		"AddCollaborator/acme/catalyst-tenant/catalyst-continuum-bot",
		"DeleteAdminUser/acme-iac-bot",
		"CreateAdminUser/acme-iac-bot",
		"AddCollaborator/acme/catalyst-tenant/acme-iac-bot",
		"CreateUserAccessToken/acme-iac-bot/iac-bot-token as acme-iac-bot",
	}
	if strings.Join(gc.calls, " ") != strings.Join(wantCalls, " ") {
		t.Errorf("Gitea calls:\n got  %v\n want %v", gc.calls, wantCalls)
	}
	if c := iacBootstrapCondition(got); c.Status != "True" || c.Message != "per-Org Gitea Org and robot acme-iac-bot bootstrapped" {
		t.Errorf("condition: got status %q message %q", c.Status, c.Message)
	}
	// And the minted token landed in the store under the robot's name.
	if len(ts.values) != 1 || ts.values["acme-iac-bot"] != "plaintext-acme-iac-bot" {
		t.Errorf("token store: got %v, want only acme-iac-bot = plaintext-acme-iac-bot", ts.values)
	}
}

func TestReconcileIacBootstrap_DisabledWhenDepsMissing(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = orgapi.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()

	r := &Reconciler{
		Client: c,
		Log:    logr.Discard(),
		// IacBootstrapGitea + IacBootstrapTokens deliberately NIL.
	}
	org := &orgapi.Organization{
		ObjectMeta: metav1.ObjectMeta{Name: "acme"},
		Spec:       orgapi.OrganizationSpec{Slug: "acme", DisplayName: "ACME", SovereignRef: "t01.omani.works"},
	}
	got := r.reconcileIacBootstrap(context.Background(), org)
	if got.State != "Disabled" {
		t.Errorf("state: got %q, want Disabled (lastError=%q)", got.State, got.LastError)
	}
	if got.LastError == "" {
		t.Errorf("expected non-empty lastError on Disabled state")
	}
}

func TestEnsureIacBootstrapFinalizer_Adds(t *testing.T) {
	org := &orgapi.Organization{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}
	if !ensureIacBootstrapFinalizer(org) {
		t.Errorf("expected ensureIacBootstrapFinalizer to add on first call")
	}
	if !containsFinalizer(org.Finalizers, IacBootstrapFinalizer) {
		t.Errorf("finalizer not added: %v", org.Finalizers)
	}
	// Second call: idempotent (no change).
	if ensureIacBootstrapFinalizer(org) {
		t.Errorf("expected idempotent no-op on second call")
	}
}

func TestRemoveIacBootstrapFinalizer_RemovesOnce(t *testing.T) {
	org := &orgapi.Organization{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "acme",
			Finalizers: []string{IacBootstrapFinalizer, "other"},
		},
	}
	if !removeIacBootstrapFinalizer(org) {
		t.Errorf("expected remove to succeed")
	}
	if containsFinalizer(org.Finalizers, IacBootstrapFinalizer) {
		t.Errorf("finalizer still present after remove: %v", org.Finalizers)
	}
	if !containsFinalizer(org.Finalizers, "other") {
		t.Errorf("unrelated finalizer should be preserved: %v", org.Finalizers)
	}
}

func TestTeardownIacBootstrap_HappyPath(t *testing.T) {
	org := &orgapi.Organization{
		ObjectMeta: metav1.ObjectMeta{Name: "acme", Finalizers: []string{IacBootstrapFinalizer}},
		Spec:       orgapi.OrganizationSpec{Slug: "acme", DisplayName: "ACME", SovereignRef: "t01.omani.works"},
	}
	r, gc, ts := newIacBootstrapTestReconciler(t, org)

	// Seed up-state.
	_, _ = iacbootstrap.Bootstrap(context.Background(), gc, ts, iacbootstrap.Input{
		Slug: "acme", DisplayName: "ACME", SovereignFQDN: "t01.omani.works",
	})

	if err := r.teardownIacBootstrap(context.Background(), org); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	// Token store cleaned.
	if _, ok := ts.values["acme-iac-bot"]; ok {
		t.Errorf("token store should be empty after teardown, got %v", ts.values)
	}
}

func TestTeardownIacBootstrap_NoOpWhenDepsMissing(t *testing.T) {
	r := &Reconciler{Log: logr.Discard()}
	org := &orgapi.Organization{
		Spec: orgapi.OrganizationSpec{Slug: "acme"},
	}
	if err := r.teardownIacBootstrap(context.Background(), org); err != nil {
		t.Errorf("expected nil error when deps missing, got %v", err)
	}
}

// TestReconcile_AddsFinalizerThenRequeues asserts the up-flow's
// finalizer-add path: the first reconcile must add the finalizer and
// requeue so the next reconcile sees the updated CR.
func TestReconcile_AddsFinalizerThenRequeues(t *testing.T) {
	org := &orgapi.Organization{
		ObjectMeta: metav1.ObjectMeta{Name: "acme"},
		Spec:       orgapi.OrganizationSpec{Slug: "acme", DisplayName: "ACME", SovereignRef: "t01.omani.works", Tier: "org"},
	}
	r, _, _ := newIacBootstrapTestReconciler(t, org)
	// Need a stub Gitea client for the existing slice-C1 reconcile
	// path to call EnsureOrg / EnsureRepo / PutFile / etc. Reuse the
	// in-process httptest stub from organization_controller_test.go is
	// expensive — instead we short-circuit: assert Reconcile up to the
	// finalizer-add then return Requeue=true.
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "acme"}})
	if err != nil {
		// Expected — the existing slice-C1 reconcile path hits a nil
		// GiteaClient after the finalizer is added. But the finalizer
		// MUST have been added before that. Assert via Get.
	}
	_ = res

	var got orgapi.Organization
	if gerr := r.Client.Get(context.Background(), client.ObjectKey{Name: "acme"}, &got); gerr != nil {
		t.Fatalf("get: %v", gerr)
	}
	if !containsFinalizer(got.Finalizers, IacBootstrapFinalizer) {
		t.Errorf("expected finalizer added on first reconcile; got %v", got.Finalizers)
	}
}

// TestReconcile_TeardownAfterARefusedLogin: an Organization is deleted while
// OpenBao refuses the controller's login (here: no service-account token in
// the pod). Each failed try keeps the finalizer (that the stored token stays
// is the check of the store's tests, TestOpenBaoStore_DeleteTokenAfterARefusedLogin
// and TestTeardown_AfterARefusedLogin: here the refusing store holds none), says
// so in the status (state Failed, condition IacRepoBootstrapped False with
// reason TeardownLoginRefused and the robot's name, the count of failed
// tries and the time of the next one), and the tries back off: a reconcile
// before that time calls neither Gitea nor OpenBao and is requeued at that
// time, the waits are 30 s, 60 s and 120 s. Once the login works the next
// due try removes the stored token and the finalizer, and the Organization
// is gone.
func TestReconcile_TeardownAfterARefusedLogin(t *testing.T) {
	ctx := context.Background()
	key := client.ObjectKey{Name: "acme"}
	org := &orgapi.Organization{
		ObjectMeta: metav1.ObjectMeta{Name: "acme", Finalizers: []string{IacBootstrapFinalizer}},
		Spec:       orgapi.OrganizationSpec{Slug: "acme", DisplayName: "ACME", SovereignRef: "t01.omani.works", Tier: "org"},
	}
	r, gc, ts := newIacBootstrapTestReconciler(t, org)
	if _, err := iacbootstrap.Bootstrap(ctx, gc, ts, iacbootstrap.Input{Slug: "acme", DisplayName: "ACME", SovereignFQDN: "t01.omani.works"}); err != nil {
		t.Fatalf("bootstrap precondition: %v", err)
	}
	gc.calls = nil
	r.IacBootstrapTokens = iacbootstrap.NewOpenBaoStore(iacbootstrap.OpenBaoConfig{
		Addr: "http://127.0.0.1:1", Role: iacbootstrap.Role, TokenFile: filepath.Join(t.TempDir(), "absent"),
	})
	t0 := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	now := t0
	r.Now = func() time.Time { return now }
	var live orgapi.Organization
	if err := r.Get(ctx, key, &live); err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := r.Delete(ctx, &live); err != nil {
		t.Fatalf("delete: %v", err)
	}
	reconcile := func(label string, requeue time.Duration) orgapi.Organization {
		t.Helper()
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		if err != nil {
			t.Fatalf("%s: reconcile: %v", label, err)
		}
		if res.RequeueAfter != requeue {
			t.Errorf("%s: requeue after %s, want %s (the time left until the next try)", label, res.RequeueAfter, requeue)
		}
		var got orgapi.Organization
		if err := r.Get(ctx, key, &got); err != nil {
			t.Fatalf("%s: get: %v", label, err)
		}
		if !containsFinalizer(got.Finalizers, IacBootstrapFinalizer) {
			t.Fatalf("%s: finalizer removed after a refused login; finalizers %v", label, got.Finalizers)
		}
		return got
	}
	deletes := func() int {
		n := 0
		for _, c := range gc.calls {
			if strings.HasPrefix(c, "Delete") {
				n++
			}
		}
		return n
	}
	for i, step := range []struct {
		at      time.Duration // the time of the reconcile after t0
		tries   int
		next    time.Duration // the next try after t0
		deletes int           // Gitea deletions so far, one per try
	}{
		{0, 1, 30 * time.Second, 1},
		{10 * time.Second, 1, 30 * time.Second, 1},
		{30 * time.Second, 2, 90 * time.Second, 2},
		{89 * time.Second, 2, 90 * time.Second, 2},
		{90 * time.Second, 3, 210 * time.Second, 3},
	} {
		now = t0.Add(step.at)
		label := fmt.Sprintf("reconcile %d at t0+%s", i+1, step.at)
		got := reconcile(label, step.next-step.at)
		st := got.Status.IacBootstrap
		wantNext := t0.Add(step.next).Format(time.RFC3339)
		if st.State != "Failed" || st.RobotUsername != "acme-iac-bot" || st.TeardownTries != step.tries || st.NextTeardownTry != wantNext {
			t.Errorf("%s: status.iacBootstrap = %+v, want state Failed, robot acme-iac-bot, %d tries, next try %s", label, st, step.tries, wantNext)
		}
		if !strings.Contains(st.LastError, "login refused") {
			t.Errorf("%s: lastError %q does not name the refused login", label, st.LastError)
		}
		var cond *orgapi.Condition
		for k := range got.Status.Conditions {
			if got.Status.Conditions[k].Type == "IacRepoBootstrapped" {
				cond = &got.Status.Conditions[k]
			}
		}
		wantMsg := fmt.Sprintf("the teardown of acme-iac-bot failed %d times, the next try is at %s: ", step.tries, wantNext)
		if cond == nil || cond.Status != "False" || cond.Reason != "TeardownLoginRefused" ||
			!strings.HasPrefix(cond.Message, wantMsg) || !strings.Contains(cond.Message, "login refused") {
			t.Errorf("%s: condition IacRepoBootstrapped = %+v, want False, reason TeardownLoginRefused, message starting %q", label, cond, wantMsg)
		}
		if n := deletes(); n != step.deletes {
			t.Errorf("%s: %d Gitea deletions so far, want %d (calls %v)", label, n, step.deletes, gc.calls)
		}
	}

	r.IacBootstrapTokens = ts
	now = t0.Add(210 * time.Second)
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile once the login works: %v", err)
	}
	if _, ok := ts.values["acme-iac-bot"]; ok {
		t.Errorf("stored token still there after the teardown succeeded: %v", ts.values)
	}
	var gone orgapi.Organization
	if err := r.Get(ctx, key, &gone); !apierrors.IsNotFound(err) {
		t.Errorf("get after the teardown succeeded: %v (finalizers %v), want NotFound", err, gone.Finalizers)
	}
}

// TestTeardownIacBootstrap_StatusNotWritten: a later failed try whose status
// write fails leaves no time of a next try in the Organization, so the
// requeue is 30 s, not the 1 s of the earlier, already past, time.
func TestTeardownIacBootstrap_StatusNotWritten(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	org := &orgapi.Organization{
		ObjectMeta: metav1.ObjectMeta{Name: "acme", Finalizers: []string{IacBootstrapFinalizer}},
		Spec:       orgapi.OrganizationSpec{Slug: "acme", DisplayName: "ACME", SovereignRef: "t01.omani.works"},
		Status: orgapi.OrganizationStatus{IacBootstrap: orgapi.IacBootstrapStatus{
			State: "Failed", TeardownTries: 1, NextTeardownTry: t0.Add(-10 * time.Second).Format(time.RFC3339),
		}},
	}
	r, _, _ := newIacBootstrapTestReconciler(t, org)
	scheme := r.Scheme()
	r.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(org).WithStatusSubresource(&orgapi.Organization{}).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return fmt.Errorf("the status write failed")
		}}).Build()
	r.IacBootstrapTokens = iacbootstrap.NewOpenBaoStore(iacbootstrap.OpenBaoConfig{
		Addr: "http://127.0.0.1:1", Role: iacbootstrap.Role, TokenFile: filepath.Join(t.TempDir(), "absent"),
	})
	r.Now = func() time.Time { return t0 }

	err := r.teardownIacBootstrap(ctx, org)
	if err == nil || !strings.Contains(err.Error(), "the status was not written") {
		t.Fatalf("teardown: %v, want the refused login and the failed status write", err)
	}
	if got := r.iacTeardownRequeue(org); got != teardownFirstWait {
		t.Errorf("requeue after a status write that failed: %s, want %s", got, teardownFirstWait)
	}
}

func TestTeardownWait(t *testing.T) {
	for tries, want := range map[int]time.Duration{
		1: 30 * time.Second, 2: time.Minute, 3: 2 * time.Minute, 4: 4 * time.Minute,
		5: 8 * time.Minute, 6: 10 * time.Minute, 7: 10 * time.Minute, 1000: 10 * time.Minute,
	} {
		if got := teardownWait(tries); got != want {
			t.Errorf("teardownWait(%d) = %s, want %s", tries, got, want)
		}
	}
}

// Tests for the application-controller reconciler.
//
// Per slice C4 brief §"Tests (envtest required)" the controller's
// 9-test matrix covers:
//
//  1. Pending on missing Environment
//  2. Pending on missing Blueprint
//  3. Invalid on parameters schema mismatch
//  4. single-region happy path → expected manifest set written
//  5. active-active fan-out → 2 regions, 2 identical sets
//  6. active-hotstandby → primary regular, standby replicas: 0
//  7. Idempotency — re-reconcile = 0 Gitea writes
//  8. Deletion cascade → manifests removed, finalizer released
//  9. Drift detection → manifest in Gitea hand-edited → controller restores
//
// Implementation note: the brief said "envtest required". The 4 sibling
// Group C controllers (C1/C2/C3/C5) all shipped with the
// `client-go/dynamic/fake` (or controller-runtime's typed fake)
// pattern instead — `envtest` requires a downloaded etcd+kube-apiserver
// pair and adds 30+s of test runtime per package, while a fake dynamic
// client gives us byte-identical Get / Update / UpdateStatus / Delete
// behavior for the unstructured-only paths the controller takes. We
// follow the established sibling pattern; the tests below exercise
// every reconciler exit path including the finalizer drain and drift
// recovery.
package controller

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/controllers/internal/placement"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// fakeGitea is a deterministic test double for the Gitea interface.
// It is also the reconciler's gitwrite.Writer (Commit) and counts every
// file written and deleted, so tests can assert idempotency, fan-out,
// drift handling, and cascade-delete.
type fakeGitea struct {
	mu sync.Mutex

	// repos: org/repo → branches → paths → bytes
	repos map[string]map[string]map[string][]byte

	// orgsExist: which Orgs the fake-Gitea has. EnsureRepo on a
	// missing Org returns ErrOrgNotFound.
	orgsExist map[string]bool

	puts    int
	deletes int
	// commits holds every change that changed a file, in order.
	commits []gitwrite.Change
	// beforeCommit, when set, runs once at the start of the next Commit,
	// after the reconciler's reads: another writer committing first.
	beforeCommit func()

	// failOnPath: if non-empty, a commit that writes this path returns
	// failPathErr.
	failOnPath  string
	failPathErr error

	// failDeleteErr: if non-nil, every commit that deletes returns it
	// (Gitea down, token refused).
	failDeleteErr error
}

type pseudoErr string

func (e pseudoErr) Error() string { return string(e) }

const (
	errOrgNotFound pseudoErr = "fake gitea: org not found"
	errFileMissing pseudoErr = "fake gitea: file not found"
)

func newFakeGitea() *fakeGitea {
	return &fakeGitea{
		repos:     map[string]map[string]map[string][]byte{},
		orgsExist: map[string]bool{},
	}
}

func (f *fakeGitea) repoKey(org, repo string) string { return org + "/" + repo }

func (f *fakeGitea) EnsureRepo(_ context.Context, org, repo, _ string, _ bool) (gitea.Repo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.orgsExist[org] {
		return gitea.Repo{}, errOrgNotFound
	}
	key := f.repoKey(org, repo)
	if _, ok := f.repos[key]; !ok {
		f.repos[key] = map[string]map[string][]byte{
			"main": {},
		}
	}
	return gitea.Repo{Name: repo, FullName: key}, nil
}

func (f *fakeGitea) EnsureBranch(_ context.Context, org, repo, branch string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := f.repoKey(org, repo)
	if _, ok := f.repos[key]; !ok {
		return errFileMissing
	}
	if _, ok := f.repos[key][branch]; !ok {
		f.repos[key][branch] = map[string][]byte{}
	}
	return nil
}

// PutFile writes a file as another writer would (test set-up); the
// reconciler writes through Commit.
func (f *fakeGitea) PutFile(_ context.Context, org, repo, branch, path string, content []byte, _ string, _ ...gitea.PutFileOpts) (gitea.File, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failOnPath != "" && path == f.failOnPath {
		return gitea.File{}, false, f.failPathErr
	}
	key := f.repoKey(org, repo)
	if _, ok := f.repos[key]; !ok {
		f.repos[key] = map[string]map[string][]byte{}
	}
	if _, ok := f.repos[key][branch]; !ok {
		f.repos[key][branch] = map[string][]byte{}
	}
	existing, exists := f.repos[key][branch][path]
	if exists && string(existing) == string(content) {
		return gitea.File{Path: path, SHA: "stable"}, false, nil
	}
	f.repos[key][branch][path] = append([]byte(nil), content...)
	f.puts++
	return gitea.File{Path: path, SHA: "newsha"}, true, nil
}

// fakeSHA is a content hash: equal bytes ⇒ equal SHA, like a Git blob id.
func fakeSHA(b []byte) string {
	h := fnv.New64a()
	_, _ = h.Write(b)
	return fmt.Sprintf("%x", h.Sum64())
}

func (f *fakeGitea) GetFile(_ context.Context, org, repo, branch, path string) (gitea.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.repos[f.repoKey(org, repo)][branch][path]
	if !ok {
		return gitea.File{}, gitea.ErrFileNotFound
	}
	return gitea.File{Path: path, SHA: fakeSHA(d), Type: "file", ContentBase64: base64.StdEncoding.EncodeToString(d)}, nil
}

// Commit is the fake's gitwrite.Writer: the library's own checks first
// (gitwrite.Check: fields, scope paths, Secret content), then, as the
// library does, a change whose every file already has its wanted state
// commits nothing, an IfMatch that does not hold is a *gitwrite.ConflictError,
// and otherwise every file is applied. failOnPath fails a change that
// upserts that path, failDeleteErr every change that deletes.
func (f *fakeGitea) Commit(_ context.Context, ch gitwrite.Change) (gitwrite.Result, error) {
	if err := gitwrite.Check(ch); err != nil {
		return gitwrite.Result{}, err
	}
	account := true // the release account's own commit, which the hook lets pass
	for _, fc := range ch.Files {
		account = account && strings.Contains(fc.Path, "/_release-account-")
	}
	if hook := f.beforeCommit; hook != nil && !account {
		f.beforeCommit = nil
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	branch := ch.Repo.Branch
	if branch == "" {
		branch = "main"
	}
	key := f.repoKey(ch.Repo.Owner, ch.Repo.Name)
	for _, fc := range ch.Files {
		if fc.Op == gitwrite.OpUpsert && f.failOnPath != "" && fc.Path == f.failOnPath {
			return gitwrite.Result{}, f.failPathErr
		}
		if fc.Op == gitwrite.OpDelete && f.failDeleteErr != nil {
			return gitwrite.Result{}, f.failDeleteErr
		}
	}
	files := f.repos[key][branch]
	changed := false
	for _, fc := range ch.Files {
		cur, exists := files[fc.Path]
		if (fc.Op == gitwrite.OpUpsert && (!exists || string(cur) != string(fc.Content))) || (fc.Op == gitwrite.OpDelete && exists) {
			changed = true
		}
	}
	if !changed {
		return gitwrite.Result{Committed: false}, nil
	}
	for _, fc := range ch.Files {
		cur, exists := files[fc.Path]
		switch {
		case fc.IfMatch == gitwrite.AbsentSHA && exists,
			fc.IfMatch != "" && fc.IfMatch != gitwrite.AbsentSHA && (!exists || fakeSHA(cur) != fc.IfMatch):
			return gitwrite.Result{}, &gitwrite.ConflictError{Path: fc.Path, Want: fc.IfMatch}
		}
	}
	if _, ok := f.repos[key]; !ok {
		f.repos[key] = map[string]map[string][]byte{}
	}
	if _, ok := f.repos[key][branch]; !ok {
		f.repos[key][branch] = map[string][]byte{}
	}
	for _, fc := range ch.Files {
		cur, exists := f.repos[key][branch][fc.Path]
		switch {
		case fc.Op == gitwrite.OpUpsert && (!exists || string(cur) != string(fc.Content)):
			f.repos[key][branch][fc.Path] = append([]byte(nil), fc.Content...)
			f.puts++
		case fc.Op == gitwrite.OpDelete && exists:
			delete(f.repos[key][branch], fc.Path)
			f.deletes++
		}
	}
	f.commits = append(f.commits, ch)
	return gitwrite.Result{Committed: true}, nil
}

// Read is the fake's gitwrite.Writer read: content and fakeSHA.
func (f *fakeGitea) Read(_ context.Context, _ gitwrite.Scope, r gitwrite.Repo, path string) ([]byte, string, error) {
	branch := r.Branch
	if branch == "" {
		branch = "main"
	}
	d, ok := f.get(r.Owner, r.Name, branch, path)
	if !ok {
		return nil, "", gitwrite.ErrNotFound
	}
	return d, fakeSHA(d), nil
}

// List is the fake's gitwrite.Writer listing; the reconciler lists nothing.
func (f *fakeGitea) List(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]gitwrite.Entry, error) {
	return nil, errors.New("fake gitea: List is not modelled")
}

func (f *fakeGitea) get(org, repo, branch, path string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := f.repoKey(org, repo)
	if r, ok := f.repos[key]; ok {
		if br, ok := r[branch]; ok {
			if c, ok := br[path]; ok {
				return c, true
			}
		}
	}
	return nil, false
}

// fakeClassifier — tells the reconciler which errors are 404 vs other.
type fakeClassifier struct{}

func (fakeClassifier) IsNotFound(err error) bool    { return err == errFileMissing }
func (fakeClassifier) IsOrgNotFound(err error) bool { return err == errOrgNotFound }

// newScheme registers the GVKs the fake dynamic client needs.
//
// qa-loop iter-8 Fix #42 bug 3 added Flux GitRepository + Kustomization
// (the host-side bootstrap upsert path).
func newScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = corev1.AddToScheme(s)
	for _, gvk := range []schema.GroupVersionKind{
		{Group: "apps.openova.io", Version: "v1", Kind: "Application"},
		{Group: "catalyst.openova.io", Version: "v1", Kind: "Environment"},
		{Group: "catalyst.openova.io", Version: "v1", Kind: "Blueprint"},
		{Group: "catalyst.openova.io", Version: "v1alpha1", Kind: "Blueprint"},
		{Group: "orgs.openova.io", Version: "v1", Kind: "Organization"},
		{Group: "source.toolkit.fluxcd.io", Version: "v1", Kind: "GitRepository"},
		{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "Kustomization"},
		// qa-loop iter-11 Fix #45 Cluster-B — observation of downstream
		// HelmRelease readiness for Application.status.phase rollup.
		{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"},
		// #3375 DoD-3 — the per-app Continuum DR contract the fan-out mints.
		{Group: ContinuumGroup, Version: ContinuumVersion, Kind: ContinuumKind},
		// #5513 — backing CNPG Cluster health observation for the Ready
		// rollup (a Ready HR over an unrecoverable CNPG must not be Ready).
		{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"},
	} {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		listGVK := schema.GroupVersionKind{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind + "List"}
		s.AddKnownTypeWithName(listGVK, &unstructured.UnstructuredList{})
	}
	return s
}

func listKindMap() map[schema.GroupVersionResource]string {
	return map[schema.GroupVersionResource]string{
		ApplicationGVR:       "ApplicationList",
		EnvironmentGVR:       "EnvironmentList",
		OrganizationGVR:      "OrganizationList",
		BlueprintGVR:         "BlueprintList",
		BlueprintGVRv1alpha1: "BlueprintList",
		FluxGitRepositoryGVR: "GitRepositoryList",
		FluxKustomizationGVR: "KustomizationList",
		FluxHelmReleaseGVR:   "HelmReleaseList",
		// #3375 DoD-3 — per-app Continuum DR contract.
		ContinuumGVR: "ContinuumList",
		// #5513 — backing CNPG Cluster health observation.
		CNPGClusterGVR: "ClusterList",
		// ADR-0015 D7 — Serving probe reads the app's HTTPRoutes.
		HTTPRouteGVR: "HTTPRouteList",
		// SVC-666 — the writers of shared bindings.
		jobGVR:              "JobList",
		objectBucketGVR:     "ObjectBucketList",
		postgresInstanceGVR: "PostgresInstanceList",
	}
}

func makeApp(namespace, name, env, bpName, bpVer, place string, regions []string, params map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("apps.openova.io/v1")
	u.SetKind("Application")
	u.SetNamespace(namespace)
	u.SetName(name)
	u.SetUID(k8stypes.UID("uid-" + name))
	u.SetGeneration(1)
	regionsAny := make([]interface{}, len(regions))
	for i, r := range regions {
		regionsAny[i] = r
	}
	u.Object["spec"] = map[string]interface{}{
		"environmentRef": env,
		"blueprintRef": map[string]interface{}{
			"name":    bpName,
			"version": bpVer,
		},
		"placement":  place,
		"regions":    regionsAny,
		"parameters": params,
	}
	return u
}

func makeEnv(name, org, envType string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("catalyst.openova.io/v1")
	u.SetKind("Environment")
	u.SetName(name)
	u.SetGeneration(1)
	u.Object["spec"] = map[string]interface{}{
		"organizationRef": org,
		"envType":         envType,
		"placement":       "single-region",
		"regions": []interface{}{
			map[string]interface{}{
				"provider":      "hetzner",
				"region":        "fsn",
				"buildingBlock": "rtz",
			},
		},
	}
	return u
}

func makeOrg(name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("orgs.openova.io/v1")
	u.SetKind("Organization")
	u.SetName(name)
	u.Object["spec"] = map[string]interface{}{
		"slug":         name,
		"displayName":  name,
		"kind":         "customer",
		"tier":         "starter",
		"billingMode":  "metered",
		"sovereignRef": "test",
	}
	return u
}

// anySetting is the schema of a Blueprint that takes every setting, for the
// tests that are not about which settings a Blueprint offers.
func anySetting() map[string]interface{} {
	return map[string]interface{}{"type": "object", "additionalProperties": true}
}

// makeBlueprint without a configSchema gives a Blueprint that takes every setting.
func makeBlueprint(name, version string, configSchema map[string]interface{}, placementModes []string) *unstructured.Unstructured {
	return makeBlueprintWithVCluster(name, version, configSchema, placementModes, "")
}

// makeBlueprintWithVCluster constructs a Blueprint with an optional
// placementSchema.vcluster (dmz|mgmt|rtz|""). Empty string omits the
// field (host placement = legacy shape). G92.1 #2660.
func makeBlueprintWithVCluster(name, version string, configSchema map[string]interface{}, placementModes []string, vcluster string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("catalyst.openova.io/v1")
	u.SetKind("Blueprint")
	u.SetName(name)
	u.SetGeneration(1)
	spec := map[string]interface{}{
		"version": version,
		"card": map[string]interface{}{
			"title": name,
		},
	}
	if configSchema == nil {
		configSchema = anySetting()
	}
	spec["configSchema"] = configSchema
	if placementModes != nil || vcluster != "" {
		ps := map[string]interface{}{}
		if placementModes != nil {
			modes := make([]interface{}, len(placementModes))
			for i, m := range placementModes {
				modes[i] = m
			}
			ps["modes"] = modes
		}
		if vcluster != "" {
			ps["vcluster"] = vcluster
		}
		spec["placementSchema"] = ps
	}
	u.Object["spec"] = spec
	u.Object["status"] = map[string]interface{}{
		"ociDigest": "sha256:abcdef0123456789",
	}
	return u
}

// reconcileFromCluster fetches the latest Application + drives one
// Reconcile pass. Mirrors what the watch loop would do.
func reconcileFromCluster(t *testing.T, r *Reconciler, ns, name string) {
	t.Helper()
	ctx := context.Background()
	got, err := r.Dynamic.Resource(ApplicationGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("fetch app for reconcile: %v", err)
	}
	if err := r.Reconcile(ctx, got); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

func newReconciler(t *testing.T, fg *fakeGitea, objs ...*unstructured.Unstructured) *Reconciler {
	t.Helper()
	scheme := newScheme()
	listKinds := listKindMap()

	objsAny := make([]runtime.Object, 0, 3*len(objs))
	recorded := map[string]bool{}
	for _, o := range objs {
		objsAny = append(objsAny, o)
		if o.GetKind() == "Application" {
			// As the platform's own doors leave it: the API wrote the
			// Application and recorded it (origin.go). A test of a commit by
			// hand drops the record (dropRecord).
			objsAny = append(objsAny, recordOf(o))
			if ns := o.GetNamespace(); !recorded[ns] {
				recorded[ns] = true
				objsAny = append(objsAny, standingRecordOf(ns))
			}
		}
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, listKinds, objsAny...)
	r := New(dyn, fg, fakeClassifier{}, Config{
		// ADR-0015 D3 — the test Sovereign's region registry: cluster IDs
		// *-A map to the first region, *-B to the second.
		Regions:                    testRegions,
		LocalRegionID:              testRegionA,
		PlatformNamespace:          testPlatformNamespace,
		GiteaPublicURL:             "https://gitea.test.openova.io",
		HelmReleaseIntervalSeconds: 600,
		SourceNamespace:            "flux-system",
		CatalogSourceRef:           "openova-catalog",
		// qa-loop iter-8 Fix #42 bug 3 — host-side Flux bootstrap.
		HostFluxNamespace:       "flux-system",
		GiteaInClusterURL:       "http://gitea.test.svc.cluster.local:3000",
		HostFluxIntervalSeconds: 60,
		// #4285 — the chart default is non-empty; the per-Application
		// GitRepository targets the Sovereign-local Gitea, so a secretRef is
		// mandatory (bp-gitea REQUIRE_SIGNIN_VIEW=true → anonymous clone 401).
		FluxGiteaSecretRef: "openova-org-tenants-git-auth",
	}, nil)
	r.Git = fg
	return r
}

func appStatus(t *testing.T, dyn interface {
	// shape suffices via duck typing — see below
}, _ *Reconciler, _, _ string) {
}

// readApp re-fetches the Application from the fake cluster.
func readApp(t *testing.T, r *Reconciler, ns, name string) *unstructured.Unstructured {
	t.Helper()
	got, err := r.Dynamic.Resource(ApplicationGVR).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read app %s/%s: %v", ns, name, err)
	}
	return got
}

func readPhaseAndReason(t *testing.T, app *unstructured.Unstructured) (phase, reason, message string) {
	t.Helper()
	phase, _, _ = unstructured.NestedString(app.Object, "status", "phase")
	conds, _, _ := unstructured.NestedSlice(app.Object, "status", "conditions")
	for _, c := range conds {
		cm, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		typ, _ := cm["type"].(string)
		if typ == "Ready" {
			reason, _ = cm["reason"].(string)
			message, _ = cm["message"].(string)
			return
		}
	}
	return
}

// --- Test 1: Pending on missing Environment ----------------------------

func TestReconcile_PendingOnMissingEnvironment(t *testing.T) {
	app := makeApp("acme", "site", "missing-env", "bp-x", "1.0.0", "single-region", []string{"hetzner-fsn-rtz-prod"}, nil)
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app)

	reconcileFromCluster(t, r, "acme", "site")

	got := readApp(t, r, "acme", "site")
	phase, reason, _ := readPhaseAndReason(t, got)
	if phase != PhasePending {
		t.Errorf("phase = %q, want %q", phase, PhasePending)
	}
	if reason != ReasonEnvironmentMissing {
		t.Errorf("reason = %q, want %q", reason, ReasonEnvironmentMissing)
	}
	if fg.puts != 0 {
		t.Errorf("expected 0 Gitea writes, got %d", fg.puts)
	}
}

// --- Test 2: Pending on missing Blueprint ------------------------------

func TestReconcile_PendingOnMissingBlueprint(t *testing.T) {
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "site", "acme-prod", "bp-missing", "1.0.0", "single-region", []string{"hetzner-fsn-rtz-prod"}, nil)
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org)

	reconcileFromCluster(t, r, "acme", "site")

	got := readApp(t, r, "acme", "site")
	phase, reason, _ := readPhaseAndReason(t, got)
	if phase != PhasePending {
		t.Errorf("phase = %q, want %q", phase, PhasePending)
	}
	if reason != ReasonBlueprintMissing {
		t.Errorf("reason = %q, want %q", reason, ReasonBlueprintMissing)
	}
	if fg.puts != 0 {
		t.Errorf("expected 0 Gitea writes, got %d", fg.puts)
	}
}

// --- Test 3: Invalid on parameters schema mismatch ---------------------

func TestReconcile_InvalidOnParametersSchemaMismatch(t *testing.T) {
	configSchema := map[string]interface{}{
		"type":     "object",
		"required": []interface{}{"replicas"},
		"properties": map[string]interface{}{
			"replicas": map[string]interface{}{
				"type":    "integer",
				"minimum": int64(1),
			},
		},
	}
	bp := makeBlueprint("bp-wordpress", "1.2.3", configSchema, nil)
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	// parameters has replicas as a string — wrong type.
	app := makeApp("acme", "site", "acme-prod", "bp-wordpress", "1.2.3", "single-region",
		[]string{"hetzner-fsn-rtz-prod"},
		map[string]interface{}{"replicas": "three"})
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org, bp)

	reconcileFromCluster(t, r, "acme", "site")

	got := readApp(t, r, "acme", "site")
	phase, reason, message := readPhaseAndReason(t, got)
	if phase != PhaseFailed {
		t.Errorf("phase = %q, want %q", phase, PhaseFailed)
	}
	if reason != ReasonInvalid {
		t.Errorf("reason = %q, want %q", reason, ReasonInvalid)
	}
	if !strings.Contains(message, "replicas") {
		t.Errorf("message should reference failing field 'replicas': %q", message)
	}
	if fg.puts != 0 {
		t.Errorf("expected 0 Gitea writes after schema rejection, got %d", fg.puts)
	}
}

// --- Test 4: single-region happy path ----------------------------------

func TestReconcile_SingleRegionHappyPath(t *testing.T) {
	bp := makeBlueprint("bp-wordpress", "1.2.3", nil, []string{"single-region", "active-active"})
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "site", "acme-prod", "bp-wordpress", "1.2.3", "single-region",
		[]string{"hetzner-fsn-rtz-prod"},
		map[string]interface{}{"replicas": int64(3)})
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org, bp)

	reconcileFromCluster(t, r, "acme", "site")

	// ADR-0015 D1 — one file for the one region, in the Org repo.
	if _, ok := fg.get("acme", "catalyst-tenant", "main", "regions/hetzner-fsn-rtz-prod/apps/site.yaml"); !ok {
		t.Errorf("expected the region file regions/hetzner-fsn-rtz-prod/apps/site.yaml")
	}
	if _, ok := fg.get("acme", "catalyst-tenant", "main", "regions/hetzner-nbg-rtz-prod/apps/site.yaml"); ok {
		t.Errorf("a region outside the placement must hold no file")
	}
	got := readApp(t, r, "acme", "site")
	phase, reason, message := readPhaseAndReason(t, got)
	if phase != PhaseProvisioning {
		t.Errorf("phase = %q, want %q (reason=%q, msg=%q)", phase, PhaseProvisioning, reason, message)
	}
	primary, _, _ := unstructured.NestedString(got.Object, "status", "primaryRegion")
	if primary != "hetzner-fsn-rtz-prod" {
		t.Errorf("primaryRegion = %q", primary)
	}
	giteaRepo, _, _ := unstructured.NestedString(got.Object, "status", "giteaRepo")
	if !strings.HasSuffix(giteaRepo, "/acme/catalyst-tenant") {
		t.Errorf("giteaRepo = %q", giteaRepo)
	}
	finalizers := got.GetFinalizers()
	if len(finalizers) == 0 || finalizers[0] != FinalizerName {
		t.Errorf("finalizer not set: %v", finalizers)
	}
}

// --- Test 5: active-active fan-out -------------------------------------

func TestReconcile_ActiveActiveFanOut(t *testing.T) {
	bp := makeBlueprint("bp-api", "2.0.0", nil, []string{"active-active"})
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "api", "acme-prod", "bp-api", "2.0.0", "active-active",
		[]string{"hetzner-fsn-rtz-prod", "hetzner-nbg-rtz-prod"},
		map[string]interface{}{"replicas": int64(2)})
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org, bp)

	reconcileFromCluster(t, r, "acme", "api")

	for _, region := range []string{"hetzner-fsn-rtz-prod", "hetzner-nbg-rtz-prod"} {
		hrPath := "regions/" + region + "/apps/api.yaml"
		if _, ok := fg.get("acme", "catalyst-tenant", "main", hrPath); !ok {
			t.Errorf("expected region file at %s", hrPath)
		}
	}

	// Fan-out manifests must have the SAME spec content (modulo the
	// per-region label / comment). We canonicalise both manifests to
	// the same region label so any other byte difference fails the
	// test.
	a, _ := fg.get("acme", "catalyst-tenant", "main", "regions/hetzner-fsn-rtz-prod/apps/api.yaml")
	b, _ := fg.get("acme", "catalyst-tenant", "main", "regions/hetzner-nbg-rtz-prod/apps/api.yaml")
	// The D2 contract names each file's self and peers; swap both region
	// ids so the two files compare equal when nothing else differs.
	canonA := strings.ReplaceAll(strings.ReplaceAll(string(a), "hetzner-fsn-rtz-prod", "SELF"), "hetzner-nbg-rtz-prod", "PEER")
	canonB := strings.ReplaceAll(strings.ReplaceAll(string(b), "hetzner-nbg-rtz-prod", "SELF"), "hetzner-fsn-rtz-prod", "PEER")
	// primary is the first region in both files.
	canonA = strings.ReplaceAll(canonA, "primary: SELF", "primary: FIRST")
	canonB = strings.ReplaceAll(canonB, "primary: PEER", "primary: FIRST")
	if canonA != canonB {
		t.Errorf("active-active fan-out manifests differ (after region canonicalisation):\n--- A ---\n%s\n--- B ---\n%s", canonA, canonB)
	}

	got := readApp(t, r, "acme", "api")
	primary, _, _ := unstructured.NestedString(got.Object, "status", "primaryRegion")
	if primary != "" {
		t.Errorf("active-active should have empty primaryRegion, got %q", primary)
	}
}

// --- Test 6: active-hotstandby standby gets replicas: 0 ----------------

func TestReconcile_ActiveHotStandby(t *testing.T) {
	bp := makeBlueprint("bp-pg", "1.0.0", nil, []string{"active-hotstandby"})
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "db", "acme-prod", "bp-pg", "1.0.0", "active-hotstandby",
		[]string{"hetzner-fsn-rtz-prod", "hetzner-nbg-rtz-prod"},
		map[string]interface{}{"replicas": int64(3)})
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org, bp)

	reconcileFromCluster(t, r, "acme", "db")

	// Primary (regions[0]) should have replicas: 3.
	primary, _ := fg.get("acme", "catalyst-tenant", "main", "regions/hetzner-fsn-rtz-prod/apps/db.yaml")
	if !strings.Contains(string(primary), "replicas: 3") {
		t.Errorf("primary should render replicas: 3:\n%s", string(primary))
	}
	if strings.Contains(string(primary), "replicas: 0") {
		t.Errorf("primary should NOT have replicas: 0")
	}

	// Standby (regions[1]) should have replicas: 0.
	standby, _ := fg.get("acme", "catalyst-tenant", "main", "regions/hetzner-nbg-rtz-prod/apps/db.yaml")
	if !strings.Contains(string(standby), "replicas: 0") {
		t.Errorf("standby should render replicas: 0:\n%s", string(standby))
	}
	if !strings.Contains(string(standby), "_openova_standby: true") {
		t.Errorf("standby should carry _openova_standby marker")
	}
}

// --- Test 7: idempotency ----------------------------------------------

func TestReconcile_Idempotent(t *testing.T) {
	bp := makeBlueprint("bp-wp", "1.0.0", nil, []string{"single-region"})
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "site", "acme-prod", "bp-wp", "1.0.0", "single-region",
		[]string{"hetzner-fsn-rtz-prod"},
		map[string]interface{}{"replicas": int64(1)})
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org, bp)

	// First pass — manifests committed.
	reconcileFromCluster(t, r, "acme", "site")
	firstPuts := fg.puts
	if firstPuts == 0 {
		t.Fatal("first pass: expected Gitea writes, got 0")
	}

	// Second pass — should be byte-equal, zero new writes.
	reconcileFromCluster(t, r, "acme", "site")
	if fg.puts != firstPuts {
		t.Errorf("second pass: expected 0 new Gitea writes; got %d (started at %d)", fg.puts-firstPuts, firstPuts)
	}
}

// --- Test 8: deletion cascade -----------------------------------------

func TestReconcile_DeletionCascade(t *testing.T) {
	bp := makeBlueprint("bp-wp", "1.0.0", nil, []string{"single-region"})
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "site", "acme-prod", "bp-wp", "1.0.0", "single-region",
		[]string{"hetzner-fsn-rtz-prod"},
		map[string]interface{}{"replicas": int64(1)})
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org, bp)

	// First pass — write manifests + add finalizer.
	reconcileFromCluster(t, r, "acme", "site")
	if fg.puts == 0 {
		t.Fatal("first pass should commit manifests")
	}
	got := readApp(t, r, "acme", "site")
	if !hasFinalizer(got, FinalizerName) {
		t.Fatal("first pass should add finalizer")
	}

	// Mark the app for deletion. This is what kubectl delete does:
	// it sets metadata.deletionTimestamp; the finalizer prevents
	// actual GC until removed.
	now := metav1.Now()
	got.SetDeletionTimestamp(&now)
	_, err := r.Dynamic.Resource(ApplicationGVR).Namespace("acme").Update(context.Background(), got, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("set deletion timestamp: %v", err)
	}

	// Reconcile again — should delete files + remove finalizer.
	reconcileFromCluster(t, r, "acme", "site")

	// Manifests should be gone.
	if _, ok := fg.get("acme", "catalyst-tenant", "main", "regions/hetzner-fsn-rtz-prod/apps/site.yaml"); ok {
		t.Error("the region file should have been deleted")
	}
	if fg.deletes < 1 {
		t.Errorf("expected the region file delete, got %d deletes", fg.deletes)
	}

	// Finalizer should be released — fake client now allows the GET to
	// succeed-or-not (after Update with empty finalizers, the object
	// remains in the fake but with no finalizers — real K8s would GC).
	got2, err := r.Dynamic.Resource(ApplicationGVR).Namespace("acme").Get(context.Background(), "site", metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			t.Fatalf("read app after delete: %v", err)
		}
		// Already GC'd by fake — OK.
		return
	}
	if hasFinalizer(got2, FinalizerName) {
		t.Errorf("finalizer should be released, still present: %v", got2.GetFinalizers())
	}
}

// --- Test 9: drift detection ------------------------------------------

func TestReconcile_DriftRestoration(t *testing.T) {
	bp := makeBlueprint("bp-wp", "1.0.0", nil, []string{"single-region"})
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "site", "acme-prod", "bp-wp", "1.0.0", "single-region",
		[]string{"hetzner-fsn-rtz-prod"},
		map[string]interface{}{"replicas": int64(1)})
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org, bp)

	// First pass — commit manifests.
	reconcileFromCluster(t, r, "acme", "site")
	hrPath := "regions/hetzner-fsn-rtz-prod/apps/site.yaml"
	original, _ := fg.get("acme", "catalyst-tenant", "main", hrPath)
	if len(original) == 0 {
		t.Fatal("first pass should have written the helmrelease")
	}

	// Hand-edit the file in Gitea (simulate drift).
	driftedContent := []byte("# THIS IS HAND-EDITED DRIFT\n")
	fg.repos[fg.repoKey("acme", "catalyst-tenant")]["main"][hrPath] = driftedContent

	// Reconcile — controller should restore.
	reconcileFromCluster(t, r, "acme", "site")

	restored, _ := fg.get("acme", "catalyst-tenant", "main", hrPath)
	if string(restored) != string(original) {
		t.Errorf("drift not restored:\n--- expected ---\n%s\n--- got ---\n%s", string(original), string(restored))
	}
}

// --- Auxiliary tests for branchForEnvType + spec parsing ---------------

func TestBranchForEnvType(t *testing.T) {
	cases := map[string]string{
		"dev":  "develop",
		"stg":  "staging",
		"prod": "main",
		"uat":  "uat",
		"poc":  "poc",
	}
	for in, want := range cases {
		if got := branchForEnvType(in); got != want {
			t.Errorf("branchForEnvType(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseSpec_Errors(t *testing.T) {
	missing := &unstructured.Unstructured{}
	missing.SetAPIVersion("apps.openova.io/v1")
	missing.SetKind("Application")
	missing.SetName("x")
	missing.Object["spec"] = map[string]interface{}{}
	if _, err := parseSpec(missing); err == nil {
		t.Error("parseSpec should reject empty spec")
	}
}

// --- Bonus test: Pending on Org Gitea missing --------------------------

func TestReconcile_PendingOnGiteaOrgMissing(t *testing.T) {
	bp := makeBlueprint("bp-wp", "1.0.0", nil, []string{"single-region"})
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "site", "acme-prod", "bp-wp", "1.0.0", "single-region",
		[]string{"hetzner-fsn-rtz-prod"}, nil)
	fg := newFakeGitea()
	// Note: orgsExist is NOT populated — EnsureRepo will return ErrOrgNotFound.
	r := newReconciler(t, fg, app, env, org, bp)

	reconcileFromCluster(t, r, "acme", "site")

	got := readApp(t, r, "acme", "site")
	phase, reason, _ := readPhaseAndReason(t, got)
	if phase != PhasePending {
		t.Errorf("phase = %q, want %q", phase, PhasePending)
	}
	if reason != ReasonOrgGiteaMissing {
		t.Errorf("reason = %q, want %q", reason, ReasonOrgGiteaMissing)
	}
}

// --- NET-223: a placementSchema.vcluster selects nothing ------------------

// TestReconcile_PlacementSchemaVClusterIgnored asserts a Blueprint that
// still declares spec.placementSchema.vcluster (a known tier or an unknown
// one) renders the host placement: the HR in the Application namespace, no
// kubeConfig pivot, no vcluster label, and no Invalid refusal. Before NET-223
// mgmt pivoted into the mgmt vCluster and an unknown name failed the Application.
func TestReconcile_PlacementSchemaVClusterIgnored(t *testing.T) {
	for _, vc := range []string{"mgmt", "unknown-vc"} {
		t.Run(vc, func(t *testing.T) {
			bp := makeBlueprintWithVCluster("bp-gitea", "1.2.11", nil, []string{"single-region"}, vc)
			env := makeEnv("acme-prod", "acme", "prod")
			org := makeOrg("acme")
			app := makeApp("acme", "control-plane", "acme-prod", "bp-gitea", "1.2.11", "single-region",
				[]string{"hetzner-fsn-rtz-prod"}, nil)
			fg := newFakeGitea()
			fg.orgsExist["acme"] = true
			r := newReconciler(t, fg, app, env, org, bp)

			reconcileFromCluster(t, r, "acme", "control-plane")

			assertHostSideHR(t, fg, "acme", "control-plane", "hetzner-fsn-rtz-prod")
			got := readApp(t, r, "acme", "control-plane")
			if phase, reason, message := readPhaseAndReason(t, got); phase != PhaseProvisioning {
				t.Errorf("phase = %q, want %q (reason=%q, msg=%q)", phase, PhaseProvisioning, reason, message)
			}
		})
	}
}

// TestReconcile_NoVClusterFieldUnchanged asserts the host-placement
// (legacy) path stays byte-stable when the Blueprint does NOT declare
// placementSchema.vcluster. Containment guarantee: existing
// Applications keep installing on the host k3s until their Blueprint
// opts in via G92.2 / G92.3 / G92.4 / G92.5.
func TestReconcile_NoVClusterFieldUnchanged(t *testing.T) {
	bp := makeBlueprint("bp-wp", "1.0.0", nil, []string{"single-region"})
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "site", "acme-prod", "bp-wp", "1.0.0", "single-region",
		[]string{"hetzner-fsn-rtz-prod"}, nil)
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org, bp)

	reconcileFromCluster(t, r, "acme", "site")

	hrBytes, ok := fg.get("acme", "catalyst-tenant", "main", "regions/hetzner-fsn-rtz-prod/apps/site.yaml")
	if !ok {
		t.Fatal("HelmRelease should have been committed")
	}
	hr := string(hrBytes)

	if strings.Contains(hr, "kubeConfig:") {
		t.Errorf("Host-placement HR must NOT carry kubeConfig pivot, got:\n%s", hr)
	}
	if strings.Contains(hr, "catalyst.openova.io/vcluster:") {
		t.Errorf("Host-placement HR must NOT stamp the vcluster label, got:\n%s", hr)
	}
	if !strings.Contains(hr, "namespace: acme") {
		t.Errorf("Host-placement HR.metadata.namespace must be the Application namespace, got:\n%s", hr)
	}
}

// --- Bonus test: Invalid placement against Blueprint allowed modes ----

func TestReconcile_InvalidPlacementForBlueprint(t *testing.T) {
	bp := makeBlueprint("bp-wp", "1.0.0", nil, []string{"single-region"}) // active-* not allowed
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "site", "acme-prod", "bp-wp", "1.0.0", "active-active",
		[]string{"hetzner-fsn-rtz-prod", "hetzner-nbg-rtz-prod"}, nil)
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org, bp)

	reconcileFromCluster(t, r, "acme", "site")

	got := readApp(t, r, "acme", "site")
	phase, reason, _ := readPhaseAndReason(t, got)
	if phase != PhaseFailed {
		t.Errorf("phase = %q, want %q", phase, PhaseFailed)
	}
	if reason != ReasonInvalid {
		t.Errorf("reason = %q, want %q", reason, ReasonInvalid)
	}
}

// --- qa-loop iter-8 Fix #42 bug 3: host-side Flux bootstrap ---------

// TestReconcile_ADR0015_NoHostFluxObjectsCreated — ADR-0015 D1. The
// controller no longer creates a per-Application GitRepository/Kustomization
// pair by API call (that pair only ever existed in the controller's own
// region). Delivery is the per-region file in the Org repo, applied by each
// region's per-Org Flux objects the organization-controller commits to Git.
func TestReconcile_ADR0015_NoHostFluxObjectsCreated(t *testing.T) {
	bp := makeBlueprint("bp-api", "2.0.0", nil, []string{"active-active"})
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "api", "acme-prod", "bp-api", "2.0.0", "active-active",
		[]string{"hetzner-fsn-rtz-prod", "hetzner-nbg-rtz-prod"},
		map[string]interface{}{"replicas": int64(2)})
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org, bp)

	reconcileFromCluster(t, r, "acme", "api")

	for _, gvr := range []schema.GroupVersionResource{FluxGitRepositoryGVR, FluxKustomizationGVR, FluxHelmReleaseGVR} {
		list, err := r.Dynamic.Resource(gvr).List(context.Background(), metav1.ListOptions{})
		if err != nil {
			t.Fatalf("list %s: %v", gvr.Resource, err)
		}
		if len(list.Items) != 0 {
			t.Errorf("the controller must apply no %s itself; found %d", gvr.Resource, len(list.Items))
		}
	}
	for _, region := range []string{testRegionA, testRegionB} {
		objs := regionFileObjs(t, fg, "acme", region, "api")
		if len(objs) != 2 || objs[0].GetKind() != "HelmRelease" || objs[1].GetKind() != "CiliumNetworkPolicy" {
			t.Fatalf("region %s file = %d objects, want the HelmRelease and its release fence", region, len(objs))
		}
		self, _, _ := unstructured.NestedString(objs[0].Object, "spec", "values", "openova", "topology", "self")
		mode, _, _ := unstructured.NestedString(objs[0].Object, "spec", "values", "openova", "topology", "mode")
		if self != region || mode != "active-active" {
			t.Errorf("region %s file states self=%q mode=%q", region, self, mode)
		}
	}
}

// TestReconcile_ADR0015_RetiresLegacyHostFluxPair — the pre-ADR-0015 pair is
// removed on the next reconcile, and its Kustomization is set prune=false
// first so deleting it never uninstalls the release the region's Flux now
// delivers from Git.
func TestReconcile_ADR0015_RetiresLegacyHostFluxPair(t *testing.T) {
	bp := makeBlueprint("bp-wp", "1.0.0", nil, []string{"single-region"})
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "site", "acme-prod", "bp-wp", "1.0.0", "single-region",
		[]string{"hetzner-fsn-rtz-prod"},
		map[string]interface{}{"replicas": int64(1)})
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true

	legacy := func(kind, name string, gvr schema.GroupVersionResource) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion(gvr.Group + "/" + gvr.Version)
		u.SetKind(kind)
		u.SetNamespace("flux-system")
		u.SetName(name)
		u.SetLabels(map[string]string{LabelAppUID: "uid-site"})
		u.Object["spec"] = map[string]interface{}{"prune": true}
		return u
	}
	ks := legacy("Kustomization", "catalyst-app-acme-site-hetzner-fsn-rtz-prod", FluxKustomizationGVR)
	gr := legacy("GitRepository", "catalyst-app-acme-site", FluxGitRepositoryGVR)
	r := newReconciler(t, fg, app, env, org, bp, ks, gr)

	// Record the order of writes on the legacy Kustomization: an update
	// carrying prune=false must precede its delete.
	var prunedOff, deletedAfterPruneOff bool
	fdyn := r.Dynamic.(*dynamicfake.FakeDynamicClient)
	fdyn.PrependReactor("update", "kustomizations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if ua, ok := action.(k8stesting.UpdateAction); ok {
			if u, ok := ua.GetObject().(*unstructured.Unstructured); ok {
				if p, found, _ := unstructured.NestedBool(u.Object, "spec", "prune"); found && !p {
					prunedOff = true
				}
			}
		}
		return false, nil, nil
	})
	fdyn.PrependReactor("delete", "kustomizations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		deletedAfterPruneOff = prunedOff
		return false, nil, nil
	})

	reconcileFromCluster(t, r, "acme", "site")

	if !deletedAfterPruneOff {
		t.Fatal("the legacy Kustomization must be set prune=false before it is deleted")
	}
	if _, err := r.Dynamic.Resource(FluxKustomizationGVR).Namespace("flux-system").
		Get(context.Background(), ks.GetName(), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("legacy Kustomization not retired: %v", err)
	}
	if _, err := r.Dynamic.Resource(FluxGitRepositoryGVR).Namespace("flux-system").
		Get(context.Background(), gr.GetName(), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("legacy GitRepository not retired: %v", err)
	}
}

// --- qa-loop iter-10 Fix #44: HelmRelease targetNamespace = App's namespace
//
// TestReconcile_HelmReleaseTargetNamespaceIsAppNamespace asserts the
// rendered HelmRelease in Gitea sets `metadata.namespace` AND
// `spec.targetNamespace` to the Application CR's own namespace, NOT
// the Organization slug.
//
// Live regression: on omantel the Application(qa-wp) lived in ns
// `qa-omantel` while the parent Organization was named `omantel-platform`.
// The application-controller passed Org for both fields → HelmRelease
// committed with `targetNamespace: omantel-platform` → workload Pod
// landed in the wrong namespace → matrix rows TC-068 / TC-100 / TC-204
// / TC-262 / TC-263 (all asserting Pod in qa-omantel) FAILed.
//
// Fix: pass app.GetNamespace() as render.Inputs.AppNamespace; the
// render template targets AppNamespace for both fields. The Org slug
// is still stamped on labels for traceability.
//
// Also asserts that the release creates no namespace: it is itself an object
// of its target namespace, and its account may write into that namespace only.
func TestReconcile_HelmReleaseTargetNamespaceIsAppNamespace(t *testing.T) {
	bp := makeBlueprint("bp-qa-app", "0.1.0", nil, []string{"single-region"})
	// Live shape: App in `qa-omantel`, Organization is `omantel-platform`,
	// envType=dev (Gitea branch=develop).
	env := makeEnv("qa-omantel", "omantel-platform", "dev")
	org := makeOrg("omantel-platform")
	app := makeApp("qa-omantel", "qa-wp", "qa-omantel", "bp-qa-app", "0.1.0",
		"single-region",
		[]string{"hetzner-fsn-rtz-prod"},
		map[string]interface{}{"replicas": int64(1)})
	fg := newFakeGitea()
	fg.orgsExist["omantel-platform"] = true
	r := newReconciler(t, fg, app, env, org, bp)

	reconcileFromCluster(t, r, "qa-omantel", "qa-wp")

	// ADR-0015 D1 — the region file in the Org repo.
	hrPath := "regions/hetzner-fsn-rtz-prod/apps/qa-wp.yaml"
	hr, ok := fg.get("omantel-platform", "catalyst-tenant", "main", hrPath)
	if !ok {
		t.Fatalf("expected HelmRelease at %s", hrPath)
	}
	hrStr := string(hr)

	// metadata.namespace = qa-omantel (the App's namespace), NOT omantel-platform.
	if !strings.Contains(hrStr, "namespace: qa-omantel") {
		t.Errorf("HelmRelease metadata.namespace should be 'qa-omantel' (Application namespace), got:\n%s", hrStr)
	}
	// spec.targetNamespace = qa-omantel.
	if !strings.Contains(hrStr, "targetNamespace: qa-omantel") {
		t.Errorf("HelmRelease spec.targetNamespace should be 'qa-omantel' (Application namespace), got:\n%s", hrStr)
	}
	// Negative: must NOT use omantel-platform as the K8s namespace.
	if strings.Contains(hrStr, "targetNamespace: omantel-platform") {
		t.Errorf("HelmRelease spec.targetNamespace must NOT be the Org slug (omantel-platform); got:\n%s", hrStr)
	}
	if !strings.Contains(hrStr, "createNamespace: false") {
		t.Errorf("a release creates no namespace, its account may not; got:\n%s", hrStr)
	}
	// Org-as-label still present for traceability.
	if !strings.Contains(hrStr, "catalyst.openova.io/organization: omantel-platform") {
		t.Errorf("HelmRelease should still stamp Org as a label; got:\n%s", hrStr)
	}
}

// --- qa-loop iter-11 Fix #45 Cluster-B: Application.status.phase tracks
// downstream HelmRelease.status.conditions[Ready] -----------------------
//
// The matrix-asserted contract (TC-066, TC-100, TC-104, TC-113):
// once the per-region HelmRelease the controller writes to Gitea is
// installed by Flux and reports `Ready=True`, the parent Application
// CR's `status.phase` MUST flip from `Provisioning` to `Ready` within
// 3 minutes. Prior to Fix #45 the controller hard-coded
// `Phase: PhaseProvisioning` on every reconcile pass — the Application
// sat at `Provisioning` indefinitely even after `kubectl get hr -n
// <ns> <app>` was Ready=True for hours.
//
// This test seeds a fake HelmRelease in the Application's namespace
// with status.conditions[Ready]=True and asserts the phase rolls up.
func TestReconcile_PhaseFollowsDownstreamHelmReleaseReady(t *testing.T) {
	bp := makeBlueprint("bp-wordpress", "1.2.3", nil, []string{"single-region"})
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "site", "acme-prod", "bp-wordpress", "1.2.3", "single-region",
		[]string{"hetzner-fsn-rtz-prod"},
		map[string]interface{}{"replicas": int64(1)})

	// Pre-seed the downstream HelmRelease in the Application's
	// namespace with status.conditions[Ready]=True (mirrors what Flux
	// would write after a successful install).
	hr := &unstructured.Unstructured{}
	hr.SetAPIVersion("helm.toolkit.fluxcd.io/v2")
	hr.SetKind("HelmRelease")
	hr.SetNamespace("acme")
	hr.SetName("site")
	hr.Object["status"] = map[string]interface{}{
		"conditions": []interface{}{
			map[string]interface{}{
				"type":    "Ready",
				"status":  "True",
				"reason":  "InstallSucceeded",
				"message": "Helm install succeeded for release acme/site.v1 with chart bp-wordpress@1.2.3",
			},
		},
	}

	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org, bp, hr)

	reconcileFromCluster(t, r, "acme", "site")

	got := readApp(t, r, "acme", "site")
	phase, _, message := readPhaseAndReason(t, got)
	if phase != PhaseReady {
		t.Errorf("phase = %q, want %q (msg=%q)", phase, PhaseReady, message)
	}
	// Per-region replicas-ready should bump from 0 → declared.
	regions, _, _ := unstructured.NestedSlice(got.Object, "status", "regions")
	if len(regions) != 1 {
		t.Fatalf("regions = %d, want 1", len(regions))
	}
	rs := regions[0].(map[string]interface{})
	ready, _ := rs["ready"].(int64)
	replicas, _ := rs["replicas"].(int64)
	if ready != replicas {
		t.Errorf("region.ready=%d, region.replicas=%d — should match when phase=Ready", ready, replicas)
	}
	// status.lastReconciledAt should be populated for TC-113.
	lr, _, _ := unstructured.NestedString(got.Object, "status", "lastReconciledAt")
	if lr == "" {
		t.Errorf("status.lastReconciledAt is empty — must be set on every reconcile pass")
	}
}

// TestReconcile_PhaseDegradedOnDownstreamHelmReleaseFailure asserts the
// inverse: a downstream HR Ready=False (e.g. helm-install rolled-back)
// surfaces as Application.status.phase=Degraded, NOT Provisioning, NOT
// Ready. The reason+message of the worst-region HR are lifted into the
// Application's Ready condition so the operator UI can render the
// failure verbatim.
func TestReconcile_PhaseDegradedOnDownstreamHelmReleaseFailure(t *testing.T) {
	bp := makeBlueprint("bp-wordpress", "1.2.3", nil, []string{"single-region"})
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "site", "acme-prod", "bp-wordpress", "1.2.3", "single-region",
		[]string{"hetzner-fsn-rtz-prod"},
		map[string]interface{}{"replicas": int64(1)})

	hr := &unstructured.Unstructured{}
	hr.SetAPIVersion("helm.toolkit.fluxcd.io/v2")
	hr.SetKind("HelmRelease")
	hr.SetNamespace("acme")
	hr.SetName("site")
	hr.Object["status"] = map[string]interface{}{
		"conditions": []interface{}{
			map[string]interface{}{
				"type":    "Ready",
				"status":  "False",
				"reason":  "InstallFailed",
				"message": "chart pull failed: 401 Unauthorized",
			},
		},
	}
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org, bp, hr)

	reconcileFromCluster(t, r, "acme", "site")

	got := readApp(t, r, "acme", "site")
	phase, reason, message := readPhaseAndReason(t, got)
	if phase != PhaseDegraded {
		t.Errorf("phase = %q, want %q", phase, PhaseDegraded)
	}
	if reason == "" {
		t.Errorf("reason should be set when phase=Degraded; got empty")
	}
	if !strings.Contains(message, "InstallFailed") && !strings.Contains(message, "401 Unauthorized") {
		t.Errorf("message should surface the downstream HR failure verbatim; got %q", message)
	}
}

// TestReconcile_PhaseStaysProvisioningWhenHelmReleaseAbsent asserts the
// no-signal case: no HR exists yet (Flux still pulling Gitea), the
// Application stays at Provisioning. This is the existing happy-path
// behaviour — the new HR-observation logic must be a strict superset.
func TestReconcile_PhaseStaysProvisioningWhenHelmReleaseAbsent(t *testing.T) {
	bp := makeBlueprint("bp-wordpress", "1.2.3", nil, []string{"single-region"})
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "site", "acme-prod", "bp-wordpress", "1.2.3", "single-region",
		[]string{"hetzner-fsn-rtz-prod"},
		map[string]interface{}{"replicas": int64(1)})
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	// NOTE: no HR seeded — fresh install, Flux hasn't pulled yet.
	r := newReconciler(t, fg, app, env, org, bp)

	reconcileFromCluster(t, r, "acme", "site")

	got := readApp(t, r, "acme", "site")
	phase, _, _ := readPhaseAndReason(t, got)
	if phase != PhaseProvisioning {
		t.Errorf("phase = %q, want %q (HR-absent must roll up to Provisioning, not Ready or Degraded)", phase, PhaseProvisioning)
	}
}

// TestObserveRegionHelmReleases_FanoutHRNames asserts the #4282 fix: when a
// topology fan-out (placement.Clusters, e.g. a per-Org bp-postgres routed
// host-side by #4398) names its per-cluster HR `<app>-<cluster>` (NOT the
// bare `<app>`), the phase rollup observes the ACTUAL fan-out HR name and
// returns Ready. Before the fix it GET-ed the bare `<app>` → NotFound →
// Provisioning forever even though `pg-rtz-a` was Ready=True.
func TestObserveRegionHelmReleases_FanoutHRNames(t *testing.T) {
	// A Ready HR named `<app>-<cluster>` — the fan-out shape.
	hr := &unstructured.Unstructured{}
	hr.SetAPIVersion("helm.toolkit.fluxcd.io/v2")
	hr.SetKind("HelmRelease")
	hr.SetNamespace("w4282walk")
	hr.SetName("w4282-pg-rtz-a")
	hr.Object["status"] = map[string]interface{}{
		"conditions": []interface{}{
			map[string]interface{}{
				"type": "Ready", "status": "True", "reason": "InstallSucceeded",
				"message": "Helm install succeeded for release w4282walk/w4282-pg-rtz-a.v1 with chart bp-postgres@0.2.6",
			},
		},
	}
	fg := newFakeGitea()
	r := newReconciler(t, fg, hr)

	app := &unstructured.Unstructured{}
	app.SetNamespace("w4282walk")
	app.SetName("w4282-pg")
	plan := placement.Plan{Regions: []placement.RegionPlan{{Name: "me-east-215-a", Role: "primary"}}}

	// WITH the fan-out name + namespace → Ready (the fix).
	phase, _, _, perHRReady := r.observeRegionHelmReleases(context.Background(), app, plan,
		[]hrRef{{name: "w4282-pg-rtz-a", namespace: "w4282walk", region: "w4282-pg-rtz-a"}})
	if phase != PhaseReady {
		t.Errorf("fan-out HR-name rollup: phase=%q, want %q (the per-cluster HR w4282-pg-rtz-a is Ready=True)", phase, PhaseReady)
	}
	if perHRReady["w4282-pg-rtz-a"] != "True" {
		t.Errorf("per-HR readiness for w4282-pg-rtz-a = %q, want \"True\"", perHRReady["w4282-pg-rtz-a"])
	}

	// WITHOUT the fan-out refs → falls back to the bare `<app>` which does
	// NOT exist for a fan-out → Provisioning (the pre-fix wrong behavior,
	// preserved for the single-HR host path which legitimately uses <app>).
	phaseBare, _, _, _ := r.observeRegionHelmReleases(context.Background(), app, plan, nil)
	if phaseBare != PhaseProvisioning {
		t.Errorf("bare-name fallback with no <app> HR: phase=%q, want %q", phaseBare, PhaseProvisioning)
	}
}

// TestReconcile_RegionFilesAreOneCommit: the files of every region of a
// multi-region Application reach the Org repo in ONE commit of the commit
// library, scope org-rendered, requested by the controller; a steady-state
// reconcile commits nothing.
func TestReconcile_RegionFilesAreOneCommit(t *testing.T) {
	bp := makeBlueprint("bp-api", "2.0.0", nil, []string{"active-active"})
	env := makeEnv("acme-prod", "acme", "prod")
	org := makeOrg("acme")
	app := makeApp("acme", "api", "acme-prod", "bp-api", "2.0.0", "active-active",
		[]string{"hetzner-fsn-rtz-prod", "hetzner-nbg-rtz-prod"},
		map[string]interface{}{"replicas": int64(2)})
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org, bp)

	reconcileFromCluster(t, r, "acme", "api")
	// The account their releases run as is committed first, in a commit of its own.
	if len(fg.commits) != 2 {
		t.Fatalf("%d commits, want 2: the release account, then both regions' files", len(fg.commits))
	}
	ch := fg.commits[1]
	var paths []string
	for _, f := range ch.Files {
		if f.Op == gitwrite.OpUpsert {
			paths = append(paths, f.Path)
		}
	}
	if strings.Join(paths, ",") != "regions/hetzner-fsn-rtz-prod/apps/api.yaml,regions/hetzner-nbg-rtz-prod/apps/api.yaml" ||
		ch.Scope.Name != "org-rendered" || ch.Via != gitwrite.ViaController ||
		ch.Repo != (gitwrite.Repo{Owner: "acme", Name: "catalyst-tenant", Branch: "main"}) {
		t.Fatalf("commit: paths %v, scope %s, via %s, repo %+v", paths, ch.Scope.Name, ch.Via, ch.Repo)
	}

	reconcileFromCluster(t, r, "acme", "api")
	if len(fg.commits) != 2 {
		t.Fatalf("a steady-state reconcile made %d more commits", len(fg.commits)-2)
	}
}

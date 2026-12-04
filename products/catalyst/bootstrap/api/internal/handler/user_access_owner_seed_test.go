// user_access_owner_seed_test.go — coverage for EnsureOwnerUserAccess
// (D21). The owner's grant is committed to Git (CTL-210): an accessSim
// plays Flux over a fake dynamic client, and the tests assert the
// committed file, which is the grant, and what Flux applied.
package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// ownerSeedSim is an accessSim over a fake cluster holding seed.
func ownerSeedSim(t *testing.T, seed ...runtime.Object) (*accessSim, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	_, client := fakeUserAccessDynamicFactory(seed...)
	w := fake.New()
	t.Cleanup(w.Close)
	return &accessSim{Writer: w, cluster: func() dynamic.Interface { return client }}, client
}

// TestEnsureOwnerUserAccess_CommitsTheCanonicalGrant proves a fresh seed
// commits one file with the canonical shape (name, email annotation,
// keycloakSubject, sovereignRef, owner tier, no application entries),
// and Flux applies it.
func TestEnsureOwnerUserAccess_CommitsTheCanonicalGrant(t *testing.T) {
	s, client := ownerSeedSim(t)
	const email = "emrah.baysal@openova.io"
	const sov = "omantel.omani.works"
	if err := EnsureOwnerUserAccess(context.Background(), s.deps, email, sov); err != nil {
		t.Fatalf("EnsureOwnerUserAccess: unexpected err %v", err)
	}
	const wantName = "useraccess-owner-emrah-baysal-at-openova-io"
	commits := s.Commits()
	if len(commits) != 1 || !strings.HasPrefix(commits[0].Message, "Grant access "+wantName) {
		t.Fatalf("commits = %+v; want one grant of %s", commits, wantName)
	}
	got := s.fileOf(t, wantName)
	if got == nil {
		t.Fatalf("no file of %s", wantName)
	}
	if a := got.GetAnnotations()[userAccessOwnerEmailAnnotation]; a != email {
		t.Errorf("annotation %q: got %q want %q", userAccessOwnerEmailAnnotation, a, email)
	}
	// spec.user.keycloakSubject = email (realm uses email-as-username).
	if gotSub, _, _ := unstructured.NestedString(got.Object, "spec", "user", "keycloakSubject"); gotSub != email {
		t.Errorf("spec.user.keycloakSubject: got %q want %q", gotSub, email)
	}
	// spec.sovereignRef = first DNS label (rbacAssignSlug).
	if gotRef, _, _ := unstructured.NestedString(got.Object, "spec", "sovereignRef"); gotRef != "omantel" {
		t.Errorf("spec.sovereignRef: got %q want %q", gotRef, "omantel")
	}
	// The owner tier is the canonical `openova:tier-owner` ClusterRole
	// reference; the CRD rejects `app: "*"`, so no application entries.
	if gotTier, _, _ := unstructured.NestedString(got.Object, "spec", "tierRoleRef"); gotTier != "openova:tier-owner" {
		t.Errorf("spec.tierRoleRef: got %q want %q", gotTier, "openova:tier-owner")
	}
	if _, present, _ := unstructured.NestedSlice(got.Object, "spec", "applications"); present {
		t.Errorf("spec.applications: must be absent (the CRD rejects `app: \"*\"`); use tierRoleRef instead")
	}
	if got.GetAPIVersion() != "access.openova.io/v1alpha1" || got.GetKind() != "UserAccess" {
		t.Errorf("apiVersion/kind: got %q/%q", got.GetAPIVersion(), got.GetKind())
	}
	if _, err := client.Resource(UserAccessGVR()).Get(context.Background(), wantName, metav1.GetOptions{}); err != nil {
		t.Fatalf("Flux did not apply the grant: %v", err)
	}
}

// TestEnsureOwnerUserAccess_IdempotentWhenTheGrantExists proves a second
// call, and a call for a grant that predates the routes (adopted, not
// created again), return nil and commit nothing more — the production
// case of a re-handover for the same operator.
func TestEnsureOwnerUserAccess_IdempotentWhenTheGrantExists(t *testing.T) {
	const email = "emrah.baysal@openova.io"
	const sov = "omantel.omani.works"
	s, _ := ownerSeedSim(t)
	for i := 0; i < 2; i++ {
		if err := EnsureOwnerUserAccess(context.Background(), s.deps, email, sov); err != nil {
			t.Fatalf("seed %d: got err %v want nil", i, err)
		}
	}
	if n := len(s.Commits()); n != 1 {
		t.Fatalf("expected 1 commit after an idempotent re-seed; got %d", n)
	}

	live := buildOwnerUserAccessUnstructured(ownerUserAccessName(email), email, "omantel")
	s2, _ := ownerSeedSim(t, live)
	if err := EnsureOwnerUserAccess(context.Background(), s2.deps, email, sov); err != nil {
		t.Fatalf("seed over a live grant: %v", err)
	}
	if c := s2.Commits(); len(c) != 1 || !strings.HasPrefix(c[0].Message, "Adopt existing access grants") {
		t.Fatalf("commits over a live grant = %+v; want its adoption only", c)
	}
}

// failingGit refuses every commit.
type failingGit struct {
	*fake.Writer
	err error
}

func (f failingGit) Commit(context.Context, gitwrite.Change) (gitwrite.Result, error) {
	return gitwrite.Result{}, f.err
}

// TestEnsureOwnerUserAccess_WrapsTheRefusalOfTheCommit proves any error
// other than an existing grant is wrapped and returned (so the caller can
// log a structured Warn).
func TestEnsureOwnerUserAccess_WrapsTheRefusalOfTheCommit(t *testing.T) {
	s, _ := ownerSeedSim(t)
	wantErr := errors.New("synthetic Git outage")
	deps := func(ctx context.Context) (intent.Deps, error) {
		d, err := s.deps(ctx)
		d.Git = failingGit{Writer: s.Writer, err: wantErr}
		return d, err
	}
	err := EnsureOwnerUserAccess(context.Background(), deps, "emrah.baysal@openova.io", "omantel.omani.works")
	if !errors.Is(err, wantErr) || !strings.Contains(err.Error(), "useraccess-owner-") {
		t.Fatalf("expected wantErr wrapped with the grant's name; got %v", err)
	}
}

// TestEnsureOwnerUserAccess_RefusesWhatItCannotCommit proves an empty
// email, no dependencies, and a Sovereign this catalyst-api does not
// commit for are errors and commit nothing.
func TestEnsureOwnerUserAccess_RefusesWhatItCannotCommit(t *testing.T) {
	s, _ := ownerSeedSim(t)
	if err := EnsureOwnerUserAccess(context.Background(), s.deps, "  ", "omantel.omani.works"); err == nil {
		t.Fatalf("expected error on empty email; got nil")
	}
	if err := EnsureOwnerUserAccess(context.Background(), nil, "emrah.baysal@openova.io", "omantel.omani.works"); !errors.Is(err, intent.ErrNotConfigured) {
		t.Fatalf("nil deps: got %v, want ErrNotConfigured", err)
	}
	if err := EnsureOwnerUserAccess(context.Background(), s.deps, "emrah.baysal@openova.io", "x.example"); !errors.Is(err, intent.ErrOtherSovereign) {
		t.Fatalf("another Sovereign: got %v, want ErrOtherSovereign", err)
	}
	if n := len(s.Commits()); n != 0 {
		t.Fatalf("a refused seed committed %d times", n)
	}
}

// TestAuthHandover_SeedsTheOwnerUserAccessOffTheRequest proves the
// hand-over answers its redirect and, in its own goroutine, commits the
// owner's grant of the operator it signed in through EnsureOwnerUserAccess.
func TestAuthHandover_SeedsTheOwnerUserAccessOffTheRequest(t *testing.T) {
	const sov = "omantel.omani.works"
	h, privKey, _ := testHandoverSetup(t)
	h.authHandoverSovereignFQDN = sov
	s, _ := ownerSeedSim(t)
	h.SetAccessIntent(s.deps)
	rec := httptest.NewRecorder()
	h.AuthHandover(rec, httptest.NewRequest(http.MethodGet, "/auth/handover?token="+mintTokenForSov(t, privKey, sov), nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("the hand-over answered %d %s; want 302", rec.Code, rec.Body.String())
	}
	name := ownerUserAccessName("admin@" + sov)
	for deadline := time.Now().Add(10 * time.Second); s.fileOf(t, name) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the hand-over committed no owner grant %s: commits %+v", name, s.Commits())
		}
	}
	if got := s.fileOf(t, name); got.GetAnnotations()[userAccessOwnerEmailAnnotation] != "admin@"+sov {
		t.Fatalf("the owner grant %v is not the operator's", got)
	}
}

/* ── name-derivation unit tests ─────────────────────────────────── */

func TestOwnerUserAccessName_Sanitizes(t *testing.T) {
	cases := []struct {
		email string
		want  string
	}{
		{"emrah.baysal@openova.io", "useraccess-owner-emrah-baysal-at-openova-io"},
		{"  EMRAH.BAYSAL@openova.io  ", "useraccess-owner-emrah-baysal-at-openova-io"},
		{"a@b.c", "useraccess-owner-a-at-b-c"},
		// Pathological: punctuation-only sanitizes to empty → fallback.
		{"!!!", "useraccess-owner-operator"},
	}
	for _, c := range cases {
		t.Run(c.email, func(t *testing.T) {
			got := ownerUserAccessName(strings.TrimSpace(c.email))
			if got != c.want {
				t.Errorf("ownerUserAccessName(%q): got %q want %q", c.email, got, c.want)
			}
			if len(got) > 63 {
				t.Errorf("ownerUserAccessName(%q): exceeded RFC 1123 limit (got %d chars)", c.email, len(got))
			}
		})
	}
}

func TestOwnerUserAccessName_TruncatesLongEmail(t *testing.T) {
	long := strings.Repeat("a", 60) + "@openova.io"
	got := ownerUserAccessName(long)
	if len(got) > 63 {
		t.Errorf("name exceeded 63 chars: %q (%d)", got, len(got))
	}
	if !strings.HasPrefix(got, userAccessOwnerNamePrefix) {
		t.Errorf("name lost prefix after truncation: %q", got)
	}
	if strings.HasSuffix(got, "-") {
		t.Errorf("truncation left trailing hyphen: %q", got)
	}
}

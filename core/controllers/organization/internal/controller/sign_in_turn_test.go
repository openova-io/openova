package controller

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

// signInRelease is the Keycloak release of slug with a Ready condition, or with
// none for status "".
func signInRelease(slug, form, status string) *unstructured.Unstructured {
	hr := &unstructured.Unstructured{}
	hr.SetGroupVersionKind(helmReleaseGVK)
	hr.SetNamespace(slug)
	hr.SetName(gitops.OrgTenantKeycloakRelease)
	hr.SetAnnotations(map[string]string{gitops.OrgSignInFormAnnotation: form})
	if status != "" {
		hr.Object["status"] = map[string]any{"conditions": []any{
			map[string]any{"type": "Ready", "status": status, "reason": "Test", "message": "no room"}}}
	}
	return hr
}

// orgWithSignIn is an Organization; one that stands has its virtual cluster.
func orgWithSignIn(slug string, stands bool) *orgapi.Organization {
	org := &orgapi.Organization{ObjectMeta: metav1.ObjectMeta{Name: slug}}
	org.Spec.Slug = slug
	if stands {
		org.Status.VCluster.Phase = "Ready"
	}
	return org
}

func signInReconciler(t *testing.T, now *time.Time, objs ...client.Object) *Reconciler {
	t.Helper()
	return &Reconciler{Client: fake.NewClientBuilder().WithScheme(fluxScheme(t)).WithObjects(objs...).Build(),
		Now: func() time.Time { return *now }}
}

// Who changes now and who waits.
func TestOnlyAFewSignInsChangeAtATime(t *testing.T) {
	suspended := signInRelease("s", "new", "")
	_ = unstructured.SetNestedField(suspended.Object, true, "spec", "suspend")
	unread := signInRelease("u", "new", "True")
	unread.SetGeneration(2)
	for _, c := range []struct {
		name   string
		own    *unstructured.Unstructured
		stands bool
		others []*unstructured.Unstructured
		waits  bool
		reason string
	}{
		{"nobody else changes", signInRelease("own", "old", "True"), true, nil, false, "Ready"},
		{"one other changes", signInRelease("own", "old", "True"), true, []*unstructured.Unstructured{signInRelease("a", "new", "Unknown")}, false, "Ready"},
		{"two others change", signInRelease("own", "old", "True"), true, []*unstructured.Unstructured{signInRelease("a", "new", "Unknown"), signInRelease("b", "new", "")}, true, reasonSignInTurn},
		{"one of the two is asked for and not yet judged", signInRelease("own", "old", "True"), true, []*unstructured.Unstructured{signInRelease("a", "new", "Unknown"), unread}, true, reasonSignInTurn},
		{"one of the two failed", signInRelease("own", "old", "True"), true, []*unstructured.Unstructured{signInRelease("a", "new", "Unknown"), signInRelease("b", "new", "False")}, false, "Ready"},
		{"one of the two is suspended", signInRelease("own", "old", "True"), true, []*unstructured.Unstructured{signInRelease("a", "new", "Unknown"), suspended}, false, "Ready"},
		{"it has changed already", signInRelease("own", "new", "True"), true, []*unstructured.Unstructured{signInRelease("a", "new", ""), signInRelease("b", "new", "")}, false, "Ready"},
		{"it is changing itself", signInRelease("own", "new", "Unknown"), true, []*unstructured.Unstructured{signInRelease("a", "new", ""), signInRelease("b", "new", "")}, false, "Installing"},
		{"it is being made", nil, false, []*unstructured.Unstructured{signInRelease("a", "new", ""), signInRelease("b", "new", "")}, false, "Installing"},
		{"it stands and gets its first", nil, true, []*unstructured.Unstructured{signInRelease("a", "new", ""), signInRelease("b", "new", "")}, true, reasonSignInTurn},
		{"its change failed", signInRelease("own", "new", "False"), true, nil, false, "NotReady"},
	} {
		t.Run(c.name, func(t *testing.T) {
			now := time.Now()
			var objs []client.Object
			for _, o := range c.others {
				objs = append(objs, o.DeepCopy())
			}
			if c.own != nil {
				objs = append(objs, c.own)
			}
			r := signInReconciler(t, &now, objs...)
			for range 2 { // the second pass says the same
				cond, waits, err := r.ownSignIn(context.Background(), orgWithSignIn("own", c.stands), "new")
				if err != nil || waits != c.waits || cond.Reason != c.reason || (cond.Status == "True") != (c.reason == "Ready") {
					t.Fatalf("waits %v, %s %s %q, %v; want %v, %s", waits, cond.Status, cond.Reason, cond.Message, err, c.waits, c.reason)
				}
				if c.reason == "NotReady" && !strings.Contains(cond.Message, "no room") {
					t.Errorf("%q does not say what failed", cond.Message)
				}
			}
		})
	}
}

// A change counts from its write, before Flux shows it, also when many
// Organizations ask at the same moment; it gives its place back when Flux has
// judged it, and a repository that Flux never reads holds nobody up for good.
func TestAWrittenSignInHoldsItsPlaceUntilFluxHasJudgedIt(t *testing.T) {
	now := time.Now()
	slugs := []string{"a", "b", "c", "d", "e"}
	var objs []client.Object
	for _, s := range slugs {
		objs = append(objs, signInRelease(s, "old", "True"))
	}
	r := signInReconciler(t, &now, objs...)
	admitted := func() (out []string) {
		t.Helper()
		var wg sync.WaitGroup
		waits := make([]bool, len(slugs))
		for i, s := range slugs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, w, err := r.ownSignIn(context.Background(), orgWithSignIn(s, true), "new")
				if err != nil {
					t.Error(err)
				}
				waits[i] = w
			}()
		}
		wg.Wait()
		for i, s := range slugs {
			if !waits[i] {
				out = append(out, s)
			}
		}
		return out
	}
	first := admitted()
	if len(first) != signInsAtATime || !reflect.DeepEqual(admitted(), first) {
		t.Fatalf("changing at once: %v; want the same %d at the next pass", first, signInsAtATime)
	}
	// Flux takes the first one in and is done with it.
	done := signInRelease(first[0], "new", "True")
	var live unstructured.Unstructured
	live.SetGroupVersionKind(helmReleaseGVK)
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(done), &live); err != nil {
		t.Fatal(err)
	}
	live.SetAnnotations(done.GetAnnotations())
	if err := r.Update(context.Background(), &live); err != nil {
		t.Fatal(err)
	}
	if got := admitted(); len(got) != signInsAtATime+1 {
		t.Fatalf("admitted after one is done: %v; want it, the other and one more", got)
	}
	// The others are never read; asking again does not renew their places.
	now = now.Add(signInPickUp - time.Minute)
	before := admitted()
	if len(before) != signInsAtATime+1 {
		t.Fatalf("admitted before the time is over: %v", before)
	}
	// Who waited gets in, whoever asks first. One that was written before may wait
	// again then; its release stays in Git as it is.
	now = now.Add(2 * time.Minute)
	got := admitted()
	for _, s := range slugs {
		if !slices.Contains(before, s) && !slices.Contains(got, s) {
			t.Errorf("a repository that Flux does not read holds %s up: %v", s, got)
		}
	}
}

// A list that fails is an error; it is not "nobody changes".
func TestAFailedReadOfTheSignInsAdmitsNobody(t *testing.T) {
	r := &Reconciler{Client: fake.NewClientBuilder().WithScheme(fluxScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("away")
		}}).Build()}
	if _, _, err := r.ownSignIn(context.Background(), orgWithSignIn("own", true), "new"); err == nil {
		t.Fatal("a failed read was taken for an empty list")
	}
	if len(r.signIns) != 0 {
		t.Fatal("a failed read took a place")
	}
}

// The release that settles calls those who wait, and nobody else.
func TestASettledSignInCallsThoseWhoWait(t *testing.T) {
	waiting, ready := orgWithSignIn("waits", true), orgWithSignIn("ready", true)
	waiting.Status.Conditions = []orgapi.Condition{{Type: ownSignInConditionType, Status: "False", Reason: reasonSignInTurn}}
	ready.Status.Conditions = []orgapi.Condition{{Type: ownSignInConditionType, Status: "True", Reason: "Ready"}}
	now := time.Now()
	r := signInReconciler(t, &now, waiting, ready, orgWithSignIn("own", true))
	for status, want := range map[string][]string{"": {"own"}, "Unknown": {"own"}, "True": {"own", "waits"}, "False": {"own", "waits"}} {
		var got []string
		for _, req := range r.organizationsForHelmRelease(context.Background(), signInRelease("own", "new", status)) {
			got = append(got, req.Name)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Ready %q calls %v, want %v", status, got, want)
		}
	}
}

// The whole reconcile: an Organization that waits says so in its status, writes
// everything but its sign-in and looks again by itself; when a place is free it
// writes the sign-in.
func TestReconcile_TheSignInWaitsForItsTurn(t *testing.T) {
	ctx := context.Background()
	kit, _ := kitKeycloakRelease(t)
	own := signInRelease("acme", "old", "True")
	a, b := signInRelease("a", "new", "Unknown"), signInRelease("b", "new", "")
	r, gs, _ := makeReconciler(t, funnelSample())
	for _, o := range []client.Object{kit, own, a, b} {
		if err := r.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	gs.orgs["acme"] = gitea.Org{ID: 42, Username: "acme", FullName: "ACME Corp"}
	gs.repos["acme/catalyst-tenant"] = gitea.Repo{ID: 7, Name: "catalyst-tenant", FullName: "acme/catalyst-tenant", DefaultBranch: "main"}
	pass := func() (reason string, signIn bool, res ctrl.Result) {
		t.Helper()
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}})
		if err != nil {
			t.Fatal(err)
		}
		var org orgapi.Organization
		if err := r.Get(ctx, types.NamespacedName{Name: "acme"}, &org); err != nil {
			t.Fatal(err)
		}
		for _, c := range org.Status.Conditions {
			if c.Type == ownSignInConditionType {
				reason = c.Reason
			}
		}
		for path := range gs.files {
			signIn = signIn || strings.HasSuffix(path, "/"+gitops.OrgTenantKeycloakDoc)
		}
		return reason, signIn, res
	}
	if reason, signIn, res := pass(); reason != reasonSignInTurn || signIn || res.RequeueAfter == 0 || len(gs.files) == 0 {
		t.Fatalf("while two change: %q, sign-in written %v, again in %v, %d files", reason, signIn, res.RequeueAfter, len(gs.files))
	}
	if err := r.Delete(ctx, b); err != nil {
		t.Fatal(err)
	}
	if reason, signIn, _ := pass(); reason != "Ready" || !signIn {
		t.Fatalf("with a free place: %q, sign-in written %v", reason, signIn)
	}
}

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

const (
	testRegionA = "hw-me-east-215-a-rtz-prod"
	testRegionB = "hw-me-east-215-b-rtz-prod"
)

var testRegions = regions.New(testRegionA, testRegionB)

// fakeRegionGit is an in-memory RegionGit: owner/repo/path → bytes;
// commits counts the commits that changed a file; applied is the fake Flux's
// inventory, the objects fluxApplyRegionFile applied from a file.
type fakeRegionGit struct {
	mu      sync.Mutex
	files   map[string][]byte
	commits int
	applied map[string][]*unstructured.Unstructured
}

func newFakeRegionGit() *fakeRegionGit {
	return &fakeRegionGit{files: map[string][]byte{}, applied: map[string][]*unstructured.Unstructured{}}
}

func (f *fakeRegionGit) EnsureOrg(_ context.Context, slug, _, _, _ string) (gitea.Org, error) {
	return gitea.Org{Username: slug}, nil
}
func (f *fakeRegionGit) EnsureRepo(_ context.Context, org, name, _ string, _ bool) (gitea.Repo, error) {
	return gitea.Repo{Name: name, FullName: org + "/" + name}, nil
}

// Commit is the fake's gitwrite.Writer: the library's own checks first
// (gitwrite.Check: fields, scope paths, Secret content), then every file
// applied; a change whose files all have their wanted state commits
// nothing. The fake holds no blob SHAs, so it refuses an IfMatch.
func (f *fakeRegionGit) Commit(_ context.Context, ch gitwrite.Change) (gitwrite.Result, error) {
	if err := gitwrite.Check(ch); err != nil {
		return gitwrite.Result{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	changed := false
	for _, fc := range ch.Files {
		if fc.IfMatch != "" {
			return gitwrite.Result{}, errors.New("fakeRegionGit: IfMatch is not modelled")
		}
		k := ch.Repo.Owner + "/" + ch.Repo.Name + "/" + fc.Path
		cur, exists := f.files[k]
		switch {
		case fc.Op == gitwrite.OpUpsert && (!exists || !bytes.Equal(cur, fc.Content)):
			f.files[k] = append([]byte(nil), fc.Content...)
			changed = true
		case fc.Op == gitwrite.OpDelete && exists:
			delete(f.files, k)
			changed = true
		}
	}
	if changed {
		f.commits++
	}
	return gitwrite.Result{Committed: changed}, nil
}

// Read is the fake's gitwrite.Writer read; the reconciler reads nothing.
func (f *fakeRegionGit) Read(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]byte, string, error) {
	return nil, "", errors.New("fakeRegionGit: Read is not modelled")
}

// List is the fake's gitwrite.Writer listing; the reconciler lists nothing.
func (f *fakeRegionGit) List(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]gitwrite.Entry, error) {
	return nil, errors.New("fakeRegionGit: List is not modelled")
}

func (f *fakeRegionGit) get(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.files[key]
	return b, ok
}

// ensureTestRegionWiring gives a test Reconciler the region registry and an
// in-memory region Git when the test did not configure them.
func ensureTestRegionWiring(r *Reconciler) *fakeRegionGit {
	if r.Regions.Len() == 0 {
		r.Regions = testRegions
	}
	if fg, ok := r.RegionGit.(*fakeRegionGit); ok {
		return fg
	}
	fg := newFakeRegionGit()
	r.RegionGit = fg
	return fg
}

func decodeDocs(t *testing.T, data []byte) []*unstructured.Unstructured {
	t.Helper()
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var out []*unstructured.Unstructured
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if err == io.EOF {
				return out
			}
			t.Fatalf("decode: %v", err)
		}
		u := &unstructured.Unstructured{}
		if err := u.UnmarshalJSON(raw); err != nil {
			t.Fatalf("decode: %v", err)
		}
		out = append(out, u)
	}
}

// fluxApplyRegionFile stands in for one region's `sovereign-region`
// Kustomization: it applies the Org's committed file for that region to the
// cluster client, substituting the region postBuild variables with their
// defaults, and prunes the Org's objects when the file is gone.
func fluxApplyRegionFile(t *testing.T, r *Reconciler, fg *fakeRegionGit, org *orgapi.Organization, region string) {
	t.Helper()
	owner, repo := r.sovereignRegionRepo()
	key := owner + "/" + repo + "/" + perOrgRegionFilePath(r.regionFQDN(org), region, org.Spec.Slug)
	data, ok := fg.get(key)
	if !ok { // the file is gone: Flux prunes what it applied from it
		fg.mu.Lock()
		inventory := fg.applied[key]
		delete(fg.applied, key)
		fg.mu.Unlock()
		for _, o := range inventory {
			if err := r.Delete(asFlux(context.Background()), o); err != nil && !apierrors.IsNotFound(err) {
				t.Fatalf("flux prune %s: %v", o.GetName(), err)
			}
		}
		return
	}
	// postBuild default substitution: ${VAR:=default} → default.
	s := string(data)
	for {
		i := strings.Index(s, "${")
		if i < 0 {
			break
		}
		j := strings.Index(s[i:], "}")
		expr := s[i+2 : i+j]
		val := ""
		if k := strings.Index(expr, ":="); k >= 0 {
			val = expr[k+2:]
		}
		s = s[:i] + val + s[i+j+1:]
	}
	ctx := context.Background()
	objs := decodeDocs(t, []byte(s))
	fg.mu.Lock()
	fg.applied[key] = objs
	fg.mu.Unlock()
	for _, o := range objs {
		cur := &unstructured.Unstructured{}
		cur.SetGroupVersionKind(o.GroupVersionKind())
		err := r.Get(ctx, client.ObjectKey{Namespace: o.GetNamespace(), Name: o.GetName()}, cur)
		switch {
		case apierrors.IsNotFound(err):
			if err := r.Create(ctx, o); err != nil {
				t.Fatalf("apply create %s: %v", o.GetName(), err)
			}
		case err != nil:
			t.Fatalf("apply get %s: %v", o.GetName(), err)
		default:
			if string(mustJSON(t, cur.Object["spec"])) == string(mustJSON(t, o.Object["spec"])) {
				continue // server-side apply of an unchanged spec is a no-op
			}
			cur.Object["spec"] = o.Object["spec"]
			cur.SetLabels(o.GetLabels())
			if err := r.Update(ctx, cur); err != nil {
				t.Fatalf("apply update %s: %v", o.GetName(), err)
			}
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// reconcilePerOrgFluxApplied runs reconcilePerOrgFlux and then region A's
// Flux apply, so assertions read the objects off the cluster client exactly
// as before ADR-0015 (when the controller created them itself).
func reconcilePerOrgFluxApplied(t *testing.T, r *Reconciler, ctx context.Context, org *orgapi.Organization) error {
	t.Helper()
	fg := ensureTestRegionWiring(r)
	if err := r.reconcilePerOrgFlux(ctx, org); err != nil {
		return err
	}
	if strings.TrimSpace(r.GiteaInClusterURL) != "" {
		fluxApplyRegionFile(t, r, fg, org, testRegionA)
	}
	return nil
}

// teardownPerOrgFluxApplied runs teardownPerOrgFlux on a client that refuses
// every delete of a Flux kind (fluxDeletesOnly), then region A's Flux, which
// prunes the Org's objects once the file is gone.
func teardownPerOrgFluxApplied(t *testing.T, r *Reconciler, ctx context.Context, org *orgapi.Organization) error {
	t.Helper()
	fg := ensureTestRegionWiring(r)
	if r.Client != nil {
		c, ok := r.Client.(client.WithWatch)
		if !ok {
			t.Fatalf("the client %T cannot be gated", r.Client)
		}
		r.Client = fluxDeletesOnly(c)
		defer func() { r.Client = c }()
	}
	err := r.teardownPerOrgFlux(ctx, org)
	if r.Client != nil && strings.TrimSpace(r.GiteaInClusterURL) != "" {
		fluxApplyRegionFile(t, r, fg, org, testRegionA)
	}
	return err
}

// fluxActor marks a context as the fake Flux's.
type fluxActor struct{}

func asFlux(ctx context.Context) context.Context { return context.WithValue(ctx, fluxActor{}, true) }

// fluxDeletesOnly answers as the API server does since CTL-264: only Flux
// deletes a Flux kind (ADR-0021 C6), so a delete of one from any other caller
// is Forbidden. The fake Flux's prune (asFlux) passes.
func fluxDeletesOnly(c client.WithWatch) client.Client {
	return interceptor.NewClient(c, interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			gvk := obj.GetObjectKind().GroupVersionKind()
			if ctx.Value(fluxActor{}) == nil && strings.HasSuffix(gvk.Group, ".toolkit.fluxcd.io") {
				return apierrors.NewForbidden(schema.GroupResource{Group: gvk.Group, Resource: strings.ToLower(gvk.Kind) + "s"},
					obj.GetName(), errors.New("no delete on the Flux kinds"))
			}
			return cl.Delete(ctx, obj, opts...)
		},
	})
}

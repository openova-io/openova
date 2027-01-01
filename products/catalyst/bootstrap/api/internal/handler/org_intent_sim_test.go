package handler

import (
	"context"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// orgSimFQDN is the Sovereign of the Organization files of the handler tests.
const orgSimFQDN = "otech.example"

// orgFluxSim stands in for Flux in the handler tests of the Organization
// routes (CTL-180). The routes commit the Organization's file to Git, with the
// files of its owners' grants; orgFluxSim applies each committed file to the
// test's fake cluster at once (Flux's prune for a deleted file), and its cache reads that
// cluster. The first call of the routes' dependencies writes the file of
// every Organization the test seeded, as the adoption at start does.
type orgFluxSim struct {
	*fake.Writer
	cluster func() dynamic.Interface
	off     bool  // when true a commit is not applied: a delete answers 202
	hold    bool  // when true a delete leaves the object marked for deletion, as the finalizers do
	fail    error // when set every commit fails with it
	once    sync.Once
}

func (f *orgFluxSim) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if f.fail != nil {
		return gitwrite.Result{}, f.fail
	}
	res, err := f.Writer.Commit(ctx, c)
	if err != nil || !res.Committed || f.off {
		return res, err
	}
	for _, fc := range c.Files {
		// A create commits the grants of the Organization's owners with it
		// (intent.CreateOrganization); they go to their own kind.
		orgs := f.cluster().Resource(organizationGVR())
		if strings.HasPrefix(fc.Path, intent.AccessDir(orgSimFQDN)+"/") {
			orgs = f.cluster().Resource(simUserAccessGVR)
		}
		name := strings.TrimSuffix(path.Base(fc.Path), ".yaml")
		cur, gerr := orgs.Get(ctx, name, metav1.GetOptions{})
		if fc.Op == gitwrite.OpDelete {
			if gerr == nil && f.hold {
				_ = unstructured.SetNestedField(cur.Object, "2026-12-03T08:00:00Z", "metadata", "deletionTimestamp")
				_, _ = orgs.Update(ctx, cur, metav1.UpdateOptions{})
			} else if gerr == nil {
				_ = orgs.Delete(ctx, name, metav1.DeleteOptions{})
			}
			continue
		}
		j, err := yaml.YAMLToJSON(fc.Content)
		if err != nil {
			return res, err
		}
		u := &unstructured.Unstructured{}
		if err := u.UnmarshalJSON(j); err != nil {
			return res, err
		}
		if gerr == nil {
			u.SetResourceVersion(cur.GetResourceVersion())
			u.Object["status"] = cur.Object["status"]
			_, err = orgs.Update(ctx, u, metav1.UpdateOptions{})
		} else {
			_, err = orgs.Create(ctx, u, metav1.CreateOptions{})
		}
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

// simUserAccessGVR is the kind of the owner grants the sim applies.
var simUserAccessGVR = schema.GroupVersionResource{Group: "access.openova.io", Version: "v1alpha1", Resource: "useraccesses"}

// Get reads the Organizations and the owner grants of the fake cluster; it
// holds no other kind.
func (f *orgFluxSim) Get(_, kind, _, name string) *unstructured.Unstructured {
	gvr := organizationGVR()
	switch kind {
	case "organization":
	case "useraccess":
		gvr = simUserAccessGVR
	default:
		return nil
	}
	o, err := f.cluster().Resource(gvr).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return o
}

// Watch delivers nothing: orgFluxSim applies a commit before Commit returns.
func (f *orgFluxSim) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	return make(chan intent.CacheEvent), func() {}
}

// deps writes the files of the seeded Organizations once and returns the
// dependencies.
func (f *orgFluxSim) deps(context.Context) (intent.Deps, error) {
	d := intent.Deps{Git: f, Cache: f, ClusterID: "sim", FQDN: orgSimFQDN, SyncWait: 200 * time.Millisecond}
	var err error
	f.once.Do(func() {
		list, lerr := f.cluster().Resource(organizationGVR()).List(context.Background(), metav1.ListOptions{})
		if err = lerr; err != nil {
			return
		}
		for i := range list.Items {
			o := &list.Items[i]
			if o.GetLabels()[intent.PlatformScopeLabel] == "platform" {
				continue
			}
			b, serr := intent.Serialize(o)
			if err = serr; err != nil {
				return
			}
			f.Put(intent.OfferRepo, intent.OrganizationPath(orgSimFQDN, o.GetName()), b)
		}
	})
	return d, err
}

// wireOrgFluxSim gives h's Organization routes an orgFluxSim over cluster;
// a nil cluster is a fake cluster of the sim's own.
func wireOrgFluxSim(t *testing.T, h *Handler, cluster dynamic.Interface) *orgFluxSim {
	t.Helper()
	if cluster == nil {
		cluster = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{organizationGVR(): "OrganizationList"})
	}
	w := fake.New()
	t.Cleanup(w.Close)
	f := &orgFluxSim{Writer: w, cluster: func() dynamic.Interface { return cluster }}
	h.SetOrganizationIntent(f.deps)
	return f
}

// orgFile reads the committed file of Organization slug; nil when it has none.
func (f *orgFluxSim) orgFile(t *testing.T, slug string) *unstructured.Unstructured {
	t.Helper()
	b, _, err := f.Read(context.Background(), gitwrite.FleetIntent(orgSimFQDN), intent.OfferRepo, intent.OrganizationPath(orgSimFQDN, slug))
	if err != nil {
		return nil
	}
	j, err := yaml.YAMLToJSON(b)
	obj := &unstructured.Unstructured{}
	if err == nil {
		err = obj.UnmarshalJSON(j)
	}
	if err != nil {
		t.Fatalf("parse the file of Organization %s: %v", slug, err)
	}
	return obj
}

// changeIDs are the Change-Id trailers of the commits whose message starts with prefix.
func (f *orgFluxSim) changeIDs(prefix string) []string {
	var ids []string
	for _, c := range f.Commits() {
		if !strings.HasPrefix(c.Message, prefix) {
			continue
		}
		_, after, _ := strings.Cut(c.Message, "\nChange-Id: ")
		id, _, _ := strings.Cut(after, "\n")
		ids = append(ids, id)
	}
	return ids
}

// orgSim is the orgFluxSim of h's Organization routes.
func orgSim(t *testing.T, h *Handler) *orgFluxSim {
	t.Helper()
	d, err := intent.OrganizationsReady(context.Background(), h.orgIntent)
	sim, _ := d.Git.(*orgFluxSim)
	if err != nil || sim == nil {
		t.Fatalf("the Organization routes have no orgFluxSim: %v", err)
	}
	return sim
}

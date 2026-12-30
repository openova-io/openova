package handler

import (
	"context"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// accessSim stands in for Flux and the informer cache for the access routes
// (CTL-210): it applies each committed grant file to the test's fake cluster
// at once, unless off, and its cache reads that cluster. The first call of
// the routes' dependencies adopts the grants the test seeded, as
// catalyst-api does at start, so each grant of catalyst-api has its file.
type accessSim struct {
	*fake.Writer
	cluster func() dynamic.Interface
	off     bool // when true a commit is not applied: the route answers 202
	once    sync.Once
	watched func() // called when a route starts to wait for the cluster
}

func (s *accessSim) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	res, err := s.Writer.Commit(ctx, c)
	if err != nil || !res.Committed || s.off {
		return res, err
	}
	for _, fc := range c.Files {
		if err := s.apply(ctx, fc.Path, fc.Op == gitwrite.OpDelete, fc.Content); err != nil {
			return res, err
		}
	}
	return res, nil
}

// apply plays Flux for the grant file at p: it applies content, or with del
// prunes the grant.
func (s *accessSim) apply(ctx context.Context, p string, del bool, content []byte) error {
	ri := s.cluster().Resource(UserAccessGVR())
	name := strings.TrimSuffix(path.Base(p), ".yaml")
	if del {
		_ = ri.Delete(ctx, name, metav1.DeleteOptions{})
		return nil
	}
	j, err := yaml.YAMLToJSON(content)
	u := &unstructured.Unstructured{}
	if err == nil {
		err = u.UnmarshalJSON(j)
	}
	if cur, gerr := ri.Get(ctx, name, metav1.GetOptions{}); err == nil && gerr == nil {
		u.SetResourceVersion(cur.GetResourceVersion())
		_, err = ri.Update(ctx, u, metav1.UpdateOptions{})
	} else if err == nil {
		_, err = ri.Create(ctx, u, metav1.CreateOptions{})
	}
	return err
}

// applyNow plays Flux applying, late, the file of grant name as Git holds it.
func (s *accessSim) applyNow(t *testing.T, name string) {
	t.Helper()
	p := intent.AccessPath("omantel.omani.works", name)
	b, _, err := s.Read(context.Background(), gitwrite.FleetIntent("omantel.omani.works"), intent.OfferRepo, p)
	if err == nil {
		err = s.apply(context.Background(), p, false, b)
	}
	if err != nil {
		t.Fatalf("apply the file of %s: %v", name, err)
	}
}

func (s *accessSim) Get(_, _, _, name string) *unstructured.Unstructured {
	o, err := s.cluster().Resource(UserAccessGVR()).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return o
}

// Watch delivers nothing: accessSim applies a commit before Commit returns.
func (s *accessSim) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	if s.watched != nil {
		s.watched()
	}
	return make(chan intent.CacheEvent), func() {}
}

// deps adopts the seeded grants once and returns the dependencies of the
// Sovereign omantel.omani.works, the FQDN of installUserAccessDeployment.
func (s *accessSim) deps(ctx context.Context) (intent.Deps, error) {
	d := intent.Deps{Git: s, Cache: s, ClusterID: "sim", FQDN: "omantel.omani.works", SyncWait: 200 * time.Millisecond}
	var err error
	s.once.Do(func() {
		list, lerr := s.cluster().Resource(UserAccessGVR()).List(ctx, metav1.ListOptions{})
		if lerr != nil {
			if !apierrors.IsNotFound(lerr) {
				err = lerr
			}
			return
		}
		live := make([]*unstructured.Unstructured, 0, len(list.Items))
		for i := range list.Items {
			live = append(live, &list.Items[i])
		}
		_, err = intent.AdoptAccess(ctx, d, live)
	})
	return d, err
}

// fileOf reads the committed file of grant name; nil when there is none.
func (s *accessSim) fileOf(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	b, _, err := s.Read(context.Background(), gitwrite.FleetIntent("omantel.omani.works"), intent.OfferRepo, intent.AccessPath("omantel.omani.works", name))
	if err != nil {
		return nil
	}
	j, err := yaml.YAMLToJSON(b)
	u := &unstructured.Unstructured{}
	if err == nil {
		err = u.UnmarshalJSON(j)
	}
	if err != nil {
		t.Fatalf("decode the file of %s: %v", name, err)
	}
	return u
}

// wireAccessSim gives h's access routes an accessSim over the cluster that
// cluster returns, read at each call.
func wireAccessSim(t *testing.T, h *Handler, cluster func() dynamic.Interface) *accessSim {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	s := &accessSim{Writer: w, cluster: cluster}
	h.SetAccessIntent(s.deps)
	return s
}

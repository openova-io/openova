package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/deploymentbearer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sovself"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// childKubeconfig is a complete document. Its server is a public address of
// the documentation range: a parent keeps it as the region sent it.
const childKubeconfig = `apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://192.0.2.10:6443
  name: c
contexts:
- name: c
  context:
    cluster: c
    user: c
current-context: c
users:
- name: c
  user:
    token: not-a-real-token
`

// newParentThatIsASovereign is a Sovereign in the given mode that holds the
// records of two children of two regions each, of its own and of a child
// without a stored hash. bearers holds the post-back token of each record.
func newParentThatIsASovereign(t *testing.T, parentJWK []byte, mode string) (s *sovereign, h *handler.Handler, bearers map[string]string) {
	t.Helper()
	s = newSovereign(t, parentJWK) // the environment of a Sovereign
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", filepath.Join(s.root, "kubeconfigs"))

	st, err := store.New(filepath.Join(s.root, "deployments"))
	if err != nil {
		t.Fatal(err)
	}
	bearers = map[string]string{}
	for id, fqdn := range map[string]string{
		"child-1": "one.example.test", "child-2": "two.example.test", "child-nohash": "three.example.test", "own": parentCallFQDN,
	} {
		rec := store.Record{ID: id, Status: "ready", StartedAt: time.Now(), Request: store.Redact(provisioner.Request{
			SovereignFQDN: fqdn, Regions: []provisioner.RegionSpec{{CloudRegion: "region-a"}, {CloudRegion: "region-b"}}})}
		if id != "child-nohash" {
			token, hash, err := deploymentbearer.New()
			if err != nil {
				t.Fatal(err)
			}
			bearers[id], rec.KubeconfigBearerHash = token, hash
		}
		if err := st.Save(rec); err != nil {
			t.Fatal(err)
		}
	}

	kinds := k8scache.NewRegistry()
	for _, k := range k8scache.DefaultKinds {
		if !k.Optional { // an optional kind is probed at the cluster: none answers here
			if err := kinds.Add(k); err != nil {
				t.Fatal(err)
			}
		}
	}
	d := goldenDeps()
	d.log = s.log.logger()
	clusters, err := k8scache.NewFactory(k8scache.Config{Logger: d.log, Registry: kinds})
	if err != nil {
		t.Fatal(err)
	}
	d.h = handler.New(d.log)
	d.h.SetK8sCache(clusters, nil, "")
	variables := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "flux-system", Name: "sovereign-variables"}, Data: map[string]string{"SOVEREIGN_MODE": mode}}
	d.self = sovself.NewWithClient(d.h.SovereignSelf, d.log, func() (kubernetes.Interface, error) { return fake.NewSimpleClientset(variables), nil })
	d.parentGate = func(context.Context) error { return nil } // it is not released from its own parent
	s.router = buildRouter(d)
	return s, d.h, bearers
}

func regionCall(t *testing.T, id, region string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"deploymentId": id, "regionKey": region, "kubeconfigYaml": childKubeconfig, "nodeInternalIp": "10.0.0.9"})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestAParentThatIsASovereignTakesAChildsSecondRegion: the first-boot call of
// a child's second region is served by a Sovereign that is itself a parent, as
// the first parent serves it: with the child's own token, for its own record,
// and with the address the region sent.
func TestAParentThatIsASovereignTakesAChildsSecondRegion(t *testing.T) {
	_, jwk := newParentSigner(t)
	s, h, bearers := newParentThatIsASovereign(t, jwk, sovself.ModeMothership)
	w := s.post(kubeconfigRoute, regionCall(t, "child-1", "region-b"), bearers["child-1"])
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", w.Code, w.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(s.root, "kubeconfigs", "child-1-region-b.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != strings.TrimSpace(childKubeconfig) {
		t.Errorf("the parent changed the document:\n%s", got)
	}
	// The parent holds the region under the child's id, never as its own.
	cache, held := h.K8sCache(), []string{"child-1-region-b"}
	if got := cache.Scope("child-1").Clusters(); !slices.Equal(got, held) {
		t.Errorf("the child's clusters are %v, want %v", got, held)
	}
	if got := cache.Scope("").Clusters(); len(got) != 0 {
		t.Errorf("the parent counts %v as its own", got)
	}
}

// TestAParentThatIsASovereignRefusesEveryOtherRegionCall: nothing but that
// call is served, and a refused call leaves no kubeconfig.
func TestAParentThatIsASovereignRefusesEveryOtherRegionCall(t *testing.T) {
	parent, jwk := newParentSigner(t)
	stranger, _ := newParentSigner(t)
	for _, c := range []struct {
		name, mode, id, region string
		token                  func(bearers map[string]string) string
		want                   int
		wantError              string
	}{
		{"no token", sovself.ModeMothership, "child-1", "region-b", func(map[string]string) string { return "" }, http.StatusUnauthorized, "missing-parent-token"},
		{"the token of another child", sovself.ModeMothership, "child-1", "region-b", func(b map[string]string) string { return b["child-2"] }, http.StatusForbidden, ""},
		{"another child's record", sovself.ModeMothership, "child-2", "region-b", func(b map[string]string) string { return b["child-1"] }, http.StatusForbidden, ""},
		{"the parent's own record", sovself.ModeMothership, "own", "region-b", func(b map[string]string) string { return b["own"] }, http.StatusForbidden, ""},
		{"a record without a hash", sovself.ModeMothership, "child-nohash", "region-b", func(b map[string]string) string { return b["child-1"] }, http.StatusForbidden, ""},
		{"no such record", sovself.ModeMothership, "child-9", "region-b", func(b map[string]string) string { return b["child-1"] }, http.StatusNotFound, ""},
		{"a region the child does not have", sovself.ModeMothership, "child-1", "region-z", func(b map[string]string) string { return b["child-1"] }, http.StatusNotFound, "unknown-region"},
		{"a signed token of a stranger", sovself.ModeMothership, "child-1", "region-b", func(map[string]string) string {
			return callToken(t, stranger, parentCallFQDN, "handover-secondary-kubeconfig", time.Minute)
		}, http.StatusUnauthorized, "invalid-parent-token"},
		{"a signed token of its parent for another route", sovself.ModeMothership, "child-1", "region-b", func(map[string]string) string {
			return callToken(t, parent, parentCallFQDN, "handover-jobs-import", time.Minute)
		}, http.StatusUnauthorized, "invalid-parent-token"},
		{"a Sovereign that is no parent", sovself.ModeSovereign, "child-1", "region-b", func(b map[string]string) string { return b["child-1"] }, http.StatusUnauthorized, "invalid-parent-token"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _, bearers := newParentThatIsASovereign(t, jwk, c.mode)
			w := s.post(kubeconfigRoute, regionCall(t, c.id, c.region), c.token(bearers))
			if w.Code != c.want {
				t.Errorf("status = %d, want %d; body=%s", w.Code, c.want, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), c.wantError) {
				t.Errorf("body = %s, want the error %q", w.Body.String(), c.wantError)
			}
			for _, f := range s.written(t) {
				if strings.HasPrefix(f, "/kubeconfigs/") {
					t.Errorf("a refused call wrote %s", f)
				}
			}
		})
	}
}

// TestAParentThatIsASovereignStillServesItsOwnParent: the hand-over call of
// its own parent keeps its way in, and its rewrite to the private address.
func TestAParentThatIsASovereignStillServesItsOwnParent(t *testing.T) {
	parent, jwk := newParentSigner(t)
	s, _, _ := newParentThatIsASovereign(t, jwk, sovself.ModeMothership)
	w := s.post(kubeconfigRoute, regionCall(t, "own", "region-b"), callToken(t, parent, parentCallFQDN, "handover-secondary-kubeconfig", time.Minute))
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", w.Code, w.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(s.root, "kubeconfigs", "own-region-b.yaml"))
	if err != nil || !strings.Contains(string(got), "https://10.0.0.9:6443") {
		t.Errorf("not the region's private address (%v):\n%s", err, got)
	}
}

package clusterscope

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// cache holds the clusters ids; the deployments children are children of this
// installation. No informer is started: only the names are read.
func cache(t *testing.T, children []string, ids ...string) *k8scache.Factory {
	t.Helper()
	cfg := k8scache.Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Registry: k8scache.NewRegistry()}
	for _, id := range ids {
		cfg.Clusters = append(cfg.Clusters, k8scache.ClusterRef{
			ID: id, DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), CoreClient: kfake.NewSimpleClientset(),
		})
	}
	f, err := k8scache.NewFactory(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.SetChildren(func() []string { return children })
	return f
}

func TestHas(t *testing.T) {
	s := Scope{Cache: cache(t, nil, "d1")}
	if !s.Has("d1") || s.Has("d2") || s.Has("") {
		t.Errorf("d1 %t, d2 %t, empty %t", s.Has("d1"), s.Has("d2"), s.Has(""))
	}
}

// A page of one deployment reads that deployment's clusters and no other's: on
// the parent installation by the id they begin with, on a Sovereign every
// cluster that is not a child's.
func TestDeploymentClusters(t *testing.T) {
	const own = "sovereign-t01.omani.works"
	for _, c := range []struct {
		name, fqdn string
		children   []string
		clusters   []string
		id         string
		want       []string
	}{
		{"parent: the regions of one deployment", "", nil, []string{"d1", "d1-r2", "d2", "d2-r2"}, "d1", []string{"d1", "d1-r2"}},
		{"parent: an id that begins alike is another deployment", "", nil, []string{"d1", "d10", "d10-r2"}, "d1", []string{"d1"}},
		{"parent: a cluster that has not arrived is still named", "", nil, []string{"d2"}, "d1", []string{"d1"}},
		{"Sovereign: the other region carries another name", "t01.omani.works", nil, []string{own, "d1-r2"}, own, []string{own, "d1-r2"}},
		{"Sovereign: a child's clusters are not its own", "t01.omani.works", []string{"c1"}, []string{own, "c1", "c1-r2"}, own, []string{own}},
		{"Sovereign: a child's page shows the child's", "t01.omani.works", []string{"c1"}, []string{own, "c1", "c1-r2"}, "c1", []string{"c1", "c1-r2"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", c.fqdn)
			if got := (Scope{Cache: cache(t, c.children, c.clusters...)}).DeploymentClusters(c.id); !slices.Equal(got, c.want) {
				t.Errorf("%v, want %v", got, c.want)
			}
		})
	}
	if got := (Scope{}).DeploymentClusters("d1"); !slices.Equal(got, []string{"d1"}) {
		t.Errorf("without a cache: %v", got)
	}
}

// The id of a URL becomes the Sovereign's own cluster on a Sovereign alone, and
// never for a cluster that is registered or a child's.
func TestResolve(t *testing.T) {
	const own = "sovereign-t01.omani.works"
	for _, c := range []struct {
		name, fqdn string
		children   []string
		clusters   []string
		id, want   string
	}{
		{"parent: an unknown id stays", "", nil, []string{"d2"}, "d1", "d1"},
		{"Sovereign: no cluster yet", "t01.omani.works", nil, nil, "d1", "d1"},
		{"Sovereign: a registered id stays", "t01.omani.works", nil, []string{own, "d1-r2"}, "d1-r2", "d1-r2"},
		{"Sovereign: its only cluster", "t01.omani.works", nil, []string{"local"}, "d1", "local"},
		{"Sovereign: the cluster it runs on, of several", "t01.omani.works", nil, []string{"d1-r2", own}, "d1", own},
		{"Sovereign: the first, when none has its name", "t01.omani.works", nil, []string{"d1-r3", "d1-r2"}, "d1", "d1-r2"},
		{"Sovereign: a child that has not arrived stays", "t01.omani.works", []string{"c1"}, []string{own}, "c1", "c1"},
		{"Sovereign: a child's cluster never stands in", "t01.omani.works", []string{"c1"}, []string{"c1", own}, "d1", own},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", c.fqdn)
			if got := (Scope{Cache: cache(t, c.children, c.clusters...)}).Resolve(c.id); got != c.want {
				t.Errorf("%q, want %q", got, c.want)
			}
		})
	}
	if got := Resolve(nil, "d1"); got != "d1" {
		t.Errorf("without a cache: %q", got)
	}
}

func TestUser(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Forwarded-User", "first")
	r.Header.Set("X-Other", "second")
	if got := (Scope{}).User(r); got != "first" {
		t.Errorf("without a header name: %q", got)
	}
	if got := (Scope{UserHeader: "X-Other"}).User(r); got != "second" {
		t.Errorf("with X-Other: %q", got)
	}
}

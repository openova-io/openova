package main

import (
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
)

// TestIntentClusterID: the stamped deployment id when the cache holds it, none when it does
// not; without a stamped id the chroot alias sovereign-<SOVEREIGN_FQDN> when the cache holds
// it, else the single cluster that is no other's "<id>-" child, else none.
func TestIntentClusterID(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			switch k {
			case "CATALYST_SELF_DEPLOYMENT_ID":
				return v
			case "SOVEREIGN_FQDN":
				return "t1.example.org"
			}
			return ""
		}
	}
	for _, c := range []struct {
		name, self string
		ids        []string
		want       string
	}{
		{"the stamped id", "dep1", []string{"dep1", "dep1-b", "other"}, "dep1"},
		{"a stamped id the cache lacks is none, not the root", "dep9", []string{"dep1", "dep1-b"}, ""},
		{"one cluster", "", []string{"sovereign-t1.example.org"}, "sovereign-t1.example.org"},
		{"the chroot alias beside the regions of a deployment id", "", []string{"dep1-b", "sovereign-t1.example.org", "dep1-c"}, "sovereign-t1.example.org"},
		{"the alias of another Sovereign is no alias", "", []string{"sovereign-t2.example.org", "dep1-b"}, ""},
		{"a stamped id wins over the alias", "dep1", []string{"sovereign-t1.example.org", "dep1"}, "dep1"},
		{"a primary and its regions", "", []string{"dep1", "dep1-b", "dep1-c"}, "dep1"},
		{"two unrelated clusters", "", []string{"dep1", "dep2"}, ""},
		{"no cluster", "", nil, ""},
	} {
		if got := intentClusterID(c.ids, env(c.self)); got != c.want {
			t.Errorf("%s: intentClusterID(%v) = %q, want %q", c.name, c.ids, got, c.want)
		}
	}
}

// TestIntentOnceKeepsNothingUntilTheCacheIsStarted: no factory yet is an error and is asked
// again on the next call; a factory without a cluster of this Sovereign is an error too.
func TestIntentOnceKeepsNothingUntilTheCacheIsStarted(t *testing.T) {
	var f *k8scache.Factory
	calls := 0
	o := &intentOnce{factory: func() *k8scache.Factory { calls++; return f }, getenv: func(k string) string { return map[string]string{"SOVEREIGN_FQDN": "t1.example.invalid"}[k] }}
	if _, err := o.get(); err == nil || !strings.Contains(err.Error(), "not started") {
		t.Fatalf("no factory: %v", err)
	}
	f, err := k8scache.NewFactory(k8scache.Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.get(); err == nil || !strings.Contains(err.Error(), "is this Sovereign's own") {
		t.Fatalf("a factory without clusters: %v", err)
	}
	if calls != 2 || o.deps != nil {
		t.Fatalf("factory asked %d times, kept %v", calls, o.deps)
	}
}

// TestIntentOnceOnAControlPlaneThatIsNoSovereign: only where both settings of a Sovereign are
// empty does the error say that there is no registry of keys (AIP-623); one of them alone is a fault.
func TestIntentOnceOnAControlPlaneThatIsNoSovereign(t *testing.T) {
	for _, tc := range []struct {
		bao, fqdn string
		none      bool
	}{{"", "", true}, {"", "t1.example.invalid", false}, {"http://openbao.openbao.svc:8200", "", false}} {
		env := map[string]string{"CATALYST_OPENBAO_ADDR": tc.bao, "SOVEREIGN_FQDN": tc.fqdn}
		o := &intentOnce{factory: func() *k8scache.Factory { return nil }, getenv: func(k string) string { return env[k] }}
		if _, err := o.get(); err == nil || errors.Is(err, modelkeys.ErrNoRegistry) != tc.none {
			t.Errorf("OpenBao %q, FQDN %q: %v; want no registry: %v", tc.bao, tc.fqdn, err, tc.none)
		}
	}
}

// TestIntentOnceBuildsOnce: with the cache started and the stamped id, the dependencies name
// that cluster and the Sovereign, and a later call returns them without asking the factory.
func TestIntentOnceBuildsOnce(t *testing.T) {
	f, _, _ := intentTestFactory(t)
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.gitea.svc:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.openbao.svc:8200",
		"SOVEREIGN_FQDN": "t1.example.invalid", "CATALYST_SELF_DEPLOYMENT_ID": "c2"}
	calls := 0
	o := &intentOnce{factory: func() *k8scache.Factory { calls++; return f }, getenv: func(k string) string { return env[k] }}
	for i := 0; i < 2; i++ {
		d, err := o.get()
		if err != nil || d.ClusterID != "c2" || d.FQDN != "t1.example.invalid" || d.Git == nil || d.Cache == nil {
			t.Fatalf("call %d: %+v, %v", i, d, err)
		}
	}
	if calls != 1 {
		t.Fatalf("factory asked %d times, want 1", calls)
	}
}

// TestIntentOnceRefusesAStampedIDTheCacheLacks: CATALYST_SELF_DEPLOYMENT_ID names a cluster the
// cache does not hold: an error that names it, nothing kept, and no other cluster taken instead.
func TestIntentOnceRefusesAStampedIDTheCacheLacks(t *testing.T) {
	f, _, _ := intentTestFactory(t)
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.gitea.svc:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.openbao.svc:8200",
		"SOVEREIGN_FQDN": "t1.example.invalid", "CATALYST_SELF_DEPLOYMENT_ID": "c9"}
	o := &intentOnce{factory: func() *k8scache.Factory { return f }, getenv: func(k string) string { return env[k] }}
	if d, err := o.get(); err == nil || !strings.Contains(err.Error(), `holds no cluster "c9"`) || d.Git != nil || o.deps != nil {
		t.Fatalf("a stamped id the cache lacks: %+v, %v, kept %v", d, err, o.deps)
	}
}

// TestIntentOnceNeverTakesAChildsCluster: on a Sovereign that is itself a parent the cache holds
// a child's cluster too; an intent is written for the parent's own one.
func TestIntentOnceNeverTakesAChildsCluster(t *testing.T) {
	f, _, _ := intentTestFactory(t)
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.gitea.svc:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.openbao.svc:8200",
		"SOVEREIGN_FQDN": "t1.example.invalid"}
	for child, own := range map[string]string{"c1": "c2", "c2": "c1"} {
		f.SetChildren(func() []string { return []string{child} })
		o := &intentOnce{factory: func() *k8scache.Factory { return f }, getenv: func(k string) string { return env[k] }}
		if d, err := o.get(); err != nil || d.ClusterID != own {
			t.Errorf("the child is %s: %q, %v; want %s", child, d.ClusterID, err, own)
		}
	}
}

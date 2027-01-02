package lifecycle

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

const okHost = "registry.sov.example.test"

// okCluster is a cluster that consumes its own registry and is set to the k3s
// runs, while its base inputs hold the k3s base ("" none).
func okCluster(runs, base string) *k8sfake.Clientset {
	inputs := `{"region":"r"}`
	if base != "" {
		inputs = `{"region":"r","k3s_version":"` + base + `"}`
	}
	cm := kvVariables("alpha")
	cm.Data["SOVEREIGN_CONSUME"], cm.Data[localRegistryKey], cm.Data[K3sVersionVariable] = "local", okHost, runs
	return k8sfake.NewSimpleClientset(cm,
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "catalyst-infra", Name: "sovereign-base-inputs"}, Data: map[string]string{inputsKey: inputs}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: registryNamespace, Name: defaultPullSecret}, Data: map[string][]byte{
			corev1.DockerConfigJsonKey: []byte(`{"auths":{"` + okHost + `":{"username":"robot$own","password":"OwnLogin0123"}}}`)}})
}

// okRegistry is OwnK3s over cs, whose registry holds the packages held, each
// "<repo>:<tag>", for its own login alone.
func okRegistry(cs kubernetes.Interface, held ...string) *OwnK3s {
	return &OwnK3s{Clients: kvClients(cs), present: func(_ context.Context, scheme, host, repo, tag string, login registryLogin) (bool, error) {
		if scheme != "https" || host != okHost || login.user != "robot$own" || login.password != "OwnLogin0123" {
			return false, errors.New("not the own registry with its login")
		}
		for _, h := range held {
			if h == repo+":"+tag {
				return true, nil
			}
		}
		return false, nil
	}}
}

// okAll holds both packages of each version.
func okAll(versions ...string) []string {
	out := []string{}
	for _, v := range versions {
		out = append(out, "node-artifacts/k3s:"+v, "node-artifacts/k3s-install:"+v)
	}
	return out
}

// okOrigin consumes its origin: nothing is asked.
func okOrigin() *OwnK3s {
	return &OwnK3s{Clients: kvClients(k8sfake.NewSimpleClientset(kvVariables("alpha")))}
}

func TestOwnK3sIsAskedBeforeAMachineNeedsIt(t *testing.T) {
	const old, next = "v1.35.10+k3s1", "v1.35.11+k3s1"
	oldTag, nextTag := strings.ReplaceAll(old, "+", "-"), strings.ReplaceAll(next, "+", "-")
	unread := okRegistry(okCluster(old, old))
	unread.present = func(context.Context, string, string, string, string, registryLogin) (bool, error) {
		return false, errors.New("no answer")
	}
	for name, c := range map[string]struct {
		o            *OwnK3s
		version      string
		status       int
		code, detail string
	}{
		"the version that runs":               {okRegistry(okCluster(old, old), okAll(oldTag)...), "", 0, "", ""},
		"a version the registry has":          {okRegistry(okCluster(old, old), okAll(nextTag)...), next, 0, "", ""},
		"a version it never got":              {okRegistry(okCluster(old, old), okAll(oldTag)...), next, 409, "k3s-not-copied", next},
		"the program without its installer":   {okRegistry(okCluster(old, old), "node-artifacts/k3s:"+nextTag), next, 409, "k3s-not-copied", "k3s-install"},
		"the version of new machines is gone": {okRegistry(okCluster(old, old)), "", 409, "k3s-not-copied", old},
		"the inputs lag behind an upgrade":    {okRegistry(okCluster(next, old), okAll(oldTag, nextTag)...), "", 409, "version-not-ready", next},
		"the inputs name no version":          {okRegistry(okCluster(old, ""), okAll(oldTag)...), "", 409, "version-not-ready", old},
		"the registry does not answer":        {unread, "", 502, "registry-unreadable", "no answer"},
		"the cluster does not answer":         {&OwnK3s{Clients: func() (kubernetes.Interface, error) { return nil, errors.New("no way") }}, "", 503, "cluster-unreachable", "no way"},
		"not wired":                           {nil, "", 503, "cluster-unreachable", ""},
		"before the hand-over":                {okOrigin(), next, 0, "", ""},
	} {
		f := c.o.refuseMissing(context.Background(), c.version)
		switch {
		case c.status == 0 && f != nil:
			t.Errorf("%s: refused: %+v", name, *f)
		case c.status != 0 && (f == nil || f.status != c.status || f.code != c.code || !strings.Contains(f.detail, c.detail)):
			t.Errorf("%s: %+v", name, f)
		case f != nil && strings.Contains(f.detail, "OwnLogin0123"):
			t.Errorf("%s: the answer holds the login", name)
		}
	}
}

// The registry of an added region begins empty; where the Sovereign has one in
// every region and no origin, the region is refused.
func TestARegionWhoseRegistryNothingFillsIsRefused(t *testing.T) {
	doc := func(consume, own string) *varsDoc {
		return &varsDoc{data: map[string]interface{}{"SOVEREIGN_CONSUME": consume, registryPerRegionKey: own}}
	}
	for name, c := range map[string]struct {
		docs    []*varsDoc
		refused bool
	}{
		"one registry":                       {[]*varsDoc{doc("local", "")}, false},
		"a registry per region, its origin":  {[]*varsDoc{doc("origin", "true")}, false},
		"a registry per region, independent": {[]*varsDoc{doc("local", "true"), doc("local", "true")}, true},
	} {
		f := ownRegistryFilled(c.docs)
		if (f != nil) != c.refused || f != nil && (f.status != http.StatusConflict || f.code != "region-registry-empty") {
			t.Errorf("%s: %+v", name, f)
		}
	}
	seed := nrSeed(t, nrSecondary)
	for _, region := range []string{nrPrimary, nrSecondary} {
		seed.setVar(t, region, "SOVEREIGN_CONSUME", "local", false)
		seed.setVar(t, region, registryPerRegionKey, "true", false)
	}
	g := nrWriter(t, seed)
	before := len(g.Commits())
	if rec := nrDo(t, nrNewRoute(g, nrReader(nrShared(), nil)), kkOwner, nrBody); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "region-registry-empty") || len(g.Commits()) != before {
		t.Errorf("the route: %d %s", rec.Code, rec.Body)
	}
}

// A version the registry never got changes nothing through any of the three
// routes, and a pool can still be made smaller.
func TestAMissingK3sStopsEveryRouteThatNeedsIt(t *testing.T) {
	gone := okRegistry(okCluster("v1.35.10+k3s1", "v1.35.10+k3s1"))

	g := kvWriter(t, bothHeld("v1.35.10+k3s1"))
	before := len(g.Commits())
	kv := kvRoute(g, kvClients(kvCluster(kvNodes("v1.35.10+k3s1"))), kvFollowers(kvRegionCluster(kvNodes("v1.35.10+k3s1"))))
	kv.K3s = gone
	if rec := kvServe(t, kv, kkOwner, kvBody("v1.35.11+k3s1")); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "k3s-not-copied") || len(g.Commits()) != before {
		t.Errorf("version: %d %s", rec.Code, rec.Body)
	}

	r := nrWriter(t, nrSeed(t, nrSecondary))
	before = len(r.Commits())
	nr := nrNewRoute(r, nrReader(nrShared(), nil))
	nr.K3s = gone
	if rec := nrDo(t, nr, kkOwner, nrBody); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "k3s-not-copied") || len(r.Commits()) != before {
		t.Errorf("region: %d %s", rec.Code, rec.Body)
	}

	p := plWriter(t)
	p.Put(FleetRepo, plPath("alpha", "batch"), plPool("batch", 2))
	c := plHuawei
	c.k3s = gone
	for body, want := range map[string]int{`{"replicas":3}`: http.StatusConflict, `{"replicas":1}`: http.StatusAccepted} {
		if rec := plServe(t, p, c, kkOwner, http.MethodPut, "/api/v1/sovereign/pools/alpha/batch", body); rec.Code != want {
			t.Errorf("pool %s: %d %s", body, rec.Code, rec.Body)
		}
	}
	if rec := plServe(t, p, c, kkOwner, http.MethodPut, "/api/v1/sovereign/pools/alpha/fresh", `{"replicas":0,"flavor":"m7n.xlarge.8"}`); rec.Code != http.StatusConflict {
		t.Errorf("a new pool: %d %s", rec.Code, rec.Body)
	}
}

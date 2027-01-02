package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

const kvNow = "v1.31.4+k3s1"

// kvSeed is the variables document of a region, naming its cluster by
// SOVEREIGN_REGION_KEY (the region id), with K3S_VERSION set to version, or
// without the key when version is "".
func kvSeed(region, version string) []byte {
	s := string(kkSeed(region)) + "  " + regionKeyName + ": " + region + "\n"
	if version != "" {
		s += "  K3S_VERSION: " + version + "\n"
	}
	return []byte(s)
}

// kvWriter seeds the regions alpha and beta with the versions of held.
func kvWriter(t *testing.T, held map[string]string) *fake.Writer {
	w := fake.New()
	t.Cleanup(w.Close)
	for _, region := range []string{"alpha", "beta"} {
		w.Put(FleetRepo, kkPath(region), kvSeed(region, held[region]))
	}
	return w
}

func kvNode(name, kubelet string, ready corev1.ConditionStatus) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	n.Status.NodeInfo.KubeletVersion = kubelet
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse}}
	if ready != "" {
		n.Status.Conditions = append(n.Status.Conditions, corev1.NodeCondition{Type: corev1.NodeReady, Status: ready})
	}
	return n
}

func kvNodes(kubelets ...string) []*corev1.Node {
	nodes := []*corev1.Node{}
	for i, v := range kubelets {
		nodes = append(nodes, kvNode("node-"+string(rune('a'+i)), v, corev1.ConditionTrue))
	}
	return nodes
}

// kvKubeconfig is the kubeconfig of region beta's cluster the Secret
// cutover-secondary-kubeconfigs holds.
const kvKubeconfig = "kubeconfig of beta"

// kvRegionCluster is a cluster of one region: only its nodes.
func kvRegionCluster(nodes []*corev1.Node) *k8sfake.Clientset {
	objs := []runtime.Object{}
	for _, n := range nodes {
		objs = append(objs, n)
	}
	return k8sfake.NewSimpleClientset(objs...)
}

// kvVariables is the ConfigMap the API's own cluster substitutes from,
// naming its region by key.
func kvVariables(key string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: registryNamespace, Name: regionVariablesName}, Data: map[string]string{regionKeyName: key}}
}

// kvKubeconfigs is the Secret of the follower kubeconfigs in namespace ns.
func kvKubeconfigs(ns string, data map[string]string) *corev1.Secret {
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: secondaryKubeconfigs}, Data: map[string][]byte{}}
	for k, v := range data {
		s.Data[k] = []byte(v)
	}
	return s
}

// kvCluster is the cluster of region alpha the API runs in: its nodes, the
// ConfigMap naming alpha, and the kubeconfig of region beta.
func kvCluster(nodes []*corev1.Node) *k8sfake.Clientset {
	cs := kvRegionCluster(nodes)
	_ = cs.Tracker().Add(kvVariables("alpha"))
	_ = cs.Tracker().Add(kvKubeconfigs(defaultCutoverNS, map[string]string{"beta.yaml": kvKubeconfig}))
	return cs
}

func kvClients(cs kubernetes.Interface) func() (kubernetes.Interface, error) {
	return func() (kubernetes.Interface, error) { return cs, nil }
}

// kvFollowers builds the client of beta's kubeconfig: cs.
func kvFollowers(cs kubernetes.Interface) func([]byte) (kubernetes.Interface, error) {
	return func(kubeconfig []byte) (kubernetes.Interface, error) {
		if string(kubeconfig) != kvKubeconfig {
			return nil, fmt.Errorf("kubeconfig %q is not beta's", kubeconfig)
		}
		return cs, nil
	}
}

// kvRoute is the route with the cluster of clients as the API's own and
// followers building the other regions' clusters.
func kvRoute(g gitwrite.Writer, clients func() (kubernetes.Interface, error), followers func([]byte) (kubernetes.Interface, error)) *KubernetesVersionRoute {
	return &KubernetesVersionRoute{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Git: g, FQDN: kkFQDN, Clients: clients, FollowerClients: followers, K3s: okOrigin()}
}

func kvServe(t *testing.T, route *KubernetesVersionRoute, claims *auth.Claims, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/sovereign/kubernetes/version", strings.NewReader(body))
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	route.Put(rec, req)
	return rec
}

// kvPut serves a request where region beta's cluster has the same nodes as
// the API's own cluster of region alpha.
func kvPut(t *testing.T, g gitwrite.Writer, claims *auth.Claims, clients func() (kubernetes.Interface, error), body string) *httptest.ResponseRecorder {
	t.Helper()
	var followers func([]byte) (kubernetes.Interface, error)
	if clients != nil {
		followers = func(kubeconfig []byte) (kubernetes.Interface, error) {
			cs, err := clients()
			if err != nil {
				return nil, err
			}
			return kvFollowers(cs)(kubeconfig)
		}
	}
	return kvServe(t, kvRoute(g, clients, followers), claims, body)
}

func kvBody(version string) string { return `{"version":"` + version + `"}` }

func bothHeld(v string) map[string]string { return map[string]string{"alpha": v, "beta": v} }

func TestKubernetesVersionCommitsEveryRegion(t *testing.T) {
	w := kvWriter(t, bothHeld(kvNow))
	cs := kvCluster(kvNodes(kvNow, kvNow))
	beta := kvRegionCluster(kvNodes(kvNow))
	rec := kvServe(t, kvRoute(w, kvClients(cs), kvFollowers(beta)), kkOwner, kvBody("v1.32.0+k3s1"))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	commits := w.Commits()
	if len(commits) != 1 {
		t.Fatalf("%d commits, want 1", len(commits))
	}
	c := commits[0]
	if want := []string{kkPath("alpha"), kkPath("beta")}; !reflect.DeepEqual(c.Paths, want) {
		t.Fatalf("commit paths %v, want %v", c.Paths, want)
	}
	if c.Author.Email != "owner@example.test" || !strings.HasPrefix(c.Message, "kubernetes: set K3S_VERSION to v1.32.0+k3s1\n") || !strings.HasSuffix(c.Message, "\nRequested-Via: api") {
		t.Fatalf("author %v, message %q", c.Author, c.Message)
	}
	var resp struct {
		Commit string   `json:"commit"`
		Paths  []string `json:"paths"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Commit != c.SHA || !reflect.DeepEqual(resp.Paths, c.Paths) {
		t.Fatalf("response %s (%v), want commit %s and paths %v", rec.Body, err, c.SHA, c.Paths)
	}
	for _, region := range []string{"alpha", "beta"} {
		data, changeID := kkData(t, w, region)
		if want := map[string]string{"MODEL_X": "false", "SOVEREIGN_REGION_ID": region, regionKeyName: region, "K3S_VERSION": "v1.32.0+k3s1"}; !reflect.DeepEqual(data, want) {
			t.Fatalf("%s data %v, want %v", region, data, want)
		}
		if changeID == "seed" || !strings.Contains(c.Message, "\nChange-Id: "+changeID+"\n") {
			t.Fatalf("%s change-id %q is not the Change-Id of the commit:\n%s", region, changeID, c.Message)
		}
	}
	// The route only reads the clusters, and lists the nodes of both regions:
	// alpha's in its own cluster, beta's through beta's kubeconfig.
	for name, cluster := range map[string]*k8sfake.Clientset{"alpha": cs, "beta": beta} {
		listed := false
		for _, a := range cluster.Actions() {
			if a.GetVerb() != "get" && a.GetVerb() != "list" {
				t.Fatalf("the route called %s %s on the cluster of %s", a.GetVerb(), a.GetResource().Resource, name)
			}
			listed = listed || (a.GetVerb() == "list" && a.GetResource().Resource == "nodes")
		}
		if !listed {
			t.Fatalf("the nodes of region %s were not listed", name)
		}
	}
}

// Every allowed upgrade is committed, in each combination of the versions the
// nodes run and the documents hold.
func TestKubernetesVersionAllowed(t *testing.T) {
	cases := []struct {
		name    string
		nodes   []string
		held    map[string]string
		version string
	}{
		{"next minor", []string{kvNow, kvNow}, bothHeld(kvNow), "v1.32.0+k3s1"},
		{"patch", []string{kvNow}, bothHeld(kvNow), "v1.31.5+k3s1"},
		{"k3s revision", []string{kvNow}, bothHeld(kvNow), "v1.31.4+k3s2"},
		{"first set", []string{kvNow}, nil, "v1.32.0+k3s1"},
		{"minor compared as a number", []string{"v1.9.5+k3s1"}, nil, "v1.10.0+k3s1"},
		{"mid-upgrade, same minor", []string{"v1.30.9+k3s1", kvNow}, bothHeld(kvNow), "v1.31.6+k3s1"},
		{"one region ahead", []string{kvNow}, map[string]string{"alpha": kvNow, "beta": "v1.32.0+k3s1"}, "v1.32.0+k3s1"},
		{"empty value is unset", []string{kvNow}, map[string]string{"alpha": `""`}, "v1.32.0+k3s1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := kvWriter(t, tc.held)
			rec := kvPut(t, w, kkOwner, kvClients(kvCluster(kvNodes(tc.nodes...))), kvBody(tc.version))
			if rec.Code != http.StatusAccepted || len(w.Commits()) != 1 {
				t.Fatalf("status %d body %s, %d commits; want 202 and one commit", rec.Code, rec.Body, len(w.Commits()))
			}
			for _, region := range []string{"alpha", "beta"} {
				if data, _ := kkData(t, w, region); data["K3S_VERSION"] != tc.version {
					t.Fatalf("%s K3S_VERSION %q, want %q", region, data["K3S_VERSION"], tc.version)
				}
			}
		})
	}
	// The Secret of the follower kubeconfigs is read in the namespace the route
	// is given (CATALYST_CUTOVER_NAMESPACE).
	t.Run("kubeconfig in another namespace", func(t *testing.T) {
		w := kvWriter(t, bothHeld(kvNow))
		cs := kvRegionCluster(kvNodes(kvNow))
		_ = cs.Tracker().Add(kvVariables("alpha"))
		_ = cs.Tracker().Add(kvKubeconfigs("cutover", map[string]string{"beta.yaml": kvKubeconfig}))
		route := kvRoute(w, kvClients(cs), kvFollowers(kvRegionCluster(kvNodes(kvNow))))
		route.Namespace = "cutover"
		if rec := kvServe(t, route, kkOwner, kvBody("v1.32.0+k3s1")); rec.Code != http.StatusAccepted || len(w.Commits()) != 1 {
			t.Fatalf("status %d body %s, %d commits; want 202 and one commit", rec.Code, rec.Body, len(w.Commits()))
		}
	})
}

// Every refusal answers its code and error, and commits nothing.
func TestKubernetesVersionRefusals(t *testing.T) {
	admin := &auth.Claims{Email: "admin@example.test", Tier: "admin"}
	listFails := kvCluster(kvNodes(kvNow))
	listFails.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver down")
	})
	std := kvClients(kvCluster(kvNodes(kvNow, kvNow)))
	cases := []struct {
		name           string
		claims         *auth.Claims
		clients        func() (kubernetes.Interface, error)
		held           map[string]string
		body           string
		code           int
		errCode, field string
	}{
		{"no session", nil, std, bothHeld(kvNow), kvBody("v1.32.0+k3s1"), 403, "forbidden", ""},
		{"tier admin", admin, std, bothHeld(kvNow), kvBody("v1.32.0+k3s1"), 403, "forbidden", ""},
		{"unknown field", kkOwner, std, bothHeld(kvNow), `{"version":"v1.32.0+k3s1","regions":["alpha"]}`, 400, "bad-body", ""},
		{"not JSON", kkOwner, std, bothHeld(kvNow), `v1.32.0+k3s1`, 400, "bad-body", ""},
		{"no version", kkOwner, std, bothHeld(kvNow), `{}`, 400, "bad-version", "version"},
		{"no leading v", kkOwner, std, bothHeld(kvNow), kvBody("1.32.0+k3s1"), 400, "bad-version", "version"},
		{"no k3s revision", kkOwner, std, bothHeld(kvNow), kvBody("v1.32.0"), 400, "bad-version", "version"},
		{"no patch", kkOwner, std, bothHeld(kvNow), kvBody("v1.32+k3s1"), 400, "bad-version", "version"},
		{"rke2 release", kkOwner, std, bothHeld(kvNow), kvBody("v1.32.0+rke2r1"), 400, "bad-version", "version"},
		{"trailing text", kkOwner, std, bothHeld(kvNow), kvBody("v1.32.0+k3s1-rc1"), 400, "bad-version", "version"},
		{"number above 32 bits", kkOwner, std, bothHeld(kvNow), kvBody("v1.4294967296.0+k3s1"), 400, "bad-version", "version"},
		{"longer than 40 characters", kkOwner, std, bothHeld(kvNow), kvBody("v1.32.0+k3s" + strings.Repeat("0", 30) + "1"), 400, "bad-version", "version"},
		{"older patch than a node", kkOwner, std, bothHeld(kvNow), kvBody("v1.31.3+k3s1"), 409, "version-older", "version"},
		{"older k3s revision than a node", kkOwner, std, bothHeld(kvNow), kvBody("v1.31.4+k3s0"), 409, "version-older", "version"},
		{"older minor compared as a number", kkOwner, kvClients(kvCluster(kvNodes("v1.10.0+k3s1"))), nil, kvBody("v1.9.9+k3s1"), 409, "version-older", "version"},
		{"older than a document not yet applied", kkOwner, std, bothHeld("v1.32.0+k3s1"), kvBody("v1.31.9+k3s1"), 409, "version-older", "version"},
		{"older than one region's document", kkOwner, std, map[string]string{"alpha": kvNow, "beta": "v1.32.0+k3s1"}, kvBody("v1.31.9+k3s1"), 409, "version-older", "version"},
		{"two minors", kkOwner, std, bothHeld(kvNow), kvBody("v1.33.0+k3s1"), 409, "minor-skip", "version"},
		{"two minors above a lagging node", kkOwner, kvClients(kvCluster(kvNodes("v1.30.9+k3s1", kvNow))), bothHeld(kvNow), kvBody("v1.32.0+k3s1"), 409, "minor-skip", "version"},
		{"two minors above a region's document", kkOwner, std, map[string]string{"alpha": "v1.30.0+k3s1"}, kvBody("v1.32.0+k3s1"), 409, "minor-skip", "version"},
		{"major version", kkOwner, std, bothHeld(kvNow), kvBody("v2.0.0+k3s1"), 409, "major-change", "version"},
		{"node not Ready", kkOwner, kvClients(kvCluster([]*corev1.Node{kvNode("a", kvNow, corev1.ConditionTrue), kvNode("b", kvNow, corev1.ConditionFalse)})), bothHeld(kvNow), kvBody("v1.32.0+k3s1"), 409, "node-not-ready", ""},
		{"node Ready unknown", kkOwner, kvClients(kvCluster([]*corev1.Node{kvNode("a", kvNow, corev1.ConditionUnknown)})), bothHeld(kvNow), kvBody("v1.32.0+k3s1"), 409, "node-not-ready", ""},
		{"node without a Ready condition", kkOwner, kvClients(kvCluster([]*corev1.Node{kvNode("a", kvNow, "")})), bothHeld(kvNow), kvBody("v1.32.0+k3s1"), 409, "node-not-ready", ""},
		{"node not k3s", kkOwner, kvClients(kvCluster(kvNodes(kvNow, "v1.31.4"))), bothHeld(kvNow), kvBody("v1.32.0+k3s1"), 409, "node-not-k3s", ""},
		{"no node", kkOwner, kvClients(kvCluster(nil)), bothHeld(kvNow), kvBody("v1.32.0+k3s1"), 503, "nodes-unknown", ""},
		{"nodes not listed", kkOwner, kvClients(listFails), bothHeld(kvNow), kvBody("v1.32.0+k3s1"), 503, "cluster-unreachable", ""},
		{"no client", kkOwner, func() (kubernetes.Interface, error) { return nil, errors.New("no in-cluster config") }, bothHeld(kvNow), kvBody("v1.32.0+k3s1"), 503, "cluster-unreachable", ""},
		{"client not configured", kkOwner, nil, bothHeld(kvNow), kvBody("v1.32.0+k3s1"), 503, "cluster-unreachable", ""},
		{"document holds no release", kkOwner, std, map[string]string{"alpha": kvNow, "beta": "latest"}, kvBody("v1.32.0+k3s1"), 409, "bad-document", ""},
		{"document holds a number", kkOwner, std, map[string]string{"alpha": "7"}, kvBody("v1.32.0+k3s1"), 409, "bad-document", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := kvWriter(t, tc.held)
			rec := kvPut(t, w, tc.claims, tc.clients, tc.body)
			var got map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			if rec.Code != tc.code || got["error"] != tc.errCode || got["field"] != tc.field {
				t.Fatalf("status %d body %s, want %d error %q field %q", rec.Code, rec.Body, tc.code, tc.errCode, tc.field)
			}
			if c := w.Commits(); len(c) != 0 {
				t.Fatalf("%d commits after a refusal", len(c))
			}
			for _, region := range []string{"alpha", "beta"} {
				if got := kkRaw(t, w, region); got != string(kvSeed(region, tc.held[region])) {
					t.Fatalf("%s changed after a refusal:\n%s", region, got)
				}
			}
		})
	}

	// Region beta runs in a cluster of its own, read through its kubeconfig:
	// its nodes are judged as alpha's are, and a cluster or document that names
	// no readable nodes refuses. own is the API's cluster of region alpha.
	betaDown := kvRegionCluster(kvNodes(kvNow))
	betaDown.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("beta apiserver down")
	})
	secretFails := kvCluster(kvNodes(kvNow))
	secretFails.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("secrets forbidden")
	})
	ownWith := func(objs ...runtime.Object) *k8sfake.Clientset {
		cs := kvRegionCluster(kvNodes(kvNow))
		for _, o := range objs {
			_ = cs.Tracker().Add(o)
		}
		return cs
	}
	builderFails := func([]byte) (kubernetes.Interface, error) { return nil, errors.New("no server in the kubeconfig") }
	notYAML := []byte("data: [\n")
	notVariables := []byte(strings.Replace(string(kvSeed("beta", "")), "name: sovereign-variables", "name: other", 1))
	noKey := kkSeed("beta")
	regionCases := []struct {
		name      string
		own       *k8sfake.Clientset
		followers func([]byte) (kubernetes.Interface, error)
		held      map[string]string
		beta      []byte // beta's document when not kvSeed
		version   string
		code      int
		errCode   string
		detail    string
	}{
		// The case of the review: the primary and both documents at v1.32, a
		// follower still at v1.31; v1.33 would skip a minor there.
		{"follower lags a minor", kvCluster(kvNodes("v1.32.0+k3s1")), kvFollowers(kvRegionCluster(kvNodes(kvNow))), bothHeld("v1.32.0+k3s1"), nil, "v1.33.0+k3s1", 409, "minor-skip", "region beta node node-a"},
		{"follower node newer", kvCluster(kvNodes(kvNow)), kvFollowers(kvRegionCluster(kvNodes("v1.31.6+k3s1"))), bothHeld(kvNow), nil, "v1.31.5+k3s1", 409, "version-older", "region beta node node-a"},
		{"follower node not Ready", kvCluster(kvNodes(kvNow)), kvFollowers(kvRegionCluster([]*corev1.Node{kvNode("b1", kvNow, corev1.ConditionTrue), kvNode("b2", kvNow, corev1.ConditionFalse)})), bothHeld(kvNow), nil, "v1.32.0+k3s1", 409, "node-not-ready", "region beta: node b2 is not Ready"},
		{"follower node not k3s", kvCluster(kvNodes(kvNow)), kvFollowers(kvRegionCluster(kvNodes("v1.31.4"))), bothHeld(kvNow), nil, "v1.32.0+k3s1", 409, "node-not-k3s", "region beta: node node-a"},
		{"follower nodes not listed", kvCluster(kvNodes(kvNow)), kvFollowers(betaDown), bothHeld(kvNow), nil, "v1.32.0+k3s1", 503, "cluster-unreachable", "region beta: list the nodes: beta apiserver down"},
		{"follower has no node", kvCluster(kvNodes(kvNow)), kvFollowers(kvRegionCluster(nil)), bothHeld(kvNow), nil, "v1.32.0+k3s1", 503, "nodes-unknown", "region beta: the cluster answered no node"},
		{"follower kubeconfig does not build", kvCluster(kvNodes(kvNow)), builderFails, bothHeld(kvNow), nil, "v1.32.0+k3s1", 503, "follower-kubeconfig-missing", "no server in the kubeconfig"},
		{"no Secret of the kubeconfigs", ownWith(kvVariables("alpha")), kvFollowers(kvRegionCluster(kvNodes(kvNow))), bothHeld(kvNow), nil, "v1.32.0+k3s1", 503, "follower-kubeconfig-missing", "holds no kubeconfig beta.yaml"},
		{"no kubeconfig of the region", ownWith(kvVariables("alpha"), kvKubeconfigs(defaultCutoverNS, map[string]string{"gamma.yaml": kvKubeconfig})), kvFollowers(kvRegionCluster(kvNodes(kvNow))), bothHeld(kvNow), nil, "v1.32.0+k3s1", 503, "follower-kubeconfig-missing", "holds no kubeconfig beta.yaml"},
		{"Secret not readable", secretFails, kvFollowers(kvRegionCluster(kvNodes(kvNow))), bothHeld(kvNow), nil, "v1.32.0+k3s1", 503, "cluster-unreachable", "secrets forbidden"},
		{"own region not named", ownWith(kvKubeconfigs(defaultCutoverNS, map[string]string{"beta.yaml": kvKubeconfig})), kvFollowers(kvRegionCluster(kvNodes(kvNow))), bothHeld(kvNow), nil, "v1.32.0+k3s1", 503, "region-unknown", "read the ConfigMap flux-system/sovereign-variables"},
		{"own region key empty", ownWith(kvVariables(" "), kvKubeconfigs(defaultCutoverNS, map[string]string{"beta.yaml": kvKubeconfig})), kvFollowers(kvRegionCluster(kvNodes(kvNow))), bothHeld(kvNow), nil, "v1.32.0+k3s1", 503, "region-unknown", "names no SOVEREIGN_REGION_KEY"},
		{"no document names the own region", ownWith(kvVariables("gamma"), kvKubeconfigs(defaultCutoverNS, map[string]string{"alpha.yaml": kvKubeconfig, "beta.yaml": kvKubeconfig})), kvFollowers(kvRegionCluster(kvNodes(kvNow))), bothHeld(kvNow), nil, "v1.32.0+k3s1", 409, "region-unknown", "SOVEREIGN_REGION_KEY gamma"},
		{"document names no region key", kvCluster(kvNodes(kvNow)), kvFollowers(kvRegionCluster(kvNodes(kvNow))), nil, noKey, "v1.32.0+k3s1", 409, "bad-document", "holds no SOVEREIGN_REGION_KEY"},
		{"document not YAML", kvCluster(kvNodes(kvNow)), kvFollowers(kvRegionCluster(kvNodes(kvNow))), nil, notYAML, "v1.32.0+k3s1", 409, "bad-document", "not YAML of a ConfigMap"},
		{"document not the variables", kvCluster(kvNodes(kvNow)), kvFollowers(kvRegionCluster(kvNodes(kvNow))), nil, notVariables, "v1.32.0+k3s1", 409, "bad-document", "not the ConfigMap sovereign-variables"},
		{"document holds no release names the value", kvCluster(kvNodes(kvNow)), kvFollowers(kvRegionCluster(kvNodes(kvNow))), map[string]string{"beta": "latest"}, nil, "v1.32.0+k3s1", 409, "bad-document", `K3S_VERSION "latest" is not a k3s release`},
	}
	for _, tc := range regionCases {
		t.Run("regions/"+tc.name, func(t *testing.T) {
			w := kvWriter(t, tc.held)
			want := map[string]string{"alpha": string(kvSeed("alpha", tc.held["alpha"])), "beta": string(kvSeed("beta", tc.held["beta"]))}
			if tc.beta != nil {
				w.Put(FleetRepo, kkPath("beta"), tc.beta)
				want["beta"] = string(tc.beta)
			}
			rec := kvServe(t, kvRoute(w, kvClients(tc.own), tc.followers), kkOwner, kvBody(tc.version))
			var got map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			if rec.Code != tc.code || got["error"] != tc.errCode || !strings.Contains(got["detail"], tc.detail) {
				t.Fatalf("status %d body %s, want %d error %q with %q in the detail", rec.Code, rec.Body, tc.code, tc.errCode, tc.detail)
			}
			if c := w.Commits(); len(c) != 0 {
				t.Fatalf("%d commits after a refusal", len(c))
			}
			for _, region := range []string{"alpha", "beta"} {
				if got := kkRaw(t, w, region); got != want[region] {
					t.Fatalf("%s changed after a refusal:\n%s", region, got)
				}
			}
		})
	}
}

// A version every document already holds commits nothing and answers the head
// that holds it and the paths that were read.
func TestKubernetesVersionSameVersionMakesNoCommit(t *testing.T) {
	var resp struct {
		Commit string   `json:"commit"`
		Paths  []string `json:"paths"`
	}
	paths := []string{kkPath("alpha"), kkPath("beta")}
	w := kvWriter(t, bothHeld(kvNow))
	rec := kvPut(t, w, kkOwner, kvClients(kvCluster(kvNodes(kvNow))), kvBody(kvNow))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	if c := w.Commits(); len(c) != 0 {
		t.Fatalf("%d commits for a version already held", len(c))
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Commit == "" || !reflect.DeepEqual(resp.Paths, paths) {
		t.Fatalf("response %s (%v), want the head and paths %v", rec.Body, err, paths)
	}
	// Sent again after a commit, the same version answers that commit.
	set := kvPut(t, w, kkOwner, kvClients(kvCluster(kvNodes(kvNow))), kvBody("v1.32.0+k3s1"))
	if set.Code != http.StatusAccepted || len(w.Commits()) != 1 {
		t.Fatalf("status %d body %s, %d commits; want 202 and one commit", set.Code, set.Body, len(w.Commits()))
	}
	again := kvPut(t, w, kkOwner, kvClients(kvCluster(kvNodes(kvNow))), kvBody("v1.32.0+k3s1"))
	if again.Code != http.StatusAccepted || len(w.Commits()) != 1 {
		t.Fatalf("status %d body %s, %d commits; want 202 and still one commit", again.Code, again.Body, len(w.Commits()))
	}
	if err := json.Unmarshal(again.Body.Bytes(), &resp); err != nil || resp.Commit != w.Commits()[0].SHA || !reflect.DeepEqual(resp.Paths, paths) {
		t.Fatalf("response %s (%v), want commit %s and paths %v", again.Body, err, w.Commits()[0].SHA, paths)
	}
}

func TestKubernetesVersionRegionNotSeeded(t *testing.T) {
	w := kvWriter(t, bothHeld(kvNow))
	w.Put(FleetRepo, "clusters/"+kkFQDN+"/regions/gamma/platform/policy/mode.yaml", []byte("kind: ConfigMap\n"))
	rec := kvPut(t, w, kkOwner, kvClients(kvCluster(kvNodes(kvNow))), kvBody("v1.32.0+k3s1"))
	if !strings.Contains(rec.Body.String(), `"region-not-seeded"`) || rec.Code != http.StatusConflict || len(w.Commits()) != 0 {
		t.Fatalf("status %d body %s, %d commits; want 409 region-not-seeded and no commit", rec.Code, rec.Body, len(w.Commits()))
	}
}

func TestKubernetesVersionNoRegion(t *testing.T) {
	w := fake.New()
	t.Cleanup(w.Close)
	rec := kvPut(t, w, kkOwner, kvClients(kvCluster(kvNodes(kvNow))), kvBody("v1.32.0+k3s1"))
	if !strings.Contains(rec.Body.String(), `"no-region"`) || rec.Code != http.StatusConflict || len(w.Commits()) != 0 {
		t.Fatalf("status %d body %s, %d commits; want 409 no-region and no commit", rec.Code, rec.Body, len(w.Commits()))
	}
}

// A file another writer changes between the read and the commit refuses the
// request and keeps the other writer's value.
func TestKubernetesVersionHeadMoved(t *testing.T) {
	w := kvWriter(t, nil)
	rec := kvPut(t, movingWriter{w}, kkOwner, kvClients(kvCluster(kvNodes(kvNow))), kvBody("v1.32.0+k3s1"))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"head-moved"`) || len(w.Commits()) != 0 {
		t.Fatalf("status %d body %s, %d commits; want 409 head-moved and no commit", rec.Code, rec.Body, len(w.Commits()))
	}
	if data, _ := kkData(t, w, "alpha"); data["MODEL_X"] != "moved" || data["K3S_VERSION"] != "" {
		t.Fatalf("alpha data %v, want the other writer's document", data)
	}
}

// kvReadFails answers every Read with err.
type kvReadFails struct {
	*fake.Writer
	err error
}

func (r kvReadFails) Read(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]byte, string, error) {
	return nil, "", r.err
}

// kvCommitFails answers every Commit with err.
type kvCommitFails struct {
	*fake.Writer
	err error
}

func (c kvCommitFails) Commit(context.Context, gitwrite.Change) (gitwrite.Result, error) {
	return gitwrite.Result{}, c.err
}

// The repository not configured or not answering, at each call: the regions,
// a document and the commit. Unreachable is 503, any other failure 500.
func TestKubernetesVersionGitUnreachable(t *testing.T) {
	cases := map[string]struct {
		g       func(*fake.Writer) gitwrite.Writer
		code    int
		errCode string
	}{
		"not configured":         {func(*fake.Writer) gitwrite.Writer { return nil }, 503, "git-not-configured"},
		"regions unreachable":    {func(*fake.Writer) gitwrite.Writer { return downWriter{} }, 503, "git-unavailable"},
		"document unreachable":   {func(w *fake.Writer) gitwrite.Writer { return kvReadFails{w, gitwrite.ErrUnavailable} }, 503, "git-unavailable"},
		"document read fails":    {func(w *fake.Writer) gitwrite.Writer { return kvReadFails{w, errors.New("blob corrupt")} }, 500, "git-failed"},
		"commit unreachable":     {func(w *fake.Writer) gitwrite.Writer { return kvCommitFails{w, gitwrite.ErrUnavailable} }, 503, "git-unavailable"},
		"commit fails otherwise": {func(w *fake.Writer) gitwrite.Writer { return kvCommitFails{w, errors.New("tree rejected")} }, 500, "git-failed"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := kvWriter(t, bothHeld(kvNow))
			rec := kvPut(t, tc.g(w), kkOwner, kvClients(kvCluster(kvNodes(kvNow))), kvBody("v1.32.0+k3s1"))
			var got map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			if rec.Code != tc.code || got["error"] != tc.errCode {
				t.Fatalf("status %d body %s, want %d %s", rec.Code, rec.Body, tc.code, tc.errCode)
			}
			if c := w.Commits(); len(c) != 0 {
				t.Fatalf("%d commits", len(c))
			}
		})
	}
}

// A cluster that cannot be read is answered 503 with the cause in the detail,
// so that the sovereign-admin sees why the versions that run are unknown.
func TestKubernetesVersionClusterUnreachableNamesTheCause(t *testing.T) {
	listFails := kvCluster(kvNodes(kvNow))
	listFails.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver down")
	})
	noVariables := kvRegionCluster(kvNodes(kvNow))
	noKubeconfigs := kvRegionCluster(kvNodes(kvNow))
	_ = noKubeconfigs.Tracker().Add(kvVariables("alpha"))
	cases := map[string]struct {
		clients func() (kubernetes.Interface, error)
		cause   string
	}{
		"list fails":         {kvClients(listFails), "region alpha: list the nodes: apiserver down"},
		"client fails":       {func() (kubernetes.Interface, error) { return nil, errors.New("no in-cluster config") }, "no in-cluster config"},
		"no client":          {nil, "no cluster client is configured"},
		"no node listed":     {kvClients(kvCluster(nil)), "region alpha: the cluster answered no node"},
		"own region unknown": {kvClients(noVariables), "so which region's nodes this cluster holds is not known"},
		"no kubeconfig":      {kvClients(noKubeconfigs), "region beta: the Secret catalyst/cutover-secondary-kubeconfigs holds no kubeconfig beta.yaml"},
	}
	for name, tc := range cases {
		rec := kvPut(t, kvWriter(t, bothHeld(kvNow)), kkOwner, tc.clients, kvBody("v1.32.0+k3s1"))
		var got map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(got["detail"], tc.cause) {
			t.Fatalf("%s: status %d body %s, want 503 with %q in the detail", name, rec.Code, rec.Body, tc.cause)
		}
	}
}

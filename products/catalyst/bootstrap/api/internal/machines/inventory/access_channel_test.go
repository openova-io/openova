package inventory

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// upgrader follows the system-upgrade-controller v0.21.0 for one Plan with spec.channel and
// the annotation upgrade.cattle.io/digest: spec.upgrade.image. It asks the channel, takes the
// last path element of a redirect as the version, keeps the version it has when the channel
// fails, and starts a Job on every node that is not labelled with the digest of version and
// image. A Job reads the ConfigMap when it runs, as the container's configMapKeyRef does.
type upgrader struct {
	t       *testing.T
	name    string // the ConfigMap a Job reads, and its key
	key     string
	channel string
	image   string
	c       client.Client
	version string
	done    map[string]string // node: digest of the last Job
	trusts  map[string]string // node: the key its last Job read
}

func (u *upgrader) poll() (jobs int) {
	u.t.Helper()
	h := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := h.Get(u.channel)
	if err != nil {
		u.t.Fatal(err)
	}
	_ = resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusFound:
		to, err := resp.Location()
		if err != nil {
			u.t.Fatal(err)
		}
		u.version = path.Base(to.Path)
	case resp.StatusCode/200 == 1: // the controller's own test: 200 to 399
		u.version = path.Base(u.channel)
	}
	if u.version == "" {
		return 0
	}
	if bad := validation.IsValidLabelValue(u.version); len(bad) > 0 {
		u.t.Fatalf("the version %q is no label value: %v", u.version, bad)
	}
	digest := fmt.Sprintf("%x", sha256.Sum224([]byte(u.version+u.image)))
	for node, last := range u.done {
		if last == digest {
			continue
		}
		cm := &corev1.ConfigMap{}
		if err := u.c.Get(context.Background(), client.ObjectKey{Namespace: AccessNamespace, Name: u.name}, cm); err != nil {
			u.t.Fatal(err)
		}
		u.done[node], u.trusts[node] = digest, cm.Data[u.key]
		jobs++
	}
	return jobs
}

// The key arrives after the Plan, stays, is lost for a moment, changes, and the image's pin
// moves: the nodes run once for each key and each pin, and hold the key that is published.
func TestAccessChannelRunsEveryNodeForEachKey(t *testing.T) {
	ctx := context.Background()
	key := ""
	bao := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if key == "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(key))
	}))
	defer bao.Close()
	c := accessClient(t, interceptor.Funcs{})
	p := &AccessPublisher{Client: c, Reader: c, OpenBao: bao.URL, HTTP: bao.Client()}
	srv := httptest.NewServer(&AccessChannel{Reader: c})
	defer srv.Close()
	u := &upgrader{t: t, name: AccessConfigMap, key: AccessKey, c: c, channel: srv.URL + AccessChannelPath, image: "sovereign-ops:a",
		done: map[string]string{"node-1": "", "node-2": ""}, trusts: map[string]string{}}

	_ = p.Publish(ctx) // no key yet
	if n := u.poll(); n != 0 || u.version != "" {
		t.Fatalf("%d Jobs with version %q before a key is published", n, u.version)
	}

	for _, step := range []struct {
		name  string
		seed  byte
		image string
		jobs  int
	}{
		{"the key arrives", 1, "sovereign-ops:a", 2},
		{"the same key", 1, "sovereign-ops:a", 0},
		{"the store does not answer", 0, "sovereign-ops:a", 0},
		{"the key changes", 2, "sovereign-ops:a", 2},
		{"the changed key stays", 2, "sovereign-ops:a", 0},
		{"the pin moves", 2, "sovereign-ops:b", 2},
	} {
		key = ""
		if step.seed != 0 {
			key = testCAKey(t, step.seed)
		}
		if err := p.Publish(ctx); (err == nil) != (step.seed != 0) {
			t.Fatalf("%s: publish: %v", step.name, err)
		}
		u.image = step.image
		if n := u.poll(); n != step.jobs {
			t.Fatalf("%s: %d Jobs, want %d", step.name, n, step.jobs)
		}
		if key == "" {
			continue
		}
		for node, trust := range u.trusts {
			if !strings.Contains(trust, strings.TrimSpace(key)) {
				t.Fatalf("%s: %s trusts %q, not the published key", step.name, node, trust)
			}
		}
	}
}

// The key pair of the etcd snapshots: nothing runs before the first replacement; each
// replacement runs on every node, the way back to a pair that was in use before included,
// and a node that joins later runs the version of the day.
func TestSnapshotKeyChannelRunsEveryNodeForEachReplacement(t *testing.T) {
	ctx := context.Background()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: AccessNamespace, Name: EtcdSnapshotKeyConfigMap}}
	c := accessClient(t, interceptor.Funcs{}, cm)
	srv := httptest.NewServer(&AccessChannel{Reader: c})
	defer srv.Close()
	u := &upgrader{t: t, name: EtcdSnapshotKeyConfigMap, key: EtcdSnapshotKeyVersion, c: c, channel: srv.URL + EtcdSnapshotKeyChannelPath,
		image: "sovereign-ops:a", done: map[string]string{"cp-1": "", "cp-2": ""}, trusts: map[string]string{}}
	const first, second = "0123456789abcdef", "fedcba9876543210"
	for _, step := range []struct {
		name, version, joins string
		jobs                 int
	}{
		{"before the first replacement", "", "", 0},
		{"a replacement", second + "-00000001-to", "", 2},
		{"the same", second + "-00000001-to", "", 0},
		{"the way back", first + "-00000001-back", "", 2},
		{"a node joins", first + "-00000001-back", "cp-3", 1},
		{"a second replacement with the same pair", second + "-00000002-to", "", 3},
		{"no version is written", "latest", "", 0},
	} {
		cm.Data = map[string]string{EtcdSnapshotKeyVersion: step.version}
		if err := c.Update(ctx, cm); err != nil {
			t.Fatal(err)
		}
		if step.joins != "" {
			u.done[step.joins] = ""
		}
		if n := u.poll(); n != step.jobs {
			t.Fatalf("%s: %d Jobs, want %d", step.name, n, step.jobs)
		}
	}
}

func accessClient(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
}

func TestAccessChannelAnswersOnlyWithAKey(t *testing.T) {
	object := func(data map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: AccessNamespace, Name: AccessConfigMap}, Data: data}
	}
	refused := interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errors.New("refused by the test")
	}}
	held := map[string]string{AccessKey: `{"a":"b"}`}
	snapshot := func(version string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: AccessNamespace, Name: EtcdSnapshotKeyConfigMap}, Data: map[string]string{EtcdSnapshotKeyVersion: version}}
	}
	for name, tc := range map[string]struct {
		c            client.Client
		method, path string
		want         int
	}{
		"a key":           {accessClient(t, interceptor.Funcs{}, object(held)), http.MethodGet, AccessChannelPath, http.StatusFound},
		"no ConfigMap":    {accessClient(t, interceptor.Funcs{}), http.MethodGet, AccessChannelPath, http.StatusServiceUnavailable},
		"no entry":        {accessClient(t, interceptor.Funcs{}, object(nil)), http.MethodGet, AccessChannelPath, http.StatusServiceUnavailable},
		"the empty entry": {accessClient(t, interceptor.Funcs{}, object(map[string]string{AccessKey: NoAccessData})), http.MethodGet, AccessChannelPath, http.StatusServiceUnavailable},
		"a refused read":  {accessClient(t, refused, object(held)), http.MethodGet, AccessChannelPath, http.StatusServiceUnavailable},
		"a write":         {accessClient(t, interceptor.Funcs{}, object(held)), http.MethodPost, AccessChannelPath, http.StatusMethodNotAllowed},
		"another path":    {accessClient(t, interceptor.Funcs{}, object(held)), http.MethodGet, "/", http.StatusNotFound},

		"a version":            {accessClient(t, interceptor.Funcs{}, snapshot("0123456789abcdef-00000001-to")), http.MethodGet, EtcdSnapshotKeyChannelPath, http.StatusFound},
		"never replaced":       {accessClient(t, interceptor.Funcs{}, object(held)), http.MethodGet, EtcdSnapshotKeyChannelPath, http.StatusServiceUnavailable},
		"an empty version":     {accessClient(t, interceptor.Funcs{}, snapshot("")), http.MethodGet, EtcdSnapshotKeyChannelPath, http.StatusServiceUnavailable},
		"no version, a path":   {accessClient(t, interceptor.Funcs{}, snapshot("../x")), http.MethodGet, EtcdSnapshotKeyChannelPath, http.StatusServiceUnavailable},
		"a refused version":    {accessClient(t, refused), http.MethodGet, EtcdSnapshotKeyChannelPath, http.StatusServiceUnavailable},
		"a write of a version": {accessClient(t, interceptor.Funcs{}, snapshot("x")), http.MethodPut, EtcdSnapshotKeyChannelPath, http.StatusMethodNotAllowed},
	} {
		w := httptest.NewRecorder()
		(&AccessChannel{Reader: tc.c}).ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.want {
			t.Errorf("%s: %d, want %d", name, w.Code, tc.want)
		}
		if to := w.Header().Get("Location"); (to != "") != (tc.want == http.StatusFound) {
			t.Errorf("%s: Location %q", name, to)
		}
	}
}

func TestAccessChannelServesUntilTheEnd(t *testing.T) {
	c := &AccessChannel{Reader: accessClient(t, interceptor.Funcs{})}
	if c.NeedLeaderElection() {
		t.Error("the channel waits for the Lease")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- c.serve(ctx, l) }()
	resp, err := http.Get("http://" + l.Addr().String() + AccessChannelPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status %d", resp.StatusCode)
	}

	// A port that is taken is an error, not silence.
	if err := (&AccessChannel{Addr: l.Addr().String()}).Start(ctx); err == nil {
		t.Error("a taken port is no error")
	}
	cancel()
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("the end: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still serving after the end")
	}
}

// The Plan, the Service, the Deployment and the network policy name the channel this code
// serves: with another name or port the Plan would never get a version, and no Job would fail.
func TestAccessChannelIsOneAddressInEveryChart(t *testing.T) {
	port := strings.TrimPrefix(AccessChannelAddr, ":")
	const service = "machine-controller-inventory"
	for file, wants := range map[string][]string{
		"system-upgrade-controller/chart/values.yaml": {
			"  channel: http://" + service + ".machine-ops.svc:" + port + AccessChannelPath + "\n",
			"  channel: http://" + service + ".machine-ops.svc:" + port + EtcdSnapshotKeyChannelPath + "\n",
			"    namespace: " + AccessNamespace + "\n    name: " + AccessConfigMap + "\n"},
		"system-upgrade-controller/chart/templates/etcd-snapshot-key.yaml": {
			"\n  channel: ", "    upgrade.cattle.io/digest: spec.upgrade.image\n"},
		"machine-operations/chart/templates/rbac-inventory.yaml": {
			"    resourceNames: [" + EtcdSnapshotKeyConfigMap + "]\n    verbs: [get]\n"},
		"system-upgrade-controller/chart/templates/node-ssh-trust.yaml": {
			"\n  channel: ", "    upgrade.cattle.io/digest: spec.upgrade.image\n"},
		"machine-operations/chart/templates/service-inventory.yaml": {
			"  name: " + service + "\n", "      port: " + port + "\n      targetPort: access-channel\n"},
		"machine-operations/chart/templates/deployment-inventory.yaml": {
			"            - name: access-channel\n              containerPort: " + port + "\n"},
		"network-policies/chart/templates/allow/machine-ops.yaml": {`{port: "` + port + `", protocol: TCP}`},
		"network-policies/chart/templates/allow/kube-system.yaml": {`{port: "` + port + `", protocol: TCP}`},
	} {
		b, err := fs.ReadFile(os.DirFS("../../../../../../../platform"), file)
		if err != nil {
			t.Error(err)
			continue
		}
		for _, want := range wants {
			if !strings.Contains(string(b), want) {
				t.Errorf("%s lacks %q", file, want)
			}
		}
	}
}

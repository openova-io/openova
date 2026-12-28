package inventory

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// trustFixture is a publisher whose OpenBao answers *key, or 503 while it is empty.
// *refuse makes the next write of the digest fail.
func trustFixture(t *testing.T, objs ...client.Object) (p *AccessPublisher, c client.Client, key *string, refuse *bool) {
	t.Helper()
	key, refuse = new(string), new(bool)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if *key == "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(*key))
	}))
	t.Cleanup(srv.Close)
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if obj.GetName() == TrustConfigMap && *refuse {
				return errors.New("refused by the test")
			}
			return w.Update(ctx, obj, opts...)
		},
	}).Build()
	return &AccessPublisher{Client: c, Reader: c, OpenBao: srv.URL, HTTP: srv.Client()}, c, key, refuse
}

// trustConfigMap is the ConfigMap as the chart renders it: without data.
func trustConfigMap() *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: TrustNamespace, Name: TrustConfigMap}}
}

func readTrust(t *testing.T, c client.Client) *corev1.ConfigMap {
	t.Helper()
	s := &corev1.ConfigMap{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(trustConfigMap()), s); err != nil {
		t.Fatal(err)
	}
	return s
}

// The digest the Jobs of the Plan node-ssh-trust wait for comes with the key, however late,
// and not before; it follows a rotated key, and the same key writes nothing.
func TestAccessPublisherAnnouncesALateKeyToTheNodeTrust(t *testing.T) {
	ctx := context.Background()
	p, c, key, _ := trustFixture(t, trustConfigMap())
	if err := p.Publish(ctx); err == nil {
		t.Fatal("no key: no error")
	}
	if s := readTrust(t, c); len(s.Data) != 0 {
		t.Fatalf("no key yet, but the ConfigMap holds %v", s.Data)
	}

	*key = testCAKey(t, 1)
	if err := p.Publish(ctx); err != nil {
		t.Fatal(err)
	}
	first := readTrust(t, c)
	if len(first.Data) != 1 || len(first.Data[TrustKey]) != 64 {
		t.Fatalf("the key arrived, but the ConfigMap holds %v", first.Data)
	}

	if err := p.Publish(ctx); err != nil {
		t.Fatal(err)
	}
	if s := readTrust(t, c); s.ResourceVersion != first.ResourceVersion {
		t.Fatal("the same key wrote the ConfigMap again")
	}

	*key = testCAKey(t, 2)
	if err := p.Publish(ctx); err != nil {
		t.Fatal(err)
	}
	second := readTrust(t, c)
	if second.Data[TrustKey] == first.Data[TrustKey] {
		t.Fatal("a rotated key left the digest")
	}

	*key = ""
	if err := p.Publish(ctx); err == nil {
		t.Fatal("no answer: no error")
	}
	if s := readTrust(t, c); s.ResourceVersion != second.ResourceVersion {
		t.Fatal("an OpenBao that does not answer changed the ConfigMap")
	}
}

// A digest that could not be written is written at the next round, although machine-access
// already holds the key.
func TestAccessPublisherRepairsAMissedAnnouncement(t *testing.T) {
	ctx := context.Background()
	p, c, key, refuse := trustFixture(t, trustConfigMap())
	*key, *refuse = testCAKey(t, 1), true
	if err := p.Publish(ctx); err == nil || !strings.Contains(err.Error(), "refused by the test") {
		t.Fatalf("the refused write is not reported: %v", err)
	}
	*refuse = false
	if err := p.Publish(ctx); err != nil {
		t.Fatal(err)
	}
	if s := readTrust(t, c); len(s.Data[TrustKey]) != 64 {
		t.Fatalf("the missed digest was not written: %v", s.Data)
	}
}

// Without the Plan there is no such ConfigMap: the key is published and none is created.
func TestAccessPublisherNeedsNoNodeTrust(t *testing.T) {
	ctx := context.Background()
	p, c, key, _ := trustFixture(t)
	*key = testCAKey(t, 1)
	if err := p.Publish(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(trustConfigMap()), &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the publisher made the ConfigMap: %v", err)
	}
}

// The publisher, the Plan and the grant name the same ConfigMap: a name that differs in one of
// them would leave the nodes without the authority, and nothing would fail.
func TestNodeTrustConfigMapIsOneNameInBothCharts(t *testing.T) {
	const platform = "../../../../../../../platform"
	for file, wants := range map[string][]string{
		"system-upgrade-controller/chart/templates/node-ssh-trust.yaml": {
			"kind: ConfigMap\nmetadata:\n  name: " + TrustConfigMap + "\n",
			"configMapKeyRef:\n            name: " + TrustConfigMap + "\n            key: " + TrustKey + "\n",
		},
		"machine-operations/chart/templates/rbac-inventory.yaml": {
			"  namespace: " + TrustNamespace + "\n",
			"    resources: [configmaps]\n    resourceNames: [" + TrustConfigMap + "]\n    verbs: [get, update]\n",
		},
	} {
		b, err := fs.ReadFile(os.DirFS(platform), file)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(b), want) {
				t.Errorf("%s lacks %q", file, want)
			}
		}
	}
}

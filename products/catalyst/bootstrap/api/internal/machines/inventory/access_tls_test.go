package inventory

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
)

// Without a client of its own the publisher dials OpenBao over HTTPS trusting the
// listener CA named in the environment and nothing else: the system roots alone are
// refused.
func TestAccessPublisherTrustsOnlyTheListenerCA(t *testing.T) {
	key := testCAKey(t, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(key))
	}))
	defer srv.Close()
	ca := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		trust, file string
		ok          bool
	}{{"the system roots", "", false}, {"the listener CA", ca, true}} {
		t.Setenv(openbao.CAFileEnv, c.file)
		cl := fake.NewClientBuilder().WithScheme(scheme).Build()
		err := (&AccessPublisher{Client: cl, Reader: cl, OpenBao: srv.URL}).Publish(context.Background())
		if (err == nil) != c.ok {
			t.Errorf("with %s: %v, want published %v", c.trust, err, c.ok)
		}
	}
}

// Package kubeconfigrulestest lets a test play the Pod that kubeconfigrules reads
// its one exception from. Only tests import it (kubeconfigrules_guard_test.go).
package kubeconfigrulestest

import (
	"net/url"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigrules/internal/owntoken"
)

// OwnCluster makes server the API server of this Pod and tokenFile its projected
// token until the test ends.
func OwnCluster(t testing.TB, server, tokenFile string) {
	t.Helper()
	u, err := url.Parse(server)
	if err != nil || u.Hostname() == "" || u.Port() == "" {
		t.Fatalf("OwnCluster: %q is no https://host:port", server)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", u.Hostname())
	t.Setenv("KUBERNETES_SERVICE_PORT", u.Port())
	before := owntoken.File
	owntoken.File = tokenFile
	t.Cleanup(func() { owntoken.File = before })
}

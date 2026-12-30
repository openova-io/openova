package main

import (
	"log/slog"
	"reflect"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
)

func TestNewKubernetesVersionRoute(t *testing.T) {
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.invalid:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.invalid:8200", "SOVEREIGN_FQDN": " sov.example.test ", "CATALYST_CUTOVER_NAMESPACE": " cutover "}
	route := newKubernetesVersionRoute(slog.Default(), func(k string) string { return env[k] })
	if route.Git == nil || route.FQDN != "sov.example.test" || route.Log == nil {
		t.Fatalf("configured: Git %v, FQDN %q, Log %v", route.Git, route.FQDN, route.Log)
	}
	if route.Clients == nil || reflect.ValueOf(route.Clients).Pointer() != reflect.ValueOf(jobauth.InCluster).Pointer() {
		t.Fatal("the route does not read the nodes with the in-cluster client")
	}
	// The other regions' nodes are read through the kubeconfigs of the Secret
	// in the cutover namespace, with the builder of the release route.
	if route.Namespace != "cutover" || route.FollowerClients != nil {
		t.Fatalf("Namespace %q, FollowerClients set %v; want cutover and the default builder", route.Namespace, route.FollowerClients != nil)
	}
	delete(env, "CATALYST_OPENBAO_ADDR")
	if route := newKubernetesVersionRoute(slog.Default(), func(k string) string { return env[k] }); route.Git != nil {
		t.Fatalf("without the OpenBao address the route has Git %v, want none", route.Git)
	}
}

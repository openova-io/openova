package main

import (
	"log/slog"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

// newKubernetesVersionRoute builds PUT /api/v1/sovereign/kubernetes/version,
// which sets K3S_VERSION in every region's variables document by one commit;
// the Plans of bp-system-upgrade-controller then move each region's nodes to
// it. It reads the nodes of its own region with the in-cluster client and
// those of every other region through the kubeconfigs of the Secret
// cutover-secondary-kubeconfigs in namespace CATALYST_CUTOVER_NAMESPACE
// (unset: catalyst), and commits with the commit library of package intent
// (intentGitConfig), the way the kit-keys route does. Without that
// configuration the route answers 503. getenv is os.Getenv in production.
func newKubernetesVersionRoute(log *slog.Logger, getenv func(string) string) *lifecycle.KubernetesVersionRoute {
	route := &lifecycle.KubernetesVersionRoute{Log: log, FQDN: strings.TrimSpace(getenv("SOVEREIGN_FQDN")), Clients: jobauth.InCluster, Namespace: strings.TrimSpace(getenv(lifecycle.CutoverNamespaceEnv)), K3s: &lifecycle.OwnK3s{Clients: jobauth.InCluster}}
	cfg, err := intentGitConfig(getenv)
	if err == nil {
		route.Git, err = gitwrite.New(cfg)
	}
	if err != nil {
		route.Git = nil
		log.Warn("kubernetes version: the commit library is not configured; the route answers 503", "err", err)
	}
	return route
}

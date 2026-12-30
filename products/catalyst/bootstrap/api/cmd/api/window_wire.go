package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

// baseWorkspaceGVR is the kind of the base Workspace, catalyst-infra/sovereign-base.
var baseWorkspaceGVR = schema.GroupVersionResource{Group: "opentofu.m.upbound.io", Version: "v1beta1", Resource: "workspaces"}

// windowClient is the in-cluster client of the Ready reader; a test replaces it.
var windowClient = func() (dynamic.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	return dynamic.NewForConfig(cfg)
}

// baseReadyReader reads the base Workspace of this cluster's own region and
// names that region: the value SOVEREIGN_REGION_CANONICAL_LABEL of
// flux-system/sovereign-variables (contract C5), the region folder the
// hand-over commits the Workspace to. The base Workspace of another region
// lives on that region's cluster and is never read here.
func baseReadyReader(client func() (dynamic.Interface, error)) func(ctx context.Context) (string, bool, string, error) {
	return func(ctx context.Context) (string, bool, string, error) {
		c, err := client()
		if err != nil {
			return "", false, "", fmt.Errorf("no cluster client: %w", err)
		}
		vars, err := c.Resource(configMapGVR).Namespace("flux-system").Get(ctx, "sovereign-variables", metav1.GetOptions{})
		if err != nil {
			return "", false, "", fmt.Errorf("read flux-system/sovereign-variables: %w", err)
		}
		self, _, _ := unstructured.NestedString(vars.Object, "data", "SOVEREIGN_REGION_CANONICAL_LABEL")
		if self = strings.TrimSpace(self); self == "" {
			return "", false, "", errors.New("flux-system/sovereign-variables has no SOVEREIGN_REGION_CANONICAL_LABEL, this cluster's region")
		}
		obj, err := c.Resource(baseWorkspaceGVR).Namespace("catalyst-infra").Get(ctx, "sovereign-base", metav1.GetOptions{})
		if err != nil {
			return self, false, "", fmt.Errorf("region %s: read Workspace catalyst-infra/sovereign-base: %w", self, err)
		}
		ready, why := lifecycle.BaseReady(obj.Object)
		return self, ready, why, nil
	}
}

// newWindowRoute builds POST and DELETE /api/v1/sovereign/infrastructure/base/window
// with the commit library of package intent (intentGitConfig). Without that
// configuration the route has no Git and answers 503. getenv is os.Getenv in
// production.
func newWindowRoute(log *slog.Logger, getenv func(string) string) *lifecycle.WindowRoute {
	route := &lifecycle.WindowRoute{
		Log:   log,
		FQDN:  strings.TrimSpace(getenv("SOVEREIGN_FQDN")),
		Now:   time.Now,
		Ready: baseReadyReader(windowClient),
	}
	cfg, err := intentGitConfig(getenv)
	if err == nil {
		route.Git, err = gitwrite.New(cfg)
	}
	if err != nil {
		route.Git = nil
		log.Warn("base window: the commit library is not configured; the route answers 503", "err", err)
	}
	return route
}

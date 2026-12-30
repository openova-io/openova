package routes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/adoption"
)

// VirtualMachineKind is the informer kind of the VirtualMachines
// (compose.openova.io/v1alpha1) the in-use counts read.
const VirtualMachineKind = "virtualmachine"

// counter is the part of the informer cache (*k8scache.Factory) the in-use
// counts read.
type counter interface {
	Clusters() []string
	Synced() map[string]map[string]bool
	List(clusterID, kindName string, sel labels.Selector) ([]*unstructured.Unstructured, time.Duration, error)
}

// notCounted is the error of a count that does not cover every region
// folder of a request; the routes answer it 503 not-counted.
type notCounted string

func (e notCounted) Error() string { return string(e) }

// Register mounts the catalogue routes on r, a group behind the session
// middleware. factory returns the informer cache of the region clusters;
// gitConfig builds the commit library's configuration from the environment.
func Register(r chi.Router, log *slog.Logger, factory func() *k8scache.Factory, getenv func(string) string, gitConfig func(func(string) string) (gitwrite.Config, error)) *Images {
	im := &Images{Log: log, FQDN: strings.TrimSpace(getenv("SOVEREIGN_FQDN"))}
	im.Machines = func(regions []string) (map[string]int, error) {
		f := factory()
		if f == nil {
			return nil, errors.New("the informer cache of the region clusters is not running")
		}
		return countImages(regions, f.Scope(""))
	}
	cfg, err := gitConfig(getenv)
	if err == nil {
		var c *gitwrite.Client
		if c, err = gitwrite.New(cfg); err == nil {
			im.Git = c
		}
	}
	if err != nil && log != nil {
		log.Warn("image catalogue routes: the commit library is not configured; they answer 503", "err", err)
	}
	r.Get("/api/v1/sovereign/machine-images", im.Get)
	r.Put("/api/v1/sovereign/machine-images/{name}", im.Put)
	r.Delete("/api/v1/sovereign/machine-images/{name}", im.Delete)
	return im
}

// RegisterRuns mounts the routes that request, approve and cancel a patch run
// (INF-455), the route that kills the test runs of a TestScope (INF-515), and
// the routes that request, approve and cancel a test run (INF-520), on r, a
// group behind the session middleware. factory returns the informer cache of
// the clusters; bus is the audit stream every write of the routes is recorded
// in first (a nil bus records nothing).
func RegisterRuns(r chi.Router, log *slog.Logger, factory func() *k8scache.Factory, getenv func(string) string, bus *audit.Bus) *Runs {
	rt := newRuns(log, factory, getenv, bus)
	r.Post("/api/v1/sovereigns/{id}/machine-runs", rt.Request)
	r.Post("/api/v1/sovereigns/{id}/machine-runs/{namespace}/{name}/approvals", rt.Approve)
	r.Post("/api/v1/sovereigns/{id}/machine-runs/{namespace}/{name}/cancellation", rt.Cancel)
	r.Post("/api/v1/sovereigns/{id}/test-scopes/{namespace}/{name}/kill", rt.Kill)
	r.Post("/api/v1/org/machine-test-runs", rt.RequestTest)
	r.Post("/api/v1/sovereigns/{id}/test-runs/{namespace}/{name}/approvals", rt.ApproveTest)
	r.Post("/api/v1/sovereigns/{id}/test-runs/{namespace}/{name}/cancellation", rt.CancelTest)
	return rt
}

// RegisterAdoption mounts the routes that adopt an unmanaged machine of a
// cloud account and promote the adoption (INF-465) on r, a group behind the
// session middleware. deps resolves the intent commit library of an
// Organization namespace; the other arguments are those of RegisterRuns.
func RegisterAdoption(r chi.Router, log *slog.Logger, factory func() *k8scache.Factory, getenv func(string) string, bus *audit.Bus, deps intent.DepsFunc) *Adoption {
	rt := &Adoption{Runs: newRuns(log, factory, getenv, bus), Commit: adoption.CommitApplication, Promote: adoption.Promote}
	rt.Ready = func(ctx context.Context, org string) (intent.Deps, error) { return intent.Ready(ctx, deps, org) }
	r.Post("/api/v1/sovereigns/{id}/machines/{namespace}/{name}/adopt", rt.adopt)
	r.Post("/api/v1/sovereigns/{id}/machines/{namespace}/{name}/adopt/promote", rt.promote)
	return rt
}

// newRuns reads the clusters, the kinds and the dynamic clients from the
// informer cache factory returns.
func newRuns(log *slog.Logger, factory func() *k8scache.Factory, getenv func(string) string, bus *audit.Bus) *Runs {
	rt := &Runs{Bus: bus, Log: log, FQDN: strings.TrimSpace(getenv("SOVEREIGN_FQDN")), Now: time.Now}
	rt.Clusters = func() []string {
		if f := factory(); f != nil {
			return f.OwnFirst()
		}
		return nil
	}
	rt.IsChild = func(id string) bool {
		f := factory()
		return f != nil && f.IsChild(id)
	}
	rt.List = func(cluster, kind string) ([]*unstructured.Unstructured, error) {
		f := factory()
		if f == nil {
			return nil, errors.New("the informer cache of the clusters is not running")
		}
		items, _, err := f.List(cluster, kind, labels.Everything())
		return items, err
	}
	rt.Synced = func(cluster, kind string) bool {
		f := factory()
		return f != nil && f.Synced()[cluster][kind]
	}
	rt.Dynamic = func(cluster string) (dynamic.Interface, error) {
		f := factory()
		if f == nil {
			return nil, errors.New("the informer cache of the clusters is not running")
		}
		return f.DynamicClientFor(cluster)
	}
	return rt
}

// countImages counts the VirtualMachines of every cluster of c by spec.image,
// for a request that reads or writes the given region folders.
//
// A count is trusted only when every region folder was counted. The tree
// holds no mapping from a region folder (clusters/<fqdn>/regions/<id>/,
// written by the seed of the fleet repository) to the cache's cluster id
// (the deployment id, or <deployment-id>-<region-key> for a secondary
// region), so the numbers are compared: a cluster whose informer of the
// kind has not synced, or fewer clusters than region folders, is a
// notCounted error. It also fails when there is no cluster or a list fails,
// so that no count is ever a zero that was not measured.
func countImages(regions []string, c counter) (map[string]int, error) {
	clusters, synced := c.Clusters(), c.Synced()
	var late []string
	for _, id := range clusters {
		if !synced[id][VirtualMachineKind] {
			late = append(late, id)
		}
	}
	if len(late) > 0 {
		return nil, notCounted(fmt.Sprintf("the informer of the VirtualMachines has not synced on region cluster(s) %s", strings.Join(late, ", ")))
	}
	if len(clusters) < len(regions) {
		return nil, notCounted(fmt.Sprintf("%d region folder(s) (%s) and %d synced region cluster(s) (%s): the tree maps no region folder to a cluster, so every folder needs a counted cluster", len(regions), strings.Join(regions, ", "), len(clusters), strings.Join(clusters, ", ")))
	}
	if len(clusters) == 0 {
		return nil, errors.New("the informer cache holds no region cluster")
	}
	counts := map[string]int{}
	for _, id := range clusters {
		items, _, err := c.List(id, VirtualMachineKind, labels.Everything())
		if err != nil {
			return nil, fmt.Errorf("cluster %s: %w", id, err)
		}
		for _, vm := range items {
			if image, _, _ := unstructured.NestedString(vm.Object, "spec", "image"); image != "" {
				counts[image]++
			}
		}
	}
	return counts, nil
}

package routes

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// VirtualMachineKind is the informer kind of the VirtualMachines
// (compose.openova.io/v1alpha1) the in-use counts read.
const VirtualMachineKind = "virtualmachine"

// Register mounts the catalogue routes on r, a group behind the session
// middleware. factory returns the informer cache of the region clusters;
// gitConfig builds the commit library's configuration from the environment.
func Register(r chi.Router, log *slog.Logger, factory func() *k8scache.Factory, getenv func(string) string, gitConfig func(func(string) string) (gitwrite.Config, error)) *Images {
	im := &Images{Log: log, FQDN: strings.TrimSpace(getenv("SOVEREIGN_FQDN"))}
	im.Machines = func() (map[string]int, error) {
		f := factory()
		if f == nil {
			return nil, errors.New("the informer cache of the region clusters is not running")
		}
		return countImages(f.Clusters(), func(id string) bool { return f.Synced()[id][VirtualMachineKind] }, func(id string) ([]*unstructured.Unstructured, error) {
			items, _, err := f.List(id, VirtualMachineKind, labels.Everything())
			return items, err
		})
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

// countImages counts the VirtualMachines of every cluster by spec.image. It
// fails when there is no cluster, a cluster's informer of the kind has not
// synced or a list fails, so that no count is ever a zero that was not
// measured.
func countImages(clusters []string, synced func(id string) bool, list func(id string) ([]*unstructured.Unstructured, error)) (map[string]int, error) {
	if len(clusters) == 0 {
		return nil, errors.New("the informer cache holds no region cluster")
	}
	counts := map[string]int{}
	for _, id := range clusters {
		if !synced(id) {
			return nil, fmt.Errorf("cluster %s: the informer of the VirtualMachines has not synced", id)
		}
		items, err := list(id)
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

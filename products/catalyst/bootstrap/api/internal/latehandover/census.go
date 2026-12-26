package latehandover

import (
	"context"
	"os"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigrules"
)

// Census counts Ready=True vs total PLATFORM HelmReleases on the
// cluster behind the given kubeconfig file, and returns the SET of
// component ids observed Ready=True. Pure helper, test-seamed.
//
// SCOPED TO helmwatch.FluxNamespace (#6091), because that is the population
// Phase-1 itself watched and therefore the only population
// Result.ComponentStates was ever derived from. A cluster-wide list breaks the
// census two ways:
//
//  1. Every per-Org tenant application release lands in the total. Customer
//     installs fail for reasons that are not the platform's (an exhausted plan
//     quota, for example), and that must never freeze the Sovereign's hand-over.
//  2. readyIDs is keyed by NAME alone, so a tenant release could forge the
//     per-component recovery proof of a platform component with the same name
//     (`bp-newapi` exists as both).
//
// A suspended release counts neither as ready nor in the total: Flux does not
// reconcile it, so its condition says nothing about today. The other regions'
// census (crossregion.ReadCensus) and the Phase-1 watch read it the same way.
//
// readyIDs is keyed by the Sovereign-Admin component id
// (helmwatch.ComponentIDFromHelmRelease — "bp-cilium" → "cilium"), which is
// exactly how Result.ComponentStates is keyed. Membership is POSITIVE evidence
// only: an absent, suspended or non-Ready HelmRelease never enters the set, so
// a missing observation is never mistaken for a recovery (#6082).
func Census(kubeconfigPath string) (ready, total int, readyIDs map[string]bool, err error) {
	raw, err := os.ReadFile(kubeconfigPath) // #nosec G304 -- the caller resolves it from its own kubeconfigs directory
	if err != nil {
		return 0, 0, map[string]bool{}, err
	}
	cfg, err := kubeconfigrules.RESTConfig(raw)
	if err != nil {
		return 0, 0, map[string]bool{}, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return 0, 0, map[string]bool{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return CensusWithClient(ctx, dyn)
}

// CensusWithClient is the client-taking half of the census, so that a test can
// drive it with a seeded fake dynamic client and OBSERVE the namespace scope.
func CensusWithClient(ctx context.Context, dyn dynamic.Interface) (ready, total int, readyIDs map[string]bool, err error) {
	readyIDs = map[string]bool{}
	list, err := dyn.Resource(helmwatch.HelmReleaseGVR).Namespace(helmwatch.FluxNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, 0, readyIDs, err
	}
	for i := range list.Items {
		if suspended, _, _ := unstructured.NestedBool(list.Items[i].Object, "spec", "suspend"); suspended {
			continue
		}
		total++
		conds, _, _ := unstructured.NestedSlice(list.Items[i].Object, "status", "conditions")
		for _, c := range conds {
			cm, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			if cm["type"] == "Ready" && cm["status"] == "True" {
				ready++
				readyIDs[helmwatch.ComponentIDFromHelmRelease(list.Items[i].GetName())] = true
				break
			}
		}
	}
	return ready, total, readyIDs, nil
}

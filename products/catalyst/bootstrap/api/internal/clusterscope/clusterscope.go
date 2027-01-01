// Package clusterscope answers which clusters of the in-process cache a request
// may read: the id in its URL turned into a registered cluster, and the clusters
// that belong to one deployment.
package clusterscope

import (
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// Scope is the cache of the clusters and who asks.
type Scope struct {
	// Cache holds the clusters. Nil on an installation without a cache.
	Cache *k8scache.Factory
	// SAR decides what the user of the request may read. Nil: no gate is wired.
	SAR *k8scache.SARCache
	// UserHeader names the header with the user. Empty: X-Forwarded-User.
	UserHeader string
}

// Has reports whether the cache holds the cluster id.
func (s Scope) Has(id string) bool {
	for _, c := range s.Cache.Clusters() {
		if c == id {
			return true
		}
	}
	return false
}

// DeploymentClusters returns ONLY the k8scache cluster IDs that
// belong to the deployment whose (already chroot-resolved) primary
// cluster id is `resolvedID` — the primary itself plus any
// "<resolvedID>-<region>" secondaries registered by the
// secondary-kubeconfig fan-out.
//
// #3987 — the per-deployment Cloud Nodes/k8s-list pages must show ONLY
// the requested deployment's clusters. The mothership process cache
// holds EVERY managed Sovereign's clusters at once (one .yaml per
// deployment in /var/lib/catalyst/kubeconfigs), so a blind
// `s.Cache.Clusters()` fan-out merged a sibling deployment's Nodes
// into the page being viewed — one Sovereign's page rendered 39 nodes spanning
// a second Sovereign + two already-wiped deployments whose stale cluster IDs had not
// been evicted. Scoping the fan-out to the requested deployment's own
// cluster-id prefix fixes the cross-deployment leak at the read tier
// (the eviction half is fixed in k8scache's rescan-prune loop).
//
// #5571 — on a Sovereign the prefix does not name the own clusters: the first
// region registers itself as "sovereign-<fqdn>" when no deployment id is
// stamped (buildChrootClusterRef, the typical case after the cutover), while
// the other regions keep "<depID>-<region>". There the scope is every cluster
// that is not a child's (k8scache.Scope): a Sovereign that is itself a parent
// holds its children's clusters too, and a child's page shows the child's.
func (s Scope) DeploymentClusters(resolvedID string) []string {
	out := []string{resolvedID}
	if s.Cache == nil {
		return out
	}
	for _, cid := range s.Cache.Scope(resolvedID).Clusters() {
		if cid != resolvedID && (onSovereign() || strings.HasPrefix(cid, resolvedID+"-")) {
			out = append(out, cid)
		}
	}
	return out
}

// Resolve rewrites an incoming URL cluster ID onto the
// chroot's single self-registered cluster when running inside a
// Sovereign (SOVEREIGN_FQDN env set) and the URL ID isn't directly
// registered. The mother stamps the FE with the deployment ID it
// generated; post-cutover the chroot has no deployment record for
// that ID, but its k8scache.Factory.FromEnv self-registers exactly
// one cluster (the local cluster) under a SOVEREIGN_FQDN-derived
// alias. Aliasing here makes /sovereigns/<any>/k8s/{stream,list,sync}
// resolve to the chroot's local cluster regardless of which id the
// FE asserts — no per-Sovereign import step required.
func (s Scope) Resolve(clusterID string) string {
	return Resolve(s.Cache, clusterID)
}

// Resolve is Scope.Resolve on the Factory f. The runtime
// detections of the compliance aggregator are attributed to
// Resolve(f, ""): the cluster every compliance route of a Sovereign
// reads (CMP-101).
func Resolve(f *k8scache.Factory, clusterID string) string {
	if f == nil {
		return clusterID
	}
	// A child's id never resolves to the parent's own cluster, also before the
	// child's kubeconfig arrived.
	if slices.Contains(f.Clusters(), clusterID) || f.IsChild(clusterID) {
		return clusterID
	}
	clusters := f.Scope("").Clusters()
	if !onSovereign() {
		return clusterID
	}
	if len(clusters) == 0 {
		return clusterID
	}
	if len(clusters) == 1 {
		return clusters[0]
	}
	// D16 PR H (2026-05-17 t140 regression): after secondary-kubeconfig
	// fan-out (PR #1579 + #1581) the chroot's k8sCache registers
	// 1 primary + N secondaries. The previous `len != 1` guard caused
	// this helper to return the URL clusterID unchanged on every chroot
	// after handover — so /api/v1/dashboard/treemap, /networking/*, and
	// every /k8s/list endpoint stopped resolving on a multi-region
	// Sovereign. Founder caught on t140: "the dashboard is empty",
	// "none of the k8s resources are streaming now".
	//
	// Fix: when multiple clusters are registered, prefer the one
	// self-registered by FactoryFromEnv (id pattern: "sovereign-<fqdn>")
	// since that's the host cluster the operator is browsing from. Falls
	// back to clusters[0] if no prefix match (degraded but non-empty).
	for _, c := range clusters {
		if strings.HasPrefix(c, "sovereign-") {
			return c
		}
	}
	return clusters[0]
}

// User extracts the authenticated user identifier from the request.
// Production deploys put OIDC validation in front of catalyst-api,
// which sets X-Forwarded-User. For test environments the env-driven
// header name lets tests inject identities without faking auth.
func (s Scope) User(r *http.Request) string {
	hdr := s.UserHeader
	if hdr == "" {
		hdr = "X-Forwarded-User"
	}
	return r.Header.Get(hdr)
}

// onSovereign reports whether this API runs on a Sovereign and not on the parent
// installation: the chart sets SOVEREIGN_FQDN on every Sovereign and only there.
func onSovereign() bool {
	return strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != ""
}

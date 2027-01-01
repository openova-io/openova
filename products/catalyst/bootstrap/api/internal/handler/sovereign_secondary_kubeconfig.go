// sovereign_secondary_kubeconfig.go — chroot endpoint for D16
// multi-cluster fan-out (docs/SOVEREIGN-MULTI-REGION-DOD.md gate D16).
//
// POST /api/v1/sovereign/secondary-kubeconfig
//
// Accepts a secondary region's kubeconfig bytes + region key + deploymentID,
// writes the kubeconfig to /var/lib/catalyst/kubeconfigs/<depID>-<region>.yaml
// (the canonical location FactoryFromEnv reads at startup), and calls
// k8sCache.Factory.AddCluster so the dashboard handler's per-cluster
// h.k8sCache.List(clusterID, ...) fan-out can immediately enumerate all
// 3 regions' pods.
//
// Why this exists (D16 root cause):
//
//   The dashboard of a Sovereign (/dashboard?group_by=cluster) shows only the
//   clusters registered in k8sCache. The chroot registers its OWN by itself,
//   but the kubeconfigs of the other regions live on the mothership's PVC.
//   The mothership POSTs each one here at handover; the chroot writes it to
//   disk and registers it, and the fan-out then enumerates every region.
//
// Auth: two machines call it, neither with a session. On a parent the caller is
// a region's first-boot script, which proves itself with the bearer token of its
// deployment: admitReport before the report is read, admitBearer for the region
// it names. On a Sovereign the caller is the parent's hand-over,
// whose signed token the route checks before this handler (internal/parentcall).
// A Sovereign that is a parent itself has both callers: there the route marks
// the call of a child's region (kubeconfigroute.AsChildRegion).
//
// Idempotent: re-POSTing the same {depID, region} overwrites the file
// + AddCluster on a duplicate ID is a no-op per k8sCache contract.

package handler

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/deploymentbearer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigroute"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
)

// kubeconfigsDir is the canonical on-disk path FactoryFromEnv reads at
// startup. Mirrored from k8scache/factory.go:982 default. Overridable
// via CATALYST_K8SCACHE_KUBECONFIGS_DIR for tests + dev.
func kubeconfigsDir() string {
	if v := strings.TrimSpace(os.Getenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR")); v != "" {
		return v
	}
	return "/var/lib/catalyst/kubeconfigs"
}

// secondaryKubeconfigRequest is the POST body schema. RegionKey MUST
// match the on-disk filename suffix convention `<depID>-<region>.yaml`
// (e.g. depID="abc123", region="nbg1-1" → /var/lib/catalyst/kubeconfigs/
// abc123-nbg1-1.yaml). KubeconfigYAML is the raw kubeconfig bytes.
//
// NodeInternalIP (#3991) — the secondary CP's PRIVATE node IP, detected
// at cloud-init time by the same `ip -4 -o addr show dev eth0` the k3s
// `--node-ip` uses. The IaC writes the kubeconfig's server URL to the
// region's PUBLIC EIP (`MY_EIP`) because the EXTERNAL mothership — which
// loads this same kubeconfig into its own k8sCache — sits outside both
// per-region VPCs and can only reach the DNAT'd EIP. But the IN-CLUSTER
// catalyst-api (the chroot) runs INSIDE region-a's VPC, where that EIP
// is unroutable (HCS DNAT is external-only; verified live in #3991:
// region-a pod → EIP:6443 times out, region-a pod → peer private-IP:6443
// is OPEN over the existing cross-VPC peering). So the chroot rewrites
// the server host to this private IP, which IS region-a-routable via the
// VPC-peering routes provisioned by the huawei/hetzner IaC. The k3s
// apiserver cert already carries `--tls-san=$NODE_IP`, so the pinned-CA
// TLS handshake still validates after the host swap. Optional + only
// honoured on a chroot (SOVEREIGN_FQDN set); empty/absent → no rewrite
// (mothership keeps the EIP).
type secondaryKubeconfigRequest struct {
	DeploymentID   string `json:"deploymentId"`
	RegionKey      string `json:"regionKey"`
	KubeconfigYAML string `json:"kubeconfigYaml"`
	NodeInternalIP string `json:"nodeInternalIp,omitempty"`
	PeerKubeconfig string `json:"peerKubeconfig,omitempty"` // SOV-141: the region's handover-peer kubeconfig
}

// rewriteKubeconfigServerHost replaces the host:port host portion of the
// `server:` URL(s) in a kubeconfig with newHost, preserving the scheme,
// port, and path. Returns the rewritten bytes and the number of server
// lines changed. A kubeconfig with multiple clusters has its every
// server line rewritten (a secondary k3s kubeconfig has exactly one).
//
// Only the HOST is swapped — scheme (https), port (6443), and any path
// stay intact, so the pinned `certificate-authority-data` continues to
// validate against the apiserver cert (which lists the node IP as a SAN).
func rewriteKubeconfigServerHost(raw, newHost string) (string, int) {
	newHost = strings.TrimSpace(newHost)
	if newHost == "" {
		return raw, 0
	}
	lines := strings.Split(raw, "\n")
	changed := 0
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if !strings.HasPrefix(trimmed, "server:") {
			continue
		}
		indent := line[:len(line)-len(trimmed)]
		rawURL := strings.TrimSpace(strings.TrimPrefix(trimmed, "server:"))
		u, err := url.Parse(rawURL)
		if err != nil || u.Host == "" {
			continue
		}
		port := u.Port()
		if port != "" {
			u.Host = net.JoinHostPort(newHost, port)
		} else {
			u.Host = newHost
		}
		lines[i] = indent + "server: " + u.String()
		changed++
	}
	if changed == 0 {
		return raw, 0
	}
	return strings.Join(lines, "\n"), changed
}

// isChroot reports whether this catalyst-api runs as an in-cluster
// Sovereign (chroot) rather than the external mothership. The canonical
// discriminator used throughout the handler package is the SOVEREIGN_FQDN
// env: set on every Sovereign by the bp-catalyst-platform chart, unset on
// the mothership. Only the chroot rewrites the secondary kubeconfig to the
// VPC-peered private IP (#3991); the mothership keeps the public EIP it
// needs to reach the region from outside the VPC.
func isChroot() bool {
	return strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != ""
}

// safeIDPattern is the shape of an id or a region that may become part of a file name.
var safeIDPattern = kubeconfigroute.SafeName

// persistSecondaryKubeconfig writes one region's kubeconfig into dir under its
// canonical `<clusterID>.yaml` name and returns the path it wrote. The single
// seam through which every producer of a secondary kubeconfig lands its bytes —
// the receiver below and the #4000 self-heal rewrite — so the durability
// contract is stated once instead of being re-decided per call site.
//
// 🛑 #6108 — the write MUST be atomic, and this is the one store in catalyst-api
// where that is load-bearing rather than hygienic.
//
// #6112 named the two ways an unusable document can be sitting at one of these
// paths when a reader fires — a truncated upload, or a TORN WRITE — and fixed
// the readers, deliberately leaving the question of which produced the #6024
// artefact open because its own fix did not depend on the answer. This closes
// the second one at its source.
//
// `os.WriteFile` is O_TRUNC followed by a write, so between those two the file
// on disk IS a prefix of the new content. That matters here specifically
// because this directory is POLLED: waitForSecondaryKubeconfig spins on exactly
// these paths waiting for a peer process to fill them, and LoadClustersFromDir /
// onDiskSecondaryKubeconfigKeys / orgConsoleTLSPoolRegions scan it. A reader
// landing inside the truncate window sees a coherent-looking shell.
//
// Measured: dep a0077ba47e3720e5 carried
// `a0077ba47e3720e5-<region-b>-1.yaml` at 95 bytes — `apiVersion`, `kind`,
// one `clusters[]` entry, then nothing, ending mid-token on `  name: c` with no
// trailing newline — while the mothership's copy of the SAME region was 2959
// bytes and carried all six top-level keys. A complete source and a prefix at
// the destination.
//
// Refusing to read a torn document and refusing to create one are different
// guarantees, and only the second one holds for readers this package does not
// own. temp+rename gives every reader either the previous complete document or
// the new one. Every other durable store here already does this — store.Save,
// jobs.Store, k8scache/snapshot, store/user_provision,
// providers/huawei/eip_blocklist_store — and writeFileAtomic0600 is this
// package's existing implementation. Its `.<name>.*.tmp` temp files match
// neither the `.yaml`/`.yml` suffix the region scanners require nor the
// `<depID>-<regionKey>.yaml` shape, so the swap cannot invent a phantom region.
func persistSecondaryKubeconfig(dir, clusterID, raw string) (string, error) {
	path := filepath.Join(dir, clusterID+".yaml")
	if err := writeFileAtomic0600(path, []byte(raw)); err != nil {
		return path, err
	}
	return path, nil
}

// reportHash is what recorded reads from dep, under its lock: the hash of the
// bearer that a region of dep reports with. It is empty, and the report refused,
// for this Sovereign's own record, whose regions come from its parent and never
// from a first boot, and for one that is being wiped or was: a late report would
// bring back a file of a cluster that is gone.
func reportHash(h *Handler, dep *Deployment, recorded func() string) string {
	if h.chrootServesDeployment(dep) {
		return ""
	}
	dep.mu.Lock()
	defer dep.mu.Unlock()
	if dep.wipeInFlight || dep.Status == "wiping" || dep.Status == "wiped" {
		return ""
	}
	return recorded()
}

// admitReport admits a caller whose bearer is one of a deployment held here. The
// deployment's name is in the report, which is not read before.
func admitReport(h *Handler, w http.ResponseWriter, r *http.Request) bool {
	hash := "none" // no bearer has this hash
	h.deployments.Range(func(_, val any) bool {
		dep := val.(*Deployment)
		known := reportHash(h, dep, func() string {
			return kubeconfigroute.StoredBearerHash(dep.kubeconfigBearerHash, len(dep.Request.Regions), dep.Result)
		})
		if deploymentbearer.Check(r.Header.Get("Authorization"), known, "") == nil {
			hash = known
		}
		return hash == "none"
	})
	return admitBearer(h, w, r, "", hash, "")
}

// HandleSovereignSecondaryKubeconfig handles POST
// /api/v1/sovereign/secondary-kubeconfig.
//
// Per docs/INVIOLABLE-PRINCIPLES.md #10 the kubeconfig bytes are
// written 0o600 and the directory inherits 0o700 from FactoryFromEnv's
// initial mkdir. The bytes never enter a logged struct.
func (h *Handler) HandleSovereignSecondaryKubeconfig(w http.ResponseWriter, r *http.Request) {
	// The caller is a region of a child, or this Sovereign's own parent.
	fromRegion := !isChroot() || kubeconfigroute.FromChildRegion(r)
	if h.k8sCache == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":  "k8scache-unavailable",
			"detail": "catalyst-api was started without k8sCache; cannot register a new cluster",
		})
		return
	}
	if fromRegion && !admitReport(h, w, r) {
		return
	}
	var body secondaryKubeconfigRequest
	if !kubeconfigroute.ReadReport(w, r, &body) {
		return
	}
	body.DeploymentID = strings.TrimSpace(body.DeploymentID)
	body.RegionKey = strings.TrimSpace(body.RegionKey)
	if kubeconfigroute.RefuseName(w, "deploymentId", body.DeploymentID) || kubeconfigroute.RefuseName(w, "regionKey", body.RegionKey) {
		return
	}
	val, known := h.deployments.Load(body.DeploymentID)
	if known && refuseReleased(w, val.(*Deployment)) {
		return
	}
	if fromRegion {
		if !known {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "deployment not found"})
			return
		}
		dep := val.(*Deployment)
		hash := reportHash(h, dep, func() string {
			return kubeconfigroute.BearerHash(dep.kubeconfigBearerHash, &dep.Request, dep.Result, dep.ID, body.RegionKey, h.kubeconfigsDir, secondaryKubeconfigsDir())
		})
		if !admitBearer(h, w, r, body.DeploymentID, hash, "to accept a kubeconfig") {
			return
		}
		if kubeconfigroute.RefuseForeignRegion(w, &dep.mu, &dep.Request, body.RegionKey) {
			return
		}
	}
	raw := strings.TrimSpace(body.KubeconfigYAML)
	if raw == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "kubeconfigYaml-required",
			"detail": "kubeconfigYaml is required",
		})
		return
	}

	// The peer document is stored beside this one, so both are checked.
	for _, doc := range []string{raw, strings.TrimSpace(body.PeerKubeconfig)} {
		if doc != "" && kubeconfigroute.RefuseDocument(w, h.log, body.DeploymentID, body.RegionKey, []byte(doc)) {
			return
		}
	}

	// Completeness gate — validate BEFORE anything touches the disk.
	//
	// Pre-fix, non-empty was the whole contract: a 95-byte credential-less
	// shell (no contexts, no users, no current-context) was persisted over
	// region B's slot on dep a0077ba47e3720e5 and only THEN failed to parse at AddCluster,
	// leaving a 500 response and the unusable file both. See
	// secondary_kubeconfig_completeness.go for the measured record.
	//
	// Refusing here has two effects the post-write parse could not have.
	// First, a good kubeconfig a previous delivery already landed survives
	// — a later malformed POST can no longer displace it, so the region
	// stays reachable through whatever bad delivery follows. Second, the
	// #3991 rewrite and the #4000 self-heal below are skipped for a
	// document that can never register, which is where the two live
	// requests each burned 6002ms/6001ms of dial timeouts.
	if defects := append(secondaryKubeconfigDefects(raw), lifecycle.PeerKubeconfigDefects(body.PeerKubeconfig)...); len(defects) > 0 {
		h.log.Warn("secondary-kubeconfig: REFUSED — document cannot produce a client; not persisted (region keeps any previously-delivered kubeconfig)",
			"depId", body.DeploymentID,
			"region", body.RegionKey,
			"bytes", len(raw),
			"missing", strings.Join(defects, ","),
		)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":   "kubeconfig-incomplete",
			"detail":  "kubeconfigYaml does not describe a usable cluster; nothing was written",
			"missing": strings.Join(defects, ","),
		})
		return
	}

	// #3991 — cross-region datapath fix. The IaC stamps the secondary
	// region's `server:` URL to its PUBLIC EIP so the external mothership
	// (outside the per-region VPCs) can reach it. But the IN-CLUSTER
	// catalyst-api (chroot) runs inside region-a's VPC, where the peer
	// region's EIP is unroutable (HCS DNAT is external-only). When a
	// nodeInternalIp is supplied AND we are the chroot, rewrite the server
	// host to that VPC-peered private IP — region-a-routable via the
	// IaC's cross-VPC peering routes, and still cert-valid because the k3s
	// apiserver lists the node IP as a TLS SAN. The mothership (no
	// SOVEREIGN_FQDN) leaves the kubeconfig untouched: it keeps the EIP.
	nodeIP := strings.TrimSpace(body.NodeInternalIP)
	if nodeIP != "" && net.ParseIP(nodeIP) == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid-nodeInternalIp",
			"detail": "nodeInternalIp must be a valid IP address",
		})
		return
	}
	// A region of another provider is reached across providers (no VPC peering): its private address
	// is unroutable, so neither the #3991 rewrite nor the #4000 self-heal runs and it keeps its public one.
	owner, known := (custodyChildren{h}).dep(body.DeploymentID)
	keepsPublicAddress := !fromRegion && known && owner != nil && providergroup.AcrossProviders(&owner.Request, body.RegionKey)
	if keepsPublicAddress {
		h.log.Info("secondary-kubeconfig: region of another provider; server host keeps its public address", "depId", body.DeploymentID, "region", body.RegionKey)
	}
	rewroteFromNodeIP := false
	if nodeIP != "" && !fromRegion && !keepsPublicAddress {
		rewritten, n := rewriteKubeconfigServerHost(raw, nodeIP)
		if n > 0 {
			raw = rewritten
			rewroteFromNodeIP = true
			h.log.Info("secondary-kubeconfig: rewrote server host to VPC-peered private IP (#3991)",
				"depId", body.DeploymentID,
				"region", body.RegionKey,
				"serversRewritten", n,
			)
		}
	}

	// #4000 — durable self-heal fallback. When NO nodeInternalIp was
	// shipped (cloud-init predating the #3991 IaC change, or its runtime
	// `ip addr` detection returned empty), the kubeconfig still carries the
	// unroutable EIP. On the chroot, probe the server host; if it's an
	// unreachable PUBLIC address, discover a reachable PRIVATE SAN off the
	// apiserver's own TLS cert and heal to it — no pre-shipped data needed.
	// Skipped when the #3991 rewrite already fired (host is private + the
	// probe would just confirm it). Best-effort: a no-op leaves the EIP
	// exactly as the pre-#4000 path did.
	if !rewroteFromNodeIP && !fromRegion && !keepsPublicAddress {
		healed, healedTo, reason := selfHealKubeconfigServer(raw)
		if healedTo != "" {
			raw = healed
			h.log.Info("secondary-kubeconfig: self-healed server host public IP -> reachable private SAN (#4000)",
				"depId", body.DeploymentID,
				"region", body.RegionKey,
				"healedTo", healedTo,
			)
		} else {
			h.log.Debug("secondary-kubeconfig: self-heal no-op (#4000)",
				"depId", body.DeploymentID, "region", body.RegionKey, "reason", reason)
		}
	}

	dir := kubeconfigsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		h.log.Warn("secondary-kubeconfig: mkdir failed", "dir", dir, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "dir-create-failed",
			"detail": err.Error(),
		})
		return
	}
	clusterID := fmt.Sprintf("%s-%s", body.DeploymentID, body.RegionKey)
	if err := lifecycle.StorePeerKubeconfig(dir, clusterID, body.PeerKubeconfig); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "write-failed", "detail": err.Error()})
		return
	}
	path, err := persistSecondaryKubeconfig(dir, clusterID, raw)
	if err != nil {
		h.log.Warn("secondary-kubeconfig: write failed", "path", path, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "write-failed",
			"detail": err.Error(),
		})
		return
	}
	// The stored file changes the child's set of clusters, also when AddCluster fails below:
	// renew its right to send notices, whose keys are read through every region's kubeconfig.
	if owner != nil {
		registerNotifyCaller(h, owner)
	}

	// #3991 — keep the private node IP as a sidecar: the handover forward (exportSecondaryKubeconfigsToChild)
	// replays it to the chroot, which rewrites EIP→private-IP. Best-effort: without it the chroot keeps the EIP.
	if nodeIP != "" {
		sidecar := lifecycle.NodeIPPath(dir, clusterID)
		if werr := os.WriteFile(sidecar, []byte(nodeIP), 0o600); werr != nil {
			h.log.Warn("secondary-kubeconfig: node-ip sidecar write failed (non-fatal)",
				"path", sidecar, "err", werr)
		}
	}
	if err := h.k8sCache.AddCluster(k8scache.ClusterRef{
		ID:             clusterID,
		KubeconfigPath: path,
	}); err != nil {
		// Best-effort: file persists so a catalyst-api restart will
		// re-register the cluster via FactoryFromEnv's LoadClustersFromDir.
		h.log.Warn("secondary-kubeconfig: AddCluster failed", "id", clusterID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "add-cluster-failed",
			"detail": err.Error(),
		})
		return
	}
	h.log.Info("secondary-kubeconfig: registered",
		"depId", body.DeploymentID,
		"region", body.RegionKey,
		"clusterID", clusterID,
	)

	// #6027 — a delivered file is not yet a usable credential. The controllers
	// that write per-region surfaces (organization-controller's per-Org console listener pair, and the
	// cutover step Jobs) read the peer region's kubeconfig from an in-cluster Secret, never from this PVC.
	// Ask the level-triggered materializer for an immediate pass so the two converge in about a second
	// rather than on its next tick. Non-blocking, and a no-op when no loop is running (mothership).
	h.kickSecondaryKubeconfigSecret()
	writeJSON(w, http.StatusCreated, map[string]string{
		"status":    "registered",
		"clusterID": clusterID,
		"path":      path,
	})
}

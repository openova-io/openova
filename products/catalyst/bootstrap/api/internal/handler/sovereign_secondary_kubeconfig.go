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
//   The Sovereign Console's /dashboard?group_by=cluster handler reads
//   ONE clusterID from the query string and lists pods from THAT cluster
//   only — Layer-1=Cluster renders 1 bubble instead of 3 on a 3-region
//   Sovereign. The fix requires the chroot to register the secondary
//   regions' kubeconfigs in k8sCache so fan-out enumerates them.
//
//   The chroot has its OWN in-cluster kubeconfig auto-registered, but
//   secondary kubeconfigs live on the mothership's PVC and aren't
//   replicated to the chroot. This handler bridges that — mothership
//   POSTs each secondary kubeconfig to the chroot's catalyst-api at
//   handover, the chroot writes them to disk and registers each one.
//
// Auth: two machines call it, neither with a session. On a parent the caller is
// a region's first-boot script, which proves itself with the bearer token of its
// deployment (requireDeploymentBearer). On a Sovereign the caller is the
// parent's hand-over, which sends no token yet: the Sovereign holds no hash to
// compare one with, so that delivery is judged by the shape of its fields only.
//
// Idempotent: re-POSTing the same {depID, region} overwrites the file
// + AddCluster on a duplicate ID is a no-op per k8sCache contract.

package handler

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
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

// safeIDPattern rejects path-traversal + shell-meta in deploymentId
// and regionKey. Both come from authenticated callers but defense-in-
// depth — the filename is composed from these and written to a
// shared-PVC directory.
var safeIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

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

// requireDeploymentBearer returns true when r carries the bearer token that the
// deployment id was given at its creation, the rule of PutKubeconfig: 404 for an
// id this parent does not hold, 401 without a token, 403 for a record without a
// hash or a token that does not match.
func (h *Handler) requireDeploymentBearer(w http.ResponseWriter, r *http.Request, id string) bool {
	val, ok := h.deployments.Load(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "deployment not found"})
		return false
	}
	bearer := extractBearer(r.Header.Get("Authorization"))
	if bearer == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error":  "missing-bearer",
			"detail": "Authorization: Bearer <token> header is required",
		})
		return false
	}
	dep := val.(*Deployment)
	dep.mu.Lock()
	hash := dep.kubeconfigBearerHash
	dep.mu.Unlock()
	if hash == "" {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error":  "no-bearer-hash",
			"detail": "this deployment has no bearer hash on record; refusing to accept a kubeconfig",
		})
		return false
	}
	if subtle.ConstantTimeCompare([]byte(hashBearerToken(bearer)), []byte(hash)) != 1 {
		h.log.Warn("secondary-kubeconfig rejected: bearer mismatch", "id", id)
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error":  "invalid-bearer",
			"detail": "bearer token does not match the deployment's expected hash",
		})
		return false
	}
	return true
}

// HandleSovereignSecondaryKubeconfig handles POST
// /api/v1/sovereign/secondary-kubeconfig.
//
// Per docs/INVIOLABLE-PRINCIPLES.md #10 the kubeconfig bytes are
// written 0o600 and the directory inherits 0o700 from FactoryFromEnv's
// initial mkdir. The bytes never enter a logged struct.
func (h *Handler) HandleSovereignSecondaryKubeconfig(w http.ResponseWriter, r *http.Request) {
	if h.k8sCache == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":  "k8scache-unavailable",
			"detail": "catalyst-api was started without k8sCache; cannot register a new cluster",
		})
		return
	}
	var body secondaryKubeconfigRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid-body",
			"detail": "expect JSON {deploymentId, regionKey, kubeconfigYaml}",
		})
		return
	}
	body.DeploymentID = strings.TrimSpace(body.DeploymentID)
	body.RegionKey = strings.TrimSpace(body.RegionKey)
	if !safeIDPattern.MatchString(body.DeploymentID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid-deploymentId",
			"detail": "must match ^[a-z0-9][a-z0-9-]{0,62}$",
		})
		return
	}
	if !safeIDPattern.MatchString(body.RegionKey) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid-regionKey",
			"detail": "must match ^[a-z0-9][a-z0-9-]{0,62}$",
		})
		return
	}
	if val, ok := h.deployments.Load(body.DeploymentID); ok && refuseReleased(w, val.(*Deployment)) {
		return
	}
	if !isChroot() && !h.requireDeploymentBearer(w, r, body.DeploymentID) {
		return
	}
	raw := strings.TrimSpace(body.KubeconfigYAML)
	if raw == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "kubeconfigYaml-required",
			"detail": "kubeconfigYaml is required",
		})
		return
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
	keepsPublicAddress := isChroot() && known && owner != nil && providergroup.AcrossProviders(&owner.Request, body.RegionKey)
	if keepsPublicAddress {
		h.log.Info("secondary-kubeconfig: region of another provider; server host keeps its public address", "depId", body.DeploymentID, "region", body.RegionKey)
	}
	rewroteFromNodeIP := false
	if nodeIP != "" && isChroot() && !keepsPublicAddress {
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
	if !rewroteFromNodeIP && isChroot() && !keepsPublicAddress {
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

	// #3991 — persist the private node IP as a sidecar so the mothership's
	// handover forward (exportSecondaryKubeconfigsToChild) can replay it to
	// the chroot, which is the consumer that must rewrite EIP→private-IP.
	// Best-effort: a missing sidecar simply means the chroot keeps the EIP
	// (the pre-#3991 behaviour), so a write failure must not fail the POST.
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
	// that write per-region surfaces (organization-controller's per-Org console
	// listener pair, and the cutover step Jobs) read the peer region's
	// kubeconfig from an in-cluster Secret, never from this PVC. Ask the
	// level-triggered materializer for an immediate pass so the two converge in
	// about a second rather than on its next tick. Non-blocking, and a no-op
	// when no loop is running (mothership), so the response path is unchanged.
	h.kickSecondaryKubeconfigSecret()
	writeJSON(w, http.StatusCreated, map[string]string{
		"status":    "registered",
		"clusterID": clusterID,
		"path":      path,
	})
}

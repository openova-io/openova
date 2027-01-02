// Kubernetes version set by commit (SOV-720).
//
// PUT /api/v1/sovereign/kubernetes/version with the body {"version":
// "v<major>.<minor>.<patch>+k3s<n>"} sets the kit key K3S_VERSION in the
// variables document of every region (the file
// clusters/<fqdn>/regions/<region-id>/platform/root/sovereign-variables.yaml of
// the fleet repository). Flux substitutes the key into the two Plans of
// bp-system-upgrade-controller, and the system-upgrade-controller replaces k3s
// on the server nodes first and then on the agent nodes, inside the Plans'
// window. All files change in one commit of the commit library (contract C4,
// scope RegionPlatform, module root); nothing is written to the cluster.
//
// K3S_VERSION is not a key of the generic kit-keys route: a Kubernetes version
// is accepted only when the upgrade is one Kubernetes allows. The route reads
// the nodes of every region: each region's document names its cluster by
// SOVEREIGN_REGION_KEY; the cluster this API runs in is read directly, every
// other region's cluster through its kubeconfig <key>.yaml in the Secret
// cutover-secondary-kubeconfigs, the one the release route reads. It refuses
// a version older than a node of any region or than the version a region's
// document already holds (k3s does not downgrade a datastore), a different
// major version, and a minor version more than one above the lowest minor of
// those nodes and documents (Kubernetes upgrades one minor at a time). Every
// node of every region must be Ready. When a region's nodes cannot be read the
// route refuses; an unread node list is never an empty one.
//
// It needs a session of tier owner (see SovereignOwner) and answers 202
// {"commit","paths"}; 400 {"error","field"} for a refused body or version; 409
// when the version is not an allowed upgrade, the Sovereign's own registry does
// not hold it (see OwnK3s), a node is not Ready, a region
// holds no seeded or no readable document or a file changed since it was
// read; 503 when a region's cluster or the repository cannot be reached or the
// commit library is not configured.
package lifecycle

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// K3sVersionVariable is the kit variable the Plans of bp-system-upgrade-controller read.
const K3sVersionVariable = "K3S_VERSION"

// k3sVersionPattern is the pattern of K3S_VERSION in
// docs/contracts/c5-upstream-variables.schema.json, with the four numbers
// captured. maxK3sVersionLen keeps the commit summary within 72 characters.
var k3sVersionPattern = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)\+k3s([0-9]+)$`)

const maxK3sVersionLen = 40

// k3sVersion is a parsed k3s release: Kubernetes major.minor.patch and the
// k3s revision.
type k3sVersion struct{ major, minor, patch, rev uint64 }

// parseK3sVersion reads v<major>.<minor>.<patch>+k3s<n>; a number above 32
// bits or a longer text is not a version.
func parseK3sVersion(s string) (k3sVersion, bool) {
	if len(s) > maxK3sVersionLen {
		return k3sVersion{}, false
	}
	m := k3sVersionPattern.FindStringSubmatch(s)
	if m == nil {
		return k3sVersion{}, false
	}
	var n [4]uint64
	for i := range n {
		v, err := strconv.ParseUint(m[i+1], 10, 32)
		if err != nil {
			return k3sVersion{}, false
		}
		n[i] = v
	}
	return k3sVersion{n[0], n[1], n[2], n[3]}, true
}

// less reports whether a is an older release than b.
func (a k3sVersion) less(b k3sVersion) bool {
	for _, p := range [][2]uint64{{a.major, b.major}, {a.minor, b.minor}, {a.patch, b.patch}, {a.rev, b.rev}} {
		if p[0] != p[1] {
			return p[0] < p[1]
		}
	}
	return false
}

// CutoverNamespaceEnv names the namespace of the Secret
// cutover-secondary-kubeconfigs; unset, it is catalyst. ReleaseRoute reads the
// same variable.
const CutoverNamespaceEnv = envCutoverNamespace

// KubernetesVersionRoute serves PUT /api/v1/sovereign/kubernetes/version.
// With Git nil (the commit library is not configured) a request that passes
// its own checks is answered 503.
type KubernetesVersionRoute struct {
	Log     *slog.Logger
	Git     gitwrite.Writer
	FQDN    string                               // this Sovereign's FQDN, the folder clusters/<fqdn>/
	Clients func() (kubernetes.Interface, error) // the cluster this API runs in
	// Namespace is the namespace of the Secret cutover-secondary-kubeconfigs
	// in the cluster this API runs in; "" is catalyst.
	Namespace string
	// FollowerClients builds a client of another region's cluster from its
	// kubeconfig; nil is kubeconfigClients, the builder of the release route.
	FollowerClients func(kubeconfig []byte) (kubernetes.Interface, error)
	K3s             *OwnK3s // whether the own registry holds the version
}

// k3sSeen is one version that runs or is set somewhere: a node or a region's
// document. what names it in a refusal.
type k3sSeen struct {
	what string
	v    k3sVersion
}

// upgradeRule checks target against every running version: it is refused when
// older than one of them, of another major version, or more than one minor
// above the lowest minor. It answers the error code and detail of a refusal,
// or "" when the upgrade is allowed.
func upgradeRule(target k3sVersion, runs []k3sSeen) (string, string) {
	lowest := -1
	for i, r := range runs {
		if target.less(r.v) {
			return "version-older", fmt.Sprintf("%s runs or holds a newer version; k3s does not downgrade", r.what)
		}
		if r.v.major != target.major {
			return "major-change", fmt.Sprintf("%s is of major version %d", r.what, r.v.major)
		}
		if lowest < 0 || r.v.minor < runs[lowest].v.minor {
			lowest = i
		}
	}
	if lowest >= 0 && target.minor > runs[lowest].v.minor+1 {
		return "minor-skip", fmt.Sprintf("%s is at minor %d; Kubernetes upgrades one minor version at a time", runs[lowest].what, runs[lowest].v.minor)
	}
	return "", ""
}

// ownCluster is the client of the cluster this API runs in and that cluster's
// SOVEREIGN_REGION_KEY; a failure is answered 503.
func (k *KubernetesVersionRoute) ownCluster(ctx context.Context) (kubernetes.Interface, string, int, string, string) {
	if k.Clients == nil {
		return nil, "", http.StatusServiceUnavailable, "cluster-unreachable", "no cluster client is configured on this API"
	}
	cs, err := k.Clients()
	if err != nil {
		return nil, "", http.StatusServiceUnavailable, "cluster-unreachable", err.Error()
	}
	key, err := ownRegionKey(ctx, cs)
	if err != nil {
		return nil, "", http.StatusServiceUnavailable, "region-unknown", err.Error() + ", so which region's nodes this cluster holds is not known; nothing was committed"
	}
	return cs, key, 0, "", ""
}

// follower is a client of region id's cluster, built from its kubeconfig
// <key>.yaml in the Secret cutover-secondary-kubeconfigs of the cluster cs. A
// Secret or kubeconfig that cannot be read or builds no client is answered 503:
// that region's nodes are unknown.
func (k *KubernetesVersionRoute) follower(ctx context.Context, cs kubernetes.Interface, id, key string) (kubernetes.Interface, int, string, string) {
	ns := cmp.Or(strings.TrimSpace(k.Namespace), defaultCutoverNS)
	ctx, cancel := context.WithTimeout(ctx, releaseReadTimeout)
	defer cancel()
	sec, err := cs.CoreV1().Secrets(ns).Get(ctx, secondaryKubeconfigs, metav1.GetOptions{})
	var kubeconfig []byte
	switch {
	case err == nil:
		kubeconfig = sec.Data[key+".yaml"]
	case !apierrors.IsNotFound(err):
		return nil, http.StatusServiceUnavailable, "cluster-unreachable", fmt.Sprintf("region %s: read the Secret %s/%s: %v", id, ns, secondaryKubeconfigs, err)
	}
	if len(kubeconfig) == 0 {
		return nil, http.StatusServiceUnavailable, "follower-kubeconfig-missing", fmt.Sprintf("region %s: the Secret %s/%s holds no kubeconfig %s.yaml, so the nodes of its cluster cannot be read; nothing was committed", id, ns, secondaryKubeconfigs, key)
	}
	build := k.FollowerClients
	if build == nil {
		build = kubeconfigClients
	}
	fc, err := build(kubeconfig)
	if err != nil {
		return nil, http.StatusServiceUnavailable, "follower-kubeconfig-missing", fmt.Sprintf("region %s: its kubeconfig %s.yaml of the Secret %s/%s builds no client: %v; nothing was committed", id, key, ns, secondaryKubeconfigs, err)
	}
	return fc, 0, "", ""
}

// nodeVersions lists the nodes of region id from its cluster cs. A node that
// is not Ready, or whose kubelet is not a k3s release, is a refusal (status,
// error code and detail); a failed read or an empty list is answered 503.
func nodeVersions(ctx context.Context, cs kubernetes.Interface, id string) ([]k3sSeen, int, string, string) {
	ctx, cancel := context.WithTimeout(ctx, releaseReadTimeout)
	defer cancel()
	list, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, http.StatusServiceUnavailable, "cluster-unreachable", "region " + id + ": list the nodes: " + err.Error()
	}
	if len(list.Items) == 0 {
		return nil, http.StatusServiceUnavailable, "nodes-unknown", "region " + id + ": the cluster answered no node; the versions that run are unknown"
	}
	runs := make([]k3sSeen, 0, len(list.Items))
	for i := range list.Items {
		n := &list.Items[i]
		if !nodeReady(n) {
			return nil, http.StatusConflict, "node-not-ready", "region " + id + ": node " + n.Name + " is not Ready; an upgrade starts on a healthy cluster"
		}
		v, ok := parseK3sVersion(n.Status.NodeInfo.KubeletVersion)
		if !ok {
			return nil, http.StatusConflict, "node-not-k3s", fmt.Sprintf("region %s: node %s runs kubelet %q, not a k3s release", id, n.Name, n.Status.NodeInfo.KubeletVersion)
		}
		runs = append(runs, k3sSeen{what: "region " + id + " node " + n.Name, v: v})
	}
	return runs, 0, "", ""
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// Put handles PUT /api/v1/sovereign/kubernetes/version.
func (k *KubernetesVersionRoute) Put(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	if !SovereignOwner(claims) {
		kitKeyRefuse(w, http.StatusForbidden, "forbidden", "", "the Kubernetes version is set by a session of tier owner")
		return
	}
	var req struct {
		Version string `json:"version"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxKitKeyBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		kitKeyRefuse(w, http.StatusBadRequest, "bad-body", "", err.Error())
		return
	}
	target, ok := parseK3sVersion(req.Version)
	if !ok {
		kitKeyRefuse(w, http.StatusBadRequest, "bad-version", "version", "version is a k3s release v<major>.<minor>.<patch>+k3s<n>, for example v1.31.4+k3s1")
		return
	}
	if k.Git == nil {
		kitKeyRefuse(w, http.StatusServiceUnavailable, "git-not-configured", "", "the commit library is not configured on this API")
		return
	}
	ctx := r.Context()
	cs, ownKey, code, errCode, detail := k.ownCluster(ctx)
	if code != 0 {
		kitKeyRefuse(w, code, errCode, "", detail)
		return
	}
	regions, err := gitwrite.Regions(ctx, k.Git, FleetRepo, k.FQDN)
	if err != nil {
		gitRefuse(w, "list the regions", err)
		return
	}
	if len(regions) == 0 {
		kitKeyRefuse(w, http.StatusConflict, "no-region", "", "the repository holds no region folder of "+k.FQDN)
		return
	}
	scope := gitwrite.RegionPlatform(k.FQDN, []string{"root"}, regions)
	change := gitwrite.Change{Scope: scope, Repo: FleetRepo, Summary: "kubernetes: set " + K3sVersionVariable + " to " + req.Version, ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaAPI}
	if claims.Email != "" {
		change.Author = gitwrite.Identity{Name: claims.Email, Email: claims.Email}
	}
	paths := []string{}
	var runs []k3sSeen
	read := map[string]bool{} // the region keys whose nodes are read
	for _, id := range regions {
		path := "clusters/" + k.FQDN + "/regions/" + id + "/" + VariablesFile
		content, sha, err := k.Git.Read(ctx, scope, FleetRepo, path)
		if errors.Is(err, gitwrite.ErrNotFound) {
			kitKeyRefuse(w, http.StatusConflict, "region-not-seeded", "", "region "+id+" holds no "+VariablesFile+": its root is not seeded yet")
			return
		} else if err != nil {
			gitRefuse(w, "read "+path, err)
			return
		}
		data, err := documentData(content)
		if err != nil {
			kitKeyRefuse(w, http.StatusConflict, "bad-document", "", path+": "+err.Error())
			return
		}
		key := strings.TrimSpace(data[regionKeyName])
		if key == "" {
			kitKeyRefuse(w, http.StatusConflict, "bad-document", "", path+" holds no "+regionKeyName+", so which cluster runs region "+id+" is not known")
			return
		}
		if !read[key] {
			client := cs
			if key != ownKey {
				if client, code, errCode, detail = k.follower(ctx, cs, id, key); code != 0 {
					kitKeyRefuse(w, code, errCode, "", detail)
					return
				}
			}
			var seen []k3sSeen
			if seen, code, errCode, detail = nodeVersions(ctx, client, id); code != 0 {
				kitKeyRefuse(w, code, errCode, "", detail)
				return
			}
			runs = append(runs, seen...)
			read[key] = true
		}
		if held := data[K3sVersionVariable]; held != "" {
			v, ok := parseK3sVersion(held)
			if !ok {
				kitKeyRefuse(w, http.StatusConflict, "bad-document", "", fmt.Sprintf("%s: %s %q is not a k3s release", path, K3sVersionVariable, held))
				return
			}
			runs = append(runs, k3sSeen{what: "region " + id + " (" + held + ")", v: v})
		}
		out, err := setKitKey(content, K3sVersionVariable, req.Version, change.ChangeID)
		if err != nil {
			kitKeyRefuse(w, http.StatusConflict, "bad-document", "", path+": "+err.Error())
			return
		}
		change.Files = append(change.Files, gitwrite.FileChange{Path: path, Op: gitwrite.OpUpsert, Content: out, IfMatch: sha})
		paths = append(paths, path)
	}
	if !read[ownKey] {
		kitKeyRefuse(w, http.StatusConflict, "region-unknown", "", "no region's "+VariablesFile+" names "+regionKeyName+" "+ownKey+", the region of this API's cluster, so its nodes are not matched to a region; nothing was committed")
		return
	}
	if errCode, detail := upgradeRule(target, runs); errCode != "" {
		kitKeyRefuse(w, http.StatusConflict, errCode, "version", detail)
		return
	}
	if f := k.K3s.refuseMissing(ctx, req.Version); f != nil {
		f.send(w)
		return
	}
	res, err := k.Git.Commit(ctx, change)
	if err != nil {
		gitRefuse(w, "commit", err)
		return
	}
	if k.Log != nil {
		k.Log.Info("kubernetes version set by commit", "version", req.Version, "regions", regions, "commit", res.Commit, "committed", res.Committed)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"commit": res.Commit, "paths": paths})
}

package lifecycle

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// OwnK3s answers whether the Sovereign's own registry holds the k3s a new
// machine, or a node that is upgraded, fetches from it. An independent
// Sovereign has no other source, and a machine waits for a package that is not
// there: so the routes that set a version or make machines ask first, and
// change nothing when it is missing.
type OwnK3s struct {
	Clients func() (kubernetes.Interface, error) // the cluster this API runs in
	// present reports whether the registry holds repo:tag; nil is probeBOM.
	present func(ctx context.Context, scheme, host, repo, tag string, login registryLogin) (bool, error)
}

// k3sPackages are the packages of one k3s release a machine fetches.
var k3sPackages = []string{"k3s", "k3s-install"}

const (
	baseInputsNamespace = "catalyst-infra"
	baseInputsName      = "sovereign-base-inputs"
	baseK3sVersion      = "k3s_version" // the variable of the base and the pools
)

// refuseMissing refuses the k3s release version, or with "" the one a machine
// made now installs, while the own registry does not hold it. A Sovereign that
// still consumes its origin is not judged.
func (o *OwnK3s) refuseMissing(ctx context.Context, version string) *refusal {
	if o == nil || o.Clients == nil {
		return refuseWith(http.StatusServiceUnavailable, "cluster-unreachable", "", "no cluster client is configured on this API")
	}
	cs, err := o.Clients()
	if err != nil {
		return refuseWith(http.StatusServiceUnavailable, "cluster-unreachable", "", err.Error())
	}
	rctx, cancel := context.WithTimeout(ctx, releaseReadTimeout)
	defer cancel()
	cm, err := cs.CoreV1().ConfigMaps(registryNamespace).Get(rctx, regionVariablesName, metav1.GetOptions{})
	if err != nil {
		return refuseWith(http.StatusServiceUnavailable, "cluster-unreachable", "", fmt.Sprintf("read the ConfigMap %s/%s: %v", registryNamespace, regionVariablesName, err))
	}
	vars := cm.Data
	if vars["SOVEREIGN_CONSUME"] != "local" {
		return nil
	}
	if version == "" {
		in, err := cs.CoreV1().ConfigMaps(baseInputsNamespace).Get(rctx, baseInputsName, metav1.GetOptions{})
		if err != nil {
			return refuseWith(http.StatusServiceUnavailable, "cluster-unreachable", "", fmt.Sprintf("read the ConfigMap %s/%s: %v", baseInputsNamespace, baseInputsName, err))
		}
		var held map[string]json.RawMessage
		if err := json.Unmarshal([]byte(in.Data[inputsKey]), &held); err != nil {
			return refuseWith(http.StatusConflict, "bad-document", "", fmt.Sprintf("the ConfigMap %s/%s holds no readable %s", baseInputsNamespace, baseInputsName, inputsKey))
		}
		_ = json.Unmarshal(held[baseK3sVersion], &version)
		if runs := vars[K3sVersionVariable]; version == "" || runs != "" && version != runs {
			return refuseWith(http.StatusConflict, "version-not-ready", "", fmt.Sprintf("a machine made now would install k3s %q, and this Sovereign is set to %q; the Sovereign writes its version into the base inputs by itself, within two hours after an upgrade", version, runs))
		}
	}
	host := strings.TrimSpace(vars[localRegistryKey])
	if host == "" {
		return refuseWith(http.StatusConflict, "no-local-registry", "", localRegistryKey+" is empty, so which registry holds the k3s of a machine is not known")
	}
	scheme, path := cmp.Or(vars["REGISTRY_SCHEME"], "https"), cmp.Or(vars["REGISTRY_PATH_NODE_ARTIFACTS"], "node-artifacts")
	login, code, errCode, detail := (&ReleaseRoute{}).loginOf(ctx, cs, &registryGroup{host: host, own: true, from: vars[regionKeyName], pull: cmp.Or(vars["REGISTRY_PULL_SECRET"], defaultPullSecret)})
	if code != 0 {
		return refuseWith(code, errCode, "", detail)
	}
	present := o.present
	if present == nil {
		present = probeBOM
	}
	tag := strings.ReplaceAll(version, "+", "-")
	for _, name := range k3sPackages {
		repo := path + "/" + name
		ok, err := present(ctx, scheme, host, repo, tag, login)
		if err != nil {
			return refuseWith(http.StatusBadGateway, "registry-unreadable", "", fmt.Sprintf("whether %s/%s:%s is there cannot be read: %v; nothing was committed", host, repo, tag, err))
		}
		if !ok {
			return refuseWith(http.StatusConflict, "k3s-not-copied", "version", fmt.Sprintf("this Sovereign's own registry %s holds no %s:%s, so a machine would wait for k3s %s for ever. A release brings its k3s with it: "+
				"upgrade this Sovereign to a release whose k3s is %s, then ask again; nothing was committed", host, repo, tag, version, version))
		}
	}
	return nil
}

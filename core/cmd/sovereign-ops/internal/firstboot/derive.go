package firstboot

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// The registry mirror document and the k3s arguments are derived here from
// small sources, so user data carries the registry's host and login and the
// per-node facts, never the rendered text.

// defaultPullUser is the pull account of the local registry when the values
// name none.
const defaultPullUser = "robot$openova-bot"

// defaultProxyProjects is the upstream host to proxy project map used when
// the variables carry no REGISTRY_PROXY_PROJECTS_JSON.
var defaultProxyProjects = map[string]string{
	"docker.io":            "proxy-dockerhub",
	"gcr.io":               "proxy-gcr",
	"ghcr.io":              "proxy-ghcr",
	"public.ecr.aws":       "proxy-ecr",
	"quay.io":              "proxy-quay",
	"registry-1.docker.io": "proxy-dockerhub",
	"registry.k8s.io":      "proxy-k8s",
	"xpkg.upbound.io":      "proxy-xpkg",
}

// hostedRewrites keep the platform's own images on their hosted project and
// send every other ghcr.io image through the proxy project.
var hostedRewrites = map[string]map[string]string{
	"ghcr.io": {
		"^openova-io/openova/(.*)": "openova-io/openova/$1",
		"^(openova-io/(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^/]).*|(?:[^o]|o[^p]|op[^e]|ope[^n]|open[^o]|openo[^v]|openov[^a]|openova[^-]|openova-[^i]|openova-i[^o]).*)": "proxy-ghcr/$0",
	},
}

var schemeHost = regexp.MustCompile(`^[a-z]+://([^/]+)`)

// jsonMap reads a JSON object of strings from a variable; empty is nil.
func jsonMap(vars map[string]string, key string) (map[string]string, error) {
	raw := strings.TrimSpace(vars[key])
	if raw == "" {
		return nil, nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("variables.%s: not a JSON object of strings: %w", key, err)
	}
	return m, nil
}

// renderRegistries derives /etc/rancher/k3s/registries.yaml: every proxied
// upstream host, the local registry, the origin registry when the
// Sovereign consumes from it, and "*" pull through the local registry; the
// origin's proxy hosts get the pull login. A Sovereign that consumes its own
// registry gives that one host the login the Sovereign made (ownLogin), and no
// other host is named with a login. The document is one JSON line,
// the form the packs' jsonencode wrote. While the Sovereign consumes from the
// origin, the origin comes first and the local registry last: containerd asks
// the addresses in list order for each request and waits its dial time on one
// that does not answer, and the local registry runs only once its Blueprint is
// installed (SOV-654). The cutover moves the nodes to the local registry.
func renderRegistries(v Values) (string, error) {
	vars := v.Vars()
	local := coalesce(v.Str("registry_host"), vars["LOCAL_REGISTRY_HOST"])
	if local == "" {
		return "", fmt.Errorf("registry_host: no local registry host in the values")
	}
	localURL := "https://" + local
	originOn := vars["SOVEREIGN_CONSUME"] == "origin"
	originHost := vars["ORIGIN_REGISTRY_SCHEME"] + "://" + vars["ORIGIN_REGISTRY_HOST"]
	projects, err := jsonMap(vars, "REGISTRY_PROXY_PROJECTS_JSON")
	if err != nil {
		return "", err
	}
	if projects == nil {
		projects = defaultProxyProjects
	}
	endpoints, err := jsonMap(vars, "ORIGIN_PROXY_ENDPOINTS_JSON")
	if err != nil {
		return "", err
	}
	hosted := map[string]map[string]string{}
	if v.Bool("registry_hosted_rewrite") {
		hosted = hostedRewrites
	}
	mirrors := map[string]any{}
	configs := map[string]any{}
	auth := map[string]any{"auth": map[string]string{
		"username": coalesce(v.Str("registry_pull_user"), defaultPullUser),
		"password": v.Str("registry_pull_password"),
	}}
	for n, p := range projects {
		origin := coalesce(endpoints[n], originHost)
		list := []string{localURL}
		if originOn {
			list = []string{origin, localURL}
		}
		m := map[string]any{"endpoint": list}
		if rw, ok := hosted[n]; ok {
			m["rewrite"] = rw
		} else if p != "" {
			m["rewrite"] = map[string]string{"(.*)": p + "/$1"}
		}
		mirrors[n] = m
		if originOn && p != "" {
			h := schemeHost.FindStringSubmatch(origin)
			if h == nil {
				return "", fmt.Errorf("origin endpoint of %s has no scheme and host: %q", n, origin)
			}
			configs[h[1]] = auth
		}
	}
	if user, password, ok := v.ownLogin(); ok {
		configs[local] = map[string]any{"auth": map[string]string{"username": user, "password": password}}
	}
	mirrors[local] = map[string]any{"endpoint": []string{localURL}}
	if _, proxied := projects[vars["ORIGIN_REGISTRY_HOST"]]; originOn && !proxied {
		mirrors[vars["ORIGIN_REGISTRY_HOST"]] = map[string]any{"endpoint": []string{originHost, localURL}}
	}
	mirrors["*"] = map[string]any{"endpoint": []string{localURL}}
	out, err := json.Marshal(map[string]any{"mirrors": mirrors, "configs": configs})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// k3sArgs derives the k3s server arguments that differ per installation or
// per node; the constant ones are written by the k3s step itself.
func k3sArgs(v Values) string {
	var a []string
	if v.Bool("k3s_oidc") {
		api := "--kube-apiserver-arg=oidc-"
		a = append(a, api+"issuer-url=https://auth."+v.Str("sovereign_fqdn")+"/realms/sovereign", api+"client-id=kubectl",
			api+"username-claim=preferred_username", api+"username-prefix=oidc:", api+"groups-claim=groups", api+"groups-prefix=oidc:")
	}
	if v.Bool("k3s_disable_cloud_controller") {
		a = append(a, "--disable-cloud-controller")
	}
	if r := v.Str("k3s_node_region"); r != "" {
		a = append(a, "--node-label=topology.kubernetes.io/region="+r, "--node-label=topology.kubernetes.io/zone="+coalesce(v.Str("k3s_node_zone"), r))
	}
	if v.Bool("k3s_provider_label") {
		a = append(a, "--node-label=catalyst.openova.io/provider="+v.Str("provider"))
	}
	if v.Bool("k3s_small_watch_cache") {
		a = append(a, "--kube-apiserver-arg=default-watch-cache-size=200", "--kube-apiserver-arg=watch-cache-sizes=secrets#500,configmaps#500")
	}
	if n := v.Str("k3s_etcd_snapshot_retention"); n != "" {
		a = append(a, "--etcd-snapshot-retention="+n)
	}
	if v.Bool("k3s_control_plane_taint") {
		a = append(a, "--node-taint", "node-role.kubernetes.io/control-plane=true:NoSchedule")
	}
	if roles, given := v.roles(); given {
		for _, r := range roles {
			a = append(a, "--node-label="+nodeRoleLabel+"="+r)
		}
	} else if v.Bool("k3s_edge_role") {
		a = append(a, "--node-label="+nodeRoleLabel+"=edge")
	}
	// A machine that carries more Pods than the constant max-pods=220 of the
	// k3s step: the kubelet takes the last of the two words, and these stand
	// later on the line. The default range of a node, a /24, has 254 addresses.
	if n := v.Str("k3s_max_pods"); n != "" {
		a = append(a, "--kubelet-arg=max-pods="+n, "--kube-controller-manager-arg=node-cidr-mask-size=22")
	}
	return strings.Join(a, " ")
}

// nodeRoleLabel is the key of a node's role label. The values name only the
// roles (node_roles), so user data carries no label key.
const nodeRoleLabel = "catalyst.openova.io/node-role"

// roles returns the node's roles from node_roles and whether the values give
// that field; an entry that is not a string is left out (checkRoles refuses
// such values before any step).
func (v Values) roles() ([]string, bool) {
	x, given := v["node_roles"]
	if !given {
		return nil, false
	}
	list, _ := x.([]any)
	var out []string
	for _, e := range list {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out, true
}

// checkRoles refuses a node_roles that is not a list of plain role names, and
// a role the program does not know, by name: a mistyped role must not boot a
// node without its label.
func checkRoles(v Values) error {
	x, given := v["node_roles"]
	if !given {
		return nil
	}
	list, ok := x.([]any)
	if !ok {
		return fmt.Errorf("values: node_roles is not a list")
	}
	for i, e := range list {
		s, ok := e.(string)
		if !ok || !roleName.MatchString(s) {
			return fmt.Errorf("values: node_roles entry %d is not a role name", i)
		}
		if !slices.Contains(knownRoles, s) {
			return fmt.Errorf("values: node_roles entry %d: unknown role %q (known roles: %s)", i, s, strings.Join(knownRoles, ", "))
		}
	}
	return nil
}

// knownRoles are the node roles the platform labels today: the only value of
// the label anywhere in the repository is edge.
var knownRoles = []string{"edge"}

var roleName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

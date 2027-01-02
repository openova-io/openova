package bootstrapkit

// CLD-202: the constant pack values leave first boot and are read from Git.
// Each provider pack's overlay carries a ConfigMap flux-system/
// provider-variables (clusters/_template/providers/<pack>/variables) with the
// values its substitutes file used to write at first boot; the root
// Kustomization provider-variables applies it; bootstrap-kit depends on it and
// reads it first, so a value a Sovereign already holds in sovereign-variables
// (a later source) keeps winning. No substitutes file carries a moved or a
// dead key any more.

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/kustomize/api/types"
)

// cld202Values are the values each overlay's ConfigMap holds: the values the
// pack's substitutes file wrote at first boot before CLD-202. The fourth
// cloud wrote none of them at first boot but builds the same host-port front
// door, so its ConfigMap holds the switches and ports that front door relies
// on, and the cloud's API domain, the same in every region of that cloud; it
// leaves out CILIUM_LB_IPAM_ENABLED, which no slot reads (NET-186). Every pack
// names the release that brings its default StorageClass (SOV-642) and the
// addresses of its cloud's API, which the cutover's hold leaves open (SOV-679).
var cld202Values = map[string]map[string]string{
	"hetzner": cld202HetznerPack,
	"huawei":  cld202HostPortPack("bp-huawei-evs-csi", `["https://*.${OBJECT_STORAGE_REGION}.${CLOUD_API_DOMAIN:=${HUAWEI_CLOUD_DOMAIN}}","${CLOUD_AUTH_URL:=${HUAWEI_AUTH_URL}}"]`),
	"local":   cld202LocalPack,
	"aws":     cld202AWSPack,

	"given-server": cld202GivenServerPack,
}

// cld202GivenServerPack: a machine that was given to the platform, without a
// cloud around it. It has the host-port front door too, no cloud API to leave
// open, and its one machine is a control-plane machine that the API must run on.
var cld202GivenServerPack = map[string]string{
	"CILIUM_CLUSTERMESH_PROXY_ENABLED":   "true",
	"POWERDNS_DNSDIST_HOSTPORT":          "true",
	"POWERDNS_DNSDIST_EDGE_ONLY":         "true",
	"CILIUM_GATEWAY_HOSTNETWORK_ENABLED": "true",
	"CONSOLE_GATEWAY_HTTPS_PORT":         "8443",
	"CONSOLE_GATEWAY_HTTP_PORT":          "8080",
	"SOVEREIGN_GATEWAY_HTTPS_PORT":       "443",
	"SOVEREIGN_GATEWAY_HTTP_PORT":        "80",
	"CLOUD_API_DOMAIN":                   "no-cloud.invalid",
	"STORAGE_DRIVER_RELEASE":             "lvm-localpv",
	"PROVIDER_API_ENDPOINTS_YAML":        "[]",
	"CATALYST_API_AVOID_CONTROL_PLANE":   "false",
	"SEAWEEDFS_VOLUME_SERVERS":           "1",
	"SEAWEEDFS_VOLUMES_PER_SERVER":       "30",
	"BACKUP_HR_SUSPEND":                  "true",
	"PACK_PUSH_SUSPEND":                  "true",
}

// cld202HetznerPack is the hostPort:53 switch first boot wrote before CLD-202
// and the keys of the host-port front doors of CLD-184. The pack runs no
// clustermesh proxy, so that key is absent.
var cld202HetznerPack = map[string]string{
	"POWERDNS_DNSDIST_HOSTPORT":          "true",
	"POWERDNS_DNSDIST_EDGE_ONLY":         "true",
	"CILIUM_GATEWAY_HOSTNETWORK_ENABLED": "true",
	"CONSOLE_GATEWAY_HTTPS_PORT":         "8443",
	"CONSOLE_GATEWAY_HTTP_PORT":          "8080",
	"SOVEREIGN_GATEWAY_HTTPS_PORT":       "443",
	"SOVEREIGN_GATEWAY_HTTP_PORT":        "80",
	"STORAGE_DRIVER_RELEASE":             "bp-hcloud-csi",
	"PROVIDER_API_ENDPOINTS_YAML":        `["https://api.hetzner.cloud","http://169.254.169.254"]`,
}

var cld202AWSPack = map[string]string{
	"CILIUM_CLUSTERMESH_PROXY_ENABLED":   "true",
	"POWERDNS_DNSDIST_HOSTPORT":          "true",
	"POWERDNS_DNSDIST_EDGE_ONLY":         "true",
	"CILIUM_GATEWAY_HOSTNETWORK_ENABLED": "true",
	"CONSOLE_GATEWAY_HTTPS_PORT":         "8443",
	"CONSOLE_GATEWAY_HTTP_PORT":          "8080",
	"SOVEREIGN_GATEWAY_HTTPS_PORT":       "443",
	"SOVEREIGN_GATEWAY_HTTP_PORT":        "80",
	"CLOUD_API_DOMAIN":                   "amazonaws.com",
	"STORAGE_DRIVER_RELEASE":             "bp-aws-ebs-csi",
	"PROVIDER_API_ENDPOINTS_YAML":        `["https://*.${OBJECT_STORAGE_REGION}.amazonaws.com","https://iam.amazonaws.com","http://169.254.169.254"]`,
}

func cld202HostPortPack(storageDriver, apiEndpoints string) map[string]string {
	return map[string]string{
		"CILIUM_LB_IPAM_ENABLED":             "true",
		"CILIUM_CLUSTERMESH_PROXY_ENABLED":   "true",
		"POWERDNS_DNSDIST_HOSTPORT":          "true",
		"CILIUM_GATEWAY_HOSTNETWORK_ENABLED": "true",
		"CONSOLE_GATEWAY_HTTPS_PORT":         "8443",
		"CONSOLE_GATEWAY_HTTP_PORT":          "8080",
		"SOVEREIGN_GATEWAY_HTTPS_PORT":       "443",
		"SOVEREIGN_GATEWAY_HTTP_PORT":        "80",
		"STORAGE_DRIVER_RELEASE":             storageDriver,
		"PROVIDER_API_ENDPOINTS_YAML":        apiEndpoints,
	}
}

// cld202LocalPack adds the API's processor request and the size of the event
// bus, which must fit the pack's one machine (SVC-620); no substitutes file ever
// wrote them.
var cld202LocalPack = func() map[string]string {
	m := cld202HostPortPack("local-path", "[]")
	m["CATALYST_API_CPU_REQUEST"] = "100m"
	m["NATS_CLUSTER_ENABLED"] = "false"
	m["NATS_CPU_REQUEST"] = "20m"
	m["NACK_CPU_REQUEST"] = "10m"
	m["OBJECT_STORAGE_PURPOSES_MAP"] = spNoArchive
	return m
}()

// cld202Gone are the keys no substitutes file may carry: the eight moved to
// the overlays and the three nothing reads.
var cld202Gone = []string{
	"CILIUM_LB_IPAM_ENABLED", "CILIUM_CLUSTERMESH_PROXY_ENABLED", "POWERDNS_DNSDIST_HOSTPORT",
	"CILIUM_GATEWAY_HOSTNETWORK_ENABLED", "CONSOLE_GATEWAY_HTTPS_PORT", "CONSOLE_GATEWAY_HTTP_PORT",
	"SOVEREIGN_GATEWAY_HTTPS_PORT", "SOVEREIGN_GATEWAY_HTTP_PORT",
	"HUAWEI_HR_SUSPEND", "HCLOUD_HR_SUSPEND", "HUAWEI_VPC_ROUTES_ENABLED",
}

// cld202Order returns what is wrong in the order of a region folder's
// children: provider-variables applies the pack's variables folder, waits,
// and depends on bootstrap-secrets only; bootstrap-kit depends on it and on
// bootstrap-secrets, and reads its ConfigMap first, not optional, before
// sovereign-variables.
func cld202Order(ks map[string]fluxKustomization) []string {
	var out []string
	pv, ok := ks["provider-variables"]
	if !ok {
		return []string{"no root child provider-variables"}
	}
	if !strings.HasPrefix(pv.path, "${PROVIDER_OVERLAY_PATH:=") || !strings.HasSuffix(pv.path, "}/variables") {
		out = append(out, fmt.Sprintf("provider-variables applies %q, not the pack's variables folder", pv.path))
	}
	if !pv.wait {
		out = append(out, "provider-variables does not wait")
	}
	if !reflect.DeepEqual(pv.dependsOn, []string{"bootstrap-secrets"}) {
		out = append(out, fmt.Sprintf("provider-variables depends on %v, not [bootstrap-secrets]", pv.dependsOn))
	}
	kit, ok := ks["bootstrap-kit"]
	if !ok {
		return append(out, "no root child bootstrap-kit")
	}
	deps := append([]string(nil), kit.dependsOn...)
	sort.Strings(deps)
	if !reflect.DeepEqual(deps, []string{"bootstrap-secrets", "provider-variables"}) {
		out = append(out, fmt.Sprintf("bootstrap-kit depends on %v, not [bootstrap-secrets provider-variables]", kit.dependsOn))
	}
	first := substituteRef{"ConfigMap", "provider-variables", false}
	if len(kit.substituteFrom) == 0 || kit.substituteFrom[0] != first {
		out = append(out, fmt.Sprintf("bootstrap-kit does not read ConfigMap provider-variables first and not optional: %v", kit.substituteFrom))
	}
	sv := -1
	for i, s := range kit.substituteFrom {
		if s.kind == "ConfigMap" && s.name == "sovereign-variables" {
			sv = i
		}
	}
	if sv < 1 {
		out = append(out, "bootstrap-kit does not read ConfigMap sovereign-variables after provider-variables")
	}
	return out
}

// TestFirstBootToGitCLD202 holds the story's acceptance A8 too: every pack is
// rendered in process as kustomize-controller renders it (ppFluxBuild), so the
// facts need no kustomize binary.
func TestFirstBootToGitCLD202(t *testing.T) {
	root := repoRoot(t)

	// (a) Every pack folder, rendered. (i) Its variables folder builds to the
	// one ConfigMap flux-system/provider-variables. (iii) to (v) That ConfigMap
	// holds exactly the values that left first boot: the eight for huawei and
	// local, for hetzner its hostport key without CILIUM_MTU, and for aws the
	// seven its host-port front door relies on. (ii) The overlay itself, built with the components of
	// provider-pack, holds no object of that name.
	entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(ppProviders)))
	if err != nil {
		t.Fatal(err)
	}
	var packs []string
	for _, e := range entries {
		if e.IsDir() {
			packs = append(packs, e.Name())
		}
	}
	if known := slices.Sorted(maps.Keys(cld202Values)); !slices.Equal(packs, known) {
		t.Errorf("the pack folders are %v; the values are known for %v", packs, known)
	}
	tree := ppRead(t)
	_, components := ppPackSpec(t)
	for _, pack := range packs {
		built, err := ppFluxBuild(ppMem(t, tree), "./"+ppProviders+"/"+pack+"/variables", nil, types.LoadRestrictionsNone)
		// The third cloud also starts its route controller here, in front of
		// the kit (route_controller_first_test.go); no other pack adds anything.
		var docs []map[string]any
		for _, d := range built {
			if pack == "aws" && ppGet(d, "metadata", "name") == rcRelease {
				continue
			}
			docs = append(docs, d)
		}
		if err != nil {
			t.Errorf("%s/variables does not build: %v", pack, err)
		} else if len(docs) != 1 || docs[0]["kind"] != "ConfigMap" || ppGet(docs[0], "metadata", "name") != "provider-variables" || ppGet(docs[0], "metadata", "namespace") != "flux-system" {
			t.Errorf("%s/variables builds %d objects, not the one ConfigMap flux-system/provider-variables: %v", pack, len(docs), docs)
		} else {
			got := map[string]string{}
			data, _ := docs[0]["data"].(map[string]any)
			for key, v := range data {
				s, isString := v.(string)
				if !isString {
					t.Errorf("%s: %s is %T, not a quoted string", pack, key, v)
				}
				got[key] = s
			}
			if want := cld202Values[pack]; !reflect.DeepEqual(got, want) {
				t.Errorf("%s: provider-variables holds %v, want %v", pack, got, want)
			}
		}
		overlay, err := ppFluxBuild(ppMem(t, tree), "./"+ppProviders+"/"+pack, components, types.LoadRestrictionsNone)
		if err != nil {
			t.Errorf("the overlay %s does not build: %v", pack, err)
		}
		for _, d := range overlay {
			if ppGet(d, "metadata", "name") == "provider-variables" {
				t.Errorf("the overlay %s itself holds the %v provider-variables; only its variables folder may", pack, d["kind"])
			}
		}
	}

	// (b) The kit's order and dependency, in every region folder of first boot.
	for _, dir := range rootFolders(t, root) {
		ks := rootKustomizations(t, root, dir)
		if _, kit := ks["bootstrap-kit"]; !kit {
			continue
		}
		for _, p := range cld202Order(ks) {
			t.Errorf("%s: %s", dir, p)
		}
	}
	// The check can fail: each order broken on a copy of the primary folder.
	base := rootKustomizations(t, root, "clusters/_template/root/base-primary")
	for what, breakIt := range map[string]func(map[string]fluxKustomization){
		"no provider-variables": func(m map[string]fluxKustomization) { delete(m, "provider-variables") },
		"bootstrap-kit without dependsOn provider-variables": func(m map[string]fluxKustomization) {
			k := m["bootstrap-kit"]
			k.dependsOn = without(k.dependsOn, "provider-variables")
			m["bootstrap-kit"] = k
		},
		"bootstrap-kit reads provider-variables last": func(m map[string]fluxKustomization) {
			k := m["bootstrap-kit"]
			k.substituteFrom = append(k.substituteFrom[1:], k.substituteFrom[0])
			m["bootstrap-kit"] = k
		},
		"provider-variables optional": func(m map[string]fluxKustomization) {
			k := m["bootstrap-kit"]
			k.substituteFrom[0].optional = true
			m["bootstrap-kit"] = k
		},
		"provider-variables without wait": func(m map[string]fluxKustomization) {
			k := m["provider-variables"]
			k.wait = false
			m["provider-variables"] = k
		},
	} {
		broken := cloneKustomizations(base)
		breakIt(broken)
		if len(cld202Order(broken)) == 0 {
			t.Errorf("the order broken (%s) is not found", what)
		}
	}

	// (c) No moved or dead key in any substitutes file; CILIUM_MTU stays.
	files, err := filepath.Glob(filepath.Join(root, "infra", "providers", "*", "provider-substitutes.yaml.tftpl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no substitutes file found: %v", err)
	}
	gone := regexp.MustCompile(`(?m)^\s*(` + strings.Join(cld202Gone, "|") + `)\s*:`)
	mtu := regexp.MustCompile(`(?m)^CILIUM_MTU: "1450"$`)
	for _, f := range files {
		raw, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(root, f)
		for _, m := range gone.FindAllStringSubmatch(string(raw), -1) {
			t.Errorf("%s still writes %s at first boot", rel, m[1])
		}
		if strings.Contains(rel, "hetzner") && !mtu.Match(raw) {
			t.Errorf("%s no longer writes CILIUM_MTU \"1450\"", rel)
		}
	}
	if !gone.MatchString(`  CILIUM_LB_IPAM_ENABLED: "true"`) {
		t.Error("the key pattern does not find an indented moved key")
	}
}

package firstboot

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"strings"
	"testing"
)

// The testdata values still carry what the packs render today
// (registry_mirror_yaml, k3s_extra_args) beside the small sources the
// program derives the same from; these tests hold the two equal.

func loadLayout(t *testing.T, name string) Values {
	t.Helper()
	v, err := LoadValues(filepath.Join("testdata", name, "values.json"))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestRegistriesEqualTheRenderedDocument(t *testing.T) {
	for _, name := range layouts(t) {
		v := loadLayout(t, name)
		got, err := renderRegistries(v)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if want := chomp(v.Str("registry_mirror_yaml")); got != want {
			t.Errorf("%s: the derived mirror document differs\n--- derived\n%s\n--- rendered by the packs\n%s", name, got, want)
		}
	}
}

// The Sovereign's own registry answers only once its Blueprint is installed,
// and containerd waits its whole dial time on an address that does not answer,
// for each request, before it asks the next one. So while the Sovereign
// consumes from the origin, every name that has a second address asks the
// origin first and the own registry last (SOV-654).
func TestNoNodeWaitsOnTheOwnRegistryWhileItConsumesFromTheOrigin(t *testing.T) {
	for _, name := range layouts(t) {
		v := loadLayout(t, name)
		if v.Vars()["SOVEREIGN_CONSUME"] != "origin" {
			continue
		}
		raw, err := renderRegistries(v)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var doc struct {
			Mirrors map[string]struct {
				Endpoint []string `json:"endpoint"`
			} `json:"mirrors"`
		}
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		own := "https://" + coalesce(v.Str("registry_host"), v.Vars()["LOCAL_REGISTRY_HOST"])
		pairs := 0
		for host, m := range doc.Mirrors {
			if len(m.Endpoint) < 2 {
				continue
			}
			pairs++
			if m.Endpoint[0] == own || m.Endpoint[len(m.Endpoint)-1] != own {
				t.Errorf("%s: %s asks %v: the own registry must come last while SOVEREIGN_CONSUME is origin", name, host, m.Endpoint)
			}
		}
		if pairs == 0 {
			t.Errorf("%s: no name has a second address, so the order is not tested", name)
		}
	}
}

func TestK3sArgsEqualTheRenderedArguments(t *testing.T) {
	for _, name := range layouts(t) {
		v := loadLayout(t, name)
		got, want := strings.Fields(k3sArgs(v)), strings.Fields(v.Str("k3s_extra_args"))
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s: k3s arguments\n--- derived\n%s\n--- rendered by the packs\n%s", name, got, want)
		}
	}
}

func TestRegistriesFromTheirSources(t *testing.T) {
	base := Values{"registry_host": "reg.example", "registry_pull_password": "pw", "variables": map[string]any{
		"SOVEREIGN_CONSUME": "origin", "ORIGIN_REGISTRY_SCHEME": "https", "ORIGIN_REGISTRY_HOST": "origin.example",
		"REGISTRY_PROXY_PROJECTS_JSON": `{"quay.io":"proxy-quay"}`, "ORIGIN_PROXY_ENDPOINTS_JSON": `{"quay.io":"https://edge.example/v2"}`,
	}}
	with := func(change func(Values, map[string]any)) Values {
		v := maps.Clone(base)
		vars := maps.Clone(base["variables"].(map[string]any))
		v["variables"] = vars
		if change != nil {
			change(v, vars)
		}
		return v
	}
	for _, c := range []struct {
		name   string
		v      Values
		want   string
		errHas string
	}{
		{name: "origin with an endpoint of its own", v: with(nil),
			want: `{"configs":{"edge.example":{"auth":{"password":"pw","username":"robot$openova-bot"}}},"mirrors":{"*":{"endpoint":["https://reg.example"]},"origin.example":{"endpoint":["https://origin.example","https://reg.example"]},"quay.io":{"endpoint":["https://edge.example/v2","https://reg.example"],"rewrite":{"(.*)":"proxy-quay/$1"}},"reg.example":{"endpoint":["https://reg.example"]}}}`},
		{name: "local only, host from the variables, user named", v: with(func(v Values, vars map[string]any) {
			delete(v, "registry_host")
			v["registry_pull_user"] = "puller"
			vars["LOCAL_REGISTRY_HOST"], vars["SOVEREIGN_CONSUME"] = "local.example", "local"
		}), want: `{"configs":{},"mirrors":{"*":{"endpoint":["https://local.example"]},"local.example":{"endpoint":["https://local.example"]},"quay.io":{"endpoint":["https://local.example"],"rewrite":{"(.*)":"proxy-quay/$1"}}}}`},
		{name: "the constant proxy list when the variables name none", v: with(func(_ Values, vars map[string]any) {
			delete(vars, "REGISTRY_PROXY_PROJECTS_JSON")
			vars["SOVEREIGN_CONSUME"] = "local"
		}), want: `"xpkg.upbound.io":{"endpoint":["https://reg.example"],"rewrite":{"(.*)":"proxy-xpkg/$1"}}`},
		{name: "the hosted rewrite of ghcr.io", v: with(func(v Values, vars map[string]any) {
			v["registry_hosted_rewrite"] = true
			vars["REGISTRY_PROXY_PROJECTS_JSON"] = `{"ghcr.io":"proxy-ghcr"}`
		}), want: `"rewrite":{"^(openova-io/`},
		{name: "no host", v: with(func(v Values, _ map[string]any) { delete(v, "registry_host") }), errHas: "registry_host"},
		{name: "a list that is no JSON object", v: with(func(_ Values, vars map[string]any) { vars["REGISTRY_PROXY_PROJECTS_JSON"] = "[1]" }), errHas: "REGISTRY_PROXY_PROJECTS_JSON"},
		{name: "an origin endpoint without scheme", v: with(func(_ Values, vars map[string]any) { vars["ORIGIN_PROXY_ENDPOINTS_JSON"] = `{"quay.io":"edge"}` }), errHas: "no scheme and host"},
	} {
		got, err := renderRegistries(c.v)
		switch {
		case c.errHas != "":
			if err == nil || !strings.Contains(err.Error(), c.errHas) {
				t.Errorf("%s: error %v, want one naming %s", c.name, err, c.errHas)
			}
		case err != nil:
			t.Errorf("%s: %v", c.name, err)
		case strings.HasPrefix(c.want, "{") && got != c.want:
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		case !strings.Contains(got, c.want):
			t.Errorf("%s: %s lacks %s", c.name, got, c.want)
		}
	}
}

func TestK3sArgsFromTheirSources(t *testing.T) {
	v := Values{"provider": "cloud-x", "k3s_node_region": "r1", "k3s_provider_label": "true", "k3s_etcd_snapshot_retention": "7", "k3s_small_watch_cache": true}
	want := "--node-label=topology.kubernetes.io/region=r1 --node-label=topology.kubernetes.io/zone=r1 --node-label=catalyst.openova.io/provider=cloud-x" +
		" --kube-apiserver-arg=default-watch-cache-size=200 --kube-apiserver-arg=watch-cache-sizes=secrets#500,configmaps#500 --etcd-snapshot-retention=7"
	if got := k3sArgs(v); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	v["k3s_node_zone"] = "r1-b"
	if got := k3sArgs(v); !strings.Contains(got, "zone=r1-b ") {
		t.Errorf("zone not taken from k3s_node_zone: %s", got)
	}
	if got, want := k3sArgs(Values{"node_roles": []any{"edge"}, "k3s_max_pods": "500"}), "--node-label=catalyst.openova.io/node-role=edge --kubelet-arg=max-pods=500 --kube-controller-manager-arg=node-cidr-mask-size=22"; got != want {
		t.Errorf("more Pods than the constant:\n got %s\nwant %s", got, want)
	}
	if got := k3sArgs(Values{}); got != "" {
		t.Errorf("no sources gave %q", got)
	}
}

package handler

import (
	"reflect"
	"strings"
	"testing"
)

// An Organization's application routes parent the Gateway that carries the
// Organization's listener pair: the console's own Gateway, which the chart
// names in CATALYST_CONSOLE_GATEWAY_NAME / _NAMESPACE for catalyst-api and the
// organization-controller alike. On a Sovereign without console isolation
// that is the shared cilium-gateway; a route on cilium-gateway-console there
// is Accepted by a Gateway that takes no request.

func setConsoleGateway(t *testing.T, name, namespace string) {
	t.Helper()
	t.Setenv("CATALYST_CONSOLE_GATEWAY_NAME", name)
	t.Setenv("CATALYST_CONSOLE_GATEWAY_NAMESPACE", namespace)
}

func httpRouteParentRef(t *testing.T, params map[string]interface{}) map[string]interface{} {
	t.Helper()
	hr, ok := params["httpRoute"].(map[string]interface{})
	if !ok {
		t.Fatalf("no httpRoute block in %#v", params)
	}
	ref, ok := hr["parentRef"].(map[string]interface{})
	if !ok {
		t.Fatalf("no httpRoute.parentRef in %#v", hr)
	}
	return ref
}

func TestDefaultedParameters_OrgApplicationsFollowTheConsoleGateway(t *testing.T) {
	setConsoleGateway(t, "cilium-gateway", "kube-system")
	want := map[string]interface{}{"name": "cilium-gateway", "namespace": "kube-system"}
	pinnedHosts := func() map[string]interface{} {
		return map[string]interface{}{"httpRoute": map[string]interface{}{"hostnames": []interface{}{"x.custom.example"}}}
	}
	for _, bp := range []string{"bp-agenity", "bp-openova-mcp"} {
		for name, explicit := range map[string]map[string]interface{}{"none": nil, "pinned hostnames": pinnedHosts()} {
			got := defaultedParameters(bp, "singleton", "t1.omani.works", "acme", "console.acme.omani.homes", explicit)
			if ref := httpRouteParentRef(t, got); !reflect.DeepEqual(ref, want) {
				t.Errorf("%s, explicit %s: httpRoute.parentRef = %v, want %v", bp, name, ref, want)
			}
		}
	}
}

func TestDefaultedParameters_AgenityGateway(t *testing.T) {
	setConsoleGateway(t, "", "")
	got := defaultedParameters("bp-agenity", "singleton", "t1.omani.works", "acme", "console.acme.omani.homes", nil)
	want := map[string]interface{}{"name": "cilium-gateway-console", "namespace": "kube-system"}
	if ref := httpRouteParentRef(t, got); !reflect.DeepEqual(ref, want) {
		t.Fatalf("default httpRoute.parentRef = %v, want %v", ref, want)
	}

	pinned := map[string]interface{}{"httpRoute": map[string]interface{}{
		"parentRef": map[string]interface{}{"name": "own-gateway", "namespace": "own"},
	}}
	got = defaultedParameters("bp-agenity", "singleton", "t1.omani.works", "acme", "console.acme.omani.homes", pinned)
	if ref := httpRouteParentRef(t, got); ref["name"] != "own-gateway" || ref["namespace"] != "own" {
		t.Fatalf("a caller-pinned parentRef must win, got %v", ref)
	}
	if hosts := got["httpRoute"].(map[string]interface{})["hostnames"]; !reflect.DeepEqual(hosts, []interface{}{"agenity.acme.omani.homes"}) {
		t.Fatalf("hostnames beside a pinned parentRef = %v, want [agenity.acme.omani.homes]", hosts)
	}
}

func TestRenderOrganizationOverlay_InitialApplicationsFollowTheConsoleGateway(t *testing.T) {
	setConsoleGateway(t, "cilium-gateway", "kube-system")
	files, err := renderOrganizationOverlay(d31TestRec(), OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, name := range []string{"bp-wordpress-tenant.yaml", "bp-agenity.yaml", "bp-stalwart-tenant.yaml"} {
		body := files[name]
		if !strings.Contains(body, `name: "cilium-gateway"`+"\n") || !strings.Contains(body, `namespace: "kube-system"`+"\n") {
			t.Errorf("%s: the route must parent kube-system/cilium-gateway:\n%s", name, body)
		}
		if strings.Contains(body, `name: "cilium-gateway-console"`) {
			t.Errorf("%s still parents cilium-gateway-console", name)
		}
	}

	setConsoleGateway(t, "", "")
	files, err = renderOrganizationOverlay(d31TestRec(), OrganizationChartVersions{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, name := range []string{"bp-wordpress-tenant.yaml", "bp-agenity.yaml", "bp-stalwart-tenant.yaml"} {
		if !strings.Contains(files[name], `name: "cilium-gateway-console"`+"\n") {
			t.Errorf("%s: by default the route must parent cilium-gateway-console", name)
		}
	}
}

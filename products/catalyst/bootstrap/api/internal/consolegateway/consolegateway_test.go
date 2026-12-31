package consolegateway

import "testing"

func TestGet(t *testing.T) {
	for _, c := range []struct{ name, namespace, wantName, wantNamespace string }{
		{"", "", DefaultName, DefaultNamespace},
		{" ", " ", DefaultName, DefaultNamespace},
		{"cilium-gateway", "kube-system", "cilium-gateway", "kube-system"},
	} {
		t.Setenv("CATALYST_CONSOLE_GATEWAY_NAME", c.name)
		t.Setenv("CATALYST_CONSOLE_GATEWAY_NAMESPACE", c.namespace)
		if name, namespace := Get(); name != c.wantName || namespace != c.wantNamespace {
			t.Errorf("env %q/%q: Get() = %s/%s, want %s/%s", c.name, c.namespace, namespace, name, c.wantNamespace, c.wantName)
		}
	}
	if ref := ParentRef(); ref["name"] != "cilium-gateway" || ref["namespace"] != "kube-system" {
		t.Errorf("ParentRef() = %v, want kube-system/cilium-gateway", ref)
	}
}

func TestDefaultIsTheIsolatedConsoleGateway(t *testing.T) {
	if DefaultName != "cilium-gateway-console" || DefaultNamespace != "kube-system" {
		t.Fatalf("default = %s/%s: it must stay the organization-controller's default, kube-system/cilium-gateway-console", DefaultNamespace, DefaultName)
	}
}

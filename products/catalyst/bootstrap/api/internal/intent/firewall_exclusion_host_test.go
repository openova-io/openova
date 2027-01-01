package intent

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestAFirewallExclusionNamesOneHost: the definition takes an exclusion for one
// host by its whole name and nothing wider (NET-631), so none can take a rule
// away from every Organization on the Gateway.
func TestAFirewallExclusionNamesOneHost(t *testing.T) {
	object := func(host any) *unstructured.Unstructured {
		exclusion := map[string]any{"id": "search", "ruleIds": []any{int64(942100)}, "pathPrefix": "/search",
			"reason": "the search box takes SQL words", "approvedBy": "jane", "expires": "2027-01-31"}
		if host != nil {
			exclusion["host"] = host
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "compose.openova.io/v1alpha1", "kind": "WebApplicationFirewall",
			"metadata": map[string]any{"name": "public", "namespace": "gateway-system"},
			"spec": map[string]any{"gatewayRef": map[string]any{"name": "public"}, "mode": "detect", "level": int64(1), "failureMode": "closed",
				"ruleSet": map[string]any{"version": "4.14.0"}, "exclusions": []any{exclusion}},
		}}
	}
	if errs := Validate(object("shop.example.invalid")); len(errs) != 0 {
		t.Fatalf("an exclusion for one host is refused: %v", errs)
	}
	for name, host := range map[string]any{
		"no host":             nil,
		"an empty host":       "",
		"every host":          "*",
		"a wildcard":          "*.example.invalid",
		"a zone":              ".example.invalid",
		"two hosts":           "shop.example.invalid,mail.example.invalid",
		"two hosts, a space":  "shop.example.invalid mail.example.invalid",
		"a list":              []any{"shop.example.invalid"},
		"a pattern":           "shop|mail.example.invalid",
		"a name of one label": "shop",
		"a port":              "shop.example.invalid:443",
		"the end of a rule":   `shop.example.invalid" "id:1`,
	} {
		errs := Validate(object(host))
		if len(errs) == 0 || !strings.Contains(errs.ToAggregate().Error(), "host") {
			t.Errorf("%s: %v, want a refusal of the field host", name, errs)
		}
	}
}

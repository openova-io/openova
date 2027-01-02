package firstboot

import (
	"fmt"
	"strings"
)

// requiredKeys are the fields the values contract marks required, in the
// contract's order. A required key must be present; its value may be empty
// where the contract gives empty a meaning (no kubeconfig step, an empty
// release key). A name "variables.<KEY>" is a key of the variables object.
var requiredKeys = []string{
	"deployment_id",
	"catalyst_api_url",
	"kubeconfig_bearer_token",
	"sovereign_fqdn",
	"sovereign_fqdn_slug",
	"sovereign_region_key",
	"sovereign_region_role",
	"region_canonical_label",
	"primary_region_canonical_label",
	"provider",
	"provider_overlay_path",
	"org_name",
	"org_email",
	"parent_domains_yaml",
	"cluster_cidr",
	"service_cidr",
	"node_ip_cmd",
	"node_external_ip_cmd",
	"k3s_version",
	"k3s_server_token",
	"k3s_agent_token",
	"variables",
	"variables.RELEASE_PUBLIC_KEY_B64",
}

// missing returns the required keys the values lack, in the contract's order.
func (v Values) missing() []string {
	vars, _ := v["variables"].(map[string]any)
	var out []string
	for _, k := range requiredKeys {
		present := false
		if inner, ok := strings.CutPrefix(k, "variables."); ok {
			_, present = vars[inner]
		} else {
			_, present = v[k]
		}
		if !present {
			out = append(out, k)
		}
	}
	return out
}

// checkRequired refuses values that lack a required key, with one message
// naming every key missing, and a node_roles that is not a list of role names.
func checkRequired(v Values) error {
	if m := v.missing(); len(m) > 0 {
		return fmt.Errorf("values: missing required keys: %s", strings.Join(m, ", "))
	}
	if err := checkOwnLogin(v); err != nil {
		return err
	}
	return checkRoles(v)
}

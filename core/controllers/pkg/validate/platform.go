package validate

import "strings"

// platformParameters are the parameters the platform writes into an
// Application itself, by Blueprint: the signup funnel's overlay, the install
// routes' defaults, the orders its products' door writes from its own type and
// what the application-controller derives from the Organization. They are no input of an installer, so a Blueprint's
// configSchema need not name them, and an install or an edit that types one of
// them is judged by the schema alone. The application-controller, which reads
// the Application after the platform wrote it, accepts them.
//
// The lockstep tests of the writers are TestPlatformWrittenParametersAreKnown
// and TestEveryValueOfAnOrderIsKnown in the API module: a new value the platform
// writes needs its line here, or a line in the Blueprint's schema.
var platformParameters = map[string][]string{
	"agenity": {
		"sovereignFqdn",
		"openovaMCP.tenantHost",
		"httpRoute.enabled", "httpRoute.hostnames", "httpRoute.parentRef",
		"oidcGate.enabled", "oidcGate.clientId", "oidcGate.allowedGroups", "oidcGate.issuerHost",
		"networkPolicy.enabled", "networkPolicy.ingress.allowGatewayEntity",
	},
	"openova-mcp": {
		"mode", "sovereignFqdn", "organization.tenantHost",
		"httpRoute.hostnames", "httpRoute.parentRef",
	},
	"postgres": {
		"topology.mode", "topology.primary.region", "instance.name",
		"global.openbaoListenerStage",
		"instance.namespace", "instance.storageClass", "instance.resources", "instance.parameters",
		"rolePasswords", "databaseCredentials", "backup",
	},
	"stalwart-tenant": {
		"domain.primary", "domain.mode",
		"ingress.webmail.host", "ingress.webmail.parentRef", "ingress.webmail.tls",
		"adminEmail",
		"keycloak.realmURL", "keycloak.clientID", "keycloak.clientSecretName",
		"keycloak.oidcExternalSecret", "keycloak.oidcAutoProvision",
		"mailboxProvisioner.setupJob",
		"stalwart.resources", "webmail.resources",
	},
	"wordpress-tenant": {
		"global.imageRegistry",
		"orgDomain",
		"oidc.enabled", "oidc.issuerURL", "oidc.clientId", "oidc.clientSecretName", "oidc.defaultRole", "oidc.identityKey",
		"keycloak.realmURL", "keycloak.clientID", "keycloak.clientSecretName",
		"adminUser.email", "adminUser.displayName",
		"gateway.enabled", "gateway.host", "gateway.parentRef",
		"wordpress.resources", "database.cluster.resources",
	},
}

// PlatformParameters returns, as a schema for Unnamed, the names the platform
// writes into an Application of the Blueprint: the list above, the bindings of
// a consumer (`bindings`), and the list of contexts a provider materialises
// (spec.contextSchema.valuesKey).
func PlatformParameters(blueprint string, blueprintSpec map[string]interface{}) map[string]interface{} {
	root := map[string]interface{}{}
	put := func(path string) {
		cur := root
		for _, step := range strings.Split(path, ".") {
			props, _ := cur["properties"].(map[string]interface{})
			if props == nil {
				props = map[string]interface{}{}
				cur["properties"] = props
			}
			next, _ := props[step].(map[string]interface{})
			if next == nil {
				next = map[string]interface{}{}
				props[step] = next
			}
			cur = next
		}
		// The whole value is the platform's, an object or a list.
		cur["additionalProperties"], cur["items"] = true, true
	}
	put("bindings")
	contexts, _ := blueprintSpec["contextSchema"].(map[string]interface{})
	if key, _ := contexts["valuesKey"].(string); key != "" {
		put(key)
	}
	for _, path := range platformParameters[strings.TrimPrefix(blueprint, "bp-")] {
		put(path)
	}
	return root
}

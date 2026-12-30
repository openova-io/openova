package store

// TenantKind discriminates the two kinds of console host /tenant/discover
// answers for: the Sovereign's own console and an Organization's console.
type TenantKind string

const (
	// TenantKindOTECH is the Sovereign's own console host.
	TenantKindOTECH TenantKind = "otech"
	// TenantKindOrg is an Organization's console host.
	TenantKindOrg TenantKind = "org"
)

// TenantRegistration maps one console host to the tenant it serves and the
// Keycloak realm the console signs in against. It is a value only: CTL-207
// deleted the flat-file registry that stored it, and the catalyst-api derives
// every Organization's registration from the Organization object and the
// pipeline record (package orgconsole).
type TenantRegistration struct {
	Host             string     `json:"host"`
	TenantID         string     `json:"tenant_id"`
	KeycloakRealmURL string     `json:"keycloak_realm_url"`
	KeycloakClientID string     `json:"keycloak_client_id"`
	TenantKind       TenantKind `json:"tenant_kind"`

	// OrganizationNamespace is the Organization's namespace on the host
	// cluster; the Org scope keys its writes by it.
	OrganizationNamespace string `json:"org_tenant_namespace,omitempty"`
	// OrgKeycloakAdminURL is the in-cluster admin endpoint of the
	// Organization's Keycloak.
	OrgKeycloakAdminURL string `json:"org_keycloak_admin_url,omitempty"`
	// OrgKeycloakRealmName is the Organization's realm, `org-<subdomain>`.
	OrgKeycloakRealmName string `json:"org_keycloak_realm_name,omitempty"`

	// ServesSignInStep says that the Organization's object reports the host as
	// answering the browser step of the sign-in bridge. Internal to the API.
	ServesSignInStep bool `json:"-"`
}

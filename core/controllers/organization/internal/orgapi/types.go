// Package orgapi defines the Go types mirroring the
// orgs.openova.io/v1 Organization CRD that organization-controller
// reconciles. These mirror products/catalyst/chart/crds/organization.yaml
// 1:1; if either side changes, both sides must change in the same PR.
//
// Per ADR-0001 §2.7 the Organization is the K8s-native parent of the
// vCluster + Keycloak group + Gitea Org triplet — no Postgres
// `tenants` table, no parallel state store. Status fields surface
// reconciliation progress for the operator console.
package orgapi

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersion is the API group/version for the Organization kind.
var GroupVersion = schema.GroupVersion{Group: "orgs.openova.io", Version: "v1"}

// SchemeBuilder is used to add the Organization types to a runtime.Scheme.
var SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

// AddToScheme registers Organization{,List} with the supplied Scheme so
// the controller-runtime manager and its caches can serialize the kind.
var AddToScheme = SchemeBuilder.AddToScheme

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion, &Organization{}, &OrganizationList{})
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}

// Organization is the cluster-scoped CR. See §3.2.1 of
// docs/EPICS-1-6-unified-design.md.
//
// +kubebuilder:resource:scope=Cluster
type Organization struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   OrganizationSpec   `json:"spec"`
	Status OrganizationStatus `json:"status,omitempty"`
}

// OrganizationList is the standard list wrapper.
type OrganizationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Organization `json:"items"`
}

// OrganizationSpec is the user-supplied desired state.
type OrganizationSpec struct {
	// Slug is the canonical lowercase identifier (3-32 chars). Used as
	// the vCluster name, Keycloak group leaf, and Gitea Org name.
	Slug string `json:"slug"`

	// DisplayName is the human-readable name (e.g. "ACME Corp").
	DisplayName string `json:"displayName"`

	// Kind is "customer" (external) or "internal" (department).
	Kind string `json:"kind"`

	// Tier is "org" or "corporate". Drives DMZ-vCluster auto-provisioning
	// in EPIC-5 — out of scope here.
	Tier string `json:"tier"`

	// PlanSlug is the purchased catalog plan slug: the package plan.<slug> of
	// the committed offer, the ConfigMap catalyst-system/commerce-offer
	// (pkg/offer); "flexi" is retired and rendered as s in grow mode
	// (gitops.EffectivePlan). The org-controller sizes the boundary
	// namespace's ResourceQuota + LimitRange by that package's shape
	// (Workstream B, #4292, gitops.planQuotaIn). It SIZES the boundary and
	// never selects it — every Organization on every plan is backed by a
	// dedicated vCluster (founder 2026-09-10). Both CR-minting emitters
	// resolve the plan UUID to this slug before stamping the CR. A slug the
	// offer does not sell, or none, is sized as the offer's smallest package
	// so a legacy CR still gets a cap rather than running uncapped; the
	// condition PlanKnown is False then.
	PlanSlug string `json:"planSlug,omitempty"`

	// BillingMode is "real" | "chargeback" | "showback".
	BillingMode string `json:"billingMode"`

	// CostSources optionally declares GitOps-managed external cost
	// sources synced into the chargeback application's Customer row
	// for this Organization (ADR-0014 D2, EPIC #6723). Empty means the
	// Organization is metered by the platform collector alone. The
	// organization-controller does NOT reconcile this field; it is
	// mirrored here so the typed client round-trip (e.g. the finalizer
	// add's client.Update) carries it instead of erasing it — the same
	// class of trap #4471 documented on clientSecretRef.
	CostSources []OrganizationCostSource `json:"costSources,omitempty"`

	// Commerce optionally records WHAT WAS BOUGHT for this Organization on
	// the SME marketplace (#6971 item 8): the BSS package sku, the BSS
	// add-on SKUs, and the provenance of the price (the billing order).
	// The order row in core/services/billing is the source;
	// core/services/tenant carries it onto `tenant.created`; the provisioning consumer
	// stamps it here; the chargeback OpenOva adapter (PROFILE=sovereign)
	// reads it to attach the Organization's platform Source to its
	// package and add-on lines. No new entity type — the Organization is
	// the entity, these are optional fields on it. A POINTER so an absent
	// block round-trips as absent through the typed client (the #4471
	// value-struct lesson); the organization-controller never writes it and
	// reads only overageMode + growCeiling (they size the ResourceQuota
	// limits). Absent on the sovereign-admin door (no order) and on every
	// Organization that predates the field.
	Commerce *OrganizationCommerce `json:"commerce,omitempty"`

	// SovereignRef is the FQDN of the Sovereign hosting this Org.
	SovereignRef string `json:"sovereignRef"`

	// ParentOrg is the slug of a parent Organization (rare; corporate only).
	ParentOrg string `json:"parentOrg,omitempty"`

	// DefaultEnvironmentType is one of prod|stg|uat|dev|poc.
	DefaultEnvironmentType string `json:"defaultEnvironmentType,omitempty"`

	// Suspended is the billing-enforcement flag (products/chargeback
	// DESIGN.md §9.7), set ONLY by the sovereign-admin API's operator-only
	// suspend / resume routes. While true the controller parks the per-Org
	// Flux reconciliation (spec.suspend on the per-Org Kustomizations) and
	// reports a Suspended=True condition; SuspendReason says why. Mirrored
	// here so a typed round-trip carries it instead of erasing it — the
	// same trap #4471 documented on clientSecretRef.
	Suspended     bool   `json:"suspended,omitempty"`
	SuspendReason string `json:"suspendReason,omitempty"`

	// OverageStoppedUntil is the BSS spend-limit flag (products/chargeback
	// DESIGN.md §22.11, #6971): the grow Organization's accrued usage above
	// its package reached spec.commerce.spendLimitMonth, so until this
	// instant — the next billing-period start, RFC3339 UTC — the controller
	// renders the Organization as capped (the package headline on the
	// ResourceQuota limits and the package disk on the app-storage quota).
	// Set and cleared ONLY by the sovereign-admin API's ServiceAccount
	// routes POST /api/v1/internal/organizations/{id}/overage-stop and
	// .../overage-resume, which the chargeback application calls. The
	// controller does not need the clear: once the instant has passed it
	// renders grow again on its own (it requeues at the instant).
	// OverageStopReason says why, for the operator reading the CR.
	OverageStoppedUntil string `json:"overageStoppedUntil,omitempty"`
	OverageStopReason   string `json:"overageStopReason,omitempty"`

	// AgentPodModelProvider (SEC-627) lets the Organization's agent Pods reach
	// four names of the model provider on 443. Absent = off.
	AgentPodModelProvider bool `json:"agentPodModelProvider,omitempty"`

	// Owners is the initial owner roster.
	Owners []OrganizationOwner `json:"owners"`

	// Identity holds optional federation config — empty means use the
	// Sovereign's own Keycloak realm.
	Identity OrganizationIdentity `json:"identity,omitempty"`

	// TenantPublic optionally exposes the Org's installed product on a
	// per-tenant public hostname. When set the organization-controller
	// renders a Gateway-API HTTPRoute in the Org's namespace pointing at
	// the supplied backend Service. When empty (the zero value) the
	// controller skips the HTTPRoute step — Orgs that don't yet have a
	// product installed (or that are accessed only via the per-Sovereign
	// console wildcard `*.<sovFQDN>`) keep working unchanged.
	//
	// The motivating use case (issue #1629 follow-up) is the
	// `<slug>.omani.homes` family of tenant hostnames: PowerDNS now
	// resolves them via the org-pool parent zone reconciler, but no
	// HTTPRoute was attaching them to the tenant's WordPress install.
	// Without this struct that traffic 404s at the Cilium Gateway.
	TenantPublic OrganizationTenantPublic `json:"tenantPublic,omitempty"`
}

// OrganizationTenantPublic is the per-tenant public-hostname binding
// the organization-controller renders into an HTTPRoute on Ready Orgs.
//
// All fields are optional at the CRD level — the controller treats an
// empty ParentDomain as "do not render". Defaulting rules:
//
//   - Subdomain defaults to spec.slug.
//   - BackendPort defaults to 80 (the conventional HTTP port WordPress,
//     Nextcloud, GitLab, BookStack, and Ghost all listen on inside the
//     vCluster).
//
// Per docs/INVIOLABLE-PRINCIPLES.md #4 no value is hardcoded inside the
// renderer — every knob flows through the CR.
type OrganizationTenantPublic struct {
	// ParentDomain is the apex zone the per-tenant hostname lives
	// under (e.g. "omani.homes"). Sovereign-wide parentZones lists the
	// pool of valid candidates; this field picks one specific apex per
	// Organization. Required to render the HTTPRoute — empty disables
	// the whole TenantPublic feature for this Org.
	ParentDomain string `json:"parentDomain,omitempty"`

	// Subdomain is the leftmost label of the per-tenant hostname.
	// Defaults to spec.slug when empty so the canonical
	// `<slug>.<parentDomain>` hostname renders without extra config.
	Subdomain string `json:"subdomain,omitempty"`

	// BackendService is the Service name the HTTPRoute routes "/" to —
	// e.g. `wordpress` for an in-cluster WordPress install, or the
	// vCluster-synced `wordpress-x-<slug>-x-vcluster` name when the
	// product lives inside a vCluster. The Service MUST resolve in the
	// Org's host namespace (= spec.slug) so the HTTPRoute backendRefs
	// don't need cross-namespace ReferenceGrants.
	BackendService string `json:"backendService,omitempty"`

	// BackendPort is the Service port number to route to. Defaults to
	// 80 when zero.
	BackendPort int32 `json:"backendPort,omitempty"`

	// Product is an operator-meaningful tag carried on the rendered
	// HTTPRoute's labels (e.g. "wordpress", "nextcloud", "gitlab").
	// Surfaced on the access-matrix UI so operators can filter routes
	// by installed product. Optional — empty just omits the label.
	Product string `json:"product,omitempty"`

	// PassthroughHosts (NET-195) are the leftmost labels of hosts
	// <label>.<subdomain>.<parentDomain> that the console Gateway serves by
	// TLS passthrough: the back end terminates TLS and verifies a client
	// certificate itself (PRD-050, outcome B). Letters and digits only;
	// "console" is never passed through. Empty for an Org that needs none.
	PassthroughHosts []string `json:"passthroughHosts,omitempty"`

	// OwnDomain (CTL-208) is the domain the Organization brought itself
	// (e.g. "acme.com"); its console lives at console.<ownDomain>. Set by
	// the signup funnel for an own-domain Org, empty otherwise. It does not
	// switch the TenantPublic route on: ParentDomain still does that.
	OwnDomain string `json:"ownDomain,omitempty"`

	// OwnDomainTargets (CTL-208) are the names console.<ownDomain> may be a
	// CNAME to: the Sovereign's own name and its parent-domain pool, as the
	// funnel knew them when the Org signed up. The controller reports the
	// check as the OwnDomainValidated condition.
	OwnDomainTargets []string `json:"ownDomainTargets,omitempty"`
}

// OrganizationCostSource is one GitOps-declared external cost source
// (spec.costSources[]) synced into the chargeback application
// (ADR-0014 D2/D8). The chargeback OpenOva adapter upserts one
// cost_source per entry, keyed (customer, kind, region, projectId). The
// project's read-only credential is entered in the chargeback application;
// the Organization never names one.
type OrganizationCostSource struct {
	// Kind is the cost-source kind, the kind a chargeback collector serves;
	// the chargeback application marks a source of any other kind failed.
	Kind string `json:"kind"`
	// Region is the cloud region of the project.
	Region string `json:"region"`
	// ProjectID is the cloud project id metered for this Organization.
	ProjectID string `json:"projectId"`
}

// OrganizationCommerce is spec.commerce — the purchase an Organization was
// created from (#6971 item 8). Every field is optional; the block itself
// is absent when the Organization was not created from a marketplace
// order. Field paths the chargeback OpenOva adapter reads:
//
//	spec.commerce.packageSKU   — BSS package sku, e.g. "plan.m"
//	spec.commerce.addons[]     — BSS add-on SKUs, e.g. "addon.backup"
//	spec.commerce.priceSource  — "catalog" | "bss:<price_book>@<prices_as_of>"
//	spec.commerce.orderID      — the billing order row (provenance)
//
// Addons carries BSS SKUs ONLY — catalog add-on ids the storefront may
// have mixed into the same cart list are filtered out by the emitters
// (events.BSSAddonSKUs), so a reader can attach every entry to a BSS
// add-on line without a second lookup.
//
// The overage fields (founder model, 2026-10-10) record what the package
// does when the Organization's usage passes its headline:
//
//	spec.commerce.overageMode     — "capped" (the default when empty: the
//	                                ResourceQuota limits are the headline) or
//	                                "grow" (the limits are raised to
//	                                growCeiling; usage above the headline is
//	                                billed in arrears by BSS)
//	spec.commerce.growCeiling     — the grow ceiling; absent = the XL shape
//	spec.commerce.spendLimitMonth — OMR per month the customer allows the
//	                                overage to reach, a money string
//	                                ("25.000"); stored and published here,
//	                                read and enforced by BSS (on reaching it
//	                                BSS stamps spec.overageStoppedUntil)
//	spec.commerce.prepaidAmount   — OMR the checkout collected for the
//	                                package and its BSS add-ons ("4.490");
//	                                BSS credits it on the Organization's
//	                                first statement so the first period is
//	                                never charged twice
//
// The organization-controller DOES read overageMode + growCeiling: they size
// the ResourceQuota limits it renders (gitops.Inputs.OverageMode /
// GrowCeilingCPU / GrowCeilingMemory / GrowCeilingDisk). It does not read
// spendLimitMonth or prepaidAmount.
type OrganizationCommerce struct {
	PackageSKU      string                   `json:"packageSKU,omitempty"`
	Addons          []string                 `json:"addons,omitempty"`
	PriceSource     string                   `json:"priceSource,omitempty"`
	OrderID         string                   `json:"orderID,omitempty"`
	OverageMode     string                   `json:"overageMode,omitempty"`
	GrowCeiling     *OrganizationGrowCeiling `json:"growCeiling,omitempty"`
	SpendLimitMonth string                   `json:"spendLimitMonth,omitempty"`
	PrepaidAmount   string                   `json:"prepaidAmount,omitempty"`
}

// Overage modes for spec.commerce.overageMode. Empty reads as
// OverageModeCapped.
const (
	OverageModeCapped = "capped"
	OverageModeGrow   = "grow"
)

// OrganizationGrowCeiling is spec.commerce.growCeiling — the most a "grow"
// package may reach. Each value is >= the package headline (the order path
// validates that; the renderer clamps again). A zero field means "not set":
// the renderer uses the XL headline for it (twice it on XL). DiskGB sizes the
// in-vCluster app-storage quota in grow mode (gitops.Inputs.GrowCeilingDisk);
// BandwidthMbps is stored and published for BSS — no bandwidth cap renders.
type OrganizationGrowCeiling struct {
	VCPU          float64 `json:"vcpu,omitempty"`
	MemoryGB      float64 `json:"memoryGB,omitempty"`
	DiskGB        float64 `json:"diskGB,omitempty"`
	BandwidthMbps float64 `json:"bandwidthMbps,omitempty"`
}

// OrganizationOwner is an entry in spec.owners.
type OrganizationOwner struct {
	Email string `json:"email"`
	Role  string `json:"role"` // owner|admin|developer|viewer
	// InvitedUntil is the last day of an invitation the person has not accepted
	// yet; absent, the person is in.
	InvitedUntil string `json:"invitedUntil,omitempty"`
	// Environments are those in which a developer changes Applications. The
	// API judges them at each change; nothing is projected from them.
	Environments []string `json:"environments,omitempty"`
}

// People are the entries of spec.owners who are in. Who has not accepted the
// invitation yet has no account, no group and no grant: every projection of the
// roster takes the people from here.
func (s *OrganizationSpec) People() []OrganizationOwner {
	people := make([]OrganizationOwner, 0, len(s.Owners))
	for _, o := range s.Owners {
		if o.InvitedUntil == "" {
			people = append(people, o)
		}
	}
	return people
}

// OrganizationIdentity holds federation config; preserves unknown
// fields per the CRD's x-kubernetes-preserve-unknown-fields.
type OrganizationIdentity struct {
	FederationProvider string                     `json:"federationProvider,omitempty"`
	FederationConfig   OrganizationFederationConf `json:"federationConfig,omitempty"`
}

// OrganizationFederationConf is the federation config struct mirroring
// the CRD shape. Plaintext secrets NEVER come through this struct —
// only a SealedSecret reference.
//
// Slice F2 (#1098) extends the field set with the OIDC endpoint URLs
// and tenant identifier needed by the Keycloak IdP CRUD path. The
// existing Issuer + ClientID + ClientSecretRef trio remains the
// minimum-viable shape for generic OIDC federation; the four new
// fields (TenantID, AuthorizationURL, TokenURL, JwksURL) are required
// for Azure-AD federation specifically since Microsoft's OIDC
// discovery endpoint scopes per-tenant. ClaimMappers carries the
// upstream-claim → Catalyst-attribute table that Keycloak materializes
// as IdentityProviderMappers (one per row).
type OrganizationFederationConf struct {
	Issuer          string                          `json:"issuer,omitempty"`
	ClientID        string                          `json:"clientId,omitempty"`
	ClientSecretRef OrganizationClientSecretRefSpec `json:"clientSecretRef,omitempty"`

	// TenantID is the Azure AD tenant UUID (or equivalent for other
	// IdPs). Empty for generic OIDC IdPs. Used solely as a tag on
	// the rendered Keycloak Config map for operator-debug; Keycloak
	// itself derives the tenant from the discovery URLs.
	TenantID string `json:"tenantId,omitempty"`

	// AuthorizationURL is the OIDC `authorization_endpoint`. For
	// Azure AD: https://login.microsoftonline.com/{tenantId}/oauth2/v2.0/authorize
	AuthorizationURL string `json:"authorizationUrl,omitempty"`

	// TokenURL is the OIDC `token_endpoint`.
	TokenURL string `json:"tokenUrl,omitempty"`

	// JwksURL is the OIDC `jwks_uri`. Keycloak validates ID-token
	// signatures against the JWKs published here.
	JwksURL string `json:"jwksUrl,omitempty"`

	// ClaimMappers maps upstream IdP claims (oid/upn/groups for Azure AD;
	// sub/email/groups for generic OIDC) to Catalyst's internal claim
	// shape. Each entry materializes as one Keycloak
	// IdentityProviderMapper of type `oidc-user-attribute-idp-mapper`.
	ClaimMappers []OrganizationClaimMapper `json:"claimMappers,omitempty"`
}

// OrganizationClaimMapper is one row of the upstream-claim → Catalyst-
// attribute mapping table.
type OrganizationClaimMapper struct {
	// Src is the upstream IdP claim name (e.g. "oid", "upn", "groups").
	Src string `json:"src"`
	// Dest is the Catalyst user-attribute name (e.g. "openova.io/external-id",
	// "email", "openova.io/groups"). Matches Keycloak's
	// `user.attribute` config key on `oidc-user-attribute-idp-mapper`.
	Dest string `json:"dest"`
}

// OrganizationClientSecretRefSpec is a SealedSecret pointer (name + key).
// The K8s Secret named `Name` MUST live in the catalyst-controllers
// namespace (where organization-controller runs) so the controller's
// ClusterRole `secrets:get` rule can read the value at reconcile time.
type OrganizationClientSecretRefSpec struct {
	Name string `json:"name,omitempty"`
	Key  string `json:"key,omitempty"`
}

// OrganizationStatus is the controller-managed reconciliation summary.
type OrganizationStatus struct {
	VCluster           VClusterStatus      `json:"vcluster,omitempty"`
	KeycloakGroup      KeycloakGroupStatus `json:"keycloakGroup,omitempty"`
	PerOrgRealm        PerOrgRealmStatus   `json:"perOrgRealm,omitempty"`
	GiteaOrg           GiteaOrgStatus      `json:"giteaOrg,omitempty"`
	IacBootstrap       IacBootstrapStatus  `json:"iacBootstrap,omitempty"`
	Conditions         []Condition         `json:"conditions,omitempty"`
	ObservedGeneration int64               `json:"observedGeneration,omitempty"`
}

// PerOrgRealmStatus surfaces the Organization's own Keycloak realm
// (ADR-0069), which its applications sign in with; it is not the group in the
// Sovereign realm (KeycloakGroupStatus). Ready means that the controller read
// the whole realm back as it should be; a later look that fails leaves it Ready
// and names its error in `lastError`. Failed carries the piece that could not be
// brought there in `lastError` and is tried again. Disabled means the
// installation keeps no realms for Organizations.
//
// The `realmName` equals the Org slug on success — surfaced so the
// operator console can deep-link to `auth.<sov>/admin/<realmName>/console`.
type PerOrgRealmStatus struct {
	// RealmName is the provisioned realm name (== spec.slug on success).
	RealmName string `json:"realmName,omitempty"`

	// State is one of Ready | Failed | Disabled.
	State string `json:"state,omitempty"`

	// LastError carries the most recent failure message when State=Failed. With
	// State=Ready it is why the last look at the realm failed, or the regions
	// whose applications cannot be registered yet, and the accounts that wait
	// for a person. At most 4096 characters, whole sentences.
	LastError string `json:"lastError,omitempty"`
}

// IacBootstrapStatus surfaces the per-Org IaC repo bootstrap state
// (ADR-0009 + G117.3 / W2.C3). The controller transitions through
// Pending → Provisioning → Ready on success, or → Failed on hard error
// (with `lastError` populated and a controller-runtime requeue).
//
// The `repoURL` is the canonical HTTPS URL surfaced on the operator
// console's "View IaC repo" link. `robotUsername` lets the operator
// grep audit logs by author (e.g. when a misconfigured PR lands).
type IacBootstrapStatus struct {
	// State is one of Pending | Provisioning | Ready | Failed.
	State string `json:"state,omitempty"`

	// RepoURL is the canonical HTTPS URL of the per-Org IaC repo —
	// e.g. "https://gitea.t01.omani.works/acme/iac".
	RepoURL string `json:"repoURL,omitempty"`

	// RobotUsername is the per-Org Gitea robot user's login name —
	// `<slug>-iac-bot`.
	RobotUsername string `json:"robotUsername,omitempty"`

	// LastError carries the most recent failure message when State=Failed.
	// Truncated to 1024 chars so the CR fits comfortably under the
	// 1MiB etcd cap even with thousands of consecutive failures.
	LastError string `json:"lastError,omitempty"`

	// TeardownTries counts the failed tries of the robot's teardown while
	// the Organization is deleted, and NextTeardownTry (RFC 3339, UTC) is
	// the earliest time of the next try: the wait doubles from 30 seconds
	// up to 10 minutes. Both are empty while no teardown has failed.
	TeardownTries   int    `json:"teardownTries,omitempty"`
	NextTeardownTry string `json:"nextTeardownTry,omitempty"`
}

// VClusterStatus surfaces vCluster reconciliation state.
type VClusterStatus struct {
	Name        string `json:"name,omitempty"`
	HostCluster string `json:"hostCluster,omitempty"`
	Phase       string `json:"phase,omitempty"` // Pending|Provisioning|Ready|Failed
}

// KeycloakGroupStatus surfaces the Keycloak group ID + path + realm.
type KeycloakGroupStatus struct {
	ID    string `json:"id,omitempty"`
	Path  string `json:"path,omitempty"`
	Realm string `json:"realm,omitempty"`
}

// GiteaOrgStatus lists the Gitea Org name and its reconciled repos.
type GiteaOrgStatus struct {
	Name  string   `json:"name,omitempty"`
	Repos []string `json:"repos,omitempty"`
}

// Condition is the standard K8s-style condition.
type Condition struct {
	Type               string      `json:"type"`
	Status             string      `json:"status"` // True|False|Unknown
	Reason             string      `json:"reason,omitempty"`
	Message            string      `json:"message,omitempty"`
	LastTransitionTime metav1.Time `json:"lastTransitionTime,omitempty"`
}

// DeepCopyObject implements runtime.Object — required so the
// controller-runtime client can manipulate Organizations through the
// generic interface. Generated DeepCopy code is intentionally inlined
// here (a 4-field struct doesn't justify pulling in deepcopy-gen).
func (o *Organization) DeepCopyObject() runtime.Object {
	if o == nil {
		return nil
	}
	out := &Organization{}
	o.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies the receiver into out.
func (o *Organization) DeepCopyInto(out *Organization) {
	*out = *o
	out.TypeMeta = o.TypeMeta
	o.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	o.Spec.DeepCopyInto(&out.Spec)
	o.Status.DeepCopyInto(&out.Status)
}

// DeepCopyObject for OrganizationList.
func (l *OrganizationList) DeepCopyObject() runtime.Object {
	if l == nil {
		return nil
	}
	out := &OrganizationList{}
	out.TypeMeta = l.TypeMeta
	l.ListMeta.DeepCopyInto(&out.ListMeta)
	if l.Items != nil {
		out.Items = make([]Organization, len(l.Items))
		for i := range l.Items {
			l.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
	return out
}

// DeepCopyInto for OrganizationSpec.
func (s *OrganizationSpec) DeepCopyInto(out *OrganizationSpec) {
	*out = *s
	if s.Owners != nil {
		out.Owners = make([]OrganizationOwner, len(s.Owners))
		copy(out.Owners, s.Owners)
		for i := range out.Owners {
			out.Owners[i].Environments = append([]string(nil), s.Owners[i].Environments...)
		}
	}
	if s.CostSources != nil {
		out.CostSources = make([]OrganizationCostSource, len(s.CostSources))
		copy(out.CostSources, s.CostSources)
	}
	if s.TenantPublic.PassthroughHosts != nil {
		out.TenantPublic.PassthroughHosts = append([]string(nil), s.TenantPublic.PassthroughHosts...)
	}
	if s.TenantPublic.OwnDomainTargets != nil {
		out.TenantPublic.OwnDomainTargets = append([]string(nil), s.TenantPublic.OwnDomainTargets...)
	}
	if s.Commerce != nil {
		c := *s.Commerce
		if s.Commerce.Addons != nil {
			c.Addons = make([]string, len(s.Commerce.Addons))
			copy(c.Addons, s.Commerce.Addons)
		}
		if s.Commerce.GrowCeiling != nil {
			g := *s.Commerce.GrowCeiling
			c.GrowCeiling = &g
		}
		out.Commerce = &c
	}
	s.Identity.DeepCopyInto(&out.Identity)
}

// DeepCopyInto for OrganizationIdentity. Slice F2 added the
// ClaimMappers slice on OrganizationFederationConf so a flat shallow
// copy no longer suffices.
func (i *OrganizationIdentity) DeepCopyInto(out *OrganizationIdentity) {
	*out = *i
	if i.FederationConfig.ClaimMappers != nil {
		out.FederationConfig.ClaimMappers = make([]OrganizationClaimMapper, len(i.FederationConfig.ClaimMappers))
		copy(out.FederationConfig.ClaimMappers, i.FederationConfig.ClaimMappers)
	}
}

// DeepCopyInto for OrganizationStatus.
func (s *OrganizationStatus) DeepCopyInto(out *OrganizationStatus) {
	*out = *s
	if s.Conditions != nil {
		out.Conditions = make([]Condition, len(s.Conditions))
		for i := range s.Conditions {
			out.Conditions[i] = s.Conditions[i]
			out.Conditions[i].LastTransitionTime = *s.Conditions[i].LastTransitionTime.DeepCopy()
		}
	}
	if s.GiteaOrg.Repos != nil {
		out.GiteaOrg.Repos = make([]string, len(s.GiteaOrg.Repos))
		copy(out.GiteaOrg.Repos, s.GiteaOrg.Repos)
	}
}

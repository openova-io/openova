// Package orgslug holds which slug a new Organization may take. The tenant
// service (sign-up) and catalyst-api (the console's create, and the write of
// every Organization file) ask the same function, so no door knows another list.
package orgslug

import (
	"fmt"
	"strings"
)

// reservedSlugs are the slugs no Organization may take: platform names,
// provider codes, retired zone codes, environment types, every namespace of
// the bootstrap kit and those the platform and Kubernetes make beside it, the
// groups and roles of the Sovereign's realm (the slug also names the
// Organization's group there), and the platform's own sign-in realms and Gitea
// Orgs (a Sovereign whose realm has another name gives it in
// Handler.SignInRealm of the tenant service and in CATALYST_KC_REALM of the
// API). An Organization's slug names its namespace on the host cluster, its
// sign-in realm and its Gitea Org, so a slug equal to one of the platform's
// would take that one over. The words are those of the not.enum list of spec.slug in
// products/catalyst/chart/crds/organization.yaml without the words that name
// a cloud provider: the Organization kind refuses those on its own, and
// shared code names no provider. scripts/check-reserved-slugs.py keeps both
// lists in step with clusters/_template/bootstrap-kit/placement.yaml and with
// the realm names of the charts and of the Go code.
var reservedSlugs = func() map[string]bool {
	m := map[string]bool{}
	for _, s := range strings.Fields(`
		system flux crossplane catalyst gitea
		oci aws gcp azure contabo
		rtz dmz mgt mgmt prod stg uat dev poc
		monitoring ingress default edge platform org-services
		alloy ate-system atespaces axon catalyst-infra catalyst-system cert-manager chargeback cluster-autoscaler
		cnpg cnpg-system coraza crossplane-system dragonfly external-dns
		external-secrets-system falco flux-system grafana guacamole harbor
		keycloak kube-system kyverno loki machine-ops mimir model-gateway model-serving nats-system newapi notification
		oidc-gate openbao opentelemetry ops-records powerdns powerdns-admin reflector
		reloader seaweedfs shared-data sigstore-system sso-bridge
		tempo trivy-system valkey velero vllm vpa
		admin catalyst-admin catalyst-developer catalyst-operator catalyst-owner catalyst-viewer
		developer openova-users operator org-admin org-admins org-ops org-viewers owner sovereign-admin sovereign-admins sovereign-ops
		sovereign-viewers viewer
		sovereign master openova catalog-sovereign
		catalyst-policy-exceptions gateway-system knative-serving kube-node-lease kube-public
		local-path-storage openova-system vcluster-system
	`) {
		m[s] = true
	}
	return m
}()

// hostLabels are the first labels of the hosts the platform serves under a
// Sovereign's name, beside those that reservedSlugs holds already. They are
// refused to a NEW Organization only and are not in the kind's list: a rule of
// the kind would also refuse each later change of an Organization that has
// such a slug since before the rule.
var hostLabels = map[string]bool{
	"api": true, "app": true, "auth": true, "bao": true, "console": true,
	"docs": true, "hubble": true, "imap": true, "k8s": true, "mail": true,
	"marketplace": true, "mcp": true, "models": true, "pdns": true,
	"pdns-admin": true, "registry": true, "smtp": true, "sso-probe": true,
	"status": true, "vault": true, "vpn": true, "www": true,
}

// registryProjects are the platform's own projects of a Sovereign's registry,
// beside those called proxy-<registry>, which hold the images of other
// registries. An Organization's images stand in the project of its name, so a
// NEW Organization takes none of them; like hostLabels they are not in the
// kind's list. registryProjects of platform/harbor/chart/values.yaml names those
// each Sovereign creates; a test of catalyst-api's agentproject reads it and
// holds them here and in the admission policy organization-image-path.
var registryProjects = map[string]bool{
	"library": true, "node-artifacts": true, "nvidia": true, "openova-io": true, "release": true,
}

const proxyProject = "proxy-"

// Reserved says that slug is a word of the platform, on every Sovereign.
func Reserved(slug string) bool {
	return reservedSlugs[slug] || hostLabels[slug] || RegistryProject(slug)
}

// RegistryProject says that the project slug of a Sovereign's registry is the
// platform's own. An Organization from before the rule may have such a name; the
// images there are not its own.
func RegistryProject(slug string) bool {
	return registryProjects[slug] || strings.HasPrefix(slug, proxyProject)
}

// PlatformNamespace says that no Organization of any age has slug: the kind
// refuses the word, and every namespace of the platform is one. A word that is
// refused to a new Organization only (hostLabels, registryProjects) is not.
func PlatformNamespace(slug string) bool { return reservedSlugs[slug] }

// Words returns every whole word Reserved refuses, for the tests of the doors.
func Words() []string {
	out := make([]string, 0, len(reservedSlugs)+len(hostLabels)+len(registryProjects))
	for w := range reservedSlugs {
		out = append(out, w)
	}
	for w := range hostLabels {
		out = append(out, w)
	}
	for w := range registryProjects {
		out = append(out, w)
	}
	return out
}

// Refusal returns the plain line that refuses slug to a new Organization, or
// "". parentDomain is the domain the Organization gets its zone in, "" when it
// brings its own; sovereign is the Sovereign's own name, "" where the caller
// serves none; domains are the parent domains the Sovereign serves
// Organizations under. A slug is refused when it is a word of the platform, the
// first label of the Sovereign's name, or when <slug>.<parentDomain> is or holds
// the Sovereign's name or one of the domains: the hosts there are the platform's
// or those of the Organizations of that domain.
func Refusal(slug, parentDomain, sovereign string, domains ...string) string {
	slug, parentDomain, sovereign = normal(slug), normal(parentDomain), normal(sovereign)
	if Reserved(slug) {
		return fmt.Sprintf("the name %q is reserved for the platform. Choose another name.", slug)
	}
	label, _, _ := strings.Cut(sovereign, ".")
	zone := slug + "." + parentDomain
	holds := func(name string) bool {
		return parentDomain != "" && (name == zone || strings.HasSuffix(name, "."+zone))
	}
	if sovereign != "" && slug == label || holds(sovereign) {
		return fmt.Sprintf("the name %q is the name of this Sovereign: every host under it belongs to the platform. Choose another name.", slug)
	}
	for _, d := range domains {
		if d = normal(d); holds(d) {
			return fmt.Sprintf("the name %q is taken by %s, a domain this Sovereign serves other Organizations under. Choose another name.", slug, d)
		}
	}
	return ""
}

func normal(s string) string { return strings.Trim(strings.ToLower(strings.TrimSpace(s)), ".") }

// Package handler — organization_gitops.go: the Helm values of an
// Organization's initial Applications (bp-wordpress-tenant,
// bp-stalwart-tenant, bp-agenity), which InstallInitialApplications passes
// to the console's create function. An Organization runs no gateway or
// proxy shell of its own (AIP-181).
//
// CTL-208: nothing here is committed any more. The org-controller owns
// every object of an Organization (Namespace, Keycloak, Certificate), and
// the flux-system/org-tenants source that applied the old overlay is gone.
// Per Inviolable Principle #4 every chart version is read from env.
package handler

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/orgsignin"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/consolegateway"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/sovvars"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/yamltext"
)

// DefaultOrganizationGitOpsWriter is the production OrganizationOverlayRenderer:
// it renders the values of the initial Applications and writes nothing.
// Tests inject a stub.
type DefaultOrganizationGitOpsWriter struct {
	// ChartVersions maps each bp-* chart slug to the SemVer the
	// generator emits. Per Inviolable Principle 4 these are read from
	// env at startup; the orchestrator caller is expected to provide
	// non-empty values when wiring.
	ChartVersions OrganizationChartVersions

	// ImageRegistry answers the image registry for the configured host; nil
	// reads the variables document of this cluster.
	ImageRegistry func(configured string) (upstream.ImageRegistry, error)
}

// OrganizationChartVersions enumerates the SemVer strings the renderer
// emits for each bp-* HelmRelease. The wiring (main.go) reads each from
// env (CATALYST_ORG_BP_WORDPRESS_VER, CATALYST_ORG_BP_STALWART_VER); when
// any is empty the renderer falls back to "*".
type OrganizationChartVersions struct {
	WordPress string
	Stalwart  string
	// Agenity — the per-Org agentic dashboard (bp-agenity, #4180). Read
	// from CATALYST_ORG_BP_AGENITY_VER; when empty it falls back to the
	// BOUNDED range agenityChartConstraint (NOT "*"). Unlike every other
	// per-Org chart, the bp-agenity OCI repo was historically polluted by
	// the dashboard IMAGE (tag == appVersion 0.9.x) squatting the CHART
	// repo before #4706 moved the image to ghcr.io/openova-io/agenity — an
	// unbounded "*" resolves the HIGHEST semver tag and wrongly picks that
	// 1-descriptor image over the real chart (#4922). See
	// agenityChartConstraint.
	Agenity string
}

// orgTenantTemplateData is the input the rendering templates consume.
type orgTenantTemplateData struct {
	TenantID  string
	Subdomain string
	Namespace string
	// VClusterName — retained for the store record + back-compat, but as
	// of #4188 NO overlay template renders it. The per-Org vCluster is
	// owned by the CRD org-controller (chart vcluster@0.33.x, ns
	// <subdomain>); this path stopped emitting the legacy
	// vc-<subdomain>@0.19.x duplicate. Do NOT wire a new template to it.
	VClusterName string
	OTECHFQDN    string
	// ParentDomain — the chosen org-pool parent (multi-domain
	// Sovereign per epic #825). Falls back to OTECHFQDN for
	// single-domain back-compat. The console/wordpress/mail/keycloak
	// hosts are all derived from this zone.
	ParentDomain  string
	ConsoleHost   string
	WordPressHost string
	MailHost      string
	// AgenityHost — the per-Org agentic dashboard host
	// (agenity.<slug>.<pool>), derived from ConsoleHost by swapping the
	// `console.` prefix. Drives bp-agenity's httpRoute.hostnames so the
	// chart attaches the route to the Organization's Gateway (#4180).
	AgenityHost   string
	AdminEmail    string
	CompanyName   string
	DomainMode    string
	BYODomain     string
	IsBYO         bool
	ChartVersions OrganizationChartVersions

	// VClusterImageRegistry is the registry host the per-tenant app images
	// pull through: the configured origin host
	// (CATALYST_VCLUSTER_IMAGE_REGISTRY, the same setting the
	// organization-controller has) until the cutover has moved the region to
	// the Sovereign's own registry, that registry's host afterwards
	// (imageRegistryOf). The WordPress release takes it as
	// `global.imageRegistry: <registry>/proxy-dockerhub`: the policy
	// harbor-proxy-pull denies an image outside `*/proxy-*/*` (#3785).
	VClusterImageRegistry string

	// Purchase — the ratio-sized resources of every container the customer's
	// purchase charts size through values (organization_purchase_sizing.go,
	// #7067): request = limit / the plan overcommit. Addressed from the
	// templates as (index .Purchase "<key>").
	Purchase map[string]purchaseShape

	// The Gateway the routes parent to: consolegateway.Get.
	Gateway          string
	GatewayNamespace string
	// SignInIssuer is the address of the Organization's own sign-in, from the
	// rule the two controllers read (orgsignin): the one that installs it and
	// the one that holds an Application back until it is there.
	SignInIssuer string
}

// originImageRegistry stands for an unset CATALYST_VCLUSTER_IMAGE_REGISTRY.
const originImageRegistry = "harbor.openova.io"

// imageRegistryOf answers the image registry from the variables document of
// this cluster; the argument is the configured host.
var imageRegistryOf = sovvars.ImageRegistry // tests replace it

// renderOrganizationOverlay turns a record into a map<filename, contents>:
// one HelmRelease document per initial Application.
func renderOrganizationOverlay(rec store.OrganizationProvisionRecord, versions OrganizationChartVersions) (map[string]string, error) {
	return renderOrganizationOverlayFor(rec, versions, imageRegistryOf)
}

func renderOrganizationOverlayFor(rec store.OrganizationProvisionRecord, versions OrganizationChartVersions, registryOf func(configured string) (upstream.ImageRegistry, error)) (map[string]string, error) {
	if strings.TrimSpace(rec.OrganizationID) == "" {
		return nil, errors.New("render: org_tenant_id required")
	}
	if strings.TrimSpace(rec.OTECHFQDN) == "" {
		return nil, errors.New("render: otech fqdn required")
	}
	if strings.TrimSpace(rec.Subdomain) == "" {
		return nil, errors.New("render: subdomain required")
	}
	versions = withVersionDefaults(versions)
	// Multi-domain Sovereign (#825): the chosen org-pool parent zone
	// drives every derived host. Falls back to OTECHFQDN for single-
	// domain back-compat (#804).
	parentZone := strings.TrimSpace(rec.ParentDomain)
	if parentZone == "" {
		parentZone = rec.OTECHFQDN
	}
	host := ""
	if rec.DomainMode == store.OrganizationDomainBYO {
		host = "console." + rec.BYODomain
	} else {
		host = "console." + rec.Subdomain + "." + parentZone
	}
	wpHost := strings.Replace(host, "console.", "wordpress.", 1)
	mailHost := strings.Replace(host, "console.", "mail.", 1)
	agenityHost := strings.Replace(host, "console.", "agenity.", 1)

	// MIRROR-EVERYTHING (#3785): the registry host every per-tenant app image
	// routes through. An answer that cannot be known renders nothing: the
	// configured host is the origin's for the life of the installation, and
	// after the cutover it must not reach a new Organization.
	registry, err := registryOf(envOr("CATALYST_VCLUSTER_IMAGE_REGISTRY", originImageRegistry))
	if err != nil {
		return nil, fmt.Errorf("render: image registry: %w", err)
	}
	gateway, gatewayNamespace := consolegateway.Get()
	data := orgTenantTemplateData{
		TenantID:              rec.OrganizationID,
		Subdomain:             rec.Subdomain,
		Namespace:             rec.TenantNamespace,
		VClusterName:          rec.VClusterName,
		OTECHFQDN:             rec.OTECHFQDN,
		ParentDomain:          parentZone,
		ConsoleHost:           host,
		WordPressHost:         wpHost,
		MailHost:              mailHost,
		AgenityHost:           agenityHost,
		AdminEmail:            rec.AdminEmail,
		CompanyName:           rec.CompanyName,
		DomainMode:            string(rec.DomainMode),
		BYODomain:             rec.BYODomain,
		IsBYO:                 rec.DomainMode == store.OrganizationDomainBYO,
		ChartVersions:         versions,
		VClusterImageRegistry: registry.Host,
		Purchase:              purchaseShapes(),
		Gateway:               gateway,
		GatewayNamespace:      gatewayNamespace,
		SignInIssuer:          orgsignin.Issuer(rec.Subdomain, orgsignin.Pool(rec.ParentDomain, rec.OTECHFQDN, "")),
	}

	out := map[string]string{}
	for name, tpl := range orgTenantTemplates {
		var buf bytes.Buffer
		t, err := yamltext.Template(name).Parse(tpl)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		if err := t.Execute(&buf, data); err != nil {
			return nil, fmt.Errorf("execute %s: %w", name, err)
		}
		out[name] = buf.String()
	}
	return out, nil
}

// agenityChartConstraint bounds the per-Org bp-agenity chart resolution to
// the chart's current 0.5.x minor line instead of an unbounded "*". The
// bp-agenity OCI repo was historically polluted: the dashboard IMAGE (tag ==
// appVersion, e.g. 0.9.7) was pushed to the CHART repo before #4706-family
// moved the image to ghcr.io/openova-io/agenity. A "*" pin resolves the
// HIGHEST semver tag, so a lingering 0.9.7 image manifest (a 1-descriptor
// Docker image) out-ranks the real 0.5.20 chart (a 2-descriptor Helm artifact)
// and Flux dies with `manifest does not contain minimum number of descriptors
// (2), found: 1` — bp-agenity never installs (#4922, UAT rows 218/219; the
// same failure the #4706 Chart.yaml note describes). Bounding to <0.6.0 makes
// the resolution DETERMINISTIC — a stray high-semver image tag can never be
// picked, even before the squatting tags are pruned from ghcr.
// Lockstep: bump this upper bound when the bp-agenity chart crosses a minor
// (0.6.0), alongside products/agenity/blueprint.yaml spec.version + the
// catalog-seed source.version.
const agenityChartConstraint = ">=0.5.0 <0.6.0"

func withVersionDefaults(v OrganizationChartVersions) OrganizationChartVersions {
	star := func(s string) string {
		if strings.TrimSpace(s) == "" {
			return "*"
		}
		return s
	}
	// bounded falls back to a SemVer RANGE (not "*") for charts whose OCI
	// repo can carry a higher-semver NON-chart tag that "*" would wrongly
	// resolve. An explicit env-provided version still wins verbatim.
	bounded := func(s, fallback string) string {
		if strings.TrimSpace(s) == "" {
			return fallback
		}
		return s
	}
	return OrganizationChartVersions{
		WordPress: star(v.WordPress),
		Stalwart:  star(v.Stalwart),
		Agenity:   bounded(v.Agenity, agenityChartConstraint),
	}
}

// orgTenantTemplates holds one HelmRelease template per initial Application.
// The per-Org vCluster is not here: the org-controller owns it
// (core/controllers/organization/internal/gitops/manifests.go, #4188).
var orgTenantTemplates = map[string]string{
	"bp-wordpress-tenant.yaml": orgTenantBPWordPress,
	"bp-stalwart-tenant.yaml":  orgTenantBPStalwart,
	"bp-agenity.yaml":          orgTenantBPAgenity,
	// ADR-0015 D5 — the per-Application continuum.yaml (#2066) is gone: a
	// funnel Application with a multi-region placement gets its Continuum
	// from the application-controller, like every console Application.
}

const orgTenantBPWordPress = `# bp-wordpress-tenant (#800, #915) — SSO-pre-wired WordPress per Organization.
#
# Per umbrella epic #915 (D1 sub-task) the chart's post-install
# oidc-config Job uses wp-cli to install + activate the openid-connect-
# generic plugin and write its option row pointing at the per-tenant
# Keycloak realm. The oidc.* block below is the canonical input contract
# for chart >= 0.2.0; keycloak.* is emitted alongside for back-compat
# with chart 0.1.x clusters that haven't picked up the new release yet.
#
# The wordpress-oidc-client-secret Secret carrying the client-secret key
# is materialised by bp-keycloak's tenant-realm ConfigMap render
# (PR #918, platform/keycloak/chart/templates/configmap-tenant-realm.yaml)
# at the same time as the realm JSON so the two never drift.
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-wordpress-tenant
  namespace: {{yaml .Namespace}}
spec:
  interval: 10m
  chart:
    spec:
      chart: bp-wordpress-tenant
      version: {{yaml .ChartVersions.WordPress}}
      sourceRef:
        kind: HelmRepository
        name: bp-wordpress-tenant
        namespace: flux-system
  dependsOn:
    - name: bp-keycloak
      namespace: {{yaml .Namespace}}
  values:
    # MIRROR-EVERYTHING (#3785, Refs #3376 #3761): route BOTH WordPress
    # images (the main 'wordpress' server + the 'wordpress' wp-cli the
    # oidc-config Job runs — platform/wordpress-tenant/chart/templates/
    # _helpers.tpl wordpressImage/wpcliImage) THROUGH the Sovereign Harbor
    # DockerHub proxy-cache. Without this they default to the raw Docker Hub
    # 'wordpress' repository, which the harbor-proxy-pull Kyverno
    # ClusterPolicy (Enforce) DENIES because it doesn't match the
    # '*/proxy-*/*' glob — so the customer's purchased app NEVER starts (the
    # funnel's terminal acceptance, #3376). The chart prepends
    # global.imageRegistry onto each image.repository, so the live Harbor
    # DockerHub proxy project 'proxy-dockerhub' (NOT 'proxy-docker' — see
    # platform/openbao/chart/Chart.yaml) renders e.g.
    # harbor.openova.io/proxy-dockerhub/wordpress:6-php8.3-apache@sha256:...,
    # which matches the glob. Lockstep with the CNPG image the chart already
    # proxies via <registry>/proxy-ghcr. Registry host is operator-
    # overridable (Principle #4) via CATALYST_VCLUSTER_IMAGE_REGISTRY.
    global:
      imageRegistry: {{yaml (printf "%s/proxy-dockerhub" .VClusterImageRegistry)}}
    # orgDomain is the chart-consumed data-value key — #3383 keeps every
    # .Values.org* overlay key WIRE-STABLE; the bp-wordpress-tenant chart
    # reads .Values.orgDomain in _helpers.tpl + sso-app-registration.yaml,
    # so the producer must keep emitting orgDomain (not a renamed orgDomain,
    # which the chart consumes nowhere → WordPress would fall back to the
    # default wordpress.org.local host).
    orgDomain: {{if .IsBYO}}{{yaml .BYODomain}}{{else}}{{yaml (printf "%s.%s" .Subdomain .ParentDomain)}}{{end}}
    # Canonical OIDC block (chart >= 0.2.0). No issuer is named here: the
    # application-controller gives the chart the Organization's realm
    # (openova.identity, ADR-0050), and an issuer among these values would win
    # over it.
    oidc:
      enabled: true
      clientId: wordpress
      clientSecretName: wordpress-oidc-client-secret
      defaultRole: subscriber
      identityKey: preferred_username
    adminUser:
      email: {{yaml .AdminEmail}}
      displayName: {{yaml .CompanyName}}
    # ── Cilium Gateway API exposure (#3785) ───────────────────────────
    # A Catalyst Sovereign serves every customer host through the Cilium
    # Gateway API (HTTPRoute → cilium-gateway-console), NOT traefik. The
    # chart historically shipped only a traefik Ingress, so NO HTTPRoute
    # ever matched wordpress.<slug>.<pool> → envoy returned a bare 404
    # even though the WordPress Pod was Running 1/1 and served HTTP 302
    # internally (root-caused live on the omantel.biz demo Org). This
    # gateway block drives bp-wordpress-tenant chart >= 0.4.13's
    # templates/httproute.yaml — the route that actually makes the host
    # reachable, mirroring the bp-keycloak gateway block above.
    #
    # parentRef = the console Gateway, CATALYST_CONSOLE_GATEWAY_* (isolation
    # #4054/#4070: cilium-gateway-console): wordpress.<slug>.<pool> to the console-ELB
    # EIP fronting the DEDICATED console Gateway, which also carries the
    # wildcard *.<pool> TLS listener — so TLS terminates on the wildcard
    # cert and NO per-host Certificate is needed (the chart's legacy
    # ingress.tls path issued a wordpress-tls cert that sat False forever
    # because no HTTP-01 / traefik solver runs on a Cilium Sovereign).
    # With isolation, parenting the apps cilium-gateway → 404 on the console ELB.
    gateway:
      enabled: true
      host: {{yaml .WordPressHost}}
      parentRef:
        name: {{yaml .Gateway}}
        namespace: {{yaml .GatewayNamespace}}
        sectionName: ""
    # #7067 — the purchase is sized from the plan: limit as the chart sets
    # it, request = limit / the plan overcommit (CPU 6, memory 3), the rule
    # the org-controller's LimitRange applies to every unsized container
    # (organization_purchase_sizing.go). Requested near its limit, the
    # purchase could not fit the request budget it was sold against.
    wordpress:
      resources:
        requests:
          cpu: {{yaml (index .Purchase "wordpress").RequestsCPU}}
          memory: {{yaml (index .Purchase "wordpress").RequestsMemory}}
        limits:
          cpu: {{yaml (index .Purchase "wordpress").LimitsCPU}}
          memory: {{yaml (index .Purchase "wordpress").LimitsMemory}}
    database:
      cluster:
        resources:
          requests:
            cpu: {{yaml (index .Purchase "wordpress-db").RequestsCPU}}
            memory: {{yaml (index .Purchase "wordpress-db").RequestsMemory}}
          limits:
            cpu: {{yaml (index .Purchase "wordpress-db").LimitsCPU}}
            memory: {{yaml (index .Purchase "wordpress-db").LimitsMemory}}
    # ADR-0015 D2/D5 (#7067): NO legacy pg hot-standby / database-mode keys here.
    # bp-wordpress-tenant 0.5.0 removed both (setting either fails the render).
    # These values become the funnel Application's spec.parameters
    # (installFunnelApplications); the multi-region shape comes from the
    # Application's placement — chooseTopology resolves the Blueprint's
    # multi-region default on a multi-region Sovereign — and the
    # application-controller writes openova.topology {mode,self,primary,peers}
    # into each region's file (ADR-0015 D1). One install path, one topology
    # contract.
`

const orgTenantBPAgenity = `# bp-agenity (#4180) — the per-Organization agentic dashboard. The User
# installs Agenity into their own Org and chats with the built-in solo
# agent (Claude Opus, token pre-configured via the Org's openbao); the
# agent creates Applications in the User's own Org through the RBAC-scoped
# openova MCP. This is the founder's North-Star agentic surface served at
# https://agenity.<slug>.<pool>/app/.
#
# Why this HelmRelease has NO dependsOn (verified live, #4180):
#   - The dashboard SPA (/app/) is served by the chepherd daemon's static
#     build and renders INDEPENDENT of keycloak (SSO) and cnpg (DB). The
#     rtz platform agenity install runs with zero dependsOn. Gating agenity
#     on bp-keycloak would needlessly hold the dashboard hostage to the
#     Org's SSO stack — the founder's URL must serve the new dashboard even
#     while keycloak/cnpg converge.
#
# Chart contract (products/agenity/chart/values.yaml):
#   - sovereignFqdn        : the per-Org identity zone (<slug>.<pool>) the
#                            openova-MCP derives https://console.<fqdn> from.
#   - httpRoute.hostnames  : [agenity.<slug>.<pool>] — the per-Org host the
#                            chart attaches to the console Gateway.
#   - httpRoute.parentRef  : the console Gateway, CATALYST_CONSOLE_GATEWAY_*
#                            (isolated: kube-system/cilium-gateway-console) carrying the
#                            *.<pool> wildcard TLS listener (#4054/#4070);
#                            parenting the apps cilium-gateway → envoy 404.
#                            The wildcard listener terminates TLS so NO
#                            per-host Certificate is needed.
#   - networkPolicy.ingress.allowGatewayEntity : emits the CNP
#                            fromEntities:[ingress] carve-out — without it
#                            the gateway→agenity hop is default-denied and
#                            the browser sees envoy 503 (#4180).
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-agenity
  namespace: {{yaml .Namespace}}
spec:
  interval: 10m
  chart:
    spec:
      chart: bp-agenity
      version: {{yaml .ChartVersions.Agenity}}
      sourceRef:
        kind: HelmRepository
        name: bp-agenity
        namespace: flux-system
  # NEVER STALL (Refs #4111 #6163 #4277). This release's readiness is gated on
  # an INPUT the platform does not ship: the seed-claude-creds init container
  # waits for the Sovereign's Anthropic credential and fails loudly when it
  # has not arrived (#6163), so on a Sovereign whose owner has not yet supplied
  # catalyst-system/sovereign-anthropic-credentials the first helm install
  # --wait times out by design. With remediation.retries UNSET (=0) Flux then
  # marks the HelmRelease Stalled=True / RetriesExceeded after that ONE
  # attempt and never reconciles it again — measured on hw307 ns acmewalk307:
  # "Failed to upgrade after 1 attempt(s)", Stalled for 56 days, while the
  # kubelet kept restarting the init container (11 806 restarts) ready to pick
  # the credential up the moment it landed. The credential can arrive days
  # later (it is an operator action), and when it does the Pod comes up on its
  # own but the HelmRelease stays Failed until a human resets it — a manual
  # step on the one path that must have none. -1 is Flux's "retry forever"
  # sentinel, the same posture the vcluster boundary HR takes
  # (core/controllers/organization/internal/gitops/manifests.go), because
  # giving up is never the right answer for a release whose only blocker is
  # an input that will be supplied later.
  install:
    timeout: 15m
    remediation:
      retries: -1
  upgrade:
    timeout: 15m
    cleanupOnFail: true
    remediation:
      retries: -1
  values:
    # Per-Org identity zone — the openova-MCP derives
    # https://console.<sovereignFqdn> from this when catalystApiUrl is empty.
    sovereignFqdn: {{yaml (printf "%s.%s" .Subdomain .ParentDomain)}}
    # Zero-click SSO gate (#4553) — the bp-oidc-gate companion the chart
    # renders IN FRONT OF this Org's agenity host, chart-managed (NOT a
    # hand-created live instance). It owns the Agenity host, runs the full
    # Keycloak sovereign-realm SSO (silent via catalyst-pin), and seeds the
    # SPA bootstrap token (spaTokenSeed -> /app/?token=sso) so the User lands
    # on the workspace with NO paste. clientId is pinned per-Org so each Org
    # registers a distinct KC client. allowedGroups admits the members of
    # this Org only: the realm is the whole Sovereign's (workspacegate).
    oidcGate:
      enabled: true
      clientId: {{yaml (printf "agenity-%s" .Subdomain)}}
      allowedGroups:
        - {{yaml .Subdomain}}
      # #6314 — the gate's BROWSER-facing Keycloak issuer is auth.<issuerHost>,
      # and it must name the SOVEREIGN, not this Org's zone. Without this key
      # the chart falls back to sovereignFqdn (set two lines above to
      # <slug>.<pool> so the MCP catalyst-api URL reaches the ORG console), and
      # the gate rendered --oidc-issuer-url/--login-url against
      # auth.<slug>.<pool> — a host with NO HTTPRoute on any Sovereign, so the
      # User's agenity console login ended at a 404 and the workspace was
      # unreachable in a browser (UAT row 219). The gate's BACK-channel already
      # dials the sovereign Keycloak Service + the sovereign realm, so this makes
      # the two channels agree. Proven live by the Application-CR install path,
      # which stamps the Sovereign FQDN (stampAgenitySovereignFqdn) and whose
      # gate reached the real catalyst-pin broker on the same hostname.
      issuerHost: {{yaml .OTECHFQDN}}
    # HTTPRoute exposure for the per-Org dashboard. When oidcGate.enabled (the
    # default), the gate OWNS the Agenity host and the chart's own HTTPRoute is
    # suppressed (two routes on one host is undefined routing); these
    # hostnames + parentRef still drive the gate's HTTPRoute host + gateway.
    httpRoute:
      enabled: true
      hostnames:
        - {{yaml .AgenityHost}}
      parentRef:
        # The console Gateway, CATALYST_CONSOLE_GATEWAY_*. With console-isolation
        # (#4054/#4070) agenity.<slug>.<pool> resolves to the console-ELB EIP
        # which fronts the ISOLATED cilium-gateway-console (NOT the apps cilium-gateway).
        # The console Gateway carries the *.<pool> wildcard TLS listener so
        # TLS terminates on the wildcard cert and no per-host Certificate is
        # needed; parenting the apps gateway → envoy 404 on the console ELB.
        name: {{yaml .Gateway}}
        namespace: {{yaml .GatewayNamespace}}
        # sectionName omitted — the console Gateway exposes a single
        # apex-bound HTTPS listener per Org zone, matched by hostname filter.
        # The chart guards the field with a 'with' conditional.
    # CiliumNetworkPolicy fromEntities:[ingress] — admits the Cilium Gateway
    # Envoy to the agenity Service so the gateway→pod hop is not
    # default-denied (else envoy 503 "upstream connect error", #4180).
    networkPolicy:
      enabled: true
      ingress:
        allowGatewayEntity: true
    # The openova-MCP's tool identity is the short-lived token the chart's
    # tool-identity sidecar renews; no bearer is seeded or wired here.
    openovaMCP:
      # #4624 — the ORG console host the openova-MCP forwards as
      # X-Tenant-Host on the org-scoped install path. The chart would derive
      # the same value from httpRoute.hostnames[0] (the Agenity host →
      # console.<slug>.<pool>), but pinning it makes the contract explicit
      # and byte-identical with the Application-CR install door's
      # defaultedParameters stamp. It MUST be the Org host — the catalyst-api
      # URL host (console.<sovereignFqdn>) is NOT a registered tenant, so a
      # Sovereign-host X-Tenant-Host 404s tenant-not-registered on every
      # agent create_application (live-proven on hw220 2026-07-04).
      tenantHost: {{yaml .ConsoleHost}}
`

const orgTenantBPStalwart = `# bp-stalwart-tenant (#801, OIDC wiring #915) — dedicated mail server
# per Organization with Keycloak OIDC SSO against the per-tenant Keycloak realm.
#
# OIDC contract (#915): the per-Organization Keycloak (bp-keycloak, written
# by the Organization controller into the Organization namespace with
# realmConfig.tenant) registers a confidential client ` + "`stalwart`" + `
# with redirect URI ` + "`https://<MailHost>/*`" + `, generates its secret
# and writes the SAME bytes into the Secret
# ` + "`stalwart-oidc-client-secret`" + ` (keys client-secret and
# OIDC_CLIENT_SECRET) in that namespace — the namespace this Application
# is installed into. The mail chart reads that Secret by name and renders
# no ExternalSecret and no copy of its own: the reasons, and the test that
# holds this, are in internal/mailsignon.
#
# Stalwart's setup Job (mailbox-provision-job in the chart) then POSTs
# the OIDC directory definition to its ` + "`/api/settings`" + ` admin
# endpoint with the camelCase keys the upstream registry schema
# expects (issuerUrl/claimUsername/claimName/claimGroups). End result:
# alice's webmail at https://<MailHost> redirects to her tenant
# Keycloak, signs the JWT, returns to Stalwart, mailbox loads. Same
# flow for IMAP/SMTP via OAuth2 SASL XOAUTH2.
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-stalwart-tenant
  namespace: {{yaml .Namespace}}
spec:
  interval: 10m
  chart:
    spec:
      chart: bp-stalwart-tenant
      version: {{yaml .ChartVersions.Stalwart}}
      sourceRef:
        kind: HelmRepository
        name: bp-stalwart-tenant
        namespace: flux-system
  # #4307 — disableWait: the StatefulSet mounts the stalwart-tls Secret
  # NON-optional, so the Pod blocks at ContainerCreating until cert-manager
  # issues the mail.<host> leaf via DNS-01 (minutes). With Flux's default
  # --wait, helm-controller blocks on StatefulSet readiness BEFORE running the
  # post-install setup Job (a Helm hook that seeds the OIDC directory), so the
  # install burns its 15m budget, exits "context deadline exceeded", the HR
  # wedges InstallFailed/RetriesExceeded, and the setup Job never fires
  # (verified live on the omantel.biz demo Org 2026-06-24). disableWait lets
  # the release reach hook execution so the Job runs and the HR converges.
  # Keycloak readiness is still gated by dependsOn below.
  install:
    timeout: 15m
    disableWait: true
  upgrade:
    timeout: 15m
    cleanupOnFail: true
    disableWait: true
  dependsOn:
    - name: bp-keycloak
      namespace: {{yaml .Namespace}}
  values:
    domain:
      primary: {{if .IsBYO}}{{yaml .BYODomain}}{{else}}{{yaml (printf "%s.%s" .Subdomain .ParentDomain)}}{{end}}
      mode: {{yaml .DomainMode}}
    ingress:
      webmail:
        host: {{yaml .MailHost}}
        # #4307 — parent the console Gateway, CATALYST_CONSOLE_GATEWAY_* (isolated:
        # cilium-gateway-console): mail.<slug>.<pool> resolves to the console-ELB EIP
        # fronting the console Gateway, which carries the *.<pool> wildcard
        # listener. Parenting the apps gateway makes the HTTPRoute go
        # Accepted=False/NoMatchingListenerHostname → 404 despite a healthy Pod
        # (matches the wordpress/keycloak/agenity per-Org convention). The
        # chart default is already cilium-gateway-console post-#4307; restated
        # here so the overlay intent is explicit and survives a chart-default
        # regression.
        parentRef:
          name: {{yaml .Gateway}}
          namespace: {{yaml .GatewayNamespace}}
        tls:
          enabled: true
          issuer: letsencrypt-prod
    adminEmail: {{yaml .AdminEmail}}
    # Keycloak OIDC SSO — same realm and the same Secret convention as
    # bp-wordpress-tenant above, so the Organization's apps sign on against
    # ONE tenant Keycloak with distinct client IDs. Realm-config-tenant
    # (#910 C1) registers the ` + "`stalwart`" + ` client and writes its
    # secret into stalwart-oidc-client-secret in this namespace (the name is
    # bp-keycloak's realmConfig.tenant.stalwart.clientSecretName default).
    # Both chart paths that would write that Secret instead are off: the
    # ExternalSecret (its chart default is on) and the generated fallback.
    keycloak:
      realmURL: {{yaml .SignInIssuer}}
      clientID: stalwart
      clientSecretName: stalwart-oidc-client-secret
      oidcExternalSecret:
        enabled: false
      oidcAutoProvision:
        enabled: false
    # No admin block (SEC-242): the chart's seed Job writes ADMIN_PASSWORD into
    # the store of this namespace and its ExternalSecret stalwart-admin writes
    # the Secret the StatefulSet reads; the chart reads no admin.* value.
    # The post-install setup Job seeds the OIDC directory entry into
    # Stalwart's runtime settings KV store via ` + "`/api/settings`" + ` so
    # the very first webmail/IMAP/SMTP login flows through Keycloak.
    # Re-uses the upstream Stalwart image (ships stalwart-cli + curl).
    mailboxProvisioner:
      setupJob:
        enabled: true
        resources:
          requests:
            cpu: {{yaml (index .Purchase "stalwart-setup").RequestsCPU}}
            memory: {{yaml (index .Purchase "stalwart-setup").RequestsMemory}}
          limits:
            cpu: {{yaml (index .Purchase "stalwart-setup").LimitsCPU}}
            memory: {{yaml (index .Purchase "stalwart-setup").LimitsMemory}}
    # #7067 — the purchase is sized from the plan: limit as the chart sets
    # it, request = limit / the plan overcommit (CPU 6, memory 3) — see
    # organization_purchase_sizing.go. On hw307 (plan M, request budget
    # 334m) the Stalwart pod alone requested 500m.
    stalwart:
      resources:
        requests:
          cpu: {{yaml (index .Purchase "stalwart").RequestsCPU}}
          memory: {{yaml (index .Purchase "stalwart").RequestsMemory}}
        limits:
          cpu: {{yaml (index .Purchase "stalwart").LimitsCPU}}
          memory: {{yaml (index .Purchase "stalwart").LimitsMemory}}
    webmail:
      resources:
        requests:
          cpu: {{yaml (index .Purchase "webmail").RequestsCPU}}
          memory: {{yaml (index .Purchase "webmail").RequestsMemory}}
        limits:
          cpu: {{yaml (index .Purchase "webmail").LimitsCPU}}
          memory: {{yaml (index .Purchase "webmail").LimitsMemory}}
`

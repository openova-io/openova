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
	"os"
	"strings"
	"text/template"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgtenantrepos"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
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
	// chart attaches the route to cilium-gateway-console (#4180).
	AgenityHost   string
	AdminEmail    string
	CompanyName   string
	DomainMode    string
	BYODomain     string
	IsBYO         bool
	ChartVersions OrganizationChartVersions

	// VClusterImageRegistry is the Sovereign-local Harbor host the
	// per-tenant app images pull THROUGH (proxy-cache). Default
	// "harbor.openova.io".
	//
	// MIRROR-EVERYTHING (#3785, follow-up to #3761, Refs #3376): the
	// bp-wordpress-tenant chart's main + wp-cli images default to the
	// Docker Hub `wordpress` repository (platform/wordpress-tenant/chart/
	// values.yaml). On a kyverno-Enforce Sovereign the `harbor-proxy-pull`
	// ClusterPolicy DENIES any image not matching the `*/proxy-*/*` glob —
	// so a raw `wordpress:6-php8.3-apache` pull is blocked and the
	// customer's purchased app never starts (the funnel's terminal
	// acceptance). #3761 re-tagged the per-Org vCluster images but left the
	// APP images raw; this field closes that gap by feeding
	// `global.imageRegistry: <registry>/proxy-dockerhub` into the WordPress
	// HelmRelease so BOTH WordPress images route through the Sovereign
	// Harbor proxy-cache, exactly like the CNPG image the chart already
	// proxies through `<registry>/proxy-ghcr`. Per Inviolable Principle #4
	// it's read from env (CATALYST_VCLUSTER_IMAGE_REGISTRY — the same knob
	// the org-controller uses), never hardcoded; cutover Step-04 (ADR-0002)
	// flips it to harbor.<sovereign-fqdn> post-handover.
	VClusterImageRegistry string

	// Purchase — the ratio-sized resources of every container the customer's
	// purchase charts size through values (organization_purchase_sizing.go,
	// #7067): request = limit / the plan overcommit. Addressed from the
	// templates as (index .Purchase "<key>").
	Purchase map[string]purchaseShape
}

// renderOrganizationOverlay turns a record into a map<filename, contents>:
// one HelmRelease document per initial Application.
func renderOrganizationOverlay(rec store.OrganizationProvisionRecord, versions OrganizationChartVersions) (map[string]string, error) {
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

	// MIRROR-EVERYTHING (#3785): the Sovereign-local Harbor proxy host every
	// per-tenant app image routes through. Same env knob + default the
	// org-controller uses for the vCluster image (CATALYST_VCLUSTER_IMAGE_
	// REGISTRY, default harbor.openova.io); cutover Step-04 flips it to
	// harbor.<sovereign-fqdn> post-handover (ADR-0002). Read here so the
	// WordPress HelmRelease's `global.imageRegistry` is never hardcoded
	// (Inviolable Principle #4).
	// #5439: cutover-aware. The chart ALWAYS stamps this env with the
	// mothership literal, so re-emitting it after cutover would point the
	// next Organization's Applications at the mothership Harbor. With no
	// pivot fact present the resolver returns the input unchanged.
	// See orgtenantrepos/vcluster_registry.go.
	imageRegistry := orgtenantrepos.VClusterImageRegistry(os.Getenv,
		strings.TrimSpace(envOr("CATALYST_VCLUSTER_IMAGE_REGISTRY", orgtenantrepos.MothershipVClusterImageRegistry)))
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
		VClusterImageRegistry: imageRegistry,
		Purchase:              purchaseShapes(),
	}

	out := map[string]string{}
	for name, tpl := range orgTenantTemplates {
		var buf bytes.Buffer
		t, err := template.New(name).Parse(tpl)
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
  namespace: {{.Namespace}}
spec:
  interval: 10m
  chart:
    spec:
      chart: bp-wordpress-tenant
      version: "{{.ChartVersions.WordPress}}"
      sourceRef:
        kind: HelmRepository
        name: bp-wordpress-tenant
        namespace: flux-system
  dependsOn:
    - name: bp-keycloak
      namespace: {{.Namespace}}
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
      imageRegistry: {{.VClusterImageRegistry}}/proxy-dockerhub
    # orgDomain is the chart-consumed data-value key — #3383 keeps every
    # .Values.org* overlay key WIRE-STABLE; the bp-wordpress-tenant chart
    # reads .Values.orgDomain in _helpers.tpl + sso-app-registration.yaml,
    # so the producer must keep emitting orgDomain (not a renamed orgDomain,
    # which the chart consumes nowhere → WordPress would fall back to the
    # default wordpress.org.local host).
    orgDomain: {{if .IsBYO}}{{.BYODomain}}{{else}}{{.Subdomain}}.{{.ParentDomain}}{{end}}
    # Canonical OIDC block (chart >= 0.2.0).
    oidc:
      enabled: true
      issuerURL: https://keycloak.{{.Subdomain}}.{{.ParentDomain}}/realms/org-{{.Subdomain}}
      clientId: wordpress
      clientSecretName: wordpress-oidc-client-secret
      defaultRole: subscriber
      identityKey: preferred_username
    # Legacy alias (chart 0.1.x back-compat). Removed in chart 0.3.0.
    keycloak:
      realmURL: https://keycloak.{{.Subdomain}}.{{.ParentDomain}}/realms/org-{{.Subdomain}}
      clientID: wordpress
      clientSecretName: wordpress-oidc-client-secret
    adminUser:
      email: {{.AdminEmail}}
      displayName: {{.CompanyName}}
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
    # parentRef = cilium-gateway-console / kube-system (console-isolation
    # #4054/#4070): wordpress.<slug>.<pool> resolves to the console-ELB
    # EIP fronting the DEDICATED console Gateway, which also carries the
    # wildcard *.<pool> TLS listener — so TLS terminates on the wildcard
    # cert and NO per-host Certificate is needed (the chart's legacy
    # ingress.tls path issued a wordpress-tls cert that sat False forever
    # because no HTTP-01 / traefik solver runs on a Cilium Sovereign).
    # Parenting the apps cilium-gateway instead → 404 on the console ELB.
    gateway:
      enabled: true
      host: {{.WordPressHost}}
      parentRef:
        name: cilium-gateway-console
        namespace: kube-system
        sectionName: ""
    # #7067 — the purchase is sized from the plan: limit as the chart sets
    # it, request = limit / the plan overcommit (CPU 6, memory 3), the rule
    # the org-controller's LimitRange applies to every unsized container
    # (organization_purchase_sizing.go). Requested near its limit, the
    # purchase could not fit the request budget it was sold against.
    wordpress:
      resources:
        requests:
          cpu: {{ (index .Purchase "wordpress").RequestsCPU }}
          memory: {{ (index .Purchase "wordpress").RequestsMemory }}
        limits:
          cpu: {{ (index .Purchase "wordpress").LimitsCPU }}
          memory: {{ (index .Purchase "wordpress").LimitsMemory }}
    database:
      cluster:
        resources:
          requests:
            cpu: {{ (index .Purchase "wordpress-db").RequestsCPU }}
            memory: {{ (index .Purchase "wordpress-db").RequestsMemory }}
          limits:
            cpu: {{ (index .Purchase "wordpress-db").LimitsCPU }}
            memory: {{ (index .Purchase "wordpress-db").LimitsMemory }}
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
#     while keycloak/cnpg converge. The agent runtime authenticates to
#     Anthropic via the Org openbao token (ExternalSecret), not keycloak.
#
# Chart contract (products/agenity/chart/values.yaml):
#   - sovereignFqdn        : the per-Org identity zone (<slug>.<pool>) the
#                            openova-MCP derives https://console.<fqdn> from.
#   - httpRoute.hostnames  : [agenity.<slug>.<pool>] — the per-Org host the
#                            chart attaches to cilium-gateway-console.
#   - httpRoute.parentRef  : cilium-gateway-console / kube-system — the
#                            DEDICATED console Gateway carrying the
#                            *.<pool> wildcard TLS listener (#4054/#4070);
#                            parenting the apps cilium-gateway → envoy 404.
#                            The wildcard listener terminates TLS so NO
#                            per-host Certificate is needed.
#   - networkPolicy.ingress.allowGatewayEntity : emits the CNP
#                            fromEntities:[ingress] carve-out — without it
#                            the gateway→agenity hop is default-denied and
#                            the browser sees envoy 503 (#4180).
#   - anthropic.externalSecret : pulls the sk-ant token (+ claude-code
#                            credentials.json) from the Org's openbao via
#                            vault-region1 so the solo agent can call Claude.
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-agenity
  namespace: {{.Namespace}}
spec:
  interval: 10m
  chart:
    spec:
      chart: bp-agenity
      version: "{{.ChartVersions.Agenity}}"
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
    sovereignFqdn: {{.Subdomain}}.{{.ParentDomain}}
    # Zero-click SSO gate (#4553) — the bp-oidc-gate companion the chart
    # renders IN FRONT OF this Org's agenity host, chart-managed (NOT a
    # hand-created live instance). It owns {{.AgenityHost}}, runs the full
    # Keycloak sovereign-realm SSO (silent via catalyst-pin), and seeds the
    # SPA bootstrap token (spaTokenSeed -> /app/?token=sso) so the User lands
    # on the workspace with NO paste. clientId is pinned per-Org so each Org
    # registers a distinct KC client (matches the live agnstar
    # agenity-agnstar). The chart derives the same agenity-<slug> from the
    # hostname when clientId is empty; pinning it makes the contract explicit.
    oidcGate:
      enabled: true
      clientId: agenity-{{.Subdomain}}
      # #6314 — the gate's BROWSER-facing Keycloak issuer is auth.<issuerHost>,
      # and it must name the SOVEREIGN, not this Org's zone. Without this key
      # the chart falls back to sovereignFqdn (set two lines above to
      # <slug>.<pool> so the MCP catalyst-api URL reaches the ORG console), and
      # the gate rendered --oidc-issuer-url/--login-url against
      # auth.<slug>.<pool> — a host with NO HTTPRoute on any Sovereign. Measured
      # on hw296 2026-08-14: auth.walkthree.omani.trade → envoy 404 (bare, no
      # Keycloak body) while auth.hw296.omani.works → 200, so the User's
      # agenity console login dead-ended at the redirect and the workspace was
      # unreachable in a browser (UAT row 219). The gate's BACK-channel already
      # dials the sovereign Keycloak Service + the sovereign realm, so this makes
      # the two channels agree. Proven live by the Application-CR install path,
      # which stamps the Sovereign FQDN (stampAgenitySovereignFqdn) and whose
      # gate reached the real catalyst-pin broker on the same hostname.
      issuerHost: {{.OTECHFQDN}}
    # HTTPRoute exposure for the per-Org dashboard. When oidcGate.enabled (the
    # default), the gate OWNS {{.AgenityHost}} and the chart's own HTTPRoute is
    # suppressed (two routes on one host is undefined routing); these
    # hostnames + parentRef still drive the gate's HTTPRoute host + gateway.
    httpRoute:
      enabled: true
      hostnames:
        - {{.AgenityHost}}
      parentRef:
        # console-isolation (#4054/#4070): agenity.<slug>.<pool> resolves to
        # the dedicated console-ELB EIP which fronts the ISOLATED
        # cilium-gateway-console (NOT the apps cilium-gateway / apps-ELB).
        # The console Gateway carries the *.<pool> wildcard TLS listener so
        # TLS terminates on the wildcard cert and no per-host Certificate is
        # needed; parenting the apps gateway → envoy 404 on the console ELB.
        name: cilium-gateway-console
        namespace: kube-system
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
    # Anthropic token (+ claude-code credentials.json) for the solo agent,
    # pulled from the Org's openbao via the region-1 ClusterSecretStore.
    # The chart's externalsecret-anthropic.yaml reads
    # secret/catalyst/anthropic/token — the path the catalyst-api producer
    # (seedAnthropicToken, #4277) writes at Org-create. It MUST live under
    # the catalyst/ prefix: that is the only KV sub-tree a Sovereign can
    # WRITE (catalyst-api-write policy); the external-secrets role used by
    # vault-region1 is read-only. The path is cluster-shared — one seed
    # serves every Org's agenity install.
    anthropic:
      externalSecret:
        enabled: true
        secretStoreRef: vault-region1
        secretStoreKind: ClusterSecretStore
        remoteKey: catalyst/anthropic/token
        remoteProperty: apiKey
        remoteCredentialsProperty: credentialsJson
    # The openova-MCP's tool identity is the short-lived token the chart's
    # tool-identity sidecar renews; no bearer is seeded or wired here.
    openovaMCP:
      # #4624 — the ORG console host the openova-MCP forwards as
      # X-Tenant-Host on the org-scoped install path. The chart would derive
      # the same value from httpRoute.hostnames[0] ({{.AgenityHost}} →
      # console.<slug>.<pool>), but pinning it makes the contract explicit
      # and byte-identical with the Application-CR install door's
      # defaultedParameters stamp. It MUST be the Org host — the catalyst-api
      # URL host (console.<sovereignFqdn>) is NOT a registered tenant, so a
      # Sovereign-host X-Tenant-Host 404s tenant-not-registered on every
      # agent create_application (live-proven on hw220 2026-07-04).
      tenantHost: {{.ConsoleHost}}
`

const orgTenantBPStalwart = `# bp-stalwart-tenant (#801, OIDC wiring #915) — dedicated mail server
# per Organization with Keycloak OIDC SSO against the per-tenant Keycloak realm.
#
# OIDC contract (#915): the per-tenant Keycloak (bp-keycloak above)
# registers a confidential client ` + "`stalwart`" + ` with redirect URI
# ` + "`https://<MailHost>/*`" + `. The realm-config-cli writes the client
# secret into the per-tenant ExternalSecret store under
# ` + "`sovereign/<otech-fqdn>/stalwart/<tenant>/oidc`" + ` (property
# OIDC_CLIENT_SECRET); this HelmRelease wires the chart's
# ` + "`oidcExternalSecret.remoteRef.key`" + ` to that path so the chart
# materialises the in-namespace Secret without operator hand-rolling.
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
  namespace: {{.Namespace}}
spec:
  interval: 10m
  chart:
    spec:
      chart: bp-stalwart-tenant
      version: "{{.ChartVersions.Stalwart}}"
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
      namespace: {{.Namespace}}
  values:
    domain:
      primary: {{if .IsBYO}}{{.BYODomain}}{{else}}{{.Subdomain}}.{{.ParentDomain}}{{end}}
      mode: {{.DomainMode}}
    ingress:
      webmail:
        host: {{.MailHost}}
        # #4307 — parent the DEDICATED cilium-gateway-console (NOT the apps
        # cilium-gateway): mail.<slug>.<pool> resolves to the console-ELB EIP
        # fronting the console Gateway, which carries the *.<pool> wildcard
        # listener. Parenting the apps gateway makes the HTTPRoute go
        # Accepted=False/NoMatchingListenerHostname → 404 despite a healthy Pod
        # (matches the wordpress/keycloak/agenity per-Org convention). The
        # chart default is already cilium-gateway-console post-#4307; restated
        # here so the overlay intent is explicit and survives a chart-default
        # regression.
        parentRef:
          name: cilium-gateway-console
          namespace: kube-system
        tls:
          enabled: true
          issuer: letsencrypt-prod
    adminEmail: {{.AdminEmail}}
    # Keycloak OIDC SSO — same realm + ExternalSecret-store path
    # convention as bp-wordpress-tenant above so the Organization's
    # apps SSO against ONE tenant Keycloak with distinct
    # client IDs. Realm-config-tenant (#910 C1) registers the
    # ` + "`stalwart`" + ` client with redirect URIs covering the webmail
    # host AND the OIDC callback path.
    keycloak:
      realmURL: https://keycloak.{{.Subdomain}}.{{.ParentDomain}}/realms/org-{{.Subdomain}}
      clientID: stalwart
      clientSecretName: stalwart-oidc-client-secret
      oidcExternalSecret:
        enabled: true
        secretStoreRef:
          kind: ClusterSecretStore
          name: vault-region1
        remoteRef:
          key: sovereign/{{.OTECHFQDN}}/stalwart/{{.TenantID}}/oidc
          property: OIDC_CLIENT_SECRET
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
            cpu: {{ (index .Purchase "stalwart-setup").RequestsCPU }}
            memory: {{ (index .Purchase "stalwart-setup").RequestsMemory }}
          limits:
            cpu: {{ (index .Purchase "stalwart-setup").LimitsCPU }}
            memory: {{ (index .Purchase "stalwart-setup").LimitsMemory }}
    # #7067 — the purchase is sized from the plan: limit as the chart sets
    # it, request = limit / the plan overcommit (CPU 6, memory 3) — see
    # organization_purchase_sizing.go. On hw307 (plan M, request budget
    # 334m) the Stalwart pod alone requested 500m.
    stalwart:
      resources:
        requests:
          cpu: {{ (index .Purchase "stalwart").RequestsCPU }}
          memory: {{ (index .Purchase "stalwart").RequestsMemory }}
        limits:
          cpu: {{ (index .Purchase "stalwart").LimitsCPU }}
          memory: {{ (index .Purchase "stalwart").LimitsMemory }}
    webmail:
      resources:
        requests:
          cpu: {{ (index .Purchase "webmail").RequestsCPU }}
          memory: {{ (index .Purchase "webmail").RequestsMemory }}
        limits:
          cpu: {{ (index .Purchase "webmail").LimitsCPU }}
          memory: {{ (index .Purchase "webmail").LimitsMemory }}
`

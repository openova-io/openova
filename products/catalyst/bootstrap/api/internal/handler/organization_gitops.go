// Package handler — organization_gitops.go: the Helm values of an
// Organization's initial Applications (bp-newapi, bp-wordpress-tenant,
// bp-openclaw, bp-stalwart-tenant, bp-agenity), which
// InstallInitialApplications passes to the console's create function.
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
// env (CATALYST_ORG_BP_WORDPRESS_VER, CATALYST_ORG_BP_OPENCLAW_VER,
// CATALYST_ORG_BP_STALWART_VER, CATALYST_ORG_BP_NEWAPI_VER); when any is
// empty the renderer falls back to "*".
type OrganizationChartVersions struct {
	WordPress string
	OpenClaw  string
	Stalwart  string
	NewAPI    string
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
	// single-domain back-compat. The console/wordpress/openclaw/
	// mail/keycloak hosts are all derived from this zone.
	ParentDomain  string
	ConsoleHost   string
	WordPressHost string
	OpenClawHost  string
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
	owHost := strings.Replace(host, "console.", "openclaw.", 1)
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
		OpenClawHost:          owHost,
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
		OpenClaw:  star(v.OpenClaw),
		Stalwart:  star(v.Stalwart),
		NewAPI:    star(v.NewAPI),
		Agenity:   bounded(v.Agenity, agenityChartConstraint),
	}
}

// orgTenantTemplates holds one HelmRelease template per initial Application.
// The per-Org vCluster is not here: the org-controller owns it
// (core/controllers/organization/internal/gitops/manifests.go, #4188).
var orgTenantTemplates = map[string]string{
	"bp-newapi.yaml":           orgTenantBPNewAPI,
	"bp-wordpress-tenant.yaml": orgTenantBPWordPress,
	"bp-openclaw.yaml":         orgTenantBPOpenClaw,
	"bp-stalwart-tenant.yaml":  orgTenantBPStalwart,
	"bp-agenity.yaml":          orgTenantBPAgenity,
	// ADR-0015 D5 — the per-Application continuum.yaml (#2066) is gone: a
	// funnel Application with a multi-region placement gets its Continuum
	// from the application-controller, like every console Application.
}

// orgTenantBPNewAPI emits the per-tenant bp-newapi HelmRelease (#945).
//
// Architecture: every Organization runs ITS OWN NewAPI gateway. alice's OpenClaw
// boots and points at https://api.alice.<parent>/v1 (set by
// orgTenantBPOpenClaw). That hostname MUST resolve to a per-tenant
// NewAPI Pod with its own Postgres-backed channels list, its own admin
// UI gated by the tenant Keycloak realm, and its own customer-API key
// minted by Catalyst on signup. A shared otech-wide newapi.<otech-fqdn>
// would defeat per-tenant channel routing (alice and bob would share
// the same channel set + audit log + commercial-contract attestation).
//
// Values contract (chart >= 1.3.0, see platform/newapi/chart/values.yaml):
//   - sovereignFQDN          → drives the OpenBao path convention for
//     ExternalSecrets (sovereign/<fqdn>/...).
//   - ingress.host           → customer-facing OpenAI-compatible API at
//     api.<sub>.<parent>/v1
//   - ingress.adminHost      → ops-staff admin UI at
//     admin.<sub>.<parent>
//   - auth.adminUI           → mode=keycloak, issuer = per-tenant realm
//     (alice's tenant Keycloak), clientId
//     "newapi-admin" registered by the tenant
//     realm-config (see #910/#915 C1).
//   - auth.customerAPI       → keyIssuer=catalyst (Catalyst mints
//     per-user bearer keys on signup; the
//     upstream's self-serve portal is OFF).
//   - database (UNSET) → the chart OWNS its Postgres: cnpg.enabled=true
//     (default) renders the per-Org CNPG Cluster +
//     the `bp-newapi-newapi-db-dsn` placeholder Secret
//     that the chart's own database-secret-sync-job
//     PATCHes with the canonical `postgres://...?sslmode=
//     require` DSN. deployment.yaml's $effDbSecret
//     auto-resolves to that Secret when database.
//     existingSecret is left unset (#3858/#3374 — the
//     old `newapi-pg-app`/SQL_DSN override pointed at a
//     name nothing creates and FailedMount'd).
//   - credentials (UNSET) → credentials.autoProvision=true (default)
//     auto-generates `bp-newapi-app-creds` with random
//     SESSION_SECRET + CRYPTO_SECRET (the old
//     `newapi-credentials` override pointed at an
//     uncreated Secret → CreateContainerConfigError).
//   - valkey.enabled=false → the chart's default valkey.url is the
//     host-synced rtz-vCluster Redis, unreachable from
//     inside an Org vCluster; NewAPI runs Postgres-only.
//   - defaultChannels.qwenPartner → channel #1 = partner-hosted Qwen
//     auto-seeded at install time (canonical
//     first-otech default per #915 C4 PR #919).
//
// dependsOn: bp-keycloak (OIDC for admin UI). Postgres is provided by the
// cluster-wide platform cnpg-system operator (#4920 removed the redundant
// per-Org bp-cnpg operator; the chart still OWNS its own CNPG Cluster via
// cnpg.enabled=true). Ordering matters — without the keycloak gate the
// chart's channel-seed post-install Job races the readiness of the dependency and Flux
// retries cost minutes.
const orgTenantBPNewAPI = `# bp-newapi per-tenant (#915, #945) — alice's own NewAPI gateway.
#
# Per umbrella epic #915 + bug #945 (G3 surfaced 2026-05-05): every Organization
# tenant runs its own NewAPI Pod with its own channels list + admin UI.
# OpenClaw's llm.baseURL points here (api.<sub>.<parent>/v1) so each
# tenant's chats route through their own NewAPI which proxies to the
# configured channel — partner-hosted Qwen wired by C4 (PR #919).
#
# A shared otech-wide newapi.<otech-fqdn> would defeat per-tenant
# channel routing, audit isolation, and commercial-contract attestation
# (alice and bob would share the same upstream account). Hence per-
# tenant deployment.
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-newapi
  namespace: {{.Namespace}}
spec:
  interval: 10m
  chart:
    spec:
      chart: bp-newapi
      version: "{{.ChartVersions.NewAPI}}"
      sourceRef:
        kind: HelmRepository
        name: bp-newapi
        namespace: flux-system
  # #4246 — disableWait: the bp-newapi Deployment gates on a non-empty SQL_DSN
  # via its wait-for-sql-dsn initContainer, and that DSN is PATCHed in by the
  # chart's db-dsn-sync POST-INSTALL Helm hook (which composes the DSN from the
  # CNPG cluster-app Secret). With wait enabled Helm blocks on the Deployment
  # becoming Ready BEFORE it runs post-install hooks, so the init never unblocks
  # (SQL_DSN stays empty), the install burns its 15m budget and exits with a
  # context deadline, and the post-install DSN-sync hook never fires: a hard
  # deadlock (verified on the omantel.biz demo Org 2026-06-24). disableWait lets
  # the release reach hook execution, the DSN syncs, and the Pod converges.
  # Keycloak readiness is still gated by dependsOn below; the CNPG Cluster is
  # reconciled by the cluster-wide platform cnpg-system operator (#4920).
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
    # Per-tenant identity zone — drives the OpenBao path convention for
    # ExternalSecrets (sovereign/<fqdn>/newapi/...). The sub.parent form
    # makes the path tenant-unique on a multi-tenant Sovereign.
    sovereignFQDN: {{.Subdomain}}.{{.ParentDomain}}
    # ── Postgres backend (chart-owned CNPG, auto-provisioned) ─────────
    # The bp-newapi chart OWNS its Postgres: cnpg.enabled=true (chart
    # default) renders a per-Org CNPG Cluster 'bp-newapi-newapi-pg' whose
    # '-app' Secret carries the rotating password, plus the placeholder
    # Secret 'bp-newapi-newapi-db-dsn' that the chart's own
    # database-secret-sync-job PATCHes with the canonical DSN
    #   postgres://newapi:<pw>@bp-newapi-newapi-pg-rw.<orgns>:5432/newapi?sslmode=require
    # (scheme 'postgres://', which new-api's DB-driver detection requires —
    # NOT the CNPG-native 'postgresql://'). deployment.yaml's $effDbSecret
    # auto-resolves to that name+key when database.existingSecret is unset,
    # so we MUST NOT override it.
    #
    # #3858 / #3374: a previous overlay pinned
    #   database.existingSecret: newapi-pg-app  (key SQL_DSN)
    # but NOTHING on a real Org creates a 'newapi-pg-app' Secret with a
    # 'SQL_DSN' key — the in-vCluster CNPG renders 'bp-newapi-newapi-pg-app'
    # (key 'uri', scheme 'postgresql://'). The Pod FailedMount on the missing
    # Secret, then 'references non-existent secret key: SQL_DSN'. Leaving
    # database unset lets the chart's canonical auto-provision path converge
    # zero-touch (validated live on the omantel.biz demo Org: newapi 3/3
    # Running, GET /api/status -> 200).
    # ── App credentials (SESSION_SECRET + CRYPTO_SECRET) ──────────────
    # credentials.autoProvision=true (chart default) auto-generates the
    # 'bp-newapi-app-creds' Secret with random 64-char SESSION_SECRET +
    # CRYPTO_SECRET (persistent across reconciles via Helm lookup +
    # resource-policy: keep). We MUST NOT point credentials.existingSecret
    # at an uncreated name: the previous overlay set
    #   credentials.existingSecret: newapi-credentials
    # which nothing creates -> CreateContainerConfigError: secret
    # "newapi-credentials" not found (#3858 root cause #2). Leaving
    # credentials unset lets the chart auto-provision them.
    # ── Valkey cache: DISABLED for the per-Org overlay ────────────────
    # The chart's default valkey.url points at a HOST-placed valkey
    # synced from the rtz vCluster
    #   redis://valkey-primary-x-valkey-x-rtz-vcluster.rtz.svc.cluster.local:6379
    # which is the correct target for the HOST-placed bp-newapi (#3373
    # Batch A) but is UNREACHABLE from inside an Org's own vCluster. NewAPI
    # treats REDIS_CONN_STRING as required when set and CrashLoops on
    # '[FATAL] Redis ping test failed: context deadline exceeded' (#3858
    # root cause #3). NewAPI falls back to an in-process cache when Valkey
    # is off — Postgres holds all durable state — so disabling it is safe.
    # If a genuinely reachable per-Org valkey ships later, set valkey.url to
    # THAT instead of re-enabling this cross-vCluster host.
    valkey:
      enabled: false
    # ── CPU sized to the Org boundary, not to a Sovereign (#6114, UAT row 232) ──
    # The SECOND producer of a per-Org bp-newapi release. The funnel generator
    # (core/services/provisioning/gitops/helmrelease_apps.go, generateNewAPIHR)
    # carries the identical override and the reasoning in full; both doors are
    # enrolled together on purpose, because a fix applied to one producer and
    # not the other is exactly the shape that let UAT row 15 render half its
    # cards for a month.
    #
    # Short form: bp-newapi's chart default is limits.cpu 2
    # (platform/newapi/chart/values.yaml:153) while plan "s" grants
    # limits.cpu "2" for the WHOLE Org
    # (core/controllers/organization/internal/gitops/manifests.go:121). A
    # ResourceQuota counts limits, so the chart default reserved the entire cap
    # and every pod rendered beside it was refused at admission.
    #
    # ── WHAT THIS BLOCK DOES *NOT* SIZE (#6324) ───────────────────────
    # It pins ONE of the THREE quota-counted containers in this release's
    # Pod, and a ResourceQuota admits the POD:
    #   sandbox-bridge    200m  chart default; a NATIVE sidecar
    #                           (initContainers + restartPolicy: Always,
    #                           #3374), counted on k8s 1.29+
    #   newapi            500m  pinned below
    #   metering-sidecar  500m  chart default
    #   ------------------------
    #   POD limits.cpu   1200m
    # Org bundle = 1200m + openclaw 250m + CNPG 500m = 1950m of the 2000m
    # smallest-plan cap — 50m of real headroom, not the 750m a
    # single-container reading suggests. Raising EITHER sidecar by 100m
    # puts the Org over the cap. Both guards now compute this Pod total
    # from the chart; sizing the Pod is #5393, and nothing here changes a
    # value.
    newapi:
      resources:
        requests:
          cpu: 500m
          memory: 256Mi
        limits:
          cpu: 500m
          memory: 1Gi
    # ── Auth: ops-staff admin UI gated by per-tenant Keycloak ─────────
    # Customer-facing API uses Catalyst-minted keys (NewAPI's self-serve
    # portal stays OFF on Catalyst Sovereigns per platform/newapi).
    auth:
      adminUI:
        mode: keycloak
        keycloak:
          issuer: https://keycloak.{{.Subdomain}}.{{.ParentDomain}}/realms/org-{{.Subdomain}}
          clientId: newapi-admin
          callbackPath: /oauth/callback
          existingSecret: newapi-oidc-client-secret
          # #4169 — this per-Org install authenticates against its OWN per-Org
          # realm (issuer above: .../realms/org-<sub>). It MUST NOT push a
          # newapi-admin AppRegistration ConfigMap into the SHARED sovereign
          # realm: that client is owned by the host/Sovereign ops-staff admin UI
          # (bootstrap-kit slot 80a), and a per-Org ConfigMap with the same
          # clientId clobbers the host's redirectUris (bp-sso-bridge keys on
          # clientId and PUT-overwrites) -> Keycloak "Invalid parameter:
          # redirect_uri" on newapi.<sovereign-fqdn> SSO. Disable the sync here
          # explicitly. (The chart also defends via an issuer-realm gate in
          # templates/sso-app-registration.yaml, but the overlay states intent.)
          ssoBridgeSync:
            enabled: false
      customerAPI:
        keyIssuer: catalyst
    # ── Ingress + cert-manager TLS ────────────────────────────────────
    # Two virtual hosts:
    #   api.<sub>.<parent>    → customer-facing OpenAI-compatible /v1/*
    #                          endpoint OpenClaw's llm.baseURL points to.
    #   admin.<sub>.<parent>  → ops-staff admin UI (OIDC against tenant
    #                          Keycloak realm).
    # The wildcard *.<parent> Cert covers the free-subdomain mode hosts;
    # BYO mode adds explicit dnsNames in certificate.yaml above.
    ingress:
      enabled: true
      className: traefik
      host: api.{{.Subdomain}}.{{.ParentDomain}}
      adminHost: admin.{{.Subdomain}}.{{.ParentDomain}}
      tls:
        enabled: true
        issuer: letsencrypt-prod
        apiSecretName: newapi-api-tls
        adminSecretName: newapi-admin-tls
    # ── Default channels: partner-hosted Qwen (canonical #915 C4) ────
    # Channel #1 — auto-seeded at install time by the chart's
    # post-install/post-upgrade channel-seed Helm hook Job. The seed
    # Job probes NewAPI's admin API via GET /api/channel/?keyword=NAME
    # (idempotent) and POSTs the channel if missing. The accountId +
    # contractRef carry the commercial-contract attestation per
    # platform/newapi/README.md compliance posture (operator overlay
    # supplies the legal-team-owned contract reference).
    #
    # Per Inviolable Principle #4 (never hardcode) the endpoint + key are
    # operator-supplied via the Kubernetes Secret
    # ` + "`newapi-channel-qwen-partner`" + ` carrying keys API_KEY (upstream API
    # bearer) and BASE_URL (upstream OpenAI-compatible endpoint URL),
    # plus per-Sovereign ExternalSecret + attestation values that the
    # operator overlays at tenant-create time. See docs/RUNBOOKS.md
    # §Operator-setup for the Secret schema.
    defaultChannels:
      qwenPartner:
        enabled: true
        # F1a (TBD-V45 follow-up #2115): row name MUST be 'qwen' so the
        # row matches sandbox-controller default AllowedChannels=["qwen"]
        # (bootstrap-kit slot 19a's SANDBOX_DEFAULT_CHANNELS:-qwen).
        # Pre-fix the row name carried a partner suffix, which produced
        # 404 channel-not-found on /v1/chat/completions.
        name: qwen
        # Endpoint defaults empty — operator overlay supplies the
        # upstream URL at tenant-create time (or via ExternalSecret
        # mirror of newapi-channel-qwen-partner key BASE_URL). The
        # chart's ` + "`assertChannelAttestation`" + ` gate refuses to render the
        # channel until the operator overlay populates this value.
        endpoint: ""
        models:
          - qwen3.6
          - qwen3-coder
        existingSecret: newapi-channel-qwen-partner
        existingSecretKey: API_KEY
        attestation:
          kind: commercial-contract
          # accountId + contractRef populated by per-Sovereign overlay
          # at tenant-create time (legal-team-owned values; chart gates
          # render until both are non-empty).
          accountId: ""
          contractRef: ""
    # ── Catalyst integration — DELIBERATELY OFF for a per-Org release ──
    # ADR-0003 §3.2's admin-token integration is SOVEREIGN-scoped, not
    # per-Organization, and enabling it here is what broke UAT row G2
    # (#5987).
    #
    # The consumer is a single catalyst-api Pod in catalyst-system, which
    # reads ADMIN_API_TOKEN via secretKeyRef on ONE Secret named
    # catalyst-newapi-admin-token, reflector-mirrored into catalyst-system
    # (see the comment at platform/newapi/chart/templates/
    # external-secret.yaml:55-70). There is exactly one such consumer and
    # one such mirror for the whole Sovereign. Every per-Org release that
    # switches this on therefore renders a SECOND ExternalSecret whose
    # target carries reflection-allowed, so per-Org copies contend for the
    # one catalyst-system mirror — and the paired PushSecret
    # (templates/admin-token-pushsecret.yaml, driven off the SAME
    # remoteRef.key) tries to overwrite the shared OpenBao path with THIS
    # Org's own random token-signing-key ADMIN_SECRET, which would 401
    # per-user key issuance for the entire Sovereign. That reasoning is
    # already written out for the funnel path at
    # core/services/provisioning/gitops/helmrelease_apps.go:512-527, which
    # sets enabled:false for exactly these reasons; this per-Org GitOps
    # writer was simply never brought into line with it.
    #
    # What row G2 actually measured on hw293 (dep a0077ba47e3720e5): the
    # per-Org copy could not even get that far. Its remoteRef.key was
    # sovereign/<fqdn>/newapi/<tenant>/admin-token, and ESO's OpenBao role
    # is asymmetric — external-secrets-read covers secret/{data,metadata}/*
    # (everything) while external-secrets-push grants create/update on the
    # newapi admin-token path ONLY. So the PushSecret 403'd:
    #   g7doora/catalyst-newapi-admin-token-push   Errored
    #     PUT .../v1/secret/metadata/sovereign/... Code: 403 permission denied
    #   newapi/catalyst-newapi-admin-token-push    Synced   (Sovereign-level, catalyst/ path)
    # leaving the paired ExternalSecret in SecretSyncedError forever while
    # the HelmRelease still reported Ready — a silent failure. Re-pointing
    # the path would have made the write SUCCEED and turned a visible error
    # into the destructive cross-Org clobber described above, which is why
    # the fix is to turn the seam off rather than to move it.
    #
    # Nothing inside the per-Org release consumes the Secret, so off is
    # both safe and complete.
    catalystIntegration:
      enabled: false
`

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

const orgTenantBPOpenClaw = `# bp-openclaw (#803, #915) — workspace controller pre-wired to the
# per-tenant Keycloak realm (SSO) and the per-tenant NewAPI gateway
# (OpenAI-compatible LLM endpoint, NOT direct OpenAI).
#
# Per umbrella epic #915:
#   - oidc.issuerURL → per-tenant Keycloak realm (alice's users log in
#     to OpenClaw via alice's own Keycloak).
#   - llm.baseURL    → per-tenant NewAPI /v1 (alice's OpenClaw chats
#     route through alice's NewAPI which proxies to the configured
#     channel — partner-hosted Qwen wired by C4).
#   - llm.defaultModel → "qwen3.6" placeholder; NewAPI maps the model
#     name to a channel.
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-openclaw
  namespace: {{.Namespace}}
spec:
  interval: 10m
  chart:
    spec:
      chart: bp-openclaw
      version: "{{.ChartVersions.OpenClaw}}"
      sourceRef:
        kind: HelmRepository
        name: bp-openclaw
        namespace: flux-system
  dependsOn:
    - name: bp-keycloak
      namespace: {{.Namespace}}
  values:
    # ── OIDC (per-tenant Keycloak SSO) ─────────────────────────────────
    oidc:
      issuerURL: https://keycloak.{{.Subdomain}}.{{.ParentDomain}}/realms/org-{{.Subdomain}}
      clientId: openclaw
      clientSecret:
        name: openclaw-oidc-client-secret
        key: OIDC_CLIENT_SECRET
    # ── LLM gateway (per-tenant NewAPI, OpenAI-compatible) ─────────────
    # newapi runs as a per-tenant HelmRelease (bp-newapi) — alice has
    # her own NewAPI at api.<org-domain>; OpenClaw points its OpenAI
    # client there. The per-user newapi-key-{uuid} Secret carries the
    # end-user's bearer token (ADR-0003 §3.3).
    #
    # #6114: no apiKey here. This block used to pin a controller-side
    # service token at openclaw-newapi-controller-token and justify it as
    # "/readyz probes and any controller-side LLM call that pre-dates a user
    # session". Both claims were false: /readyz has exactly two legs
    # (api-server + OIDC JWKS) and no such controller-side call exists. No
    # producer for that Secret has ever existed, and the chart no longer
    # emits the secretKeyRef, so pinning a name here would configure nothing.
    llm:
      baseURL: https://api.{{.Subdomain}}.{{.ParentDomain}}/v1
      # NewAPI uses the model name to select a backing channel. C4
      # provisions channel #1 = partner-hosted Qwen at tenant-create
      # time so this default routes to the correct upstream.
      defaultModel: qwen3.6
    # ── Legacy aliases (back-compat with chart < 0.2.0) ────────────────
    keycloak:
      realmURL: https://keycloak.{{.Subdomain}}.{{.ParentDomain}}/realms/org-{{.Subdomain}}
      clientID: openclaw
      clientSecretName: openclaw-oidc-client-secret
    newapi:
      baseURL: https://api.{{.Subdomain}}.{{.ParentDomain}}/v1
    tenant:
      namespace: {{.Namespace}}
    # ── Public exposure: Cilium Gateway API (#4272) ────────────────────
    # A Sovereign runs the Cilium Gateway, NOT traefik — the chart's
    # networking.k8s.io/v1 Ingress is INERT here (never reconciled) and
    # its per-host openclaw-tls Certificate sits False forever. Disable it
    # and attach the controller host to the DEDICATED console Gateway whose
    # *.<pool> wildcard TLS listener terminates TLS (no per-host cert),
    # mirroring bp-agenity (#4180).
    ingress:
      enabled: false
    httpRoute:
      enabled: true
      hostnames:
        - {{.OpenClawHost}}
      parentRef:
        # console-isolation (#4054/#4070): openclaw.<slug>.<pool> resolves
        # to the dedicated console-ELB EIP fronting cilium-gateway-console
        # (NOT the apps cilium-gateway). The console Gateway carries the
        # *.<pool> wildcard TLS listener so TLS terminates on the wildcard
        # cert; parenting the apps gateway → envoy 404 on the console ELB.
        name: cilium-gateway-console
        namespace: kube-system
    # CiliumNetworkPolicy fromEntities:[ingress,host,remote-node] — admits
    # BOTH the Cilium Gateway Envoy (so the readyz OIDC-JWKS hairpin to the
    # public host on :443 resolves and the dashboard is reachable) AND the
    # kubelet readiness/liveness probe (else the controller stays 0/1 even
    # after the JWKS egress is fixed). #4272.
    networkPolicy:
      enabled: true
      ingress:
        allowGatewayEntity: true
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
  # Keycloak readiness is still gated by dependsOn below. Mirrors bp-newapi.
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
    # convention as bp-wordpress-tenant + bp-openclaw above so all
    # three Organization apps SSO against ONE tenant Keycloak with distinct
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

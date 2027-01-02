package gitops

// CTL-208 — the per-Organization substrate the org-tenants overlay used to
// carry, rendered by the controller instead.
//
// Until CTL-208 a signup-funnel Organization got two GitOps trees: the
// controller's per-Org repository, and an overlay catalyst-api committed to
// the org-tenants branch of the Sovereign's repository (reconciled by the
// org-tenants Flux Kustomization). The overlay held three things: the
// Organization's Namespace (already the controller's, see namespaceTemplate),
// the per-Organization Keycloak HelmRelease (realm org-<slug>) and the
// own-domain Certificate (a cert-strategy ConfigMap for a free subdomain).
//
// The last two are rendered here, into the home region's host-apps tree
// (vcluster/host-apps, reconciled host-side with targetNamespace <slug>), with
// the overlay's names, namespace and labels, so the kustomize-controller
// applies the same objects in place: the Keycloak release name bp-keycloak,
// its PVCs and the realm org-<slug> are never re-created. The test
// org_tenant_parity_test.go compares this render with the overlay's, object
// by object.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/orgsignin"
)

// exactChartVersionRE is an exact semantic version (no range, no "*"): the
// shape of every bootstrap-kit pin.
var exactChartVersionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)

// OrgTenantKeycloakDoc and OrgTenantCertificateDoc are the host-apps file
// names of the per-Organization Keycloak and the own-domain Certificate (or
// the cert-strategy ConfigMap of a free subdomain). The names are the
// overlay's, so a reader of either tree finds the same document.
const (
	OrgTenantKeycloakDoc    = "bp-keycloak.yaml"
	OrgTenantCertificateDoc = "certificate.yaml"
)

// The two stateful objects of an Organization's tree carry PruneDisabled, so
// no Kustomization deletes them: not the host-apps one, and not the retired
// org-tenants one should a rollback bring it back. The Organization's
// deletion removes them with its namespace, which the vcluster tree renders
// without the guard; the Certificate it also deletes by this name, and the
// Keycloak release it waits for (teardownPerOrgFlux).
const (
	PruneAnnotation          = "kustomize.toolkit.fluxcd.io/prune"
	PruneDisabled            = "disabled"
	OrgTenantKeycloakRelease = orgsignin.Release
)

// OrgTenantCertificateName is the own-domain Certificate's name in the
// Organization's namespace.
func OrgTenantCertificateName(slug string) string { return "console-" + slug + "-tls" }

// DefaultOrgRealmSMTPHost and DefaultOrgRealmSMTPPort are the relay of the
// realms on a Sovereign whose sovereign-variables carry no mail settings (the
// overlay's fallback, before contract C5).
const (
	DefaultOrgRealmSMTPHost = "mail.openova.io"
	DefaultOrgRealmSMTPPort = "587"
)

// OrgTenantInputs is what the per-Organization Keycloak and Certificate need
// beyond the Organization's slug. The controller sets it for every
// Organization with a sign-in of its own (pkg/orgsignin.Own: it has a tenant
// id, whoever made it); nil renders neither document.
type OrgTenantInputs struct {
	// TenantID is the Organization's id (label openova.io/tenant-id);
	// it is the value of the catalyst.openova.io/org-tenant label.
	TenantID string
	// ParentDomain is the zone the Organization's free hosts live under: the
	// spec.tenantPublic.parentDomain, else the Sovereign's own name.
	ParentDomain string
	// OwnDomain is the domain the Organization brought (empty for a free
	// subdomain); its console lives at console.<OwnDomain>.
	OwnDomain string
	// AdminEmail and CompanyName seed the realm (adminEmail, displayName).
	AdminEmail  string
	CompanyName string
	// KeycloakChartVersion is the exact bp-keycloak version: the controller
	// reads it from the bootstrap kit's HelmRelease flux-system/bp-keycloak,
	// or takes the override CATALYST_ORG_BP_KEYCLOAK_VER; empty or a range is
	// refused, so no Sovereign floats to whatever version its registry holds.
	KeycloakChartVersion string
	// RealmSMTPHost and RealmSMTPPort are the relay the realm sends through;
	// an empty host renders no host and port (MAIL_MODE local or none).
	RealmSMTPHost string
	RealmSMTPPort string
	// Form names what an upgrade of the platform may change in every sign-in
	// (OrgSignInForm); the release carries it as OrgSignInFormAnnotation.
	Form string
	// KeepSignIn leaves the release in Git as it is, or absent: it is not this
	// Organization's turn to change (sign_in_turn.go of package controller).
	KeepSignIn bool
}

// OrgSignInFormAnnotation tells a release of the current form from an older one.
const OrgSignInFormAnnotation = "openova.io/sign-in-form"

// OrgSignInForm is a digest of what the sign-ins of all Organizations have in
// common: the template, the chart version, the stage of the secret store and the
// mail relay. It changes with an upgrade and not with one Organization.
func OrgSignInForm(t OrgTenantInputs, listenerStage string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{orgTenantKeycloakTemplate,
		t.KeycloakChartVersion, listenerStage, t.RealmSMTPHost, t.RealmSMTPPort}, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// orgTenantView is what the two templates read: the inputs plus the derived
// hosts, computed the way the overlay computed them.
type orgTenantView struct {
	OrgTenantInputs
	Subdomain     string
	Namespace     string
	ConsoleHost   string
	WordPressHost string
	OpenClawHost  string
	MailHost      string
	IsBYO         bool
}

func newOrgTenantView(slug string, t OrgTenantInputs) (*orgTenantView, error) {
	t.TenantID = strings.TrimSpace(t.TenantID)
	t.ParentDomain = strings.TrimSpace(t.ParentDomain)
	t.OwnDomain = strings.ToLower(strings.TrimSpace(t.OwnDomain))
	if t.TenantID == "" {
		return nil, errors.New("org tenant: tenant id required")
	}
	if t.ParentDomain == "" {
		return nil, errors.New("org tenant: parent domain required")
	}
	t.KeycloakChartVersion = strings.TrimSpace(t.KeycloakChartVersion)
	if !exactChartVersionRE.MatchString(t.KeycloakChartVersion) {
		return nil, fmt.Errorf("org tenant: the bp-keycloak version of the Organization's Keycloak is %q, not an exact version: pin an exact chart version in the bootstrap kit's HelmRelease flux-system/bp-keycloak, or clear the override CATALYST_ORG_BP_KEYCLOAK_VER (chart value controllers.organization.keycloakChartVersion)", t.KeycloakChartVersion)
	}
	v := &orgTenantView{OrgTenantInputs: t, Subdomain: slug, Namespace: slug, IsBYO: t.OwnDomain != ""}
	v.ConsoleHost = "console." + slug + "." + t.ParentDomain
	if v.IsBYO {
		v.ConsoleHost = "console." + t.OwnDomain
	}
	v.WordPressHost = strings.Replace(v.ConsoleHost, "console.", "wordpress.", 1)
	v.OpenClawHost = strings.Replace(v.ConsoleHost, "console.", "openclaw.", 1)
	v.MailHost = strings.Replace(v.ConsoleHost, "console.", "mail.", 1)
	return v, nil
}

// addOrgTenant adds the per-Organization Keycloak and Certificate to the home
// region's host-apps tree and points that tree's index at them. Called by
// Render AFTER addRegionBaselineTrees: the other regions' baseline keeps
// HostAppsResources, so the Keycloak runs in the home region only.
func addOrgTenant(files map[string]string, view *renderView, in Inputs) error {
	if in.OrgTenant == nil {
		return nil
	}
	t, err := newOrgTenantView(in.Slug, *in.OrgTenant)
	if err != nil {
		return err
	}
	view.Tenant = t
	files[SharedHostAppsDir+"/"+OrgTenantCertificateDoc] = orgTenantCertificateTemplate
	home := append(append([]string(nil), view.HostAppsResources...), OrgTenantCertificateDoc)
	if !in.OrgTenant.KeepSignIn {
		files[SharedHostAppsDir+"/"+OrgTenantKeycloakDoc] = orgTenantKeycloakTemplate
		home = append(home, OrgTenantKeycloakDoc)
	}
	view.HomeHostAppsResources = sortedResources(home)
	files[SharedHostAppsDir+"/kustomization.yaml"] = homeHostAppsKustomizationTemplate
	return nil
}

// homeHostAppsKustomizationTemplate is the home region's host-apps index when
// the Organization carries the per-Organization substrate.
const homeHostAppsKustomizationTemplate = `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
{{- range .HomeHostAppsResources }}
  - {{ . }}
{{- end }}
`

// orgTenantKeycloakTemplate is the overlay's bp-keycloak HelmRelease, moved
// here unchanged but for the two labels the overlay's kustomization added as
// commonLabels, now written on the object.
const orgTenantKeycloakTemplate = `# The per-Organization Keycloak (realm org-<slug>), moved from the org-tenants
# overlay by CTL-208 with the same name, namespace and values.
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-keycloak
  namespace: {{ .Tenant.Namespace }}
  labels:
    catalyst.openova.io/org-tenant: {{ quote .Tenant.TenantID }}
    catalyst.openova.io/org-subdomain: {{ .Tenant.Subdomain }}
  # Holds the realm: no Kustomization prunes it (a rollback of the hand-over
  # would); the Organization's deletion removes it with its namespace.
  annotations:
    kustomize.toolkit.fluxcd.io/prune: disabled
{{- if .Tenant.Form }}
    openova.io/sign-in-form: {{ quote .Tenant.Form }}
{{- end }}
spec:
  interval: 10m
  chart:
    spec:
      chart: bp-keycloak
      version: {{ quote .Tenant.KeycloakChartVersion }}
      sourceRef:
        kind: HelmRepository
        name: bp-keycloak
        namespace: flux-system
  # A release that failed (no room, a node away) is tried again by itself, in
  # place: nothing is uninstalled, so the realm stays. What waits for the sign-in
  # goes on without a hand.
  install:
    timeout: 15m
    strategy:
      name: RetryOnFailure
      retryInterval: 5m
  upgrade:
    timeout: 15m
    cleanupOnFail: true
    strategy:
      name: RetryOnFailure
      retryInterval: 5m
  valuesFrom:
    - kind: Secret
      name: org-tenant-smtp-credentials
      valuesKey: smtp-user
      targetPath: smtp.user
      optional: true
    - kind: Secret
      name: org-tenant-smtp-credentials
      valuesKey: smtp-pass
      targetPath: smtp.password
      optional: true
  values:
    # The store's listener stage (SEC-330), the one value of the Sovereign the
    # controller is given beside the store's address: the secrets library's Jobs
    # of this release dial the address of that stage.
    global:
      openbaoListenerStage: {{ quote .OpenBaoListenerStage }}
    # requests == limits: the Organization namespace admits Guaranteed pods only.
    keycloak:
      resources:
        requests:
          cpu: "1"
          memory: 2Gi
        limits:
          cpu: "1"
          memory: 2Gi
      postgresql:
        primary:
          resources:
            requests:
              cpu: 500m
              memory: 512Mi
            limits:
              cpu: 500m
              memory: 512Mi
      keycloakConfigCli:
        resources:
          requests:
            cpu: 250m
            memory: 256Mi
          limits:
            cpu: 250m
            memory: 256Mi
    sovereignFQDN: {{ .Tenant.Subdomain }}.{{ .Tenant.ParentDomain }}
    sovereignRealm:
      enabled: true
    gateway:
      enabled: true
      host: keycloak.{{ .Tenant.Subdomain }}.{{ .Tenant.ParentDomain }}
      parentRef:
        # The per-Organization Keycloak is served by the console gateway.
        name: cilium-gateway-console
        namespace: kube-system
        sectionName: ""
    # Outbound realm email: the Sovereign's MAIL_MODE relay; local and none render no host.
    smtp:
{{- if .Tenant.RealmSMTPHost }}
      host: {{ .Tenant.RealmSMTPHost }}
      port: {{ quote .Tenant.RealmSMTPPort }}
{{- end }}
      from: noreply@{{ .Tenant.Subdomain }}.{{ .Tenant.ParentDomain }}
      ssl: "false"
      starttls: "true"
      auth: "true"
    realmConfig:
      tenant:
        enabled: true
        subdomain: {{ .Tenant.Subdomain }}
        realmName: org-{{ .Tenant.Subdomain }}
        displayName: {{ quote .Tenant.CompanyName }}
        adminEmail: {{ quote .Tenant.AdminEmail }}
        groups:
          - org-admin
          - org-user
        clients:
          - id: catalyst-ui
            publicClient: true
            redirectURIs:
              - https://{{ .Tenant.ConsoleHost }}/*
          - id: wordpress
            publicClient: false
            redirectURIs:
              - https://{{ .Tenant.WordPressHost }}/*
          - id: openclaw
            publicClient: false
            redirectURIs:
              - https://{{ .Tenant.OpenClawHost }}/*
          - id: stalwart
            publicClient: false
            redirectURIs:
              - https://{{ .Tenant.MailHost }}/*
        parentDomain: {{ .Tenant.ParentDomain }}
`

// orgTenantCertificateTemplate is the overlay's certificate.yaml: the
// Certificate of an own-domain Organization's hosts, or for a free subdomain
// (covered by the certificate of its own zone) the cert-strategy ConfigMap that
// records it. The file always renders an object: it is listed in the index.
const orgTenantCertificateTemplate = `{{- if .Tenant.IsBYO }}
# The own-domain Certificate, moved from the org-tenants overlay by CTL-208.
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: console-{{ .Tenant.Subdomain }}-tls
  namespace: {{ .Tenant.Namespace }}
  labels:
    catalyst.openova.io/org-tenant: {{ quote .Tenant.TenantID }}
    catalyst.openova.io/org-subdomain: {{ .Tenant.Subdomain }}
  # Holds the issued certificate: no Kustomization prunes it; the
  # Organization's deletion removes it by name (teardownPerOrgFlux).
  annotations:
    kustomize.toolkit.fluxcd.io/prune: disabled
spec:
  secretName: console-{{ .Tenant.Subdomain }}-tls
  issuerRef:
    name: letsencrypt-prod
    kind: ClusterIssuer
  dnsNames:
    - {{ .Tenant.ConsoleHost }}
    - {{ .Tenant.WordPressHost }}
    - {{ .Tenant.OpenClawHost }}
    - {{ .Tenant.MailHost }}
{{- else }}
# A free subdomain: the certificate of the Organization's own zone covers every host.
apiVersion: v1
kind: ConfigMap
metadata:
  name: cert-strategy-{{ .Tenant.Subdomain }}
  namespace: {{ .Tenant.Namespace }}
  labels:
    catalyst.openova.io/org-tenant: {{ quote .Tenant.TenantID }}
    catalyst.openova.io/org-subdomain: {{ .Tenant.Subdomain }}
data:
  strategy: wildcard-organization-zone
  parentDomain: {{ .Tenant.ParentDomain }}
  notes: |
    The certificate of the Organization's own zone below this parent zone
    (*.<slug>.<parentDomain>, kube-system/org-wildcard-tls-<slug>-<parent, dashed>)
    covers every host. The organization-controller writes it; its copy in
    this namespace serves the Organization's mail server.
{{- end }}
`

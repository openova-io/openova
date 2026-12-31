// org_tenant_org_cr.go — the Organization record of the Organization funnel
// comes from Git (CTL-180). The funnel (POST /api/v1/organizations →
// runOrganizationPipeline) provisions a vCluster GitOps overlay, DNS,
// Keycloak and the console host of the Organization console index (package
// orgconsole, derived from the record), and the canonical Organization
// (orgs.openova.io/v1) that the org-controller reconciles into the per-Org
// vCluster, Keycloak group and Gitea org, and that every day-2 surface of the
// console keys off (#3687).
//
// The Organization is never written to the cluster here. Its create commits
// the file clusters/<fqdn>/intent/organizations/<slug>.yaml of the fleet
// repository (intent.CreateOrganization, scope fleet-intent), and its delete
// deletes that file (intent.DeleteOrganization); the Kustomization
// sovereign-intent applies the folder and prunes what leaves it. The
// storefront door commits its file through the internal route of package
// orgintake (CTL-205); the delete adopts an Organization created before.
// The spec shape is the one that door mints, so both doors give one shape.

package handler

import (
	"context"
	"errors"
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/owndomain"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/tenantpublic"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgconsole"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgpromote"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// organizationGVR is the cluster-scoped Organization CR the org-controller
// reconciles. MUST match core/controllers/organization (orgapi/types.go is
// registered cluster-scoped) and the provisioning consumer's POST path
// `/apis/orgs.openova.io/v1/organizations`.
func organizationGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "orgs.openova.io", Version: "v1", Resource: "organizations"}
}

// TenantIndex is the Organization console index (package orgconsole): derived
// from the pipeline records and the Organization objects, never stored.
type TenantIndex = orgconsole.Index

// NewTenantIndex returns an empty console index.
func NewTenantIndex() *TenantIndex { return orgconsole.New() }

// SetTenantIndex wires the console index the console routes resolve hosts by.
func (h *Handler) SetTenantIndex(x *TenantIndex) { h.tenants = x }

// tenantSources names what the index is derived from: the pipeline records
// and, when the Sovereign client is wired, the Organization objects.
func (h *Handler) tenantSources() orgconsole.Sources {
	src := orgconsole.Sources{ConsoleHost: deriveConsoleHost}
	if s := h.orgTenantDeps.Store; s != nil {
		src.Records = s.List
	}
	if deps, err := h.sovereignDepsFor(); err == nil && deps != nil && deps.dyn != nil {
		src.Organizations = func(ctx context.Context) ([]unstructured.Unstructured, error) {
			list, err := deps.dyn.Resource(organizationGVR()).Namespace("").List(ctx, metav1.ListOptions{})
			if err != nil {
				return nil, err
			}
			return list.Items, nil
		}
	}
	return src
}

// ReconcileOrgConsolesOnce is one pass: rebuild the index, then re-run the
// held records whose Organization is now ready. orgconsole.Run calls it at
// start and on each burst of Organization and namespace events.
func (h *Handler) ReconcileOrgConsolesOnce(ctx context.Context) {
	if h == nil || h.tenants == nil {
		return
	}
	if err := ownDomainPass(ctx, h).Run(ctx); err != nil {
		h.log.Warn("org-tenant: the own domain is not yet in every file of an Organization ordered with one; the next pass retries", "err", err)
	}
	items, listed, err := h.tenants.Rebuild(ctx, h.tenantSources())
	if err != nil {
		h.log.Warn("org-console-index: rebuild failed; the previous index stays, the next event retries", "err", err)
		return
	}
	if s := h.orgTenantDeps.Store; listed && s != nil {
		orgpromote.Run(ctx, s.ListPending(), items, s.Get, h.runOrganizationPipeline)
	}
}

// ownDomainPass is the backfill of package owndomain over this Sovereign's
// records: spec.tenantPublic is what organizationCR writes for a new order
// (CTL-208).
func ownDomainPass(ctx context.Context, h *Handler) owndomain.Pass {
	p := owndomain.Pass{ValidSlug: orgSlugRE.MatchString, Intent: h.orgIntent, Author: intentAuthor(ctx), Log: h.log,
		Want: func(rec store.OrganizationProvisionRecord) map[string]any {
			targets := tenantpublic.Targets(rec.OTECHFQDN, h.poolDomainsForOrgCreate(h.orgTenantDeps), parentDomainName)
			return owndomain.Of(organizationCR(rec, h.orgTenantDeps.OTECHFQDN, targets...))
		}}
	if s := h.orgTenantDeps.Store; s != nil {
		p.Records = s.List()
	}
	return p
}

// orgSlugRE mirrors the provisioning-side guard (organization_create.go's
// validTenantSlug) AND the tenant-service input boundary: a slug becomes the
// Organization name, the vCluster name, the Keycloak group leaf and the
// Gitea Org name, so it must be a DNS-/namespace-/repo-safe 3-31 token
// starting with a letter. The Organization funnel's validSubdomain accepts RFC-1123
// labels that this rejects (digit-leading, 1-2 chars), so we re-check here
// and commit no Organization (loud warn, pipeline NOT failed) rather than
// commit one the org-controller's CEL validation would reject.
var orgSlugRE = regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)

// SetOrganizationIntent wires the Organization routes to Git (CTL-180).
func (h *Handler) SetOrganizationIntent(f func(context.Context) (intent.Deps, error)) {
	h.orgIntent = f
}

// createOrgOrganizationCR commits the Organization of a completed provision
// record (intent.CreateOrganization) and waits up to the sync wait for Flux to
// apply it. Best-effort: a failure is logged and does NOT fail the pipeline,
// whose step 7 runs again (the console index pass, a reconcile) while the
// record is held, and the vCluster/DNS/Keycloak it provisioned stay valid. A
// file of the slug, or a live Organization of the slug without one, is
// success and is kept as it is, as AlreadyExists was.
func (h *Handler) createOrgOrganizationCR(ctx context.Context, rec store.OrganizationProvisionRecord) {
	slug := strings.ToLower(strings.TrimSpace(rec.Subdomain))
	if !orgSlugRE.MatchString(slug) {
		h.log.Warn("org-tenant: skipping Organization — subdomain is not a valid Org slug",
			"subdomain", rec.Subdomain, "expected", "[a-z][a-z0-9-]{2,30}", "org_tenant_id", rec.OrganizationID)
		return
	}
	d, err := intent.OrganizationsReady(ctx, h.orgIntent)
	if err == nil {
		var out intent.Outcome
		out, err = intent.CreateOrganization(ctx, d, organizationCR(rec, h.orgTenantDeps.OTECHFQDN, tenantpublic.Targets(rec.OTECHFQDN, h.poolDomainsForOrgCreate(h.orgTenantDeps), parentDomainName)...), intentAuthor(ctx), gitwrite.ViaAPI)
		if err == nil {
			h.log.Info("org-tenant: Organization committed", "slug", slug, "org_tenant_id", rec.OrganizationID,
				"change_id", out.ChangeID, "commit", out.Commit, "applied", out.State == "", "kind", rec.Kind, "tier", rec.Tier)
			return
		}
	}
	var conflict *gitwrite.ConflictError
	if errors.As(err, &conflict) || errors.Is(err, intent.ErrOrganizationExists) {
		h.log.Info("org-tenant: Organization exists; kept as it is", "slug", slug, "org_tenant_id", rec.OrganizationID)
		return
	}
	h.log.Error("org-tenant: Organization not committed — step 7 commits it when the pipeline runs again",
		"slug", slug, "org_tenant_id", rec.OrganizationID, "err", err)
}

// removeOrganization removes the Organization of rec through the one removal of
// every route (binding.RemoveOrganization). Flux prunes the Organization,
// which fires the org-controller finalizer cascade, the only complete teardown
// (#5426). A slug that fails orgSlugRE never had a file: nothing to remove. A
// record already deleted is a removal that goes on: it never takes another
// tenant's Organization of the same name.
func removeOrganization(ctx context.Context, d intent.Deps, idx capability.Index, rec store.OrganizationProvisionRecord) (binding.Removed, error) {
	m := binding.Removal{Org: strings.ToLower(strings.TrimSpace(rec.Subdomain)), Author: intentAuthor(ctx), Via: gitwrite.ViaAPI}
	if !orgSlugRE.MatchString(m.Org) {
		return binding.Removed{RecordGone: true}, nil
	}
	if rec.State == store.STSDeleted {
		m.Tenant = rec.OrganizationID
	}
	return binding.RemoveOrganization(ctx, d, idx, m)
}

// parentDomainName is the name of a parent domain of the pool.
func parentDomainName(p OrganizationParentDomain) string { return p.Name }

// organizationCR builds the Organization of a provision record. The spec
// shape mirrors core/controllers/organization/internal/orgapi.OrganizationSpec
// verbatim. sovereignFQDN seeds spec.sovereignRef; the Kind/Tier/BillingMode
// the funnel resolved carry straight through, and empties default the way the
// provisioning consumer defaults them (kind→customer, tier→org,
// billingMode→real), so every door mints an identical shape. ownTargets: see
// package tenantpublic (CTL-208).
func organizationCR(rec store.OrganizationProvisionRecord, sovereignFQDN string, ownTargets ...string) *unstructured.Unstructured {
	slug := strings.ToLower(strings.TrimSpace(rec.Subdomain))
	displayName := strings.TrimSpace(rec.CompanyName)
	if displayName == "" {
		displayName = slug
	}
	kind := strings.ToLower(strings.TrimSpace(rec.Kind))
	if kind != "internal" && kind != "customer" {
		kind = "customer"
	}
	tier := strings.ToLower(strings.TrimSpace(rec.Tier))
	if tier == "" {
		tier = "org"
	}
	billingMode := strings.ToLower(strings.TrimSpace(rec.BillingMode))
	if billingMode == "" {
		billingMode = "real"
	}
	// Purchased plan slug → spec.planSlug (#4292). Empty / unknown defaults to
	// "s" so the org-controller always materializes a cap rather than running
	// the Organization's vCluster uncapped. The plan sizes that vCluster; it
	// never selects the boundary (every Organization gets one, orgIsolation).
	// Normalised against catalogPlanSlugs, the ONE list the create door reads.
	planSlug := strings.ToLower(strings.TrimSpace(rec.PlanSlug))
	if !isCatalogPlanSlug(planSlug) {
		planSlug = "s"
	}
	parentDomain := strings.ToLower(strings.TrimSpace(rec.ParentDomain))

	spec := map[string]any{
		"slug":         slug,
		"displayName":  displayName,
		"kind":         kind,
		"tier":         tier,
		"planSlug":     planSlug,
		"billingMode":  billingMode,
		"sovereignRef": strings.TrimSpace(sovereignFQDN),
		"owners": []any{
			map[string]any{
				"email": strings.TrimSpace(rec.AdminEmail),
				"role":  "owner",
			},
		},
	}
	// A parent zone seeds TenantPublic so the org-controller renders the
	// `<slug>.<parentDomain>` HTTPRoute; absent parent → no route (mirrors
	// organization_create.go's guard). An own domain adds ownDomain and its
	// targets, which name the console certificate and the CNAME check.
	if tp := tenantpublic.Spec(parentDomain, slug, rec.DomainMode == store.OrganizationDomainBYO, rec.BYODomain, ownTargets); tp != nil {
		spec["tenantPublic"] = tp
	}
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "orgs.openova.io/v1",
			"kind":       "Organization",
			"metadata": map[string]any{
				"name": slug,
				"labels": map[string]any{
					"openova.io/tenant-id": rec.OrganizationID,
					"openova.io/source":    "org-tenant-funnel",
				},
			},
			"spec": spec,
		},
	}
}

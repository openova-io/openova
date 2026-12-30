// organization_funnel_apps.go — ADR-0015 D5: one install path.
//
// The signup funnel (runOrganizationPipeline) used to commit the Org's
// applications — bp-wordpress-tenant, bp-stalwart-tenant, bp-agenity —
// into the legacy org-tenants GitOps
// overlay as BARE HelmReleases, beside (never through) the Application CR
// the console creates. Two install primitives meant two status models, two
// placement models and Organizations whose apps were invisible to every
// Application-keyed surface (measured on one Organization: six
// HelmReleases, zero Application CRs).
//
// Now the overlay carries only the Org substrate (namespace, the per-Org
// Keycloak IdP, the BYO certificate), and each application becomes an
// Application CR through createApplicationInstance — THE function the
// console dialog calls — once the Organization's boundary is observed
// Ready. The Helm values the overlay used to inline become the
// Application's spec.parameters verbatim, so the rendered workload is
// unchanged; placement, regions and Environment are resolved by the same
// reference validation every other door uses (ADR-0015 D4).
package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/application/admission"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgintake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/placementmode"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// funnelApplicationFiles are the overlay templates that describe an
// APPLICATION (not Org substrate). They are rendered — their values are
// the Application parameters — but never committed as HelmReleases. The
// per-Organization gateway and proxy shell are not among them (AIP-181):
// an Organization runs neither.
var funnelApplicationFiles = map[string]bool{
	"bp-wordpress-tenant.yaml": true,
	"bp-stalwart-tenant.yaml":  true,
	"bp-agenity.yaml":          true,
}

// isFunnelApplicationFile reports whether an overlay file is an
// Application the funnel installs through createApplicationInstance.
func isFunnelApplicationFile(name string) bool { return funnelApplicationFiles[name] }

// funnelApplication is one application the funnel installs.
type funnelApplication struct {
	// Name — the Application name (the HelmRelease name without "bp-").
	Name string
	// Blueprint — the Blueprint CR name (the chart name, e.g. bp-agenity).
	Blueprint string
	// Parameters — the Helm values, verbatim.
	Parameters map[string]interface{}
}

// funnelApplicationsFromOverlay extracts the applications from a rendered
// overlay. Order is deterministic (by file name).
func funnelApplicationsFromOverlay(files map[string]string) ([]funnelApplication, error) {
	names := make([]string, 0, len(files))
	for n := range files {
		if isFunnelApplicationFile(n) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	out := make([]funnelApplication, 0, len(names))
	for _, n := range names {
		var hr struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Chart struct {
					Spec struct {
						Chart string `json:"chart"`
					} `json:"spec"`
				} `json:"chart"`
				Values map[string]interface{} `json:"values"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal([]byte(files[n]), &hr); err != nil {
			return nil, fmt.Errorf("parse %s: %w", n, err)
		}
		bp := strings.TrimSpace(hr.Spec.Chart.Spec.Chart)
		if bp == "" {
			return nil, fmt.Errorf("%s: no chart name", n)
		}
		params := hr.Spec.Values
		if params == nil {
			params = map[string]interface{}{}
		}
		out = append(out, funnelApplication{
			Name:       strings.TrimPrefix(hr.Metadata.Name, "bp-"),
			Blueprint:  bp,
			Parameters: params,
		})
	}
	return out, nil
}

// RenderTenantOverlay renders the values of the initial Applications.
func (w DefaultOrganizationGitOpsWriter) RenderTenantOverlay(rec store.OrganizationProvisionRecord) (map[string]string, error) {
	if w.ImageRegistry != nil {
		return renderOrganizationOverlayFor(rec, w.ChartVersions, w.ImageRegistry)
	}
	return renderOrganizationOverlay(rec, w.ChartVersions)
}

// errNoInitialApplicationRenderer: the GitOps writer renders no overlay (a
// test double), so the initial Applications have no values.
var errNoInitialApplicationRenderer = errors.New("the GitOps writer renders no overlay: the initial applications have no values")

// InstallInitialApplications commits the initial Applications list picks for
// the plan of rec (orgintake.InitialApplicationsOf for the console pipeline,
// the names orgintake.HandleCreate and HandleApplications pass for the storefront) through the
// console's create function, the overlay templates' Helm values as parameters. A
// file there is Present; one not committed yet is Waiting with the reason.
// Once none waits it writes the Organization's sections of the shared
// implementations from its Application files (writeKeptSections).
func (h *Handler) InstallInitialApplications(ctx context.Context, rec store.OrganizationProvisionRecord, list func(plan string) ([]string, error)) (orgintake.Applications, error) {
	out := orgintake.Applications{Committed: []string{}, Present: []string{}, Waiting: []orgintake.Waiting{}, Refused: []orgintake.Waiting{}}
	names, err := list(rec.PlanSlug)
	if err != nil {
		return out, err
	}
	if h.orgTenantDeps.GitOps == nil {
		return out, errNoInitialApplicationRenderer
	}
	files, err := h.orgTenantDeps.GitOps.RenderTenantOverlay(rec)
	if err != nil {
		return out, fmt.Errorf("render the initial applications: %w", err)
	}
	rendered, err := funnelApplicationsFromOverlay(files)
	if err != nil {
		return out, err
	}
	client, err := h.dynamicClientOrFallback()
	if err != nil {
		return out, err
	}
	byName := map[string]funnelApplication{}
	for _, a := range rendered {
		byName[a.Name] = a
	}
	org := strings.ToLower(strings.TrimSpace(rec.Subdomain))
	for _, name := range names {
		app, ok := byName[name]
		if !ok {
			return out, fmt.Errorf("the initial application %s has no overlay template", name)
		}
		body := instances.CreateInstanceRequest{Blueprint: app.Blueprint, Org: org, Name: app.Name, Values: app.Parameters}
		body.Sanitise()
		if shapeErr := body.ValidateShape(); shapeErr != nil {
			return out, fmt.Errorf("initial application %s: %s", app.Name, shapeErr.Message)
		}
		var done intent.Outcome
		_, _, err := h.createApplicationInstance(ctx, client, &body, "", &done)
		var cerr *refError
		if err != nil && !errors.As(err, &cerr) {
			// CTL-162 — the commit failed, or the routes are not adopted
			// yet: hold on its status; the next pass commits again.
			status, refusal := intent.Refusal(err)
			cerr = &refError{Status: status, Code: fmt.Sprint(refusal["error"]), Message: err.Error()}
		}
		switch {
		case err == nil && done.Noop: // the same request found its record of an earlier pass
			out.Present = append(out.Present, name)
		case err == nil:
			out.Committed = append(out.Committed, name)
		case cerr.Status == http.StatusConflict && (cerr.Code == string(admission.CodeNameCollision) ||
			cerr.Code == string(admission.CodeMultiInstanceDisabled)):
			// Its file is there (an earlier pass), or the Org already holds
			// its single instance of the Blueprint — idempotent.
			out.Present = append(out.Present, name)
		case placementmode.Final(cerr.Code): // no repeat of the request changes it
			out.Refused = append(out.Refused, orgintake.Waiting{Name: name, Reason: cerr.Code + ": " + cerr.Message})
		default:
			// The references do not resolve yet (no Environment or
			// namespace), the apiserver blipped, or the create failed: hold.
			out.Waiting = append(out.Waiting, orgintake.Waiting{Name: name, Reason: cerr.Code + ": " + cerr.Message})
		}
	}
	if !out.Complete() {
		return out, nil
	}
	return out, h.writeKeptSections(ctx, org)
}

// writeKeptSections writes the sections of the shared implementations that
// the Application files of org bind (binding.RewriteSections). The delete of an
// Organization removes its sections and keeps its repository, so one created
// again under the same name gets its earlier Applications back from their files
// at once, and each would wait for a binding that nobody writes. An Organization
// whose files bind no shared implementation, and a section that is in place,
// commit nothing. A failure that a repeat can heal is the error, so the caller
// repeats the pass; a refusal for good (no room, the Organization is deleted) is
// logged and holds nothing: the catalogue's read route shows it.
func (h *Handler) writeKeptSections(ctx context.Context, org string) error {
	ref := binding.RewriteSections(ctx, h.appIntent, h.endpointDeps.CapabilityIndex, org, h.chartVersion, intentAuthor(ctx))
	if ref == nil {
		return nil
	}
	if ref.Status < http.StatusInternalServerError {
		h.log.Warn("org-tenant: a shared section of the Organization is refused", "slug", org, "code", ref.Code, "reason", ref.Message)
		return nil
	}
	return fmt.Errorf("%s: %s", ref.Code, ref.Message)
}

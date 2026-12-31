package orgintake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// remove removes the Application name of Organization org through the
// commit path of package intent, with the Application dependencies deps: the
// Application's file is deleted as the console deletes one (a live
// Application without a file is adopted first), and Flux prunes the object.
// Its sections of shared Contexts are rebuilt without it before and once more
// after, as the console does (package binding, remove.go); an uninstall sent
// again for an Application already gone rebuilds them too.
// With legacy, the earlier pipeline's WordPress of org is removed first, in
// its own one commit (removeLegacy). present is false when neither the
// earlier pipeline's files, nor the Application's file, nor its object is
// there: nothing was committed. An Application the platform owns is refused
// with ErrPlatformOwned.
func remove(ctx context.Context, deps intent.DepsFunc, org, name string, legacy bool) (bool, intent.Outcome, error) {
	d, err := intent.Ready(ctx, deps, org)
	if err != nil {
		return false, intent.Outcome{}, err
	}
	live := d.Cache.Get(d.ClusterID, "application", org, name)
	content, _, rerr := d.Git.Read(ctx, gitwrite.OrgIntent(org), intent.TenantRepo(org), intent.ApplicationPath(name))
	if rerr != nil && !errors.Is(rerr, gitwrite.ErrNotFound) {
		return false, intent.Outcome{}, rerr
	}
	// The platform's own Application is refused from the moment its file is
	// committed, before it is live as well as after, and before anything is
	// committed, the earlier pipeline's files included.
	if (live != nil && intent.PlatformOwned(live)) || (rerr == nil && committedPlatformOwned(content)) {
		return false, intent.Outcome{}, fmt.Errorf("the Application %s of %s %w", name, org, ErrPlatformOwned)
	}
	removedLegacy, legacyOut := false, intent.Outcome{}
	if legacy {
		if removedLegacy, legacyOut, err = removeLegacy(ctx, d, org); err != nil {
			return removedLegacy, intent.Outcome{}, err
		}
	}
	if rerr != nil && live == nil {
		if ref := binding.Rebuild(ctx, d, nil, org, false, gitwrite.Identity{}); ref != nil {
			return removedLegacy, legacyOut, ref
		}
		return removedLegacy, legacyOut, nil
	}
	if live != nil {
		if d, err = intent.Ready(ctx, deps, org, live); err != nil {
			return removedLegacy, intent.Outcome{}, err
		}
	}
	if ref := binding.RemoveSections(ctx, d, nil, org, []string{name}, gitwrite.Identity{}); ref != nil {
		return removedLegacy, intent.Outcome{}, ref
	}
	out, err := intent.DeleteApplication(ctx, d, org, name, gitwrite.Identity{}, gitwrite.ViaEvent)
	if err != nil {
		return true, out, err
	}
	if ref := binding.Rebuild(ctx, d, nil, org, false, gitwrite.Identity{}); ref != nil {
		return true, out, ref
	}
	return true, out, nil
}

// legacyInstalled refuses, 409 LegacyInstallRefusal, the install of
// LegacyProduct on an Organization that still runs the earlier pipeline's
// WordPress: nothing is committed, never a second copy. It reports whether it
// answered the request (the 409, or the error's answer when it cannot tell); false means
// the install goes on.
func (rt *Route) legacyInstalled(w http.ResponseWriter, ctx context.Context, slug string) bool {
	if rt.apps == nil {
		refuse(w, http.StatusServiceUnavailable, "intent-not-ready", "the Applications of an Organization are not configured on this catalyst-api; nothing was committed")
		return true
	}
	d, err := intent.Ready(ctx, rt.apps, slug)
	if err == nil {
		var legacy bool
		if legacy, err = LegacyWordPress(ctx, d, slug); err == nil && legacy {
			refuse(w, http.StatusConflict, "legacy-application", LegacyInstallRefusal)
			return true
		}
	}
	if err != nil {
		intent.WriteRefusal(w, err)
		return true
	}
	return false
}

// ErrPlatformOwned is an Application the platform owns (a chart seeds it, or
// it is a spine Application): it is not a product of the Organization's order,
// and an uninstall does not remove it. It applies from the commit of the
// Application's file on, before the Application is live as well as after.
var ErrPlatformOwned = errors.New("is the platform's own Application from the commit of its file on, live or not yet; an uninstall does not remove it")

// committedPlatformOwned reports whether the committed file content of an
// Application holds an Application the platform owns (intent.PlatformOwned).
// A file that holds no object is not.
func committedPlatformOwned(content []byte) bool {
	m := map[string]any{}
	if err := yaml.Unmarshal(content, &m); err != nil || len(m) == 0 {
		return false
	}
	return intent.PlatformOwned(&unstructured.Unstructured{Object: m})
}

// HandleApplications serves the day-2 change of one product of Organization
// {id}, the only way the provisioning service changes what an Organization
// runs after its order:
//
//	POST   /api/v1/internal/organizations/{id}/applications?tenant=<tenant id>            {"product": "<catalogue id>"}
//	DELETE /api/v1/internal/organizations/{id}/applications/{product}?tenant=<tenant id>
//
// tenant is the id of the caller's record. An Organization another record made
// is 409 "organization-of-another-record" and nothing is committed; a call
// without it (an older provisioning service) is served as before.
//
// An install commits the product's Application (ApplicationOf) as the
// initial Applications are committed; a product the Organization already
// runs commits nothing and answers 200 "present". An Application that cannot
// be committed yet (its namespace is not in the cache, the commit path is not
// ready) answers 503 "application-waiting" with the reason, so the caller
// asks again. An uninstall removes the Application's file, 202; one already
// gone answers 200 "absent". An Organization without a file is 404
// "no-organization". The WordPress the earlier pipeline installed counts as
// the product (legacy_application.go): its install answers 409
// "legacy-application", its uninstall removes those files.
func (rt *Route) HandleApplications(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		w.Header().Set("Allow", "POST, DELETE")
		refuse(w, http.StatusMethodNotAllowed, "method-not-allowed", "this route accepts POST and DELETE only")
		return
	}
	if !rt.authenticate(w, r) {
		return
	}
	slug := chi.URLParam(r, "id")
	if !slugRE.MatchString(slug) {
		refuse(w, http.StatusUnprocessableEntity, "invalid-slug", fmt.Sprintf("%q is not the name of an Organization; nothing was committed", slug))
		return
	}
	product, ok := productOf(w, r)
	if !ok {
		return
	}
	app, err := ApplicationOf(product)
	retired := errors.Is(err, ErrRetired)
	switch {
	case retired && r.Method == http.MethodPost:
		refuse(w, http.StatusUnprocessableEntity, "retired-product", err.Error()+"; nothing was committed")
		return
	case err != nil && !retired:
		refuse(w, http.StatusUnprocessableEntity, "unknown-product", err.Error()+"; nothing was committed")
		return
	}
	d, err := intent.OrganizationsReady(r.Context(), rt.orgs)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	file, _, err := intent.ReadOrganization(r.Context(), d, slug)
	if errors.Is(err, gitwrite.ErrNotFound) {
		refuse(w, http.StatusNotFound, "no-organization", fmt.Sprintf("there is no Organization %s on this Sovereign; nothing was committed", slug))
		return
	}
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	if binding.OfAnotherRecord(strings.TrimSpace(file.GetLabels()[tenantIDLabel]), strings.TrimSpace(r.URL.Query().Get("tenant"))) {
		refuseAnotherRecord(w, slug)
		return
	}
	if r.Method == http.MethodDelete {
		rt.uninstall(w, r.Context(), slug, product, app)
		return
	}
	if product == LegacyProduct && rt.legacyInstalled(w, r.Context(), slug) {
		return
	}
	plan, _, _ := unstructured.NestedString(file.Object, "spec", "planSlug")
	apps := rt.applications(r.Context(), d, file, plan, []string{app})
	switch {
	case len(apps.Committed) == 1:
		writeJSON(w, http.StatusCreated, map[string]any{"status": "committed", "product": product, "application": app})
	case len(apps.Present) == 1:
		writeJSON(w, http.StatusOK, map[string]any{"status": "present", "product": product, "application": app})
	case len(apps.Refused) == 1:
		refuse(w, http.StatusUnprocessableEntity, "application-refused",
			fmt.Sprintf("the Application %s of %s cannot be installed: %s; nothing was committed", app, slug, apps.Refused[0].Reason))
	default:
		reasons := []string{}
		for _, wt := range apps.Waiting {
			reasons = append(reasons, wt.Reason)
		}
		refuse(w, http.StatusServiceUnavailable, "application-waiting",
			fmt.Sprintf("the Application %s of %s is not committed yet: %s", app, slug, strings.Join(reasons, "; ")))
	}
}

// uninstall removes Application app of Organization slug.
func (rt *Route) uninstall(w http.ResponseWriter, ctx context.Context, slug, product, app string) {
	if rt.apps == nil {
		refuse(w, http.StatusServiceUnavailable, "intent-not-ready", "the uninstall of an Application is not configured on this catalyst-api; nothing was committed")
		return
	}
	present, out, err := remove(ctx, rt.apps, slug, app, product == LegacyProduct)
	if errors.Is(err, ErrPlatformOwned) {
		refuse(w, http.StatusConflict, "platform-owned", err.Error()+"; nothing was committed")
		return
	}
	if err != nil {
		refused(w, err)
		return
	}
	if !present {
		writeJSON(w, http.StatusOK, map[string]any{"status": "absent", "product": product, "application": app})
		return
	}
	intent.Answer(w, out, intent.TenantRepo(slug), 0, nil)
}

// productOf reads the catalogue id: the body {"product"} of a POST, the path
// of a DELETE.
func productOf(w http.ResponseWriter, r *http.Request) (string, bool) {
	if r.Method == http.MethodDelete {
		return chi.URLParam(r, "product"), true
	}
	var body struct {
		Product string `json:"product"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err == nil {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		err = dec.Decode(&body)
	}
	if err != nil {
		refuse(w, http.StatusBadRequest, "invalid-body", "the body is not {\"product\": \"<catalogue id>\"}: "+err.Error()+"; nothing was committed")
		return "", false
	}
	return strings.TrimSpace(body.Product), true
}

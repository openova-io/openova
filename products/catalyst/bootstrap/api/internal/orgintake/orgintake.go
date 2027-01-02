// Package orgintake serves POST /api/v1/internal/organizations, the door
// through which the storefront's provisioning service creates the
// Organization of an order (CTL-205). The route writes Git and nothing else:
// the file of the Organization through the commit path of package intent
// (intent.CreateOrganization), and then the files of all its initial
// Applications (InitialApplicationsOf), through the console's create function
// (handler.InstallInitialApplications, which commits with intent.CreateApplications).
// Flux applies both. The provisioning service writes no Git: a day-2 install
// or uninstall of a product is POST or DELETE on
// /api/v1/internal/organizations/{id}/applications (HandleApplications).
//
// Who may call it. Only the provisioning service: its ServiceAccount token as
// `Authorization: Bearer`, judged by a TokenReview of the cluster
// (sacaller.Validate) and an allow-list, as the other internal routes are
// judged (internal/handler/internal_auth.go, authenticateInternalCaller). No
// session cookie is read. The public gateway does not route the path. The two
// member routes (members_route.go) admit the organizations service instead,
// and it alone: neither service may call the other's routes.
//
// An order is accepted once. The file of the Organization carries the order:
// spec.commerce, written as it came in, with its orderID; for a block without
// an orderID, the id of the tenant.created event, eventID, in the label
// openova.io/event-id; for a launch with no block, the label
// openova.io/tenant-id. Git holds that file, so a restart forgets nothing. A
// repeat of the same order commits nothing new and answers "already-accepted"
// with the first answer's result; another order for a taken name is told so
// with 409, and so is the same order sent with another tenant id than the one
// the file's label openova.io/tenant-id holds. A repeat is also a new launch of
// the same Organization, by its openova.io/tenant-id, when one of the two names
// no order. A repeat also commits the initial Applications the first call could
// not commit yet.
//
// One thing of an accepted order may still change here: an owner address the
// identity server refuses. The order's customer corrects it, the same order
// comes again with the corrected address, and the file takes it over
// (correctOwner). An address the identity server takes is never replaced.
package orgintake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sacaller"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// Audience is the audience of the ServiceAccount token the storefront's Organization
// routes take (SEC-639).
const Audience = "catalyst-organizations"

const (
	// ProvisioningServiceAccount is the TokenReview username of the
	// provisioning service: ServiceAccount provisioning in namespace
	// org-services (products/catalyst/chart/templates/org-services/provisioning.yaml).
	ProvisioningServiceAccount = "system:serviceaccount:org-services:provisioning"
	// OrganizationsServiceAccount is the TokenReview username of the service
	// that keeps the console's Team page: ServiceAccount organizations in
	// namespace org-services (templates/org-services/organization.yaml).
	OrganizationsServiceAccount = "system:serviceaccount:org-services:organizations"
	// CallersEnv names more admitted usernames, comma-separated, for every
	// route but the two member routes.
	CallersEnv = "CATALYST_INTERNAL_ORG_CREATE_SA_USERNAMES"
	// MaxBody is the largest request accepted, in bytes.
	MaxBody = 64 << 10
	// MaxCommerce is the largest commerce block accepted, in bytes.
	MaxCommerce = 8 << 10

	tenantIDLabel = intent.TenantIDLabel
	eventIDLabel  = intent.EventIDLabel
	sourceLabel   = "openova.io/source"
	sourceValue   = "tenant-created-event"
)

var (
	slugRE   = regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)
	domainRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	labelRE  = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?$`)
)

// Route is the handler of POST /api/v1/internal/organizations and of the
// day-2 Application route of one Organization (HandleApplications).
type Route struct {
	log     *slog.Logger
	core    func() (kubernetes.Interface, error)
	orgs    func(context.Context) (intent.Deps, error)
	install func(context.Context, store.OrganizationProvisionRecord, func(string) ([]string, error)) (Applications, error)
	getenv  func(string) string
	apps    intent.DepsFunc
}

// New returns the route. core gives the client of the TokenReview; orgs the
// dependencies of the Organization routes; install commits the initial
// Applications the list function picks (handler.InstallInitialApplications);
// apps are the dependencies of the Applications of an Organization, which the
// day-2 uninstall and the earlier pipeline's check use. apps is a parameter,
// not an option, so a caller cannot build the route without it: a route
// without one answers every day-2 uninstall, and an install of LegacyProduct,
// 503 intent-not-ready.
func New(log *slog.Logger, core func() (kubernetes.Interface, error), orgs func(context.Context) (intent.Deps, error),
	install func(context.Context, store.OrganizationProvisionRecord, func(string) ([]string, error)) (Applications, error),
	apps intent.DepsFunc, getenv func(string) string) *Route {
	return &Route{log: log, core: core, orgs: orgs, install: install, apps: apps, getenv: getenv}
}

// request is the body of the route. Commerce is kept as the bytes that came.
type request struct {
	Slug         string          `json:"slug"`
	DisplayName  string          `json:"displayName"`
	OwnerEmail   string          `json:"ownerEmail"`
	ParentDomain string          `json:"parentDomain"`
	PlanSlug     string          `json:"planSlug"`
	Tier         string          `json:"tier"`
	BillingMode  string          `json:"billingMode"`
	TenantID     string          `json:"tenantID"`
	EventID      string          `json:"eventID"`
	Commerce     json.RawMessage `json:"commerce"`
	// InstalledByProvisioning is accepted and ignored (tolerant reader,
	// CTL-207). The provisioning service of every bp-catalyst-platform
	// before the first one that carries CTL-207 (1.4.2690 and earlier when
	// this was written) sends the products it installed itself from the
	// cart; since CTL-207 it installs nothing, so this route commits every
	// initial Application whatever the field says. catalyst-api rolls
	// first, so for one roll an old provisioning service still calls it.
	// Remove the field in the release after the first one that carries
	// CTL-207, once that release runs on every Sovereign; an unknown field
	// is refused again.
	InstalledByProvisioning json.RawMessage `json:"installedByProvisioning,omitempty"`
}

// Answer is the body of a 200, 201 or 202.
type Answer struct {
	// Status is "accepted" when this call committed the Organization's file,
	// "already-accepted" when the file of the same order was there.
	Status       string       `json:"status"`
	Organization string       `json:"organization"`
	Order        string       `json:"order"`
	PlanSlug     string       `json:"planSlug"`
	Path         string       `json:"path"`
	ChangeID     string       `json:"changeId"`
	Applications Applications `json:"applications"`
	Complete     bool         `json:"complete"`
	Detail       string       `json:"detail"`
}

// HandleCreate serves POST /api/v1/internal/organizations.
func (rt *Route) HandleCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		refuse(w, http.StatusMethodNotAllowed, "method-not-allowed", "this route accepts POST only")
		return
	}
	if !rt.authenticate(w, r) {
		return
	}
	req, obj, names, ok := rt.parse(w, r)
	if !ok {
		return
	}
	d, err := intent.OrganizationsReady(r.Context(), rt.orgs)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	file, ans, ok := rt.accept(w, r.Context(), d, obj)
	if !ok {
		return
	}
	ans.PlanSlug = req.PlanSlug
	ans.Applications = rt.applications(r.Context(), d, file, req.PlanSlug, names)
	ans.Complete = ans.Applications.Complete()
	status := http.StatusCreated
	switch {
	case !ans.Complete:
		status = http.StatusAccepted
		ans.Detail = fmt.Sprintf("the file of Organization %s is committed; %d of its initial Applications are not committed yet: call again with the same order", req.Slug, len(ans.Applications.Waiting))
	case ans.Status == "already-accepted":
		status = http.StatusOK
		ans.Detail = fmt.Sprintf("%s was already accepted for Organization %s; nothing more to commit", ans.Order, req.Slug)
		if n := len(ans.Applications.Committed); n > 0 {
			ans.Detail = fmt.Sprintf("%s was already accepted for Organization %s; %d of its initial Applications that were waiting are committed now", ans.Order, req.Slug, n)
		}
	default:
		ans.Detail = fmt.Sprintf("Organization %s and its initial Applications are committed for %s", req.Slug, ans.Order)
	}
	if ans.Complete {
		for _, a := range ans.Applications.Refused {
			ans.Detail += fmt.Sprintf("; %s is refused for good: %s", a.Name, a.Reason)
		}
	}
	rt.log.Info("internal organization create", "organization", req.Slug, "order", ans.Order, "status", ans.Status,
		"complete", ans.Complete, "committed", ans.Applications.Committed, "waiting", len(ans.Applications.Waiting), "refused", ans.Applications.Refused)
	writeJSON(w, status, ans)
}

// authenticate admits the provisioning service only.
func (rt *Route) authenticate(w http.ResponseWriter, r *http.Request) bool {
	return rt.admit(w, r, "the provisioning service", "create an Organization", rt.callers())
}

// admit admits the TokenReview usernames callers. 401 without a bearer (a
// session cookie is not read), 502 when the TokenReview fails or rejects the
// token, 403 for any other identity; the answers of
// internal/handler/internal_auth.go. service and act name the wanted caller
// and what the route does, for the refusal.
func (rt *Route) admit(w http.ResponseWriter, r *http.Request, service, act string, callers []string) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	bearer := ""
	if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		bearer = strings.TrimSpace(auth[7:])
	}
	if bearer == "" {
		refuse(w, http.StatusUnauthorized, "missing-bearer", "Authorization: Bearer <serviceaccount-token> is required; this route is for "+service+", not for a browser")
		return false
	}
	core, err := rt.core()
	if err != nil || core == nil {
		refuse(w, http.StatusServiceUnavailable, "no-cluster-client", "the caller's token cannot be reviewed: catalyst-api has no client of its cluster")
		return false
	}
	user, err := sacaller.Validate(r.Context(), core, Audience, bearer)
	if err != nil {
		refuse(w, http.StatusBadGateway, "token-review-failed", err.Error())
		return false
	}
	for _, u := range callers {
		if u == user {
			return true
		}
	}
	rt.log.Warn("internal organization route: unauthorized ServiceAccount", "user", user, "act", act)
	refuse(w, http.StatusForbidden, "unauthorized-sa", fmt.Sprintf("token resolved to %q, which may not %s", user, act))
	return false
}

// callers are the admitted TokenReview usernames: the provisioning service
// and those CallersEnv names.
func (rt *Route) callers() []string {
	out := []string{ProvisioningServiceAccount}
	if rt.getenv == nil {
		return out
	}
	for _, p := range strings.Split(rt.getenv(CallersEnv), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parse reads and checks the body and builds the Organization. A refusal is
// written here; nothing is committed.
func (rt *Route) parse(w http.ResponseWriter, r *http.Request) (request, *unstructured.Unstructured, []string, bool) {
	var req request
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		refuse(w, http.StatusRequestEntityTooLarge, "body-too-large", fmt.Sprintf("the request is larger than %d bytes; nothing was committed", MaxBody))
		return req, nil, nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err == nil {
		err = dec.Decode(&req)
	}
	if err == nil && dec.More() {
		err = errors.New("more than one JSON value")
	}
	if err != nil {
		refuse(w, http.StatusBadRequest, "invalid-body", fmt.Sprintf("the body is not one JSON object of this route: %v; nothing was committed", err))
		return req, nil, nil, false
	}
	commerce, status, code, msg := commerceOf(req.Commerce, req.EventID)
	if code == "" {
		code, msg = checkFields(&req)
		status = http.StatusUnprocessableEntity
	}
	if code != "" {
		refuse(w, status, code, msg+"; nothing was committed")
		return req, nil, nil, false
	}
	names, err := InitialApplicationsOf(req.PlanSlug)
	if err != nil {
		refuse(w, http.StatusUnprocessableEntity, "unknown-plan", err.Error()+": an Organization is not created without its initial Applications; nothing was committed")
		return req, nil, nil, false
	}
	return req, organization(req, commerce), names, true
}

// commerceOf checks the commerce block and returns it decoded, unchanged: no
// key is added, dropped or interpreted but orderID, which must be a string
// that is not empty, or absent when the request names its event (eventID), as
// a block without an order was accepted before CTL-205. Absent or null is no
// block. A refusal is a status, a code and a sentence.
func commerceOf(raw json.RawMessage, eventID string) (map[string]any, int, string, string) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, 0, "", ""
	}
	if len(raw) > MaxCommerce {
		return nil, http.StatusRequestEntityTooLarge, "commerce-too-large",
			fmt.Sprintf("the commerce block is %d bytes, more than %d; it is never cut", len(raw), MaxCommerce)
	}
	var block map[string]any
	if err := json.Unmarshal(raw, &block); err != nil || block == nil {
		return nil, http.StatusBadRequest, "invalid-commerce", "the commerce block is not a JSON object"
	}
	_, present := block["orderID"]
	id, isString := block["orderID"].(string)
	if present && (!isString || strings.TrimSpace(id) == "") || !present && eventID == "" {
		return nil, http.StatusUnprocessableEntity, "commerce-without-order", "the commerce block has no orderID string, and a block without one needs the eventID of the request"
	}
	return block, 0, "", ""
}

// checkFields checks the fields of req, after the defaults of the provisioning
// service's door (tier org, billingMode real, displayName the slug).
func checkFields(req *request) (string, string) {
	if req.Tier == "" {
		req.Tier = "org"
	}
	if req.BillingMode == "" {
		req.BillingMode = "real"
	}
	if strings.TrimSpace(req.DisplayName) == "" {
		req.DisplayName = req.Slug
	}
	switch {
	case !slugRE.MatchString(req.Slug):
		return "invalid-slug", fmt.Sprintf("slug %q must match %s", req.Slug, slugRE)
	case intent.ReservedOrganizationSlug(req.Slug):
		return "slug-taken", intent.OrganizationNameTaken
	case strings.TrimSpace(req.OwnerEmail) != req.OwnerEmail:
		return "invalid-owner-email", fmt.Sprintf("ownerEmail %q is not an address", req.OwnerEmail)
	case orgname.CheckAddress(req.OwnerEmail) != "":
		return "invalid-owner-email", fmt.Sprintf("ownerEmail %q: %s", req.OwnerEmail, orgname.CheckAddress(req.OwnerEmail))
	case !labelRE.MatchString(req.TenantID):
		return "invalid-tenant-id", fmt.Sprintf("tenantID %q must be a label value of 1 to 63 characters", req.TenantID)
	case req.EventID != "" && !labelRE.MatchString(req.EventID):
		return "invalid-event-id", fmt.Sprintf("eventID %q must be a label value of 1 to 63 characters", req.EventID)
	case req.ParentDomain != "" && !domainRE.MatchString(req.ParentDomain):
		return "invalid-parent-domain", fmt.Sprintf("parentDomain %q is not a lower-case domain name", req.ParentDomain)
	case req.Tier != "org" && req.Tier != "corporate":
		return "invalid-tier", fmt.Sprintf("tier %q is not org or corporate", req.Tier)
	case req.BillingMode != "real" && req.BillingMode != "chargeback" && req.BillingMode != "showback":
		return "invalid-billing-mode", fmt.Sprintf("billingMode %q is not real, chargeback or showback", req.BillingMode)
	}
	return "", ""
}

// organization is the Organization of req: the shape the provisioning
// service's door minted, with spec.commerce as it came in.
func organization(req request, commerce map[string]any) *unstructured.Unstructured {
	spec := map[string]any{
		"slug":        req.Slug,
		"displayName": strings.TrimSpace(req.DisplayName),
		"kind":        "customer",
		"tier":        req.Tier,
		"planSlug":    req.PlanSlug,
		"billingMode": req.BillingMode,
		"owners":      []any{map[string]any{"email": req.OwnerEmail, "role": "owner"}},
	}
	if req.ParentDomain != "" {
		spec["tenantPublic"] = map[string]any{"parentDomain": req.ParentDomain, "subdomain": req.Slug}
	}
	if commerce != nil {
		spec["commerce"] = commerce
	}
	labels := map[string]any{tenantIDLabel: req.TenantID, sourceLabel: sourceValue}
	if req.EventID != "" {
		labels[eventIDLabel] = req.EventID
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "orgs.openova.io/v1",
		"kind":       "Organization",
		"metadata":   map[string]any{"name": req.Slug, "labels": labels},
		"spec":       spec,
	}}
}

// sameOrder: obj asks for the Organization that file holds. Every launch of an
// Organization is an event of its own, so of two launches of one Organization
// the event ids differ and say nothing; two different orders do. The order that
// made the Organization counts, also after a later order changed its purchase
// (holdsOrder).
func sameOrder(file, obj *unstructured.Unstructured) bool {
	if holdsOrder(file, obj) {
		return true
	}
	held, asked := intent.AcceptedOrder(file), intent.AcceptedOrder(obj)
	tenant := obj.GetLabels()[tenantIDLabel]
	return (!strings.HasPrefix(held, "order ") || !strings.HasPrefix(asked, "order ")) &&
		tenant != "" && file.GetLabels()[tenantIDLabel] == tenant
}

// holdsOrder: file was accepted for the order of obj, or that order changed its
// purchase since (intent.ApplyOrder): an Organization that is launched again
// after a change asks with the order of the change.
func holdsOrder(file, obj *unstructured.Unstructured) bool {
	asked := intent.AcceptedOrder(obj)
	if intent.AcceptedOrder(file) == asked {
		return true
	}
	now, _, _ := unstructured.NestedString(file.Object, "spec", "commerce", "orderID")
	return now != "" && asked == "order "+now
}

// accept commits the file of obj once per order. It returns the file as Git
// holds it and the answer's Organization part; a refusal is written here.
func (rt *Route) accept(w http.ResponseWriter, ctx context.Context, d intent.Deps, obj *unstructured.Unstructured) (*unstructured.Unstructured, Answer, bool) {
	d.FQDN = strings.TrimSpace(d.FQDN)
	_ = unstructured.SetNestedField(obj.Object, d.FQDN, "spec", "sovereignRef")
	slug, order := obj.GetName(), intent.AcceptedOrder(obj)
	ans := Answer{Organization: slug, Order: order, Path: intent.OrganizationPath(d.FQDN, slug)}
	for try := 0; try < 2; try++ {
		file, _, err := intent.ReadOrganization(ctx, d, slug)
		if err == nil && correctsOrder(file, obj) && orgname.CheckAddress(ownerEmail(file)) != "" {
			corrected, changeID, err := correctOwner(ctx, d, obj)
			if err != nil {
				intent.WriteRefusal(w, err)
				return nil, ans, false
			}
			ans.Status, ans.ChangeID = "accepted", changeID
			return corrected, ans, true
		}
		switch {
		case err == nil && !sameOrder(file, obj):
			refuse(w, http.StatusConflict, "organization-taken", fmt.Sprintf("Organization %s exists, accepted for %s; %s is not accepted and nothing was committed", slug, intent.AcceptedOrder(file), order))
			return nil, ans, false
		case err == nil && file.GetLabels()[tenantIDLabel] != obj.GetLabels()[tenantIDLabel]:
			refuse(w, http.StatusConflict, "not-the-organization", fmt.Sprintf("Organization %s belongs to another id than the one this call names; %s is not accepted and nothing was committed", slug, order))
			return nil, ans, false
		case err == nil:
			ans.Order = intent.AcceptedOrder(file)
			ans.Status, ans.ChangeID = "already-accepted", file.GetAnnotations()[intent.ChangeIDAnnotation]
			return file, ans, true
		case !errors.Is(err, gitwrite.ErrNotFound):
			intent.WriteRefusal(w, err)
			return nil, ans, false
		}
		// A name is not given again while anything of its former Organization stands.
		if ref := binding.NameFree(ctx, d, nil, slug); ref != nil {
			refused(w, ref)
			return nil, ans, false
		}
		out, err := intent.CreateOrganization(ctx, d, obj, gitwrite.Identity{}, gitwrite.ViaEvent)
		var conflict *gitwrite.ConflictError
		switch {
		case errors.As(err, &conflict):
			continue // another call created the file first: judge its order
		case errors.Is(err, intent.ErrOrganizationExists):
			refuse(w, http.StatusConflict, "organization-exists", fmt.Sprintf("an Organization named %s runs and has no file; %s is not accepted and nothing was committed", slug, order))
			return nil, ans, false
		case err != nil:
			intent.WriteRefusal(w, err)
			return nil, ans, false
		}
		ans.Status, ans.ChangeID = "accepted", out.ChangeID
		return obj, ans, true
	}
	refuse(w, http.StatusConflict, "organization-race", fmt.Sprintf("the file of Organization %s moved twice during this call; call again with the same order", slug))
	return nil, ans, false
}

// correctsOrder tells whether obj may correct the owner's address in file: both
// carry the same tenant, and the same order. A corrected order comes in a new
// tenant.created event, so for an order known by its event the tenant is enough.
func correctsOrder(file, obj *unstructured.Unstructured) bool {
	tenant := obj.GetLabels()[tenantIDLabel]
	return tenant != "" && file.GetLabels()[tenantIDLabel] == tenant &&
		(holdsOrder(file, obj) || strings.HasPrefix(intent.AcceptedOrder(file), "event "))
}

// ownerEmail is the address of the first owner of an Organization.
func ownerEmail(org *unstructured.Unstructured) string {
	owners, _, _ := unstructured.NestedSlice(org.Object, "spec", "owners")
	if len(owners) == 0 {
		return ""
	}
	owner, _ := owners[0].(map[string]any)
	email, _ := owner["email"].(string)
	return email
}

// correctOwner writes the owner address of obj into the file of its
// Organization in place of the one the identity server refuses. The file is
// judged again inside the commit: an address that was corrected meanwhile
// stays. An order known by its event is known by the new one from here on, so a
// repeat of that event is the same order. It returns the file as committed.
func correctOwner(ctx context.Context, d intent.Deps, obj *unstructured.Unstructured) (*unstructured.Unstructured, string, error) {
	var file *unstructured.Unstructured
	out, err := intent.UpdateOrganization(ctx, d, obj.GetName(), "", func(org *unstructured.Unstructured) error {
		file = org
		owners, _, err := unstructured.NestedSlice(org.Object, "spec", "owners")
		if err != nil || len(owners) == 0 || orgname.CheckAddress(ownerEmail(org)) == "" {
			return err
		}
		owner, ok := owners[0].(map[string]any)
		if !ok {
			return nil
		}
		owner["email"] = ownerEmail(obj)
		if id := obj.GetLabels()[eventIDLabel]; id != "" {
			labels := org.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			labels[eventIDLabel] = id
			org.SetLabels(labels)
		}
		return unstructured.SetNestedSlice(org.Object, owners, "spec", "owners")
	}, gitwrite.Identity{}, gitwrite.ViaEvent)
	return file, out.ChangeID, err
}

// applications commits names (the initial Applications of plan, or the one
// Application of a day-2 install) for the Organization of file once its
// namespace is in the informer cache.
func (rt *Route) applications(ctx context.Context, d intent.Deps, file *unstructured.Unstructured, plan string, names []string) Applications {
	waitAll := func(reason string) Applications {
		out := Applications{}
		for _, n := range names {
			out.Waiting = append(out.Waiting, Waiting{Name: n, Reason: reason})
		}
		return out
	}
	if !waitNamespace(ctx, d, file.GetName()) {
		return waitAll(fmt.Sprintf("the namespace %s of the Organization does not exist yet", file.GetName()))
	}
	parent, _, _ := unstructured.NestedString(file.Object, "spec", "tenantPublic", "parentDomain")
	display, _, _ := unstructured.NestedString(file.Object, "spec", "displayName")
	owners, _, _ := unstructured.NestedSlice(file.Object, "spec", "owners")
	owner := ""
	if len(owners) > 0 {
		if m, ok := owners[0].(map[string]any); ok {
			owner, _ = m["email"].(string)
		}
	}
	tenant := file.GetLabels()[tenantIDLabel]
	if tenant == "" {
		tenant = file.GetName()
	}
	apps, err := rt.install(ctx, store.OrganizationProvisionRecord{
		OrganizationID: tenant, Subdomain: file.GetName(), ParentDomain: parent, DomainMode: store.OrganizationDomainFreeSubdomain,
		AdminEmail: owner, CompanyName: display, OTECHFQDN: d.FQDN, TenantNamespace: file.GetName(), PlanSlug: plan,
	}, func(string) ([]string, error) { return names, nil })
	if err != nil {
		return waitAll(err.Error())
	}
	return apps
}

// waitNamespace waits until the informer cache holds namespace name, up to the
// sync wait or the end of ctx, on the cache's events and never on a timer
// that polls.
func waitNamespace(ctx context.Context, d intent.Deps, name string) bool {
	if d.Cache.Get(d.ClusterID, "namespace", "", name) != nil {
		return true
	}
	events, cancel := d.Cache.Watch(d.ClusterID, "namespace")
	defer cancel()
	wait := d.SyncWait
	if wait <= 0 {
		wait = intent.DefaultSyncWait
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		if d.Cache.Get(d.ClusterID, "namespace", "", name) != nil {
			return true
		}
		select {
		case _, open := <-events:
			if !open {
				events = nil
			}
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// refuse writes a refusal: a code and a sentence.
func refuse(w http.ResponseWriter, status int, code, detail string) {
	writeJSON(w, status, map[string]string{"error": code, "detail": detail})
}

// refused answers the failure of a removal or of the check of a name: a *binding.Refusal in this route's own body,
// any other as intent.WriteRefusal.
func refused(w http.ResponseWriter, err error) {
	var ref *binding.Refusal
	if errors.As(err, &ref) {
		refuse(w, ref.Status, ref.Code, ref.Message)
		return
	}
	intent.WriteRefusal(w, err)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

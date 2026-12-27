// Package orgsettings serves the settings of one Organization, read and changed
// by its own people (ACC-623).
//
//	GET /api/v1/org/settings  — every person of the Organization
//	PUT /api/v1/org/settings  — the persons its spec.owners lists as owner
//
// The Organization is the one the session is confined to; no body or path names
// it. A change is desired state: it is committed to the Organization's file in
// Git and Flux applies it. The role is read from the same object the change is
// written to, inside the change itself, so a right in one Organization never
// carries over to another and a role withdrawn a moment ago is already withdrawn
// here. An Organization without a file, as while it is set up or removed, is
// read and not changed: this route never writes the file anew.
package orgsettings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/launchapp"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// DisplayNameMax and environmentTypes are the limits the Organization CRD sets
// for spec.displayName and spec.defaultEnvironmentType.
const DisplayNameMax = 128

var environmentTypes = []string{"prod", "stg", "uat", "dev", "poc"}

var (
	// errNotOwner: the person is not an owner of the Organization being changed.
	errNotOwner = errors.New("not an owner of this Organization")
	// errNoFile: the Organization runs and has no file in Git.
	errNoFile = errors.New("this Organization has no file in Git")
)

// Route serves both routes.
type Route struct {
	Log *slog.Logger
	// Organization confines the request to the session's own Organization; on
	// false it has written the refusal.
	Organization func(http.ResponseWriter, *http.Request) (store.TenantRegistration, bool)
	// Records name the object of a registered Organization.
	Records func() orgaccess.Records
	// Intent gives the dependencies of a change to an Organization.
	Intent func(context.Context) (intent.Deps, error)
}

// Settings is the answer of both routes. canEdit says whether this person
// may change the two editable fields, displayName and defaultEnvironmentType.
type Settings struct {
	Slug                   string `json:"slug"`
	DisplayName            string `json:"displayName"`
	DefaultEnvironmentType string `json:"defaultEnvironmentType"`
	Address                string `json:"address,omitempty"`
	Kind                   string `json:"kind,omitempty"`
	Tier                   string `json:"tier,omitempty"`
	Role                   string `json:"role"`
	CanEdit                bool   `json:"canEdit"`
}

// change is the body of the PUT; a field left out stays as it is.
type change struct {
	DisplayName            *string `json:"displayName"`
	DefaultEnvironmentType *string `json:"defaultEnvironmentType"`
}

// check trims the change and names what is wrong with it; "" is a good change.
func (c *change) check() (code, detail string) {
	if c.DisplayName == nil && c.DefaultEnvironmentType == nil {
		return "nothing-to-change", "name displayName or defaultEnvironmentType"
	}
	if c.DisplayName != nil {
		name := strings.TrimSpace(*c.DisplayName)
		if name == "" || utf8.RuneCountInString(name) > DisplayNameMax || strings.ContainsFunc(name, unicode.IsControl) {
			return "invalid-display-name", fmt.Sprintf("the name has 1 to %d characters on one line", DisplayNameMax)
		}
		if strings.Contains(name, "$(") || strings.Contains(name, "${") {
			return "invalid-display-name", "the name does not contain $( or ${"
		}
		c.DisplayName = &name
	}
	if c.DefaultEnvironmentType != nil && !slices.Contains(environmentTypes, *c.DefaultEnvironmentType) {
		return "invalid-environment-type", "the type is one of " + strings.Join(environmentTypes, ", ")
	}
	return "", ""
}

func settingsOf(obj *unstructured.Unstructured, claims *auth.Claims) Settings {
	s := Settings{
		Slug:                   text(obj, "spec", "slug"),
		DisplayName:            text(obj, "spec", "displayName"),
		DefaultEnvironmentType: text(obj, "spec", "defaultEnvironmentType"),
		Address:                launchapp.OrgDomain(obj),
		Kind:                   text(obj, "spec", "kind"),
		Tier:                   text(obj, "spec", "tier"),
		Role:                   roleIn(obj, claims),
		CanEdit:                MayChange(obj, claims),
	}
	if s.Slug == "" {
		s.Slug = obj.GetName()
	}
	if s.DefaultEnvironmentType == "" {
		s.DefaultEnvironmentType = "prod"
	}
	return s
}

// roleIn is the role spec.owners of obj gives the person. Whoever it does
// not list was admitted as one of the Organization's users: a member.
func roleIn(obj *unstructured.Unstructured, claims *auth.Claims) string {
	email := ""
	if claims != nil {
		email = strings.TrimSpace(claims.Email)
	}
	owners, _, _ := unstructured.NestedSlice(obj.Object, "spec", "owners")
	for _, o := range owners {
		entry, _ := o.(map[string]any)
		listed, _ := entry["email"].(string)
		role, _ := entry["role"].(string)
		if email != "" && role != "" && strings.EqualFold(strings.TrimSpace(listed), email) {
			return strings.ToLower(role)
		}
	}
	return "member"
}

// MayChange says whether the person may change the Organization obj describes.
func MayChange(obj *unstructured.Unstructured, claims *auth.Claims) bool {
	return claims != nil && (roleIn(obj, claims) == "owner" || orgaccess.IsSovereignAdmin(claims))
}

// read is the Organization as its file in Git holds it, so a person
// sees a change at once, or as it runs, with recorded false, when it has none.
func (rt *Route) read(ctx context.Context, d intent.Deps, tenant store.TenantRegistration) (obj *unstructured.Unstructured, recorded bool, err error) {
	for _, name := range rt.Records().ObjectNames(tenant) {
		obj, _, err := intent.ReadOrganization(ctx, d, name)
		if err == nil {
			return obj, true, nil
		}
		if !errors.Is(err, gitwrite.ErrNotFound) {
			return nil, false, err
		}
		if live := liveOrg(d, name); live != nil {
			return live, false, nil
		}
	}
	return nil, false, gitwrite.ErrNotFound
}

func liveOrg(d intent.Deps, name string) *unstructured.Unstructured {
	live := d.Cache.Get(d.ClusterID, "organization", "", name)
	if live == nil || live.GetDeletionTimestamp() != nil {
		return nil
	}
	return live
}

// Get — GET /api/v1/org/settings
func (rt *Route) Get(w http.ResponseWriter, r *http.Request) {
	tenant, ok := rt.Organization(w, r)
	if !ok {
		return
	}
	d, err := intent.OrganizationsReady(r.Context(), rt.Intent)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	obj, recorded, err := rt.read(r.Context(), d, tenant)
	if err != nil {
		rt.refuse(w, tenant, err)
		return
	}
	s := settingsOf(obj, auth.ClaimsFromContext(r.Context()))
	s.CanEdit = s.CanEdit && recorded
	writeJSON(w, http.StatusOK, s)
}

// Put — PUT /api/v1/org/settings
func (rt *Route) Put(w http.ResponseWriter, r *http.Request) {
	tenant, ok := rt.Organization(w, r)
	if !ok {
		return
	}
	var wanted change
	if !decode(w, r, &wanted) {
		return
	}
	if code, detail := wanted.check(); code != "" {
		writeBadRequest(w, code, detail)
		return
	}
	ctx, claims := r.Context(), auth.ClaimsFromContext(r.Context())
	d, err := intent.OrganizationsReady(ctx, rt.Intent)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	current, recorded, err := rt.read(ctx, d, tenant)
	switch {
	case err != nil:
	case !MayChange(current, claims):
		err = errNotOwner
	case !recorded:
		err = errNoFile
	}
	if err != nil {
		rt.refuse(w, tenant, err)
		return
	}
	out, err := intent.UpdateOrganization(ctx, d, current.GetName(), "", func(obj *unstructured.Unstructured) error {
		if !MayChange(obj, claims) {
			return errNotOwner
		}
		return wanted.applyTo(obj)
	}, author(claims), gitwrite.ViaAPI)
	if errors.Is(err, gitwrite.ErrNotFound) {
		err = errNoFile // removed since it was read
	}
	if err != nil {
		rt.refuse(w, tenant, err)
		return
	}
	rt.Log.Info("org-settings: committed", "org", current.GetName(), "change_id", out.ChangeID, "noop", out.Noop, "actor", actor(claims))
	var applied any
	if obj := intent.Object(d, out); obj != nil {
		applied = settingsOf(obj, claims)
	}
	intent.Answer(w, out, intent.OfferRepo, out.Status(http.StatusOK), applied)
}

func (c *change) applyTo(obj *unstructured.Unstructured) error {
	for field, value := range map[string]*string{"displayName": c.DisplayName, "defaultEnvironmentType": c.DefaultEnvironmentType} {
		if value == nil {
			continue
		}
		if err := unstructured.SetNestedField(obj.Object, *value, "spec", field); err != nil {
			return err
		}
	}
	return nil
}

func (rt *Route) refuse(w http.ResponseWriter, tenant store.TenantRegistration, err error) {
	switch {
	case errors.Is(err, errNotOwner):
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error":  "org-owner-required",
			"detail": "only an owner of this Organization changes its settings",
		})
	case errors.Is(err, errNoFile):
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":  "org-settings-not-editable",
			"detail": "this Organization is being set up or removed; its settings cannot be changed now",
		})
	case errors.Is(err, gitwrite.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error":  "org-not-found",
			"detail": "this Organization has no record on this installation",
		})
	default:
		rt.Log.Error("org-settings: refused", "tenant", tenant.TenantID, "err", err)
		intent.WriteRefusal(w, err)
	}
}

// text reads a string field of obj; absent or not a string reads "".
func text(obj *unstructured.Unstructured, fields ...string) string {
	s, _, _ := unstructured.NestedString(obj.Object, fields...)
	return s
}

func author(claims *auth.Claims) gitwrite.Identity {
	if claims == nil {
		return gitwrite.Identity{}
	}
	return intent.Author(claims.Email)
}

func actor(claims *auth.Claims) string {
	switch {
	case claims != nil && claims.Email != "":
		return claims.Email
	case claims != nil && claims.Sub != "":
		return claims.Sub
	}
	return "operator-session"
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeBadRequest(w http.ResponseWriter, code, detail string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": code, "detail": detail})
}

// decode reads the body into dst and refuses a field it does not know.
func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		writeBadRequest(w, "empty-body", "request body is required")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeBadRequest(w, "invalid-body", err.Error())
		return false
	}
	return true
}

// Package orgdelete answers DELETE /api/v1/organizations/{id} for an id of
// which the console's provisioning store holds no record: an Organization the
// storefront created.
//
// The storefront's Organizations are created by the provisioning service
// (core/services/provisioning, createOrganizationCR). It writes only the
// Organization CR, named after the slug and labelled openova.io/tenant-id
// with the storefront's tenant id, and the console lists the Organization
// under that id (handler.orgCRToResponse). The route looked the id up in the
// store only, so it answered 404 for every one of them and never deleted the
// CR. Nothing else deletes it: the storefront's own delete ends at the
// provisioning service, which removes the applications and leaves the CR to
// the organization-controller (#4290). The CR's finalizers are what remove
// the Organization's Flux objects in every region and, through them, its
// namespace in every region; so every Organization the storefront created
// stayed, with its namespaces, in both regions (gate check BSS-G01 on hw307,
// 26 and 27 November 2026: "DELETE /api/v1/organizations/<id> answered 404").
//
// Unrecorded finds the CRs that the id names and removes each Organization
// through the removal of the recorded path (binding.RemoveOrganization), so
// this package makes no cluster write of its own.
package orgdelete

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// TenantIDLabel carries the tenant id on an Organization CR; both creators of
// the CR set it (the provisioning service and handler.ensureOrganizationCR).
const TenantIDLabel = "openova.io/tenant-id"

// scopeLabel is "platform" on the Sovereign's own Organization
// (handler.ControlPlaneIntent), which has no tenant id.
const scopeLabel = "openova.io/scope"

// organizations is the resource of the Organization CR.
var organizations = schema.GroupVersionResource{Group: "orgs.openova.io", Version: "v1", Resource: "organizations"}

// Names returns, sorted, the names of the Organization CRs in list that id
// names: each CR whose TenantIDLabel equals id, and the CR whose name equals
// id in lower case (a caller that addresses the Organization by its slug, as
// the GET of the same path accepts). Only a CR that a tenant door created is
// ever named: one without a tenant id, or labelled openova.io/scope: platform
// (the Sovereign's own Organization, whose name passes the slug check), is
// never named, by label or by name.
func Names(list []unstructured.Unstructured, id string) []string {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}
	var names []string
	for i := range list {
		name, labels := list[i].GetName(), list[i].GetLabels()
		tenantID := strings.TrimSpace(labels[TenantIDLabel])
		if tenantID == "" || labels[scopeLabel] == "platform" {
			continue
		}
		if tenantID == id || name == strings.ToLower(id) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// Refused is the body of the 502 that the route answers when the apiserver
// refuses the delete of an Organization CR.
func Refused(err error) map[string]string {
	return map[string]string{
		"error": "organization-cr-delete-failed",
		// Verbatim apiserver text: on an RBAC denial it names the
		// ServiceAccount, the verb and the resource, which is the diagnosis.
		"detail": detail(err),
		"hint": "the Organization CR survives, so the org-controller finalizer cascade never ran " +
			"and the namespace / vCluster / Keycloak realm / per-Org Flux sources are still live; " +
			"this DELETE is idempotent — re-issue it once the apiserver permits the call",
	}
}

// detail is the apiserver's text of err, cut at 512 bytes.
func detail(err error) string {
	s := err.Error()
	if len(s) > 512 {
		s = s[:512]
	}
	return s
}

// Unrecorded answers the route for an id the store has no record of.
//
//   - client gives no in-cluster dynamic client (CI, out of cluster): 404
//     org-tenant-not-found, as the GET of the same path answers; there is no
//     apiserver that could hold a CR.
//   - the apiserver refuses the list of Organization CRs: 502
//     organization-cr-read-failed; a list that could not be read is never
//     answered as an Organization that does not exist.
//   - no CR is named by id: 404 org-tenant-not-found, but for the slug of an
//     Organization whose removal is not finished (records, Unfinished): del
//     goes on with it.
//   - del refuses: its *binding.Refusal, or 502 with the body of Refused.
//   - del ran for every named CR: Answer.
//
// del is the removal of the recorded path; it is given a record that carries
// the CR's tenant id and its name as subdomain. write writes a JSON body.
func Unrecorded(ctx context.Context, w http.ResponseWriter, id string,
	client func() (dynamic.Interface, error),
	records []store.OrganizationProvisionRecord,
	del func(context.Context, store.OrganizationProvisionRecord) (binding.Removed, error),
	write func(http.ResponseWriter, int, any)) {
	notFound := map[string]string{"error": "org-tenant-not-found"}
	dyn, err := client()
	if err != nil || dyn == nil {
		write(w, http.StatusNotFound, notFound)
		return
	}
	list, err := dyn.Resource(organizations).List(ctx, metav1.ListOptions{})
	if err != nil {
		write(w, http.StatusBadGateway, map[string]string{
			"error":  "organization-cr-read-failed",
			"detail": detail(err),
		})
		return
	}
	var named []store.OrganizationProvisionRecord
	for _, name := range Names(list.Items, id) {
		for i := range list.Items {
			if list.Items[i].GetName() == name {
				named = append(named, store.OrganizationProvisionRecord{OrganizationID: strings.TrimSpace(list.Items[i].GetLabels()[TenantIDLabel]), Subdomain: name})
			}
		}
	}
	for _, rec := range records {
		if len(named) == 0 && Unfinished(rec) && rec.Subdomain == strings.ToLower(strings.TrimSpace(id)) {
			named = append(named, rec)
		}
	}
	if len(named) == 0 {
		write(w, http.StatusNotFound, notFound)
		return
	}
	var all binding.Removed
	for _, rec := range named {
		out, err := del(ctx, rec)
		var ref *binding.Refusal
		if errors.As(err, &ref) {
			ref.Write(w)
			return
		}
		if err != nil {
			write(w, http.StatusBadGateway, Refused(err))
			return
		}
		all.Outcome, all.Standing = out.Outcome, append(all.Standing, out.Standing...)
	}
	Answer(w, named[0].Subdomain, all)
}

// Answer writes the answer of the removal of Organization slug: 204 once nothing of it stands any more; before, 202
// with status "removing" and, under "standing", what still stands. Both name the change in Catalyst-Change-Id. The
// same delete sent again goes on and answers the state it finds.
func Answer(w http.ResponseWriter, slug string, out binding.Removed) {
	if len(out.Standing) > 0 {
		intent.AnswerCommitted(w, out.Outcome, intent.OfferRepo, map[string]any{"status": "removing", "organization": slug, "standing": out.Standing})
		return
	}
	if out.Outcome.ChangeID != "" {
		w.Header().Set("Catalyst-Change-Id", out.Outcome.ChangeID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// Unfinished is whether rec is the record Keep holds for an Organization the store had none of: deleted, and without
// the address every record of the console's own door carries.
func Unfinished(rec store.OrganizationProvisionRecord) bool {
	return rec.State == store.STSDeleted && rec.AdminEmail == ""
}

// Keep holds rec in st while the removal of an Organization the store had no record of is not finished, so the same
// delete finds it although its CR is gone, and drops it once nothing stands: an Organization of the name that is
// ordered later has no trace of it in the directory.
func Keep(st *store.OrganizationProvisionStore, rec store.OrganizationProvisionRecord, out binding.Removed, err error) error {
	switch {
	case !out.RecordGone:
		return nil
	case err != nil || len(out.Standing) > 0:
		rec.State = store.STSDeleted
		return st.Put(rec)
	case Unfinished(rec):
		return st.Delete(rec.OrganizationID)
	}
	return nil
}

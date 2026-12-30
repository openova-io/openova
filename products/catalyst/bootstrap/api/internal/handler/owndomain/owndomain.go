// Package owndomain adds the own domain to the file of an Organization whose
// file was committed before CTL-208 (CTL-208).
//
// Until CTL-208 the org-tenants overlay carried the own-domain Certificate of
// an Organization ordered with its own domain, and the Organization's file did
// not name the domain. The org-controller now renders that Certificate and the
// OwnDomainValidated condition from spec.tenantPublic.ownDomain and
// ownDomainTargets, which only files written since CTL-208 carry. This pass
// adds the two fields to the older files, so such an Organization gets its
// condition and its Certificate without being ordered again. The Certificate
// keeps the name, secret, issuer and host names the overlay gave it, so
// cert-manager issues nothing new.
package owndomain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// errNothingToAdd ends an update that has nothing to add: the file already
// names the own domain.
var errNothingToAdd = errors.New("the file of the Organization names its own domain")

// Pass is one run of the backfill over the provisioning records.
type Pass struct {
	// Records are the provisioning records of the Sovereign.
	Records []store.OrganizationProvisionRecord
	// ValidSlug is the slug rule the Organization's file is written under;
	// a record whose slug fails it has no file to complete.
	ValidSlug func(string) bool
	// Want is spec.tenantPublic as a new order writes it for the record.
	Want func(store.OrganizationProvisionRecord) map[string]any
	// Intent opens the repository the Organizations' files live in.
	Intent func(context.Context) (intent.Deps, error)
	// Author is the commit identity.
	Author gitwrite.Identity
	Log    *slog.Logger
}

// Run adds the own domain to the file of each Organization ordered with one
// whose file lacks it. It runs on every pass of the console index: a file
// that names the domain costs one read and no commit, and a record without a
// file is left to step 7 of its pipeline. The error joins the Organizations
// not yet completed; the next pass retries them.
func (p Pass) Run(ctx context.Context) error {
	var recs []store.OrganizationProvisionRecord
	for _, rec := range p.Records {
		slug := strings.ToLower(strings.TrimSpace(rec.Subdomain))
		if rec.DomainMode == store.OrganizationDomainBYO && strings.TrimSpace(rec.BYODomain) != "" && p.ValidSlug(slug) {
			recs = append(recs, rec)
		}
	}
	if len(recs) == 0 {
		return nil
	}
	d, err := intent.OrganizationsReady(ctx, p.Intent)
	if err != nil {
		return err
	}
	var errs []error
	for _, rec := range recs {
		slug := strings.ToLower(strings.TrimSpace(rec.Subdomain))
		want := p.Want(rec)
		_, err := intent.UpdateOrganization(ctx, d, slug, "", func(obj *unstructured.Unstructured) error {
			return Add(obj, want)
		}, p.Author, gitwrite.ViaAPI)
		switch {
		case err == nil:
			p.Log.Info("org-tenant: own domain added to the file of the Organization", "slug", slug, "own_domain", want["ownDomain"])
		case errors.Is(err, errNothingToAdd), errors.Is(err, gitwrite.ErrNotFound):
		default:
			errs = append(errs, fmt.Errorf("organization %s: %w", slug, err))
		}
	}
	return errors.Join(errs...)
}

// Of is spec.tenantPublic of obj; nil when it has none.
func Of(obj *unstructured.Unstructured) map[string]any {
	spec, _ := obj.Object["spec"].(map[string]any)
	tp, _ := spec["tenantPublic"].(map[string]any)
	return tp
}

// Add copies ownDomain and ownDomainTargets of want into spec.tenantPublic of
// the file, or sets want as spec.tenantPublic when the file has none (a file
// committed without a parent zone). Everything else in the file stays as it
// is.
func Add(obj *unstructured.Unstructured, want map[string]any) error {
	if want["ownDomain"] == nil {
		return errNothingToAdd
	}
	spec, ok := obj.Object["spec"].(map[string]any)
	if !ok {
		return fmt.Errorf("the file of Organization %s has no spec", obj.GetName())
	}
	have, _ := spec["tenantPublic"].(map[string]any)
	if have == nil {
		spec["tenantPublic"] = want
		return nil
	}
	if have["ownDomain"] != nil {
		return errNothingToAdd
	}
	for _, k := range []string{"ownDomain", "ownDomainTargets"} {
		if v, ok := want[k]; ok {
			have[k] = v
		}
	}
	return nil
}

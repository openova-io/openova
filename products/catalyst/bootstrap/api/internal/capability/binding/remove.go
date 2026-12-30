package binding

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// A removal is the inverse of an install, in the inverse order: an entry in a shared document never outlives the
// record it comes from. The install route writes the consumer's file first and its section second; a delete route
// rebuilds the Organization's sections without what it removes first (RemoveSections: every region, one commit,
// compare-and-swap), deletes the record second and rebuilds the sections once more third, from the repository as
// it is then (Rebuild), so the removal that finishes last sees every record removed before it and leaves no entry
// behind. A failed first step answers 503 shared-section-not-written and nothing is removed; a failed second step
// leaves a record whose section is gone, which the next install or repeated call of the install route writes again
// and the catalogue's read route shows as not in place; a failed third step answers 503 shared-section-not-written
// with the record removed, and the same delete sent again rebuilds the sections and answers success.

// RemoveSections rebuilds Organization org's section of every shared document that holds it, without the
// Applications named in gone: the document of every module of a shared implementation of idx (nil: the index the
// binary embeds) whose first region holds a section of org. gone nil removes the Organization: every such section
// is deleted. An Application delete whose Applications bind no shared implementation has nothing to rebuild.
func RemoveSections(ctx context.Context, d intent.Deps, idx capability.Index, org string, gone []string, author gitwrite.Identity) *Refusal {
	notRemoved := func(err error) *Refusal {
		return &Refusal{Status: http.StatusServiceUnavailable, Code: "shared-section-not-written",
			Message: fmt.Sprintf("the section of Organization %s's shared Contexts is not rebuilt without what this call removes: %v; nothing is removed; repeat the call", org, err)}
	}
	read := Gone
	if gone != nil {
		// This read only tells whether the call has anything to remove; the section is built from the records Project
		// reads itself, after the documents (OrgReader without gone).
		all, err := intent.Applications(ctx, d, org)
		if err != nil {
			return notRemoved(err)
		}
		drop := map[string]bool{}
		for _, n := range gone {
			drop[n] = true
		}
		var removed []*unstructured.Unstructured
		for _, a := range all {
			if drop[a.GetName()] {
				removed = append(removed, a)
			}
		}
		if len(SharedBindings(removed)) == 0 {
			return nil
		}
		read = OrgReader(d, org, gone)
	}
	placements, err := holding(ctx, d, idx, org)
	if err != nil {
		return notRemoved(err)
	}
	if len(placements) == 0 {
		return nil
	}
	if _, err := Project(ctx, d.Git, d.FQDN, org, placements, nil, read, author); !removalWritten(err) {
		return notRemoved(err)
	}
	return nil
}

// removalWritten is whether the Project of a removal wrote what the removal needs: no failure; ErrOrganizationGone
// (the Organization is not alive, so its section is removed whole, which is more than any removal asks); or a
// *FullError. A *FullError is ignored here, and why: it names only Contexts admit left out of the document it
// wrote, and admit places the Contexts already in the section first, so every Context left out was not in the
// section before the call either. The records this removal removes are out of the section written, which is all
// it writes; a Context still left out belongs to another call (the create that wrote its record, which answered
// 409 shared-instance-full for it, or the next call of the route), and the catalogue's read route shows it as
// refused (LeftOut).
func removalWritten(err error) bool {
	var full *FullError
	return err == nil || errors.Is(err, ErrOrganizationGone) || errors.As(err, &full)
}

// Rebuild rebuilds Organization org's sections from its repository as it is now, the last step of a removal after
// the delete of its record: every module whose document holds a section of org or that a shared binding of the
// Organization's Applications names, under compare-and-swap with the bounded retry of Project. deleted is the
// removal of the Organization itself: it has no Application and every section of it goes. A failure answers 503
// shared-section-not-written: the record is removed, and the same delete sent again rebuilds the sections.
func Rebuild(ctx context.Context, d intent.Deps, idx capability.Index, org string, deleted bool, author gitwrite.Identity) *Refusal {
	notRebuilt := func(err error) *Refusal {
		return &Refusal{Status: http.StatusServiceUnavailable, Code: "shared-section-not-written",
			Message: fmt.Sprintf("the record is removed, but the section of Organization %s's shared Contexts is not rebuilt from its repository as it is now: %v; send the same delete again", org, err)}
	}
	// apps names the modules to rebuild besides those holding a section of org; the section is built from the
	// records Project reads itself, after the documents.
	var apps []*unstructured.Unstructured
	read := Gone
	if !deleted {
		var err error
		if apps, err = intent.Applications(ctx, d, org); err != nil {
			return notRebuilt(err)
		}
		read = OrgReader(d, org, nil)
	}
	if _, err := compliance.Regions(ctx, d.Git, d.FQDN); errors.Is(err, compliance.ErrNoRegion) || errors.Is(err, gitwrite.ErrNotFound) {
		return nil
	} else if err != nil {
		return notRebuilt(err)
	}
	placements, err := holding(ctx, d, idx, org)
	if err != nil {
		return notRebuilt(err)
	}
	named, err := SharedPlacements(idx, apps)
	if err != nil {
		return notRebuilt(err)
	}
	seen := map[string]bool{}
	for _, p := range placements {
		seen[p.Module] = true
	}
	for _, p := range named {
		if !seen[p.Module] {
			seen[p.Module] = true
			p.InstanceInModule = false
			placements = append(placements, p)
		}
	}
	if len(placements) == 0 {
		return nil
	}
	if _, err := Project(ctx, d.Git, d.FQDN, org, placements, nil, read, author); !removalWritten(err) {
		return notRebuilt(err)
	}
	return nil
}

// holding returns the placement of every module of a shared implementation of idx whose document in any region
// (by name) holds a section of org, one per module; the shared instance is never written by a removal. A fleet
// repository without a region folder holds no section.
func holding(ctx context.Context, d intent.Deps, idx capability.Index, org string) ([]capability.Placement, error) {
	if idx == nil {
		var err error
		if idx, err = embeddedIndex(); err != nil {
			return nil, err
		}
	}
	regions, err := compliance.Regions(ctx, d.Git, d.FQDN)
	if errors.Is(err, compliance.ErrNoRegion) || errors.Is(err, gitwrite.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []capability.Placement
	seen := map[string]bool{}
	for _, c := range idx.Capabilities() {
		for _, p := range idx.Placements(c) {
			if !p.Shared() || p.Module == "" || p.SharedInstance == "" || seen[p.Module] {
				continue
			}
			seen[p.Module] = true
			scope := gitwrite.RegionPlatform(d.FQDN, []string{p.Module}, regions)
			for _, r := range regions {
				raw, _, err := d.Git.Read(ctx, scope, compliance.FleetRepo, regionFile(d.FQDN, r, p.Module, ContextsFile))
				if errors.Is(err, gitwrite.ErrNotFound) {
					continue
				}
				if err != nil {
					return nil, err
				}
				doc, err := readContexts(raw)
				if err != nil {
					return nil, fmt.Errorf("%s of module %s in region %s: %w", ContextsFile, p.Module, r, err)
				}
				if _, ok := doc.sections[org]; ok {
					p.InstanceInModule = false
					out = append(out, p)
					break
				}
			}
		}
	}
	return out, nil
}

// RemoveBefore wraps del, the delete of an Organization's record, and write, the writer of its route's answers, so
// that del first removes the sections of the Organization org names (RemoveSections), then deletes the record, then
// rebuilds the sections from the repository as it is then (Rebuild), and writes the refusal of a removal or rebuild
// that fails instead of the answer the route gives to a failed del. kept is called with a record removed whose
// sections are not rebuilt, so that the same delete sent again finds it. Both are made per request.
func RemoveBefore[R any](d intent.Deps, idx capability.Index, org func(R) string, author gitwrite.Identity,
	del func(context.Context, R) error, kept func(context.Context, R), write func(http.ResponseWriter, int, any)) (func(context.Context, R) error, func(http.ResponseWriter, int, any)) {
	var refused *Refusal
	return func(ctx context.Context, rec R) error {
			if refused = RemoveSections(ctx, d, idx, org(rec), nil, author); refused != nil {
				return refused
			}
			if err := del(ctx, rec); err != nil {
				return err
			}
			if refused = Rebuild(ctx, d, idx, org(rec), true, author); refused != nil {
				kept(ctx, rec)
				return refused
			}
			return nil
		}, func(w http.ResponseWriter, status int, body any) {
			if refused != nil {
				refused.Write(w)
				return
			}
			write(w, status, body)
		}
}

// DeleteApplication deletes Application name, the object app, from the repository of Organization app's namespace
// in the order above: its sections first (RemoveSections: a failure removes nothing), its record second
// (intent.DeleteApplication), the sections rebuilt from the repository as it is then last (Rebuild). ref is the
// refusal of the first or the last step; err is the failure to make the repository ready or to delete the record.
func DeleteApplication(ctx context.Context, deps intent.DepsFunc, idx capability.Index, app *unstructured.Unstructured, name string,
	author gitwrite.Identity) (d intent.Deps, out intent.Outcome, ref *Refusal, err error) {
	org := app.GetNamespace()
	if d, err = intent.Ready(ctx, deps, org, app); err != nil {
		return d, out, nil, err
	}
	if ref = RemoveSections(ctx, d, idx, org, []string{name}, author); ref != nil {
		return d, out, ref, nil
	}
	if out, err = intent.DeleteApplication(ctx, d, org, name, author, gitwrite.ViaAPI); err != nil {
		return d, out, nil, err
	}
	return d, out, Rebuild(ctx, d, idx, org, false, author), nil
}

// RebuildAfterRemoval is the delete of Application name of Organization org that is gone from the cluster, sent
// again after a removal whose last step failed: when the Organization's repository is ready and holds no record of
// name, it rebuilds the Organization's sections from the repository (Rebuild) and reports gone; otherwise it does
// nothing and reports not gone.
func RebuildAfterRemoval(ctx context.Context, deps intent.DepsFunc, idx capability.Index, org, name string, author gitwrite.Identity) (*Refusal, bool) {
	if org == "" {
		return nil, false
	}
	d, err := intent.Ready(ctx, deps, org)
	if err != nil {
		return nil, false
	}
	if _, _, err := d.Git.Read(ctx, gitwrite.OrgIntent(org), intent.TenantRepo(org), intent.ApplicationPath(name)); !errors.Is(err, gitwrite.ErrNotFound) {
		return nil, false
	}
	return Rebuild(ctx, d, idx, org, false, author), true
}

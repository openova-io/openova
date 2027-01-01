package binding

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// The removal of an Organization is one sequence for every route that removes one (the console's and the
// storefront's): RemoveOrganization. It is a saga of idempotent commits, each a desired state that an engine
// converges, so the call sent again goes on where the last one ended:
//
//  1. its sections of shared Contexts, each replaced by the mark of a removed Organization (an empty map), on which
//     the shared instance takes away what it holds for it: the binding with its entries in the store, the database
//     with its role, the bucket with its objects;
//  2. its Application files, with its robot, which exists while the record does (a robot missing here is a step not
//     done); the epoch mark stays, so a binding path is never handed out a second time;
//  3. its own record, after which the organization-controller takes the Organization away in every region;
//  4. files and sections once more, from the repositories as they are then: an install that ran between the steps
//     leaves nothing.
//
// The removal is done when Standing names nothing. Until then its routes say what still stands, and NameFree
// refuses an order of the name, so an Organization never starts with anything of an earlier one of its name. The
// repository outlives the robot: Standing reads it with the API's own access (intent.Deps.OwnGit) once the robot is
// gone, and a repository that cannot be read is never "nothing stands".

const (
	// OrganizationRemoving is the code of an answer about an Organization of which something still stands.
	OrganizationRemoving = "organization-removing"
	// AnotherRecord is the code of the refusal of a change that names another record than the one that made the
	// Organization. The provisioning service reads it (core/services/provisioning/handlers/organization_api.go).
	AnotherRecord = "organization-of-another-record"

	// contextNamespacesAnnotation lists the consumer namespaces a shared instance of its own Jobs holds something
	// for, on its ConfigMap <release>-contexts (platform/object-bucket/chart/templates/jobs.yaml).
	contextNamespacesAnnotation = "catalyst.openova.io/context-namespaces"
	// contextNamespaceLabel is the consumer namespace of an ObjectBucket (platform/object-bucket-managed).
	contextNamespaceLabel = "catalyst.openova.io/context-namespace"

	tenantIDLabel = "openova.io/tenant-id"
)

// Removal names the Organization to remove and who removes it. Tenant, when set, is the tenant the caller removes: an
// Organization of the name that belongs to another tenant is left alone, so a removal asked for twice never takes the
// next Organization of the name.
type Removal struct {
	Org, Tenant string
	Author      gitwrite.Identity
	Via         gitwrite.Via
}

// Removed is what a removal did: the change of its record's commit (Outcome.Noop: there was no record), whether the
// record is gone, and what of the Organization still stands (nil: nothing, the removal is done). Another: the
// Organization of the name belongs to another tenant than Removal.Tenant; nothing of it was changed.
type Removed struct {
	Outcome    intent.Outcome
	RecordGone bool
	Standing   []string
	Another    bool
}

// OfAnotherRecord reports whether an Organization whose tenant label is label was made by another record than the one
// the caller names, tenant. A caller that names none (an older provisioning service) and an Organization without the
// label are not held against each other.
func OfAnotherRecord(label, tenant string) bool {
	return tenant != "" && label != "" && label != tenant
}

// RemoveOrganization removes the Organization of m in the order above and answers what still stands. An error is a
// *Refusal (503, the same call sent again goes on) or the failure to delete the record.
func RemoveOrganization(ctx context.Context, d intent.Deps, idx capability.Index, m Removal) (Removed, error) {
	var out Removed
	owner, recorded, err := tenantOf(ctx, d, m.Org)
	if err != nil {
		return out, notRemoved(m.Org, "its record cannot be read", err)
	} else if OfAnotherRecord(owner, m.Tenant) {
		return Removed{Outcome: intent.Outcome{Noop: true}, RecordGone: true, Another: true}, nil
	}
	if r := RemoveSections(ctx, d, idx, m.Org, nil, m.Author); r != nil {
		return out, r
	}
	if err := deleteFiles(ctx, d, m, recorded); err != nil {
		return out, err
	}
	if out.Outcome, err = intent.DeleteOrganization(ctx, d, m.Org, m.Author, m.Via); err != nil {
		return out, fmt.Errorf("delete Organization %s: %w", m.Org, err)
	}
	out.RecordGone = true
	if err := deleteFiles(ctx, d, m, false); err != nil {
		return out, err
	}
	if r := Rebuild(ctx, d, idx, m.Org, true, m.Author); r != nil {
		return out, r
	}
	if out.Standing, err = Standing(ctx, d, idx, m.Org); err != nil {
		return out, notRemoved(m.Org, "what still stands of it cannot be read", err)
	}
	return out, nil
}

// errFilesUnread marks an answer of Standing whose Application files of the Organization could not be read.
var errFilesUnread = errors.New("its Application files cannot be read")

func notRemoved(org, what string, err error) *Refusal {
	return &Refusal{Status: http.StatusServiceUnavailable, Code: OrganizationRemoving,
		Message: fmt.Sprintf("the removal of Organization %s is not finished: %s: %v; send the same delete again", org, what, err)}
}

// WriteRemoval writes the answer of a RemoveOrganization that failed.
func WriteRemoval(w http.ResponseWriter, err error) {
	var ref *Refusal
	if errors.As(err, &ref) {
		ref.Write(w)
		return
	}
	intent.WriteRefusal(w, err)
}

// deleteFiles deletes the Application files of m's Organization; recorded says that its record still stands. The
// robot that writes its repository goes with the Organization, after its record, and the repository stays. So while
// the record stands, a robot that is missing or refused is a step not done (503): the organization-controller makes the
// robot again, and the same delete sent again deletes the files. Once the record is gone the robot may be gone with
// it: the files are then read with the API's own access, and Standing names those that stand.
func deleteFiles(ctx context.Context, d intent.Deps, m Removal, recorded bool) error {
	err := intent.DeleteApplications(ctx, d, m.Org, m.Author, m.Via)
	if errors.Is(err, intent.ErrNoRobotToken) && !recorded {
		slog.Info("the Application files of a removed Organization are not deleted: its robot is gone", "organization", m.Org)
		return nil
	}
	if err != nil {
		return notRemoved(m.Org, "its Application files are not deleted", err)
	}
	return nil
}

// tenantOf is the tenant of the Organization org, of its file or, without one, of the live object; "" for none.
// recorded says that its file stands.
func tenantOf(ctx context.Context, d intent.Deps, org string) (tenant string, recorded bool, err error) {
	o, _, err := intent.ReadOrganization(ctx, d, org)
	if err != nil && !errors.Is(err, gitwrite.ErrNotFound) {
		return "", false, err
	}
	recorded = o != nil
	if o == nil {
		o = d.Cache.Get(d.ClusterID, "organization", "", org)
	}
	if o == nil {
		return "", recorded, nil
	}
	return strings.TrimSpace(o.GetLabels()[tenantIDLabel]), recorded, nil
}

// Standing names, in words for a person and sorted, what of the removed Organization org still stands: the
// Organization itself while it is taken away, its Application files, its sections of shared Contexts and what the
// shared instances of every region still hold for it. An error means that a part could not be read, so nothing is
// known: never "nothing stands".
func Standing(ctx context.Context, d intent.Deps, idx capability.Index, org string) ([]string, error) {
	var out []string
	if d.Cache.Get(d.ClusterID, "organization", "", org) != nil {
		out = append(out, "the Organization itself, while its regions are cleared")
	}
	files, err := intent.ApplicationFiles(ctx, d, org)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errFilesUnread, err)
	}
	for _, f := range files {
		out = append(out, "the Application file "+f)
	}
	docs, err := sectionsOf(ctx, d, idx, org)
	if err != nil {
		return nil, err
	}
	for _, s := range docs {
		if len(s.contexts) > 0 {
			out = append(out, "its section of the shared "+s.p.SharedInstance)
		}
	}
	held, err := heldByWriters(d, idx, org)
	if err != nil {
		return nil, err
	}
	for _, h := range held {
		out = append(out, h.what...)
	}
	sort.Strings(out)
	return out, nil
}

// NameFree refuses the order of an Organization named org while anything of an earlier Organization of the name
// still stands (409, in words for the customer), and while that cannot be read for an Organization known to have
// been removed (503). A name whose Organization exists with its record is no matter of this check.
func NameFree(ctx context.Context, d intent.Deps, idx capability.Index, org string) *Refusal {
	unknown := func(err error) *Refusal {
		return &Refusal{Status: http.StatusServiceUnavailable, Code: OrganizationRemoving,
			Message: fmt.Sprintf("whether the name %q is free cannot be read at the moment: %v; nothing was committed; please try again in a few minutes", org, err)}
	}
	if _, _, err := intent.ReadOrganization(ctx, d, org); err == nil {
		return nil
	} else if !errors.Is(err, gitwrite.ErrNotFound) {
		return unknown(err)
	}
	if live := d.Cache.Get(d.ClusterID, "organization", "", org); live != nil && live.GetDeletionTimestamp() == nil {
		return &Refusal{Status: http.StatusConflict, Code: "organization-exists",
			Message: fmt.Sprintf("an Organization named %s runs on this Sovereign; nothing was committed: please choose another name", org)}
	}
	standing, err := Standing(ctx, d, idx, org)
	if err != nil {
		// Nothing of the name was ever shared: a region that does not answer holds back no first order. Files of the
		// name are no matter of the regions: a repository that cannot be read may hold them.
		if marked, merr := sectionsOf(ctx, d, idx, org); !errors.Is(err, errFilesUnread) && merr == nil && len(marked) == 0 {
			slog.Warn("a new Organization's name is given without the answer of every region", "organization", org, "err", err)
			return nil
		}
		return unknown(err)
	}
	if len(standing) == 0 {
		return nil
	}
	slog.Info("an order of a name is refused: an earlier Organization of the name still stands", "organization", org, "standing", standing)
	return &Refusal{Status: http.StatusConflict, Code: OrganizationRemoving,
		Message: fmt.Sprintf("the name %q still belongs to an Organization that is being removed; it is free again once its data and services are gone. For this order nothing was committed: please choose another name, or order this one again later", org)}
}

// sharedPlacements is every shared implementation of idx (nil: the index the binary embeds), one per module.
func sharedPlacements(idx capability.Index) ([]capability.Placement, error) {
	if idx == nil {
		var err error
		if idx, err = embeddedIndex(); err != nil {
			return nil, err
		}
	}
	var out []capability.Placement
	seen := map[string]bool{}
	for _, c := range idx.Capabilities() {
		for _, p := range idx.Placements(c) {
			if !p.Shared() || p.Module == "" || p.SharedInstance == "" || seen[p.Module] {
				continue
			}
			seen[p.Module] = true
			out = append(out, p)
		}
	}
	return out, nil
}

// orgSection is a document that has the key of an Organization in one region at least: contexts is what a region holds
// under it, empty for the mark of a removed Organization.
type orgSection struct {
	p        capability.Placement
	contexts map[string]interface{}
}

// sectionsOf returns every shared document whose copy in any region has the key org. A fleet repository without a
// region folder holds none.
func sectionsOf(ctx context.Context, d intent.Deps, idx capability.Index, org string) ([]orgSection, error) {
	placements, err := sharedPlacements(idx)
	if err != nil {
		return nil, err
	}
	regions, err := compliance.Regions(ctx, d.Git, d.FQDN)
	if errors.Is(err, compliance.ErrNoRegion) || errors.Is(err, gitwrite.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []orgSection
	for _, p := range placements {
		found, contexts := false, map[string]interface{}{}
		for _, r := range regions {
			raw, _, err := d.Git.Read(ctx, gitwrite.RegionPlatform(d.FQDN, []string{p.Module}, regions), compliance.FleetRepo, regionFile(d.FQDN, r, p.Module, ContextsFile))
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
			if sec, ok := doc.sections[org]; ok {
				found = true
				if m, _ := sec.(map[string]interface{}); len(m) > 0 {
					contexts = m
				}
			}
		}
		if found {
			out = append(out, orgSection{p, contexts})
		}
	}
	return out, nil
}

// writerHolding is what one shared instance still holds for an Organization, in words for a person.
type writerHolding struct {
	p    capability.Placement
	what []string
}

// heldByWriters asks every shared instance in every region, through the informer caches (intent.Deps.Everywhere), what
// it holds for Organization org: the list a chart with its own Jobs keeps on its ConfigMap, the databases of the
// PostgresInstances and the ObjectBuckets. An instance that is not installed holds nothing; a list that names no
// namespaces is from a chart before it kept one, so what it holds is not known.
func heldByWriters(d intent.Deps, idx capability.Index, org string) ([]writerHolding, error) {
	if d.Everywhere == nil {
		return nil, nil
	}
	placements, err := sharedPlacements(idx)
	if err != nil {
		return nil, err
	}
	ns := OrganizationNamespace(org)
	var out []writerHolding
	for _, p := range placements {
		what := map[string]bool{}
		lists, err := d.Everywhere("configmap", p.Namespace)
		if err != nil {
			return nil, err
		}
		for _, cm := range lists {
			if cm.GetName() != p.Module+"-contexts" {
				continue
			}
			names, ok := cm.GetAnnotations()[contextNamespacesAnnotation]
			if !ok {
				return nil, fmt.Errorf("the shared %s does not say yet whose data it holds", p.SharedInstance)
			}
			for _, n := range strings.Split(names, ",") {
				if n == ns {
					what["its storage in the shared "+p.SharedInstance] = true
				}
			}
		}
		servers, err := d.Everywhere("postgresinstance", p.Namespace)
		if err != nil {
			return nil, err
		}
		for _, s := range ownedBy(servers, p.Module) {
			for _, db := range databasesOf(s, ns) {
				what["the database "+db] = true
			}
		}
		buckets, err := d.Everywhere("objectbucket", p.Namespace)
		if err != nil {
			return nil, err
		}
		for _, b := range ownedBy(buckets, p.Module) {
			if b.GetLabels()[contextNamespaceLabel] == ns {
				w := "the bucket " + b.GetName()
				if b.GetDeletionTimestamp() != nil {
					w += " (the cloud deletes it once it holds no object)"
				}
				what[w] = true
			}
		}
		if len(what) == 0 {
			continue
		}
		h := writerHolding{p: p}
		for w := range what {
			h.what = append(h.what, w)
		}
		sort.Strings(h.what)
		out = append(out, h)
	}
	return out, nil
}

// ownedBy keeps the objects of objs that the release of module made (its name is the module's).
func ownedBy(objs []*unstructured.Unstructured, module string) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, o := range objs {
		if o.GetAnnotations()["meta.helm.sh/release-name"] == module {
			out = append(out, o)
		}
	}
	return out
}

// databasesOf is the names of the databases of the PostgresInstance s, asked for or still there, whose binding is one
// of the consumer namespace ns.
func databasesOf(s *unstructured.Unstructured, ns string) []string {
	names := map[string]bool{}
	mine := func(path string) bool { return strings.HasPrefix(path, "mounted/data/"+ns+"/shared/binding-") }
	asked, _, _ := unstructured.NestedSlice(s.Object, "spec", "databases")
	for _, e := range asked {
		m, _ := e.(map[string]interface{})
		if path, _, _ := unstructured.NestedString(m, "binding", "path"); mine(path) {
			names[text(m["name"])] = true
		}
	}
	there, _, _ := unstructured.NestedSlice(s.Object, "status", "databases")
	for _, e := range there {
		if m, _ := e.(map[string]interface{}); mine(text(m["bindingPath"])) {
			names[text(m["name"])] = true
		}
	}
	out := make([]string, 0, len(names))
	for n := range names {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

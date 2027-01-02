package binding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// An implementation whose one shared instance lives in a fixed namespace (capability.Placement.Shared) is
// reached by its consumers through Contexts, never through an Application of its own. The decision is the
// consumer's file in the Organization's repository: its binding (spec.parameters.bindings.<alias>) holds the
// Context under context, so the epoch mark and the duplicate rule of the intent package cover it. The
// projection is the Organization's section of one ConfigMap per implementation, written into the module of
// every region's folder of the fleet repository in one commit (Project); the shared instance reads that
// ConfigMap through an optional valuesFrom. The section is rebuilt whole from the Organization's repository on
// every call, so a section that a failed commit left behind is written by the next call.

const (
	// ContextsFile is the file of a module that holds the ConfigMap ContextsConfigMap.
	ContextsFile = "organization-contexts.yaml"
	// InstanceFile is the file of a module that holds the shared instance's HelmRelease when no bootstrap-kit
	// slot installs it (capability.Placement.InstanceInModule).
	InstanceFile = "helmrelease.yaml"
	// ContextsKey is the value of the ConfigMap's values document that holds the sections:
	// organizationContexts.<Organization namespace>.<consumer namespace> is a list of Contexts.
	ContextsKey = "organizationContexts"
	// ProjectSummary is the summary of the commit Project makes.
	ProjectSummary = "Write an Organization's section of shared Contexts"
)

// ContextsConfigMap is the name of the ConfigMap, in compliance.ValuesNamespace, that the shared instance of p
// reads its Organizations' Contexts from.
func ContextsConfigMap(p capability.Placement) string {
	return p.SharedInstance + "-organization-contexts"
}

// AddShared puts the consumer's binding of an implementation with one shared instance into bindings: the
// binding of Add, the implementation, and entry, the consumer's Context (ContextEntry). An element that names
// a Blueprint (r nil) adds nothing.
func AddShared(bindings map[string]interface{}, r *Resolved, consumerNS string, entry map[string]interface{}) {
	if r == nil {
		return
	}
	Add(bindings, r, consumerNS)
	b := bindings[r.Alias].(map[string]interface{})
	b["implementation"] = r.Implementation.Blueprint
	b["context"] = entry
}

// SharedBinding is one consumer binding of an implementation with one shared instance, as the Organization's
// repository holds it.
type SharedBinding struct {
	Application    string                 `json:"application"`
	Alias          string                 `json:"alias"`
	Capability     string                 `json:"capability"`
	Implementation string                 `json:"implementation"`
	Path           string                 `json:"path"`
	Namespace      string                 `json:"-"` // the consumer namespace: the key of the Context in the section
	Context        map[string]interface{} `json:"-"`
	platform       bool                   // the platform's own (runtime.go), of no Application
}

// SharedBindings returns every binding of apps that holds a Context, Applications and aliases by name. The Context
// carries the identity of its record's Organization (consumer.organizationId, absent for an Organization without one),
// which the charts take into the name of a bucket: a second Organization of a name never gets the first one's.
func SharedBindings(apps []*unstructured.Unstructured) []SharedBinding {
	var out []SharedBinding
	for _, app := range apps {
		bindings, _, _ := unstructured.NestedMap(app.Object, "spec", "parameters", "bindings")
		aliases := make([]string, 0, len(bindings))
		for a := range bindings {
			aliases = append(aliases, a)
		}
		sort.Strings(aliases)
		for _, a := range aliases {
			b, _ := bindings[a].(map[string]interface{})
			impl, _ := b["implementation"].(string)
			ctxEntry, _ := b["context"].(map[string]interface{})
			if impl == "" || ctxEntry == nil {
				continue
			}
			ctxEntry = runtime.DeepCopyJSON(ctxEntry)
			unstructured.RemoveNestedField(ctxEntry, "consumer", "organizationId")
			if id := intent.OrganizationID(app); id != "" {
				_ = unstructured.SetNestedField(ctxEntry, id, "consumer", "organizationId")
			}
			ns, _, _ := unstructured.NestedString(ctxEntry, "consumer", "namespace")
			capName, _ := b["capability"].(string)
			p, _, _ := unstructured.NestedString(ctxEntry, "binding", "path")
			out = append(out, SharedBinding{Application: app.GetName(), Alias: a, Capability: capName,
				Implementation: impl, Path: p, Namespace: ns, Context: ctxEntry})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Application != out[j].Application {
			return out[i].Application < out[j].Application
		}
		return out[i].Alias < out[j].Alias
	})
	return out
}

// SharedPlacements returns the placement of every shared implementation the bindings of apps name, one per
// module in the order of the bindings; idx nil is the index the binary embeds. It is what a repeated call
// projects: the sections are rebuilt from the Organization's repository, not from the request.
func SharedPlacements(idx capability.Index, apps []*unstructured.Unstructured) ([]capability.Placement, error) {
	bs := SharedBindings(apps)
	if len(bs) == 0 {
		return nil, nil
	}
	if idx == nil {
		var err error
		if idx, err = embeddedIndex(); err != nil {
			return nil, err
		}
	}
	seen := map[string]bool{}
	var out []capability.Placement
	for _, b := range bs {
		p, ok := idx.Placement(b.Capability, b.Implementation)
		if !ok || !p.Shared() || seen[p.Module] {
			continue
		}
		seen[p.Module] = true
		out = append(out, p)
	}
	return out, nil
}

// Section is the Organization's section of implementation's ConfigMap: consumer namespace -> its Contexts, in
// the order of bs.
func Section(bs []SharedBinding, implementation string) map[string]interface{} {
	out := map[string]interface{}{}
	for _, b := range bs {
		if b.Implementation != implementation {
			continue
		}
		list, _ := out[b.Namespace].([]interface{})
		out[b.Namespace] = append(list, b.Context)
	}
	return out
}

// regionFile is the path of a module's file in one region's folder of the fleet repository.
func regionFile(fqdn, region, module, file string) string {
	return "clusters/" + fqdn + "/regions/" + region + "/platform/" + module + "/" + file
}

// contextsDoc is a ContextsFile as read: its sections and its change identifier.
type contextsDoc struct {
	sections map[string]interface{}
	values   string
	changeID string
}

// readContexts parses a ContextsFile.
func readContexts(raw []byte) (contextsDoc, error) {
	var cm map[string]interface{}
	if err := yaml.Unmarshal(raw, &cm); err != nil {
		return contextsDoc{}, err
	}
	o := &unstructured.Unstructured{Object: cm}
	values, _, _ := unstructured.NestedString(cm, "data", compliance.ValuesKey)
	var doc map[string]interface{}
	if err := yaml.Unmarshal([]byte(values), &doc); err != nil {
		return contextsDoc{}, err
	}
	sections := map[string]interface{}{}
	if s, ok := doc[ContextsKey]; ok && s != nil {
		m, ok := s.(map[string]interface{})
		if !ok {
			return contextsDoc{}, fmt.Errorf("%s is not a map", ContextsKey)
		}
		sections = m
	}
	return contextsDoc{sections: sections, values: values, changeID: o.GetAnnotations()[intent.ChangeIDAnnotation]}, nil
}

// contextsObject is the ConfigMap of p holding sections, with the watch label, so helm-controller reconciles the
// shared instance when a section changes.
func contextsObject(p capability.Placement, values string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]interface{}{
			"name":      ContextsConfigMap(p),
			"namespace": compliance.ValuesNamespace,
			"labels":    map[string]interface{}{compliance.WatchLabel: compliance.WatchEnabled},
		},
		"data": map[string]interface{}{compliance.ValuesKey: values},
	}}
}

// InstanceRelease is the HelmRelease of a shared instance that no bootstrap-kit slot installs, in the form of
// the slot that installs bp-object-bucket: chart version version from the bp-flux repository, the Contexts
// read through an optional valuesFrom.
func InstanceRelease(p capability.Placement, version string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.toolkit.fluxcd.io/v2",
		"kind":       "HelmRelease",
		"metadata": map[string]interface{}{
			"name":      p.SharedInstance,
			"namespace": compliance.ValuesNamespace,
			"labels":    map[string]interface{}{"catalyst.openova.io/component": p.Module},
		},
		"spec": map[string]interface{}{
			"interval":        "15m",
			"releaseName":     p.Module,
			"targetNamespace": p.Namespace,
			"chart": map[string]interface{}{"spec": map[string]interface{}{
				"chart":     p.Blueprint,
				"version":   version,
				"sourceRef": map[string]interface{}{"kind": "HelmRepository", "name": p.ChartRepository, "namespace": compliance.ValuesNamespace},
			}},
			"install": map[string]interface{}{"timeout": "10m", "disableWait": true,
				"remediation": map[string]interface{}{"retries": int64(5)}},
			"upgrade": map[string]interface{}{"timeout": "10m", "disableWait": true,
				"remediation": map[string]interface{}{"retries": int64(3)}},
			"valuesFrom": []interface{}{map[string]interface{}{
				"kind": "ConfigMap", "name": ContextsConfigMap(p), "valuesKey": compliance.ValuesKey, "optional": true,
			}},
		},
	}}
}

// OrgState is what a Reader answers of an Organization at the moment it is asked: whether it is alive (its record
// exists and is not being deleted) and its own Application records. Removed: the call that asks removes the
// Organization, so its section becomes the mark of a removed Organization. Foreign names the records of its repository
// that carry another identity than the Organization's, with the reason: they are never projected. ID is the
// Organization's identity, and Platform holds the bindings the platform itself orders for it (runtime.go).
type OrgState struct {
	Alive    bool
	Removed  bool
	Apps     []*unstructured.Unstructured
	Foreign  []string
	ID       string
	Platform []SharedBinding
	dry      bool // the caller does not know the identity
}

// Reader answers an Organization's state fresh at each call, from the repository as it is then (OrgReader).
type Reader func(ctx context.Context) (OrgState, error)

// ErrOrganizationGone is the answer of a Project whose Reader answered, stable, an Organization that is not alive:
// its section is written empty (removed). A removal takes it as success; a create answers the route's refusal of a
// deleted Organization.
var ErrOrganizationGone = errors.New("the Organization does not exist or is being deleted")

// errChanged is the failure of an attempt whose Reader answered differently after its commit than before it.
var errChanged = errors.New("the Organization's records changed while its section was written")

// Gone is the Reader of an Organization that the caller removes: not alive, no Application.
func Gone(context.Context) (OrgState, error) { return OrgState{Removed: true}, nil }

// Fixed is the Reader of an alive Organization whose Application records are apps, whatever the repository holds:
// for a caller that holds no repository of the Organization (tests and the dry run's callers).
func Fixed(apps []*unstructured.Unstructured) Reader {
	return func(context.Context) (OrgState, error) { return OrgState{Alive: true, Apps: apps}, nil }
}

// OrgReader is the Reader of Organization org in d: not alive when its record in the offer repository is absent or
// the live object is being deleted; otherwise its Application records (intent.Applications) without those named in
// gone (the first step of a removal, which runs before the record is deleted) and without those that do not carry the
// Organization's own identity (intent.OrganizationID): the repository of a name outlives its Organization, and a file
// of an earlier one is never the present one's. Each call reads the repository again.
func OrgReader(d intent.Deps, org string, gone []string) Reader {
	drop := map[string]bool{}
	for _, n := range gone {
		drop[n] = true
	}
	return func(ctx context.Context) (OrgState, error) {
		raw, _, err := d.Git.Read(ctx, gitwrite.FleetIntent(d.FQDN), intent.OfferRepo, intent.OrganizationPath(d.FQDN, org))
		if errors.Is(err, gitwrite.ErrNotFound) {
			return OrgState{}, nil
		}
		if err != nil {
			return OrgState{}, err
		}
		if d.Cache != nil {
			if live := d.Cache.Get(d.ClusterID, "organization", "", org); live != nil && live.GetDeletionTimestamp() != nil {
				return OrgState{}, nil
			}
		}
		all, err := intent.Applications(ctx, d, org)
		if err != nil {
			return OrgState{}, err
		}
		var record unstructured.Unstructured
		if err := yaml.Unmarshal(raw, &record.Object); err != nil {
			return OrgState{}, fmt.Errorf("the record of Organization %s: %w", org, err)
		}
		id := intent.OrganizationID(&record)
		st := OrgState{Alive: true, ID: id}
		if RuntimeBacked(d) {
			b, err := runtimeBackup(org, id)
			if err != nil {
				return OrgState{}, fmt.Errorf("the backup of the agent runtime of Organization %s: %w", org, err)
			}
			st.Platform = []SharedBinding{b}
		}
		for _, a := range all {
			switch {
			case drop[a.GetName()]:
			case intent.OrganizationID(a) != id:
				st.Foreign = append(st.Foreign, a.GetName())
			default:
				st.Apps = append(st.Apps, a)
			}
		}
		return st, nil
	}
}

// stateKey is what a projection depends on in s: whether it is alive and every shared binding of its records,
// Context included (the epoch admit orders by is in it).
func stateKey(s OrgState) string {
	var rows [][]interface{}
	for _, b := range s.bindings() {
		rows = append(rows, []interface{}{b.Application, b.Alias, b.Capability, b.Implementation, b.Path, b.Namespace, b.Context})
	}
	raw, _ := json.Marshal(map[string]interface{}{"alive": s.Alive, "removed": s.Removed, "id": s.ID, "bindings": rows})
	return string(raw)
}

// Project writes the section of Organization org (its namespace) of the Contexts ConfigMap of every placement
// into the module of every region's folder of the fleet repository, in one commit through the region-platform
// scope, by the one protocol of a section write (no section is written any other way):
//
//   - each attempt reads every region's document of every placement and its blob FIRST, then asks read, fresh,
//     whether the Organization is alive and what its Application records are; the section is rebuilt whole from
//     that answer (none when the Organization is not alive), the other Organizations' sections are kept as the
//     first region by name holds them, and the commit is conditional on every region's blob read (compare-and-swap);
//   - a commit that meets a conflict starts the attempt again from the reads, nothing remembered;
//   - after a commit read is asked once more: an answer that differs (a record written or removed, or the
//     Organization deleted, during the attempt) starts another attempt;
//   - ProjectAttempts attempts in all; then the last failure is answered and the caller answers 503
//     shared-section-not-written.
//
// An empty section removes the Organization's key, but in a removal (OrgState.Removed): there it becomes an empty map,
// the mark on which a chart deletes what it keeps for an uninstalled Application, a bucket with its objects. Only
// the removal sets the mark; it stays until an Organization of the name is alive again. A placement with InstanceInModule also gets InstanceFile,
// written only when the Organization is alive and the first region has none, with the chart version
// versions[blueprint]. A section equal to the one in Git keeps its change identifier, so an unchanged call
// commits nothing. Placements must be Shared. Only the Contexts Trusted accepts are projected; each one it
// refuses is logged once per call. Of the trusted Contexts only those the shared instance has room for are placed
// (admit); the whole document is checked with the chart's rules before it is written (CheckDocument), so a
// projected document always renders. A stable answer of an Organization that is not alive answers
// ErrOrganizationGone after its commit; a write that left a Context out answers *FullError after its commit.
func Project(ctx context.Context, w gitwrite.Writer, fqdn, org string, placements []capability.Placement, versions map[string]string, read Reader, author gitwrite.Identity) (gitwrite.Result, error) {
	if len(placements) == 0 {
		return gitwrite.Result{}, nil
	}
	var err error
	for attempt := 1; attempt <= ProjectAttempts; attempt++ {
		var res gitwrite.Result
		var st OrgState
		var refused, left []Refused
		if res, st, refused, left, err = projectOnce(ctx, w, fqdn, org, placements, versions, read, author); gitwrite.IsConflict(err) {
			continue
		} else if err != nil {
			return res, err
		}
		again, rerr := read(ctx)
		if rerr != nil {
			return res, rerr
		}
		if stateKey(again) != stateKey(st) {
			err = errChanged
			continue
		}
		for _, r := range append(refused, left...) {
			slog.Warn("a Context is left out of its Organization's shared section", "organization", org,
				"application", r.Application, "alias", r.Alias, "reason", r.Reason)
		}
		for _, name := range st.Foreign {
			slog.Warn("an Application file of the Organization's repository carries another identity than the Organization's: its Contexts are not placed",
				"organization", org, "application", name, "annotation", intent.OrganizationIDAnnotation)
		}
		switch {
		case !st.Alive:
			return res, ErrOrganizationGone
		case len(left) > 0:
			return res, &FullError{Left: left}
		}
		return res, nil
	}
	return gitwrite.Result{}, err
}

// FullError is the answer of a Project that wrote the document and left out Left, the Contexts of the
// Organization's repository its shared instance has no room for (admit): each record stays in the repository,
// is not in place and is shown as refused (LeftOut); a Context already placed is never among them.
type FullError struct{ Left []Refused }

func (e *FullError) Error() string {
	var why []string
	for _, r := range e.Left {
		why = append(why, r.Application+"/"+r.Alias+": "+r.Reason)
	}
	return strings.Join(why, "; ")
}

// admit keeps, of bs, the Contexts of p's implementation its shared instance has room for (MaxContexts of its
// chart, over the whole document doc of every Organization): the other Organizations' Contexts are counted first,
// so one Organization never pushes another's out; of org's, a Context already in its section of doc keeps its
// place, then the others are admitted in the age of their records (older). The rest is left out, with the reason.
// The Contexts of other implementations pass.
func admit(p capability.Placement, doc contextsDoc, org string, bs []SharedBinding) ([]SharedBinding, []Refused) {
	if p.Contexts == nil || p.Contexts.MaxContexts <= 0 {
		return bs, nil
	}
	room := p.Contexts.MaxContexts
	placed := map[string]bool{}
	for o, sec := range doc.sections {
		byNs, _ := sec.(map[string]interface{})
		for _, l := range byNs {
			list, _ := l.([]interface{})
			for _, e := range list {
				if o != org {
					room--
					continue
				}
				m, _ := e.(map[string]interface{})
				placed[entryKey(m)] = true
			}
		}
	}
	var mine []int
	for i, b := range bs {
		if b.Implementation == p.Blueprint {
			mine = append(mine, i)
		}
	}
	sort.SliceStable(mine, func(x, y int) bool {
		a, b := bs[mine[x]], bs[mine[y]]
		if pa, pb := placed[entryKey(a.Context)], placed[entryKey(b.Context)]; pa != pb {
			return pa
		}
		return older(a, b)
	})
	left := map[int]bool{}
	for _, i := range mine {
		if room > 0 {
			room--
			continue
		}
		left[i] = true
	}
	var in []SharedBinding
	var out []Refused
	for i, b := range bs {
		if left[i] {
			out = append(out, Refused{b, fmt.Sprintf("the shared %s holds %d Contexts, the most it holds (%s); this Context is not placed",
				p.SharedInstance, p.Contexts.MaxContexts, p.Contexts.MaxReason)})
			continue
		}
		in = append(in, b)
	}
	return in, out
}

// entryKey is the key of a Context in its chart, <consumer namespace>/<name>/<alias>, of any entry.
func entryKey(m map[string]interface{}) string {
	cons, _ := m["consumer"].(map[string]interface{})
	return text(cons["namespace"]) + "/" + text(m["name"]) + "/" + text(m["alias"])
}

// LeftOut answers the Contexts of bs (trusted bindings of Organization org) that the shared instance of p has no
// room for, as the first region by name holds its document: what the catalogue's read route shows as refused.
func LeftOut(ctx context.Context, w gitwrite.Writer, fqdn, org string, p capability.Placement, bs []SharedBinding) ([]Refused, error) {
	if !p.InstanceInModule && (p.Contexts == nil || p.Contexts.MaxContexts <= 0) {
		return nil, nil
	}
	doc, err := firstDocument(ctx, w, fqdn, p.Module)
	if err != nil {
		return nil, err
	}
	var old []Refused
	if p.InstanceInModule {
		raw, err := firstFile(ctx, w, fqdn, p.Module, InstanceFile)
		if err != nil {
			return nil, err
		}
		if raw != nil && !keepsBackups(raw) {
			bs, old = withoutBackups(p, bs)
		}
	}
	_, left := admit(p, doc, org, bs)
	return append(old, left...), nil
}

// firstDocument reads the Contexts document of module in the first region by name; none is an empty one.
func firstDocument(ctx context.Context, w gitwrite.Writer, fqdn, module string) (contextsDoc, error) {
	raw, err := firstFile(ctx, w, fqdn, module, ContextsFile)
	if err != nil {
		return contextsDoc{}, err
	}
	if raw == nil {
		return contextsDoc{sections: map[string]interface{}{}}, nil
	}
	return readContexts(raw)
}

// firstFile reads the file name of module in the first region by name; nil where there is none.
func firstFile(ctx context.Context, w gitwrite.Writer, fqdn, module, name string) ([]byte, error) {
	regions, err := compliance.Regions(ctx, w, fqdn)
	if errors.Is(err, compliance.ErrNoRegion) || errors.Is(err, gitwrite.ErrNotFound) || (err == nil && len(regions) == 0) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sort.Strings(regions)
	raw, _, err := w.Read(ctx, gitwrite.RegionPlatform(fqdn, []string{module}, regions), compliance.FleetRepo, regionFile(fqdn, regions[0], module, name))
	if errors.Is(err, gitwrite.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// ProjectAttempts is how many times Project reads, rebuilds and commits when its commit meets a conflict or its
// Reader answers differently after the commit.
const ProjectAttempts = 3

// errNotRendered marks a Contexts document the chart refuses (CheckDocument): it is never written.
var errNotRendered = errors.New("the chart refuses the Contexts document")

// built is what the projection would write: the regions by name and, per module, its placement, the document
// with org's section placed, every region's compare-and-swap value of the document read and whether the first
// region holds no InstanceFile; and the Contexts admit left out.
type built struct {
	regions []string
	docs    []builtDoc
	left    []Refused
}

type builtDoc struct {
	p          capability.Placement
	doc        contextsDoc
	shas       []string // the blob of the document of each region, in the order of regions; AbsentSHA for none
	noInstance bool
	tooOld     bool // the instance's chart writes no binding of a backup (keepsBackups)
}

// readDocs is the first read of the projection, of the write (projectOnce) and of its dry run (DryProject): of
// every placement's module, one per module by name, the document of every region with its blob (the document
// itself as the first region by name holds it) and whether the first region holds no InstanceFile. It writes
// nothing.
func readDocs(ctx context.Context, w gitwrite.Writer, fqdn string, placements []capability.Placement) (built, error) {
	var b built
	regions, err := compliance.Regions(ctx, w, fqdn)
	if err != nil {
		return built{}, err
	}
	if len(regions) == 0 {
		return built{}, fmt.Errorf("%w: the fleet repository has no region folder of %s", gitwrite.ErrInvalid, fqdn)
	}
	sort.Strings(regions)
	b.regions = regions
	ps := append([]capability.Placement(nil), placements...)
	sort.Slice(ps, func(i, j int) bool { return ps[i].Module < ps[j].Module })
	for i, p := range ps {
		if i > 0 && ps[i-1].Module == p.Module {
			continue
		}
		if !p.Shared() || p.Module == "" || p.SharedInstance == "" {
			return built{}, fmt.Errorf("%w: %s has no shared instance in a module", gitwrite.ErrInvalid, p.Blueprint)
		}
		scope := gitwrite.RegionPlatform(fqdn, []string{p.Module}, regions)
		bd := builtDoc{p: p, doc: contextsDoc{sections: map[string]interface{}{}}, shas: make([]string, len(regions))}
		for r, region := range regions {
			raw, sha, err := w.Read(ctx, scope, compliance.FleetRepo, regionFile(fqdn, region, p.Module, ContextsFile))
			switch {
			case errors.Is(err, gitwrite.ErrNotFound):
				bd.shas[r] = gitwrite.AbsentSHA
				continue
			case err != nil:
				return built{}, err
			}
			bd.shas[r] = sha
			if r == 0 {
				if bd.doc, err = readContexts(raw); err != nil {
					return built{}, fmt.Errorf("%s of region %s: %w", ContextsFile, region, err)
				}
			}
		}
		if p.InstanceInModule {
			raw, _, err := w.Read(ctx, scope, compliance.FleetRepo, regionFile(fqdn, regions[0], p.Module, InstanceFile))
			switch {
			case errors.Is(err, gitwrite.ErrNotFound):
				bd.noInstance = true
			case err != nil:
				return built{}, err
			default:
				bd.tooOld = !keepsBackups(raw)
			}
		}
		b.docs = append(b.docs, bd)
	}
	return b, nil
}

// place admits and places org's section of the trusted bindings bs in every document read and checks the whole
// document with the chart's rules (CheckDocument: a document the chart refuses answers errNotRendered and
// gitwrite.ErrInvalid). st is the state bs was read with: it decides what an empty section becomes (Project). It
// writes nothing.
func (b *built) place(org string, st OrgState, bs []SharedBinding) error {
	for i := range b.docs {
		bd := &b.docs[i]
		held, _ := bd.doc.sections[org].(map[string]interface{})
		in := bs
		if st.Alive {
			in = standing(bd.p, org, held, st.ID, st.dry, in)
		}
		if bd.tooOld {
			var old []Refused
			in, old = withoutBackups(bd.p, in)
			b.left = append(b.left, old...)
		}
		in, left := admit(bd.p, bd.doc, org, in)
		b.left = append(b.left, left...)
		switch sec := Section(in, bd.p.Blueprint); {
		case len(sec) > 0:
			bd.doc.sections[org] = sec
		case st.Removed:
			bd.doc.sections[org] = map[string]interface{}{}
		case st.Alive || len(held) > 0:
			delete(bd.doc.sections, org)
		}
		if err := CheckDocument(bd.p.Blueprint, bd.p.Namespace, nil, bd.doc.sections); err != nil {
			return fmt.Errorf("%w: %w: the Contexts document of %s would not render, so it is not written: %v", gitwrite.ErrInvalid, errNotRendered, bd.p.Module, err)
		}
	}
	return nil
}

// DryProject is Project run dry: with readDocs and place, the functions Project writes with, it answers by module
// the document each region would hold after the projection of apps (Organization org's repository as it would be)
// the Contexts it would leave out for want of room (left) and those Trusted refuses (refused). It writes nothing.
// A document the chart refuses answers errNotRendered.
func DryProject(ctx context.Context, w gitwrite.Writer, fqdn, org string, placements []capability.Placement, apps []*unstructured.Unstructured) (docs map[string]map[string]interface{}, left, refused []Refused, err error) {
	if len(placements) == 0 {
		return nil, nil, nil, nil
	}
	b, err := readDocs(ctx, w, fqdn, placements)
	if err != nil {
		return nil, nil, nil, err
	}
	bs, refused := Trusted(org, SharedBindings(apps))
	if err := b.place(org, OrgState{Alive: true, dry: true}, bs); err != nil {
		return nil, nil, nil, err
	}
	docs = map[string]map[string]interface{}{}
	for _, d := range b.docs {
		docs[d.p.Module] = d.doc.sections
	}
	return docs, b.left, refused, nil
}

// projectOnce is one attempt of Project: the documents and their blobs first (readDocs), then the Organization as
// read answers it now, then its section placed (none when it is not alive) and one commit of every region's copy,
// each conditional on that region's blob. It answers the state read answered, the Contexts Trusted refused and
// those admit left out.
func projectOnce(ctx context.Context, w gitwrite.Writer, fqdn, org string, placements []capability.Placement, versions map[string]string, read Reader, author gitwrite.Identity) (gitwrite.Result, OrgState, []Refused, []Refused, error) {
	b, err := readDocs(ctx, w, fqdn, placements)
	if err != nil {
		return gitwrite.Result{}, OrgState{}, nil, nil, err
	}
	st, err := read(ctx)
	if err != nil {
		return gitwrite.Result{}, OrgState{}, nil, nil, err
	}
	var bs []SharedBinding
	var refused []Refused
	if st.Alive {
		bs, refused = Trusted(org, st.bindings())
	}
	if err := b.place(org, st, bs); err != nil {
		return gitwrite.Result{}, st, nil, nil, err
	}
	changeID := gitwrite.NewChangeID()
	var modules []string
	byRegion := make([][]gitwrite.FileChange, len(b.regions))
	for _, bd := range b.docs {
		p, doc := bd.p, bd.doc
		modules = append(modules, p.Module)
		// JSON is YAML to Flux and Helm, and a reader without a YAML parser (the gate's checks) reads it as is.
		values, err := json.Marshal(map[string]interface{}{ContextsKey: doc.sections})
		if err != nil {
			return gitwrite.Result{}, st, nil, nil, err
		}
		id := changeID
		if string(values) == doc.values && doc.changeID != "" {
			id = doc.changeID
		}
		content, err := compliance.Serialize(contextsObject(p, string(values)), id)
		if err != nil {
			return gitwrite.Result{}, st, nil, nil, err
		}
		for r, region := range b.regions {
			byRegion[r] = append(byRegion[r], gitwrite.FileChange{Path: regionFile(fqdn, region, p.Module, ContextsFile), Op: gitwrite.OpUpsert, Content: content, IfMatch: bd.shas[r]})
		}
		if !p.InstanceInModule || !bd.noInstance || !st.Alive {
			continue
		}
		if versions[p.Blueprint] == "" {
			return gitwrite.Result{}, st, nil, nil, fmt.Errorf("%w: no chart version of %s for its shared instance", gitwrite.ErrInvalid, p.Blueprint)
		}
		hr, err := compliance.Serialize(InstanceRelease(p, versions[p.Blueprint]), changeID)
		if err != nil {
			return gitwrite.Result{}, st, nil, nil, err
		}
		for r, region := range b.regions {
			ifMatch := ""
			if r == 0 {
				ifMatch = gitwrite.AbsentSHA
			}
			byRegion[r] = append(byRegion[r], gitwrite.FileChange{Path: regionFile(fqdn, region, p.Module, InstanceFile), Op: gitwrite.OpUpsert, Content: hr, IfMatch: ifMatch})
		}
	}
	var files []gitwrite.FileChange
	for _, fs := range byRegion {
		files = append(files, fs...)
	}
	res, err := w.Commit(ctx, gitwrite.Change{
		Scope:    gitwrite.RegionPlatform(fqdn, modules, b.regions),
		Repo:     compliance.FleetRepo,
		Files:    files,
		Summary:  ProjectSummary,
		Author:   author,
		ChangeID: changeID,
		Via:      gitwrite.ViaAPI,
		Trailers: map[string]string{"Organization": org},
	})
	return res, st, refused, b.left, err
}

// InPlace reports whether every region's ContextsFile of module holds b's Context in Organization org's section
// under b's consumer namespace. A region without the file does not hold it.
func InPlace(ctx context.Context, w gitwrite.Writer, fqdn, org, module string, b SharedBinding) (bool, error) {
	regions, err := compliance.Regions(ctx, w, fqdn)
	if err != nil {
		return false, err
	}
	want, err := json.Marshal(b.Context)
	if err != nil {
		return false, err
	}
	scope := gitwrite.RegionPlatform(fqdn, []string{module}, regions)
	for _, region := range regions {
		raw, _, err := w.Read(ctx, scope, compliance.FleetRepo, regionFile(fqdn, region, module, ContextsFile))
		if errors.Is(err, gitwrite.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		doc, err := readContexts(raw)
		if err != nil {
			return false, fmt.Errorf("%s of region %s: %w", ContextsFile, region, err)
		}
		sec, _ := doc.sections[org].(map[string]interface{})
		list, _ := sec[b.Namespace].([]interface{})
		found := false
		for _, c := range list {
			if got, err := json.Marshal(c); err == nil && string(got) == string(want) {
				found = true
				break
			}
		}
		if !found {
			return false, nil
		}
	}
	return true, nil
}

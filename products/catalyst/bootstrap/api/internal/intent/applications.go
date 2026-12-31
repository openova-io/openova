package intent

// Batch A (CTL-162): the Application routes commit the Application files of
// an Organization to its repository <org>/catalyst-tenant, at
// intent/applications/<name>.yaml (contract C4, 4.2.2), and Flux applies
// them. This file holds the three writes of those routes, the read of a file
// as committed, the adoption of the Applications that exist before the routes
// moved, the check of spec.parameters against the Blueprint's configSchema,
// and the answers of convention 4.5.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

const (
	// TenantRepoName is the repository of an Organization's intent.
	TenantRepoName = "catalyst-tenant"
	// ApplicationsDir holds one file per Application of the Organization.
	ApplicationsDir = "intent/applications"
	// BootstrapOwnedLabel marks an Application a platform chart seeds. Its
	// chart writes it; its placement is in Git (platform.go); adoption skips it.
	BootstrapOwnedLabel = "apps.openova.io/bootstrap-owned"
	// SpineLabel marks a spine Application the platform writes in namespace
	// catalyst (post_handover_spine_apps.go); it is not an Organization's.
	SpineLabel = "catalyst.openova.io/spine"
	// updateRetries is how often Update retries a conflict when the caller
	// gave no If-Match.
	updateRetries = 3
)

var (
	// ErrNotConfigured: the route has no dependencies of this package.
	ErrNotConfigured = errors.New("intent: the Application routes have no commit library or informer cache")
	// ErrNotReady: the Applications of the Organization are not adopted yet;
	// the routes answer 503 intent-not-ready.
	ErrNotReady = errors.New("intent: the existing Applications of the Organization are not adopted yet")
	// ErrBlueprintSchema: the Blueprint's configSchema does not compile.
	ErrBlueprintSchema = errors.New("intent: the Blueprint's configSchema is malformed")
	// ErrExists: a create names an Application that runs in the Organization
	// and has no file (chart-seeded, or held by a finalizer); 409.
	ErrExists = errors.New("intent: an Application of that name runs in the Organization and has no file")
)

// DepsFunc gives a request with context ctx the dependencies of Organization
// org; cmd/api adopts org within that request when it is not adopted yet.
type DepsFunc func(ctx context.Context, org string) (Deps, error)

// Ready returns the dependencies deps gives for Organization org under the
// request's ctx. A nil deps, or one that fails, is ErrNotConfigured;
// ErrNotReady is passed on as it is. Each named live Application that has no
// file (one created outside adoption) is then adopted in the same way, and
// Ready waits until Flux has applied its file, so the PUT or DELETE that
// names it acts on that file; not applied within SyncWait is ErrNotReady.
func Ready(ctx context.Context, deps DepsFunc, org string, named ...*unstructured.Unstructured) (Deps, error) {
	if deps == nil {
		return Deps{}, ErrNotConfigured
	}
	d, err := deps(ctx, org)
	switch {
	case errors.Is(err, ErrNotReady):
		return Deps{}, err
	case err != nil:
		return Deps{}, fmt.Errorf("%w: %v", ErrNotConfigured, err)
	case d.Git == nil || d.Cache == nil:
		return Deps{}, ErrNotConfigured
	}
	if len(named) > 0 {
		if _, err := adopt(ctx, d, org, named, true); err != nil {
			return Deps{}, err
		}
	}
	return d, nil
}

// PlatformOwned reports whether obj is the platform's own Application, not an
// Organization's intent: one a chart seeds (BootstrapOwnedLabel), or a spine
// Application (SpineLabel, spec.bootstrap). Adoption leaves it out. The update
// route commits the placement of a chart-seeded one (EditPlacement), whose
// deletion is refused (RefuseChartSeededDelete); a spine one is a file of the
// fleet repository (UpdatePlatformApplication, DeletePlatformApplication).
func PlatformOwned(obj *unstructured.Unstructured) bool {
	boot, _, _ := unstructured.NestedBool(obj.Object, "spec", "bootstrap")
	return obj.GetLabels()[BootstrapOwnedLabel] == "true" || obj.GetLabels()[SpineLabel] == "true" || boot
}

// TenantRepo is the repository of Organization org.
func TenantRepo(org string) gitwrite.Repo {
	return gitwrite.Repo{Owner: org, Name: TenantRepoName}
}

// ApplicationPath is the file of Application name.
func ApplicationPath(name string) string {
	return ApplicationsDir + "/" + name + ".yaml"
}

// RetiringApplications are the Applications a retired product made at
// sign-up: the per-Organization gateway (newapi) and the proxy shell
// (openclaw). They are never written again and still known: an uninstall
// is accepted, an install is refused with RetiredSentence, and the adopt pass
// (AdoptApplications) deletes their files. The Organization controller keeps
// their pods in the platform scope while they exist (gitops platform_scope.go,
// retiring).
var RetiringApplications = []string{"newapi", "openclaw"}

// RetiredSentence is the answer to an install of a retired product.
const RetiredSentence = "this product is retired: the model plane of the Sovereign replaces it"

// IsRetiring reports whether name is one of RetiringApplications.
func IsRetiring(name string) bool {
	for _, r := range RetiringApplications {
		if r == name {
			return true
		}
	}
	return false
}

func applicationPathOf(obj *unstructured.Unstructured) string {
	return ApplicationPath(obj.GetName())
}

// Author is the commit author of a change a person asked for; the zero value,
// the robot, when email is "".
func Author(email string) gitwrite.Identity {
	email = strings.TrimSpace(email)
	return gitwrite.Identity{Name: email, Email: email}
}

// summary is the first line of a commit message, at most 72 characters.
func summary(verb, name string) string {
	s := verb + " Application " + name
	if len(s) > 72 {
		s = s[:72]
	}
	return s
}

// ApplicationEdit is a change a create or an update makes to the file of an existing
// Application of the same Organization: a reused backing instance takes the
// new Application's Context. Mutate is applied to the file as Git holds it,
// never to the live object, and the file's blob is the precondition of the
// commit, so an edit committed but not applied yet stays.
type ApplicationEdit struct {
	Name   string
	Mutate func(*unstructured.Unstructured) error
}

// CreateApplications commits objs, an Application and the backing
// Applications it creates, and the edits of the instances it reuses, to the
// repository of org in ONE commit. The first must have no file (a
// *gitwrite.ConflictError) and no live object without a file (ErrExists); a
// later one that has a file or runs is kept as it is. Every file is checked against
// its schema and its Blueprint's configSchema before the commit, so a refusal
// commits nothing; a Context that names a binding path another Context of the
// tree names is ErrPathTaken. A file that moved before the commit (not the
// first) is read again with the mark, up to three times.
func CreateApplications(ctx context.Context, d Deps, org string, objs []*unstructured.Unstructured, author gitwrite.Identity, via gitwrite.Via, edits ...ApplicationEdit) (Outcome, error) {
	for try := 0; ; try++ {
		m, err := ReadMark(ctx, d, org)
		if err != nil {
			return Outcome{}, err
		}
		out, err := CreateApplicationsAt(ctx, d, m, objs, author, via, edits...)
		if errors.Is(err, ErrMarkMoved) && try < updateRetries {
			continue
		}
		return out, err
	}
}

// Mark is the mark of an Organization (EpochsPath) as one read returned it:
// the epochs a dry run gives the pending binding paths and the blob a commit
// made on what that dry run checked is conditional on.
type Mark struct {
	ep    *epochs
	orgID string // the Organization's identity, put on every new Application file
}

// ReadMark reads the mark of org and the Organization's identity.
func ReadMark(ctx context.Context, d Deps, org string) (*Mark, error) {
	ep, err := readEpochs(ctx, d, org)
	if err != nil {
		return nil, err
	}
	id, err := organizationIDOf(ctx, d, org)
	if err != nil {
		return nil, err
	}
	return &Mark{ep: ep, orgID: id}, nil
}

// AsCommitted is obj as a commit made on this mark writes it: each pending
// binding path takes the epoch CreateApplicationsAt on the same mark gives it, and
// obj carries the Organization's identity.
func (m *Mark) AsCommitted(obj *unstructured.Unstructured) *unstructured.Unstructured {
	return withOrganizationID(&unstructured.Unstructured{Object: m.ep.assign(obj.Object).(map[string]interface{})}, m.orgID)
}

// ErrMarkMoved is a commit on a Mark that found the mark, or a file of the
// commit other than the new Application's, moved since the read: nothing is
// written, and what was checked on the Mark holds no more.
var ErrMarkMoved = errors.New("intent: the Organization's mark or a file of the commit moved since it was read; nothing is written")

// CreateApplicationsAt is CreateApplications on the mark m: the mark it
// commits is conditional on exactly the blob m was read at, and it does not
// read the mark again; a moved mark or file is ErrMarkMoved, with nothing
// written, and a file at the new Application's path is the raw conflict.
func CreateApplicationsAt(ctx context.Context, d Deps, m *Mark, objs []*unstructured.Unstructured, author gitwrite.Identity, via gitwrite.Via, edits ...ApplicationEdit) (Outcome, error) {
	if d.Git == nil || d.Cache == nil || m == nil || len(objs) == 0 || objs[0] == nil {
		return Outcome{}, fmt.Errorf("%w: CreateApplicationsAt needs Git, Cache, a mark and an object", ErrInvalid)
	}
	org, name := m.ep.org, objs[0].GetName()
	if d.Cache.Get(d.ClusterID, "application", org, name) != nil {
		if _, _, err := d.Git.Read(ctx, gitwrite.OrgIntent(org), TenantRepo(org), ApplicationPath(name)); errors.Is(err, gitwrite.ErrNotFound) {
			return Outcome{}, fmt.Errorf("%w: Application %s/%s", ErrExists, org, name)
		}
	}
	files, mark, err := createFiles(ctx, d, m, objs, edits)
	if err != nil {
		return Outcome{}, err
	}
	var extra []gitwrite.FileChange
	if mark != nil {
		extra = append(extra, *mark)
	}
	out, err := commitFiles(ctx, d, org, files, summary("Create", name), author, via, true, extra...)
	var conflict *gitwrite.ConflictError
	if errors.As(err, &conflict) && conflict.Path != ApplicationPath(name) {
		return out, fmt.Errorf("%w: %w", ErrMarkMoved, err)
	}
	return out, err
}

// stamped is a copy of obj as commitFiles writes it in the change changeID: with the label of Flux and the
// change-id annotation.
func stamped(obj *unstructured.Unstructured, changeID string) *unstructured.Unstructured {
	obj = obj.DeepCopy()
	labels, ann := obj.GetLabels(), obj.GetAnnotations()
	if labels == nil {
		labels = map[string]string{}
	}
	if ann == nil {
		ann = map[string]string{}
	}
	labels[ManagedByLabel], ann[ChangeIDAnnotation] = ManagedByValue, changeID
	obj.SetLabels(labels)
	obj.SetAnnotations(ann)
	return obj
}

// SameRecord is whether stored, an Application file as Git holds it (Applications), is the record a create of obj
// writes. The two values a write mints take what stored holds: each pending binding path the epoch the first commit
// gave it, and the instance id the create mints (spec.instanceId, wherever obj carries it) the one of stored; the
// caller sets neither, nor the Organization's identity, which is compared by AddConsumer. Both records are then stamped as one change stamps a file (stamped) and put in the canonical
// form of a file (Serialize). The whole record is compared, every field, so a field the record gains later is
// compared without a list that names it. A virtual machine (d's cache tells one) takes the resolved image stored holds,
// as the writer keeps it.
func SameRecord(d Deps, stored, obj *unstructured.Unstructured) bool {
	if stored == nil || obj == nil {
		return false
	}
	given := map[string]string{}
	minted, _, _ := unstructured.NestedString(obj.Object, "spec", "instanceId")
	if kept, _, _ := unstructured.NestedString(stored.Object, "spec", "instanceId"); minted != "" && kept != "" {
		given[minted] = kept
	}
	resolved, ok := asStored(obj.Object, stored.Object, given).(map[string]interface{})
	if !ok {
		return false
	}
	if isVirtualMachine(d, obj) {
		sameResolvedImage(resolved, stored.Object)
	}
	a, err := Serialize(stamped(stored, ""))
	if err != nil {
		return false
	}
	b, err := Serialize(withOrganizationID(stamped(&unstructured.Unstructured{Object: resolved}, ""), OrganizationID(stored)))
	return err == nil && bytes.Equal(a, b)
}

// asStored returns a copy of v in which a pending binding path takes the path stored holds at the same place when
// that path is the pending one with an epoch, as assign writes it; the same pending path always takes the same
// path. A string given already names (the minted instance id) takes its value everywhere. Any other value is kept,
// so a record that differs from stored stays different.
func asStored(v, stored interface{}, given map[string]string) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		s, _ := stored.(map[string]interface{})
		m := make(map[string]interface{}, len(t))
		for k, x := range t {
			m[k] = asStored(x, s[k], given)
		}
		return m
	case []interface{}:
		s, _ := stored.([]interface{})
		out := make([]interface{}, len(t))
		for i, x := range t {
			var at interface{}
			if i < len(s) {
				at = s[i]
			}
			out[i] = asStored(x, at, given)
		}
		return out
	case string:
		if p, seen := given[t]; seen {
			return p
		}
		capability, pending := pendingCapability(t)
		if !pending {
			return t
		}
		s, _ := stored.(string)
		n, ok := pathEpoch(s)
		if !ok || s != strings.TrimSuffix(t, PendingEpoch(capability))+"e"+strconv.Itoa(n) {
			return t
		}
		given[t] = s
		return s
	}
	return v
}

// Present is the answer of a create that found the Application it would
// have written already committed: nothing new is written, and the state is
// the one the first create's answer would carry now.
func Present(d Deps, org string, obj *unstructured.Unstructured) Outcome {
	name := obj.GetName()
	return withState(Outcome{Noop: true, Applied: d.Cache.Get(d.ClusterID, "application", org, name) != nil,
		Targets: []Target{{APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(), Namespace: org, Name: name, Path: ApplicationPath(name), Op: gitwrite.OpUpsert}}})
}

// createFiles reads and checks the files of a create: each new Application
// that has no file yet, with AbsentSHA, and each edited file, with its blob.
// Every pending binding path of them takes its epoch from the mark m, read
// by the caller, and every new file its identity; the raised mark, conditional
// on m's blob, is returned to be committed with them.
func createFiles(ctx context.Context, d Deps, m *Mark, objs []*unstructured.Unstructured, edits []ApplicationEdit) ([]appFile, *gitwrite.FileChange, error) {
	ep := m.ep
	org := ep.org
	var files []appFile
	for i, o := range objs {
		if o == nil {
			return nil, nil, fmt.Errorf("%w: a nil Application", ErrInvalid)
		}
		if i > 0 {
			_, _, err := d.Git.Read(ctx, gitwrite.OrgIntent(org), TenantRepo(org), ApplicationPath(o.GetName()))
			if err == nil || (errors.Is(err, gitwrite.ErrNotFound) && d.Cache.Get(d.ClusterID, "application", org, o.GetName()) != nil) {
				continue
			}
			if !errors.Is(err, gitwrite.ErrNotFound) {
				return nil, nil, err
			}
		}
		o = m.AsCommitted(o)
		if err := resolveMachine(ctx, d, o, nil); err != nil {
			return nil, nil, err
		}
		if err := check(d, o); err != nil {
			return nil, nil, err
		}
		files = append(files, appFile{o, gitwrite.AbsentSHA})
	}
	for _, e := range edits {
		if e.Mutate == nil {
			return nil, nil, fmt.Errorf("%w: the edit of Application %s has no Mutate", ErrInvalid, e.Name)
		}
		mutate := e.Mutate
		obj, sha, err := editFile(ctx, d, org, e.Name, func(u *unstructured.Unstructured) error {
			if err := mutate(u); err != nil {
				return err
			}
			u.Object = ep.assign(u.Object).(map[string]interface{})
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
		files = append(files, appFile{obj, sha})
	}
	written := make([]*unstructured.Unstructured, 0, len(files))
	for _, f := range files {
		written = append(written, f.obj)
	}
	mark, err := ep.guard(written)
	if err != nil {
		return nil, nil, err
	}
	return files, mark, nil
}

// appFile is one Application file of a commit and its precondition.
type appFile struct {
	obj     *unstructured.Unstructured
	ifMatch string
}

// commitFiles commits files to the repository of org in one commit, each with
// its own precondition, the label of Flux and the change-id annotation. With
// wait it waits up to SyncWait until the cache shows each carrying the change.
// extra are files of the same commit that Flux never applies (EpochsPath).
func commitFiles(ctx context.Context, d Deps, org string, files []appFile, msg string, author gitwrite.Identity, via gitwrite.Via, wait bool, extra ...gitwrite.FileChange) (Outcome, error) {
	out := Outcome{ChangeID: gitwrite.NewChangeID()}
	change := gitwrite.Change{Scope: gitwrite.OrgIntent(org), Repo: TenantRepo(org), Summary: msg, Author: author, ChangeID: out.ChangeID, Via: via}
	var ws []waitTarget
	for _, f := range files {
		obj := stamped(f.obj, out.ChangeID)
		b, err := Serialize(obj)
		if err != nil {
			return Outcome{}, err
		}
		path := ApplicationPath(obj.GetName())
		change.Files = append(change.Files, gitwrite.FileChange{Path: path, Op: gitwrite.OpUpsert, Content: b, IfMatch: f.ifMatch})
		out.Targets = append(out.Targets, Target{APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(), Namespace: obj.GetNamespace(), Name: obj.GetName(), Path: path, Op: gitwrite.OpUpsert})
		ws = append(ws, waitTarget{kind: "application", namespace: obj.GetNamespace(), name: obj.GetName(), wantID: out.ChangeID})
	}
	change.Files = append(change.Files, extra...)
	res, err := d.Git.Commit(ctx, change)
	if err != nil {
		return Outcome{}, err
	}
	out.Commit, out.Noop = res.Commit, !res.Committed
	if len(res.Files) > 0 {
		out.ETag = res.Files[0].BlobSHA
	}
	if wait {
		out.Applied = await(ctx, d, ws)
	}
	return withState(out), nil
}

// UpdateApplication reads the file of Application name, applies mutate to it, checks it
// and commits it. With ifMatch the file must have that blob SHA; without it a
// conflict is retried up to three times, each time on the file read again. A
// missing file is gitwrite.ErrNotFound; a Context that names a binding path
// another Context of the tree names is ErrPathTaken. Each try reads the mark
// (EpochsPath) and the tree first and the file after them; an update that
// writes, changes or drops a Context is checked on that tree and commits the
// mark with the file, under the mark's blob, so a writer that committed a
// Context after the read makes the commit conflict on the mark: that conflict
// is retried, and the check runs again on the fresh tree, whether or not
// ifMatch was given. A mark that cannot be read refuses only an update that
// touches a Context.
//
// Each edit changes the file of another Application of the Organization in the
// same commit (a binding that moves is written on both sides), under the blob
// it was read with; a conflict on such a file is retried like one on the mark.
// A pending binding path (PendingPath) gets the same epoch in all files.
func UpdateApplication(ctx context.Context, d Deps, org, name, ifMatch string, mutate func(*unstructured.Unstructured) error, author gitwrite.Identity, via gitwrite.Via, edits ...ApplicationEdit) (Outcome, error) {
	if d.Git == nil || d.Cache == nil || mutate == nil {
		return Outcome{}, fmt.Errorf("%w: UpdateApplication needs Git, Cache and mutate", ErrInvalid)
	}
	edited := map[string]bool{EpochsPath: true}
	for _, e := range edits {
		if e.Mutate == nil {
			return Outcome{}, fmt.Errorf("%w: the edit of Application %s has no Mutate", ErrInvalid, e.Name)
		}
		edited[ApplicationPath(e.Name)] = true
	}
	scope, repo := gitwrite.OrgIntent(org), TenantRepo(org)
	for try := 0; ; try++ {
		ep, readErr := readEpochs(ctx, d, org)
		if len(edits) > 0 && readErr != nil {
			return Outcome{}, readErr
		}
		var before []pathUse
		obj, sha, err := editFile(ctx, d, org, name, func(u *unstructured.Unstructured) error {
			before = contextPaths(u)
			if err := mutate(u); err != nil || len(edits) == 0 {
				return err
			}
			u.Object = ep.assign(u.Object).(map[string]interface{})
			return nil
		})
		if err != nil {
			return Outcome{}, err
		}
		want := ifMatch
		if want == "" {
			want = sha
		}
		files, objs := []appFile{{obj, want}}, []*unstructured.Unstructured{obj}
		for _, e := range edits {
			other, blob, err := editFile(ctx, d, org, e.Name, func(u *unstructured.Unstructured) error {
				if err := e.Mutate(u); err != nil {
					return err
				}
				u.Object = ep.assign(u.Object).(map[string]interface{})
				return nil
			})
			if err != nil {
				return Outcome{}, err
			}
			files, objs = append(files, appFile{other, blob}), append(objs, other)
		}
		var mark *gitwrite.FileChange
		if len(edits) > 0 || len(before) > 0 || len(contextPaths(obj)) > 0 {
			if readErr != nil {
				return Outcome{}, readErr
			}
			if mark, err = ep.guard(objs); err != nil {
				return Outcome{}, err
			}
		}
		var out Outcome
		if mark == nil && len(edits) > 0 {
			out, err = commitFiles(ctx, d, org, files, summary("Update", name), author, via, true)
		} else if mark == nil {
			out, err = Submit(ctx, d, scope, repo, []*unstructured.Unstructured{obj}, nil, applicationPathOf, summary("Update", name), author, via, want, nil)
		} else {
			markFile := *mark
			out, err = commitFiles(ctx, d, org, files, summary("Update", name), author, via, true, markFile)
		}
		var conflict *gitwrite.ConflictError
		if gitwrite.IsConflict(err) && (ifMatch == "" || (errors.As(err, &conflict) && edited[conflict.Path])) && try < updateRetries {
			continue
		}
		return out, err
	}
}

// editFile reads the file of Application name of Organization org, applies
// mutate to it and checks it; it returns the object and the file's blob SHA.
func editFile(ctx context.Context, d Deps, org, name string, mutate func(*unstructured.Unstructured) error) (*unstructured.Unstructured, string, error) {
	obj, sha, err := ReadApplication(ctx, d, org, name)
	if err != nil {
		return nil, "", err
	}
	old := obj.DeepCopy()
	if err := mutate(obj); err != nil {
		return nil, "", err
	}
	if err := resolveMachine(ctx, d, obj, old); err != nil {
		return nil, "", err
	}
	if err := check(d, obj); err != nil {
		return nil, "", err
	}
	return obj, sha, nil
}

// ReadApplication reads the file of Application name of Organization org as
// Git holds it; it returns the object and the file's blob SHA, the If-Match
// of the next write of the file. gitwrite.ErrNotFound: the file is absent.
func ReadApplication(ctx context.Context, d Deps, org, name string) (*unstructured.Unstructured, string, error) {
	repo, path := TenantRepo(org), ApplicationPath(name)
	content, sha, err := d.Git.Read(ctx, gitwrite.OrgIntent(org), repo, path)
	if err != nil {
		return nil, "", err
	}
	obj, ok := parseFile(content)
	if !ok {
		return nil, "", fmt.Errorf("intent: %s of %s/%s holds no object", path, repo.Owner, repo.Name)
	}
	return obj, sha, nil
}

// WriteCommitted answers the committed read of Application name of
// Organization org (GET .../applications/{name}?committed=true): 200 with its
// kind, name, namespace and spec.parameters as its file in Git holds them, and
// the file's blob SHA as the ETag. The read is the file, never the cluster, so
// an edit made on it and sent with that ETag as If-Match cannot drop a change
// Flux has not applied yet. No Organization is 400 missing-namespace; an
// Application with no file is 404 application-not-found.
func WriteCommitted(ctx context.Context, w http.ResponseWriter, deps DepsFunc, org, name string) {
	if org == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing-namespace", "message": "the committed read names the Organization with ?namespace="})
		return
	}
	d, err := Ready(ctx, deps, org)
	var obj *unstructured.Unstructured
	sha := ""
	if err == nil {
		obj, sha, err = ReadApplication(ctx, d, org, name)
	}
	if errors.Is(err, gitwrite.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "application-not-found", "message": fmt.Sprintf("Application %s of %s has no file in Git", name, org)})
		return
	}
	if err != nil {
		WriteRefusal(w, err)
		return
	}
	w.Header().Set("ETag", `"`+sha+`"`)
	writeJSON(w, http.StatusOK, map[string]any{"kind": "Application", "name": name, "namespace": org, "parameters": parametersOf(obj)})
}

// parametersOf is obj's spec.parameters; an empty map when it has none.
func parametersOf(obj *unstructured.Unstructured) map[string]any {
	if p, ok, _ := unstructured.NestedMap(obj.Object, "spec", "parameters"); ok && p != nil {
		return p
	}
	return map[string]any{}
}

// DeleteApplication deletes the file of Application name in namespace org.
// The deletion is applied once the cache shows the object gone or marked for
// deletion: the application-controller's finalizer holds it while it
// uninstalls, longer than SyncWait.
func DeleteApplication(ctx context.Context, d Deps, org, name string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	target := Target{APIVersion: "apps.openova.io/v1", Kind: "Application", Namespace: org, Name: name, Path: ApplicationPath(name)}
	d.Cache = deleting{d.Cache}
	return Submit(ctx, d, gitwrite.OrgIntent(org), TenantRepo(org), nil, []Target{target}, nil, summary("Delete", name), author, via, "", nil)
}

// deleting is a cache in which an object marked for deletion is gone.
type deleting struct{ ObjectCache }

func (c deleting) Get(clusterID, kind, namespace, name string) *unstructured.Unstructured {
	if o := c.ObjectCache.Get(clusterID, kind, namespace, name); o != nil && o.GetDeletionTimestamp() == nil {
		return o
	}
	return nil
}

// AdoptApplications records what is live: it writes the file of every live
// Application of Organization org in its namespace that has none, is not
// PlatformOwned and is not marked for deletion, in one commit with the summary
// "Adopt existing Applications", by the controller. It judges nothing: an
// Application whose spec fails its schema is adopted as it runs (the schema
// judges changes). A file holds apiVersion, kind, name, namespace, labels,
// annotations and spec; never status, finalizers or deletionTimestamp. An
// object marked for deletion had its file deleted and a finalizer holds it
// while it uninstalls: a file would bring it back. For the same reason an
// Organization marked for deletion adopts nothing. An adopted file takes the
// Organization's identity where it has none. It does not wait for Flux.
// The file of a retired Application (RetiringApplications) is deleted in the
// same commit, "Remove the retired Applications" when there is nothing to
// adopt, and a live one is never adopted: this pass, run for every
// Organization at every catalyst-api start, is the one writer that removes
// them. Nothing to adopt and no retired file commits nothing. An Organization
// without its repository is gitwrite.ErrNotFound.
func AdoptApplications(ctx context.Context, d Deps, org string, live []*unstructured.Unstructured) ([]string, error) {
	return adopt(ctx, d, org, live, false)
}

// adopt is AdoptApplications; with wait it waits up to SyncWait until the
// cache shows the adopted files applied, and is ErrNotReady when they are not.
func adopt(ctx context.Context, d Deps, org string, live []*unstructured.Unstructured, wait bool) ([]string, error) {
	if d.Git == nil || d.Cache == nil {
		return nil, fmt.Errorf("%w: AdoptApplications needs Git and Cache", ErrInvalid)
	}
	entries, err := d.Git.List(ctx, gitwrite.OrgIntent(org), TenantRepo(org), ApplicationsDir)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{} // by repository path
	for _, e := range entries {
		have[e.Path] = true
	}
	var adopted []string
	var files []appFile
	// The retired Applications are removed as desired state: their files are
	// deleted in the same commit, Flux prunes what they made. Never adopted.
	var removals []gitwrite.FileChange
	for _, name := range RetiringApplications {
		if have[ApplicationPath(name)] {
			removals = append(removals, gitwrite.FileChange{Path: ApplicationPath(name), Op: gitwrite.OpDelete})
		}
	}
	if o := d.Cache.Get(d.ClusterID, "organization", "", org); o != nil && o.GetDeletionTimestamp() != nil {
		live = nil
	}
	for _, o := range live {
		if o == nil || o.GetNamespace() != org || PlatformOwned(o) || o.GetDeletionTimestamp() != nil || have[ApplicationPath(o.GetName())] || IsRetiring(o.GetName()) {
			continue
		}
		f := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": o.GetAPIVersion(), "kind": o.GetKind(), "spec": o.Object["spec"]}}
		f.SetName(o.GetName())
		f.SetNamespace(org)
		f.SetLabels(o.GetLabels())
		ann := o.GetAnnotations()
		delete(ann, "kubectl.kubernetes.io/last-applied-configuration")
		f.SetAnnotations(ann)
		files = append(files, appFile{f, gitwrite.AbsentSHA})
		adopted = append(adopted, o.GetName())
	}
	if len(files) == 0 && len(removals) == 0 {
		return nil, nil
	}
	msg := "Adopt existing Applications"
	if len(files) == 0 {
		msg = "Remove the retired Applications"
	}
	if len(files) > 0 {
		id, err := organizationIDOf(ctx, d, org)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if OrganizationID(f.obj) == "" {
				withOrganizationID(f.obj, id)
			}
		}
	}
	// Adopted files that name a Context are checked on the tree read after the mark, and the mark is committed
	// with them: a path another Context names is ErrPathTaken and nothing is adopted; a conflict on the mark is
	// read and checked again.
	objs := make([]*unstructured.Unstructured, 0, len(files))
	contexts := false
	for _, f := range files {
		objs = append(objs, f.obj)
		contexts = contexts || len(contextPaths(f.obj)) > 0
	}
	var out Outcome
	for try := 0; ; try++ {
		extra := append([]gitwrite.FileChange(nil), removals...)
		if contexts {
			ep, err := readEpochs(ctx, d, org)
			if err != nil {
				return nil, err
			}
			mark, err := ep.guard(objs)
			if err != nil {
				return nil, err
			}
			if mark != nil {
				extra = append(extra, *mark)
			}
		}
		out, err = commitFiles(ctx, d, org, files, msg, gitwrite.Identity{}, gitwrite.ViaController, wait, extra...)
		var conflict *gitwrite.ConflictError
		if errors.As(err, &conflict) && conflict.Path == EpochsPath && try < updateRetries {
			continue
		}
		break
	}
	if err != nil {
		return nil, err
	}
	if wait && !out.Applied {
		return adopted, fmt.Errorf("%w: the adoption of %s is committed and not applied yet", ErrNotReady, strings.Join(adopted, ", "))
	}
	return adopted, nil
}

// check checks obj against its schema and its Blueprint's configSchema.
func check(d Deps, obj *unstructured.Unstructured) error {
	if errs := Validate(obj); len(errs) > 0 {
		return &SchemaError{Kind: obj.GetKind(), Name: obj.GetName(), Errors: errs}
	}
	return CheckParameters(d, obj)
}

// CheckParameters checks spec.parameters of Application obj against the
// configSchema of its Blueprint in the cache, as the application-controller
// does before it renders. A Blueprint the cache does not hold refuses the
// object. A refusal is a *SchemaError; a schema that does not compile is
// ErrBlueprintSchema.
func CheckParameters(d Deps, obj *unstructured.Unstructured) error {
	name, _, _ := unstructured.NestedString(obj.Object, "spec", "blueprintRef", "name")
	bp := d.Cache.Get(d.ClusterID, "blueprint", "", name)
	if bp == nil {
		return &SchemaError{Kind: obj.GetKind(), Name: obj.GetName(), Errors: field.ErrorList{
			field.NotFound(field.NewPath("spec", "blueprintRef", "name"), name)}}
	}
	schema, _, _ := unstructured.NestedMap(bp.Object, "spec", "configSchema")
	params, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
	rep, err := validate.Parameters(schema, params)
	if err != nil {
		return fmt.Errorf("%w: Blueprint %s: %v", ErrBlueprintSchema, name, err)
	}
	if rep.Valid {
		return nil
	}
	errs := field.ErrorList{}
	for _, e := range rep.Errors {
		pointer, reason, _ := strings.Cut(e, ": ")
		path := "spec.parameters" + strings.ReplaceAll(strings.TrimPrefix(pointer, "#"), "/", ".")
		errs = append(errs, &field.Error{Type: field.ErrorTypeInvalid, Field: path, Detail: reason})
	}
	return &SchemaError{Kind: obj.GetKind(), Name: obj.GetName(), Errors: errs}
}

// Refusal is the status and the body of convention 4.5 for an error of this
// package.
func Refusal(err error) (int, map[string]any) {
	var conflict *gitwrite.ConflictError
	var schema *SchemaError
	body := map[string]any{"message": err.Error()}
	status, code := http.StatusInternalServerError, "intent-failed"
	switch {
	case errors.Is(err, ErrNotReady):
		status, code = http.StatusServiceUnavailable, "intent-not-ready"
	case errors.Is(err, ErrNotConfigured):
		status, code = http.StatusServiceUnavailable, "intent-not-configured"
	case errors.Is(err, ErrExists):
		status, code = http.StatusConflict, "application-exists"
	case errors.Is(err, ErrPathTaken):
		status, code = http.StatusConflict, "binding-path-taken"
	case errors.Is(err, ErrDependencyAmbiguous):
		status, code = http.StatusConflict, "dependency-ambiguous"
	case errors.As(err, &conflict):
		status, code = http.StatusConflict, "conflict"
		body["currentRevision"] = conflict.Current
	case errors.As(err, &schema):
		status, code = http.StatusUnprocessableEntity, "schema-invalid"
		fields := make([]map[string]string, 0, len(schema.Errors))
		for _, e := range schema.Errors {
			fields = append(fields, map[string]string{"path": e.Field, "message": e.ErrorBody()})
		}
		body["fields"] = fields
	case errors.Is(err, gitwrite.ErrNotFound):
		status, code = http.StatusNotFound, "not-found"
	case errors.Is(err, gitwrite.ErrUnavailable):
		status, code = http.StatusServiceUnavailable, "git-unavailable"
	case errors.Is(err, ErrBlueprintSchema):
		status, code = http.StatusBadGateway, "blueprint-schema-malformed"
	case errors.Is(err, ErrMachineImages):
		status, code = http.StatusServiceUnavailable, "machine-images-unusable"
	case errors.Is(err, ErrCloudProfile):
		status, code = http.StatusServiceUnavailable, "cloud-profile-unreadable"
	}
	body["error"] = code
	return status, body
}

// WriteRefusal writes the answer Refusal gives for err; an err that has an answer of its own (a refusal of
// package binding) writes that.
func WriteRefusal(w http.ResponseWriter, err error) {
	var own interface {
		error
		Write(http.ResponseWriter)
	}
	if errors.As(err, &own) {
		own.Write(w)
		return
	}
	status, body := Refusal(err)
	writeJSON(w, status, body)
}

// Object is the object of o's first target as the cache holds it once o is
// applied; nil when o is not applied or the object is gone again.
func Object(d Deps, o Outcome) *unstructured.Unstructured {
	if o.State != "" || len(o.Targets) == 0 {
		return nil
	}
	t := o.Targets[0]
	return d.Cache.Get(d.ClusterID, cacheKind(t.Kind), t.Namespace, t.Name)
}

// Answer writes the answer of a change. With legacy, the route's own body,
// read from the object as the cluster holds it after the change: status and
// that body with changeId, commit and noop added. Without it, because the
// change is not applied yet: 202 with the body of convention 4.5. Both carry
// Catalyst-Change-Id and the ETag.
func Answer(w http.ResponseWriter, o Outcome, repo gitwrite.Repo, status int, legacy any) {
	answer(w, o, repo, status, legacy, nil)
}

// AnswerCommitted writes the 202 of a change that is not finished yet, with extra's fields beside those of Answer.
func AnswerCommitted(w http.ResponseWriter, o Outcome, repo gitwrite.Repo, extra map[string]any) {
	answer(w, o, repo, 0, nil, extra)
}

// AnswerUpdate writes the answer of an update of the file of an Application
// in repo: Answer, with legacy's body of the object as the cluster
// holds it once applied (200) and 202 before. committed is the object as the
// update committed it: both answers carry its spec.parameters under
// "parameters" beside the file's new blob as the ETag, so a screen keeps them
// as the base of its next edit and never reads the cluster for one.
func AnswerUpdate[T any](w http.ResponseWriter, d Deps, o Outcome, repo gitwrite.Repo, committed *unstructured.Unstructured, legacy func(*unstructured.Unstructured) T) {
	var body any // nil: not applied yet, 202
	if updated := Object(d, o); updated != nil {
		body = legacy(updated)
	}
	var extra map[string]any
	if committed != nil {
		extra = map[string]any{"parameters": parametersOf(committed)}
	}
	answer(w, o, repo, http.StatusOK, body, extra)
}

// answer is Answer with extra's fields set on the body last.
func answer(w http.ResponseWriter, o Outcome, repo gitwrite.Repo, status int, legacy any, extra map[string]any) {
	w.Header().Set("Catalyst-Change-Id", o.ChangeID)
	if o.ETag != "" {
		w.Header().Set("ETag", `"`+o.ETag+`"`)
	}
	body := map[string]any{}
	if legacy == nil {
		if o.State == "" {
			o.State = StateCommitted
		}
		targets := make([]map[string]string, 0, len(o.Targets))
		for _, t := range o.Targets {
			targets = append(targets, map[string]string{"apiVersion": t.APIVersion, "kind": t.Kind, "namespace": t.Namespace, "name": t.Name, "path": t.Path, "op": string(t.Op)})
		}
		status = http.StatusAccepted
		body = map[string]any{"changeId": o.ChangeID, "commit": o.Commit, "state": o.State, "repo": repo.Owner + "/" + repo.Name, "targets": targets}
	} else {
		if raw, err := json.Marshal(legacy); err == nil {
			_ = json.Unmarshal(raw, &body)
		}
		body["changeId"], body["commit"], body["noop"] = o.ChangeID, o.Commit, o.Noop
	}
	maps.Copy(body, extra)
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

package agentproject

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/application/admission"
	"github.com/openova-io/openova/core/controllers/pkg/databasenames"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
	"github.com/openova-io/openova/core/controllers/pkg/releasename"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/siblings"
)

// Lister is what the Gate needs of the cache of intent.Deps beside
// intent.ObjectCache. A cache without it, or one that cannot answer, refuses
// every change of a limited agent (503).
type Lister interface {
	// List returns the objects of one kind in namespace, or in every namespace
	// for "". A kind whose objects the cache has not read yet is an error,
	// never an empty answer.
	List(clusterID, kind, namespace string) ([]*unstructured.Unstructured, error)
	// Regions names the clusters of the other regions of clusterID's
	// installation that the cache reads. Each region's Flux applies its own
	// releases, so a release of another region is in none of clusterID's lists.
	Regions(clusterID string) []string
}

// workspaceName is the name of the agent workspace's ServiceAccount and of its
// other fixed objects, whatever its Application is called.
const workspaceName = "agenity"

// newName is the form of a name a limited agent may give: a letter first and
// short enough that no renderer puts a prefix before it or cuts it, so the
// name of every object of the Application begins with it.
var newName = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`)

// holding is a name that something outside the project has or can give to an
// object, and whose it is.
type holding struct{ name, of, what string }

// nameRefusal says why an agent of project may not write Application name of
// Organization org: the code and the text of the refusal, "" when it may.
// create is the Blueprint of a new Application, "" for a change of one of the
// project that stands.
//
// Charts name what they render after the Application or after its releases, in
// one namespace for the whole Organization, and Flux gives a release every live
// object of the name it renders. So a name that begins with another one and a
// dash can be the name of that one's object: `wiki-rtz-a` is the release of
// `wiki` in region A, `wiki-db` the database of a WordPress `wiki`. The names of
// the Application are its own, those of its releases and, when it stands, of
// its databases and of what its releases hold. Beside a name that is held
// outside the project neither may begin with the other and a dash. Held are:
//
//   - the name of an Application, in Git or live, and of its releases;
//   - every text in its parameters, which can name an object (instance.name);
//   - the databases its Blueprint declares (spec.manifests.databaseClusters):
//     every bp-temporal calls its database bp-temporal-pg;
//   - a release of any region, and every object of its inventory, also one of
//     another namespace that installs into the Organization's
//     (spec.targetNamespace);
//   - the agent workspace.
//
// What cannot be read counts as held: beside an Application whose objects are
// known neither by an inventory nor by the mark of its Blueprint
// (InstallableField), and beside an Application file that does not parse,
// nothing is written. The check runs on a change too, because
// a person may have given a name to something else since.
//
// Inside the project only a new release of a name that stands is refused: two
// files of one release end the delivery of the whole region. A Blueprint that
// does not declare spec.multiInstance has one Application in an Organization,
// whoever has it: admission.EvaluateCreate, the platform's own gate.
func nameRefusal(ctx context.Context, d intent.Deps, org, project, create, name string) (code, detail string, err error) {
	const refused = "name-refused"
	if create != "" && !newName.MatchString(name) {
		return refused, fmt.Sprintf("%q is not a name an agent may give: 1 to 40 small letters, digits and hyphens, a letter first and no hyphen last", name), nil
	}
	apps, releases, broken, err := running(ctx, d, org)
	if err != nil {
		return "", "", err
	}
	if create != "" && apps[name] != nil {
		// Not left to the route: it reads again, and one that is being removed
		// can be gone by then, with none of the checks below made.
		return "", "", fmt.Errorf("%w: Application %s/%s", intent.ErrExists, org, name)
	}
	unread := func(what, why string) (string, string, error) {
		return refused, fmt.Sprintf("the names of the objects of %s cannot be told now (%s), so each name counts as taken; ask again once it is installed, or ask a person", what, why), nil
	}

	if len(broken) > 0 {
		return unread("the Application file "+strings.Join(broken, ", "), "it does not parse")
	}

	mine := objectNames(name)
	held := []holding{{workspaceName, workspaceName, "the agent workspace"}}
	ours, told := map[string]bool{}, map[string]bool{}
	var existing []admission.ExistingApplication
	for _, other := range slices.Sorted(maps.Keys(apps)) {
		copies := apps[other]
		ours[other] = !slices.ContainsFunc(copies, func(app *unstructured.Unstructured) bool { return !belongs(app, project) })
		existing = append(existing, admission.ExistingApplication{Name: other, Blueprint: siblings.BlueprintOf(copies[0])})
		if ours[other] && other != name {
			if create != "" && slices.ContainsFunc(releasename.All(other), func(r string) bool { return slices.Contains(mine, r) }) {
				return refused, fmt.Sprintf("Applications %q and %q would have a release of the same name; choose another name", name, other), nil
			}
			continue
		}
		given, databases, why := givenNames(d, copies, releases)
		if why != "" {
			return unread(fmt.Sprintf("Application %q", other), why)
		}
		told[other] = true
		if other == name {
			mine = append(mine, databases...)
			continue
		}
		what := "an Application outside project " + project
		for _, n := range objectNames(other) {
			held = append(held, holding{n, other, what})
		}
		for _, n := range append(given, databases...) {
			held = append(held, holding{n, n, "a name of Application " + other + " outside project " + project})
		}
	}
	for _, release := range releases {
		ns, app, owned := regionfile.ApplicationOwner(release)
		owned = owned && ns == org
		names, whole := liveNames(release)
		switch {
		case owned && app == name && ours[app]:
			mine = append(mine, names...)
		case owned && ours[app]:
		case !whole && (!owned || !told[app]):
			return unread(fmt.Sprintf("release %q", release.GetName()), "it has no inventory")
		default:
			for _, n := range names {
				held = append(held, holding{n, n, "in a release outside project " + project})
			}
		}
	}
	for _, h := range held {
		if !begins(mine, []string{h.name}) {
			continue
		}
		if create == "" {
			return refused, fmt.Sprintf("Application %q and %q, %s, can hold objects of the same name, so an agent changes nothing here; a person has to part them first", name, h.of, h.what), nil
		}
		return refused, fmt.Sprintf("an Application %q could take the names of the objects of %q, %s; choose a name that does not begin with %q and is not its beginning", name, h.of, h.what, h.of+"-"), nil
	}
	if create == "" {
		return "", "", nil
	}
	decision := admission.EvaluateCreate(admission.CreateRequest{Blueprint: create, Org: org, Name: name}, multiInstance(d, create), existing)
	return string(decision.Code), decision.Message, nil
}

// running is what org runs: its Applications by name, the file in Git, the
// live object or both, its releases in every region that the cache reads, and
// the paths of the Application files that do not parse (broken). A
// region whose releases it has not read yet can hold one without an Application
// that nothing else tells of, so then there is no answer (intent.ErrNotReady).
func running(ctx context.Context, d intent.Deps, org string) (apps map[string][]*unstructured.Unstructured, releases []*unstructured.Unstructured, broken []string, err error) {
	lister, ok := d.Cache.(Lister)
	if !ok {
		return nil, nil, nil, fmt.Errorf("%w: the cache cannot list what runs in the Organization", intent.ErrNotReady)
	}
	files, broken, err := intent.ApplicationFiles(ctx, d, org)
	if err != nil {
		return nil, nil, nil, err
	}
	live, lerr := lister.List(d.ClusterID, "application", org)
	releases, rerr := releasesInto(lister, d.ClusterID, org)
	if err := errors.Join(lerr, rerr); err != nil {
		return nil, nil, nil, fmt.Errorf("%w: %v", intent.ErrNotReady, err)
	}
	for _, region := range lister.Regions(d.ClusterID) {
		more, err := releasesInto(lister, region, org)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%w: the releases of region %s are not read: %v", intent.ErrNotReady, region, err)
		}
		releases = append(releases, more...)
	}
	apps = map[string][]*unstructured.Unstructured{}
	for _, app := range append(files, live...) {
		apps[app.GetName()] = append(apps[app.GetName()], app)
	}
	return apps, releases, broken, nil
}

// releasesInto are the HelmReleases of one cluster that lie in namespace org or
// install into it: a release is free to lie elsewhere, and the objects it holds
// in org are held all the same.
func releasesInto(lister Lister, clusterID, org string) ([]*unstructured.Unstructured, error) {
	all, err := lister.List(clusterID, "helmrelease", "")
	return slices.DeleteFunc(all, func(r *unstructured.Unstructured) bool {
		return r.GetNamespace() != org && targetNamespace(r) != org
	}), err
}

func targetNamespace(release *unstructured.Unstructured) string {
	ns, _, _ := unstructured.NestedString(release.Object, "spec", "targetNamespace")
	return ns
}

// givenNames are the names that the Application of copies gives beside those
// made of its own: the texts of its parameters, and its databases. unread says
// why not all its names can be told: its Blueprint is not there or cannot be
// read; or the Blueprint, at the version the Application has, is not proven to
// call every object after the Application (markedInstallable), and a release of
// the Application has no inventory in the cache, or one of another version than
// its file in Git names.
func givenNames(d intent.Deps, copies, releases []*unstructured.Unstructured) (given, databases []string, unread string) {
	proven := true
	versions := map[string]bool{}
	var expected []any
	for _, app := range copies {
		blueprint, _, _ := unstructured.NestedString(app.Object, "spec", "blueprintRef", "name")
		bp := d.Cache.Get(d.ClusterID, "blueprint", "", blueprint)
		if bp == nil {
			return nil, nil, fmt.Sprintf("its Blueprint %q is not in this cluster", blueprint)
		}
		values := map[string]any{} // as the application-controller merges them
		for _, of := range []struct {
			obj    *unstructured.Unstructured
			fields []string
		}{{bp, []string{"spec", "manifests", "values"}}, {app, []string{"spec", "parameters"}}} {
			field, _, err := unstructured.NestedFieldNoCopy(of.obj.Object, of.fields...)
			tree, isTree := field.(map[string]any)
			if err != nil || field != nil && !isTree {
				return nil, nil, strings.Join(of.fields, ".") + " is no object"
			}
			maps.Copy(values, tree)
		}
		given = append(given, texts(values)...)
		values["openova"] = map[string]any{"application": map[string]any{"name": app.GetName()}}
		declared, _, err := databasenames.Of(bp, app.GetName(), values, nil)
		if err != nil {
			return nil, nil, err.Error()
		}
		databases = append(databases, declared...)
		has, _, _ := unstructured.NestedString(app.Object, "spec", "blueprintRef", "version")
		versions[has] = true
		proven = proven && markedInstallable(bp) && has == versionOf(bp)
		legs, _, _ := unstructured.NestedSlice(app.Object, "status", "perCluster")
		expected = append(expected, legs...)
	}
	if proven {
		return given, databases, ""
	}
	if len(versions) > 1 {
		return nil, nil, "it is between two versions: " + strings.Join(slices.Sorted(maps.Keys(versions)), " and ")
	}
	if len(expected) == 0 { // not installed yet, or by a Blueprint without a topology, whose release has its name
		expected = []any{map[string]any{"hr": copies[0].GetName()}}
	}
	for _, leg := range expected {
		of, _ := leg.(map[string]any)
		name, _ := of["hr"].(string)
		if !slices.ContainsFunc(releases, func(r *unstructured.Unstructured) bool {
			_, whole := liveNames(r)
			return whole && r.GetName() == name
		}) {
			return nil, nil, fmt.Sprintf("its release %q has no inventory here", name)
		}
	}
	return given, databases, ""
}

// texts are the texts in v, a tree of parameters, that can name an object: each
// one whole, and of one with several lines, a manifest or a configuration, each
// word.
func texts(v any) []string {
	var out []string
	switch v := v.(type) {
	case string:
		if v = strings.TrimSpace(v); strings.Contains(v, "\n") {
			return strings.FieldsFunc(v, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '.' })
		}
		if v != "" {
			out = append(out, v)
		}
	case map[string]any:
		for _, x := range v {
			out = append(out, texts(x)...)
		}
	case []any:
		for _, x := range v {
			out = append(out, texts(x)...)
		}
	}
	return out
}

// multiInstance is spec.multiInstance of the Blueprint in the cluster; one
// that is not there or declares nothing allows one Application.
func multiInstance(d intent.Deps, blueprint string) admission.BlueprintMultiInstance {
	bp := d.Cache.Get(d.ClusterID, "blueprint", "", blueprint)
	if bp == nil {
		return admission.BlueprintMultiInstance{}
	}
	enabled, _, _ := unstructured.NestedBool(bp.Object, "spec", "multiInstance", "enabled")
	most, _, _ := unstructured.NestedInt64(bp.Object, "spec", "multiInstance", "maxPerOrg")
	return admission.BlueprintMultiInstance{Enabled: enabled, MaxPerOrg: int(most)}
}

// liveNames are the names of a HelmRelease, of its Helm release (without
// spec.releaseName Flux puts the target namespace before the name) and of the
// objects it holds, also one that its chart or a person named freely
// (status.inventory, ids <namespace>_<name>_<group>_<kind>). whole is false
// when it has no inventory, so what it holds is not known.
func liveNames(release *unstructured.Unstructured) (names []string, whole bool) {
	names = []string{release.GetName()}
	if of, _, _ := unstructured.NestedString(release.Object, "spec", "releaseName"); of != "" {
		names = append(names, of)
	} else if ns := targetNamespace(release); ns != "" {
		names = append(names, ns+"-"+release.GetName())
	}
	entries, whole, err := unstructured.NestedSlice(release.Object, "status", "inventory", "entries")
	for _, entry := range entries {
		ref, _ := entry.(map[string]any)
		id, _ := ref["id"].(string)
		if parts := strings.Split(id, "_"); len(parts) >= 4 && parts[1] != "" {
			names = append(names, parts[1])
		}
	}
	return names, whole && err == nil
}

// objectNames are the names from which the names of an Application's objects
// are made: its own, those of its releases, and that of its database server.
func objectNames(app string) []string {
	return append(releasename.All(app), instances.DefaultServerName(app))
}

// begins reports whether a name of one list is one of the other, or begins
// with one of the other and a dash.
func begins(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y || strings.HasPrefix(x, y+"-") || strings.HasPrefix(y, x+"-") {
				return true
			}
		}
	}
	return false
}

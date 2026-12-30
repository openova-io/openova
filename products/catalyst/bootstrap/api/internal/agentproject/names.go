package agentproject

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
	"github.com/openova-io/openova/core/controllers/pkg/releasename"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// Lister is what Gate.Create needs of the cache of intent.Deps beside
// intent.ObjectCache. A cache without it, or one that cannot answer, refuses
// every create of a limited agent (503).
type Lister interface {
	// List returns the objects of one kind in namespace. A kind whose objects
	// the cache has not read yet is an error, never an empty answer.
	List(clusterID, kind, namespace string) ([]*unstructured.Unstructured, error)
}

// workspaceName is the name of the agent workspace's ServiceAccount and of its
// other fixed objects, whatever its Application is called.
const workspaceName = "agenity"

// newName is the form of a name a limited agent may give: a letter first and
// short enough that no renderer puts a prefix before it or cuts it, so the
// name of every object of the Application begins with it.
var newName = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`)

// nameRefusal says why an agent of project may not install an Application
// called name in Organization org; "" when it may.
//
// Charts name what they render after the Application or after its releases, in
// one namespace for the whole Organization. So a name that begins with another
// one and a dash can be the name of that one's object: `wiki-rtz-a` is the
// release of `wiki` in region A, `wiki-db` the database of a WordPress `wiki`.
// Beside an Application, a release, an object of a release or a workspace
// outside the project neither name may begin with the other and a dash. Inside
// the project only the same release is refused: two files of one release end
// the delivery of the whole region.
func nameRefusal(ctx context.Context, d intent.Deps, org, project, name string) (string, error) {
	if !newName.MatchString(name) {
		return fmt.Sprintf("%q is not a name an agent may give: 1 to 40 small letters, digits and hyphens, a letter first and no hyphen last", name), nil
	}
	lister, ok := d.Cache.(Lister)
	if !ok {
		return "", fmt.Errorf("%w: the cache cannot list what runs in the Organization", intent.ErrNotReady)
	}
	apps, err := intent.Applications(ctx, d, org)
	if err != nil {
		return "", err
	}
	live, lerr := lister.List(d.ClusterID, "application", org)
	releases, rerr := lister.List(d.ClusterID, "helmrelease", org)
	if err := errors.Join(lerr, rerr); err != nil {
		return "", fmt.Errorf("%w: %v", intent.ErrNotReady, err)
	}
	apps = append(apps, live...)
	if slices.ContainsFunc(apps, func(app *unstructured.Unstructured) bool { return app.GetName() == name }) {
		return "", nil // the route answers it: 409 application-exists
	}
	mine := objectNames(name)
	if begins(mine, []string{workspaceName}) {
		return taken(name, workspaceName, "the agent workspace"), nil
	}
	ours := map[string]bool{}
	for _, app := range apps {
		other := app.GetName()
		inside, seen := ours[other]
		ours[other] = belongs(app, project) && (inside || !seen)
		if !ours[other] && begins(mine, objectNames(other)) {
			return taken(name, other, "an Application outside project "+project), nil
		}
		if slices.ContainsFunc(releasename.All(other), func(r string) bool { return slices.Contains(mine, r) }) {
			return fmt.Sprintf("Applications %q and %q would have a release of the same name; choose another name", name, other), nil
		}
	}
	for _, release := range releases {
		if ns, app, owned := regionfile.ApplicationOwner(release); owned && ns == org && ours[app] {
			continue
		}
		for _, other := range liveNames(release) {
			if begins(mine, []string{other}) {
				return taken(name, other, "in a release outside project "+project), nil
			}
		}
	}
	return "", nil
}

// liveNames are the names of a HelmRelease, of its Helm release and of the
// objects it holds, also one that its chart or a person named freely
// (status.inventory, ids <namespace>_<name>_<group>_<kind>).
func liveNames(release *unstructured.Unstructured) []string {
	names := []string{release.GetName()}
	if of, _, _ := unstructured.NestedString(release.Object, "spec", "releaseName"); of != "" {
		names = append(names, of)
	}
	entries, _, _ := unstructured.NestedSlice(release.Object, "status", "inventory", "entries")
	for _, entry := range entries {
		ref, _ := entry.(map[string]any)
		id, _ := ref["id"].(string)
		if parts := strings.Split(id, "_"); len(parts) >= 4 && parts[1] != "" {
			names = append(names, parts[1])
		}
	}
	return names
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

func taken(name, other, what string) string {
	return fmt.Sprintf("an Application %q could take the names of the objects of %q, %s; choose a name that does not begin with %q and is not its beginning", name, other, what, other+"-")
}

package pivot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// accessInputs names, for each bootstrap unit, the input that lists the
// addresses the parent reaches the Sovereign's cloud from. The hand-over
// empties it, so the unit's managed Workspace removes the rule. A unit this map
// does not name is refused: the hand-over never guesses which input it empties.
var accessInputs = map[string]string{"provisioner-access": "provisioner_cidrs"}

// Git is the root folder of the Sovereign's own region in the repository of
// the regions, and the writer that reaches it.
type Git struct {
	W     gitwrite.Writer
	Scope gitwrite.Scope
	Repo  gitwrite.Repo
	Root  string
}

// RegionGit is the root of the region self of the Sovereign fqdn in the
// repository repo (owner/name), where base-commit commits the Workspaces.
func RegionGit(w gitwrite.Writer, fqdn, self, repo string) (Git, error) {
	s, r, root, err := regionRoot(fqdn, self, repo)
	if err != nil {
		return Git{}, err
	}
	return Git{W: w, Scope: s, Repo: r, Root: root}, nil
}

// regionRoot is the scope, the repository and the folder of the root of the
// region self.
func regionRoot(fqdn, self, repo string) (gitwrite.Scope, gitwrite.Repo, string, error) {
	owner, name, _ := strings.Cut(repo, "/")
	if !packName.MatchString(owner) || !packName.MatchString(name) {
		return gitwrite.Scope{}, gitwrite.Repo{}, "", fmt.Errorf("--repo %q is not owner/name", repo)
	}
	s := gitwrite.RegionPlatform(fqdn, []string{"root"}, []string{self})
	if len(s.Prefixes) != 1 {
		return gitwrite.Scope{}, gitwrite.Repo{}, "", fmt.Errorf("the Sovereign %q has no folder of the region %s", fqdn, self)
	}
	return s, gitwrite.Repo{Owner: owner, Name: name}, s.Prefixes[0], nil
}

// access is the committed inputs of one bootstrap unit.
type access struct {
	unit, input, path, sha string
	obj, data              map[string]interface{} // the ConfigMap and its data
	vars                   map[string]json.RawMessage
}

// empty tells whether the unit's access input is set and is an empty list.
func (a *access) empty() bool {
	var list []interface{}
	v, ok := a.vars[a.input]
	return ok && json.Unmarshal(v, &list) == nil && list != nil && len(list) == 0
}

// readAccess reads the ConfigMap of the plain inputs of the unit u that
// base-commit committed.
func readAccess(ctx context.Context, g Git, u string) (*access, error) {
	input, ok := accessInputs[u]
	if !ok {
		return nil, fmt.Errorf("the hand-over knows no access input of the bootstrap unit %s", u)
	}
	a := &access{unit: u, input: input, path: g.Root + unitInputsName(u) + ".yaml"}
	raw, sha, err := g.W.Read(ctx, g.Scope, g.Repo, a.path)
	if errors.Is(err, gitwrite.ErrNotFound) {
		return nil, fmt.Errorf("%s is not in the repository: base-commit of ownership-pivot commits it", a.path)
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", a.path, err)
	}
	a.sha = sha
	if err := yaml.Unmarshal(raw, &a.obj); err != nil || a.obj == nil {
		return nil, fmt.Errorf("%s is not one ConfigMap", a.path)
	}
	a.data, _ = a.obj["data"].(map[string]interface{})
	vars, _ := a.data[inputsKey].(string)
	if json.Unmarshal([]byte(vars), &a.vars) != nil || a.vars == nil {
		return nil, fmt.Errorf("%s has no JSON object %s", a.path, inputsKey)
	}
	return a, nil
}

// AccessLeft names each bootstrap unit of units whose committed access input
// is not an empty list.
func AccessLeft(ctx context.Context, g Git, units []string) ([]string, error) {
	var left []string
	for _, u := range units {
		a, err := readAccess(ctx, g, u)
		if err != nil {
			return nil, err
		}
		if !a.empty() {
			left = append(left, fmt.Sprintf("%s of the bootstrap unit %s is not empty in %s", a.input, u, a.path))
		}
	}
	return left, nil
}

// EmptyAccess commits the access input of each bootstrap unit of units as an
// empty list, every other input as it was, in one commit. The unit's managed
// Workspace then removes the parent's rule; the base Workspace is not touched.
func EmptyAccess(ctx context.Context, g Git, units []string) (string, error) {
	id := gitwrite.NewChangeID()
	var files []gitwrite.FileChange
	var done, before []string
	for _, u := range units {
		a, err := readAccess(ctx, g, u)
		if err != nil {
			return "", err
		}
		what := a.input + " of " + u
		if a.empty() {
			before = append(before, what)
			continue
		}
		a.vars[a.input] = json.RawMessage("[]")
		vars, err := json.Marshal(a.vars)
		if err != nil {
			return "", err
		}
		a.data[inputsKey] = string(vars)
		doc, err := mark(a.obj, id)
		if err != nil {
			return "", err
		}
		files = append(files, gitwrite.FileChange{Path: a.path, Op: gitwrite.OpUpsert, Content: doc, IfMatch: a.sha})
		done = append(done, what)
	}
	var said []string
	if len(before) > 0 {
		said = append(said, strings.Join(before, ", ")+" already empty")
	}
	if len(files) == 0 {
		if len(said) == 0 {
			return "no bootstrap unit has an access input", nil
		}
		return strings.Join(said, "; "), nil
	}
	res, err := g.W.Commit(ctx, gitwrite.Change{Scope: g.Scope, Repo: g.Repo, Files: files,
		Summary: "parent-release: empty the access inputs of the bootstrap units", ChangeID: id, Via: gitwrite.ViaController})
	if err != nil {
		return "", fmt.Errorf("commit the emptied access inputs: %w", err)
	}
	return strings.Join(append([]string{"emptied " + strings.Join(done, ", ") + " in " + res.Commit}, said...), "; "), nil
}

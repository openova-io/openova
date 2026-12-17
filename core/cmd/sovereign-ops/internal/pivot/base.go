package pivot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

// The sub-steps that hand the base Workspace over to the Sovereign.
const (
	stepBaseInputs = "base-inputs"
	stepBaseCommit = "base-commit"
)

const (
	keyBaseRevision = "pivot.baseRevision"
	// baseNS is the namespace of the base Workspace and its inputs.
	baseNS = "catalyst-infra"
	// baseSecretPath is the store path the ExternalSecret
	// sovereign-base-secret-inputs reads.
	baseSecretPath = "openova/apps/catalyst-infra/sovereign-base-secret-inputs/e1" // #nosec G101 -- a store path
	factsName      = "infrastructure-facts"
	factsKey       = "facts.auto.tfvars.json"
	inputsName     = "sovereign-base-inputs"
	inputsKey      = "inputs.auto.tfvars.json"
	changeIDKey    = "catalyst.openova.io/change-id"
	// substituteKey keeps Flux from substituting ${...} in a committed
	// ConfigMap: its values are the run's variables, taken as they are.
	substituteKey = "kustomize.toolkit.fluxcd.io/substitute"
)

// baseFiles are the files base-commit writes below the region's root, in
// this order.
var baseFiles = []string{"infrastructure-facts.yaml", "sovereign-base-inputs.yaml", "workspace-sovereign-base.yaml"}

// baseVars are the inputs of the base Workspace: the bootstrap run's
// variables with the own key in place of the bootstrap key, split into the
// secret ones (sensitive in the pack, or a secret name) and the plain ones.
type baseVars struct {
	secret, plain []byte            // JSON objects
	strings       map[string]string // every string variable, for the map of cloud values
	leaves        []string          // the strings of the secret variables
	dir           string            // the pack's bootstrap module
}

// holdsSecret tells whether b holds a value of a secret variable.
func (in *baseVars) holdsSecret(b []byte) bool {
	for _, s := range in.leaves {
		if bytes.Contains(b, []byte(s)) {
			return true
		}
	}
	return false
}

var (
	variableBlock = regexp.MustCompile(`(?ms)^variable\s+"([^"]+)"\s*\{(.*?)^\}`)
	sensitiveTrue = regexp.MustCompile(`(?m)^\s*sensitive\s*=\s*true\b`)
)

// sensitiveVars returns the variables of the module in dir that are marked
// sensitive.
func sensitiveVars(dir string) (map[string]bool, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.tf"))
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, f := range files {
		b, err := os.ReadFile(f) // #nosec G304 -- a file of the fetched tree
		if err != nil {
			return nil, fmt.Errorf("read the pack's %s: %w", filepath.Base(f), err)
		}
		for _, m := range variableBlock.FindAllSubmatch(b, -1) {
			if sensitiveTrue.Match(m[2]) {
				out[string(m[1])] = true
			}
		}
	}
	return out, nil
}

// inputs computes the base inputs once per run.
func (p *pivot) inputs(ctx context.Context) (*baseVars, error) {
	if p.base != nil {
		return p.base, nil
	}
	if p.own == nil {
		return nil, errors.New("the own cloud key is not known: credential-install runs before this step")
	}
	raw, err := p.custodyFile(ctx, "tofu.auto.tfvars.json")
	if err != nil {
		return nil, err
	}
	p.red.add(secretLeaves(raw)...)
	if raw, err = substitute(raw, p.boot, p.own); err != nil {
		return nil, err
	}
	dir, err := p.fetchTree(ctx)
	if err != nil {
		return nil, err
	}
	sensitive, err := sensitiveVars(dir)
	if err != nil {
		return nil, err
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil {
		return nil, errors.New("the bootstrap run's variables are not a JSON object")
	}
	in := &baseVars{strings: map[string]string{}, dir: dir}
	secret, plain := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	for k, v := range doc {
		var s string
		if json.Unmarshal(v, &s) == nil {
			in.strings[k] = s
		}
		if !sensitive[k] && !secretName.MatchString(k) {
			plain[k] = v
			continue
		}
		secret[k] = v
		var x interface{}
		if json.Unmarshal(v, &x) == nil {
			eachString(x, func(s string) string {
				if len(s) >= 8 {
					in.leaves = append(in.leaves, s)
				}
				return s
			})
		}
	}
	p.red.add(in.leaves...)
	if in.secret, err = json.Marshal(secret); err != nil {
		return nil, err
	}
	if in.plain, err = json.Marshal(plain); err != nil {
		return nil, err
	}
	if in.holdsSecret(in.plain) {
		return nil, errors.New("a plain variable of the bootstrap run holds the value of a secret one")
	}
	p.base = in
	return in, nil
}

// self is the Sovereign's own region.
func (p *pivot) self() (string, error) {
	if p.kit.self == "" {
		return "", errors.New("ConfigMap flux-system/sovereign-variables has no value SOVEREIGN_REGION_CANONICAL_LABEL, the Sovereign's own region")
	}
	return p.kit.self, nil
}

// baseInputsHolds holds when the store holds this run's secret inputs and
// every reader path of the pack's map holds its value in every region.
func (p *pivot) baseInputsHolds(ctx context.Context) (bool, string, error) {
	if p.status[keyBaseRevision] != p.kit.revision {
		return false, fmt.Sprintf("the inputs are of revision %q, the Sovereign runs %s", p.status[keyBaseRevision], p.kit.revision), nil
	}
	in, err := p.inputs(ctx)
	if err != nil {
		return false, "", err
	}
	cur, err := p.kv.get(ctx, baseSecretPath)
	if err != nil {
		return false, "", fmt.Errorf("read %s/%s: %w", kvMount, baseSecretPath, err)
	}
	if s, _ := cur[cloudvalues.Key].(string); s != string(in.secret) {
		return false, "the store's secret inputs at " + baseSecretPath + " are not this run's", nil
	}
	m, err := cloudvalues.Load(in.dir)
	if err != nil {
		return false, "", err
	}
	if m == nil {
		return true, "the inputs of revision " + p.kit.revision + " are in the store; the pack has no map of cloud values", nil
	}
	stores, err := p.regionStores(ctx)
	if err != nil {
		return false, "", err
	}
	missing, err := cloudvalues.Check(ctx, m, in.strings, stores)
	if err != nil {
		return false, "", err
	}
	if missing != "" {
		return false, missing + " lacks its cloud value", nil
	}
	return true, fmt.Sprintf("the inputs of revision %s are in the store, the cloud values in %d regions", p.kit.revision, len(stores)), nil
}

// baseInputs writes the secret inputs at the path the ExternalSecret reads,
// then each value of the pack's map of cloud values to each of its readers,
// in the store of every region.
func (p *pivot) baseInputs(ctx context.Context) (string, map[string]string, error) {
	in, err := p.inputs(ctx)
	if err != nil {
		return "", nil, err
	}
	cur, err := p.kv.get(ctx, baseSecretPath)
	if err != nil {
		return "", nil, fmt.Errorf("read %s/%s: %w", kvMount, baseSecretPath, err)
	}
	ev := "the secret inputs were in place"
	if s, _ := cur[cloudvalues.Key].(string); s != string(in.secret) {
		if err := p.kv.put(ctx, baseSecretPath, map[string]interface{}{cloudvalues.Key: string(in.secret)}); err != nil {
			return "", nil, fmt.Errorf("write %s/%s: %w", kvMount, baseSecretPath, err)
		}
		ev = "wrote the secret inputs"
	}
	facts := map[string]string{keyBaseRevision: p.kit.revision}
	m, err := cloudvalues.Load(in.dir)
	if err != nil {
		return "", nil, err
	}
	if m == nil {
		return ev + "; the pack has no map of cloud values", facts, nil
	}
	stores, err := p.regionStores(ctx)
	if err != nil {
		return "", nil, err
	}
	written, kept, err := cloudvalues.Write(ctx, m, in.strings, stores)
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("%s; cloud values in %d regions: %d written, %d in place", ev, len(stores), written, kept), facts, nil
}

// regionStores are the store of the own region and of each peer region.
func (p *pivot) regionStores(ctx context.Context) ([]cloudvalues.Region, error) {
	self, err := p.self()
	if err != nil {
		return nil, err
	}
	out := []cloudvalues.Region{{Name: self, Store: valueStore{p.kv}}}
	for _, id := range regions.Peers(self, p.kit.regions) {
		s, token, err := p.d.peer(ctx, p.kv, self, id)
		p.red.add(token)
		if err != nil {
			return nil, fmt.Errorf("log in to the OpenBao of region %s: %w", id, err)
		}
		out = append(out, cloudvalues.Region{Name: id, Store: valueStore{s}})
	}
	return out, nil
}

// valueStore is a store as cloudvalues uses it.
type valueStore struct{ s store }

func (v valueStore) Get(ctx context.Context, path string) (map[string]interface{}, error) {
	return v.s.get(ctx, path)
}

func (v valueStore) Put(ctx context.Context, path string, data map[string]interface{}) error {
	return v.s.put(ctx, path, data)
}

// writer is the Git writer of the run, made once.
func (p *pivot) writer(ctx context.Context) (gitwrite.Writer, error) {
	if p.git != nil {
		return p.git, nil
	}
	w, token, err := p.d.git(ctx, p.kit.fqdn)
	p.red.add(token)
	if err != nil {
		return nil, fmt.Errorf("make the Git writer: %w", err)
	}
	p.git, p.token = w, token
	return w, nil
}

// gitLogin writes the Gitea's login, the Git writer's token, into the file
// git's credential helper reads (env), once per run, before the first fetch of
// the pack's private repository. The login is keyed to the origin of --git-url,
// the Gitea the token belongs to, so git sends it to no other host. The token
// stays in memory and in that file of the run's in-memory folder, which the
// run removes when it ends; it is never in an address, an argument or the
// environment of a program.
func (p *pivot) gitLogin(ctx context.Context) error {
	if p.gitFile != "" {
		return nil
	}
	if _, err := p.writer(ctx); err != nil {
		return err
	}
	u, err := url.Parse(p.cfg.gitURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("--git-url %q is not an http or https address", p.cfg.gitURL)
	}
	login := url.UserPassword("sovereign-ops", p.token)
	p.red.add(url.QueryEscape(p.token), url.PathEscape(p.token), login.String())
	file := filepath.Join(p.work, "git-credentials")
	if err := writeSecretFile(file, []byte((&url.URL{Scheme: u.Scheme, User: login, Host: u.Host}).String()+"\n")); err != nil {
		return err
	}
	p.gitFile = file
	return nil
}

// baseScope is the scope, the repository and the folder of the region's root.
func (p *pivot) baseScope() (gitwrite.Scope, gitwrite.Repo, string, error) {
	self, err := p.self()
	if err != nil {
		return gitwrite.Scope{}, gitwrite.Repo{}, "", err
	}
	owner, name, _ := strings.Cut(p.cfg.repo, "/")
	if !packName.MatchString(owner) || !packName.MatchString(name) {
		return gitwrite.Scope{}, gitwrite.Repo{}, "", fmt.Errorf("--repo %q is not owner/name", p.cfg.repo)
	}
	s := gitwrite.RegionPlatform(p.kit.fqdn, []string{"root"}, []string{self})
	if len(s.Prefixes) != 1 {
		return gitwrite.Scope{}, gitwrite.Repo{}, "", fmt.Errorf("the Sovereign %q has no folder of the region %s", p.kit.fqdn, self)
	}
	return s, gitwrite.Repo{Owner: owner, Name: name}, s.Prefixes[0], nil
}

func (p *pivot) baseCommitHolds(ctx context.Context) (bool, string, error) {
	w, err := p.writer(ctx)
	if err != nil {
		return false, "", err
	}
	s, r, root, err := p.baseScope()
	if err != nil {
		return false, "", err
	}
	for _, f := range append(append([]string{}, baseFiles...), "kustomization.yaml") {
		b, _, err := w.Read(ctx, s, r, root+f)
		if errors.Is(err, gitwrite.ErrNotFound) {
			return false, root + f + " is not in the repository", nil
		}
		if err != nil {
			return false, "", fmt.Errorf("read %s: %w", root+f, err)
		}
		if f != "kustomization.yaml" {
			continue
		}
		if b, err = addResources(b, baseFiles); err != nil {
			return false, "", fmt.Errorf("%s: %w", root+f, err)
		}
		if b != nil {
			return false, root + f + " does not list the base Workspace and its inputs", nil
		}
	}
	return true, "the base Workspace and its inputs are in the repository and in its Kustomization", nil
}

// baseCommit commits the facts, the plain inputs and the pack's base
// Workspace below the region's root, in one commit. A file in the repository
// stays as it is: Git wins.
func (p *pivot) baseCommit(ctx context.Context) (string, map[string]string, error) {
	in, err := p.inputs(ctx)
	if err != nil {
		return "", nil, err
	}
	w, err := p.writer(ctx)
	if err != nil {
		return "", nil, err
	}
	s, r, root, err := p.baseScope()
	if err != nil {
		return "", nil, err
	}
	cm, err := p.d.cluster.configMap(ctx, baseNS, factsName)
	if err != nil {
		return "", nil, fmt.Errorf("read ConfigMap %s/%s: %w", baseNS, factsName, err)
	}
	if strings.TrimSpace(cm[factsKey]) == "" {
		return "", nil, fmt.Errorf("ConfigMap %s/%s has no value %s", baseNS, factsName, factsKey)
	}
	ws, err := os.ReadFile(filepath.Join(in.dir, "workspaces", "base.yaml")) // #nosec G304 -- a file of the fetched tree
	if err != nil {
		return "", nil, fmt.Errorf("read the pack's workspaces/base.yaml: %w", err)
	}
	ws = []byte(strings.NewReplacer("${GITOPS_REPO_URL}", p.kit.repoURL, "${GITOPS_REVISION}", p.kit.revision).Replace(string(ws)))
	id := gitwrite.NewChangeID()
	docs := make([][]byte, len(baseFiles))
	if docs[0], err = configMapDoc(factsName, factsKey, cm[factsKey], id); err == nil {
		if docs[1], err = configMapDoc(inputsName, inputsKey, string(in.plain), id); err == nil {
			docs[2], err = stamp(ws, id)
		}
	}
	if err != nil {
		return "", nil, err
	}
	var files []gitwrite.FileChange
	var added []string
	for i, f := range baseFiles {
		if in.holdsSecret(docs[i]) {
			return "", nil, fmt.Errorf("the file %s would hold the value of a secret variable", f)
		}
		_, _, err := w.Read(ctx, s, r, root+f)
		if err == nil {
			continue
		}
		if !errors.Is(err, gitwrite.ErrNotFound) {
			return "", nil, fmt.Errorf("read %s: %w", root+f, err)
		}
		files = append(files, gitwrite.FileChange{Path: root + f, Op: gitwrite.OpUpsert, Content: docs[i], IfMatch: gitwrite.AbsentSHA})
		added = append(added, f)
	}
	kz, sha, err := w.Read(ctx, s, r, root+"kustomization.yaml")
	if errors.Is(err, gitwrite.ErrNotFound) {
		return "", nil, fmt.Errorf("%skustomization.yaml does not exist: the seed of the repository has not run", root)
	}
	if err != nil {
		return "", nil, fmt.Errorf("read %skustomization.yaml: %w", root, err)
	}
	if kz, err = addResources(kz, baseFiles); err != nil {
		return "", nil, fmt.Errorf("%skustomization.yaml: %w", root, err)
	}
	if kz != nil {
		files = append(files, gitwrite.FileChange{Path: root + "kustomization.yaml", Op: gitwrite.OpUpsert, Content: kz, IfMatch: sha})
	}
	if len(files) == 0 {
		return "the base Workspace and its inputs were in the repository and in its Kustomization", map[string]string{}, nil
	}
	res, err := w.Commit(ctx, gitwrite.Change{Scope: s, Repo: r, Files: files, Summary: "ownership-pivot: the base Workspace and its inputs",
		ChangeID: id, Via: gitwrite.ViaController})
	if err != nil {
		return "", nil, fmt.Errorf("commit the base Workspace and its inputs: %w", err)
	}
	if len(added) == 0 {
		return "listed the base Workspace and its inputs in kustomization.yaml in " + res.Commit, map[string]string{}, nil
	}
	return "committed " + strings.Join(added, ", ") + " in " + res.Commit, map[string]string{}, nil
}

// configMapDoc is a ConfigMap of the base Workspace's namespace with one key.
func configMapDoc(name, key, value, id string) ([]byte, error) {
	return yaml.Marshal(map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]interface{}{
			"name": name, "namespace": baseNS,
			"labels":      map[string]string{"app.kubernetes.io/managed-by": "flux"},
			"annotations": map[string]string{changeIDKey: id, substituteKey: "disabled"},
		},
		"data": map[string]string{key: value},
	})
}

// stamp labels a document as Flux's and marks it with the change id. The
// base Workspace it takes only observes: its managementPolicies are
// exactly [Observe].
func stamp(doc []byte, id string) ([]byte, error) {
	var o map[string]interface{}
	if err := yaml.Unmarshal(doc, &o); err != nil || o == nil {
		return nil, errors.New("the pack's workspaces/base.yaml is not one object")
	}
	spec, _ := o["spec"].(map[string]interface{})
	if pol, _ := spec["managementPolicies"].([]interface{}); len(pol) != 1 || pol[0] != "Observe" {
		return nil, fmt.Errorf("the pack's workspaces/base.yaml has managementPolicies %v, not [Observe]", spec["managementPolicies"])
	}
	meta, _ := o["metadata"].(map[string]interface{})
	if meta == nil {
		meta = map[string]interface{}{}
	}
	for key, val := range map[string][2]string{"labels": {"app.kubernetes.io/managed-by", "flux"}, "annotations": {changeIDKey, id}} {
		m, _ := meta[key].(map[string]interface{})
		if m == nil {
			m = map[string]interface{}{}
		}
		m[val[0]] = val[1]
		meta[key] = m
	}
	o["metadata"] = meta
	return yaml.Marshal(o)
}

// addResources adds each name the Kustomization does not list to its
// resources; nil when it lists them all.
func addResources(raw []byte, names []string) ([]byte, error) {
	var k map[string]interface{}
	if err := yaml.Unmarshal(raw, &k); err != nil || k == nil {
		return nil, errors.New("it is not a Kustomization")
	}
	list, ok := k["resources"].([]interface{})
	if !ok && k["resources"] != nil {
		return nil, errors.New("its resources are not a list")
	}
	have := map[string]bool{}
	for _, x := range list {
		if s, ok := x.(string); ok {
			have[s] = true
		}
	}
	n := len(list)
	for _, name := range names {
		if !have[name] {
			list = append(list, name)
		}
	}
	if len(list) == n {
		return nil, nil
	}
	k["resources"] = list
	return yaml.Marshal(k)
}

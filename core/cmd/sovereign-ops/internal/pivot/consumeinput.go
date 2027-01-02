package pivot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	yamlv3 "sigs.k8s.io/yaml/goyaml.v3"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

const consumeKey = "SOVEREIGN_CONSUME"

// The k3s version of the region, a setting of its variables document, and the
// base input a new machine installs it from.
const (
	k3sVersionKey   = "K3S_VERSION"
	k3sVersionInput = "k3s_version"
)

// correctInputs brings the base inputs of a Sovereign that an earlier release
// handed over to what a hand-over writes today (consumeLocal and the login of
// the own registry), and follows a login the registry made anew. base-commit
// leaves a file of the repository as it is, so without it such a Sovereign
// renders a new machine from the parent's registry and login. Every run of the
// CronJob cloud-key-replacement calls it, whose image every upgrade moves.
//
// It acts only when the hand-over is complete and the region consumes its own
// registry, and takes at most one step a run, chosen from what the cluster has
// applied, in an order that never lets a machine be rendered with half of it:
//
//  1. the plain inputs in Git lose the parent, so that the own password is
//     never offered to the parent's registry;
//  2. the secret inputs in the store get the own password. A user name that
//     stands beside another password goes out of Git first;
//  3. once the cluster's Secret carries that password, the user name goes into
//     Git. The engine API adds a region, and a pool makes a node, only when it
//     is there;
//  4. the k3s version the region is set to goes into Git, so that a machine
//     made after an upgrade installs what the others run;
//  5. the bootstrap Secret of every region gets the same login (shareLogin).
//
// The line it returns is "" when it changed nothing.
func (p *pivot) correctInputs(ctx context.Context, o rotateOpts) (string, error) {
	if p.gateClosed() != "" {
		return "", nil
	}
	vars, err := p.d.cluster.configMap(ctx, "flux-system", "sovereign-variables")
	if err != nil {
		return "", fmt.Errorf("read ConfigMap flux-system/sovereign-variables: %w", err)
	}
	if vars[consumeKey] != "local" {
		return "", nil
	}
	live, err := p.d.cluster.configMap(ctx, baseNS, inputsName)
	if err != nil {
		return "", fmt.Errorf("read ConfigMap %s/%s: %w", baseNS, inputsName, err)
	}
	if live[inputsKey] == "" {
		return "", nil
	}
	doc, err := object(live[inputsKey])
	if err != nil {
		return "", fmt.Errorf("the value %s of ConfigMap %s/%s: %w", inputsKey, baseNS, inputsName, err)
	}
	host := ownRegistry(doc)
	if host == "" {
		return "", nil
	}
	if next, err := edited(live[inputsKey], consumeLocal); err != nil {
		return "", err
	} else if next != "" {
		return p.commitInputs(ctx, consumeLocal, "base inputs: new nodes use the Sovereign's own registry",
			"took the parent's registry and addresses out of ")
	}
	login, err := p.ownLogin(host)
	if err != nil {
		return "", err
	}
	// A Secret that is not there yet says the same as one that lags behind.
	applied, _ := p.d.cluster.secret(ctx, baseNamespace, baseSecretName, baseSecretKey)
	if holdsLogin(applied, login) {
		if v := vars[k3sVersionKey]; pullUser(doc) == login.user && v != "" && text(doc[k3sVersionInput]) != v {
			return p.commitInputs(ctx, func(d map[string]json.RawMessage) error { d[k3sVersionInput] = quote(v); return nil },
				"base inputs: new nodes install k3s "+v, "set "+k3sVersionInput+" to "+v+" in ")
		}
		if pullUser(doc) == login.user {
			return p.shareLogin(ctx, login)
		}
		return p.commitInputs(ctx, func(d map[string]json.RawMessage) error { return setPullUser(d, login.user) },
			"base inputs: the login of the Sovereign's own registry", "set "+pullUserKey+" in ")
	}
	if err := p.logIn(ctx); err != nil {
		return "", err
	}
	cur, err := p.storedInputs(ctx)
	if err != nil || cur == "" || holdsLogin(cur, login) { // not applied yet
		return "", err
	}
	if pullUser(doc) != "" {
		return p.commitInputs(ctx, func(d map[string]json.RawMessage) error { return setPullUser(d, "") },
			"base inputs: no new node until the new login is in place", "took "+pullUserKey+" of an earlier login out of ")
	}
	return p.storeLogin(ctx, o, login)
}

// registryLoginKey is the key of the bootstrap Secret that holds the login of
// the registry a new machine asks, as base64 of "user:password".
const registryLoginKey = "registry-login"

// shareLogin writes the login the base inputs hold into the bootstrap Secret of
// every region. Each region's own robot login may be of another registry: at
// its first boot a machine resolves the registry's name to the first region,
// whose login this is. A release that makes machines by itself reads it from
// there, and a changed login renders that release again (the Secret's watch
// label). A region without a bootstrap Secret has no such release. One region
// that is not reached keeps no other from its login. The line names a region
// whose kubeconfig is not here, as of a region added after the cutover, and
// the next run tries it again: no run can do more, so it does not fail for it.
// A region that should answer and does not fails the run.
func (p *pivot) shareLogin(ctx context.Context, l pullLogin) (string, error) {
	if p.d.bringUp == nil {
		return "", errors.New("the run has no access to the regions' bootstrap Secrets")
	}
	if err := p.logIn(ctx); err != nil {
		return "", err
	}
	regs, err := p.d.bringUp(ctx, p.kv, p.kit)
	missed := bringup.Unreached{}
	if err != nil && !errors.As(err, &missed) {
		return "", err
	}
	v := base64.StdEncoding.EncodeToString([]byte(l.user + ":" + l.password))
	p.red.add(v)
	ns, name, _ := strings.Cut(bringUpSecret, "/")
	field := map[string]string{registryLoginKey: registryLoginKey}
	var wrote, without, said []string
	var failed error
	for _, id := range slices.Sorted(maps.Keys(missed)) {
		if errors.Is(missed[id], bringup.ErrNoKubeconfig) {
			without = append(without, id)
		} else {
			failed = errors.Join(failed, missed[id])
		}
	}
	for _, g := range regs {
		w, err := bringup.Write(ctx, g.API, ns, name, field, map[string]string{registryLoginKey: v})
		if err != nil && !errors.Is(err, bringup.ErrAbsent) {
			failed = errors.Join(failed, fmt.Errorf("region %s: %w", g.Name, err))
		}
		if w {
			wrote = append(wrote, g.Name)
		}
	}
	if len(wrote) > 0 {
		said = append(said, "wrote the login of the own registry into the Secret "+bringUpSecret+" of "+strings.Join(wrote, ", "))
	}
	if len(without) > 0 {
		said = append(said, "the login of the own registry is NOT confirmed in "+strings.Join(without, ", ")+": no kubeconfig of it is here; the next run tries it again")
	}
	return strings.Join(said, "; "), failed
}

// storedInputs is the store's secret inputs, "" when it holds none.
func (p *pivot) storedInputs(ctx context.Context) (string, error) {
	cur, err := p.kv.get(ctx, baseSecretPath)
	if err != nil {
		return "", fmt.Errorf("read %s/%s: %w", kvMount, baseSecretPath, err)
	}
	s, _ := cur[cloudvalues.Key].(string)
	return s, nil
}

// holdsLogin tells whether the secret inputs s hold the password of l and
// nothing of the parent.
func holdsLogin(s string, l pullLogin) bool {
	if _, err := object(s); err != nil {
		return false
	}
	next, err := edited(s, l.intoSecrets)
	return err == nil && next == ""
}

// intoSecrets makes doc, the secret inputs, the Sovereign's own.
func (l pullLogin) intoSecrets(doc map[string]json.RawMessage) error {
	dropParent(doc)
	for _, k := range pullInputs {
		doc[k] = quote(l.password)
	}
	return nil
}

// storeLogin writes the login into the store's secret inputs. A replacement of
// the cloud key writes the same record, so it happens under the Lease of the
// rotations, on what the store holds then. While another run has the Lease
// there is nothing to do: the next run comes in ten minutes.
func (p *pivot) storeLogin(ctx context.Context, o rotateOpts, l pullLogin) (said string, err error) {
	r := &rotationRun{pivot: p, o: o}
	if err := r.lock(ctx); errors.Is(err, errLeaseHeld) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	defer func() {
		if msg := r.unlock(ctx); msg != "" {
			said += "; " + msg
		}
	}()
	cur, err := p.storedInputs(ctx)
	if err != nil {
		return "", err
	}
	next, err := edited(cur, l.intoSecrets)
	if err != nil {
		return "", fmt.Errorf("the secret inputs at %s/%s: %w", kvMount, baseSecretPath, err)
	}
	if next == "" {
		return "", nil
	}
	if err := p.kv.put(ctx, baseSecretPath, map[string]interface{}{cloudvalues.Key: next}); err != nil {
		return "", fmt.Errorf("write %s/%s: %w", kvMount, baseSecretPath, err)
	}
	return "wrote the login of the own registry into the secret inputs at " + kvMount + "/" + baseSecretPath, nil
}

// commitInputs commits edit of the file of the base inputs; "" when the file
// has it already and Flux has not applied it yet.
func (p *pivot) commitInputs(ctx context.Context, edit func(map[string]json.RawMessage) error, summary, did string) (string, error) {
	w, err := p.writer(ctx)
	if err != nil {
		return "", err
	}
	s, r, root, err := p.baseScope()
	if err != nil {
		return "", err
	}
	path := root + inputsName + ".yaml"
	doc, sha, err := w.Read(ctx, s, r, path)
	if err != nil {
		return "", gitFailure("read "+path, err)
	}
	next, err := editInputs(doc, edit)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	if next == nil {
		return "", nil
	}
	res, err := w.Commit(ctx, gitwrite.Change{Scope: s, Repo: r,
		Files:    []gitwrite.FileChange{{Path: path, Op: gitwrite.OpUpsert, Content: next, IfMatch: sha}},
		Summary:  summary,
		ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaController})
	if err != nil {
		return "", gitFailure("commit "+path, err)
	}
	return did + path + " in " + res.Commit, nil
}

// gitFailure names a failed call to Git; another writer or a server that does
// not answer is worth a retry.
func gitFailure(what string, err error) error {
	err = fmt.Errorf("%s: %w", what, err)
	if errors.Is(err, gitwrite.ErrUnavailable) || gitwrite.IsConflict(err) {
		return ops.Transient(err)
	}
	return err
}

// edited is the JSON object s after edit, "" when edit changes no value of it.
func edited(s string, edit func(map[string]json.RawMessage) error) (string, error) {
	doc, err := object(s)
	if err != nil {
		return "", err
	}
	was := maps.Clone(doc)
	if err := edit(doc); err != nil {
		return "", err
	}
	if maps.EqualFunc(was, doc, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) || sameJSON(a, b) }) {
		return "", nil
	}
	b, err := json.Marshal(doc)
	return string(b), err
}

// editInputs returns the file of the base inputs with edit made in its JSON
// document, the owner's comments and every other key as they were, and nil
// when edit changes nothing.
func editInputs(file []byte, edit func(map[string]json.RawMessage) error) ([]byte, error) {
	var root yamlv3.Node
	if yamlv3.Unmarshal(file, &root) != nil || len(root.Content) != 1 {
		return nil, errors.New("the file is not one ConfigMap")
	}
	value := child(child(root.Content[0], "data"), inputsKey)
	if value == nil || value.Kind != yamlv3.ScalarNode {
		return nil, fmt.Errorf("the file has no value %s", inputsKey)
	}
	next, err := edited(value.Value, edit)
	if err != nil {
		return nil, fmt.Errorf("the value %s of the file: %w", inputsKey, err)
	}
	if next == "" {
		return nil, nil
	}
	value.Value = next
	var out bytes.Buffer
	enc := yamlv3.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&root); err != nil {
		return nil, err
	}
	return out.Bytes(), enc.Close()
}

// child is the value of key in the mapping n, nil when there is none.
func child(n *yamlv3.Node, key string) *yamlv3.Node {
	if n == nil || n.Kind != yamlv3.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

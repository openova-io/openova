package pivot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

const consumeKey = "SOVEREIGN_CONSUME"

// consumeOrigin is the input as an earlier release committed it; the group is
// the value. The quotes are escaped in a double-quoted YAML string.
var consumeOrigin = regexp.MustCompile(`\\?"` + consumeKey + `\\?"\s*:\s*\\?"(origin)\\?"`)

// correctConsume brings the committed base inputs of a Sovereign that an
// earlier release handed over to what a hand-over writes today (consumeLocal).
// base-commit leaves a file of the repository as it is, so such a Sovereign
// kept SOVEREIGN_CONSUME origin, and a machine made from those inputs asks the
// registry of the parent first. The runs of the CronJob cloud-key-replacement
// call it, whose image every upgrade moves. It writes only when the hand-over
// is complete, the region consumes its own registry and the input still says
// origin: one commit, after which there is nothing left to correct. The line it
// returns is "" when it wrote nothing.
func (p *pivot) correctConsume(ctx context.Context) (string, error) {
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
	// The applied inputs tell, without a call to Git, that there is nothing to do.
	live, err := p.d.cluster.configMap(ctx, baseNS, inputsName)
	if err != nil {
		return "", fmt.Errorf("read ConfigMap %s/%s: %w", baseNS, inputsName, err)
	}
	if !consumeOrigin.MatchString(live[inputsKey]) {
		return "", nil
	}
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
	next, err := withConsumeLocal(doc)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	if next == nil { // committed before, and not applied yet
		return "", nil
	}
	res, err := w.Commit(ctx, gitwrite.Change{Scope: s, Repo: r,
		Files:    []gitwrite.FileChange{{Path: path, Op: gitwrite.OpUpsert, Content: next, IfMatch: sha}},
		Summary:  "base inputs: new nodes use the Sovereign's own registry",
		ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaController})
	if err != nil {
		return "", gitFailure("commit "+path, err)
	}
	return "set " + consumeKey + " to local in " + path + " in " + res.Commit, nil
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

// withConsumeLocal returns the file of the base inputs with SOVEREIGN_CONSUME
// local in place of origin and every other byte as it was, and nil for a file
// that does not say origin. It reads its own result back: a file in which it
// cannot change that one value alone is an error, never a guess.
func withConsumeLocal(doc []byte) ([]byte, error) {
	want, vars, err := readInputs(doc)
	if err != nil {
		return nil, err
	}
	if vars[consumeKey] != "origin" {
		return nil, nil
	}
	vars[consumeKey] = "local"
	for _, m := range consumeOrigin.FindAllSubmatchIndex(doc, -1) {
		next := append(append(append([]byte{}, doc[:m[2]]...), "local"...), doc[m[3]:]...)
		if got, _, err := readInputs(next); err == nil && reflect.DeepEqual(got, want) {
			return next, nil
		}
	}
	return nil, fmt.Errorf("%s of %s says origin and cannot be changed alone; set it to local by a commit", consumeKey, inputsKey)
}

// readInputs reads the file of the base inputs, with its JSON document decoded
// in place, and gives the variables document inside it (nil for none).
func readInputs(doc []byte) (obj, vars map[string]interface{}, err error) {
	if err := yaml.Unmarshal(doc, &obj); err != nil {
		return nil, nil, errors.New("the file is not one ConfigMap")
	}
	data, _ := obj["data"].(map[string]interface{})
	raw, _ := data[inputsKey].(string)
	var in map[string]interface{}
	if json.Unmarshal([]byte(raw), &in) != nil || in == nil {
		return nil, nil, fmt.Errorf("the file has no JSON object %s", inputsKey)
	}
	data[inputsKey] = in
	vars, _ = in["variables"].(map[string]interface{})
	return obj, vars, nil
}

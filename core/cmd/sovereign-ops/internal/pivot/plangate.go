package pivot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
)

// planVerdict is the plan gate's reading of one plan; why is the sentence of
// a refusal: each resource and its action, or why the plan is not known.
type planVerdict struct {
	pass                 bool
	add, change, destroy int
	why                  string
}

// classify reads a plan: exit is the code of tofu plan -detailed-exitcode, and
// show the output of tofu show -json of the plan, or showErr when it failed.
// Only no changes, changes in place, changes of outputs and the one destroy of
// formerSaltDropped pass. A plan that could not be made or read is not known,
// and refused: never no changes.
func classify(exit int, show []byte, showErr error) planVerdict {
	switch {
	case exit == 0:
		return planVerdict{pass: true}
	case exit != 2:
		return planVerdict{why: fmt.Sprintf("the plan is not known: tofu plan exited %d", exit)}
	case showErr != nil:
		return planVerdict{why: "the plan is not known: " + showErr.Error()}
	}
	var plan struct {
		Errored         *bool `json:"errored"`
		ResourceChanges []struct {
			Address      string
			ActionReason string `json:"action_reason"`
			Change       struct{ Actions []string }
		} `json:"resource_changes"`
	}
	if err := json.NewDecoder(bytes.NewReader(show)).Decode(&plan); err != nil {
		return planVerdict{why: fmt.Sprintf("the plan is not known: tofu show -json answered no plan: %v", err)}
	}
	if plan.Errored == nil || *plan.Errored {
		return planVerdict{why: "the plan is not known: tofu show -json does not answer that the plan was made without an error"}
	}
	v := planVerdict{}
	var refused []string
	for _, rc := range plan.ResourceChanges {
		a := strings.Join(rc.Change.Actions, ",")
		switch a {
		case "no-op", "read":
		case "update":
			v.change++
		case "create":
			v.add++
			refused = append(refused, rc.Address+" would be created")
		case "delete":
			v.destroy++
			if !formerSaltDropped(rc.Address, rc.ActionReason) {
				refused = append(refused, rc.Address+" would be destroyed")
			}
		case "delete,create", "create,delete":
			v.add, v.destroy = v.add+1, v.destroy+1
			refused = append(refused, rc.Address+" would be replaced")
		case "forget":
			refused = append(refused, rc.Address+" would leave the state")
		default:
			refused = append(refused, fmt.Sprintf("%s has the action %q, which the gate does not know", rc.Address, a))
		}
	}
	if len(refused) > 0 {
		sort.Strings(refused)
		v.why = "the plan changes more than in place: " + strings.Join(refused, "; ")
		return v
	}
	v.pass = true
	return v
}

// formerSaltAddress is the address, in the root module of all four provider
// packs, of the first-boot value that ACC-632 ended.
const formerSaltAddress = "random_password.keycloak_client_secret_salt"

// formerSaltDropped tells whether a resource to destroy is that one value, no
// longer declared by the module of the running revision. The state of an
// installation made before ACC-632 still holds it. It exists only in the state,
// so destroying it changes nothing in a cloud. Every other destroy is refused,
// another random_password included: the join tokens of the nodes are such
// resources too.
//
// The exception ends with the follow-up of ACC-632 that removes the value from
// the seed Secret: once no installation made before ACC-632 is still ahead of
// its ownership hand-over, that change deletes this function and its constant.
func formerSaltDropped(address, reason string) bool {
	return address == formerSaltAddress && reason == "delete_because_no_resource_config"
}

func (p *pivot) planHolds(ctx context.Context) (bool, string, error) {
	if rev := p.status[keyPlanRevision]; rev != p.kit.revision {
		return false, fmt.Sprintf("it was made at revision %q and the running revision is %s", rev, p.kit.revision), nil
	}
	if s := p.status[keyPlanSerial]; s != p.status[keyStateSerial] {
		return false, fmt.Sprintf("it was made on serial %q of the state and the pushed serial is %q", s, p.status[keyStateSerial]), nil
	}
	if p.status[KeyPlanKey] != cloudkey.Fingerprint(p.kit.provider, p.own) {
		return false, "it was not made with the key the Sovereign has now", nil
	}
	ok, ev, err := p.groupPlansHold(ctx)
	if err != nil || !ok {
		return false, ev, err
	}
	return true, "made at revision " + p.kit.revision + " on serial " + p.status[keyStateSerial] + ": " + p.status[keyPlanSummary] + ev, nil
}

// varsName is the file of a bootstrap run that holds its variables.
const varsName = "tofu.auto.tfvars.json"

// planGate plans the bootstrap module of the running revision on the pushed
// state, with the own key in place of the bootstrap key, and applies nothing.
// It fetches the whole tree, which holds the packs of every cloud, each with
// the files its module reads (releasebuild.PackTree). Each further cloud is planned
// the same way (planGroup); one that does not pass stops the step with its name.
func (p *pivot) planGate(ctx context.Context) (string, map[string]string, error) {
	if p.own == nil {
		return "", nil, errors.New("the own key is not known: credential-install did not run")
	}
	raw, err := p.custodyFile(ctx, varsName)
	if err != nil {
		return "", nil, err
	}
	vars, err := substitute(raw, p.boot, p.own)
	if err != nil {
		return "", nil, err
	}
	p.red.add(secretLeaves(raw)...)
	dir, err := p.fetchTree(ctx)
	if err != nil {
		return "", nil, err
	}
	if err := p.initPack(ctx, dir, vars); err != nil {
		return "", nil, err
	}
	summary, err := p.planModule(ctx, dir, p.status[keyStateSerial])
	if err != nil {
		return "", nil, err
	}
	facts := map[string]string{keyPlanSummary: summary,
		keyPlanRevision: p.kit.revision, keyPlanSerial: p.status[keyStateSerial], KeyPlanKey: cloudkey.Fingerprint(p.kit.provider, p.own)}
	ev := "passed: " + summary
	groups, err := recordedGroups(p.status)
	if err != nil {
		return "", nil, err
	}
	for _, g := range groups {
		// A plan may outlive a token, so each has its own.
		if err := p.logIn(ctx); err != nil {
			return "", nil, err
		}
		said, err := p.planGroup(ctx, g, facts)
		if err != nil {
			return "", nil, fmt.Errorf("%s: %w", g, err)
		}
		ev += "; " + said
	}
	facts[keyPlanGateAt] = p.d.now().UTC().Format("2006-01-02T15:04:05Z")
	return ev, facts, nil
}

// planModule plans the module in dir, inited on the state of serial, and reads
// the plan by classify. It returns the summary of a plan that passes; any other
// is an error.
func (p *pivot) planModule(ctx context.Context, dir, serial string) (string, error) {
	_, code, perr := p.tofuRun(ctx, dir, []int{0, 2}, "plan", "-input=false", "-lock=false", "-detailed-exitcode", "-out="+p.planFile())
	var show []byte
	var showErr error
	if perr == nil && code == 2 {
		show, _, showErr = p.tofuRun(ctx, dir, []int{0}, "show", "-json", p.planFile())
	}
	v := classify(code, show, showErr)
	if perr != nil {
		v.why = "the plan is not known: " + perr.Error()
	}
	summary := fmt.Sprintf("add=%d change=%d destroy=%d revision=%s serial=%s", v.add, v.change, v.destroy, p.kit.revision, serial)
	if perr != nil || !v.pass {
		return "", fmt.Errorf("refused, nothing applied (%s): %s", summary, v.why)
	}
	return summary, nil
}

// fetchTree fetches the tree of the running revision into the folder plan of
// the run, once per run, and returns the folder of the pack's bootstrap
// module. The tree holds no credential, and the plan gate installs the
// providers of the module in it: with --tree-dir it is on a disk.
func (p *pivot) fetchTree(ctx context.Context) (string, error) {
	tree := filepath.Join(p.trees, "plan")
	dir := filepath.Join(tree, "infra", "providers", p.kit.provider)
	if p.treeReady {
		return dir, nil
	}
	if err := p.gitLogin(ctx); err != nil {
		return "", fmt.Errorf("log in to the Gitea of the pack's repository: %w", err)
	}
	if err := os.Mkdir(tree, 0o700); err != nil {
		return "", fmt.Errorf("make the plan folder: %w", err)
	}
	source := "git::" + p.kit.repoURL + "?ref=" + p.kit.revision
	if _, _, err := p.tofuRun(ctx, tree, []int{0}, "init", "-input=false", "-backend=false", "-from-module="+source); err != nil {
		return "", fmt.Errorf("get the tree %s: %w", source, err)
	}
	if st, err := os.Stat(filepath.Join(dir, "main.tf")); err != nil || !st.Mode().IsRegular() {
		return "", fmt.Errorf("the tree %s holds no bootstrap module infra/providers/%s/main.tf", source, p.kit.provider)
	}
	p.treeReady = true
	return dir, nil
}

// substitute puts the own key into the bootstrap run's variables: each
// string that is a value of the bootstrap key becomes the own key's value of
// the same credential. A bootstrap value left anywhere in the result after
// that refuses the plan: it never runs with the bootstrap key.
func substitute(raw []byte, boot, own map[string]string) ([]byte, error) {
	swap := map[string]string{}
	for k, b := range boot {
		if own[k] == b {
			continue
		}
		if prev, ok := swap[b]; ok && prev != own[k] {
			return nil, fmt.Errorf("two credentials of the bootstrap key have one value and the own key two; the variables cannot be changed by value")
		}
		swap[b] = own[k]
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]interface{}
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("the tofu.auto.tfvars.json of the custody bundle is not a JSON object: %w", err)
	}
	out, err := json.Marshal(eachString(doc, func(s string) string {
		if n, ok := swap[s]; ok {
			return n
		}
		return s
	}))
	if err != nil {
		return nil, err
	}
	for k, b := range boot {
		// A string of the file holds b exactly when the file holds b as JSON
		// writes it: JSON escapes one character at a time.
		esc, err := json.Marshal(b)
		if err != nil {
			return nil, err
		}
		if own[k] != b && (bytes.Contains(out, []byte(b)) || bytes.Contains(out, esc[1:len(esc)-1])) {
			return nil, fmt.Errorf("the variables of the bootstrap run hold the bootstrap credential %s inside a longer value; the plan never runs with the bootstrap key", k)
		}
	}
	return out, nil
}

// eachString replaces each string below v, in place, with f of it.
func eachString(v interface{}, f func(string) string) interface{} {
	switch t := v.(type) {
	case string:
		return f(t)
	case map[string]interface{}:
		for k, e := range t {
			t[k] = eachString(e, f)
		}
	case []interface{}:
		for i, e := range t {
			t[i] = eachString(e, f)
		}
	}
	return v
}

// secretName is a variable name whose string values a run cuts out of its
// output.
var secretName = regexp.MustCompile(`(?i)token|secret|password|key|credential|private`)

// secretLeaves returns the strings below each top-level variable whose name
// looks secret.
func secretLeaves(raw []byte) []string {
	var doc map[string]interface{}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	var out []string
	for k, v := range doc {
		if secretName.MatchString(k) {
			eachString(v, func(s string) string { out = append(out, s); return s })
		}
	}
	return out
}

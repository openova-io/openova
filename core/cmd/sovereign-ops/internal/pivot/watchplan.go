package pivot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/cloudwatch"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
)

// actionWords are the actions of a plan that would change a cloud or its state,
// as an owner reads them. The key is the plan's own list of actions.
var actionWords = map[string]string{
	"update":        "changed in place",
	"create":        "created",
	"delete":        "removed",
	"delete,create": "replaced",
	"create,delete": "replaced",
	"forget":        "left out of the state",
}

// keptDrift is what an apply would do to a resource that changed at the cloud
// while the module declares nothing against the change.
const keptDrift = "left as it now is, changed at the cloud since the last apply"

// changesOf reads a plan for the watch: exit is the code of tofu plan
// -detailed-exitcode and show the output of tofu show -json of its plan file.
// It names every resource an apply would touch, one changed in place included:
// a tag somebody changed by hand is one. classify counts those and lets them
// pass, because the take-over may change a resource in place.
//
// A plan that exits 2 also names each resource that changed at the cloud since
// the last apply, whatever else explains the exit code: an output that shows a
// value the module does not set may be the only other trace of such a change. A
// plan that exits 0 found nothing to do, and a value that only the cloud sets,
// such as a time or a status, is then no difference.
//
// The answer is an error unless the plan explains its own exit code. So a plan
// that says "something changes" and does not say what is never read as no change.
func changesOf(exit int, show []byte) ([]cloudwatch.Change, error) {
	if exit != 0 && exit != 2 {
		return nil, fmt.Errorf("tofu plan exited %d", exit)
	}
	var plan struct {
		Errored *bool `json:"errored"`
		Changes []struct {
			Address  string `json:"address"`
			Previous string `json:"previous_address"`
			Reason   string `json:"action_reason"`
			Change   struct {
				Actions []string `json:"actions"`
			} `json:"change"`
		} `json:"resource_changes"`
		Drift []struct {
			Address string `json:"address"`
			Change  struct {
				Actions []string `json:"actions"`
			} `json:"change"`
		} `json:"resource_drift"`
		Outputs map[string]struct {
			Actions []string `json:"actions"`
		} `json:"output_changes"`
	}
	if err := json.Unmarshal(show, &plan); err != nil {
		return nil, errors.New("tofu show -json answered no plan") // err may quote the plan
	}
	if plan.Errored == nil || *plan.Errored {
		return nil, errors.New("tofu show -json does not answer that the plan was made without an error")
	}
	var out []cloudwatch.Change
	explained := false // something that touches no cloud gives the plan its exit code 2
	for _, c := range plan.Changes {
		a := strings.Join(c.Change.Actions, ",")
		switch {
		case a == "no-op" || a == "read":
			explained = explained || c.Previous != "" // the module renamed the resource
		case a == "delete" && formerSaltDropped(c.Address, c.Reason):
			explained = true
		case actionWords[a] == "":
			return nil, fmt.Errorf("%s has the action %q, which the watch does not know", c.Address, a)
		case c.Address == "":
			return nil, errors.New("the plan changes a resource and does not name it")
		default:
			out = append(out, cloudwatch.Change{Address: c.Address, Action: actionWords[a]})
		}
	}
	for _, o := range plan.Outputs {
		if a := strings.Join(o.Actions, ","); a != "" && a != "no-op" {
			explained = true
		}
	}
	for _, c := range plan.Drift {
		a := strings.Join(c.Change.Actions, ",")
		if exit != 2 || a == "no-op" || a == "read" || slices.ContainsFunc(out, func(o cloudwatch.Change) bool { return o.Address == c.Address }) {
			continue // one renamed is listed here too, and one an apply changes is named above
		}
		if c.Address == "" {
			return nil, errors.New("the plan finds a resource changed at the cloud and does not name it")
		}
		out = append(out, cloudwatch.Change{Address: c.Address, Action: keptDrift})
	}
	switch {
	case exit == 0 && len(out) > 0:
		return nil, errors.New("tofu plan found no change and its plan holds one")
	case exit == 2 && len(out) == 0 && !explained:
		return nil, errors.New("tofu plan found a change and its plan names none")
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out, nil
}

// watchPlan plans the module in dir on the state t with the variables vars and
// applies nothing. It reads the state before and after the plan: one that
// another program wrote in between makes the plan one of neither state.
func (p *pivot) watchPlan(ctx context.Context, dir string, t target, vars []byte) ([]cloudwatch.Change, error) {
	before, err := p.pull(ctx, t)
	if err != nil {
		return nil, err
	}
	if before == nil {
		// Planned on nothing, the whole cloud would read as still to be created.
		return nil, fmt.Errorf("the Sovereign's bucket holds no state at %s", t.key)
	}
	was, err := before.state()
	if err != nil {
		return nil, err
	}
	if err := p.initModule(ctx, dir, t.key, "watch-"+t.dir+".json", vars); err != nil {
		return nil, err
	}
	file := filepath.Join(p.work, "watch-"+t.dir+".bin")
	_, code, err := p.tofuRun(ctx, dir, []int{0, 2}, "plan", "-input=false", "-lock=false", "-detailed-exitcode", "-out="+file)
	if err != nil {
		return nil, err
	}
	show, _, err := p.tofuRun(ctx, dir, []int{0}, "show", "-json", file)
	if err != nil {
		return nil, err
	}
	changes, err := changesOf(code, show)
	if err != nil {
		return nil, err
	}
	after, err := p.pull(ctx, t)
	if err != nil {
		return nil, err
	}
	if after == nil {
		return nil, fmt.Errorf("the state at %s went away while it was planned", t.key)
	}
	is, err := after.state()
	if err != nil {
		return nil, err
	}
	if is != was {
		return nil, fmt.Errorf("the state at %s was changed while it was planned; the next run plans it again", t.key)
	}
	return changes, nil
}

// watchFirst plans the cloud the Sovereign was founded on with the inputs of
// its Workspace, as they are: the plain ones and the ones of the secret store,
// which hold the key the Sovereign uses now.
func (p *pivot) watchFirst(ctx context.Context) ([]cloudwatch.Change, error) {
	plain, err := p.d.cluster.configMap(ctx, baseNamespace, inputsName)
	if err != nil {
		return nil, fmt.Errorf("read the ConfigMap %s/%s: %w", baseNamespace, inputsName, err)
	}
	rec, err := p.kv.get(ctx, baseSecretPath)
	if err != nil {
		return nil, fmt.Errorf("read %s/%s: %w", kvMount, baseSecretPath, err)
	}
	secret, _ := rec[cloudvalues.Key].(string)
	p.hide(allStrings([]byte(secret)))
	vars := map[string]interface{}{}
	for _, in := range []struct{ name, raw string }{
		{"the ConfigMap " + baseNamespace + "/" + inputsName, plain[plainInputsKey]},
		{kvMount + "/" + baseSecretPath, secret},
	} {
		doc, err := variablesOf([]byte(in.raw))
		if err != nil {
			return nil, fmt.Errorf("%s holds no inputs of the first cloud", in.name)
		}
		for k, v := range doc {
			vars[k] = v
		}
	}
	b, err := json.Marshal(vars)
	if err != nil {
		return nil, err
	}
	dir, err := p.fetchTree(ctx)
	if err != nil {
		return nil, err
	}
	return p.watchPlan(ctx, dir, baseTarget(), b)
}

// watchGroup plans a further cloud, its base and each of its bootstrap units,
// with the variables the pivot kept and the key at the Sovereign's own path.
// No Workspace watches or corrects any of them.
func (p *pivot) watchGroup(ctx context.Context, g CloudGroup) ([]cloudwatch.Change, error) {
	pack, err := p.groupPack(ctx, g)
	if err != nil {
		return nil, err
	}
	own, held, err := p.storedKey(ctx, g.Provider, pack)
	if err != nil {
		return nil, err
	}
	if !held {
		return nil, fmt.Errorf("%s/%s holds no key of this cloud", kvMount, OwnKeyPath(g.Provider))
	}
	ts := g.targets(p.kit.deploymentID)
	changes, err := p.watchRun(ctx, g, pack, pack, g.BaseName(), ts[0], own)
	if err != nil {
		return nil, err
	}
	for i, u := range g.Units {
		more, err := p.watchRun(ctx, g, pack, filepath.Join(pack, "day2", u), g.UnitName(u), ts[i+1], own)
		if err != nil {
			return nil, fmt.Errorf("the bootstrap unit %s: %w", u, err)
		}
		for _, c := range more {
			changes = append(changes, cloudwatch.Change{Address: u + ": " + c.Address, Action: c.Action})
		}
	}
	return changes, nil
}

// watchRun plans one bootstrap run of the cloud g: the module in dir on the
// state t, with the variables kept under name and the key own.
func (p *pivot) watchRun(ctx context.Context, g CloudGroup, pack, dir, name string, t target, own map[string]string) ([]cloudwatch.Change, error) {
	path := GroupInputsPath(name)
	rec, err := p.kv.get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("read %s/%s: %w", kvMount, path, err)
	}
	raw, _ := rec["variables"].(string)
	p.hide(secretLeaves([]byte(raw)))
	doc, err := variablesOf([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("%s/%s holds no variables of this cloud", kvMount, path)
	}
	fields, err := profileCredentials(pack)
	if err != nil {
		return nil, err
	}
	// The variables hold the key of the time they were kept. One that was
	// replaced since gives way to the key at the Sovereign's own path.
	boot, err := heldParts(g.Provider, fields, doc)
	if err != nil {
		return nil, err
	}
	vars, err := placeKey(ctx, p.groupPlace(g, pack, dir), []byte(raw), boot, own)
	if err != nil {
		return nil, err
	}
	if vars, err = p.asClosed(&g, vars); err != nil {
		return nil, err
	}
	return p.watchPlan(ctx, dir, t, vars)
}

// hide cuts the values of secret variables out of everything the run says. A
// value of fewer than 8 characters is no secret of a cloud, and cutting a short
// word would make the address of a resource unreadable.
func (p *pivot) hide(values []string) {
	for _, v := range values {
		if len(v) >= 8 {
			p.red.add(v)
		}
	}
}

// cleanText is s without a secret of the run in any form a program prints one:
// as it is, one line of it, escaped for JSON or for an address, in base64.
func (r *redactor) cleanText(s string) string {
	all := &redactor{}
	for _, v := range r.secrets {
		all.add(v, url.QueryEscape(v), url.PathEscape(v), base64.StdEncoding.EncodeToString([]byte(v)),
			base64.RawURLEncoding.EncodeToString([]byte(v)), base64.URLEncoding.EncodeToString([]byte(v)))
		for _, html := range []bool{true, false} { // "<", ">" and "&" are escaped by some programs only
			var b bytes.Buffer
			e := json.NewEncoder(&b)
			e.SetEscapeHTML(html)
			if e.Encode(v) == nil {
				all.add(strings.Trim(b.String(), "\"\n"))
			}
		}
		if lines := strings.Split(v, "\n"); len(lines) > 1 {
			for _, l := range lines {
				if l = strings.TrimSpace(l); len(l) >= 8 {
					all.add(l)
				}
			}
		}
	}
	return all.clean(s)
}

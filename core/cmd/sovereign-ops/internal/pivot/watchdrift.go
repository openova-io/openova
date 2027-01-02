package pivot

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/cloudwatch"
)

// A plan also lists every resource that stands otherwise at the cloud than the
// state says, its drift, and mostly exits 0 with it: an apply would leave a
// firewall rule somebody added, because the module declares nothing against it.
// A cloud nobody touched can list drift too, for instance a firewall whose state
// was written before its separate rules were made. So drift is held against the
// drift the first plan of the state listed, and only what is new or other is a
// difference.

const (
	// leftAsIs is what an apply would do to a resource that changed at the cloud
	// while the module declares nothing against the change.
	leftAsIs = "left as it now is"
	// atTheCloud comes before the names of the attributes that changed.
	atTheCloud = ", changed at the cloud since the last apply: "
	// goneAtCloud is said of a resource that is no longer there.
	goneAtCloud = ", it is gone at the cloud"
	// goneMark is the attribute name of a resource that is gone.
	goneMark = "(gone)"
)

// drifted is one resource a plan lists as changed at the cloud.
type drifted struct {
	kind, address string
	kept          string // the address the state has for it, which a release may rename
	before, after map[string]interface{}
}

// seen is what one plan of one state of a cloud found.
type seen struct {
	unit     string // the bootstrap unit, empty for the base
	state    string // stands for the state the plan was made on
	declared []cloudwatch.Change
	drift    []fingerprint
	// waits has a print of each declared change, by its address (waitsOf).
	waits map[string]string
}

// accepted says that an owner accepted the declared change at address as it is
// now: it may wait for an apply.
func (s seen) accepted(b *cloudwatch.Begin, address string) bool {
	print := s.waits[address]
	return print != "" && b != nil && b.Waits[address] == print
}

// waiting are the declared changes of s that no owner accepted.
func (s seen) waiting(b *cloudwatch.Begin) []cloudwatch.Change {
	return slices.DeleteFunc(slices.Clone(s.declared), func(c cloudwatch.Change) bool { return s.accepted(b, c.Address) })
}

// fingerprint is the drift of one resource: for each attribute that stands
// otherwise a print of its value at the cloud.
type fingerprint struct {
	address, kept string
	prints        map[string]string
	// undone are the attributes an apply would change, and so not leave.
	undone map[string]bool
}

// news are the attributes of d that did not stand so at the begin b.
func (d fingerprint) news(b *cloudwatch.Begin) []string {
	var names []string
	for name, print := range d.prints {
		if b == nil || b.Stood[d.kept][name] != print {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// against are the differences of a plan to the begin b of its state: what the
// module declares otherwise, and drift that did not stand at the begin. What an
// owner accepted is none, and its print covers what the apply would put back.
func (s seen) against(b *cloudwatch.Begin) []cloudwatch.Change {
	at := ""
	if s.unit != "" {
		at = s.unit + ": "
	}
	var out []cloudwatch.Change
	for _, c := range s.waiting(b) {
		out = append(out, cloudwatch.Change{Address: at + c.Address, Action: c.Action})
	}
	for _, d := range s.drift {
		names := d.news(b)
		if s.accepted(b, d.address) {
			names = slices.DeleteFunc(names, func(name string) bool { return d.undone[name] })
		}
		if len(names) == 0 {
			continue
		}
		does, said := leftAsIs, atTheCloud+strings.Join(names, ", ")
		if names[0] == goneMark {
			does, said = actionWords["forget"], goneAtCloud
		}
		if i := slices.IndexFunc(out, func(c cloudwatch.Change) bool { return c.Address == at+d.address }); i >= 0 {
			out[i].Action += said
			continue
		}
		out = append(out, cloudwatch.Change{Address: at + d.address, Action: does + said})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out
}

// begin is what stands at the first plan s of a state. An attribute that an apply
// would put back does not count as standing: it is named as long as the module
// declares it otherwise, and has to be named also when the module no longer does.
func (s seen) begin() cloudwatch.Begin {
	b := cloudwatch.Begin{Unit: s.unit, State: s.state}
	for _, d := range s.drift {
		stood := maps.Clone(d.prints)
		maps.DeleteFunc(stood, func(name, _ string) bool { return d.undone[name] })
		if len(stood) == 0 {
			continue
		}
		if b.Stood == nil {
			b.Stood = map[string]map[string]string{}
		}
		b.Stood[d.kept] = stood
	}
	return b
}

// compare holds the plans of a cloud against the record before it. Each state
// has its own begin, for an apply writes one state alone. What stands is taken
// from the first plan of a state, also from one that holds a declared change: a
// port opened after that plan stays a difference when the declared change goes
// away without an apply. Only the time of the begin waits for a plan that would
// change nothing declared but what an owner accepted. After an apply the state is another one and begins
// again. since is when the watch of the whole cloud began: empty while one of its
// states waits for that time.
func compare(plans []seen, prev *cloudwatch.Record, now string) (changes []cloudwatch.Change, begins []cloudwatch.Begin, since string) {
	all := true
	for _, s := range plans {
		b := s.begin()
		if prev != nil {
			if i := slices.IndexFunc(prev.Begins, func(b cloudwatch.Begin) bool { return b.Unit == s.unit && b.State == s.state }); i >= 0 {
				b = prev.Begins[i]
			}
		}
		// An accepted change that no plan holds any more is a new one if it comes back.
		b.Waits = maps.Clone(b.Waits)
		maps.DeleteFunc(b.Waits, func(address, _ string) bool { return !s.accepted(&b, address) })
		if b.Since == "" && len(s.waiting(&b)) == 0 {
			b.Since = now
		}
		changes = append(changes, s.against(&b)...)
		begins = append(begins, b)
		all = all && b.Since != ""
		since = max(since, b.Since) // RFC 3339 in UTC sorts by time
	}
	if !all {
		since = ""
	}
	return changes, begins, since
}

// watchRules are what a pack says of the attributes of its resources, because a
// provider's schema cannot tell it (infra/providers/_contract/pack.schema.json).
type watchRules struct {
	// AlsoCompared are attributes that no module can set and a hand at the cloud
	// can change, such as the state of a machine.
	AlsoCompared map[string][]string `json:"alsoCompared"`
	// MovesByItself are attributes that a module could set and that the running
	// platform changes by itself: whole ones, such as the volumes attached to a
	// node, or only the items of a list it writes, such as its route to each node.
	MovesByItself map[string]map[string]itemRule `json:"movesByItself"`
}

// known refuses a name the provider does not have, which would compare nothing.
func (r watchRules) known(kinds map[string]block) error {
	names := map[string][]string{}
	for kind, also := range r.AlsoCompared {
		names[kind] = append(names[kind], also...)
	}
	for kind, moves := range r.MovesByItself {
		names[kind] = append(names[kind], slices.Collect(maps.Keys(moves))...)
	}
	for _, kind := range slices.Sorted(maps.Keys(names)) {
		b, ok := kinds[kind]
		if !ok {
			continue // a module need not have every provider of its pack
		}
		slices.Sort(names[kind])
		for _, name := range names[kind] {
			_, attribute := b.Attributes[name]
			if _, inner := b.Blocks[name]; !attribute && !inner {
				return fmt.Errorf("spec.watch of the pack names the attribute %q of %s, which its provider does not have", name, kind)
			}
		}
	}
	return nil
}

// itemRule tells the items of a list that the platform writes: for each field of
// an item the pattern of its value. An item that meets every pattern is not
// compared. Without a field the whole attribute is not.
type itemRule map[string]string

// without is v without what the platform writes, and false when nothing is left
// to compare.
func (r itemRule) without(v interface{}) (interface{}, bool, error) {
	if len(r) == 0 {
		return nil, false, nil
	}
	pats := map[string]*regexp.Regexp{}
	for field, p := range r {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, false, fmt.Errorf("spec.watch.movesByItself of the pack: %w", err)
		}
		pats[field] = re
	}
	items, ok := v.([]interface{})
	if !ok {
		return v, true, nil
	}
	return slices.DeleteFunc(slices.Clone(items), func(e interface{}) bool {
		item, _ := e.(map[string]interface{})
		for field, re := range pats {
			if s, ok := item[field].(string); !ok || !re.MatchString(s) {
				return false
			}
		}
		return true
	}), true, nil
}

func packRules(pack string) (watchRules, error) {
	raw, err := os.ReadFile(filepath.Join(pack, "pack.yaml")) // #nosec G304 -- the pack's file in the run's folder
	if errors.Is(err, fs.ErrNotExist) {
		return watchRules{}, nil
	}
	if err != nil {
		return watchRules{}, fmt.Errorf("read the pack.yaml of the pack: %w", err)
	}
	var doc struct {
		Spec struct {
			Watch watchRules `json:"watch"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return watchRules{}, fmt.Errorf("the pack.yaml of the pack: %w", err)
	}
	return doc.Spec.Watch, nil
}

// block is the part of a provider's schema that says which attributes a module
// can set. One only the cloud sets, such as a time, a status or a counter, moves
// by itself and would raise the alert for ever.
type block struct {
	Attributes map[string]struct {
		Optional bool `json:"optional"`
		Required bool `json:"required"`
	} `json:"attributes"`
	Blocks map[string]struct {
		Block block `json:"block"`
	} `json:"block_types"`
}

// parseSchemas are the resource types of every provider of a module.
func parseSchemas(raw []byte) (map[string]block, error) {
	var doc struct {
		Providers map[string]struct {
			Resources map[string]struct {
				Block block `json:"block"`
			} `json:"resource_schemas"`
		} `json:"provider_schemas"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, errors.New("tofu providers schema -json answered no schema")
	}
	out := map[string]block{}
	for _, p := range doc.Providers {
		for kind, r := range p.Resources {
			out[kind] = r.Block
		}
	}
	return out, nil
}

// settable is v, a value of the block b, without what no module can set.
func settable(v interface{}, b block) interface{} {
	switch v := v.(type) {
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, e := range v {
			out[i] = settable(e, b)
		}
		return out
	case map[string]interface{}:
		out := map[string]interface{}{}
		for name, e := range v {
			if a := b.Attributes[name]; a.Optional || a.Required {
				out[name] = e
			} else if in, ok := b.Blocks[name]; ok {
				out[name] = settable(e, in.Block)
			}
		}
		return out
	}
	return v
}

// plain is v in a form that is the same for the same things at the cloud: a
// cloud answers a list in any order, and providers write an empty value as null,
// as "" or as an empty list. So another order alone is not seen.
func plain(v interface{}) interface{} {
	switch v := v.(type) {
	case string:
		if v == "" {
			return nil
		}
	case []interface{}:
		if len(v) == 0 {
			return nil
		}
		texts := make([]string, len(v))
		for i, e := range v {
			texts[i] = textOf(plain(e))
		}
		sort.Strings(texts)
		return texts
	case map[string]interface{}:
		out := map[string]interface{}{}
		for k, e := range v {
			if p := plain(e); p != nil {
				out[k] = p
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return v
}

// textOf is v as JSON, with the keys of every object in order.
func textOf(v interface{}) string {
	b, _ := json.Marshal(v) // v came out of JSON
	return string(b)
}

// fingerprints are the prints of the attributes of ds that count. A print is
// made with key, which nobody has who cannot read the state: of a plain hash a
// reader of the record could find a short value by trying.
func fingerprints(ds []drifted, kinds map[string]block, rules watchRules, key []byte) ([]fingerprint, error) {
	if err := rules.known(kinds); err != nil {
		return nil, err
	}
	var out []fingerprint
	for _, d := range ds {
		f := fingerprint{address: d.address, kept: d.kept, prints: map[string]string{}}
		if d.after == nil {
			f.prints[goneMark] = printOf(key, f.kept, goneMark, "")
			out = append(out, f)
			continue
		}
		kind, ok := kinds[d.kind]
		if !ok {
			return nil, fmt.Errorf("%s changed at the cloud and no provider of the module has the resource type %q", d.address, d.kind)
		}
		was, _ := settable(d.before, kind).(map[string]interface{})
		is, _ := settable(d.after, kind).(map[string]interface{})
		for _, name := range rules.AlsoCompared[d.kind] {
			was[name], is[name] = d.before[name], d.after[name]
		}
		for name, rule := range rules.MovesByItself[d.kind] {
			for _, at := range []map[string]interface{}{was, is} {
				left, some, err := rule.without(at[name])
				if err != nil {
					return nil, err
				}
				if delete(at, name); some {
					at[name] = left
				}
			}
		}
		for name := range is {
			if now := textOf(plain(is[name])); now != textOf(plain(was[name])) {
				f.prints[name] = printOf(key, f.kept, name, now)
			}
		}
		if len(f.prints) > 0 {
			out = append(out, f)
		}
	}
	return out, nil
}

func printOf(key []byte, parts ...string) string {
	h := hmac.New(sha256.New, key)
	for _, p := range parts {
		_, _ = h.Write([]byte(strconv.Quote(p)))
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// watchKey is the key of the prints made on s: a hash of all it holds. The sum
// of a state stands in a ConfigMap and would be no key.
func (s *tfstate) watchKey() ([]byte, error) {
	lines, err := s.content()
	if err != nil {
		return nil, err
	}
	k := sha256.Sum256([]byte("cloud-watch\n" + s.Lineage + "\n" + strconv.FormatUint(s.Serial, 10) + "\n" + strings.Join(lines, "\n")))
	return k[:], nil
}

// driftOf reads the drift a plan lists. Numbers stay as the plan writes them.
func driftOf(show []byte) ([]drifted, error) {
	var plan struct {
		Drift []struct {
			Address  string `json:"address"`
			Previous string `json:"previous_address"`
			Kind     string `json:"type"`
			Change   struct {
				Actions []string               `json:"actions"`
				Before  map[string]interface{} `json:"before"`
				After   map[string]interface{} `json:"after"`
			} `json:"change"`
		} `json:"resource_drift"`
	}
	dec := json.NewDecoder(bytes.NewReader(show))
	dec.UseNumber()
	if err := dec.Decode(&plan); err != nil {
		return nil, errors.New("the drift of the plan cannot be read") // err may quote the plan
	}
	var out []drifted
	for _, c := range plan.Drift {
		if a := strings.Join(c.Change.Actions, ","); a == "no-op" || a == "read" {
			continue // one renamed is listed here too
		}
		if c.Address == "" {
			return nil, errors.New("the plan finds a resource changed at the cloud and does not name it")
		}
		d := drifted{kind: c.Kind, address: c.Address, kept: c.Previous, before: c.Change.Before, after: c.Change.After}
		if d.kept == "" {
			d.kept = d.address
		}
		out = append(out, d)
	}
	return out, nil
}

// watchDrift is the drift the plan show lists, as prints made with key. dir is
// the folder the plan was made in and pack the one that holds its pack.yaml.
func (p *pivot) watchDrift(ctx context.Context, pack, dir string, show, key []byte) ([]fingerprint, error) {
	ds, err := driftOf(show)
	if err != nil || len(ds) == 0 {
		return nil, err
	}
	rules, err := packRules(pack)
	if err != nil {
		return nil, err
	}
	raw, _, err := p.tofuRun(ctx, dir, []int{0}, "providers", "schema", "-json")
	if err != nil {
		return nil, err
	}
	kinds, err := parseSchemas(raw)
	if err != nil {
		return nil, err
	}
	undone, err := undoneBy(show)
	if err != nil {
		return nil, err
	}
	// The key of an instance may be any word, so an address is cleaned as every
	// text that leaves the run.
	for address, names := range undone {
		undone[p.red.cleanText(address)] = names
	}
	for i := range ds {
		ds[i].address, ds[i].kept = p.red.cleanText(ds[i].address), p.red.cleanText(ds[i].kept)
	}
	out, err := fingerprints(ds, kinds, rules, key)
	markUndone(out, undone)
	return out, err
}

// markUndone marks what an apply would change, undone as undoneBy gives it.
func markUndone(out []fingerprint, undone map[string]map[string]bool) {
	for i := range out {
		for name := range out[i].prints {
			if u, ok := undone[out[i].address]; ok && (u == nil || u[name]) {
				if out[i].undone == nil {
					out[i].undone = map[string]bool{}
				}
				out[i].undone[name] = true
			}
		}
	}
}

package releasebuild

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// targetPlaceholder stands, in every rendering of the build, for the value of
// a required valuesFrom entry with a targetPath: one value of the Sovereign
// (a bucket, a region, a credential, the seal stanza) that no file of the kit
// can hold. Flux installs no release whose required object is absent, so the
// chart is never rendered without that value on a Sovereign, and a chart that
// refuses to render without it is right. An optional entry stays unset, the
// state of a Sovereign without its object. A value that no entry of the slot
// brings is not filled in: the chart's refusal still fails the build.
const targetPlaceholder = "set-on-the-sovereign"

// variablesMap is the object whose data a value set is: a targetPath that
// reads one of its keys gets the value of the set, not the placeholder, for a
// chart may accept only some words there (Velero's checksum algorithm).
const variablesMap = "ConfigMap flux-system/sovereign-variables"

// step is one step of a targetPath: a key of a map, or, when list is true, an
// index of a list.
type step struct {
	key   string
	index int
	list  bool
}

// target is a required targetPath of a slot. variable is the key of
// variablesMap that it reads, or "", and values the value of that key per
// value set.
type target struct {
	path     string
	steps    []step
	variable string
	values   []string
}

var (
	targetPart  = regexp.MustCompile(`^([A-Za-z0-9_-]+)((?:\[[0-9]{1,2}\])*)$`)
	targetIndex = regexp.MustCompile(`[0-9]+`)
)

// parseTarget reads a targetPath, a.b[0].c. Any other syntax Helm knows (an
// escape, a list of values) is an error: the build would set another path.
func parseTarget(path string) (target, error) {
	t := target{path: path}
	for _, part := range strings.Split(path, ".") {
		m := targetPart.FindStringSubmatch(part)
		if m == nil {
			return target{}, fmt.Errorf("the build cannot read the targetPath %q (it reads keys and list indices, a.b[0].c)", path)
		}
		t.steps = append(t.steps, step{key: m[1]})
		for _, digits := range targetIndex.FindAllString(m[2], -1) {
			n, err := strconv.Atoi(digits)
			if err != nil {
				return target{}, err
			}
			t.steps = append(t.steps, step{index: n, list: true})
		}
	}
	return t, nil
}

// resolveTargets reads the value of every variable a targetPath names from
// each value set. A set that does not hold it is a problem.
func (k *kitSources) resolveTargets(sets []map[string]string) {
	for _, s := range k.slots {
		for i := range s.targets {
			t := &s.targets[i]
			if t.variable == "" {
				continue
			}
			for si, vars := range sets {
				v, ok := vars[t.variable]
				if !ok {
					k.problems = append(k.problems, fmt.Sprintf("%s: value set %d does not hold %s, which the required targetPath %s reads", s.where, si+1, t.variable, t.path))
				}
				t.values = append(t.values, v)
			}
		}
	}
}

// withTargets is values, which were read with value set si, with every
// required targetPath of the slot set over what they hold there, as Flux sets
// it: to the value of its variable, else to the placeholder. values is not
// changed.
func (s *slot) withTargets(si int, values map[string]interface{}) (map[string]interface{}, error) {
	for _, t := range s.targets {
		value := targetPlaceholder
		if t.variable != "" {
			value = t.values[si]
		}
		set, err := setPath(values, t.steps, value)
		if err != nil {
			return nil, fmt.Errorf("the targetPath %s: %w", t.path, err)
		}
		values = set.(map[string]interface{})
	}
	return values, nil
}

// setPath is node with value at steps; the maps and lists on the
// way are copied, and made where node has none.
func setPath(node interface{}, steps []step, value string) (interface{}, error) {
	if len(steps) == 0 {
		return value, nil
	}
	s := steps[0]
	if s.list {
		old, ok := node.([]interface{})
		if !ok && node != nil {
			return nil, fmt.Errorf("the values hold no list where it reads index %d", s.index)
		}
		out := append([]interface{}(nil), old...)
		for len(out) <= s.index {
			out = append(out, nil)
		}
		child, err := setPath(out[s.index], steps[1:], value)
		out[s.index] = child
		return out, err
	}
	old, ok := node.(map[string]interface{})
	if !ok && node != nil {
		return nil, fmt.Errorf("the values hold no map where it reads the key %s", s.key)
	}
	out := make(map[string]interface{}, len(old)+1)
	for k, v := range old {
		out[k] = v
	}
	child, err := setPath(out[s.key], steps[1:], value)
	out[s.key] = child
	return out, err
}

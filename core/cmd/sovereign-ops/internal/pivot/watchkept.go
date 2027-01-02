package pivot

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/cloudwatch"
)

// An apply reads the cloud and writes what it finds into the state. A port
// somebody opened, against which the module declares nothing, stays open and no
// plan lists it again. So the watch keeps such a change as a difference of its
// own, until an owner accepts it.

// keptBy is what an owner reads of such a change.
const keptBy = "left as it now is, and an apply took the change at the cloud into the state: "

// maxName is the length of the name of an owner in the record, in characters.
const maxName = 200

// carry is what follows from the plans for the changes at the cloud that an
// apply would leave: the open ones, which the plans list, and the kept ones.
// begins are the begins the plans were held against and prev the record before.
func carry(plans []seen, begins []cloudwatch.Begin, prev *cloudwatch.Record, now string) ([]cloudwatch.Open, []cloudwatch.Kept) {
	var open []cloudwatch.Open
	var kept []cloudwatch.Kept
	var before []cloudwatch.Open
	if prev != nil {
		before = prev.Open
		// One whose state was written since, or is planned no more, was applied.
		kept = cloudwatch.Keep(prev.Kept, slices.DeleteFunc(slices.Clone(before), func(o cloudwatch.Open) bool {
			return slices.ContainsFunc(plans, func(s seen) bool { return s.unit == o.Unit && s.state == o.State })
		}))
	}
	for _, s := range plans {
		var b *cloudwatch.Begin
		if i := slices.IndexFunc(begins, func(b cloudwatch.Begin) bool { return b.Unit == s.unit && b.State == s.state }); i >= 0 {
			b = &begins[i]
		}
		for _, d := range s.drift {
			o := cloudwatch.Open{Unit: s.unit, State: s.state, Address: d.address, Was: d.kept, Since: now, Prints: map[string]string{}}
			for _, name := range d.news(b) {
				if !d.undone[name] {
					o.Prints[name] = d.prints[name]
				}
			}
			if len(o.Prints) == 0 {
				continue
			}
			if i := slices.IndexFunc(before, func(p cloudwatch.Open) bool {
				return p.Unit == o.Unit && p.State == o.State && p.Was == o.Was
			}); i >= 0 {
				o.Since = before[i].Since
			}
			open = append(open, o)
		}
	}
	return open, kept
}

// withKept is changes with the kept ones in front, because a record that is cut
// must not lose what no plan will name again.
func withKept(changes []cloudwatch.Change, kept []cloudwatch.Kept) []cloudwatch.Change {
	var out []cloudwatch.Change
	for _, k := range kept {
		at := k.Address
		if k.Unit != "" {
			at = k.Unit + ": " + at
		}
		c := cloudwatch.Change{Address: at, Action: keptBy + strings.Join(k.Attributes, ", ")}
		changes = slices.DeleteFunc(slices.Clone(changes), func(o cloudwatch.Change) bool {
			if o.Address != at {
				return false
			}
			c.Action += "; " + o.Action
			return true
		})
		out = append(out, c)
	}
	return append(out, changes...)
}

// waitingOf are the declared changes the record names, for an owner to accept.
func waitingOf(plans []seen, begins []cloudwatch.Begin) []cloudwatch.Waiting {
	var out []cloudwatch.Waiting
	for i, s := range plans {
		for _, c := range s.waiting(&begins[i]) {
			if print := s.waits[c.Address]; print != "" {
				out = append(out, cloudwatch.Waiting{Unit: s.unit, State: s.state, Address: c.Address, Action: c.Action, Print: print})
			}
		}
	}
	return out
}

// accept is prev after the word of an owner that stands in it: what the record
// named to him is no difference any more. The kept changes go, and the open ones
// stand from now on as if they had at the begin, each with its value, so another
// value is a difference again. A change that is declared and not applied waits:
// it counts again when it is another one, and after an apply that left it. A
// word without a name is not carried out.
func (p *pivot) accept(prev *cloudwatch.Record, now string) *cloudwatch.Record {
	if prev == nil || prev.Accept == nil {
		return prev
	}
	r := *prev
	r.Accept = nil
	by := []rune(strings.Join(strings.Fields(p.red.cleanText(prev.Accept.By)), " "))
	if len(by) == 0 {
		return &r
	}
	r.Begins = slices.Clone(prev.Begins)
	r.Open = nil
	done := slices.Clone(prev.Kept)
	for _, o := range prev.Open {
		i := slices.IndexFunc(r.Begins, func(b cloudwatch.Begin) bool { return b.Unit == o.Unit && b.State == o.State })
		if i < 0 {
			r.Open = append(r.Open, o) // nothing to hold it against: it stays a difference
			continue
		}
		stood := map[string]map[string]string{}
		maps.Copy(stood, r.Begins[i].Stood)
		was := map[string]string{}
		maps.Copy(was, stood[o.Was])
		maps.Copy(was, o.Prints)
		stood[o.Was] = was
		r.Begins[i].Stood = stood
		done = cloudwatch.Keep(done, []cloudwatch.Open{o})
	}
	r.Kept, r.Waiting = nil, nil
	a := cloudwatch.Accepted{By: string(by[:min(len(by), maxName)]), At: now}
	for _, k := range done {
		at := k.Address
		if k.Unit != "" {
			at = k.Unit + ": " + at
		}
		a.Changes = append(a.Changes, cloudwatch.Change{Address: at, Action: strings.Join(k.Attributes, ", ")})
	}
	for _, c := range prev.Waiting {
		i := slices.IndexFunc(r.Begins, func(b cloudwatch.Begin) bool { return b.Unit == c.Unit && b.State == c.State })
		if i < 0 {
			continue
		}
		waits := map[string]string{c.Address: c.Print}
		for address, print := range r.Begins[i].Waits {
			if address != c.Address {
				waits[address] = print
			}
		}
		r.Begins[i].Waits = waits
		at := c.Address
		if c.Unit != "" {
			at = c.Unit + ": " + at
		}
		a.Changes = append(a.Changes, cloudwatch.Change{Address: at, Action: "would be " + c.Action})
	}
	r.Accepted = append(slices.Clone(prev.Accepted), a)
	r.Accepted = r.Accepted[max(0, len(r.Accepted)-cloudwatch.MaxAccepted):]
	return &r
}

// waitsOf has a print of each change an apply of the plan show would make, by its
// address: its action, every value it would write with the one that stands there
// now, and what the drift says of attributes it would put back. So whatever
// somebody does to them afterwards makes another print. Of a resource that would
// go only its id counts, for the rest may move by itself.
func (p *pivot) waitsOf(show []byte, drift []fingerprint, key []byte) (map[string]string, error) {
	var plan struct {
		Changes []struct {
			Address string `json:"address"`
			Change  struct {
				Actions []string               `json:"actions"`
				Before  map[string]interface{} `json:"before"`
				After   map[string]interface{} `json:"after"`
			} `json:"change"`
		} `json:"resource_changes"`
	}
	if err := json.Unmarshal(show, &plan); err != nil {
		return nil, errors.New("the changes of the plan cannot be read") // err may quote the plan
	}
	parts := map[string][]string{}
	for _, c := range plan.Changes {
		a := strings.Join(c.Change.Actions, ",")
		if actionWords[a] == "" {
			continue
		}
		at := p.red.cleanText(c.Address)
		parts[at] = append(parts[at], a)
		if a != "create" && a != "update" {
			parts[at] = append(parts[at], textOf(c.Change.Before["id"]))
		}
		names := map[string]interface{}{}
		maps.Copy(names, c.Change.After)
		if a == "update" {
			maps.Copy(names, c.Change.Before) // one that is not known before the apply is not in After
		}
		for _, name := range slices.Sorted(maps.Keys(names)) {
			is, will := textOf(plain(c.Change.Before[name])), textOf(plain(c.Change.After[name]))
			if is != will {
				parts[at] = append(parts[at], name, is, will)
			}
		}
	}
	for _, d := range drift {
		if _, ok := parts[d.address]; !ok {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(d.undone)) {
			parts[d.address] = append(parts[d.address], name, d.prints[name])
		}
	}
	out := map[string]string{}
	for at, of := range parts {
		out[at] = printOf(key, append([]string{"waits", at}, of...)...)
	}
	return out, nil
}

// undoneBy is, for each resource an apply of the plan would touch, the
// attributes it would change, nil for all of them. What somebody did to these
// does not outlive the apply.
func undoneBy(show []byte) (map[string]map[string]bool, error) {
	var plan struct {
		Changes []struct {
			Address string `json:"address"`
			Change  struct {
				Actions []string               `json:"actions"`
				Before  map[string]interface{} `json:"before"`
				After   map[string]interface{} `json:"after"`
			} `json:"change"`
		} `json:"resource_changes"`
	}
	if err := json.Unmarshal(show, &plan); err != nil {
		return nil, errors.New("the changes of the plan cannot be read") // err may quote the plan
	}
	out := map[string]map[string]bool{}
	for _, c := range plan.Changes {
		switch strings.Join(c.Change.Actions, ",") {
		case "no-op", "read", "forget":
			continue
		case "update":
			names := map[string]bool{}
			for name, is := range c.Change.Before {
				if !reflect.DeepEqual(is, c.Change.After[name]) {
					names[name] = true
				}
			}
			for name, will := range c.Change.After {
				if !reflect.DeepEqual(will, c.Change.Before[name]) {
					names[name] = true
				}
			}
			out[c.Address] = names
		default:
			out[c.Address] = nil
		}
	}
	return out, nil
}

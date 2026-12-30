package providergroup

import (
	"encoding/json"
	"fmt"
	"maps"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// stateOutput is one output of an OpenTofu state: value, type, sensitive.
type stateOutput map[string]json.RawMessage

// MergeStates merges the OpenTofu states of a deployment's provider groups
// into one, the first group's state as the base. The resources of every group
// follow one another in group order. An output only a later group has is
// added. network_registry (a JSON object as text) gets the regions of every
// group concatenated in group order, the smallest mtu and the separation of
// the joined regions (provisioner.RegionSeparation). day2_facts (a map
// of strings) gets, for a key whose values are JSON objects (the per-region
// keys), the union of the objects, the first group's entries winning. Every
// other value is the first group's.
func MergeStates(states [][]byte) ([]byte, error) {
	var base map[string]json.RawMessage
	if err := json.Unmarshal(states[0], &base); err != nil {
		return nil, fmt.Errorf("merge the provider groups' states: group 0: %w", err)
	}
	resources, outputs, err := stateParts(base)
	if err != nil {
		return nil, fmt.Errorf("merge the provider groups' states: group 0: %w", err)
	}
	for i, raw := range states[1:] {
		var st map[string]json.RawMessage
		if err := json.Unmarshal(raw, &st); err != nil {
			return nil, fmt.Errorf("merge the provider groups' states: group %d: %w", i+1, err)
		}
		res, outs, err := stateParts(st)
		if err != nil {
			return nil, fmt.Errorf("merge the provider groups' states: group %d: %w", i+1, err)
		}
		resources = append(resources, res...)
		for name, out := range outs {
			have, ok := outputs[name]
			if !ok {
				outputs[name] = out
				continue
			}
			if outputs[name], err = mergeStateOutput(name, have, out); err != nil {
				return nil, fmt.Errorf("merge the provider groups' states: group %d: %w", i+1, err)
			}
		}
	}
	if base["resources"], err = json.Marshal(resources); err != nil {
		return nil, err
	}
	if base["outputs"], err = json.Marshal(outputs); err != nil {
		return nil, err
	}
	return json.Marshal(base)
}

// stateParts returns the resources and the outputs of a decoded state.
func stateParts(st map[string]json.RawMessage) ([]json.RawMessage, map[string]stateOutput, error) {
	resources := []json.RawMessage{}
	if r, ok := st["resources"]; ok && string(r) != "null" {
		if err := json.Unmarshal(r, &resources); err != nil {
			return nil, nil, fmt.Errorf("resources: %w", err)
		}
	}
	outputs := map[string]stateOutput{}
	if o, ok := st["outputs"]; ok && string(o) != "null" {
		if err := json.Unmarshal(o, &outputs); err != nil {
			return nil, nil, fmt.Errorf("outputs: %w", err)
		}
	}
	return resources, outputs, nil
}

// mergeStateOutput merges the output name of a later group, b, into a.
func mergeStateOutput(name string, a, b stateOutput) (stateOutput, error) {
	var (
		value json.RawMessage
		err   error
	)
	switch name {
	case "network_registry":
		value, err = mergeRegistryValue(a["value"], b["value"])
	case "day2_facts":
		value, err = mergeFactsValue(a["value"], b["value"])
	default:
		return a, nil
	}
	if err != nil {
		return nil, fmt.Errorf("output %s: %w", name, err)
	}
	out := maps.Clone(a)
	out["value"] = value
	return out, nil
}

// mergeRegistryValue merges two values of the output network_registry, each a
// JSON object as text: regions concatenated, the smallest mtu, the separation
// of the concatenated regions, any other key the first value's.
func mergeRegistryValue(a, b json.RawMessage) (json.RawMessage, error) {
	var as, bs string
	if err := json.Unmarshal(a, &as); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &bs); err != nil {
		return nil, err
	}
	var ao, bo map[string]json.RawMessage
	if err := json.Unmarshal([]byte(as), &ao); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(bs), &bo); err != nil {
		return nil, err
	}
	if ao == nil {
		ao = map[string]json.RawMessage{}
	}
	var ar, br []json.RawMessage
	if r, ok := ao["regions"]; ok {
		if err := json.Unmarshal(r, &ar); err != nil {
			return nil, fmt.Errorf("regions: %w", err)
		}
	}
	if r, ok := bo["regions"]; ok {
		if err := json.Unmarshal(r, &br); err != nil {
			return nil, fmt.Errorf("regions: %w", err)
		}
	}
	if len(ar)+len(br) > 0 {
		regions, err := json.Marshal(append(ar, br...))
		if err != nil {
			return nil, err
		}
		ao["regions"] = regions
		var joined []any
		if err := json.Unmarshal(regions, &joined); err != nil {
			return nil, fmt.Errorf("regions: %w", err)
		}
		if ao["regionSeparation"], err = json.Marshal(provisioner.RegionSeparation(joined)); err != nil {
			return nil, err
		}
	}
	if bm, ok := bo["mtu"]; ok {
		var x, y float64
		am, have := ao["mtu"]
		if !have || (json.Unmarshal(am, &x) == nil && json.Unmarshal(bm, &y) == nil && y < x) {
			ao["mtu"] = bm
		}
	}
	for k, v := range bo {
		if _, ok := ao[k]; !ok {
			ao[k] = v
		}
	}
	doc, err := json.Marshal(ao)
	if err != nil {
		return nil, err
	}
	return json.Marshal(string(doc))
}

// mergeFactsValue merges two values of the output day2_facts, each a map of
// strings: a key only b has is added; for a key whose two values are JSON
// objects the objects are united, a's entries winning; any other value is a's.
func mergeFactsValue(a, b json.RawMessage) (json.RawMessage, error) {
	var af, bf map[string]string
	if err := json.Unmarshal(a, &af); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &bf); err != nil {
		return nil, err
	}
	if af == nil {
		af = map[string]string{}
	}
	for key, bv := range bf {
		av, ok := af[key]
		if !ok {
			af[key] = bv
			continue
		}
		var ao, bo map[string]json.RawMessage
		if json.Unmarshal([]byte(av), &ao) != nil || json.Unmarshal([]byte(bv), &bo) != nil || ao == nil || bo == nil {
			continue
		}
		for r, v := range bo {
			if _, ok := ao[r]; !ok {
				ao[r] = v
			}
		}
		doc, err := json.Marshal(ao)
		if err != nil {
			return nil, err
		}
		af[key] = string(doc)
	}
	return json.Marshal(af)
}

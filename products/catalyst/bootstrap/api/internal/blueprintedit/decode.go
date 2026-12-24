package blueprintedit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"unicode/utf8"

	yamlv3 "gopkg.in/yaml.v3"
	sigsyaml "sigs.k8s.io/yaml"
)

var errSecondDocument = errors.New("blueprint.yaml holds more than one YAML document; a card is one document")

// DecodeCard decodes a card for a check, and refuses every document that two
// YAML decoders can read as two different cards: the catalog service decodes the
// committed bytes with another library than this package, and what was checked
// must be what is served. The syntax the libraries treat differently (a byte-order
// mark, merge keys, anchors, a repeated key, a second document) is refused by
// name; for the rest both results are compared.
func DecodeCard(raw []byte) (map[string]interface{}, error) {
	if !utf8.Valid(raw) || bytes.HasPrefix(raw, []byte("\uFEFF")) {
		return nil, errors.New("blueprint.yaml must be UTF-8 text without a byte-order mark")
	}
	dec := yamlv3.NewDecoder(bytes.NewReader(raw))
	var node yamlv3.Node
	if err := dec.Decode(&node); errors.Is(err, io.EOF) {
		return nil, nil // an empty file: the caller names the first missing field
	} else if err != nil {
		return nil, fmt.Errorf("blueprintYaml parse: %w", err)
	}
	if err := dec.Decode(new(yamlv3.Node)); err == nil {
		return nil, errSecondDocument
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("blueprintYaml parse: %w", err)
	}
	if err := checkNode(&node); err != nil {
		return nil, err
	}
	var doc map[string]interface{}
	if err := node.Decode(&doc); err != nil { // refuses a repeated key
		return nil, fmt.Errorf("blueprintYaml parse: %w", err)
	}
	served, err := AsServed(raw)
	if err != nil {
		return nil, err
	}
	a, errA := plain(doc)
	b, errB := plain(served)
	if err := errors.Join(errA, errB); err != nil {
		return nil, fmt.Errorf("blueprint.yaml has a key or a value that JSON cannot hold: %w", err)
	}
	if at, differ := difference(a, b, ""); differ {
		return nil, fmt.Errorf("blueprint.yaml%s is not the same value for every YAML reader; put it in quotes, or write true or false", at)
	}
	return doc, nil
}

// AsServed decodes a card with the library of the catalog service, so the result
// is the card as the catalog serves it.
func AsServed(raw []byte) (map[string]interface{}, error) {
	js, err := sigsyaml.YAMLToJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("blueprintYaml parse: %w", err)
	}
	var doc map[string]interface{}
	if err := yamlv3.Unmarshal(js, &doc); err != nil { // JSON is YAML; this keeps an integer an integer
		return nil, fmt.Errorf("blueprintYaml parse: %w", err)
	}
	return doc, nil
}

func checkNode(n *yamlv3.Node) error {
	if n.Anchor != "" || n.Kind == yamlv3.AliasNode {
		return fmt.Errorf("blueprint.yaml line %d has a YAML anchor or alias; write the value out", n.Line)
	}
	for i, c := range n.Content {
		if n.Kind == yamlv3.MappingNode && i%2 == 0 && c.Value == "<<" {
			return fmt.Errorf("blueprint.yaml line %d has a YAML merge key (<<); write the fields out", c.Line)
		}
		if err := checkNode(c); err != nil {
			return err
		}
	}
	return nil
}

func plain(doc map[string]interface{}) (out interface{}, err error) {
	js, err := json.Marshal(doc)
	if err == nil {
		err = json.Unmarshal(js, &out)
	}
	return out, err
}

// difference returns the path of the first value that differs.
func difference(a, b interface{}, at string) (string, bool) {
	ma, okA := a.(map[string]interface{})
	mb, okB := b.(map[string]interface{})
	if okA && okB {
		keys := make([]string, 0, len(ma)+len(mb))
		for k := range ma {
			keys = append(keys, k)
		}
		for k := range mb {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range slices.Compact(keys) {
			va, inA := ma[k]
			vb, inB := mb[k]
			if inA != inB {
				return at + "." + k, true
			}
			if where, differ := difference(va, vb, at+"."+k); differ {
				return where, true
			}
		}
		return "", false
	}
	la, okA := a.([]interface{})
	lb, okB := b.([]interface{})
	if okA && okB && len(la) == len(lb) {
		for i := range la {
			if where, differ := difference(la[i], lb[i], fmt.Sprintf("%s[%d]", at, i)); differ {
				return where, true
			}
		}
		return "", false
	}
	return at, !reflect.DeepEqual(a, b)
}

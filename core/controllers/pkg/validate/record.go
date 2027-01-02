package validate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// The record of an Application is what the platform keeps, outside Git, about
// what it wrote into the Application's file itself: one digest for the name of
// the Blueprint and one for each value of the parameters. The platform's API
// writes it before it commits; the application-controller asks it about the
// names PlatformParameters gives and about a Blueprint that is not listed.
// A file in the Organization's repository can be written by anyone who may push
// there and looks the same whoever wrote it; the record cannot be written from
// there. It holds digests and no value (ADR-0078).

// RecordName is the name of the ConfigMap, in the platform's own namespace,
// that holds the record of an Application. Its keys are the digests. A
// namespace's name holds no dot, so two Applications never share a record.
func RecordName(namespace, application string) string {
	return "application-record." + namespace + "." + application
}

// StandingRecordName is the name of the ConfigMap, beside the records, that
// says that the platform recorded every Application of this namespace that
// stood when the record began to count there. A namespace's name holds no dot,
// so it is no Application's record. The platform's API writes it last; while it
// is missing, a record that is missing proves nothing.
func StandingRecordName(namespace string) string {
	return "application-record." + namespace
}

// Leaf is one value of an Application's parameters.
type Leaf struct {
	Path   string // as Unnamed writes paths, "gateway.host", "bindings[0]"
	Digest string
}

// Leaves are the values of parameters, each with its digest. An object is
// walked into; anything else is one value: a list gives one leaf per element,
// whose digest does not depend on its position, and an empty list is a value of
// its own. An empty object says nothing to a chart and gives no leaf.
func Leaves(blueprint string, parameters interface{}) []Leaf {
	root, ok := exact(parameters).(map[string]interface{})
	if !ok {
		return nil
	}
	var out []Leaf
	add := func(at, name string, value interface{}) {
		out = append(out, Leaf{Path: at, Digest: digest(blueprint, "spec.parameters."+name, value)})
	}
	var walk func(at string, value interface{})
	walk = func(at string, value interface{}) {
		switch v := value.(type) {
		case map[string]interface{}:
			for key, val := range v {
				walk(joinPath(at, key), val)
			}
		case []interface{}:
			for i, val := range v {
				add(fmt.Sprintf("%s[%d]", at, i), at+"[]", val)
			}
			if len(v) == 0 {
				add(at, at, v)
			}
		default:
			add(at, at, v)
		}
	}
	for key, val := range root {
		walk(joinPath("", key), val)
	}
	return out
}

// BlueprintDigest is the digest of the name of an Application's Blueprint.
func BlueprintDigest(blueprint string) string {
	return digest(blueprint, "spec.blueprintRef.name", strings.TrimPrefix(blueprint, "bp-"))
}

// PlatformLeaves are the values of parameters that only the platform may have
// written: those under a name the Blueprint's schema does not give. What
// neither the schema nor PlatformParameters names is refused by Unnamed and is
// among them too.
func PlatformLeaves(blueprint string, configSchema map[string]interface{}, visibility string, parameters interface{}) []Leaf {
	unnamed := Unnamed(configSchema, visibility, parameters)
	if len(unnamed) == 0 {
		return nil
	}
	var out []Leaf
	for _, leaf := range Leaves(blueprint, parameters) {
		for _, path := range unnamed {
			if onOneBranch(splitPath(leaf.Path), splitPath(path)) {
				out = append(out, leaf)
				break
			}
		}
	}
	return out
}

// AtOrBelow reports whether path is parent or lies inside it, both as Leaf
// writes paths.
func AtOrBelow(path, parent string) bool {
	p, above := splitPath(path), splitPath(parent)
	return len(p) >= len(above) && onOneBranch(p, above)
}

// onOneBranch reports whether one path is the other or leads to it. An element
// of a list is one leaf, so an unnamed path may lie inside it.
func onOneBranch(a, b []string) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func digest(blueprint, name string, value interface{}) string {
	b, err := json.Marshal(plainNumbers(value))
	if err != nil {
		b = nil // cannot happen: value came out of a JSON decoder
	}
	sum := sha256.Sum256([]byte(strings.TrimPrefix(blueprint, "bp-") + "\x00" + name + "\x00" + string(b)))
	return hex.EncodeToString(sum[:])
}

// plainNumbers gives one number one spelling: a file in Git says 1.0 or 1e3
// where the cluster's object says 1 or 1000. An integer keeps each digit.
func plainNumbers(value interface{}) interface{} {
	switch v := value.(type) {
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i
		}
		if f, err := v.Float64(); err == nil {
			if i := int64(f); float64(i) == f && i < 1<<53 && i > -(1<<53) {
				return i
			}
			return f
		}
		return v.String()
	case map[string]interface{}:
		out := make(map[string]interface{}, len(v))
		for key, val := range v {
			out[key] = plainNumbers(val)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, val := range v {
			out[i] = plainNumbers(val)
		}
		return out
	}
	return value
}

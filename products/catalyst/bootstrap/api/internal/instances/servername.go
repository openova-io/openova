package instances

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// serverNameMax is the longest PostgreSQL server name an order gets: a CNPG Cluster name has at most 50
// characters, and a server with a second site has a second Cluster, <name>-replica.
const serverNameMax = 42

// NameServer gives an ordered PostgreSQL server a name of its own: it sets instance.name in params, the
// parameters of a new Application app of blueprint, to the Application's name, which is unique in its
// namespace. Without it every server is called by the chart's default, and two orders in one namespace
// collide. A name the order carries is kept, and so is an instance that is no object, for the validation to
// refuse. Other Blueprints get params back unchanged. params and its maps are not written to.
//
// The name is part of the desired state from the first commit on. An Application ordered before carries none,
// nothing adds one later, and its server keeps the chart's default name: a new name is a new, empty server.
func NameServer(blueprint, app string, params map[string]interface{}) map[string]interface{} {
	if !IsPostgres(blueprint) || serverName(params) != "" {
		return params
	}
	return withServerName(params, DefaultServerName(app))
}

// KeepServerName returns next, the parameters that replace those of the Application cur, with the server name
// cur carries when next carries none: an edit that leaves the name out does not rename a running server. A cur
// without a name gets none. next and its maps are not written to.
func KeepServerName(cur *unstructured.Unstructured, next map[string]interface{}) map[string]interface{} {
	blueprint, _, _ := unstructured.NestedString(cur.Object, "spec", "blueprintRef", "name")
	params, _, _ := unstructured.NestedMap(cur.Object, "spec", "parameters")
	name := serverName(params)
	if !IsPostgres(blueprint) || name == "" || serverName(next) != "" {
		return next
	}
	return withServerName(next, name)
}

// IsPostgres reports whether the blueprint id refers to bp-postgres (with or without the `bp-` prefix).
func IsPostgres(name string) bool {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(name)), "bp-") == "postgres"
}

func serverName(params map[string]interface{}) string {
	instance, _ := params["instance"].(map[string]interface{})
	name, _ := instance["name"].(string)
	return strings.TrimSpace(name)
}

// withServerName returns a copy of params with instance.name set; params itself when its instance is no
// object or its name no string.
func withServerName(params map[string]interface{}, name string) map[string]interface{} {
	instance := map[string]interface{}{}
	if raw := params["instance"]; raw != nil {
		given, ok := raw.(map[string]interface{})
		if !ok {
			return params
		}
		for k, v := range given {
			instance[k] = v
		}
		if _, isString := given["name"].(string); given["name"] != nil && !isString {
			return params
		}
	}
	instance["name"] = name
	out := make(map[string]interface{}, len(params)+1)
	for k, v := range params {
		out[k] = v
	}
	out["instance"] = instance
	return out
}

// DefaultServerName is app as the name of a server. Its Services need a name that starts with a letter; a
// name over serverNameMax is cut and ends in a digest of the whole, so two long names stay two names.
func DefaultServerName(app string) string {
	name := app
	if name != "" && name[0] >= '0' && name[0] <= '9' {
		name = "pg-" + name
	}
	if len(name) <= serverNameMax {
		return name
	}
	sum := sha256.Sum256([]byte(app))
	return strings.TrimRight(name[:serverNameMax-9], "-") + "-" + hex.EncodeToString(sum[:])[:8]
}

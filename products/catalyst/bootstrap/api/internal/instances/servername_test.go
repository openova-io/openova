package instances

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type object = map[string]interface{}

// TestNameServer — an order of a PostgreSQL server without a name gets the Application's; a name it carries,
// another Blueprint and an instance the validation refuses are left as they are; the caller's maps stay.
func TestNameServer(t *testing.T) {
	long := strings.Repeat("a", 45)
	cases := []struct {
		name, blueprint, app string
		in, want             object
	}{
		{"no parameters", "bp-postgres", "orders-db", object{}, object{"instance": object{"name": "orders-db"}}},
		{"nil parameters, short Blueprint name", "postgres", "orders-db", nil, object{"instance": object{"name": "orders-db"}}},
		{"other parameters stay", "bp-postgres", "orders-db", object{"databases": []interface{}{"x"}, "instance": object{"storageSize": "9Gi", "name": ""}},
			object{"databases": []interface{}{"x"}, "instance": object{"storageSize": "9Gi", "name": "orders-db"}}},
		{"a given name stays", "bp-postgres", "orders-db", object{"instance": object{"name": "main"}}, object{"instance": object{"name": "main"}}},
		{"an instance that is no object", "bp-postgres", "orders-db", object{"instance": "x"}, object{"instance": "x"}},
		{"a name that is no string", "bp-postgres", "orders-db", object{"instance": object{"name": int64(7)}}, object{"instance": object{"name": int64(7)}}},
		{"another Blueprint", "bp-valkey", "cache", object{}, object{}},
		{"a leading digit", "bp-postgres", "7shop", object{}, object{"instance": object{"name": "pg-7shop"}}},
		{"42 characters", "bp-postgres", long[:42], object{}, object{"instance": object{"name": long[:42]}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := (&unstructured.Unstructured{Object: object{"p": tc.in}}).DeepCopy().Object["p"]
			if got := NameServer(tc.blueprint, tc.app, tc.in); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("NameServer = %#v, want %#v", got, tc.want)
			}
			if !reflect.DeepEqual(before, interface{}(tc.in)) {
				t.Fatalf("the caller's parameters changed: %#v, were %#v", tc.in, before)
			}
		})
	}
	one, two := serverName(NameServer("bp-postgres", long+"-one", nil)), serverName(NameServer("bp-postgres", long+"-two", nil))
	if one == two || len(one) > serverNameMax || len(two) > serverNameMax || one != serverName(NameServer("bp-postgres", long+"-one", nil)) {
		t.Fatalf("two long names give %q and %q, want two stable names of at most %d characters", one, two, serverNameMax)
	}
}

// TestKeepServerName — an edit without a name keeps the one the Application carries, never adds one to an
// Application that carries none (its server runs under the chart's default), and honours one it names.
func TestKeepServerName(t *testing.T) {
	app := func(blueprint string, params object) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: object{"metadata": object{"name": "orders-db"},
			"spec": object{"blueprintRef": object{"name": blueprint}, "parameters": params}}}
	}
	named := object{"instance": object{"name": "main", "storageSize": "5Gi"}}
	edit := object{"instance": object{"storageSize": "9Gi"}}
	cases := []struct {
		name string
		cur  *unstructured.Unstructured
		next object
		want object
	}{
		{"the name stays", app("bp-postgres", named), edit, object{"instance": object{"name": "main", "storageSize": "9Gi"}}},
		{"an edit without instance", app("bp-postgres", named), object{"paused": true}, object{"paused": true, "instance": object{"name": "main"}}},
		{"a server without a name gets none", app("bp-postgres", object{}), edit, edit},
		{"an edit that names it", app("bp-postgres", named), object{"instance": object{"name": "other"}}, object{"instance": object{"name": "other"}}},
		{"another Blueprint", app("bp-valkey", named), edit, edit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := KeepServerName(tc.cur, tc.next); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("KeepServerName = %#v, want %#v", got, tc.want)
			}
		})
	}
	if !reflect.DeepEqual(edit, object{"instance": object{"storageSize": "9Gi"}}) {
		t.Fatalf("the edit itself changed: %#v", edit)
	}
}

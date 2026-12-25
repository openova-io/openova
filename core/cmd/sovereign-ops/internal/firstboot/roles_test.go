package firstboot

import (
	"context"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// TestK3sArgsFromRoleValuesEqualTheRenderedArguments is the golden of the
// roles field against today's template render: for every layout, the node's
// roles given as values build exactly the arguments the template renders for
// the same roles today.
func TestK3sArgsFromRoleValuesEqualTheRenderedArguments(t *testing.T) {
	for _, name := range layouts(t) {
		t.Run(name, func(t *testing.T) {
			v := loadLayout(t, name)
			roles := []any{}
			if v.Bool("k3s_edge_role") {
				roles = append(roles, "edge")
			}
			delete(v, "k3s_edge_role")
			v["node_roles"] = roles
			if err := checkRoles(v); err != nil {
				t.Fatal(err)
			}
			got := strings.Fields(k3sArgs(v))
			want := strings.Fields(v.Str("k3s_extra_args"))
			if !reflect.DeepEqual(got, want) {
				t.Errorf("arguments from role values differ from the render:\n got %q\nwant %q", got, want)
			}
		})
	}
}

// TestRoleLabelKeyIsTheProgramsConstant: the key comes from the program, the
// value from the field, one label argument per role; no role, no label.
func TestRoleLabelKeyIsTheProgramsConstant(t *testing.T) {
	v := loadLayout(t, "huawei-2-secondary")
	v["node_roles"] = []any{"edge"}
	if err := checkRoles(v); err != nil {
		t.Fatal(err)
	}
	args := k3sArgs(v)
	if n := strings.Count(args, "--node-label="+nodeRoleLabel+"=edge"); n != 1 {
		t.Errorf("%d label arguments for role edge in %q, want 1", n, args)
	}
	v["node_roles"] = []any{}
	if args := k3sArgs(v); strings.Contains(args, nodeRoleLabel) {
		t.Errorf("a label argument with no role: %q", args)
	}
}

func TestBadRolesRefused(t *testing.T) {
	cases := map[string]struct {
		roles any
		want  string
	}{
		"not a list":    {"edge", "values: node_roles is not a list"},
		"not a name":    {[]any{"edge", "Edge!"}, "values: node_roles entry 1 is not a role name"},
		"not a string":  {[]any{7}, "values: node_roles entry 0 is not a role name"},
		"empty string":  {[]any{""}, "values: node_roles entry 0 is not a role name"},
		"label in name": {[]any{"edge,x=y"}, "values: node_roles entry 0 is not a role name"},
		"unknown role":  {[]any{"edge", "storage"}, `values: node_roles entry 1: unknown role "storage" (known roles: edge)`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			err := checkRoles(Values{"node_roles": c.roles})
			if err == nil || err.Error() != c.want {
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
	if err := checkRoles(Values{}); err != nil {
		t.Errorf("an absent field is refused: %v", err)
	}
}

// TestBadRolesRefusedBeforeAnyChange: the whole boot refuses a bad roles
// field with the required-fields check, before any step.
func TestBadRolesRefusedBeforeAnyChange(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	b, f, log := newTestBoot(t, srv.URL, func(v Values) { v["node_roles"] = []any{"Edge!"} })
	_, err := runBoot(context.Background(), b, "v1")
	const want = "values: node_roles entry 0 is not a role name"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
	if len(f.cmds) != 0 || len(f.started) != 0 {
		t.Errorf("%d commands ran, %d started", len(f.cmds), len(f.started))
	}
	if !strings.Contains(log.String(), "FATAL: "+want) {
		t.Errorf("refusal not logged: %q", log.String())
	}
}

// TestUnknownRoleRefusedByNameBeforeAnyChange: a mistyped role is refused
// naming it, before any step, so no node boots without its label.
func TestUnknownRoleRefusedByNameBeforeAnyChange(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	b, f, log := newTestBoot(t, srv.URL, func(v Values) { v["node_roles"] = []any{"egde"} })
	before := tree(t, b.root)
	_, err := runBoot(context.Background(), b, "v1")
	const want = `values: node_roles entry 0: unknown role "egde" (known roles: edge)`
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
	if after := tree(t, b.root); !maps.Equal(before, after) {
		t.Errorf("the fake root changed: %d entries before, %d after", len(before), len(after))
	}
	if len(f.cmds) != 0 || len(f.started) != 0 {
		t.Errorf("%d commands ran, %d started", len(f.cmds), len(f.started))
	}
	if !strings.Contains(log.String(), "FATAL: "+want) {
		t.Errorf("refusal not logged: %q", log.String())
	}
}

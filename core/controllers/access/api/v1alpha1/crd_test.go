package v1alpha1_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	apivalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/access/internal/kinds"
)

// targetCRD is the AccessTarget definition as the chart installs it.
const targetCRD = "../../../../../platform/guacamole/chart/crds/accesstarget.yaml"

// targetSchema holds the three checks the API server runs on a write of an
// AccessTarget: the OpenAPI schema (enums, patterns, bounds), the list types
// (a set holds no item twice) and the CEL rules.
type targetSchema struct {
	structural *structuralschema.Structural
	openapi    apivalidation.SchemaValidator
	rules      *cel.Validator
}

func readTargetSchema(t *testing.T) targetSchema {
	t.Helper()
	return readSchema(t, targetCRD)
}

// readSchema reads the v1alpha1 schema of the definition in file.
func readSchema(t *testing.T, file string) targetSchema {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	for _, v := range crd.Spec.Versions {
		if v.Name != "v1alpha1" || v.Schema == nil {
			continue
		}
		internal := &apiextensions.JSONSchemaProps{}
		if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(v.Schema.OpenAPIV3Schema, internal, nil); err != nil {
			t.Fatal(err)
		}
		structural, err := structuralschema.NewStructural(internal)
		if err != nil {
			t.Fatal(err)
		}
		openapi, _, err := apivalidation.NewSchemaValidator(internal)
		if err != nil {
			t.Fatal(err)
		}
		rules := cel.NewValidator(structural, true, celconfig.PerCallLimit)
		if rules == nil {
			t.Fatal("the definition carries no CEL rule")
		}
		return targetSchema{structural: structural, openapi: openapi, rules: rules}
	}
	t.Fatalf("%s has no v1alpha1 schema", file)
	return targetSchema{}
}

// check returns what the API server refuses in the create of obj. Like the API
// server, it first fills the definition's defaults into obj (a policy of {}
// gets maxDuration 1h), so a rule is checked on the object it will really see.
func (k targetSchema) check(obj map[string]any) field.ErrorList {
	defaulting.Default(obj, k.structural)
	errs := apivalidation.ValidateCustomResource(nil, obj, k.openapi)
	errs = append(errs, listtype.ValidateListSetsAndMaps(nil, k.structural, obj)...)
	celErrs, _ := k.rules.Validate(context.Background(), nil, k.structural, obj, nil, celconfig.RuntimeCELCostBudget)
	return append(errs, celErrs...)
}

// machine is a valid ssh block; mut changes it before the target is built.
func machine(mut func(m map[string]any)) map[string]any {
	m := map[string]any{"host": "db-1.acme.internal", "port": int64(2222), "principals": []any{"ops", "deploy"},
		"hostKey": "db-1.acme.internal ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"}
	if mut != nil {
		mut(m)
	}
	return m
}

func target(spec map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "access.openova.io/v1alpha1",
		"kind":       "AccessTarget",
		"metadata":   map[string]any{"name": "db-1", "namespace": "acme"},
		"spec":       spec,
	}
}

func principals(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = "u" + strings.Repeat("a", i+1)
	}
	return out
}

// TestTargetSSHRules proves each rule of the ssh block can fail: a create that
// breaks it is refused with the rule's own words, and the targets that keep
// every rule, of either kind, are accepted, so no rule is dead.
func TestTargetSSHRules(t *testing.T) {
	k := readTargetSchema(t)
	accepted := map[string]map[string]any{
		"a machine by name":                {"kind": "ssh", "ssh": machine(nil)},
		"a machine by IPv4, port absent":   {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["host"] = "10.0.4.7"; delete(m, "port"); delete(m, "hostKey") })},
		"sixteen principals":               {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = principals(16) })},
		"a principal of 32 characters":     {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = []any{"_" + strings.Repeat("a", 31)} })},
		"a host key of 8192 characters":    {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["hostKey"] = strings.Repeat("a", 8192) })},
		"a pod target, no machine":         {"kind": "pod", "pod": map[string]any{"selector": map[string]any{"app": "api"}}},
		"port 65535 and a hyphenated name": {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["port"] = int64(65535); m["principals"] = []any{"git-deploy"} })},
		"port 1 and a host of one label":   {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["port"] = int64(1); m["host"] = "db" })},
		"a Machine instead of a host":      {"kind": "ssh", "ssh": machine(func(m map[string]any) { delete(m, "host"); m["machineRef"] = map[string]any{"name": "vm-1"} })},
		"a host and its image's accounts":  {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = []any{"ubuntu", "sshd", "root"} })},
		"a node by its IPv4 address":       {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["host"] = "10.0.1.4"; m["node"] = true; m["principals"] = []any{"catalyst"} })},
		"no node, a name and root":         {"kind": "ssh", "ssh": machine(func(m map[string]any) { m["node"] = false; m["principals"] = []any{"root"} })},
	}
	for name, spec := range accepted {
		if errs := k.check(target(spec)); len(errs) != 0 {
			t.Errorf("%s: refused: %v", name, errs)
		}
	}
	both := "spec.ssh is required when spec.kind is ssh, and forbidden otherwise"
	one := "spec.ssh names its machine by exactly one of host and machineRef"
	named := func(ref map[string]any) func(m map[string]any) {
		return func(m map[string]any) { delete(m, "host"); m["machineRef"] = ref }
	}
	reserved := "spec.ssh.principals of a target with machineRef or of a node name no account the machine's image or system already has"
	logins := func(ps ...any) func(m map[string]any) {
		return func(m map[string]any) {
			delete(m, "host")
			m["machineRef"] = map[string]any{"name": "vm-1"}
			m["principals"] = ps
		}
	}
	byAddress := "spec.ssh of a node of the cluster names the node by its host, an IPv4 address"
	node := func(host string, ps ...any) func(m map[string]any) {
		return func(m map[string]any) {
			m["host"], m["node"], m["principals"] = host, true, ps
		}
	}
	refused := map[string]struct {
		spec map[string]any
		want string
	}{
		"a host and a Machine":           {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["machineRef"] = map[string]any{"name": "vm-1"} })}, one},
		"a Machine without a name":       {map[string]any{"kind": "ssh", "ssh": machine(named(map[string]any{}))}, "spec.ssh.machineRef.name"},
		"a Machine named in upper case":  {map[string]any{"kind": "ssh", "ssh": machine(named(map[string]any{"name": "VM-1"}))}, "spec.ssh.machineRef.name"},
		"a Machine name of 254":          {map[string]any{"kind": "ssh", "ssh": machine(named(map[string]any{"name": strings.Repeat("a.", 126) + "ab"}))}, "spec.ssh.machineRef.name"},
		"kind ssh without its machine":   {map[string]any{"kind": "ssh"}, both},
		"kind pod with a machine":        {map[string]any{"kind": "pod", "pod": map[string]any{"selector": map[string]any{"app": "api"}}, "ssh": machine(nil)}, both},
		"an unknown kind":                {map[string]any{"kind": "vnc"}, "spec.kind"},
		"no host and no Machine":         {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { delete(m, "host") })}, one},
		"a host in upper case":           {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["host"] = "DB-1.acme.internal" })}, "spec.ssh.host"},
		"a host with a port":             {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["host"] = "db-1:22" })}, "spec.ssh.host"},
		"a host of 254 characters":       {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["host"] = strings.Repeat("a.", 126) + "ab" })}, "spec.ssh.host"},
		"port 0":                         {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["port"] = int64(0) })}, "spec.ssh.port"},
		"port 65536":                     {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["port"] = int64(65536) })}, "spec.ssh.port"},
		"no principals field":            {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { delete(m, "principals") })}, "spec.ssh.principals"},
		"no principal":                   {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = []any{} })}, "should have at least 1 items"},
		"seventeen principals":           {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = principals(17) })}, "must have at most 16 items"},
		"a principal in upper case":      {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = []any{"Ops"} })}, "spec.ssh.principals[0]"},
		"a principal opening on a digit": {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = []any{"ops", "1ops"} })}, "spec.ssh.principals[1]"},
		"a principal of 33 characters":   {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = []any{"_" + strings.Repeat("a", 32)} })}, "spec.ssh.principals[0]"},
		"the same principal twice":       {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["principals"] = []any{"ops", "ops"} })}, "Duplicate value"},
		"a host key of two lines":        {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["hostKey"] = "db-1 ssh-ed25519 AAAA\nevil ssh-ed25519 BBBB" })}, "spec.ssh.hostKey"},
		"a host key with a return":       {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["hostKey"] = "db-1 ssh-ed25519 AAAA\r" })}, "spec.ssh.hostKey"},
		"a host key of 8193 characters":  {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { m["hostKey"] = strings.Repeat("a", 8193) })}, "spec.ssh.hostKey"},
		"a Machine and an image's login": {map[string]any{"kind": "ssh", "ssh": machine(logins("ops", "ubuntu"))}, reserved},
		"a Machine and a system login":   {map[string]any{"kind": "ssh", "ssh": machine(logins("sshd"))}, reserved},
		"a Machine and root":             {map[string]any{"kind": "ssh", "ssh": machine(logins("root"))}, reserved},
		"a Machine and catalyst-ops":     {map[string]any{"kind": "ssh", "ssh": machine(logins("catalyst-ops"))}, reserved},
		"a Machine and a login with -":   {map[string]any{"kind": "ssh", "ssh": machine(logins("-ops"))}, "spec.ssh.principals[0]"},
		"a Machine and a login with ,":   {map[string]any{"kind": "ssh", "ssh": machine(logins("ops,root"))}, "spec.ssh.principals[0]"},
		// The pattern holds no dot, so no target lists a principal of the
		// scoped form acc.<namespace>.<account> as its own account.
		"a Machine and a scoped login": {map[string]any{"kind": "ssh", "ssh": machine(logins("acc.acme.ops"))}, "spec.ssh.principals[0]"},
		// ACC-240: a node of the cluster is named by its IPv4 address and lends
		// no account its image or system already has.
		"a node by a DNS name":        {map[string]any{"kind": "ssh", "ssh": machine(node("node-1.acme.internal", "catalyst"))}, byAddress},
		"a node by a Machine":         {map[string]any{"kind": "ssh", "ssh": machine(func(m map[string]any) { logins("catalyst")(m); m["node"] = true })}, byAddress},
		"a node by a short address":   {map[string]any{"kind": "ssh", "ssh": machine(node("10.0.1", "catalyst"))}, byAddress},
		"a node and an image's login": {map[string]any{"kind": "ssh", "ssh": machine(node("10.0.1.4", "catalyst", "ubuntu"))}, reserved},
		"a node and root":             {map[string]any{"kind": "ssh", "ssh": machine(node("10.0.1.4", "root"))}, reserved},
	}
	for name, c := range refused {
		errs := k.check(target(c.spec))
		if len(errs) == 0 {
			t.Errorf("%s: accepted", name)
			continue
		}
		if got := errs.ToAggregate().Error(); !strings.Contains(got, c.want) {
			t.Errorf("%s: refused for another reason, want %q in: %s", name, c.want, got)
		}
	}
}

// store is a valid database block; mut changes it before the target is built.
func store(mut func(m map[string]any)) map[string]any {
	m := map[string]any{"engine": "postgresql", "cluster": "orders-pg", "database": "orders", "modes": []any{"ro", "rw"}}
	if mut != nil {
		mut(m)
	}
	return m
}

// capped is a spec of kind database with the database block d and the
// maxDuration d; an empty d leaves the policy out.
func capped(block map[string]any, d string) map[string]any {
	spec := map[string]any{"kind": "database", "database": block}
	if d != "" {
		spec["policy"] = map[string]any{"maxDuration": d}
	}
	return spec
}

// TestTargetDatabaseRules proves each rule of the database block and the cap
// of its sessions (ACC-132) can fail: a create that breaks one is refused with
// the rule's own words, and the targets that keep every rule are accepted, so
// no rule is dead. The cap holds a session below the hour of its login to
// OpenBao, whose end revokes the session's database user.
func TestTargetDatabaseRules(t *testing.T) {
	k := readTargetSchema(t)
	accepted := map[string]map[string]any{
		"both modes, capped at 55m":       capped(store(nil), "55m"),
		"ro alone, capped at 30m":         capped(store(func(m map[string]any) { m["modes"] = []any{"ro"} }), "30m"),
		"rw alone, engine absent, 54m59s": capped(store(func(m map[string]any) { m["modes"] = []any{"rw"}; delete(m, "engine") }), "54m59s"),
		"a cluster of one character":      capped(store(func(m map[string]any) { m["cluster"] = "a" }), "55m"),
		"a cluster and a database of 50": capped(store(func(m map[string]any) {
			m["cluster"] = strings.Repeat("a", 50)
			m["database"] = "_" + strings.Repeat("a", 49)
		}), "55m"),
		"the desktop tool (ACC-213)":         capped(store(func(m map[string]any) { m["tools"] = []any{"desktop"} }), "55m"),
		"the psql tool named":                capped(store(func(m map[string]any) { m["tools"] = []any{"psql"} }), "55m"),
		"kind pod keeps the default of 1h":   {"kind": "pod", "pod": map[string]any{"selector": map[string]any{"app": "api"}}, "policy": map[string]any{"maxDuration": "1h"}},
		"kind pod with no policy":            {"kind": "pod", "pod": map[string]any{"selector": map[string]any{"app": "api"}}},
		"kind ssh keeps a maxDuration of 4h": {"kind": "ssh", "ssh": machine(nil), "policy": map[string]any{"maxDuration": "4h"}},
	}
	for name, spec := range accepted {
		if errs := k.check(target(spec)); len(errs) != 0 {
			t.Errorf("%s: refused: %v", name, errs)
		}
	}
	both := "spec.database is required when spec.kind is database, and forbidden otherwise"
	cap55 := "spec.policy.maxDuration must be at most 55m when spec.kind is database"
	refused := map[string]struct {
		spec map[string]any
		want string
	}{
		"kind database without its database": {map[string]any{"kind": "database"}, both},
		"kind pod with a database":           {map[string]any{"kind": "pod", "pod": map[string]any{"selector": map[string]any{"app": "api"}}, "database": store(nil)}, both},
		"kind ssh with a database":           {map[string]any{"kind": "ssh", "ssh": machine(nil), "database": store(nil)}, both},
		"no policy, so the default 1h":       {capped(store(nil), ""), cap55},
		"a policy with no maxDuration":       {map[string]any{"kind": "database", "database": store(nil), "policy": map[string]any{}}, cap55},
		"a maxDuration of 1h":                {capped(store(nil), "1h"), cap55},
		"a maxDuration of 55m1s":             {capped(store(nil), "55m1s"), cap55},
		"a maxDuration of 56m":               {capped(store(nil), "56m"), cap55},
		"another engine":                     {capped(store(func(m map[string]any) { m["engine"] = "mysql" }), "55m"), "spec.database.engine"},
		"no cluster":                         {capped(store(func(m map[string]any) { delete(m, "cluster") }), "55m"), "spec.database.cluster"},
		"a cluster in upper case":            {capped(store(func(m map[string]any) { m["cluster"] = "Orders-pg" }), "55m"), "spec.database.cluster"},
		"a cluster ending on a hyphen":       {capped(store(func(m map[string]any) { m["cluster"] = "orders-" }), "55m"), "spec.database.cluster"},
		"a cluster of 51 characters":         {capped(store(func(m map[string]any) { m["cluster"] = strings.Repeat("a", 51) }), "55m"), "spec.database.cluster"},
		"no database":                        {capped(store(func(m map[string]any) { delete(m, "database") }), "55m"), "spec.database.database"},
		"a database opening on a digit":      {capped(store(func(m map[string]any) { m["database"] = "1orders" }), "55m"), "spec.database.database"},
		"a database with a hyphen":           {capped(store(func(m map[string]any) { m["database"] = "or-ders" }), "55m"), "spec.database.database"},
		"a database of 51 characters":        {capped(store(func(m map[string]any) { m["database"] = strings.Repeat("a", 51) }), "55m"), "spec.database.database"},
		"no modes field":                     {capped(store(func(m map[string]any) { delete(m, "modes") }), "55m"), "spec.database.modes"},
		"no mode":                            {capped(store(func(m map[string]any) { m["modes"] = []any{} }), "55m"), "should have at least 1 items"},
		"an unknown mode":                    {capped(store(func(m map[string]any) { m["modes"] = []any{"admin"} }), "55m"), "spec.database.modes[0]"},
		"the same mode twice":                {capped(store(func(m map[string]any) { m["modes"] = []any{"ro", "ro"} }), "55m"), "Duplicate value"},
		"an unknown tool":                    {capped(store(func(m map[string]any) { m["tools"] = []any{"pgadmin"} }), "55m"), "spec.database.tools[0]"},
		"two tools":                          {capped(store(func(m map[string]any) { m["tools"] = []any{"psql", "desktop"} }), "55m"), "spec.database.tools"},
	}
	for name, c := range refused {
		errs := k.check(target(c.spec))
		if len(errs) == 0 {
			t.Errorf("%s: accepted", name)
			continue
		}
		if got := errs.ToAggregate().Error(); !strings.Contains(got, c.want) {
			t.Errorf("%s: refused for another reason, want %q in: %s", name, c.want, got)
		}
	}
}

// desk is a valid rdp block; mut changes it before the target is built.
func desk(mut func(m map[string]any)) map[string]any {
	m := map[string]any{"host": "192.0.2.20", "port": int64(3390), "domain": "CORP", "library": []any{"svc-acc-01", "svc-acc-02"}}
	if mut != nil {
		mut(m)
	}
	return m
}

// windowed is a spec of kind rdp with the rdp block b and the maxDuration d;
// an empty d leaves the policy out.
func windowed(b map[string]any, d string) map[string]any {
	spec := map[string]any{"kind": "rdp", "rdp": b}
	if d != "" {
		spec["policy"] = map[string]any{"maxDuration": d}
	}
	return spec
}

// library is n distinct accounts.
func library(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = "svc-" + strings.Repeat("a", i+1)
	}
	return out
}

// TestTargetRDPRules proves each rule of the rdp block and the cap of its
// sessions (ACC-222) can fail: a create that breaks one is refused with the
// rule's own words, and the targets that keep every rule are accepted, so no
// rule is dead. The cap holds a session within the 55 minutes its account is
// checked out for.
func TestTargetRDPRules(t *testing.T) {
	k := readTargetSchema(t)
	accepted := map[string]map[string]any{
		"two accounts, capped at 55m":      windowed(desk(nil), "55m"),
		"a DNS host and domain, 30m":       windowed(desk(func(m map[string]any) { m["host"] = "win1.corp.example"; m["domain"] = "corp.example" }), "30m"),
		"sixteen accounts, port 1":         windowed(desk(func(m map[string]any) { m["library"] = library(16); m["port"] = int64(1) }), "55m"),
		"an account of 20 characters":      windowed(desk(func(m map[string]any) { m["library"] = []any{"S" + strings.Repeat("a", 18) + "1"} }), "55m"),
		"a domain of 253 characters":       windowed(desk(func(m map[string]any) { m["domain"] = strings.Repeat("A.", 126) + "B" }), "55m"),
		"port 65535, one account, 54m59s":  windowed(desk(func(m map[string]any) { m["port"] = int64(65535); m["library"] = []any{"a"} }), "54m59s"),
		"kind ssh keeps a window of 4h":    {"kind": "ssh", "ssh": machine(nil), "policy": map[string]any{"maxDuration": "4h"}},
		"an account with a dot and a dash": windowed(desk(func(m map[string]any) { m["library"] = []any{"svc.acc-01_x"} }), "55m"),
	}
	for name, spec := range accepted {
		if errs := k.check(target(spec)); len(errs) != 0 {
			t.Errorf("%s: refused: %v", name, errs)
		}
	}
	// The port is filled by the API server when absent.
	noPort := windowed(desk(func(m map[string]any) { delete(m, "port") }), "55m")
	if errs := k.check(target(noPort)); len(errs) != 0 {
		t.Fatalf("a target with no port: refused: %v", errs)
	}
	if got := noPort["rdp"].(map[string]any)["port"]; got != int64(3389) {
		t.Errorf("a target with no port: port %v (%T), want 3389", got, got)
	}
	both := "spec.rdp is required when spec.kind is rdp, and forbidden otherwise"
	cap55 := "spec.policy.maxDuration must be at most 55m when spec.kind is rdp"
	refused := map[string]struct {
		spec map[string]any
		want string
	}{
		"kind rdp without its rdp":     {map[string]any{"kind": "rdp"}, both},
		"kind ssh with an rdp":         {map[string]any{"kind": "ssh", "ssh": machine(nil), "rdp": desk(nil)}, both},
		"kind database with an rdp":    {map[string]any{"kind": "database", "database": store(nil), "policy": map[string]any{"maxDuration": "55m"}, "rdp": desk(nil)}, both},
		"no policy, so the default 1h": {windowed(desk(nil), ""), cap55},
		"a maxDuration of 55m1s":       {windowed(desk(nil), "55m1s"), cap55},
		"a maxDuration of 1h":          {windowed(desk(nil), "1h"), cap55},
		"no host":                      {windowed(desk(func(m map[string]any) { delete(m, "host") }), "55m"), "spec.rdp.host"},
		"a host in upper case":         {windowed(desk(func(m map[string]any) { m["host"] = "WIN1.corp.example" }), "55m"), "spec.rdp.host"},
		"a host with a port":           {windowed(desk(func(m map[string]any) { m["host"] = "win1:3389" }), "55m"), "spec.rdp.host"},
		"port 0":                       {windowed(desk(func(m map[string]any) { m["port"] = int64(0) }), "55m"), "spec.rdp.port"},
		"port 65536":                   {windowed(desk(func(m map[string]any) { m["port"] = int64(65536) }), "55m"), "spec.rdp.port"},
		"no domain":                    {windowed(desk(func(m map[string]any) { delete(m, "domain") }), "55m"), "spec.rdp.domain"},
		"a domain with a backslash":    {windowed(desk(func(m map[string]any) { m["domain"] = `CORP\x` }), "55m"), "spec.rdp.domain"},
		"a domain ending on a dot":     {windowed(desk(func(m map[string]any) { m["domain"] = "corp." }), "55m"), "spec.rdp.domain"},
		"a domain of 254 characters":   {windowed(desk(func(m map[string]any) { m["domain"] = strings.Repeat("A.", 126) + "BC" }), "55m"), "spec.rdp.domain"},
		"no library field":             {windowed(desk(func(m map[string]any) { delete(m, "library") }), "55m"), "spec.rdp.library"},
		"no account":                   {windowed(desk(func(m map[string]any) { m["library"] = []any{} }), "55m"), "should have at least 1 items"},
		"seventeen accounts":           {windowed(desk(func(m map[string]any) { m["library"] = library(17) }), "55m"), "must have at most 16 items"},
		"an account of 21 characters":  {windowed(desk(func(m map[string]any) { m["library"] = []any{"svc", "S" + strings.Repeat("a", 20)} }), "55m"), "spec.rdp.library[1]"},
		"an account opening on a dot":  {windowed(desk(func(m map[string]any) { m["library"] = []any{".svc"} }), "55m"), "spec.rdp.library[0]"},
		"an account with a backslash":  {windowed(desk(func(m map[string]any) { m["library"] = []any{`CORP\svc`} }), "55m"), "spec.rdp.library[0]"},
		"the same account twice":       {windowed(desk(func(m map[string]any) { m["library"] = []any{"svc-acc-01", "svc-acc-01"} }), "55m"), "Duplicate value"},
		"one account in two cases":     {windowed(desk(func(m map[string]any) { m["library"] = []any{"svc-a", "svc-b", "SVC-A"} }), "55m"), "spec.rdp.library names each account once, regardless of case"},
	}
	for name, c := range refused {
		errs := k.check(target(c.spec))
		if len(errs) == 0 {
			t.Errorf("%s: accepted", name)
			continue
		}
		if got := errs.ToAggregate().Error(); !strings.Contains(got, c.want) {
			t.Errorf("%s: refused for another reason, want %q in: %s", name, c.want, got)
		}
	}
}

// page is a spec of kind web with a valid web block; mut changes the block
// before the target is built.
func page(mut func(m map[string]any)) map[string]any {
	m := map[string]any{"url": "https://app.example.com/", "allowedHosts": []any{"app.example.com", "login.example.com"}}
	if mut != nil {
		mut(m)
	}
	return map[string]any{"kind": "web", "web": m}
}

// hosts is n distinct allowed hosts.
func hosts(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = "h" + strings.Repeat("a", i+1) + ".example.com"
	}
	return out
}

// TestTargetWebRules proves each rule of the web block (ACC-211) can fail: a
// create that breaks one is refused with the rule's own words, and the targets
// that keep every rule are accepted, so no rule is dead. The page is an https
// address on an allowed host with no account and no port, and written so that a
// browser and a URL parser read the same host in it.
func TestTargetWebRules(t *testing.T) {
	k := readTargetSchema(t)
	long := strings.Repeat("a.", 125) + "abc"
	accepted := map[string]map[string]any{
		"two hosts, the page on the first, the default window": page(nil),
		"the page on the second host":                          page(func(m map[string]any) { m["url"] = "https://login.example.com/sign-in" }),
		"a page with no path":                                  page(func(m map[string]any) { m["url"] = "https://app.example.com" }),
		"a path, a query and a fragment":                       page(func(m map[string]any) { m["url"] = "https://app.example.com/a/b?c=d&e=%20f#top" }),
		"a page whose path names another host":                 page(func(m map[string]any) { m["url"] = "https://app.example.com/@other.example/x" }),
		"a fragment straight after the host":                   page(func(m map[string]any) { m["url"] = "https://app.example.com#top" }),
		"a query straight after the host":                      page(func(m map[string]any) { m["url"] = "https://app.example.com?a=b" }),
		"escapes in either case in path, query and fragment":   page(func(m map[string]any) { m["url"] = "https://app.example.com/a%2Fb%2f?q=%41#%7e" }),
		"sixteen hosts, the page on the last": page(func(m map[string]any) {
			m["allowedHosts"] = hosts(16)
			m["url"] = "https://h" + strings.Repeat("a", 16) + ".example.com/"
		}),
		"a host of 253 characters": page(func(m map[string]any) { m["allowedHosts"] = []any{long}; m["url"] = "https://" + long + "/" }),
		"a host with digits and hyphens": page(func(m map[string]any) {
			m["allowedHosts"] = []any{"x-1.a2.example"}
			m["url"] = "https://x-1.a2.example/"
		}),
	}
	accepted["a Service of the target's namespace, written short and long"] = page(func(m map[string]any) {
		m["allowedHosts"] = []any{"site.acme.svc", "app.acme.svc.cluster.local"}
		m["url"] = "https://site.acme.svc/"
	})
	// The definition cannot read the object's namespace: the controller and
	// the admission policy refuse a Service of another namespace.
	accepted["a Service of another namespace"] = page(func(m map[string]any) {
		m["allowedHosts"] = []any{"app.example.com", "openbao.openbao.svc.cluster.local"}
	})
	accepted["kind web keeps a window of 4h"] = page(nil)
	accepted["kind web keeps a window of 4h"]["policy"] = map[string]any{"maxDuration": "4h"}
	for name, spec := range accepted {
		if errs := k.check(target(spec)); len(errs) != 0 {
			t.Errorf("%s: refused: %v", name, errs)
		}
	}
	both := "spec.web is required when spec.kind is web, and forbidden otherwise"
	onHost := "spec.web.url is on a host of spec.web.allowedHosts"
	at := func(url string) map[string]any { return page(func(m map[string]any) { m["url"] = url }) }
	refused := map[string]struct {
		spec map[string]any
		want string
	}{
		"kind web without its web":               {map[string]any{"kind": "web"}, both},
		"kind ssh with a web":                    {map[string]any{"kind": "ssh", "ssh": machine(nil), "web": page(nil)["web"]}, both},
		"kind rdp with a web":                    {map[string]any{"kind": "rdp", "rdp": desk(nil), "policy": map[string]any{"maxDuration": "55m"}, "web": page(nil)["web"]}, both},
		"a page on a host not allowed":           {at("https://other.example.com/"), onHost},
		"a page on a host that ends an allowed":  {at("https://evil-app.example.com/"), onHost},
		"a page on a sub-domain of an allowed":   {at("https://x.app.example.com/"), onHost},
		"no url":                                 {page(func(m map[string]any) { delete(m, "url") }), "spec.web.url"},
		"a page over http":                       {at("http://app.example.com/"), "spec.web.url"},
		"a page with a port":                     {at("https://app.example.com:8443/"), "spec.web.url"},
		"a page with port 443 written":           {at("https://app.example.com:443/"), "spec.web.url"},
		"a page with an account":                 {at("https://ops@app.example.com/"), "spec.web.url"},
		"an allowed host as the account":         {at("https://app.example.com@other.example.com/"), "spec.web.url"},
		"a backslash after the host":             {at(`https://app.example.com\@other.example.com/`), "spec.web.url"},
		"a backslash in the path":                {at(`https://app.example.com/a\b`), "spec.web.url"},
		"a space in the path":                    {at("https://app.example.com/a b"), "spec.web.url"},
		"a letter outside ASCII in the path":     {at("https://app.example.com/café"), "spec.web.url"},
		"a host in upper case in the page":       {at("https://App.example.com/"), "spec.web.url"},
		"a page of 2049 characters":              {at("https://app.example.com/" + strings.Repeat("a", 2049-24)), "spec.web.url"},
		"no allowedHosts field":                  {page(func(m map[string]any) { delete(m, "allowedHosts") }), "spec.web.allowedHosts"},
		"no host":                                {page(func(m map[string]any) { m["allowedHosts"] = []any{} }), "should have at least 1 items"},
		"seventeen hosts":                        {page(func(m map[string]any) { m["allowedHosts"] = hosts(17) }), "must have at most 16 items"},
		"the same host twice":                    {page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", "app.example.com"} }), "Duplicate value"},
		"a host in upper case":                   {page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", "Login.example.com"} }), "spec.web.allowedHosts[1]"},
		"an IPv4 address":                        {page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", "192.0.2.10"} }), "spec.web.allowedHosts[1]"},
		"a name of one label":                    {page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", "localhost"} }), "spec.web.allowedHosts[1]"},
		"a host ending on a dot":                 {page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", "example.com."} }), "spec.web.allowedHosts[1]"},
		"a host with a port":                     {page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", "example.com:443"} }), "spec.web.allowedHosts[1]"},
		"a wildcard host":                        {page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", "*.example.com"} }), "spec.web.allowedHosts[1]"},
		"a host of 254 characters":               {page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", "a" + long} }), "spec.web.allowedHosts[1]"},
		"a page on the IP address it allows":     {page(func(m map[string]any) { m["allowedHosts"] = []any{"192.0.2.10"}; m["url"] = "https://192.0.2.10/" }), "spec.web.url"},
		"a page on the one-label name it allows": {page(func(m map[string]any) { m["allowedHosts"] = []any{"localhost"}; m["url"] = "https://localhost/" }), "spec.web.url"},
		"a page on a host of 254 characters":     {page(func(m map[string]any) { m["allowedHosts"] = []any{"a" + long}; m["url"] = "https://a" + long + "/" }), "spec.web.allowedHosts[0]"},
		"a javascript address":                   {at("javascript://app.example.com/%0aalert(1)"), "spec.web.url"},
		// The hosts of the platform: an address literal in any written form,
		// localhost and what is under it, a pod, and the cluster's domain in a
		// form other than a Service's.
		"a label of 64 characters": {page(func(m map[string]any) { m["allowedHosts"] = []any{strings.Repeat("a", 64) + ".example.com"} }), "spec.web.allowedHosts[0]"},
		"an address in hex":        {page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", "0x7f.0x1"} }), "spec.web.allowedHosts[1]"},
		"a name under localhost":   {page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", "app.localhost"} }), "a host is never localhost or a name under it"},
		"a pod's name": {page(func(m map[string]any) {
			m["allowedHosts"] = []any{"app.example.com", "10-0-0-1.acme.pod.cluster.local"}
		}), "a host is never the name of a pod"},
		"a pod's name without the domain": {page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", "10-0-0-1.acme.pod"} }), "a host is never the name of a pod"},
		"a namespace and svc alone":       {page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", "acme.svc"} }), "a host of the cluster's domain is a Service"},
		"the cluster's domain itself":     {page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", "svc.cluster.local"} }), "a host of the cluster's domain is a Service"},
		"a name under a Service":          {page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", "x.site.acme.svc.cluster.local"} }), "a host of the cluster's domain is a Service"},
		// A URL parser refuses most of these, so a rule that read the host
		// through one would let them by; the host rule reads the string.
		"a fragment after a host not allowed":   {at("https://evil.example.com#x"), onHost},
		"a query after a host not allowed":      {at("https://evil.example.com?x"), onHost},
		"a broken escape on a host not allowed": {at("https://evil.example.com/%zz"), onHost},
		"a broken escape in the path":           {at("https://app.example.com/%zz"), "spec.web.url: Invalid value"},
		"a broken escape in the query":          {at("https://app.example.com/?a=%zz"), "spec.web.url: Invalid value"},
		"a broken escape in the fragment":       {at("https://app.example.com/a#%zz"), "spec.web.url: Invalid value"},
		"an escape of one hex digit":            {at("https://app.example.com/a%2"), "spec.web.url: Invalid value"},
		"a % that ends the page":                {at("https://app.example.com/a%"), "spec.web.url: Invalid value"},
	}
	for name, c := range refused {
		errs := k.check(target(c.spec))
		if len(errs) == 0 {
			t.Errorf("%s: accepted", name)
			continue
		}
		if got := errs.ToAggregate().Error(); !strings.Contains(got, c.want) {
			t.Errorf("%s: refused for another reason, want %q in: %s", name, c.want, got)
		}
	}
}

// TestTargetWebSignInRules proves each rule of the sign-in (ACC-212) can fail
// and a sign-in that keeps them is accepted: four strings of which the success
// selector alone is optional, selectors of 1 to 512 characters with no control
// character, quotes and script being text like any other, and an account path
// of the shared or the session role's own data under the mount.
func TestTargetWebSignInRules(t *testing.T) {
	k := readTargetSchema(t)
	signIn := func(mut func(f map[string]any)) map[string]any {
		return page(func(m map[string]any) {
			f := map[string]any{"usernameSelector": "#user", "passwordSelector": "#pass", "submitSelector": "form button",
				"credentialPath": "mounted/data/acme/shared/app1"}
			mut(f)
			m["signIn"] = f
		})
	}
	accepted := map[string]map[string]any{
		"a sign-in":                       signIn(func(map[string]any) {}),
		"a success selector":              signIn(func(f map[string]any) { f["successSelector"] = "#welcome" }),
		"quotes and script in a selector": signIn(func(f map[string]any) { f["usernameSelector"] = `input[name="u'"]');alert(1)//` }),
		"a selector of 512 letters":       signIn(func(f map[string]any) { f["submitSelector"] = strings.Repeat("é", 512) }),
		"the session role's own data":     signIn(func(f map[string]any) { f["credentialPath"] = "mounted/data/acme/sa/access-session/app1/admin" }),
	}
	for name, spec := range accepted {
		if errs := k.check(target(spec)); len(errs) != 0 {
			t.Errorf("%s: refused: %v", name, errs)
		}
	}
	refused := map[string]struct {
		spec map[string]any
		want string
	}{
		"no user selector":           {signIn(func(f map[string]any) { delete(f, "usernameSelector") }), "spec.web.signIn.usernameSelector"},
		"no password selector":       {signIn(func(f map[string]any) { delete(f, "passwordSelector") }), "spec.web.signIn.passwordSelector"},
		"no submit selector":         {signIn(func(f map[string]any) { delete(f, "submitSelector") }), "spec.web.signIn.submitSelector"},
		"no account":                 {signIn(func(f map[string]any) { delete(f, "credentialPath") }), "spec.web.signIn.credentialPath"},
		"an empty selector":          {signIn(func(f map[string]any) { f["usernameSelector"] = "" }), "spec.web.signIn.usernameSelector"},
		"a selector of 513":          {signIn(func(f map[string]any) { f["submitSelector"] = strings.Repeat("a", 513) }), "spec.web.signIn.submitSelector"},
		"a new line in a selector":   {signIn(func(f map[string]any) { f["passwordSelector"] = "#pass\n" }), "spec.web.signIn.passwordSelector"},
		"a delete in a selector":     {signIn(func(f map[string]any) { f["successSelector"] = "#ok\x7f" }), "spec.web.signIn.successSelector"},
		"a C1 control in a selector": {signIn(func(f map[string]any) { f["successSelector"] = "#ok\u0085" }), "spec.web.signIn.successSelector"},
		"an account up a folder":     {signIn(func(f map[string]any) { f["credentialPath"] = "mounted/data/acme/shared/../x" }), "spec.web.signIn.credentialPath"},
		"an account of another role": {signIn(func(f map[string]any) { f["credentialPath"] = "mounted/data/acme/sa/admin/x" }), "spec.web.signIn.credentialPath"},
		"an account off the mount":   {signIn(func(f map[string]any) { f["credentialPath"] = "sys/policy/acme" }), "spec.web.signIn.credentialPath"},
		"an account of 513": {signIn(func(f map[string]any) {
			f["credentialPath"] = "mounted/data/acme/shared/" + strings.Repeat("a", 513-25)
		}), "spec.web.signIn.credentialPath"},
		"an account of no name":       {signIn(func(f map[string]any) { f["credentialPath"] = "mounted/data/acme/shared/" }), "spec.web.signIn.credentialPath"},
		"a selector that is a number": {signIn(func(f map[string]any) { f["submitSelector"] = int64(1) }), "spec.web.signIn.submitSelector"},
	}
	for name, c := range refused {
		errs := k.check(target(c.spec))
		if got := errs.ToAggregate(); got == nil || !strings.Contains(got.Error(), c.want) {
			t.Errorf("%s: want a refusal naming %q, got %v", name, c.want, got)
		}
	}
}

// TestWebHostsAreOneList holds the definition's host rules and the
// controller's (kinds.HostRule, which Validate runs) to one list: each host
// below is judged by both as the target acme/db-1 names it, and the two agree
// but on a Service of another namespace, which only the controller can see.
// The list samples every rule of either side.
func TestWebHostsAreOneList(t *testing.T) {
	k := readTargetSchema(t)
	cases := []struct {
		host       string
		definition bool // the definition accepts it
		controller bool // HostRule lets it by in namespace acme
	}{
		{"login.example.com", true, true},
		{"pod.example.com", true, true},
		{"site.acme.svc", true, true},
		{"site.acme.svc.cluster.local", true, true},
		{"site.other.svc", true, false},
		{"openbao.openbao.svc.cluster.local", true, false},
		{"kubernetes.default.svc", true, false},
		{"192.0.2.10", false, false},
		{"127.1", false, false},
		{"0x7f.0x1", false, false},
		{"[::1]", false, false},
		{"localhost", false, false},
		{"app.localhost", false, false},
		{"10-0-0-1.acme.pod.cluster.local", false, false},
		{"10-0-0-1.acme.pod", false, false},
		{"a.pod.example.com", false, false},
		{"acme.svc", false, false},
		{"svc.cluster.local", false, false},
		{"cluster.local", false, false},
		{"x.site.acme.svc", false, false},
		{"x.site.acme.svc.cluster.local", false, false},
		{"1site.acme.svc", false, false},
		{"site.acme.svc.cluster.local.", false, false},
		{"Site.acme.svc", false, false},
		{strings.Repeat("a", 64) + ".example.com", false, false},
		{strings.Repeat("a.", 126) + "ab", false, false},
	}
	for _, c := range cases {
		spec := page(func(m map[string]any) { m["allowedHosts"] = []any{"app.example.com", c.host} })
		if got := len(k.check(target(spec))) == 0; got != c.definition {
			t.Errorf("%q: the definition accepts it: %v, want %v", c.host, got, c.definition)
		}
		if got := kinds.HostRule(c.host, "acme") == ""; got != c.controller {
			t.Errorf("%q: the controller lets it by: %v, want %v", c.host, got, c.controller)
		}
	}
}

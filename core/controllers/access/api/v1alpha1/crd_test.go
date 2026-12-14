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
	reserved := "spec.ssh.principals of a target with machineRef name no account the machine's image or system already has"
	logins := func(ps ...any) func(m map[string]any) {
		return func(m map[string]any) {
			delete(m, "host")
			m["machineRef"] = map[string]any{"name": "vm-1"}
			m["principals"] = ps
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

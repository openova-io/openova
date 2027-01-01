// Package conformance holds TestProviderPacks: the test that every provider
// pack below infra/providers meets module contract version 1
// (infra/providers/_contract/contract.json, ADR-0016). It is the Go half of
// gate check CLD-G03; the other half is `tofu test` in every module, whose
// tests/contract.tftest.hcl plans the module with the contract's fixtures.
//
// The test reads files only. It starts no OpenTofu, needs no credential and
// reaches no network. scripts/check-provider-contract.sh runs it, and its
// --self-test breaks a copy of infra/providers once per rule to prove that
// each rule can fail (the copy is named by CONFORMANCE_PROVIDERS_DIR).
//
// TestInventoryListers, at the end of this file, holds every adapter that
// implements providers.InventoryLister to the four rules of that capability.
// It reaches no network either: it answers every request of an adapter from
// the recorded answers in the adapter's folder.
package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/typeexpr"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	ctyjson "github.com/zclconf/go-cty/cty/json"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	_ "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/all"
)

const (
	// contractMarker is the line of a module's tests/contract.tftest.hcl after
	// which the file is the shared body, byte for byte.
	contractMarker = "# --- contract body ---\n"
	// sharedTemplate is the tail of the path of the one control-plane
	// template every module renders.
	sharedTemplate = "_shared/cloudinit-control-plane.tftpl"
	// defaultRegistry is the registry of an OpenTofu provider source that
	// names none.
	defaultRegistry = "registry.opentofu.org"
	// The Kubernetes node port range. A front door reaches a node on a host
	// port (443, 80, 53); a module never targets a port of this range.
	nodePortMin, nodePortMax = 30000, 32767
)

// portAttributes are the attribute names that carry a port in a
// load-balancer target, a listener, a health check or a firewall rule.
var portAttributes = map[string]bool{
	"port": true, "destination_port": true, "listen_port": true, "protocol_port": true,
	"port_range_min": true, "port_range_max": true, "internal": true, "external": true,
	"from_port": true, "to_port": true,
}

// repoRoot is the root of this repository, seven directories above this
// package.
func repoRoot() string {
	return filepath.Join("..", "..", "..", "..", "..", "..", "..")
}

// providersDir is infra/providers of this repository, or the directory in
// CONFORMANCE_PROVIDERS_DIR.
func providersDir() string {
	if d := os.Getenv("CONFORMANCE_PROVIDERS_DIR"); d != "" {
		return d
	}
	return filepath.Join(repoRoot(), "infra", "providers")
}

// contractFile is the part of _contract/contract.json this test reads.
type contractFile struct {
	Version   string `json:"version"`
	Variables []struct {
		Name      string          `json:"name"`
		Type      string          `json:"type"`
		Required  bool            `json:"required"`
		Sensitive bool            `json:"sensitive"`
		Default   json.RawMessage `json:"default"`
	} `json:"variables"`
	Outputs []struct {
		Name string `json:"name"`
	} `json:"outputs"`
	TemplateInputs []string `json:"template_inputs"`
}

// module is what the test needs of one OpenTofu module: the blocks of every
// *.tf file of one directory.
type module struct {
	dir       string
	variables map[string]*hclsyntax.Block
	outputs   map[string]*hclsyntax.Block
	resources []*hclsyntax.Block
	providers map[string]bool // fully qualified required_providers sources
	bodies    []*hclsyntax.Body
}

// parseModule reads every *.tf file of dir. ok is false when dir has none.
func parseModule(dir string) (m *module, ok bool, err error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.tf"))
	if err != nil {
		return nil, false, err
	}
	if len(files) == 0 {
		return nil, false, nil
	}
	sort.Strings(files)
	m = &module{dir: dir, variables: map[string]*hclsyntax.Block{}, outputs: map[string]*hclsyntax.Block{}, providers: map[string]bool{}}
	parser := hclparse.NewParser()
	for _, file := range files {
		f, diags := parser.ParseHCLFile(file)
		if diags.HasErrors() {
			return nil, false, fmt.Errorf("%s: %s", file, diags.Error())
		}
		body, isSyntax := f.Body.(*hclsyntax.Body)
		if !isSyntax {
			return nil, false, fmt.Errorf("%s: not native HCL syntax", file)
		}
		m.bodies = append(m.bodies, body)
		for _, b := range body.Blocks {
			switch {
			case b.Type == "variable" && len(b.Labels) == 1:
				m.variables[b.Labels[0]] = b
			case b.Type == "output" && len(b.Labels) == 1:
				m.outputs[b.Labels[0]] = b
			case b.Type == "resource" && len(b.Labels) == 2:
				m.resources = append(m.resources, b)
			case b.Type == "terraform":
				if err := m.addRequiredProviders(b); err != nil {
					return nil, false, fmt.Errorf("%s: %w", file, err)
				}
			}
		}
	}
	return m, true, nil
}

// addRequiredProviders records the source of every entry of the
// required_providers block inside a terraform block.
func (m *module) addRequiredProviders(terraform *hclsyntax.Block) error {
	for _, b := range terraform.Body.Blocks {
		if b.Type != "required_providers" {
			continue
		}
		for name, attr := range b.Body.Attributes {
			val, diags := attr.Expr.Value(nil)
			if diags.HasErrors() || !val.Type().IsObjectType() || !val.Type().HasAttribute("source") {
				return fmt.Errorf("required_providers.%s: no literal source", name)
			}
			m.providers[qualifiedSource(val.GetAttr("source").AsString())] = true
		}
	}
	return nil
}

// qualifiedSource is a provider source with its registry: a source of two
// parts (namespace/name) gets the default registry.
func qualifiedSource(source string) string {
	if strings.Count(source, "/") == 1 {
		return defaultRegistry + "/" + source
	}
	return source
}

// canonicalType renders a type constraint and its optional-attribute defaults
// in one form, so that two spellings of one type compare equal: object
// attributes are sorted, and an optional attribute carries its default.
func canonicalType(ty cty.Type, defaults *typeexpr.Defaults) string {
	switch {
	case ty.IsObjectType():
		names := make([]string, 0, len(ty.AttributeTypes()))
		for name := range ty.AttributeTypes() {
			names = append(names, name)
		}
		sort.Strings(names)
		parts := make([]string, 0, len(names))
		for _, name := range names {
			var child *typeexpr.Defaults
			if defaults != nil {
				child = defaults.Children[name]
			}
			part := name + "=" + canonicalType(ty.AttributeType(name), child)
			if ty.AttributeOptional(name) {
				part += " optional"
				if defaults != nil {
					if v, has := defaults.DefaultValues[name]; has {
						raw, err := ctyjson.Marshal(v, v.Type())
						if err != nil {
							raw = []byte("unprintable")
						}
						part += " default " + string(raw)
					}
				}
			}
			parts = append(parts, part)
		}
		return "object{" + strings.Join(parts, ", ") + "}"
	case ty.IsListType(), ty.IsSetType(), ty.IsMapType():
		var child *typeexpr.Defaults
		if defaults != nil {
			child = defaults.Children[""]
		}
		kind := "list"
		if ty.IsSetType() {
			kind = "set"
		} else if ty.IsMapType() {
			kind = "map"
		}
		return kind + "(" + canonicalType(ty.ElementType(), child) + ")"
	default:
		return ty.FriendlyNameForConstraint()
	}
}

// typeOf parses a type constraint expression.
func typeOf(expr hcl.Expression) (cty.Type, string, error) {
	ty, defaults, diags := typeexpr.TypeConstraintWithDefaults(expr)
	if diags.HasErrors() {
		return cty.NilType, "", fmt.Errorf("%s", diags.Error())
	}
	return ty, canonicalType(ty, defaults), nil
}

// checkVariables compares the module's variables with the contract's: every
// contract variable is declared with the same type and the same sensitive
// flag; a required one has no default; an optional one has a default, and
// the contract's default where the contract sets one.
func checkVariables(c *contractFile, m *module) []string {
	var problems []string
	for _, want := range c.Variables {
		block, declared := m.variables[want.Name]
		if !declared {
			problems = append(problems, fmt.Sprintf("variable %q is not declared", want.Name))
			continue
		}
		wantExpr, diags := hclsyntax.ParseExpression([]byte(want.Type), "contract.json", hcl.InitialPos)
		if diags.HasErrors() {
			problems = append(problems, fmt.Sprintf("variable %q: the contract's type does not parse: %s", want.Name, diags.Error()))
			continue
		}
		wantType, wantCanonical, err := typeOf(wantExpr)
		if err != nil {
			problems = append(problems, fmt.Sprintf("variable %q: the contract's type: %v", want.Name, err))
			continue
		}
		typeAttr, hasType := block.Body.Attributes["type"]
		if !hasType {
			problems = append(problems, fmt.Sprintf("variable %q has no type; the contract says %s", want.Name, want.Type))
			continue
		}
		_, gotCanonical, err := typeOf(typeAttr.Expr)
		if err != nil {
			problems = append(problems, fmt.Sprintf("variable %q: type: %v", want.Name, err))
			continue
		}
		if gotCanonical != wantCanonical {
			problems = append(problems, fmt.Sprintf("variable %q has the type %s; the contract says %s", want.Name, gotCanonical, wantCanonical))
		}

		sensitive := false
		if attr, has := block.Body.Attributes["sensitive"]; has {
			val, diags := attr.Expr.Value(nil)
			if diags.HasErrors() || val.Type() != cty.Bool {
				problems = append(problems, fmt.Sprintf("variable %q: sensitive is not a literal true or false", want.Name))
				continue
			}
			sensitive = val.True()
		}
		if sensitive != want.Sensitive {
			problems = append(problems, fmt.Sprintf("variable %q has sensitive = %t; the contract says %t", want.Name, sensitive, want.Sensitive))
		}

		defaultAttr, hasDefault := block.Body.Attributes["default"]
		contractDefault := strings.TrimSpace(string(want.Default))
		switch {
		case want.Required && hasDefault:
			problems = append(problems, fmt.Sprintf("variable %q has a default; the contract says it is required", want.Name))
		case !want.Required && !hasDefault:
			problems = append(problems, fmt.Sprintf("variable %q has no default; the contract says it is optional", want.Name))
		case !want.Required && contractDefault != "" && contractDefault != "null":
			wantVal, err := ctyjson.Unmarshal(want.Default, wantType)
			if err != nil {
				problems = append(problems, fmt.Sprintf("variable %q: the contract's default is not of its type: %v", want.Name, err))
				continue
			}
			gotVal, diags := defaultAttr.Expr.Value(nil)
			if diags.HasErrors() {
				problems = append(problems, fmt.Sprintf("variable %q: default is not a literal value", want.Name))
				continue
			}
			gotVal, err = convert.Convert(gotVal, wantType)
			if err != nil || !gotVal.RawEquals(wantVal) {
				problems = append(problems, fmt.Sprintf("variable %q has another default than the contract's %s", want.Name, contractDefault))
			}
		}
	}
	return problems
}

// checkOutputs: every contract output is declared.
func checkOutputs(c *contractFile, m *module) []string {
	var problems []string
	for _, want := range c.Outputs {
		if _, declared := m.outputs[want.Name]; !declared {
			problems = append(problems, fmt.Sprintf("output %q is not declared", want.Name))
		}
	}
	return problems
}

// checkDay2Facts: rule 17. The output day2_facts is one object of literal
// keys that holds every key the post-hand-over step requires of it
// (lifecycle.InfrastructureFactKeys), and it is not sensitive: its values are
// identifiers that every unit Workspace reads from a ConfigMap. A module may
// add keys.
func checkDay2Facts(m *module) []string {
	block, declared := m.outputs["day2_facts"]
	if !declared {
		return nil // rule 6
	}
	var problems []string
	if sensitive, ok := literalBool(block.Body, "sensitive"); sensitive || !ok {
		problems = append(problems, "the output day2_facts is sensitive or not literally sensitive = false")
	}
	attr, has := block.Body.Attributes["value"]
	var obj *hclsyntax.ObjectConsExpr
	if has {
		obj, _ = attr.Expr.(*hclsyntax.ObjectConsExpr)
	}
	if obj == nil {
		return append(problems, "the output day2_facts is not written as one object of literal keys")
	}
	keys := map[string]bool{}
	for _, item := range obj.Items {
		key, diags := item.KeyExpr.Value(nil)
		if diags.HasErrors() || key.Type() != cty.String || !key.IsKnown() || key.IsNull() {
			problems = append(problems, "a key of the output day2_facts is not a literal name")
			continue
		}
		keys[key.AsString()] = true
	}
	for _, want := range lifecycle.InfrastructureFactKeys() {
		if !keys[want] {
			problems = append(problems, fmt.Sprintf("the output day2_facts has no key %q", want))
		}
	}
	return problems
}

// checkTofuProviders: the provider sources pack.yaml names are exactly those
// the module declares, with those of every unit below day2/ and of the seal
// hook in seal/ when the pack has them.
func checkTofuProviders(pack *cloudprofile.Pack, m *module) ([]string, error) {
	declared := map[string]bool{}
	for source := range m.providers {
		declared[source] = true
	}
	units, err := filepath.Glob(filepath.Join(m.dir, "day2", "*"))
	if err != nil {
		return nil, err
	}
	for _, dir := range append(units, filepath.Join(m.dir, "seal")) {
		unit, ok, err := parseModule(dir)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		for source := range unit.providers {
			declared[source] = true
		}
	}
	named := map[string]bool{}
	for _, p := range pack.Spec.TofuProviders {
		named[qualifiedSource(p.Source)] = true
	}
	var problems []string
	for source := range declared {
		if !named[source] {
			problems = append(problems, fmt.Sprintf("the module declares the provider %s; pack.yaml spec.tofuProviders does not name it", source))
		}
	}
	for source := range named {
		if !declared[source] {
			problems = append(problems, fmt.Sprintf("pack.yaml spec.tofuProviders names %s; no required_providers block declares it", source))
		}
	}
	sort.Strings(problems)
	return problems, nil
}

// checkBootData: boot data never replaces a node. Every resource that sets
// user_data lists it in lifecycle.ignore_changes.
func checkBootData(m *module) []string {
	var problems []string
	for _, r := range m.resources {
		if _, sets := r.Body.Attributes["user_data"]; !sets {
			continue
		}
		ignored := false
		for _, b := range r.Body.Blocks {
			if b.Type != "lifecycle" {
				continue
			}
			attr, has := b.Body.Attributes["ignore_changes"]
			if !has {
				continue
			}
			if hcl.ExprAsKeyword(attr.Expr) == "all" {
				ignored = true
				continue
			}
			list, diags := hcl.ExprList(attr.Expr)
			if diags.HasErrors() {
				continue
			}
			for _, item := range list {
				if traversal, diags := hcl.AbsTraversalForExpr(item); !diags.HasErrors() && traversal.RootName() == "user_data" {
					ignored = true
				}
			}
		}
		if !ignored {
			problems = append(problems, fmt.Sprintf("resource %s.%s sets user_data and does not list it in lifecycle.ignore_changes", r.Labels[0], r.Labels[1]))
		}
	}
	return problems
}

// nodePortsIn returns the ports of the node port range a literal names: a
// number, a quoted number, or a quoted range "low-high".
func nodePortsIn(expr hclsyntax.Expression) (hit string, found bool) {
	val, diags := expr.Value(nil)
	if diags.HasErrors() || !val.IsKnown() || val.IsNull() {
		return "", false
	}
	text := ""
	switch val.Type() {
	case cty.Number:
		text = val.AsBigFloat().Text('f', -1)
	case cty.String:
		text = val.AsString()
	default:
		return "", false
	}
	low, high, isRange := strings.Cut(text, "-")
	lowPort, err := strconv.Atoi(strings.TrimSpace(low))
	if err != nil {
		return "", false
	}
	highPort := lowPort
	if isRange {
		if highPort, err = strconv.Atoi(strings.TrimSpace(high)); err != nil {
			return "", false
		}
	}
	if lowPort <= nodePortMax && highPort >= nodePortMin {
		return text, true
	}
	return "", false
}

// checkNoNodePort: no resource of the module carries a port of the node
// port range, at any depth of its nested blocks.
func checkNoNodePort(m *module) []string {
	var problems []string
	var walk func(owner string, body *hclsyntax.Body)
	walk = func(owner string, body *hclsyntax.Body) {
		names := make([]string, 0, len(body.Attributes))
		for name := range body.Attributes {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if !portAttributes[name] {
				continue
			}
			if hit, found := nodePortsIn(body.Attributes[name].Expr); found {
				problems = append(problems, fmt.Sprintf("resource %s has %s = %s, inside the node port range %d to %d", owner, name, hit, nodePortMin, nodePortMax))
			}
		}
		for _, b := range body.Blocks {
			walk(owner, b.Body)
		}
	}
	for _, r := range m.resources {
		walk(r.Labels[0]+"."+r.Labels[1], r.Body)
	}
	return problems
}

// checkContractTest: tests/contract.tftest.hcl holds the module's own header,
// the marker line once, and then the shared body byte for byte.
func checkContractTest(moduleDir string, body []byte) []string {
	file := filepath.Join(moduleDir, "tests", "contract.tftest.hcl")
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return []string{fmt.Sprintf("tests/contract.tftest.hcl cannot be read: %v", err)}
	}
	text := string(data)
	if strings.Count(text, contractMarker) != 1 {
		return []string{fmt.Sprintf("tests/contract.tftest.hcl holds the marker line %q %d times, not once", strings.TrimSpace(contractMarker), strings.Count(text, contractMarker))}
	}
	_, after, _ := strings.Cut(text, contractMarker)
	if after != string(body) {
		return []string{"tests/contract.tftest.hcl differs after the marker line from _contract/contract.tftest.body.hcl"}
	}
	return nil
}

// rolesNotOffered reads spec.rolesNotOffered of the pack's pack.yaml (schema:
// _contract/pack.schema.json, which allows the role control-plane).
func rolesNotOffered(moduleDir string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(moduleDir, "pack.yaml")))
	if err != nil {
		return nil, err
	}
	var doc struct {
		Spec struct {
			RolesNotOffered []string `json:"rolesNotOffered"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("pack.yaml: %w", err)
	}
	return doc.Spec.RolesNotOffered, nil
}

// checkNotOfferedTest: a pack whose pack.yaml lists control-plane in
// spec.rolesNotOffered carries tests/not-offered.tftest.hcl: the module's own
// header, the marker line once, and then _contract/not-offered.tftest.body.hcl
// byte for byte. That body plans the two-region fixture with a control-plane
// size in each region and expects the plan to fail on the validation of
// var.regions, so OpenTofu fails the module's tests when the pack lists the
// role and the module still plans it. A pack that lists no role carries no
// such file.
func checkNotOfferedTest(moduleDir string, roles []string, body []byte) []string {
	data, err := os.ReadFile(filepath.Clean(filepath.Join(moduleDir, "tests", "not-offered.tftest.hcl")))
	if !slices.Contains(roles, "control-plane") {
		switch {
		case err == nil:
			return []string{"tests/not-offered.tftest.hcl exists, but pack.yaml lists no role in spec.rolesNotOffered"}
		case !errors.Is(err, fs.ErrNotExist):
			return []string{fmt.Sprintf("tests/not-offered.tftest.hcl cannot be read: %v", err)}
		}
		return nil
	}
	if err != nil {
		return []string{fmt.Sprintf("pack.yaml lists control-plane in spec.rolesNotOffered, but tests/not-offered.tftest.hcl cannot be read: %v", err)}
	}
	text := string(data)
	if n := strings.Count(text, contractMarker); n != 1 {
		return []string{fmt.Sprintf("tests/not-offered.tftest.hcl holds the marker line %q %d times, not once", strings.TrimSpace(contractMarker), n)}
	}
	_, after, _ := strings.Cut(text, contractMarker)
	if after != string(body) {
		return []string{"tests/not-offered.tftest.hcl differs after the marker line from _contract/not-offered.tftest.body.hcl"}
	}
	return nil
}

// The seal hook of contract C8 (docs/contracts/c8-seal-provider.md): the
// child module seal/ of every pack. sealInputs and sealOutputs are the
// contract's tables: a hook declares exactly these.
type sealInput struct {
	typ        string // the type as the contract writes it
	required   bool   // a required input has no default
	defaultNum int64  // the default of an input that is not required
}

var (
	sealInputs = map[string]sealInput{
		"region_keys":         {typ: "set(string)", required: true},
		"seal_key_generation": {typ: "number", defaultNum: 1},
	}
	// sealOutputs: the name of each output and whether it is sensitive.
	sealOutputs = map[string]bool{
		"kind":                 false,
		"stanza_by_region":     false,
		"node_files_by_region": true,
		"volume_device":        false,
	}
	sealKinds = map[string]bool{"static-node-file": true, "cloud-key-service": true}
	// tokenResources are the two k3s tokens every module declares beside
	// the call of the hook.
	tokenResources = []string{"k3s_server_token", "k3s_agent_token"}
)

// sortedNames returns the keys of a map in order.
func sortedNames[V any](m map[string]V) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// literalBool is the value of a literal true or false attribute, and false
// when the attribute is absent.
func literalBool(body *hclsyntax.Body, name string) (value, ok bool) {
	attr, has := body.Attributes[name]
	if !has {
		return false, true
	}
	val, diags := attr.Expr.Value(nil)
	if diags.HasErrors() || val.Type() != cty.Bool || !val.IsKnown() || val.IsNull() {
		return false, false
	}
	return val.True(), true
}

// isTraversal tells whether expr is exactly the reference root.a.b...
func isTraversal(expr hcl.Expression, names ...string) bool {
	traversal, diags := hcl.AbsTraversalForExpr(expr)
	if diags.HasErrors() || len(traversal) != len(names) || traversal.RootName() != names[0] {
		return false
	}
	for i, name := range names[1:] {
		step, isAttr := traversal[i+1].(hcl.TraverseAttr)
		if !isAttr || step.Name != name {
			return false
		}
	}
	return true
}

// checkSealHook (rule 11): the pack has the hook seal/, and it declares
// exactly the inputs and the outputs of contract C8, with their types,
// defaults and sensitive flags. It returns the hook's kind, or "" when the
// output kind is not a literal kind of the contract.
func checkSealHook(hook *module) (problems []string, kind string) {
	for _, name := range sortedNames(hook.variables) {
		if _, named := sealInputs[name]; !named {
			problems = append(problems, fmt.Sprintf("the seal hook declares the input %q, which contract C8 does not name", name))
		}
	}
	for _, name := range sortedNames(sealInputs) {
		want := sealInputs[name]
		block, declared := hook.variables[name]
		if !declared {
			problems = append(problems, fmt.Sprintf("the seal hook does not declare the input %q of contract C8", name))
			continue
		}
		wantExpr, diags := hclsyntax.ParseExpression([]byte(want.typ), "contract C8", hcl.InitialPos)
		if diags.HasErrors() {
			problems = append(problems, fmt.Sprintf("input %q: the contract's type does not parse: %s", name, diags.Error()))
			continue
		}
		_, wantCanonical, err := typeOf(wantExpr)
		if err != nil {
			problems = append(problems, fmt.Sprintf("input %q: the contract's type: %v", name, err))
			continue
		}
		typeAttr, hasType := block.Body.Attributes["type"]
		if !hasType {
			problems = append(problems, fmt.Sprintf("the seal hook's input %q has no type; contract C8 says %s", name, want.typ))
		} else if _, got, err := typeOf(typeAttr.Expr); err != nil || got != wantCanonical {
			problems = append(problems, fmt.Sprintf("the seal hook's input %q has the type %s; contract C8 says %s", name, got, wantCanonical))
		}
		defaultAttr, hasDefault := block.Body.Attributes["default"]
		switch {
		case want.required && hasDefault:
			problems = append(problems, fmt.Sprintf("the seal hook's input %q has a default; contract C8 says it is required", name))
		case !want.required && !hasDefault:
			problems = append(problems, fmt.Sprintf("the seal hook's input %q has no default; contract C8 gives it the default %d", name, want.defaultNum))
		case !want.required:
			val, diags := defaultAttr.Expr.Value(nil)
			if diags.HasErrors() || val.Type() != cty.Number || !val.IsKnown() || val.IsNull() || !val.RawEquals(cty.NumberIntVal(want.defaultNum)) {
				problems = append(problems, fmt.Sprintf("the seal hook's input %q has another default than the %d of contract C8", name, want.defaultNum))
			}
		}
	}
	for _, name := range sortedNames(hook.outputs) {
		if _, named := sealOutputs[name]; !named {
			problems = append(problems, fmt.Sprintf("the seal hook declares the output %q, which contract C8 does not name", name))
		}
	}
	for _, name := range sortedNames(sealOutputs) {
		block, declared := hook.outputs[name]
		if !declared {
			problems = append(problems, fmt.Sprintf("the seal hook does not declare the output %q of contract C8", name))
			continue
		}
		sensitive, ok := literalBool(block.Body, "sensitive")
		if !ok {
			problems = append(problems, fmt.Sprintf("the seal hook's output %q: sensitive is not a literal true or false", name))
		} else if sensitive != sealOutputs[name] {
			problems = append(problems, fmt.Sprintf("the seal hook's output %q has sensitive = %t; contract C8 says %t", name, sensitive, sealOutputs[name]))
		}
	}
	if block, declared := hook.outputs["kind"]; declared {
		attr, has := block.Body.Attributes["value"]
		if !has {
			problems = append(problems, "the seal hook's output \"kind\" has no value")
			return problems, ""
		}
		val, diags := attr.Expr.Value(nil)
		if diags.HasErrors() || val.Type() != cty.String || !val.IsKnown() || val.IsNull() {
			problems = append(problems, "the seal hook's output \"kind\" is not a literal string")
			return problems, ""
		}
		if !sealKinds[val.AsString()] {
			problems = append(problems, fmt.Sprintf("the seal hook's output \"kind\" is %q; contract C8 names static-node-file and cloud-key-service", val.AsString()))
			return problems, ""
		}
		kind = val.AsString()
	}
	return problems, kind
}

// checkSealKind (rule 12): the profile's spec.seal.kind equals the hook's
// kind, and the module emits seal_kind as module.seal.kind.
func checkSealKind(profile *cloudprofile.Profile, m *module, kind string) []string {
	var problems []string
	if kind != "" && profile.Spec.Seal.Kind != kind {
		problems = append(problems, fmt.Sprintf("profile.yaml spec.seal.kind is %q; the seal hook's output \"kind\" is %q", profile.Spec.Seal.Kind, kind))
	}
	block, declared := m.outputs["seal_kind"]
	if !declared {
		return append(problems, "the module does not declare the output \"seal_kind\"")
	}
	if attr, has := block.Body.Attributes["value"]; !has || !isTraversal(attr.Expr, "module", "seal", "kind") {
		problems = append(problems, "the module's output \"seal_kind\" is not module.seal.kind")
	}
	return problems
}

// checkSealCall (rule 13): the module calls the hook once as module "seal"
// with source "./seal" and both inputs, and declares the two k3s tokens with
// for_each, length = 64 and special = false.
func checkSealCall(m *module) []string {
	var problems []string
	var calls []*hclsyntax.Block
	for _, body := range m.bodies {
		for _, b := range body.Blocks {
			if b.Type == "module" && len(b.Labels) == 1 && b.Labels[0] == "seal" {
				calls = append(calls, b)
			}
		}
	}
	if len(calls) != 1 {
		problems = append(problems, fmt.Sprintf("the module calls module \"seal\" %d times, not once", len(calls)))
	} else {
		call := calls[0].Body
		source := ""
		if attr, has := call.Attributes["source"]; has {
			if val, diags := attr.Expr.Value(nil); !diags.HasErrors() && val.Type() == cty.String && val.IsKnown() && !val.IsNull() {
				source = val.AsString()
			}
		}
		if source != "./seal" {
			problems = append(problems, fmt.Sprintf("module \"seal\" has the source %q, not \"./seal\"", source))
		}
		for _, input := range sortedNames(sealInputs) {
			if _, has := call.Attributes[input]; !has {
				problems = append(problems, fmt.Sprintf("module \"seal\" does not set the input %q", input))
			}
		}
	}
	for _, name := range tokenResources {
		var found *hclsyntax.Block
		for _, r := range m.resources {
			if r.Labels[0] == "random_password" && r.Labels[1] == name {
				found = r
			}
		}
		if found == nil {
			problems = append(problems, fmt.Sprintf("the module does not declare random_password.%s", name))
			continue
		}
		if _, has := found.Body.Attributes["for_each"]; !has {
			problems = append(problems, fmt.Sprintf("random_password.%s has no for_each over the region keys", name))
		}
		length := cty.NilVal
		if attr, has := found.Body.Attributes["length"]; has {
			if val, diags := attr.Expr.Value(nil); !diags.HasErrors() {
				length = val
			}
		}
		if length == cty.NilVal || length.Type() != cty.Number || !length.IsKnown() || length.IsNull() || !length.RawEquals(cty.NumberIntVal(64)) {
			problems = append(problems, fmt.Sprintf("random_password.%s does not set length = 64", name))
		}
		_, hasSpecial := found.Body.Attributes["special"]
		if special, ok := literalBool(found.Body, "special"); !hasSpecial || !ok || special {
			problems = append(problems, fmt.Sprintf("random_password.%s does not set special = false", name))
		}
	}
	return problems
}

// checkSeal runs rules 11 to 13 for one pack.
func checkSeal(profile *cloudprofile.Profile, m *module) ([]string, error) {
	hook, ok, err := parseModule(filepath.Join(m.dir, "seal"))
	if err != nil {
		return nil, err
	}
	if !ok {
		return []string{"the pack has no seal hook: seal/ holds no *.tf file (contract C8)"}, nil
	}
	problems, kind := checkSealHook(hook)
	problems = append(problems, checkSealKind(profile, m, kind)...)
	problems = append(problems, checkSealCall(m)...)
	return problems, nil
}

// templateArguments returns the argument names of every call that renders
// the shared control-plane template, one set per call.
func templateArguments(m *module) ([]map[string]bool, error) {
	var calls []map[string]bool
	var failure error
	for _, body := range m.bodies {
		_ = hclsyntax.VisitAll(body, func(node hclsyntax.Node) hcl.Diagnostics {
			call, isCall := node.(*hclsyntax.FunctionCallExpr)
			if !isCall || call.Name != "templatefile" || len(call.Args) != 2 {
				return nil
			}
			if !strings.Contains(string(call.Args[0].Range().SliceBytes(mustRead(call.Args[0].Range().Filename))), sharedTemplate) {
				return nil
			}
			object, isObject := call.Args[1].(*hclsyntax.ObjectConsExpr)
			if !isObject {
				failure = fmt.Errorf("%s: the arguments of the shared template are not an object literal", call.Range())
				return nil
			}
			names := map[string]bool{}
			for _, item := range object.Items {
				key, diags := item.KeyExpr.Value(nil)
				if diags.HasErrors() || key.Type() != cty.String {
					failure = fmt.Errorf("%s: an argument name of the shared template is not a literal", item.KeyExpr.Range())
					return nil
				}
				names[key.AsString()] = true
			}
			calls = append(calls, names)
			return nil
		})
	}
	return calls, failure
}

// templateBool returns, for every call that renders the shared control-plane
// template, the value of the argument name when it is a literal true or
// false, and nil when it is not.
func templateBool(m *module, name string) []*bool {
	var values []*bool
	for _, body := range m.bodies {
		_ = hclsyntax.VisitAll(body, func(node hclsyntax.Node) hcl.Diagnostics {
			call, isCall := node.(*hclsyntax.FunctionCallExpr)
			if !isCall || call.Name != "templatefile" || len(call.Args) != 2 {
				return nil
			}
			if !strings.Contains(string(call.Args[0].Range().SliceBytes(mustRead(call.Args[0].Range().Filename))), sharedTemplate) {
				return nil
			}
			object, isObject := call.Args[1].(*hclsyntax.ObjectConsExpr)
			if !isObject {
				return nil
			}
			var value *bool
			for _, item := range object.Items {
				key, diags := item.KeyExpr.Value(nil)
				if diags.HasErrors() || key.Type() != cty.String || key.AsString() != name {
					continue
				}
				val, diags := item.ValueExpr.Value(nil)
				if !diags.HasErrors() && val.Type() == cty.Bool && val.IsKnown() && !val.IsNull() {
					b := val.True()
					value = &b
				}
			}
			values = append(values, value)
			return nil
		})
	}
	return values
}

// substitutesFile is the file in which a module keeps its Flux substitutes,
// when it keeps them in a file of their own: it renders the file into the
// template input provider_substitutes_yaml.
const substitutesFile = "provider-substitutes.yaml.tftpl"

// neutralSubstituteValues returns the neutral substitutes every pack writes
// (rule 16), each with the value the pack's profile gives it. The module
// writes literals: the provisioner stages only its *.tf and *.tftpl files,
// so no module reads profile.yaml.
func neutralSubstituteValues(p *cloudprofile.Profile) map[string]string {
	return map[string]string{
		"CLOUD_STORAGE_DRIVER":            p.Spec.Storage.Driver,
		"CLOUD_OBJECT_CHECKSUM_ALGORITHM": p.Spec.ObjectStorage.ChecksumAlgorithm,
	}
}

// neutralInputs names the module input a module may write a neutral
// substitute from instead of a literal (rule 16). The input has no value of
// its own (its default is null), so the value is its writer's, and the
// writer takes it from the profile: scripts/local-pack.sh (write_tfvars)
// writes storage_driver from spec.storage.driver, and its self-test holds
// the written value.
var neutralInputs = map[string]string{"CLOUD_STORAGE_DRIVER": "storage_driver"}

// substituteLiterals returns every value the module writes for each key of
// want: the value of the key in its substitutes file, and the value of the
// key in each object constructor of its *.tf files (a map of substitutes in
// a local). A value that is a module input (var.<name>) is returned as the
// input's name in refs; any other value that is not a string literal is an
// error.
func substituteLiterals(m *module, want map[string]string) (got, refs map[string][]string, failure error) {
	got, refs = map[string][]string{}, map[string][]string{}
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(m.dir, substitutesFile)))
	switch {
	case err == nil:
		var doc map[string]any
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", substitutesFile, err)
		}
		for _, k := range sortedNames(want) {
			v, present := doc[k]
			if !present {
				continue
			}
			s, isString := v.(string)
			if !isString {
				return nil, nil, fmt.Errorf("%s: %s is %v, not a string", substitutesFile, k, v)
			}
			got[k] = append(got[k], s)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, nil, err
	}
	for _, body := range m.bodies {
		_ = hclsyntax.VisitAll(body, func(node hclsyntax.Node) hcl.Diagnostics {
			object, isObject := node.(*hclsyntax.ObjectConsExpr)
			if !isObject {
				return nil
			}
			for _, item := range object.Items {
				key := hcl.ExprAsKeyword(item.KeyExpr)
				if _, wanted := want[key]; !wanted {
					continue
				}
				if ref, isRef := item.ValueExpr.(*hclsyntax.ScopeTraversalExpr); isRef && len(ref.Traversal) == 2 && ref.Traversal.RootName() == "var" {
					if input, isAttr := ref.Traversal[1].(hcl.TraverseAttr); isAttr {
						refs[key] = append(refs[key], input.Name)
						continue
					}
				}
				val, diags := item.ValueExpr.Value(nil)
				if diags.HasErrors() || !val.IsKnown() || val.IsNull() || val.Type() != cty.String {
					failure = fmt.Errorf("%s: %s is not a string literal", item.ValueExpr.Range(), key)
					continue
				}
				got[key] = append(got[key], val.AsString())
			}
			return nil
		})
	}
	return got, refs, failure
}

// checkNeutralSubstitutes (rule 16): the module writes every key of want at
// least once, every literal it writes for a key is the profile's, and every
// input it writes a key from is the key's neutral input, declared with no
// value of its own.
func checkNeutralSubstitutes(want map[string]string, got, refs map[string][]string, inputs map[string]*hclsyntax.Block) []string {
	var problems []string
	for _, k := range sortedNames(want) {
		if len(got[k])+len(refs[k]) == 0 {
			problems = append(problems, fmt.Sprintf("the module writes no substitute %s; profile.yaml gives %q", k, want[k]))
		}
		for _, v := range got[k] {
			if v != want[k] {
				problems = append(problems, fmt.Sprintf("the substitute %s is %q; profile.yaml gives %q", k, v, want[k]))
			}
		}
		for _, name := range refs[k] {
			block, declared := inputs[name]
			switch {
			case name != neutralInputs[k]:
				problems = append(problems, fmt.Sprintf("the substitute %s is the input %s; it must be the literal %q or the input written from profile.yaml for it", k, name, want[k]))
			case !declared:
				problems = append(problems, fmt.Sprintf("the substitute %s is the input %s, which the module does not declare", k, name))
			case !nullDefault(block):
				problems = append(problems, fmt.Sprintf("the input %s has a value of its own, so the substitute %s need not be profile.yaml's %q", name, k, want[k]))
			}
		}
	}
	return problems
}

// ── Bootstrap units (rules 18 and 19, CLD-176) ─────────────────────────────

const (
	// provisionerAccessUnit is the bootstrap unit that holds the rule that
	// lets var.provisioner_cidrs reach the Kubernetes API port.
	provisionerAccessUnit = "provisioner-access"
	// apiPort is the Kubernetes API port of the machines a module creates.
	apiPort = 6443
)

// day2FactKeys returns the literal keys of the module's output day2_facts.
func day2FactKeys(m *module) map[string]bool {
	keys := map[string]bool{}
	block, declared := m.outputs["day2_facts"]
	if !declared {
		return keys
	}
	attr, has := block.Body.Attributes["value"]
	if !has {
		return keys
	}
	obj, _ := attr.Expr.(*hclsyntax.ObjectConsExpr)
	if obj == nil {
		return keys
	}
	for _, item := range obj.Items {
		if key, diags := item.KeyExpr.Value(nil); !diags.HasErrors() && key.Type() == cty.String && key.IsKnown() && !key.IsNull() {
			keys[key.AsString()] = true
		}
	}
	return keys
}

// variableType is the canonical type of a variable block.
func variableType(block *hclsyntax.Block) (string, error) {
	attr, has := block.Body.Attributes["type"]
	if !has {
		return "", errors.New("it has no type")
	}
	_, canonical, err := typeOf(attr.Expr)
	return canonical, err
}

// checkBootstrapUnits (rule 18): every unit pack.yaml lists in
// spec.bootstrapUnits is a module day2/<unit> that the provisioning engine
// applies right after the bootstrap module with its own state and with values
// it has: the unit declares no backend and no sensitive output, its tests plan
// it against a mocked provider, and each of its variables is a variable of
// the module with the same type and sensitive flag, or a key of the module's
// output day2_facts of type string.
func checkBootstrapUnits(pack *cloudprofile.Pack, m *module) ([]string, error) {
	facts := day2FactKeys(m)
	var problems []string
	for _, name := range pack.Spec.BootstrapUnits {
		dir := filepath.Join(m.dir, "day2", name)
		unit, ok, err := parseModule(dir)
		if err != nil {
			return nil, err
		}
		if !ok {
			problems = append(problems, fmt.Sprintf("bootstrap unit %q: day2/%s holds no *.tf file", name, name))
			continue
		}
		for _, body := range unit.bodies {
			for _, b := range body.Blocks {
				if b.Type != "terraform" {
					continue
				}
				for _, inner := range b.Body.Blocks {
					if inner.Type == "backend" || inner.Type == "cloud" {
						problems = append(problems, fmt.Sprintf("bootstrap unit %q declares a %s block; the engine keeps the unit's state in its own folder", name, inner.Type))
					}
				}
			}
		}
		for _, out := range sortedNames(unit.outputs) {
			if sensitive, ok := literalBool(unit.outputs[out].Body, "sensitive"); sensitive || !ok {
				problems = append(problems, fmt.Sprintf("bootstrap unit %q: the output %q is sensitive or not literally sensitive = false", name, out))
			}
		}
		problems = append(problems, checkUnitTests(name, dir)...)
		for _, v := range sortedNames(unit.variables) {
			if p := unitVariableProblem(name, v, unit.variables[v], m.variables[v], facts); p != "" {
				problems = append(problems, p)
			}
		}
	}
	return problems, nil
}

// unitVariableProblem judges the variable name of a bootstrap unit against
// the module's variable of that name (nil when there is none) and the keys of
// its day2_facts. It returns "" when the engine gives the variable its value.
func unitVariableProblem(unit, name string, got, base *hclsyntax.Block, facts map[string]bool) string {
	gotType, err := variableType(got)
	if err != nil {
		return fmt.Sprintf("bootstrap unit %q: variable %q: %v", unit, name, err)
	}
	switch {
	case base != nil:
		wantType, err := variableType(base)
		if err != nil {
			return fmt.Sprintf("bootstrap unit %q: the module's variable %q: %v", unit, name, err)
		}
		if gotType != wantType {
			return fmt.Sprintf("bootstrap unit %q: variable %q has the type %s; the module's has %s", unit, name, gotType, wantType)
		}
		gotSensitive, ok1 := literalBool(got.Body, "sensitive")
		wantSensitive, ok2 := literalBool(base.Body, "sensitive")
		if !ok1 || !ok2 || gotSensitive != wantSensitive {
			return fmt.Sprintf("bootstrap unit %q: variable %q has sensitive = %t; the module's has %t", unit, name, gotSensitive, wantSensitive)
		}
	case facts[name]:
		if gotType != "string" {
			return fmt.Sprintf("bootstrap unit %q: variable %q is the fact of that key of the output day2_facts, a string; it has the type %s", unit, name, gotType)
		}
	default:
		return fmt.Sprintf("bootstrap unit %q declares the variable %q, which is neither a variable of the module nor a key of its output day2_facts: the engine has no value for it", unit, name)
	}
	return ""
}

// checkUnitTests: the unit's tests/*.tftest.hcl hold a mock_provider block and
// a run with command = plan, so its tests reach no cloud.
func checkUnitTests(unit, dir string) []string {
	files, err := filepath.Glob(filepath.Join(dir, "tests", "*.tftest.hcl"))
	if err != nil {
		return []string{fmt.Sprintf("bootstrap unit %q: %v", unit, err)}
	}
	mocked, planned := false, false
	for _, f := range files {
		file, diags := hclsyntax.ParseConfig(mustRead(f), f, hcl.InitialPos)
		if diags.HasErrors() {
			return []string{fmt.Sprintf("bootstrap unit %q: %s", unit, diags.Error())}
		}
		body, isSyntax := file.Body.(*hclsyntax.Body)
		if !isSyntax {
			continue
		}
		for _, b := range body.Blocks {
			switch b.Type {
			case "mock_provider":
				mocked = true
			case "run":
				if attr, has := b.Body.Attributes["command"]; has && hcl.ExprAsKeyword(attr.Expr) == "plan" {
					planned = true
				}
			}
		}
	}
	if !mocked || !planned {
		return []string{fmt.Sprintf("bootstrap unit %q: tests/*.tftest.hcl hold no mock_provider block and run with command = plan (mock_provider %t, plan run %t)", unit, mocked, planned)}
	}
	return nil
}

// opensAPIPort tells whether a port attribute of body is the literal API port
// or a literal range "low-high" that holds it.
func opensAPIPort(body *hclsyntax.Body) bool {
	for name, attr := range body.Attributes {
		if !portAttributes[name] {
			continue
		}
		val, diags := attr.Expr.Value(nil)
		if diags.HasErrors() || !val.IsKnown() || val.IsNull() {
			continue
		}
		text := ""
		switch val.Type() {
		case cty.Number:
			text = val.AsBigFloat().Text('f', -1)
		case cty.String:
			text = val.AsString()
		default:
			continue
		}
		low, high, isRange := strings.Cut(text, "-")
		lowPort, err := strconv.Atoi(strings.TrimSpace(low))
		if err != nil {
			continue
		}
		highPort := lowPort
		if isRange {
			if highPort, err = strconv.Atoi(strings.TrimSpace(high)); err != nil {
				continue
			}
		}
		if lowPort <= apiPort && apiPort <= highPort {
			return true
		}
	}
	return false
}

// readsVariable tells whether exprs read var.<name>, directly or through the
// module's local values.
func readsVariable(exprs []hclsyntax.Expression, locals map[string]hclsyntax.Expression, name string) bool {
	seen := map[string]bool{}
	for len(exprs) > 0 {
		expr := exprs[0]
		exprs = exprs[1:]
		for _, traversal := range expr.Variables() {
			if len(traversal) < 2 {
				continue
			}
			step, isAttr := traversal[1].(hcl.TraverseAttr)
			if !isAttr {
				continue
			}
			switch traversal.RootName() {
			case "var":
				if step.Name == name {
					return true
				}
			case "local":
				if l, has := locals[step.Name]; has && !seen[step.Name] {
					seen[step.Name] = true
					exprs = append(exprs, l)
				}
			}
		}
	}
	return false
}

// provisionerRuleOwners returns the resources of m that open the API port to
// var.provisioner_cidrs: a block at any depth of the resource sets a port
// attribute to the API port, and its attributes, or the for_each or count of
// the blocks around it, read the variable.
func provisionerRuleOwners(m *module) []string {
	locals := map[string]hclsyntax.Expression{}
	for _, body := range m.bodies {
		for _, b := range body.Blocks {
			if b.Type == "locals" {
				for name, attr := range b.Body.Attributes {
					locals[name] = attr.Expr
				}
			}
		}
	}
	var walk func(body *hclsyntax.Body, around []hclsyntax.Expression) bool
	walk = func(body *hclsyntax.Body, around []hclsyntax.Expression) bool {
		around = slices.Clip(around)
		for _, n := range []string{"for_each", "count"} {
			if attr, has := body.Attributes[n]; has {
				around = append(around, attr.Expr)
			}
		}
		if opensAPIPort(body) {
			exprs := slices.Clone(around)
			for _, attr := range body.Attributes {
				exprs = append(exprs, attr.Expr)
			}
			if readsVariable(exprs, locals, "provisioner_cidrs") {
				return true
			}
		}
		for _, b := range body.Blocks {
			if walk(b.Body, around) {
				return true
			}
		}
		return false
	}
	var owners []string
	for _, r := range m.resources {
		if walk(r.Body, nil) {
			owners = append(owners, r.Labels[0]+"."+r.Labels[1])
		}
	}
	sort.Strings(owners)
	return owners
}

// checkProvisionerAccess (rule 19): a module that declares provisioner_cidrs
// opens the API port to it in exactly one place. When pack.yaml lists the
// bootstrap unit provisioner-access, that unit holds the rule, with its own
// state the hand-over can empty, and the module holds none; otherwise the
// module holds it.
func checkProvisionerAccess(pack *cloudprofile.Pack, m *module) ([]string, error) {
	if _, declared := m.variables["provisioner_cidrs"]; !declared {
		return nil, nil
	}
	base := provisionerRuleOwners(m)
	if !slices.Contains(pack.Spec.BootstrapUnits, provisionerAccessUnit) {
		if len(base) == 0 {
			return []string{fmt.Sprintf("no resource of the module opens port %d to var.provisioner_cidrs, and pack.yaml lists no bootstrap unit %s", apiPort, provisionerAccessUnit)}, nil
		}
		return nil, nil
	}
	var problems []string
	for _, r := range base {
		problems = append(problems, fmt.Sprintf("resource %s of the module opens port %d to var.provisioner_cidrs; pack.yaml lists the bootstrap unit %s, which holds that rule", r, apiPort, provisionerAccessUnit))
	}
	unit, ok, err := parseModule(filepath.Join(m.dir, "day2", provisionerAccessUnit))
	if err != nil {
		return nil, err
	}
	if !ok || len(provisionerRuleOwners(unit)) == 0 {
		problems = append(problems, fmt.Sprintf("pack.yaml lists the bootstrap unit %s, and no resource of day2/%s opens port %d to var.provisioner_cidrs", provisionerAccessUnit, provisionerAccessUnit, apiPort))
	}
	return problems, nil
}

// nullDefault reports whether a variable block's default is the literal null.
func nullDefault(block *hclsyntax.Block) bool {
	attr, has := block.Body.Attributes["default"]
	if !has {
		return false
	}
	val, diags := attr.Expr.Value(nil)
	return !diags.HasErrors() && val.IsNull()
}

// mustRead reads a file that was parsed a moment ago.
func mustRead(file string) []byte {
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return nil
	}
	return data
}

// report fails t with one line per problem.
func report(t *testing.T, problems []string) {
	t.Helper()
	for _, p := range problems {
		t.Error(p)
	}
}

// TestNotOfferedTestFindsEachBreach: a pack that lists control-plane in
// spec.rolesNotOffered and lacks the run that asks for a control plane, or
// carries it changed (for example without expect_failures, so a module that
// plans the role passes), fails; so does a pack that lists no role and
// carries the file.
func TestNotOfferedTestFindsEachBreach(t *testing.T) {
	body := "run \"contract_control_plane_not_offered\" {\n  command = plan\n\n  expect_failures = [var.regions]\n}\n"
	exact := "mock_provider \"example\" {}\n\n" + contractMarker + body
	cases := []struct {
		name   string
		listed bool
		file   string // "" = no tests/not-offered.tftest.hcl
		want   string // "" = no problem; otherwise a part of the one problem
	}{
		{"lists the role and carries the exact run", true, exact, ""},
		{"lists no role and carries no file", false, "", ""},
		{"lists the role without the run", true, "", "cannot be read"},
		{"lists the role with the run changed", true, strings.Replace(exact, "  expect_failures = [var.regions]\n", "", 1), "differs after the marker line"},
		{"lists the role with the marker twice", true, contractMarker + exact, "not once"},
		{"lists no role and carries the run", false, exact, "lists no role"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			pack := "spec:\n  contractVersion: \"1\"\n"
			if c.listed {
				pack += "  rolesNotOffered: [control-plane]\n"
			}
			if err := os.WriteFile(filepath.Join(dir, "pack.yaml"), []byte(pack), 0o600); err != nil {
				t.Fatal(err)
			}
			if c.file != "" {
				if err := os.MkdirAll(filepath.Join(dir, "tests"), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "tests", "not-offered.tftest.hcl"), []byte(c.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			roles, err := rolesNotOffered(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(roles, "control-plane"); got != c.listed {
				t.Fatalf("rolesNotOffered lists control-plane: %v, want %v", got, c.listed)
			}
			problems := checkNotOfferedTest(dir, roles, []byte(body))
			switch {
			case c.want == "" && len(problems) != 0:
				t.Errorf("want no problem, got %q", problems)
			case c.want != "" && (len(problems) != 1 || !strings.Contains(problems[0], c.want)):
				t.Errorf("want one problem with %q, got %q", c.want, problems)
			}
		})
	}
}

// peerSourceAttributes are the attributes through which a firewall rule of a
// module names its source.
var peerSourceAttributes = []string{"cidr_ipv4", "remote_ip_prefix", "source_ips"}

// checkPeers (rule 20): a module admits the peers of its Sovereign
// (var.peer_registry_json, the registry entries of the regions that other
// modules build) one address each. The variable carries a validation, which
// refuses a range; every block driven by a local.peer_* value writes its
// source as "${address}/32", a template of one expression and the literal
// "/32" or a for expression whose value is one; a module that declares a
// security group or a firewall holds at least one such block; and
// tests/peers.tftest.hcl holds a run that expects var.peer_registry_json to be
// refused.
func checkPeers(m *module) []string {
	variable, declared := m.variables["peer_registry_json"]
	if !declared {
		return nil // rule 5 reports the missing variable
	}
	var problems []string
	validated := false
	for _, b := range variable.Body.Blocks {
		validated = validated || b.Type == "validation"
	}
	if !validated {
		problems = append(problems, "variable peer_registry_json has no validation: a peer given as a range would reach the firewall")
	}
	firewalls, admits := 0, 0
	var walk func(owner string, body *hclsyntax.Body, driven bool)
	walk = func(owner string, body *hclsyntax.Body, driven bool) {
		if attr, has := body.Attributes["for_each"]; has && refersTo(attr.Expr, "local", isPeerLocal) {
			driven = true
		}
		if driven {
			for _, name := range peerSourceAttributes {
				attr, has := body.Attributes[name]
				if !has {
					continue
				}
				admits++
				if !singleAddress(attr.Expr) {
					problems = append(problems, fmt.Sprintf("resource %s admits a peer through %s without the form \"${address}/32\": a peer is admitted by its one address, never a range", owner, name))
				}
			}
		}
		for _, b := range body.Blocks {
			walk(owner, b.Body, driven)
		}
	}
	for _, r := range m.resources {
		if isFirewallKind(r.Labels[0]) {
			firewalls++
		}
		walk(r.Labels[0]+"."+r.Labels[1], r.Body, false)
	}
	if firewalls > 0 && admits == 0 {
		problems = append(problems, "the module declares a security group or a firewall, and no block of it admits the peers of var.peer_registry_json")
	}
	data, err := os.ReadFile(filepath.Join(m.dir, "tests", "peers.tftest.hcl"))
	if err != nil {
		return append(problems, fmt.Sprintf("tests/peers.tftest.hcl cannot be read: %v", err))
	}
	if !refusesPeerInput(data) {
		problems = append(problems, "tests/peers.tftest.hcl holds no run whose expect_failures names var.peer_registry_json: nothing shows that a peer given as a range is refused")
	}
	return problems
}

// isPeerLocal tells whether a local value holds the peers.
func isPeerLocal(name string) bool { return strings.HasPrefix(name, "peer_") }

// isFirewallKind tells whether a resource type is a security group or a
// firewall.
func isFirewallKind(kind string) bool {
	return strings.HasSuffix(kind, "_security_group") || strings.HasSuffix(kind, "_secgroup") || strings.HasSuffix(kind, "_firewall")
}

// refersTo tells whether expr reads <root>.<name> for a name that match accepts.
func refersTo(expr hclsyntax.Expression, root string, match func(string) bool) bool {
	for _, traversal := range expr.Variables() {
		if traversal.RootName() != root || len(traversal) < 2 {
			continue
		}
		if step, isAttr := traversal[1].(hcl.TraverseAttr); isAttr && match(step.Name) {
			return true
		}
	}
	return false
}

// singleAddress tells whether expr writes one address as "${address}/32": a
// template of one expression and the literal "/32", or a for expression whose
// value is such a template.
func singleAddress(expr hclsyntax.Expression) bool {
	switch e := expr.(type) {
	case *hclsyntax.ForExpr:
		return singleAddress(e.ValExpr)
	case *hclsyntax.TemplateExpr:
		if len(e.Parts) != 2 {
			return false
		}
		if _, literal := e.Parts[0].(*hclsyntax.LiteralValueExpr); literal {
			return false
		}
		suffix, literal := e.Parts[1].(*hclsyntax.LiteralValueExpr)
		return literal && suffix.Val.Type() == cty.String && suffix.Val.AsString() == "/32"
	}
	return false
}

// refusesPeerInput tells whether a test file holds a run whose
// expect_failures names var.peer_registry_json.
func refusesPeerInput(data []byte) bool {
	f, diags := hclsyntax.ParseConfig(data, "peers.tftest.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		return false
	}
	body, isSyntax := f.Body.(*hclsyntax.Body)
	if !isSyntax {
		return false
	}
	for _, b := range body.Blocks {
		if b.Type != "run" {
			continue
		}
		attr, has := b.Body.Attributes["expect_failures"]
		if has && refersTo(attr.Expr, "var", func(name string) bool { return name == "peer_registry_json" }) {
			return true
		}
	}
	return false
}

// TestPeersCheckFindsEachBreach: a module that admits a peer as a range,
// leaves var.peer_registry_json without a validation, declares a firewall and
// admits no peer, or lacks the run of tests/peers.tftest.hcl that refuses a
// range, fails.
func TestPeersCheckFindsEachBreach(t *testing.T) {
	validation := "  validation {\n    condition     = var.peer_registry_json == \"\"\n    error_message = \"No peer.\"\n  }\n"
	variable := "variable \"peer_registry_json\" {\n  type    = string\n  default = \"\"\n" + validation + "}\n"
	rule := "resource \"example_security_group\" \"region\" {}\n\nresource \"example_rule\" \"peer\" {\n  for_each  = local.peer_rules\n  cidr_ipv4 = \"${each.value.address}/32\"\n}\n"
	dynamic := "resource \"example_firewall\" \"main\" {\n  dynamic \"rule\" {\n    for_each = local.peer_ports\n    content {\n      source_ips = [for a in local.peer_addresses : \"${a}/32\"]\n    }\n  }\n}\n"
	test := "run \"peer_range_refused\" {\n  command = plan\n\n  expect_failures = [var.peer_registry_json]\n}\n"
	cases := []struct {
		name, variables, main, test string
		want                        string // "" = no problem; otherwise a part of the one problem
	}{
		{"admits each peer by its address", variable, rule, test, ""},
		{"admits each peer by its address in a dynamic rule", variable, dynamic, test, ""},
		{"declares no firewall and admits no peer", variable, "", test, ""},
		{"admits a peer as the range it was given", variable, strings.Replace(rule, "\"${each.value.address}/32\"", "each.value.address", 1), test, "never a range"},
		{"admits a peer as a /24", variable, strings.Replace(rule, "/32", "/24", 1), test, "never a range"},
		{"admits the peers as ranges in a dynamic rule", variable, strings.Replace(dynamic, "[for a in local.peer_addresses : \"${a}/32\"]", "local.peer_addresses", 1), test, "never a range"},
		{"leaves the variable without a validation", strings.Replace(variable, validation, "", 1), rule, test, "no validation"},
		{"declares a firewall and admits no peer", variable, "resource \"example_security_group\" \"region\" {}\n", test, "no block of it admits"},
		{"carries no peers test", variable, rule, "", "cannot be read"},
		{"carries the peers test without the refused range", variable, rule, strings.Replace(test, "  expect_failures = [var.peer_registry_json]\n", "", 1), "no run"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "variables.tf"), []byte(c.variables), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(c.main), 0o600); err != nil {
				t.Fatal(err)
			}
			if c.test != "" {
				if err := os.MkdirAll(filepath.Join(dir, "tests"), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "tests", "peers.tftest.hcl"), []byte(c.test), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			m, ok, err := parseModule(dir)
			if err != nil || !ok {
				t.Fatalf("parseModule: ok %v, err %v", ok, err)
			}
			problems := checkPeers(m)
			switch {
			case c.want == "" && len(problems) != 0:
				t.Errorf("want no problem, got %q", problems)
			case c.want != "" && (len(problems) != 1 || !strings.Contains(problems[0], c.want)):
				t.Errorf("want one problem with %q, got %q", c.want, problems)
			}
		})
	}
}

// siteTunnelFields are the fields of regions[].siteTunnel of the network
// registry and the type of each: the one shape of the entry that every pack
// declaring the site tunnel publishes (PROVIDER-INTERFACE.md section 2.3).
var siteTunnelFields = map[string]string{
	"endpoint":       "string",
	"gatewayAddress": "string",
	"mtu":            "number",
	"port":           "number",
	"tunnelAddress":  "string",
}

// checkSiteTunnel (rule 21): a pack offers the site tunnel to the regions of
// another pack when an object of its *.tf files has the key siteTunnel (the
// entry of regions[] in the network registry). Such a pack carries
// tests/site-tunnel.tftest.hcl, and a pack without the key carries no such
// file; the object holds exactly the fields of siteTunnelFields, and no field
// holds a value the source fixes as another type than the field's; and
// document, the text of PROVIDER-INTERFACE.md, names `siteTunnel`. How a pack
// builds the tunnel's resources is the pack's own business: nothing here
// reads them.
func checkSiteTunnel(m *module, document []byte) []string {
	locals := map[string]hclsyntax.Expression{}
	variables := map[string]string{}
	var entries []hclsyntax.Expression
	for _, body := range m.bodies {
		for _, b := range body.Blocks {
			switch {
			case b.Type == "locals":
				for name, attr := range b.Body.Attributes {
					locals[name] = attr.Expr
				}
			case b.Type == "variable" && len(b.Labels) == 1 && b.Body.Attributes["type"] != nil:
				variables[b.Labels[0]] = hcl.ExprAsKeyword(b.Body.Attributes["type"].Expr)
			}
		}
		_ = hclsyntax.VisitAll(body, func(n hclsyntax.Node) hcl.Diagnostics {
			if object, isObject := n.(*hclsyntax.ObjectConsExpr); isObject {
				for _, item := range object.Items {
					if objectKey(item.KeyExpr) == "siteTunnel" {
						entries = append(entries, item.ValueExpr)
					}
				}
			}
			return nil
		})
	}
	_, statErr := os.Stat(filepath.Join(m.dir, "tests", "site-tunnel.tftest.hcl"))
	tested := statErr == nil
	switch {
	case len(entries) == 0 && !tested:
		return nil
	case len(entries) == 0:
		return []string{"tests/site-tunnel.tftest.hcl exists and no object of the module has the key siteTunnel: the network registry publishes no site tunnel"}
	}
	var problems []string
	if !tested {
		problems = append(problems, "the network registry names siteTunnel and tests/site-tunnel.tftest.hcl does not exist: nothing holds the site tunnel's resources, nor that a module of one cloud plans none")
	}
	var fields []string
	for field := range siteTunnelFields {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	for _, entry := range entries {
		object := resolveObject(entry, locals, 0)
		if object == nil {
			problems = append(problems, "regions[].siteTunnel is not an object of literal keys, directly or through a local value")
			continue
		}
		var keys []string
		for _, item := range object.Items {
			key := objectKey(item.KeyExpr)
			keys = append(keys, key)
			want, isField := siteTunnelFields[key]
			if got := valueType(item.ValueExpr, locals, variables, 0); isField && got != "" && got != want {
				problems = append(problems, fmt.Sprintf("regions[].siteTunnel.%s is a %s, not a %s", key, got, want))
			}
		}
		sort.Strings(keys)
		if strings.Join(keys, ",") != strings.Join(fields, ",") {
			problems = append(problems, fmt.Sprintf("regions[].siteTunnel holds the keys %q, not exactly the fields %q", keys, fields))
		}
	}
	if !strings.Contains(string(document), "`siteTunnel`") {
		problems = append(problems, "PROVIDER-INTERFACE.md does not name `siteTunnel`: the field is not part of the contract")
	}
	return problems
}

// objectKey is the name of a key of an object constructor: a bare word or a
// literal string; "" for any other key.
func objectKey(expr hclsyntax.Expression) string {
	if key, isKey := expr.(*hclsyntax.ObjectConsKeyExpr); isKey {
		if word := hcl.ExprAsKeyword(key.Wrapped); word != "" {
			return word
		}
		expr = key.Wrapped
	}
	val, diags := expr.Value(nil)
	if diags.HasErrors() || !val.IsKnown() || val.IsNull() || val.Type() != cty.String {
		return ""
	}
	return val.AsString()
}

// resolveObject follows expr through parentheses, an index, the value of a
// for expression and a local value to the object constructor it yields, or
// nil.
func resolveObject(expr hclsyntax.Expression, locals map[string]hclsyntax.Expression, depth int) *hclsyntax.ObjectConsExpr {
	if depth > 8 {
		return nil
	}
	switch e := expr.(type) {
	case *hclsyntax.ObjectConsExpr:
		return e
	case *hclsyntax.ParenthesesExpr:
		return resolveObject(e.Expression, locals, depth+1)
	case *hclsyntax.IndexExpr:
		return resolveObject(e.Collection, locals, depth+1)
	case *hclsyntax.ForExpr:
		return resolveObject(e.ValExpr, locals, depth+1)
	case *hclsyntax.ScopeTraversalExpr:
		if e.Traversal.RootName() != "local" || len(e.Traversal) < 2 {
			return nil
		}
		step, isAttr := e.Traversal[1].(hcl.TraverseAttr)
		if !isAttr || locals[step.Name] == nil {
			return nil
		}
		return resolveObject(locals[step.Name], locals, depth+1)
	}
	return nil
}

// valueType is the type, "string", "number" or "bool", that the source fixes
// for expr: a literal, a template, an arithmetic or comparing operation, a
// function that returns one type, a variable of a declared primitive type,
// or a local value or conditional that comes to one of those. It is "" when
// the source does not fix the type, as for an attribute of a resource or an
// element of a collection.
func valueType(expr hclsyntax.Expression, locals map[string]hclsyntax.Expression, variables map[string]string, depth int) string {
	if expr == nil || depth > 8 {
		return ""
	}
	switch e := expr.(type) {
	case *hclsyntax.LiteralValueExpr:
		switch e.Val.Type() {
		case cty.String:
			return "string"
		case cty.Number:
			return "number"
		case cty.Bool:
			return "bool"
		}
	case *hclsyntax.TemplateExpr:
		return "string"
	case *hclsyntax.TemplateWrapExpr:
		return valueType(e.Wrapped, locals, variables, depth+1)
	case *hclsyntax.ParenthesesExpr:
		return valueType(e.Expression, locals, variables, depth+1)
	case *hclsyntax.BinaryOpExpr:
		switch e.Op {
		case hclsyntax.OpAdd, hclsyntax.OpSubtract, hclsyntax.OpMultiply, hclsyntax.OpDivide, hclsyntax.OpModulo:
			return "number"
		}
		return "bool"
	case *hclsyntax.ConditionalExpr:
		if t := valueType(e.TrueResult, locals, variables, depth+1); t == valueType(e.FalseResult, locals, variables, depth+1) {
			return t
		}
	case *hclsyntax.FunctionCallExpr:
		switch e.Name {
		case "tostring", "cidrhost", "format", "join", "lower", "upper", "trimspace":
			return "string"
		case "tonumber", "parseint", "floor", "ceil", "max", "min", "abs":
			return "number"
		}
	case *hclsyntax.ScopeTraversalExpr:
		if len(e.Traversal) != 2 {
			return ""
		}
		step, isAttr := e.Traversal[1].(hcl.TraverseAttr)
		switch {
		case !isAttr:
			return ""
		case e.Traversal.RootName() == "local":
			return valueType(locals[step.Name], locals, variables, depth+1)
		case e.Traversal.RootName() == "var":
			return variables[step.Name]
		}
	}
	return ""
}

// TestSiteTunnelCheckFindsEachBreach: a pack that publishes siteTunnel
// without its test, carries the test without the field, publishes other
// fields, gives a field a value of another type, or is not named by the
// interface document, fails; a pack with neither passes, and so does a pack
// that publishes the entry and builds no resource of any given form.
func TestSiteTunnelCheckFindsEachBreach(t *testing.T) {
	registry := "locals {\n  tunnel_by_region = {\n    for c in local.region_keys : c => {\n      endpoint       = \"203.0.113.10\"\n      port           = 51820\n      gatewayAddress = \"10.20.1.10\"\n      tunnelAddress  = \"10.191.255.1\"\n      mtu            = local.tunnel_mtu\n    }\n  }\n  tunnel_mtu = 1420\n}\n\noutput \"network_registry\" {\n  value = jsonencode({ regions = [for c in local.region_keys : merge({ code = c }, { siteTunnel = local.tunnel_by_region[c] })] })\n}\n"
	document := "### 2.3 The site tunnel (`siteTunnel`)\n"
	cases := []struct {
		name, main, document string
		test                 bool
		want                 string // "" = no problem; otherwise a part of the one problem
	}{
		{"publishes the site tunnel, carries its test and builds no resource of a given form", registry, document, true, ""},
		{"offers no site tunnel", "resource \"example_rule\" \"peer\" {}\n", document, false, ""},
		{"publishes the site tunnel without its test", registry, document, false, "does not exist"},
		{"carries the test without the field", "resource \"example_rule\" \"peer\" {}\n", document, true, "no object of the module"},
		{"publishes a field too few", strings.Replace(registry, "      tunnelAddress  = \"10.191.255.1\"\n", "", 1), document, true, "not exactly"},
		{"publishes a field too many", strings.Replace(registry, "      port           = 51820\n", "      port           = 51820\n      peers          = []\n", 1), document, true, "not exactly"},
		{"publishes a value that is no object", strings.Replace(registry, "{ siteTunnel = local.tunnel_by_region[c] }", "{ siteTunnel = c }", 1), document, true, "not an object"},
		{"publishes the port as a string", strings.Replace(registry, "port           = 51820", "port           = \"51820\"", 1), document, true, "siteTunnel.port is a string, not a number"},
		{"publishes the mtu from a variable of another type", strings.Replace(registry, "local.tunnel_mtu\n", "var.tunnel_mtu\n", 1) + "variable \"tunnel_mtu\" {\n  type = string\n}\n", document, true, "siteTunnel.mtu is a string, not a number"},
		{"is not named by the interface document", registry, "| `regions[].meshEndpoint` | object | The mesh |\n", true, "does not name"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(c.main), 0o600); err != nil {
				t.Fatal(err)
			}
			if c.test {
				if err := os.MkdirAll(filepath.Join(dir, "tests"), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "tests", "site-tunnel.tftest.hcl"), []byte("run \"paired_region\" {\n  command = plan\n}\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			m, ok, err := parseModule(dir)
			if err != nil || !ok {
				t.Fatalf("parseModule: ok %v, err %v", ok, err)
			}
			problems := checkSiteTunnel(m, []byte(c.document))
			switch {
			case c.want == "" && len(problems) != 0:
				t.Errorf("want no problem, got %q", problems)
			case c.want != "" && (len(problems) != 1 || !strings.Contains(problems[0], c.want)):
				t.Errorf("want one problem with %q, got %q", c.want, problems)
			}
		})
	}
}

// TestProviderPacks checks every pack below providersDir() against module
// contract version 1.
func TestProviderPacks(t *testing.T) {
	dir := providersDir()
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, cloudprofile.ContractDir, "contract.json")))
	if err != nil {
		t.Fatal(err)
	}
	var contract contractFile
	if err := json.Unmarshal(raw, &contract); err != nil {
		t.Fatalf("contract.json: %v", err)
	}
	if contract.Version != "1" || len(contract.Variables) == 0 || len(contract.Outputs) == 0 || len(contract.TemplateInputs) == 0 {
		t.Fatalf("contract.json: version %q with %d variables, %d outputs and %d template inputs", contract.Version, len(contract.Variables), len(contract.Outputs), len(contract.TemplateInputs))
	}
	body, err := os.ReadFile(filepath.Clean(filepath.Join(dir, cloudprofile.ContractDir, "contract.tftest.body.hcl")))
	if err != nil {
		t.Fatal(err)
	}
	notOfferedBody, err := os.ReadFile(filepath.Clean(filepath.Join(dir, cloudprofile.ContractDir, "not-offered.tftest.body.hcl")))
	if err != nil {
		t.Fatal(err)
	}
	// Load and LoadPacks validate every profile.yaml and pack.yaml against
	// their schema and compare each name with its directory.
	profiles, err := cloudprofile.Load(dir)
	if err != nil {
		t.Fatalf("profiles: %v", err)
	}
	packs, err := cloudprofile.LoadPacks(dir)
	if err != nil {
		t.Fatalf("packs: %v", err)
	}
	if len(packs) == 0 || len(packs) != len(profiles) {
		t.Fatalf("%d packs and %d profiles below %s", len(packs), len(profiles), dir)
	}
	names := make([]string, 0, len(packs))
	for name := range packs {
		names = append(names, name)
	}
	sort.Strings(names)

	modules := map[string]*module{}
	for _, name := range names {
		m, ok, err := parseModule(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !ok {
			t.Fatalf("%s: the pack has no *.tf file", name)
		}
		modules[name] = m
	}

	for _, name := range names {
		pack, profile, m := packs[name], profiles[name], modules[name]
		t.Run(name, func(t *testing.T) {
			if pack.Spec.ContractVersion != contract.Version {
				t.Errorf("pack.yaml spec.contractVersion is %q; the contract is version %q", pack.Spec.ContractVersion, contract.Version)
			}
			t.Run("variables", func(t *testing.T) { report(t, checkVariables(&contract, m)) })
			t.Run("outputs", func(t *testing.T) { report(t, checkOutputs(&contract, m)) })
			t.Run("day2 facts", func(t *testing.T) { report(t, checkDay2Facts(m)) })
			t.Run("tofu providers", func(t *testing.T) {
				problems, err := checkTofuProviders(pack, m)
				if err != nil {
					t.Fatal(err)
				}
				report(t, problems)
			})
			t.Run("boot data", func(t *testing.T) { report(t, checkBootData(m)) })
			t.Run("no node port", func(t *testing.T) { report(t, checkNoNodePort(m)) })
			t.Run("contract test", func(t *testing.T) { report(t, checkContractTest(m.dir, body)) })
			t.Run("roles not offered", func(t *testing.T) {
				roles, err := rolesNotOffered(m.dir)
				if err != nil {
					t.Fatal(err)
				}
				report(t, checkNotOfferedTest(m.dir, roles, notOfferedBody))
			})
			t.Run("seal", func(t *testing.T) {
				problems, err := checkSeal(profile, m)
				if err != nil {
					t.Fatal(err)
				}
				report(t, problems)
			})

			// identity mode: spec.identity.mode is minted exactly when the
			// pack's adapter mints identities (providers.IdentityManager);
			// provider-identity answers mint, rotate and revoke of any other
			// adapter with exit code 4, and ownership-pivot then cannot install
			// a key of the Sovereign's own.
			t.Run("control plane needs node content", func(t *testing.T) {
				if !profile.Spec.Bootstrap.ControlPlaneNeedsNodeContent {
					return
				}
				dir, err := os.Getwd()
				if err != nil {
					t.Fatal(err)
				}
				for {
					if _, err := os.Stat(filepath.Join(dir, "infra", "providers", name, "variables.tf")); err == nil {
						dir = filepath.Join(dir, "infra", "providers", name)
						break
					}
					parent := filepath.Dir(dir)
					if parent == dir {
						t.Fatalf("the module of %s cannot be found", name)
					}
					dir = parent
				}
				roles, err := rolesNotOffered(dir)
				if err != nil {
					t.Fatal(err)
				}
				if slices.Contains(roles, "control-plane") {
					t.Fatalf("spec.bootstrap.controlPlaneNeedsNodeContent is true, but pack.yaml does not offer the control plane")
				}
				vars, err := os.ReadFile(filepath.Join(dir, "variables.tf")) // #nosec G304 -- a file of a pack folder of the repository
				if err != nil {
					t.Fatal(err)
				}
				for _, v := range []string{"node_content_digest", "node_content_version"} {
					if !strings.Contains(string(vars), "variable \""+v+"\"") {
						t.Fatalf("spec.bootstrap.controlPlaneNeedsNodeContent is true, but the module does not declare the input %s", v)
					}
				}
			})
			t.Run("identity mode", func(t *testing.T) {
				p, err := providers.Get(name)
				if err != nil {
					t.Fatalf("spec.identity.mode %q cannot be judged: %v", profile.Spec.Identity.Mode, err)
				}
				_, mints := p.(providers.IdentityManager)
				if want := map[bool]string{true: "minted", false: "supplied"}[mints]; profile.Spec.Identity.Mode != want {
					t.Errorf("profile.yaml spec.identity.mode is %q; the adapter %s, so it is %s", profile.Spec.Identity.Mode,
						map[bool]string{true: "mints identities", false: "does not mint identities"}[mints], want)
				}
				// The release of a Sovereign on several clouds asks each cloud
				// both questions; a pack without one holds every such release.
				if _, ok := p.(providers.KeyProber); !ok {
					t.Error("the adapter does not implement providers.KeyProber")
				}
				if _, ok := p.(providers.ParentAccess); !ok {
					t.Error("the adapter does not implement providers.ParentAccess")
				}
				// Who can end a key is told from the profile: caller exactly
				// when the adapter has every own-key verb. Without the two
				// fields the owner of a supplied key is shown nothing.
				_, owns := p.(providers.OwnKeyManager)
				own, console := profile.Spec.Identity.OwnKey, profile.Spec.Identity.Console
				if api := map[bool]string{true: "caller", false: "none"}[owns]; own.API != api {
					t.Errorf("profile.yaml spec.identity.ownKey.api is %q; from the adapter's own-key verbs it is %q", own.API, api)
				}
				if m := own.Measured; m != nil && m.Caller != owns {
					t.Errorf("profile.yaml spec.identity.ownKey.measured.caller is %v of %s; ownKey.api is %q and the adapter's own-key verbs follow the measurement", m.Caller, m.Day, own.API)
				}
				if m := own.Measured; m != nil && m.Version != 0 && m.Pack != name {
					t.Errorf("profile.yaml spec.identity.ownKey.measured was made with the pack %q; no Sovereign on this pack ends a key by it", m.Pack)
				}
				if profile.Spec.Identity.Mode != "supplied" {
					return
				}
				// given-server is a machine and no cloud: it has no cloud key
				// and names none (cloudprofile, TestOwnKeyFields).
				if noKey := name == "given-server"; (own.KeySecretField == "") != noKey || console == nil {
					t.Fatal("a pack of identity mode supplied sets spec.identity.ownKey and spec.identity.console")
				}
				fields := map[string]bool{"": true}
				for _, f := range profile.Spec.Credentials.Fields {
					fields[f.Key] = true
				}
				for _, f := range []string{own.KeyIDField, own.KeySecretField} {
					if !fields[f] {
						t.Errorf("spec.identity.ownKey names %q, which is no field of spec.credentials", f)
					}
				}
			})
			// Every pack says which key opens its object store, and its adapter
			// has exactly the verbs that this answer allows: an owner's key has
			// none that ends it.
			t.Run("object storage key", func(t *testing.T) {
				p, err := providers.Get(name)
				if err != nil {
					t.Fatal(err)
				}
				_, reads := p.(providers.StorageKeyReader)
				_, ends := p.(providers.StorageKeyManager)
				key := profile.Spec.Identity.ObjectStorageKey
				want, known := map[string][2]bool{
					providers.StorageKeyOfInstallation: {true, true}, providers.StorageKeyOfOwner: {true, false},
					providers.StorageKeyIsCloudKey: {}, providers.StorageKeyNone: {},
				}[key.Source]
				if !known {
					t.Fatalf("profile.yaml spec.identity.objectStorageKey.source is %q; the pack says which key opens its object store", key.Source)
				}
				if got := [2]bool{reads, ends}; got != want {
					t.Errorf("the key of the object store is %q, so the adapter reads it: %v and ends it: %v; it has the verbs %v", key.Source, want[0], want[1], got)
				}
				secret := map[string]bool{"": key.Source != providers.StorageKeyOfOwner}
				for _, f := range profile.Spec.Credentials.Fields {
					secret[f.Key] = f.Secret
				}
				if !secret[key.KeyIDField] || !secret[key.KeySecretField] {
					t.Errorf("spec.identity.objectStorageKey %+v names no secret field of spec.credentials", key)
				}
				if own := profile.Spec.Identity.OwnKey.KeySecretField; key.Source == providers.StorageKeyIsCloudKey && own == "" {
					t.Error("the cloud key opens the object store, but the pack has no cloud key")
				}
			})

			// The sub-tests adapter and overlay wait for the package that
			// makes them true for every pack. That package removes the
			// Skip line.
			t.Run("adapter", func(t *testing.T) {
				t.Skip("until CLD-088")
				if _, err := os.Stat(filepath.Join(repoRoot(), filepath.FromSlash(pack.Spec.Adapter))); err != nil {
					t.Errorf("the adapter root of pack.yaml: %v", err)
				}
				if _, err := providers.Get(name); err != nil {
					t.Errorf("no adapter is registered: %v", err)
				}
			})
			t.Run("template inputs", func(t *testing.T) {
				calls, err := templateArguments(m)
				if err != nil {
					t.Fatal(err)
				}
				if len(calls) == 0 {
					t.Fatalf("the module does not render %s", sharedTemplate)
				}
				// The arguments every module passes: the contract's
				// template inputs and the neutral arguments. A module
				// passes exactly those, in every call.
				first, err := templateArguments(modules[names[0]])
				if err != nil || len(first) == 0 {
					t.Fatalf("%s: no call of the shared template to compare with: %v", names[0], err)
				}
				for i, got := range calls {
					for _, input := range contract.TemplateInputs {
						if !got[input] {
							t.Errorf("call %d of the shared template does not pass the contract input %q", i+1, input)
						}
					}
					for arg := range got {
						if !first[0][arg] {
							t.Errorf("call %d of the shared template passes %q, which %s does not pass", i+1, arg, names[0])
						}
					}
					for arg := range first[0] {
						if !got[arg] {
							t.Errorf("call %d of the shared template does not pass %q, which %s passes", i+1, arg, names[0])
						}
					}
				}
				// gateway_host_network is a literal in every call, and it
				// is true exactly when the profile's front door reaches
				// the nodes on their host ports. No module reads
				// profile.yaml: the provisioner stages only *.tf and
				// *.tftpl files of a module.
				want := profile.Spec.Network.LoadBalancer.Mode == "external-hostport"
				for i, got := range templateBool(m, "gateway_host_network") {
					switch {
					case got == nil:
						t.Errorf("call %d of the shared template does not pass gateway_host_network as a literal true or false", i+1)
					case *got != want:
						t.Errorf("call %d of the shared template passes gateway_host_network = %t; profile.yaml spec.network.loadBalancer.mode is %q", i+1, *got, profile.Spec.Network.LoadBalancer.Mode)
					}
				}
			})
			// The Flux Kustomization provider-pack applies the overlay
			// folder of pack.yaml from the kit key that first boot writes
			// from the template input provider_overlay_path. The folder
			// holds a kustomization.yaml (without one Flux would build every
			// file below it) and the mark overlay-check that provider-pack
			// requires, and every call of the shared template passes the
			// folder as a literal, so the key never names a path that is not
			// this overlay.
			t.Run("overlay", func(t *testing.T) {
				for _, f := range []string{"kustomization.yaml", "overlay-check/kustomization.yaml"} {
					if _, err := os.Stat(filepath.Join(repoRoot(), filepath.FromSlash(pack.Spec.Overlay), filepath.FromSlash(f))); err != nil {
						t.Errorf("the overlay root of pack.yaml: %v", err)
					}
				}
				// Every call passes the input (rule 14), so the literals
				// found are one per call.
				got, _, err := substituteLiterals(m, map[string]string{"provider_overlay_path": ""})
				if err != nil {
					t.Fatal(err)
				}
				if calls := len(templateBool(m, "gateway_host_network")); calls == 0 || len(got["provider_overlay_path"]) != calls {
					t.Errorf("%d calls of the shared template, %d literals of provider_overlay_path", calls, len(got["provider_overlay_path"]))
				}
				for _, v := range got["provider_overlay_path"] {
					if v != "./"+pack.Spec.Overlay {
						t.Errorf("a call of the shared template passes provider_overlay_path %q, not the overlay of pack.yaml %q", v, "./"+pack.Spec.Overlay)
					}
				}
			})
			// Rule 16: the neutral substitutes of the pack are the values of
			// its profile, each a literal the module writes once or more or
			// the input that its writer gives from the profile.
			t.Run("neutral substitutes", func(t *testing.T) {
				want := neutralSubstituteValues(profile)
				got, refs, err := substituteLiterals(m, want)
				if err != nil {
					t.Fatal(err)
				}
				report(t, checkNeutralSubstitutes(want, got, refs, m.variables))
			})
			// Rules 18 and 19 (CLD-176): the bootstrap units of pack.yaml,
			// and the one place that opens the API port to the provisioner.
			t.Run("bootstrap units", func(t *testing.T) {
				problems, err := checkBootstrapUnits(pack, m)
				if err != nil {
					t.Fatal(err)
				}
				report(t, problems)
			})
			t.Run("provisioner access", func(t *testing.T) {
				problems, err := checkProvisionerAccess(pack, m)
				if err != nil {
					t.Fatal(err)
				}
				report(t, problems)
			})
			// Rule 20: the peers of the Sovereign, one address each.
			t.Run("peers", func(t *testing.T) {
				report(t, checkPeers(m))
			})
			// Rule 21: the site tunnel to the regions of another pack.
			t.Run("site tunnel", func(t *testing.T) {
				document, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "PROVIDER-INTERFACE.md")))
				if err != nil {
					t.Fatal(err)
				}
				report(t, checkSiteTunnel(m, document))
			})
		})
	}
}

// ── The capability providers.InventoryLister ───────────────────────────────

// inventoryFixture is the file testdata/inventory-conformance.json in the
// folder of an adapter that implements providers.InventoryLister: the
// credentials and the scope of one listing (the answers are recorded, so no
// credential is real), the recorded answers of its requests in the order the
// adapter sends them, and the machines it must list.
type inventoryFixture struct {
	Creds   map[string]string            `json:"creds"`
	Scope   providers.InventoryScope     `json:"scope"`
	Answers []recordedAnswer             `json:"answers"`
	Want    []providers.InventoryMachine `json:"want"`
}

// recordedAnswer answers one request. Request is "<method> <path>", then
// "?" and the query in sorted order when there is one.
type recordedAnswer struct {
	Request string          `json:"request"`
	Status  int             `json:"status"`
	Body    json.RawMessage `json:"body"`
}

// text is the body to send: a body recorded as a JSON string is sent as the
// text it holds (an answer that is not JSON, such as XML), any other body as
// recorded.
func (a recordedAnswer) text() string {
	var s string
	if err := json.Unmarshal(a.Body, &s); err == nil {
		return s
	}
	return string(a.Body)
}

// readInventoryFixture reads and checks the fixture at path.
func readInventoryFixture(path string) (inventoryFixture, error) {
	var fx inventoryFixture
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return fx, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&fx); err != nil {
		return fx, fmt.Errorf("%s: %w", path, err)
	}
	if err := fx.Scope.Check(); err != nil {
		return fx, fmt.Errorf("%s: %w", path, err)
	}
	if len(fx.Scope.NetworkIDs) < 2 || len(fx.Answers) == 0 || len(fx.Want) == 0 {
		return fx, fmt.Errorf("%s: %d networks, %d answers and %d machines; a fixture needs two networks or more, an answer and a machine", path, len(fx.Scope.NetworkIDs), len(fx.Answers), len(fx.Want))
	}
	for _, a := range fx.Answers {
		if m, _, _ := strings.Cut(a.Request, " "); !readMethod(m) {
			return fx, fmt.Errorf("%s: the recorded request %q is not a read", path, a.Request)
		}
	}
	return fx, nil
}

func readMethod(method string) bool { return method == http.MethodGet || method == http.MethodHead }

// recorded is the answer of the recording transport.
func recorded(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

// replay is the recording transport: it records every request, then answers
// it from the recorded answers. It refuses every request that is not a read
// after recording it, and fails request number fail (from 1) with failure.
type replay struct {
	answers map[string]recordedAnswer
	fail    int
	failure func() (*http.Response, error)

	mu   sync.Mutex
	sent []string // "<method> <path>[?<query>]" of every request, in order
}

func newReplay(answers []recordedAnswer) *replay {
	r := &replay{answers: map[string]recordedAnswer{}}
	for _, a := range answers {
		r.answers[a.Request] = a
	}
	return r
}

func (r *replay) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	key := req.Method + " " + req.URL.Path
	if q := req.URL.Query(); len(q) > 0 {
		key += "?" + q.Encode()
	}
	r.mu.Lock()
	r.sent = append(r.sent, key)
	n := len(r.sent)
	r.mu.Unlock()
	if !readMethod(req.Method) {
		return nil, fmt.Errorf("the recording transport refuses %s: an inventory only reads", key)
	}
	var resp *http.Response
	var err error
	if a, ok := r.answers[key]; n == r.fail {
		resp, err = r.failure()
	} else if ok {
		resp = recorded(a.Status, a.text())
	} else {
		return nil, fmt.Errorf("no recorded answer to %s", key)
	}
	if resp != nil {
		resp.Request = req
	}
	return resp, err
}

func (r *replay) requests() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.sent)
}

// listThrough runs one listing of lister with every request through r.
func listThrough(lister providers.InventoryLister, creds map[string]string, scope providers.InventoryScope, r *replay) (providers.InventoryResult, error) {
	ctx := providers.WithInventoryTransport(context.Background(), func(http.RoundTripper) http.RoundTripper { return r })
	return lister.ListMachines(ctx, providers.ProviderCreds{Raw: creds}, scope)
}

// inventoryFailures are the ways each request of a listing is made to fail
// (rule 2), with the part of the error text that names the reason.
var inventoryFailures = []struct {
	name   string
	answer func() (*http.Response, error)
	reason string
}{
	{"an error of the cloud", func() (*http.Response, error) {
		return recorded(http.StatusInternalServerError, `{"error":"recorded"}`), nil
	}, "500"},
	{"a rate limit", func() (*http.Response, error) {
		return recorded(http.StatusTooManyRequests, `{"error":"recorded"}`), nil
	}, "429"},
	{"a timeout", func() (*http.Response, error) { return nil, errors.New("i/o timeout (recorded)") }, "i/o timeout"},
	{"an answer that cannot be read", func() (*http.Response, error) { return recorded(http.StatusOK, `{"recorded`), nil }, "cannot be read"},
}

// incompleteScopes are the scopes of rule 3 that are refused before any
// request: each is scope with one part missing or wrong.
func incompleteScopes(scope providers.InventoryScope) []struct {
	name  string
	scope providers.InventoryScope
} {
	with := func(change func(*providers.InventoryScope)) providers.InventoryScope {
		c := scope
		c.NetworkIDs = slices.Clone(scope.NetworkIDs)
		change(&c)
		return c
	}
	return []struct {
		name  string
		scope providers.InventoryScope
	}{
		{"no network", with(func(c *providers.InventoryScope) { c.NetworkIDs = nil })},
		{"an empty network list", with(func(c *providers.InventoryScope) { c.NetworkIDs = []string{} })},
		{"an empty network", with(func(c *providers.InventoryScope) { c.NetworkIDs = append(c.NetworkIDs, "") })},
		{"a network named twice", with(func(c *providers.InventoryScope) { c.NetworkIDs = append(c.NetworkIDs, c.NetworkIDs[0]) })},
		{"no name prefix", with(func(c *providers.InventoryScope) { c.NamePrefix = "" })},
		{"a blank name prefix", with(func(c *providers.InventoryScope) { c.NamePrefix = " " })},
		{"a name prefix that ends with the separator", with(func(c *providers.InventoryScope) { c.NamePrefix += "-" })},
		{"no cloud region", with(func(c *providers.InventoryScope) { c.CloudRegion = "" })},
	}
}

// checkInventory runs lister against fx and returns every breach of the four
// rules of providers/inventory.go.
func checkInventory(lister providers.InventoryLister, fx inventoryFixture) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	reads := func(when string, r *replay) {
		for _, s := range r.requests() {
			if m, _, _ := strings.Cut(s, " "); !readMethod(m) {
				add("%s: the adapter sent %s; an inventory sends read requests only", when, s)
			}
		}
	}

	// Rule 3: a scope that is not complete is refused before any request.
	for _, c := range incompleteScopes(fx.Scope) {
		r := newReplay(fx.Answers)
		res, err := listThrough(lister, fx.Creds, c.scope, r)
		if !errors.Is(err, providers.ErrScopeRequired) {
			add("a scope with %s: error %v, want providers.ErrScopeRequired", c.name, err)
		}
		if n := len(r.requests()); n != 0 || len(res.Machines) != 0 {
			add("a scope with %s: %d requests and %d machines, want none", c.name, n, len(res.Machines))
		}
	}

	// Rules 1, 3 and 4 on the complete listing.
	r := newReplay(fx.Answers)
	res, err := listThrough(lister, fx.Creds, fx.Scope, r)
	reads("the complete listing", r)
	if err != nil {
		add("the complete listing: %v", err)
	}
	want := make([]string, 0, len(fx.Answers))
	for _, a := range fx.Answers {
		want = append(want, a.Request)
	}
	if sent := r.requests(); !slices.Equal(sent, want) {
		add("the complete listing sent %q through providers.InventoryTransport, want the recorded requests %q", sent, want)
	}
	if !reflect.DeepEqual(res.Machines, fx.Want) {
		got, _ := json.Marshal(res.Machines)
		exp, _ := json.Marshal(fx.Want)
		add("the complete listing lists\n%s\nwant\n%s", got, exp)
	}
	for _, p := range scopeProblems(fx.Scope, res, true) {
		add("the complete listing: %s", p)
	}
	for _, m := range res.Machines {
		for _, p := range machineProblems(fx.Scope, m) {
			add("machine %q: %s", m.Name, p)
		}
	}

	// Rule 2: each request of the listing fails once, in each way.
	for k := 1; k <= len(fx.Answers); k++ {
		for _, f := range inventoryFailures {
			when := fmt.Sprintf("request %d failing with %s", k, f.name)
			r := newReplay(fx.Answers)
			r.fail, r.failure = k, f.answer
			res, err := listThrough(lister, fx.Creds, fx.Scope, r)
			reads(when, r)
			switch {
			case !errors.Is(err, providers.ErrInventoryNotKnown):
				add("%s: error %v, want providers.ErrInventoryNotKnown", when, err)
			case !strings.Contains(err.Error(), f.reason):
				add("%s: the error %q does not name the reason %q", when, err, f.reason)
			}
			if len(res.Machines) != 0 {
				add("%s: %d machines, want none", when, len(res.Machines))
			}
			for _, p := range scopeProblems(fx.Scope, res, false) {
				add("%s: %s", when, p)
			}
		}
	}
	return problems
}

// scopeProblems checks the scope results of res: one per network of scope,
// in its order; each Readable without an error and with the count of its
// machines when readable, else not Readable, with an error and no count.
func scopeProblems(scope providers.InventoryScope, res providers.InventoryResult, readable bool) []string {
	if len(res.Scopes) != len(scope.NetworkIDs) {
		return []string{fmt.Sprintf("%d scope results, want one per network: %q", len(res.Scopes), scope.NetworkIDs)}
	}
	var problems []string
	for i, s := range res.Scopes {
		n := 0
		for _, m := range res.Machines {
			if m.Network == s.Name {
				n++
			}
		}
		switch {
		case s.Name != scope.NetworkIDs[i]:
			problems = append(problems, fmt.Sprintf("scope result %d is network %q, want %q", i+1, s.Name, scope.NetworkIDs[i]))
		case readable && (!s.Readable || s.Error != "" || s.Count != n):
			problems = append(problems, fmt.Sprintf("network %q: readable %t, error %q, count %d; want readable, no error, count %d", s.Name, s.Readable, s.Error, s.Count, n))
		case !readable && (s.Readable || s.Error == "" || s.Count != 0):
			problems = append(problems, fmt.Sprintf("network %q: readable %t, error %q, count %d; want not readable, the reason, count 0", s.Name, s.Readable, s.Error, s.Count))
		}
	}
	return problems
}

// machineProblems checks one machine against rules 3 and 4.
func machineProblems(scope providers.InventoryScope, m providers.InventoryMachine) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if m.ID == "" || m.Name == "" {
		add("no id or no name")
	}
	if m.Name != scope.NamePrefix && !strings.HasPrefix(m.Name, scope.NamePrefix+"-") {
		add("the name is not the prefix %q or the prefix and a dash", scope.NamePrefix)
	}
	if m.Region != scope.CloudRegion {
		add("region %q, want the cloud region read, %q", m.Region, scope.CloudRegion)
	}
	if !slices.Contains(scope.NetworkIDs, m.Network) {
		add("network %q is not a network of the scope", m.Network)
	}
	if !slices.IsSorted(m.NotKnown) || len(slices.Compact(slices.Clone(m.NotKnown))) != len(m.NotKnown) {
		add("NotKnown %q is not sorted or names a field twice", m.NotKnown)
	}
	for _, f := range m.NotKnown {
		if !slices.Contains(providers.InventoryFields, f) {
			add("NotKnown names %q, not a field of providers.InventoryFields", f)
		}
	}
	// A field holds a value exactly when it is known; a known list or map is
	// never nil, so an empty one says "none", and holds no empty entry.
	scalar := map[string]bool{
		providers.FieldStatus: m.Status != "", providers.FieldFlavor: m.Flavor != "", providers.FieldVCPU: m.VCPU > 0,
		providers.FieldMemoryMiB: m.MemoryMiB > 0, providers.FieldImageID: m.ImageID != "", providers.FieldInstanceUUID: m.InstanceUUID != "",
	}
	for f, has := range scalar {
		if has != m.Known(f) {
			add("field %s holds a value %t, known %t", f, has, m.Known(f))
		}
	}
	if m.VCPU < 0 || m.MemoryMiB < 0 {
		add("vcpu %d, memory %d MiB", m.VCPU, m.MemoryMiB)
	}
	if m.Known(providers.FieldStatus) && !slices.Contains([]string{providers.StatusRunning, providers.StatusStopped, providers.StatusOther}, m.Status) {
		add("status %q is not running, stopped or other", m.Status)
	}
	lists := map[string][]string{providers.FieldPrivateIPs: m.PrivateIPs, providers.FieldPublicIPs: m.PublicIPs, providers.FieldMACs: m.MACs}
	for f, l := range lists {
		if (l != nil) != m.Known(f) || slices.Contains(l, "") {
			add("field %s is %q, known %t", f, l, m.Known(f))
		}
	}
	if (m.Tags != nil) != m.Known(providers.FieldTags) {
		add("tags %v, known %t", m.Tags, m.Known(providers.FieldTags))
	}
	return problems
}

// TestInventoryListers holds every adapter that implements
// providers.InventoryLister to the four rules of providers/inventory.go,
// against the recorded answers of testdata/inventory-conformance.json in the
// adapter root of its pack.yaml. At least one adapter implements it.
func TestInventoryListers(t *testing.T) {
	packs, err := cloudprofile.LoadPacks(providersDir())
	if err != nil {
		t.Fatalf("packs: %v", err)
	}
	names := make([]string, 0, len(packs))
	for name := range packs {
		names = append(names, name)
	}
	sort.Strings(names)
	listers := 0
	for _, name := range names {
		lister, ok, err := providers.As[providers.InventoryLister](name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !ok {
			continue
		}
		listers++
		t.Run(name, func(t *testing.T) {
			fx, err := readInventoryFixture(filepath.Join(repoRoot(), filepath.FromSlash(packs[name].Spec.Adapter), "testdata", "inventory-conformance.json"))
			if err != nil {
				t.Fatal(err)
			}
			report(t, checkInventory(lister, fx))
		})
	}
	if listers == 0 {
		t.Fatal("no adapter implements providers.InventoryLister")
	}
}

// fakeLister lists the machines of the answer to GET /machines. A mutation
// makes it break one rule, to prove that checkInventory finds the breach.
type fakeLister struct{ mutation string }

func (f fakeLister) ListMachines(ctx context.Context, _ providers.ProviderCreds, scope providers.InventoryScope) (providers.InventoryResult, error) {
	if err := scope.Check(); err != nil && f.mutation != "lists an incomplete scope" {
		return providers.InventoryResult{}, err
	}
	tr := providers.InventoryTransport(ctx, http.DefaultTransport)
	if f.mutation == "sends a request outside the transport" {
		tr = roundTripFunc(func(*http.Request) (*http.Response, error) { return recorded(http.StatusOK, fakeMachines), nil })
	}
	client := &http.Client{Transport: tr}
	var all []providers.InventoryMachine
	resp, err := client.Get("http://machines.invalid/machines")
	if err == nil {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode != http.StatusOK:
			err = fmt.Errorf("status %d", resp.StatusCode)
		case json.Unmarshal(body, &all) != nil:
			err = errors.New("the answer cannot be read")
		}
	}
	if err != nil && f.mutation == "answers empty when it cannot read" {
		return providers.InventoryComplete(scope, nil), nil
	}
	if err != nil {
		return providers.InventoryNotKnown(scope, err)
	}
	for method, mutation := range map[string]string{http.MethodDelete: "deletes", http.MethodPost: "tags"} {
		if f.mutation == mutation {
			req, _ := http.NewRequestWithContext(ctx, method, "http://machines.invalid/machines/m1", nil)
			if resp, err := client.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}
	}
	var machines []providers.InventoryMachine
	for _, m := range all {
		owns := scope.Owns(m.Name)
		if f.mutation == "matches past the separator" {
			owns = strings.HasPrefix(m.Name, scope.NamePrefix)
		}
		if owns && (slices.Contains(scope.NetworkIDs, m.Network) || f.mutation == "ignores the networks") {
			m.Region = scope.CloudRegion
			if f.mutation == "writes zero for a field not known" {
				m.NotKnown = slices.DeleteFunc(m.NotKnown, func(s string) bool { return s == providers.FieldVCPU })
			}
			machines = append(machines, m)
		}
	}
	res := providers.InventoryComplete(scope, machines)
	if f.mutation == "gives one scope result for all networks" {
		res.Scopes = res.Scopes[:1]
	}
	return res, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fakeMachines is the answer to GET /machines: two machines of the Sovereign
// in its two networks, one with a name past the separator (prefix "sov1",
// name "sov10-a-cp1") and one in a network outside the scope.
const fakeMachines = `[
 {"id":"m1","name":"sov1-a-cp1","network":"net-a","status":"running","flavor":"f","vcpu":2,"memoryMiB":4096,"imageID":"i","privateIPs":["10.0.0.2"],"publicIPs":[],"macs":["02:00:00:00:00:01"],"instanceUUID":"u1","tags":{}},
 {"id":"m2","name":"sov1-b-cp1","network":"net-b","status":"stopped","flavor":"f","imageID":"i","privateIPs":["10.1.0.2"],"publicIPs":[],"macs":["02:00:00:00:00:02"],"instanceUUID":"u2","tags":{},"notKnown":["memoryMiB","vcpu"]},
 {"id":"m3","name":"sov10-a-cp1","network":"net-a","status":"running","flavor":"f","vcpu":2,"memoryMiB":4096,"imageID":"i","privateIPs":["10.0.0.3"],"publicIPs":[],"macs":["02:00:00:00:00:03"],"instanceUUID":"u3","tags":{}},
 {"id":"m4","name":"sov1-c-cp1","network":"net-c","status":"running","flavor":"f","vcpu":2,"memoryMiB":4096,"imageID":"i","privateIPs":["10.2.0.2"],"publicIPs":[],"macs":["02:00:00:00:00:04"],"instanceUUID":"u4","tags":{}}
]`

// TestInventoryCheckFindsEachBreach proves that checkInventory can fail:
// the fake lister passes it, and each mutation of the fake is found.
func TestInventoryCheckFindsEachBreach(t *testing.T) {
	var all []providers.InventoryMachine
	if err := json.Unmarshal([]byte(fakeMachines), &all); err != nil {
		t.Fatal(err)
	}
	fx := inventoryFixture{
		Scope:   providers.InventoryScope{CloudRegion: "region-a", NamePrefix: "sov1", NetworkIDs: []string{"net-a", "net-b"}},
		Answers: []recordedAnswer{{Request: "GET /machines", Status: http.StatusOK, Body: json.RawMessage(fakeMachines)}},
	}
	for _, m := range all[:2] {
		m.Region = fx.Scope.CloudRegion
		fx.Want = append(fx.Want, m)
	}
	if p := checkInventory(fakeLister{}, fx); len(p) != 0 {
		t.Fatalf("the fake lister breaks a rule:\n%s", strings.Join(p, "\n"))
	}
	for _, mutation := range []string{
		"deletes", "tags", "sends a request outside the transport", "answers empty when it cannot read",
		"matches past the separator", "ignores the networks", "lists an incomplete scope",
		"gives one scope result for all networks", "writes zero for a field not known",
	} {
		if p := checkInventory(fakeLister{mutation: mutation}, fx); len(p) == 0 {
			t.Errorf("a lister that %s passes the check", mutation)
		}
	}
}

// TestInventoryScopeCheck runs every combination of a cloud region, a name
// prefix and the networks of a scope: only a region, a prefix without blanks
// or a trailing separator and one network or more, none empty or named twice,
// make a scope.
func TestInventoryScopeCheck(t *testing.T) {
	regions := map[string]bool{"": false, " ": false, "region-a": true}
	prefixes := map[string]bool{"": false, " ": false, "sov1-": false, " sov1": false, "sov1 ": false, "sov1": true, "catalyst-t01-omani-works-0a1b2c3d": true}
	networks := []struct {
		ids []string
		ok  bool
	}{{nil, false}, {[]string{}, false}, {[]string{""}, false}, {[]string{" "}, false}, {[]string{"net-a", "net-a"}, false},
		{[]string{"net-a", ""}, false}, {[]string{"net-a"}, true}, {[]string{"net-a", "net-b"}, true}}
	for region, regionOK := range regions {
		for prefix, prefixOK := range prefixes {
			for _, n := range networks {
				s := providers.InventoryScope{CloudRegion: region, NamePrefix: prefix, NetworkIDs: n.ids}
				err := s.Check()
				if want := regionOK && prefixOK && n.ok; (err == nil) != want || (err != nil && !errors.Is(err, providers.ErrScopeRequired)) {
					t.Errorf("scope %+v: error %v, want a scope %t", s, err, want)
				}
			}
		}
	}
}

// TestInventoryScopeOwns: the match ends at the separator.
func TestInventoryScopeOwns(t *testing.T) {
	for _, tc := range []struct {
		prefix, name string
		owns         bool
	}{
		{"sov1", "sov1", true}, {"sov1", "sov1-cp1", true}, {"sov1", "sov1-", true}, {"sov1", "sov1-a-b", true},
		{"sov1", "sov10", false}, {"sov1", "sov10-cp1", false}, {"sov1", "sov1cp1", false}, {"sov1", "sov1_cp1", false},
		{"sov1", "xsov1-cp1", false}, {"sov1", "sov", false}, {"sov1", "", false}, {"sov1", "SOV1-cp1", false},
		{"", "", false}, {"", "sov1-cp1", false}, {"", "-cp1", false},
	} {
		if got := (providers.InventoryScope{NamePrefix: tc.prefix}).Owns(tc.name); got != tc.owns {
			t.Errorf("prefix %q owns %q: %t, want %t", tc.prefix, tc.name, got, tc.owns)
		}
	}
}

// TestInventoryResults: a complete listing counts the machines of each
// network; a listing that is not known lists none and wraps the reason.
func TestInventoryResults(t *testing.T) {
	scope := providers.InventoryScope{CloudRegion: "region-a", NamePrefix: "sov1", NetworkIDs: []string{"net-b", "net-a", "net-c"}}
	res := providers.InventoryComplete(scope, []providers.InventoryMachine{
		{ID: "2", Name: "sov1-cp1", Network: "net-a"}, {ID: "1", Name: "sov1-cp1", Network: "net-b"}, {ID: "3", Name: "sov1", Network: "net-a"},
	})
	var got []string
	for _, m := range res.Machines {
		got = append(got, m.Name+"/"+m.ID)
	}
	if want := []string{"sov1/3", "sov1-cp1/1", "sov1-cp1/2"}; !slices.Equal(got, want) {
		t.Errorf("machines %q, want %q", got, want)
	}
	if want := []providers.InventoryScopeResult{{Name: "net-b", Readable: true, Count: 1}, {Name: "net-a", Readable: true, Count: 2},
		{Name: "net-c", Readable: true, Count: 0}}; !reflect.DeepEqual(res.Scopes, want) {
		t.Errorf("scopes %+v, want %+v", res.Scopes, want)
	}
	reason := errors.New("status 503: busy")
	res, err := providers.InventoryNotKnown(scope, reason)
	if !errors.Is(err, providers.ErrInventoryNotKnown) || !errors.Is(err, reason) || res.Machines != nil || len(res.Scopes) != 3 {
		t.Fatalf("result %+v, error %v", res, err)
	}
	for _, s := range res.Scopes {
		if s.Readable || s.Error != reason.Error() || s.Count != 0 {
			t.Errorf("scope %+v, want not readable with the reason", s)
		}
	}
	base := http.DefaultTransport
	if providers.InventoryTransport(context.Background(), base) != base {
		t.Error("a context without a wrap changes the transport")
	}
}

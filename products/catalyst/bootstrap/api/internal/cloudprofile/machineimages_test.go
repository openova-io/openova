package cloudprofile

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/ext/typeexpr"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"github.com/zclconf/go-cty/cty"
)

// machineImagesSchemaFile is the schema of the image catalogue, the document
// of key machine-images.auto.tfvars.json of ConfigMap machine-images that
// every VirtualMachine Workspace reads as a variable file (INF-230).
const machineImagesSchemaFile = "machine-images.schema.json"

// virtualMachineContract is the unit contract of a pack's profile.yaml
// spec.day2.contracts whose module is day2/virtualmachine.
const virtualMachineContract = "virtualmachine"

// machineImage is one entry of the catalogue in the shape the two packs'
// tests use: every field set.
const machineImage = `{"refs": {"native": "img-0001", "kubevirt": "registry.example.test/ubuntu:24.04-a"}, "os_family": "ubuntu", "os_version": "24.04", "arch": "x86_64", "default_user": "ubuntu"}`

// catalogue is a catalogue of one image named name whose entry is entry.
func catalogue(name, entry string) string {
	return `{"machine_images": {"` + name + `": ` + entry + `}}`
}

// withField is machineImage with field set to the JSON value raw, or removed
// when raw is "".
func withField(t *testing.T, field, raw string) string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(machineImage), &m); err != nil {
		t.Fatal(err)
	}
	if raw == "" {
		delete(m, field)
	} else {
		m[field] = json.RawMessage(raw)
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// schemaLeaves validates the document and returns each failing leaf as
// "<keyword in the schema> at <place in the document>", sorted.
func schemaLeaves(t *testing.T, schema *jsonschema.Schema, doc string) []string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(doc), &v); err != nil {
		t.Fatalf("%s: %v", doc, err)
	}
	err := schema.Validate(v)
	if err == nil {
		return nil
	}
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("%s: %v", doc, err)
	}
	var leaves []string
	var walk func(*jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) == 0 {
			keyword := e.AbsoluteKeywordLocation[strings.Index(e.AbsoluteKeywordLocation, "#")+1:]
			leaves = append(leaves, keyword+" at "+e.InstanceLocation)
			return
		}
		for _, c := range e.Causes {
			walk(c)
		}
	}
	walk(ve)
	sort.Strings(leaves)
	return leaves
}

// TestMachineImagesSchema holds the schema of the image catalogue to the
// variable machine_images of every pack's module day2/virtualmachine: a
// catalogue the schema accepts is one the module's type accepts, and each
// row below breaks exactly one rule and is refused by that rule alone.
func TestMachineImagesSchema(t *testing.T) {
	schema, err := compileSchema(filepath.Join(providersDir(), ContractDir, machineImagesSchemaFile))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	long := strings.Repeat("a", 64)
	cases := []struct {
		name string
		doc  string
		want []string // nil: accepted
	}{
		{"an empty catalogue", `{"machine_images": {}}`, nil},
		{"one image, two implementations", catalogue("ubuntu-24.04-20261101", machineImage), nil},
		{"two images, a name of 63 characters", `{"machine_images": {"ubuntu-24.04": ` + machineImage + `, "` + strings.Repeat("a", 63) + `": ` + machineImage + `}}`, nil},
		{"one implementation", catalogue("u", withField(t, "refs", `{"native": "img-1"}`)), nil},
		{"no machine_images", `{}`, []string{"/required at "}},
		{"a field beside machine_images", `{"machine_images": {}, "images": {}}`, []string{"/additionalProperties at "}},
		{"machine_images a list", `{"machine_images": []}`, []string{"/properties/machine_images/type at /machine_images"}},
		{"an image name with an upper-case letter", catalogue("Ubuntu", machineImage), []string{"/properties/machine_images/propertyNames/pattern at /machine_images/Ubuntu"}},
		{"an image name ending in a dot", catalogue("ubuntu.", machineImage), []string{"/properties/machine_images/propertyNames/pattern at /machine_images/ubuntu."}},
		{"an image name of 64 characters", catalogue(long, machineImage), []string{"/properties/machine_images/propertyNames/maxLength at /machine_images/" + long}},
		{"an entry that is a string", catalogue("u", `"img-0001"`), []string{"/$defs/image/type at /machine_images/u"}},
		{"an entry with a field more", catalogue("u", withField(t, "min_disk_gib", `40`)), []string{"/$defs/image/additionalProperties at /machine_images/u"}},
		{"an entry without refs", catalogue("u", withField(t, "refs", "")), []string{"/$defs/image/required at /machine_images/u"}},
		{"an entry without os_family", catalogue("u", withField(t, "os_family", "")), []string{"/$defs/image/required at /machine_images/u"}},
		{"an entry without os_version", catalogue("u", withField(t, "os_version", "")), []string{"/$defs/image/required at /machine_images/u"}},
		{"an entry without arch", catalogue("u", withField(t, "arch", "")), []string{"/$defs/image/required at /machine_images/u"}},
		{"an entry without default_user", catalogue("u", withField(t, "default_user", "")), []string{"/$defs/image/required at /machine_images/u"}},
		{"no implementation", catalogue("u", withField(t, "refs", `{}`)), []string{"/$defs/image/properties/refs/minProperties at /machine_images/u/refs"}},
		{"refs a list", catalogue("u", withField(t, "refs", `["img-1"]`)), []string{"/$defs/image/properties/refs/type at /machine_images/u/refs"}},
		{"an implementation with an upper-case letter", catalogue("u", withField(t, "refs", `{"Native": "img-1"}`)), []string{"/$defs/image/properties/refs/propertyNames/pattern at /machine_images/u/refs/Native"}},
		{"an implementation starting with a digit", catalogue("u", withField(t, "refs", `{"1native": "img-1"}`)), []string{"/$defs/image/properties/refs/propertyNames/pattern at /machine_images/u/refs/1native"}},
		{"an implementation of 64 characters", catalogue("u", withField(t, "refs", `{"`+long+`": "img-1"}`)), []string{"/$defs/image/properties/refs/propertyNames/maxLength at /machine_images/u/refs/" + long}},
		{"a reference that is a number", catalogue("u", withField(t, "refs", `{"native": 1}`)), []string{"/$defs/image/properties/refs/additionalProperties/type at /machine_images/u/refs/native"}},
		{"an empty reference", catalogue("u", withField(t, "refs", `{"native": ""}`)), []string{"/$defs/image/properties/refs/additionalProperties/minLength at /machine_images/u/refs/native"}},
		{"an empty os_family", catalogue("u", withField(t, "os_family", `""`)), []string{"/$defs/image/properties/os_family/minLength at /machine_images/u/os_family"}},
		{"os_version a number", catalogue("u", withField(t, "os_version", `24.04`)), []string{"/$defs/image/properties/os_version/type at /machine_images/u/os_version"}},
		{"an empty arch", catalogue("u", withField(t, "arch", `""`)), []string{"/$defs/image/properties/arch/minLength at /machine_images/u/arch"}},
		{"an empty default_user", catalogue("u", withField(t, "default_user", `""`)), []string{"/$defs/image/properties/default_user/minLength at /machine_images/u/default_user"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := schemaLeaves(t, schema, c.doc); !slices.Equal(got, c.want) {
				t.Errorf("%s\n got %q\nwant %q", c.doc, got, c.want)
			}
		})
	}
}

// catalogueEntry is the part of the schema that describes one entry.
type catalogueEntry struct {
	Defs struct {
		Image struct {
			Required   []string `json:"required"`
			Properties map[string]struct {
				Type                 string `json:"type"`
				AdditionalProperties *struct {
					Type string `json:"type"`
				} `json:"additionalProperties"`
			} `json:"properties"`
		} `json:"image"`
	} `json:"$defs"`
}

// entryType is the HCL type an entry of the schema stands for: an object
// field whose values are strings is map(string), a string field is string.
func entryType(t *testing.T, file string) cty.Type {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatal(err)
	}
	var s catalogueEntry
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	img := s.Defs.Image
	names := make([]string, 0, len(img.Properties))
	for n := range img.Properties {
		names = append(names, n)
	}
	sort.Strings(names)
	required := slices.Clone(img.Required)
	sort.Strings(required)
	if !slices.Equal(names, required) {
		t.Fatalf("%s: an entry has the fields %q and requires %q; the module's object has no optional attribute, so every field is required", file, names, required)
	}
	attrs := map[string]cty.Type{}
	for _, n := range names {
		p := img.Properties[n]
		switch {
		case p.Type == "string":
			attrs[n] = cty.String
		case p.Type == "object" && p.AdditionalProperties != nil && p.AdditionalProperties.Type == "string":
			attrs[n] = cty.Map(cty.String)
		default:
			t.Fatalf("%s: the field %q of an entry has no HCL type of the module", file, n)
		}
	}
	return cty.Map(cty.Object(attrs))
}

// variableType returns the type of the variable name declared in a *.tf
// file of dir.
func moduleVariableType(t *testing.T, dir, name string) cty.Type {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.tf"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no *.tf file in %s (%v)", dir, err)
	}
	sort.Strings(files)
	parser := hclparse.NewParser()
	var found []cty.Type
	for _, file := range files {
		f, diags := parser.ParseHCLFile(file)
		if diags.HasErrors() {
			t.Fatalf("%s: %s", file, diags.Error())
		}
		body, ok := f.Body.(*hclsyntax.Body)
		if !ok {
			t.Fatalf("%s: not native HCL syntax", file)
		}
		for _, b := range body.Blocks {
			if b.Type != "variable" || len(b.Labels) != 1 || b.Labels[0] != name {
				continue
			}
			attr, has := b.Body.Attributes["type"]
			if !has {
				t.Fatalf("%s: variable %q has no type", file, name)
			}
			ty, diags := typeexpr.TypeConstraint(attr.Expr)
			if diags.HasErrors() {
				t.Fatalf("%s: variable %q: %s", file, name, diags.Error())
			}
			found = append(found, ty)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s declares the variable %q %d times, want once", dir, name, len(found))
	}
	return found[0]
}

// TestMachineImagesModules is the reader of spec.day2.contracts for the
// contract virtualmachine: a pack that lists it has the module
// day2/virtualmachine, whose variable machine_images has exactly the type the
// schema of the catalogue describes, with no optional attribute; a pack that
// does not list it has no such module.
func TestMachineImagesModules(t *testing.T) {
	dir := providersDir()
	want := entryType(t, filepath.Join(dir, ContractDir, machineImagesSchemaFile))
	profiles, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	names := make([]string, 0, len(profiles))
	for n := range profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	implementing := 0
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			module := filepath.Join(dir, name, "day2", virtualMachineContract)
			_, statErr := os.Stat(module)
			hasModule := statErr == nil
			if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
				t.Fatal(statErr)
			}
			listed := slices.Contains(profiles[name].Spec.Day2.Contracts, virtualMachineContract)
			switch {
			case listed && !hasModule:
				t.Fatalf("profile.yaml lists the contract %s and day2/%s does not exist", virtualMachineContract, virtualMachineContract)
			case !listed && hasModule:
				t.Fatalf("day2/%s exists and profile.yaml does not list the contract %s in spec.day2.contracts", virtualMachineContract, virtualMachineContract)
			case !listed:
				return
			}
			implementing++
			got := moduleVariableType(t, module, "machine_images")
			if !got.Equals(want) {
				t.Errorf("variable machine_images has the type %s; the schema %s describes %s", got.GoString(), machineImagesSchemaFile, want.GoString())
			}
		})
	}
	if implementing == 0 {
		t.Errorf("no pack below %s lists the contract %s: the test checked nothing", dir, virtualMachineContract)
	}
}

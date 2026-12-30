package v1alpha1

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
	apiext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/controller-tools/pkg/crd"
	crdmarkers "sigs.k8s.io/controller-tools/pkg/crd/markers"
	"sigs.k8s.io/controller-tools/pkg/loader"
	"sigs.k8s.io/controller-tools/pkg/markers"
)

// rootKinds are the six kinds of the API, the roots of the walk.
var rootKinds = []string{"SourceProvider", "NetworkMap", "StorageMap", "MigrationPlan", "Migration", "MigrationWave"}

const enumMarker = "+kubebuilder:validation:Enum="

// apiSource is what the test reads from the Go files of this package.
type apiSource struct {
	structs    map[string]*ast.StructType
	enums      map[string][]string        // enum type name -> values of its marker
	constants  map[string]map[string]bool // type name -> values of its constants
	fieldEnums []string                   // Struct.Field of each Enum marker on a field
}

// loadAPISource parses the non-test Go files of the package directory.
func loadAPISource(t *testing.T) apiSource {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	src := apiSource{
		structs:   map[string]*ast.StructType{},
		enums:     map[string][]string{},
		constants: map[string]map[string]bool{},
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			switch gen.Tok {
			case token.TYPE:
				for _, spec := range gen.Specs {
					ts := spec.(*ast.TypeSpec)
					doc := ts.Doc
					if doc == nil && len(gen.Specs) == 1 {
						doc = gen.Doc
					}
					if values := enumValues(doc); values != nil {
						src.enums[ts.Name.Name] = values
					}
					if st, ok := ts.Type.(*ast.StructType); ok {
						src.structs[ts.Name.Name] = st
						for _, field := range st.Fields.List {
							if enumValues(field.Doc) == nil {
								continue
							}
							for _, fieldName := range field.Names {
								src.fieldEnums = append(src.fieldEnums, ts.Name.Name+"."+fieldName.Name)
							}
						}
					}
				}
			case token.CONST:
				for _, spec := range gen.Specs {
					vs := spec.(*ast.ValueSpec)
					typ, ok := vs.Type.(*ast.Ident)
					if !ok {
						continue
					}
					for _, value := range vs.Values {
						lit, ok := value.(*ast.BasicLit)
						if !ok || lit.Kind != token.STRING {
							continue
						}
						text, err := strconv.Unquote(lit.Value)
						if err != nil {
							t.Fatal(err)
						}
						if src.constants[typ.Name] == nil {
							src.constants[typ.Name] = map[string]bool{}
						}
						src.constants[typ.Name][text] = true
					}
				}
			}
		}
	}
	return src
}

// enumValues returns the values of an Enum marker in a comment group, or nil.
func enumValues(doc *ast.CommentGroup) []string {
	if doc == nil {
		return nil
	}
	for _, c := range doc.List {
		text := strings.TrimSpace(strings.TrimPrefix(c.Text, "//"))
		if rest, ok := strings.CutPrefix(text, enumMarker); ok {
			return strings.Split(rest, ";")
		}
	}
	return nil
}

// typeName strips pointers and slices from a field type and returns the name
// of a type of this package, or "" for a type of another package.
func typeName(expr ast.Expr) string {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.ArrayType:
			expr = e.Elt
		case *ast.Ident:
			return e.Name
		default:
			return ""
		}
	}
}

// jsonName returns the JSON name of a struct field, or "" when the field has
// no name of its own (embedded, inline or skipped).
func jsonName(field *ast.Field) string {
	if field.Tag == nil || len(field.Names) == 0 {
		return ""
	}
	tag, err := strconv.Unquote(field.Tag.Value)
	if err != nil {
		return ""
	}
	name, _, _ := strings.Cut(reflect.StructTag(tag).Get("json"), ",")
	if name == "-" {
		return ""
	}
	return name
}

// walk collects one key per enum value reachable from a struct, and the enum
// types it reached. Values come from the Enum marker of the field's type only:
// an Enum marker on a field is refused by
// TestEveryEnumTypeIsReachedAndHasConstants. keys may be nil.
func (src apiSource) walk(kind, path, structName string, seen map[string]bool, keys, reached map[string]bool) {
	if seen[structName] {
		return
	}
	seen[structName] = true
	defer delete(seen, structName)
	for _, field := range src.structs[structName].Fields.List {
		name := jsonName(field)
		if name == "" {
			continue
		}
		fieldPath := name
		if path != "" {
			fieldPath = path + "." + name
		}
		typ := typeName(field.Type)
		if values, ok := src.enums[typ]; ok {
			reached[typ] = true
			for _, value := range values {
				if keys != nil {
					keys[kind+"."+fieldPath+"="+value] = true
				}
			}
		}
		if _, ok := src.structs[typ]; ok {
			src.walk(kind, fieldPath, typ, seen, keys, reached)
		}
	}
}

// TestEveryEnumValueHasAReader holds the rule that the API accepts no value
// without a package that handles it: every value of every Enum marker reached
// from the five kinds is a key of Readers, Readers has no other key, and each
// entry names one of the eight reader packages of readers.go.
func TestEveryEnumValueHasAReader(t *testing.T) {
	readerPackages := map[string]bool{
		readerProviderController:  true,
		readerMapsController:      true,
		readerMigrationController: true,
		readerVDDK:                true,
		readerLanding:             true,
		readerHooks:               true,
		readerValidate:            true,
		readerConvert:             true,
	}
	src := loadAPISource(t)
	keys := map[string]bool{}
	reached := map[string]bool{}
	for _, kind := range rootKinds {
		if _, ok := src.structs[kind]; !ok {
			t.Fatalf("kind %s has no struct in the package", kind)
		}
		src.walk(kind, "", kind, map[string]bool{}, keys, reached)
	}
	if len(keys) == 0 {
		t.Fatal("the walk found no enum value; the markers were not read")
	}

	var missing, extra, outside []string
	for key := range keys {
		if _, ok := Readers[key]; !ok {
			missing = append(missing, key)
		}
	}
	for key, pkg := range Readers {
		if !keys[key] {
			extra = append(extra, key)
		}
		if !readerPackages[pkg] {
			outside = append(outside, key+" -> "+pkg)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	sort.Strings(outside)
	for _, key := range missing {
		t.Errorf("enum value without a reader: add %q to Readers", key)
	}
	for _, key := range extra {
		t.Errorf("Readers entry %q matches no enum value of the API", key)
	}
	for _, entry := range outside {
		t.Errorf("Readers entry %s names a package that is not one of the reader constants of readers.go", entry)
	}
}

// TestEveryEnumTypeIsReachedAndHasConstants holds that every Enum marker sits
// on a named string type, never on a field; that no such type is out of the
// walk's sight; that every value has a Go constant of its type, the name a
// reader will use for it; and that every constant of the type is a value of
// its marker.
func TestEveryEnumTypeIsReachedAndHasConstants(t *testing.T) {
	src := loadAPISource(t)
	reached := map[string]bool{}
	for _, kind := range rootKinds {
		src.walk(kind, "", kind, map[string]bool{}, nil, reached)
	}
	if len(src.enums) == 0 {
		t.Fatal("no Enum marker found in the package")
	}
	sort.Strings(src.fieldEnums)
	for _, field := range src.fieldEnums {
		t.Errorf("field %s carries an Enum marker; give it a named string type with the marker and one constant per value", field)
	}
	names := make([]string, 0, len(src.enums))
	for name := range src.enums {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !reached[name] {
			t.Errorf("enum type %s is not reached from any of the five kinds", name)
		}
		marked := map[string]bool{}
		for _, value := range src.enums[name] {
			marked[value] = true
			if !src.constants[name][value] {
				t.Errorf("enum type %s value %q has no Go constant of type %s", name, value, name)
			}
		}
		constants := make([]string, 0, len(src.constants[name]))
		for value := range src.constants[name] {
			constants = append(constants, value)
		}
		sort.Strings(constants)
		for _, value := range constants {
			if !marked[value] {
				t.Errorf("constant %q of enum type %s is not a value of its Enum marker", value, name)
			}
		}
	}
}

// generatedSchemas builds the schema of every kind of this package with the
// generator of controller-gen, the way `controller-gen crd` does, and returns
// the openAPIV3Schema of each kind by kind name.
func generatedSchemas(t *testing.T) map[string]*apiext.JSONSchemaProps {
	t.Helper()
	roots, err := loader.LoadRoots(".")
	if err != nil {
		t.Fatal(err)
	}
	registry := &markers.Registry{}
	if err := crdmarkers.Register(registry); err != nil {
		t.Fatal(err)
	}
	parser := &crd.Parser{
		Collector: &markers.Collector{Registry: registry},
		Checker:   &loader.TypeChecker{},
	}
	crd.AddKnownTypes(parser)
	for _, root := range roots {
		parser.NeedPackage(root)
	}
	schemas := map[string]*apiext.JSONSchemaProps{}
	for _, kind := range crd.FindKubeKinds(parser, crd.FindMetav1(roots)) {
		parser.NeedCRDFor(kind, nil)
		def := parser.CustomResourceDefinitions[kind]
		if len(def.Spec.Versions) != 1 || def.Spec.Versions[0].Schema == nil {
			t.Fatalf("kind %s: the generator built %d versions", kind.Kind, len(def.Spec.Versions))
		}
		schemas[kind.Kind] = def.Spec.Versions[0].Schema.OpenAPIV3Schema
	}
	// controller-gen type-checks only what it needs and ignores type errors
	// the same way; a marker it cannot parse is reported here.
	for _, root := range roots {
		for _, perr := range root.Errors {
			if perr.Kind != packages.TypeError {
				t.Errorf("the generator refused a marker or a type: %v", perr)
			}
		}
	}
	if len(schemas) != len(rootKinds) {
		t.Fatalf("the generator built %d kinds, want the %d of rootKinds", len(schemas), len(rootKinds))
	}
	return schemas
}

// schemaAt walks a dotted path of property names; "[]" steps into the items of a list.
func schemaAt(root *apiext.JSONSchemaProps, path string) *apiext.JSONSchemaProps {
	node := root
	for _, step := range strings.Split(path, ".") {
		name, list := strings.CutSuffix(step, "[]")
		prop, ok := node.Properties[name]
		if !ok {
			return nil
		}
		node = &prop
		if list {
			if node.Items == nil || node.Items.Schema == nil {
				return nil
			}
			node = node.Items.Schema
		}
	}
	return node
}

// refusesEmpty tells whether a string schema refuses "": by a minimum length, by
// an enum without "", by a pattern "" does not match, or by the format
// date-time, which the server refuses "" for (the cases "notBefore empty" and
// "notAfter empty" of examples_test.go show it).
func refusesEmpty(s *apiext.JSONSchemaProps) bool {
	if s.MinLength != nil && *s.MinLength >= 1 {
		return true
	}
	if s.Format == "date-time" {
		return true
	}
	if len(s.Enum) > 0 {
		for _, value := range s.Enum {
			if string(value.Raw) == `""` {
				return false
			}
		}
		return true
	}
	if s.Pattern != "" {
		re, err := regexp.Compile(s.Pattern)
		return err == nil && !re.MatchString("")
	}
	return false
}

// emptyStringsAccepted lists every required string property under node that
// accepts "", by path. status.conditions is the schema of metav1.Condition,
// which this package does not write, and is not walked.
func emptyStringsAccepted(node *apiext.JSONSchemaProps, path string) []string {
	var found []string
	for _, name := range node.Required {
		prop := node.Properties[name]
		if prop.Type == "string" && !refusesEmpty(&prop) {
			found = append(found, path+"."+name)
		}
	}
	for name, prop := range node.Properties {
		if strings.HasSuffix(path, ".status") && name == "conditions" {
			continue
		}
		found = append(found, emptyStringsAccepted(&prop, path+"."+name)...)
	}
	if node.Items != nil && node.Items.Schema != nil {
		found = append(found, emptyStringsAccepted(node.Items.Schema, path+"[]")...)
	}
	return found
}

// TestEmptyValuesAreRefusedByTheSchema proves on the schema the generator builds
// that a required value cannot be "" and that a list whose absence has a meaning
// cannot be []: the named fields hold their minimum, and every required string
// of the five kinds refuses "".
func TestEmptyValuesAreRefusedByTheSchema(t *testing.T) {
	schemas := generatedSchemas(t)
	minimums := []struct {
		kind, path string
		minLength  int64 // 0: the field is a list and minItems is checked
		minItems   int64
	}{
		{kind: "NetworkMap", path: "spec.map[].destination.subnetId", minLength: 1},
		{kind: "StorageMap", path: "spec.map[].destination.storageClass", minLength: 1},
		{kind: "MigrationPlan", path: "spec.target.region", minLength: 1},
		{kind: "MigrationPlan", path: "spec.vms[].id", minLength: 1},
		{kind: "MigrationPlan", path: "spec.vms[].flavor", minLength: 1},
		{kind: "MigrationPlan", path: "spec.vms[].probes", minItems: 1},
		{kind: "MigrationPlan", path: "spec.vms[].disks", minItems: 1},
		{kind: "Migration", path: "spec.vms", minItems: 1},
		{kind: "NetworkMap", path: "status.resolved[].sourceId", minLength: 1},
		{kind: "MigrationPlan", path: "status.vms[].id", minLength: 1},
		{kind: "Migration", path: "status.vms[].id", minLength: 1},
		{kind: "Migration", path: "status.vms[].hooks[].name", minLength: 1},
	}
	for _, m := range minimums {
		field := schemaAt(schemas[m.kind], m.path)
		switch {
		case field == nil:
			t.Errorf("%s %s: no such field in the generated schema", m.kind, m.path)
		case m.minLength > 0 && (field.MinLength == nil || *field.MinLength != m.minLength):
			t.Errorf("%s %s: minLength %v, want %d", m.kind, m.path, field.MinLength, m.minLength)
		case m.minItems > 0 && (field.MinItems == nil || *field.MinItems != m.minItems):
			t.Errorf("%s %s: minItems %v, want %d", m.kind, m.path, field.MinItems, m.minItems)
		}
	}
	for _, kind := range rootKinds {
		accepted := emptyStringsAccepted(schemas[kind], kind)
		sort.Strings(accepted)
		for _, path := range accepted {
			t.Errorf("%s: a required string accepts \"\"", path)
		}
	}
}

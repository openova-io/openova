// Command crd-schema-fields holds every CustomResourceDefinition file of the tree to the fields
// that the type CustomResourceDefinition (apiextensions.k8s.io/v1) declares.
//
// Why: a server-side apply refuses a definition that carries an undeclared field ("field not
// declared in schema"), and the whole chart release then ends InstallFailed. A plain create
// drops such a field without a word, and so does a reader that is not strict, so nothing else
// shows the fault before a fresh install does. The usual way in is one comma: in a flow mapping,
//
//	email: {type: string, description: The identity the gate presents, in lower case.}
//
// the unquoted text ends at the comma, and "in lower case." becomes a key of the schema.
//
// The rules, for every tracked *.yaml and *.yml file with a CustomResourceDefinition at the top
// level of a document:
//
//   - each key of the definition, its spec, names, versions, printer columns, selectable fields,
//     subresources and conversion is a declared field;
//   - each key of a schema node, at any depth, is a field of JSONSchemaProps, and each key of an
//     x-kubernetes-validations rule is a field of ValidationRule; the names under properties,
//     patternProperties, definitions and dependencies are free, and the values of default, enum
//     and example are data and are not read;
//   - where a mapping or a list is declared, one stands there.
//
// In a chart template (a path with /templates/) the template comments and the lines that hold
// only an action are blanked first and an action inside a line is replaced by a word; both arms
// of a condition are therefore judged. A definition built by the actions themselves is not seen.
//
// Usage: go run ./cmd/crd-schema-fields [-root <repository root>]
//
// Exit: 0 clean, 1 a finding, 2 nothing was judged or a file cannot be read.
//
// It needs git and yq (mikefarah v4) on the PATH.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const name = "crd-schema-fields"

var (
	definitionLine = regexp.MustCompile(`(?m)^kind:[ \t]*["']?CustomResourceDefinition["']?[ \t]*(#.*)?\r?$`)
	templateNote   = regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`)
	actionLine     = regexp.MustCompile(`(?m)^[ \t]*(\{\{[^\n]*?\}\}[ \t]*)+$`)
	action         = regexp.MustCompile(`\{\{[^\n]*?\}\}`)
)

func set(words string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(words) {
		out[w] = true
	}
	return out
}

// The declared fields, as k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1 names them.
var (
	definitionFields = set("apiVersion kind metadata spec status")
	specFields       = set("group names scope versions conversion preserveUnknownFields")
	namesFields      = set("plural singular shortNames kind listKind categories")
	versionFields    = set("name served storage deprecated deprecationWarning schema subresources additionalPrinterColumns selectableFields")
	validationFields = set("openAPIV3Schema")
	columnFields     = set("name type format description priority jsonPath")
	selectableFields = set("jsonPath")
	subresources     = set("status scale")
	scaleFields      = set("specReplicasPath statusReplicasPath labelSelectorPath")
	conversionFields = set("strategy webhook")
	webhookFields    = set("clientConfig conversionReviewVersions")
	clientFields     = set("url service caBundle")
	serviceFields    = set("namespace name path port")
	ruleFields       = set("rule message messageExpression reason fieldPath optionalOldSelf")
	schemaFields     = set(`id $schema $ref description type format title default
		maximum exclusiveMaximum minimum exclusiveMinimum maxLength minLength pattern
		maxItems minItems uniqueItems multipleOf enum maxProperties minProperties required
		items allOf oneOf anyOf not properties additionalProperties patternProperties
		dependencies additionalItems definitions externalDocs example nullable
		x-kubernetes-preserve-unknown-fields x-kubernetes-embedded-resource
		x-kubernetes-int-or-string x-kubernetes-list-map-keys x-kubernetes-list-type
		x-kubernetes-map-type x-kubernetes-validations`)
	docsFields = set("description url")
)

// file collects the findings of one file.
type file struct {
	path     string
	findings []string
}

func (f *file) find(at, format string, args ...any) {
	f.findings = append(f.findings, f.path+": "+at+": "+fmt.Sprintf(format, args...))
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// mapping returns v as a mapping whose keys are all declared; another shape is a finding.
func (f *file) mapping(at string, v any, declared map[string]bool) map[string]any {
	m, ok := v.(map[string]any)
	if !ok {
		f.find(at, "a mapping belongs here")
		return nil
	}
	for _, k := range sortedKeys(m) {
		if declared != nil && !declared[k] {
			f.find(at, "the key %q is not a declared field (a text with a comma or a colon in a flow mapping needs quotes)", k)
		}
	}
	return m
}

// each calls fn on every element of the list m[key]; an absent key is no list.
func (f *file) each(at string, m map[string]any, key string, fn func(at string, v any)) {
	v, there := m[key]
	if !there {
		return
	}
	list, ok := v.([]any)
	if !ok {
		f.find(at+"."+key, "a list belongs here")
		return
	}
	for i, e := range list {
		fn(fmt.Sprintf("%s.%s[%d]", at, key, i), e)
	}
}

// child calls fn on m[key] when the key is there.
func child(at string, m map[string]any, key string, fn func(at string, v any)) {
	if v, there := m[key]; there {
		fn(at+"."+key, v)
	}
}

func (f *file) schema(at string, v any) {
	m := f.mapping(at, v, schemaFields)
	for _, key := range []string{"properties", "patternProperties", "definitions", "dependencies"} {
		child(at, m, key, func(at string, v any) {
			members := f.mapping(at, v, nil)
			for _, k := range sortedKeys(members) {
				if _, list := members[k].([]any); list && key == "dependencies" {
					continue
				}
				f.schema(at+"."+k, members[k])
			}
		})
	}
	for _, key := range []string{"allOf", "oneOf", "anyOf"} {
		f.each(at, m, key, f.schema)
	}
	child(at, m, "not", f.schema)
	if _, list := m["items"].([]any); list {
		f.each(at, m, "items", f.schema)
	} else {
		child(at, m, "items", f.schema)
	}
	for _, key := range []string{"additionalProperties", "additionalItems"} {
		child(at, m, key, func(at string, v any) {
			if _, boolean := v.(bool); !boolean {
				f.schema(at, v)
			}
		})
	}
	child(at, m, "externalDocs", func(at string, v any) { f.mapping(at, v, docsFields) })
	f.each(at, m, "x-kubernetes-validations", func(at string, v any) { f.mapping(at, v, ruleFields) })
}

func (f *file) version(at string, v any) {
	m := f.mapping(at, v, versionFields)
	child(at, m, "schema", func(at string, v any) {
		child(at, f.mapping(at, v, validationFields), "openAPIV3Schema", f.schema)
	})
	f.each(at, m, "additionalPrinterColumns", func(at string, v any) { f.mapping(at, v, columnFields) })
	f.each(at, m, "selectableFields", func(at string, v any) { f.mapping(at, v, selectableFields) })
	child(at, m, "subresources", func(at string, v any) {
		child(at, f.mapping(at, v, subresources), "scale", func(at string, v any) { f.mapping(at, v, scaleFields) })
	})
}

func (f *file) definition(d map[string]any) {
	f.mapping("definition", d, definitionFields)
	if d["apiVersion"] != "apiextensions.k8s.io/v1" {
		f.find("apiVersion", "%v is not apiextensions.k8s.io/v1", d["apiVersion"])
	}
	spec := f.mapping("spec", d["spec"], specFields)
	child("spec", spec, "names", func(at string, v any) { f.mapping(at, v, namesFields) })
	if _, there := spec["versions"]; !there {
		f.find("spec.versions", "a definition states its versions")
	}
	f.each("spec", spec, "versions", f.version)
	child("spec", spec, "conversion", func(at string, v any) {
		child(at, f.mapping(at, v, conversionFields), "webhook", func(at string, v any) {
			child(at, f.mapping(at, v, webhookFields), "clientConfig", func(at string, v any) {
				child(at, f.mapping(at, v, clientFields), "service", func(at string, v any) { f.mapping(at, v, serviceFields) })
			})
		})
	})
}

// plain blanks what the template engine takes out of a chart template, line for line.
func plain(text string) string {
	text = templateNote.ReplaceAllStringFunc(text, func(s string) string { return strings.Repeat("\n", strings.Count(s, "\n")) })
	return action.ReplaceAllString(actionLine.ReplaceAllString(text, ""), "action")
}

// judgeFile judges the definitions of one file and returns the findings and how many it judged.
func judgeFile(path, text string) ([]string, int, error) {
	if strings.Contains("/"+path, "/templates/") {
		text = plain(text)
	}
	cmd := exec.Command("yq", "-o=json", "-I=0", `select(.kind == "CustomResourceDefinition")`, "-")
	cmd.Stdin = strings.NewReader(text)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, 0, fmt.Errorf("%s: yq: %w: %s", path, err, strings.TrimSpace(stderr.String()))
	}
	f := &file{path: path}
	count := 0
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var d map[string]any
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, 0, fmt.Errorf("%s: %w", path, err)
		}
		f.definition(d)
		count++
	}
	if want := len(definitionLine.FindAllString(text, -1)); count != want {
		return nil, 0, fmt.Errorf("%s: %d definitions stand in the text and %d were read", path, want, count)
	}
	return f.findings, count, nil
}

func judge(root string, out io.Writer) int {
	list, err := exec.Command("git", "-C", root, "ls-files", "-z", "--cached", "--", "*.yaml", "*.yml").Output() // #nosec G204 -- fixed program; root is this command's own flag
	if err != nil {
		_, _ = fmt.Fprintf(out, "%s: git ls-files: %v\n", name, err)
		return 2
	}
	var findings []string
	files, definitions := 0, 0
	for _, path := range strings.Split(strings.TrimRight(string(list), "\x00"), "\x00") {
		if path == "" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path))) // #nosec G304 -- a tracked file of the repository
		if errors.Is(err, os.ErrNotExist) {
			continue // removed in the work tree
		}
		if err != nil {
			// A tracked link to a folder is no definition file.
			if info, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(path))); statErr == nil && info.IsDir() {
				continue
			}
			_, _ = fmt.Fprintf(out, "%s: %v\n", name, err)
			return 2
		}
		if !definitionLine.Match(raw) {
			continue
		}
		found, count, err := judgeFile(path, string(raw))
		if err != nil {
			_, _ = fmt.Fprintf(out, "%s: %v\n", name, err)
			return 2
		}
		if count == 0 {
			continue // the only definition stands in a template comment
		}
		findings = append(findings, found...)
		files++
		definitions += count
	}
	if definitions == 0 {
		_, _ = fmt.Fprintf(out, "%s: no CustomResourceDefinition was found: nothing was judged\n", name)
		return 2
	}
	for _, f := range findings {
		_, _ = fmt.Fprintf(out, "FINDING %s\n", f)
	}
	_, _ = fmt.Fprintf(out, "%s: %d definitions in %d files, %d findings\n", name, definitions, files, len(findings))
	if len(findings) > 0 {
		return 1
	}
	return 0
}

func main() {
	root := flag.String("root", "", "repository root (default: git rev-parse --show-toplevel)")
	flag.Parse()
	if *root == "" {
		top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: git rev-parse --show-toplevel: %v\n", name, err)
			os.Exit(2)
		}
		*root = strings.TrimSpace(string(top))
	}
	os.Exit(judge(*root, os.Stdout))
}

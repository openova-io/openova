// Command blueprint-settings holds that every Blueprint says which settings it offers (SEC-641).
//
// An install, an edit and the application-controller refuse a setting that the Blueprint's spec.configSchema does not
// name. That list is only worth something when it is complete and when it is meant, so this guard reads every document
// of kind Blueprint in a file named blueprint.yaml under platform/ and products/, and each Blueprint in the register of
// the charts that another repository builds, and is red for
//
//   - a Blueprint without a configSchema: one that offers nothing writes `configSchema: {type: object}` with a
//     description;
//   - an object below the root that names no property and does not say what that means: it is closed by omission,
//     which its author may not know;
//   - an object that takes names of the installer's choice (`additionalProperties: true` or a schema) without the
//     reason under `x-catalyst-open-keys`, and a reason beside an object that is not open;
//   - a list without `items`, and a setting without a type, whose inside nobody can judge.
//
// There is no list of exceptions. The last line counts the Blueprints and the objects that are open with a reason.
//
//	cd tools/guards && go run ./cmd/blueprint-settings [-root <tree>]
//
// Exit codes: 0 clean, 1 findings, 2 a file cannot be read or the tree holds no Blueprint. It needs yq (v4).
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const openKeys = "x-catalyst-open-keys"

// register holds a whole Blueprint in each entry, for the charts that another repository builds.
const register = "platform/_catalog/external.yaml"

func main() {
	root := flag.String("root", "../..", "the tree to read")
	flag.Parse()
	os.Exit(run(*root, os.Stdout))
}

func run(root string, out io.Writer) int {
	files, err := blueprintFiles(root)
	if err == nil && len(files) == 0 {
		err = errors.New("no blueprint.yaml under platform/ or products/")
	}
	if _, e := os.Stat(filepath.Join(root, register)); e == nil {
		files = append(files, register)
	} else if !errors.Is(e, fs.ErrNotExist) && err == nil {
		err = e
	}
	var docs []document
	if err == nil {
		docs, err = read(root, files)
	}
	if err != nil {
		_, _ = fmt.Fprintf(out, "blueprint-settings: %v\n", err)
		return 2
	}
	var g guard
	blueprints := 0
	for _, d := range docs {
		if kind, _ := d.Doc["kind"].(string); kind != "Blueprint" {
			continue
		}
		blueprints++
		g.blueprint(d)
	}
	if blueprints == 0 {
		_, _ = fmt.Fprintln(out, "blueprint-settings: no document of kind Blueprint was read")
		return 2
	}
	sort.Strings(g.findings)
	for _, f := range g.findings {
		_, _ = fmt.Fprintln(out, f)
	}
	_, _ = fmt.Fprintf(out, "blueprint-settings: %d Blueprints, %d objects open with a reason, %d findings\n", blueprints, g.open, len(g.findings))
	if len(g.findings) > 0 {
		return 1
	}
	return 0
}

func blueprintFiles(root string) ([]string, error) {
	var out []string
	for _, top := range []string{"platform", "products"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if e.IsDir() && e.Name() == "node_modules" {
				return filepath.SkipDir
			}
			if !e.IsDir() && e.Name() == "blueprint.yaml" {
				rel, err := filepath.Rel(root, path)
				if err != nil {
					return err
				}
				out = append(out, filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

type document struct {
	File string
	Doc  map[string]any
}

// read returns every document of the files that is an object.
func read(root string, files []string) ([]document, error) {
	c := exec.Command("yq", append([]string{"-o=json", "-I=0", `{"File": filename, "Doc": .}`}, files...)...) // #nosec G204 -- yq on files of the tree
	c.Dir = root
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		return nil, fmt.Errorf("yq: %w: %s", err, strings.TrimSpace(errb.String()))
	}
	var docs []document
	dec := json.NewDecoder(&out)
	for {
		var d struct {
			File string
			Doc  any
		}
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read the answer of yq: %w", err)
		}
		doc, ok := d.Doc.(map[string]any)
		if !ok {
			continue
		}
		if d.File != register {
			docs = append(docs, document{d.File, doc})
			continue
		}
		entries, ok := doc["entries"].([]any)
		if !ok {
			return nil, fmt.Errorf("%s: no list of entries", register)
		}
		for i, e := range entries {
			entry, _ := e.(map[string]any)
			bp, ok := entry["blueprint"].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s: entry %d holds no Blueprint", register, i+1)
			}
			docs = append(docs, document{register, bp})
		}
	}
}

type guard struct {
	where    string
	findings []string
	open     int
}

func (g *guard) find(path, format string, a ...any) {
	at := "configSchema"
	if path != "" {
		at += " " + path
	}
	g.findings = append(g.findings, g.where+": "+at+": "+fmt.Sprintf(format, a...))
}

func (g *guard) blueprint(d document) {
	meta, _ := d.Doc["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	g.where = d.File + " (" + name + ")"
	spec, _ := d.Doc["spec"].(map[string]any)
	schema, _ := spec["configSchema"].(map[string]any)
	if len(schema) == 0 {
		g.find("", "is missing, so nobody can tell which settings the Blueprint offers; name them, or write `type: object` and a description when it offers none")
		return
	}
	g.node(schema, "", true)
}

// node judges one schema that describes a value. A branch of a combination
// (allOf, if, ...) says something about a value described elsewhere, so it owes
// neither a type nor a name; what it opens and what it names below is judged.
func (g *guard) node(s map[string]any, path string, whole bool) {
	typed := has(s, "type", "enum", "const", "$ref", "allOf", "anyOf", "oneOf")
	if whole && !typed {
		g.find(path, "has no type")
	}
	extra, hasExtra := s["additionalProperties"]
	isOpen := hasExtra && extra != false
	reason, hasReason := s[openKeys]
	text, _ := reason.(string)
	switch {
	case isOpen && strings.TrimSpace(text) == "":
		g.find(path, "takes names of the installer's choice and does not say why; add `%s: <reason>`, or name the settings", openKeys)
	case isOpen:
		g.open++
	case hasReason:
		g.find(path, "gives a reason under %s, but is not open", openKeys)
	}
	if whole && path != "" && is(s, "object") && !hasExtra && !isZero(s["maxProperties"]) &&
		size(s["properties"]) == 0 && size(s["patternProperties"]) == 0 && !has(s, "$ref", "allOf", "anyOf", "oneOf") {
		g.find(path, "is an object that names no setting; name them, write `additionalProperties: false`, or open it with a reason")
	}
	if whole && is(s, "array") && !has(s, "items") {
		g.find(path, "is a list that does not say what its entries are; add `items`")
	}
	for _, k := range []string{"properties", "patternProperties"} {
		props, _ := s[k].(map[string]any)
		for name, v := range props {
			g.value(v, join(path, name), whole)
		}
	}
	if isOpen {
		if m, ok := extra.(map[string]any); ok {
			g.node(m, join(path, "*"), whole)
		}
	}
	if items, ok := s["items"]; ok {
		g.value(items, path+"[]", whole)
	}
	for _, k := range []string{"$defs", "definitions"} {
		defs, _ := s[k].(map[string]any)
		for name, v := range defs {
			g.value(v, join(path, k+"/"+name), true)
		}
	}
	for _, k := range []string{"allOf", "anyOf", "oneOf"} {
		list, _ := s[k].([]any)
		for _, v := range list {
			if m, ok := v.(map[string]any); ok {
				g.node(m, path, false)
			}
		}
	}
	for _, k := range []string{"if", "then", "else"} {
		if m, ok := s[k].(map[string]any); ok {
			g.node(m, path, false)
		}
	}
}

func (g *guard) value(v any, path string, whole bool) {
	switch v := v.(type) {
	case map[string]any:
		g.node(v, path, whole)
	case bool:
		if v {
			g.find(path, "is the schema `true`, which takes anything; describe the value")
		}
	default:
		g.find(path, "is no schema")
	}
}

func has(s map[string]any, keys ...string) bool {
	for _, k := range keys {
		if _, ok := s[k]; ok {
			return true
		}
	}
	return false
}

// is reports whether the schema names the type, alone or in a list.
func is(s map[string]any, kind string) bool {
	if list, ok := s["type"].([]any); ok {
		for _, t := range list {
			if t == kind {
				return true
			}
		}
		return false
	}
	return s["type"] == kind
}

func isZero(v any) bool { n, ok := v.(float64); return ok && n == 0 }

func size(v any) int { m, _ := v.(map[string]any); return len(m) }

func join(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

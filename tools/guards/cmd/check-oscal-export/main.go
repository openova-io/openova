// check-oscal-export holds the OSCAL documents of the compliance export to the NIST
// schemas they claim (CMP-125).
//
// The export of catalyst-api (GET /api/v1/sovereigns/{id}/compliance/export/oscal) writes
// two OSCAL 1.1.2 documents: a component-definition and an assessment-results. Its tests
// keep one golden file per document shape under GoldenDir. This guard reads every golden
// and validates it against the schema of its kind, which the repository pins under
// scripts/oscal at the bytes NIST published for OSCAL v1.1.2 (the release assets
// oscal_component_schema.json and oscal_assessment-results_schema.json). It fails on:
//
//	pin      a schema file is not the pinned bytes (its SHA-256 differs)
//	kind     a golden is neither a component-definition nor an assessment-results
//	missing  no golden of one of the two kinds: a guard that validates nothing reads clean
//	schema   a golden breaks its schema, one line per place
//
// The NIST schemas are draft-07 and name their definitions by a "$id" anchor written
// beside a "$ref" ({"$id": "#field_x", "$ref": "#/definitions/StringDatatype"}). A strict
// draft-07 validator ignores every sibling of "$ref", the anchor included, and so cannot
// resolve "#field_x". This validator indexes every "#name" anchor of the schema wherever
// it is written; in these schemas the siblings of "$ref" are only "$id", "title" and
// "description", so applying the "$ref" and the siblings together changes no result.
//
// The validator implements the draft-07 keywords the two schemas use. A schema with any
// other keyword stops the guard (exit 2): a keyword it does not know would hold nothing.
//
//	cd tools/guards && go run ./cmd/check-oscal-export [-root <repository root>]
//
// Exit 0: every golden validates; 1: findings, one line each; 2: the tree cannot be read.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/mail"
	"net/url"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
)

// GoldenDir holds the golden documents of the export, relative to the repository root.
const GoldenDir = "products/catalyst/bootstrap/api/internal/compliance/testdata/oscal"

// kind is one OSCAL document model: the top-level key of its documents, its pinned schema.
type kind struct {
	key, schema, sha256 string
}

// Kinds are the two models the export writes, with the SHA-256 of the NIST v1.1.2 release
// asset each schema file was copied from.
var Kinds = []kind{
	{
		key:    "component-definition",
		schema: "scripts/oscal/oscal_component_schema.json",
		sha256: "7b74710940ad39b6b63d4ddccbadf2c7d2e9bf11b07808d41d2aa27a4616e5ce",
	},
	{
		key:    "assessment-results",
		schema: "scripts/oscal/oscal_assessment-results_schema.json",
		sha256: "d033da70154cf6625ae46a746199e88e58f2928b1387dfac051d381b92f41b0d",
	},
}

// keywords are the draft-07 keywords the validator implements.
var keywords = map[string]bool{
	"$schema": true, "$id": true, "$comment": true, "$ref": true, "title": true, "description": true,
	"definitions": true, "contentEncoding": true,
	"type": true, "enum": true, "properties": true, "required": true, "additionalProperties": true,
	"allOf": true, "anyOf": true, "items": true, "minItems": true, "minimum": true,
	"pattern": true, "format": true,
}

var types = map[string]bool{
	"object": true, "array": true, "string": true, "integer": true, "number": true, "boolean": true, "null": true,
}

// maxDepth stops a "$ref" loop that never descends into the document.
const maxDepth = 400

// schema is one compiled schema file: its root, its anchors and its compiled patterns.
type schema struct {
	root     map[string]any
	anchors  map[string]map[string]any
	patterns map[string]*regexp.Regexp
}

// compile checks that every schema object of root uses only implemented keywords with
// values of the right shape, indexes the "#name" anchors and compiles the patterns.
func compile(root map[string]any) (*schema, error) {
	s := &schema{root: root, anchors: map[string]map[string]any{}, patterns: map[string]*regexp.Regexp{}}
	if err := s.lint(root, "#"); err != nil {
		return nil, err
	}
	var refs []string
	collectRefs(root, &refs)
	for _, r := range refs {
		if _, err := s.resolve(r); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func collectRefs(x any, out *[]string) {
	switch x := x.(type) {
	case map[string]any:
		if r, ok := x["$ref"].(string); ok {
			*out = append(*out, r)
		}
		for _, k := range sortedKeys(x) {
			collectRefs(x[k], out)
		}
	case []any:
		for _, e := range x {
			collectRefs(e, out)
		}
	}
}

func (s *schema) lint(x map[string]any, at string) error {
	for _, k := range sortedKeys(x) {
		if !keywords[k] {
			return fmt.Errorf("%s: keyword %q is not implemented", at, k)
		}
	}
	if id, ok := x["$id"]; ok {
		str, isStr := id.(string)
		if !isStr {
			return fmt.Errorf("%s: $id is not a string", at)
		}
		if strings.HasPrefix(str, "#") {
			if _, dup := s.anchors[str]; dup {
				return fmt.Errorf("%s: anchor %s is written twice", at, str)
			}
			s.anchors[str] = x
		}
	}
	if r, ok := x["$ref"]; ok {
		if _, isStr := r.(string); !isStr {
			return fmt.Errorf("%s: $ref is not a string", at)
		}
	}
	if t, ok := x["type"]; ok {
		str, isStr := t.(string)
		if !isStr || !types[str] {
			return fmt.Errorf("%s: type %v is not one type name", at, t)
		}
	}
	if e, ok := x["enum"]; ok {
		if _, isList := e.([]any); !isList {
			return fmt.Errorf("%s: enum is not a list", at)
		}
	}
	if r, ok := x["required"]; ok {
		list, isList := r.([]any)
		if !isList {
			return fmt.Errorf("%s: required is not a list", at)
		}
		for _, name := range list {
			if _, isStr := name.(string); !isStr {
				return fmt.Errorf("%s: required holds %v, not a name", at, name)
			}
		}
	}
	for _, k := range []string{"minItems", "minimum"} {
		if n, ok := x[k]; ok {
			if _, isNum := n.(json.Number); !isNum {
				return fmt.Errorf("%s: %s is not a number", at, k)
			}
		}
	}
	if p, ok := x["pattern"]; ok {
		str, isStr := p.(string)
		if !isStr {
			return fmt.Errorf("%s: pattern is not a string", at)
		}
		re, err := regexp.Compile(str)
		if err != nil {
			return fmt.Errorf("%s: pattern %q: %w", at, str, err)
		}
		s.patterns[str] = re
	}
	if f, ok := x["format"]; ok {
		str, _ := f.(string)
		if formats[str] == nil {
			return fmt.Errorf("%s: format %v is not implemented", at, f)
		}
	}
	if a, ok := x["additionalProperties"]; ok {
		if b, isBool := a.(bool); !isBool || b {
			return fmt.Errorf("%s: additionalProperties is implemented as false only", at)
		}
	}
	for _, k := range []string{"definitions", "properties"} {
		if m, ok := x[k]; ok {
			sub, isMap := m.(map[string]any)
			if !isMap {
				return fmt.Errorf("%s: %s is not an object", at, k)
			}
			for _, name := range sortedKeys(sub) {
				child, isMap := sub[name].(map[string]any)
				if !isMap {
					return fmt.Errorf("%s/%s/%s: not a schema object", at, k, name)
				}
				if err := s.lint(child, at+"/"+k+"/"+name); err != nil {
					return err
				}
			}
		}
	}
	if it, ok := x["items"]; ok {
		child, isMap := it.(map[string]any)
		if !isMap {
			return fmt.Errorf("%s: items is not one schema object", at)
		}
		if err := s.lint(child, at+"/items"); err != nil {
			return err
		}
	}
	for _, k := range []string{"allOf", "anyOf"} {
		if l, ok := x[k]; ok {
			list, isList := l.([]any)
			if !isList || len(list) == 0 {
				return fmt.Errorf("%s: %s is not a list of schemas", at, k)
			}
			for i, e := range list {
				child, isMap := e.(map[string]any)
				if !isMap {
					return fmt.Errorf("%s/%s/%d: not a schema object", at, k, i)
				}
				if err := s.lint(child, fmt.Sprintf("%s/%s/%d", at, k, i)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// resolve finds the schema a "$ref" names: a JSON pointer into the file ("#/definitions/x")
// or an anchor ("#name").
func (s *schema) resolve(ref string) (map[string]any, error) {
	if strings.HasPrefix(ref, "#/") {
		var at any = s.root
		for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
			m, isMap := at.(map[string]any)
			if !isMap {
				return nil, fmt.Errorf("$ref %q does not resolve", ref)
			}
			at = m[part]
		}
		target, isMap := at.(map[string]any)
		if !isMap {
			return nil, fmt.Errorf("$ref %q does not resolve", ref)
		}
		return target, nil
	}
	if target, ok := s.anchors[ref]; ok {
		return target, nil
	}
	return nil, fmt.Errorf("$ref %q does not resolve", ref)
}

// formats are the draft-07 formats the schemas use; each says whether a string is one.
var formats = map[string]func(string) bool{
	"date-time": func(x string) bool {
		_, err := time.Parse(time.RFC3339Nano, x)
		return err == nil
	},
	"uri": func(x string) bool {
		u, err := url.Parse(x)
		return err == nil && u.IsAbs()
	},
	"uri-reference": func(x string) bool {
		_, err := url.Parse(x)
		return err == nil
	},
	"email": func(x string) bool {
		a, err := mail.ParseAddress(x)
		return err == nil && a.Address == x
	},
}

// validate applies s to doc and returns one line per place where doc breaks it.
func (s *schema) validate(doc any) []string {
	var out []string
	s.check(s.root, doc, "$", 0, &out)
	sort.Strings(out)
	return out
}

func (s *schema) check(x map[string]any, doc any, at string, depth int, out *[]string) {
	fail := func(format string, a ...any) { *out = append(*out, at+": "+fmt.Sprintf(format, a...)) }
	if depth > maxDepth {
		fail("the schema nests deeper than %d references here", maxDepth)
		return
	}
	if r, ok := x["$ref"].(string); ok {
		target, _ := s.resolve(r) // compile resolved every $ref
		s.check(target, doc, at, depth+1, out)
	}
	if t, ok := x["type"].(string); ok && !isType(t, doc) {
		fail("is %s, want %s", typeName(doc), t)
		return
	}
	if e, ok := x["enum"].([]any); ok {
		found := false
		for _, c := range e {
			found = found || same(c, doc)
		}
		if !found {
			fail("%s is not one of %s", show(doc), show(e))
		}
	}
	for _, sub := range list(x["allOf"]) {
		s.check(sub, doc, at, depth+1, out)
	}
	if branches := list(x["anyOf"]); len(branches) > 0 {
		var first []string
		matched := false
		for i, sub := range branches {
			var got []string
			s.check(sub, doc, at, depth+1, &got)
			if len(got) == 0 {
				matched = true
				break
			}
			if i == 0 {
				first = got
			}
		}
		if !matched {
			fail("matches none of %d anyOf schemas (the first says: %s)", len(branches), strings.Join(first, "; "))
		}
	}
	switch doc := doc.(type) {
	case map[string]any:
		s.object(x, doc, at, depth, out)
	case []any:
		if n, ok := num(x, "minItems"); ok && float64(len(doc)) < n {
			fail("has %d items, want at least %v", len(doc), n)
		}
		if items, ok := x["items"].(map[string]any); ok {
			for i, e := range doc {
				s.check(items, e, fmt.Sprintf("%s[%d]", at, i), depth+1, out)
			}
		}
	case string:
		if p, ok := x["pattern"].(string); ok && !s.patterns[p].MatchString(doc) {
			fail("%q does not match %s", doc, p)
		}
		if f, ok := x["format"].(string); ok && !formats[f](doc) {
			fail("%q is not a valid %s", doc, f)
		}
	case json.Number:
		if m, ok := num(x, "minimum"); ok {
			if f, err := doc.Float64(); err != nil || f < m {
				fail("%s is below %v", doc, m)
			}
		}
	}
}

func (s *schema) object(x map[string]any, doc map[string]any, at string, depth int, out *[]string) {
	props, _ := x["properties"].(map[string]any)
	for _, r := range list2(x["required"]) {
		if _, ok := doc[r]; !ok {
			*out = append(*out, at+": "+r+" is required")
		}
	}
	_, closed := x["additionalProperties"]
	for _, k := range sortedKeys(doc) {
		sub, ok := props[k].(map[string]any)
		if !ok {
			if closed {
				*out = append(*out, at+": "+k+" is not a property of this object")
			}
			continue
		}
		s.check(sub, doc[k], at+"."+k, depth+1, out)
	}
}

func list(x any) []map[string]any {
	l, _ := x.([]any)
	out := make([]map[string]any, 0, len(l))
	for _, e := range l {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func list2(x any) []string {
	l, _ := x.([]any)
	out := make([]string, 0, len(l))
	for _, e := range l {
		if str, ok := e.(string); ok {
			out = append(out, str)
		}
	}
	return out
}

func num(x map[string]any, key string) (float64, bool) {
	n, ok := x[key].(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil
}

func isType(t string, x any) bool {
	switch x := x.(type) {
	case nil:
		return t == "null"
	case map[string]any:
		return t == "object"
	case []any:
		return t == "array"
	case string:
		return t == "string"
	case bool:
		return t == "boolean"
	case json.Number:
		_, err := x.Int64()
		return t == "number" || (t == "integer" && err == nil)
	}
	return false
}

func typeName(x any) string {
	for _, t := range []string{"null", "object", "array", "string", "boolean", "integer", "number"} {
		if isType(t, x) {
			return t
		}
	}
	return fmt.Sprintf("%T", x)
}

func same(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}

func show(x any) string {
	b, err := json.Marshal(x)
	if err != nil {
		return fmt.Sprint(x)
	}
	return string(b)
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func decode(b []byte) (any, error) {
	var x any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&x); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after the document")
	}
	return x, nil
}

// Result is what Check found: the findings, and how many goldens of each kind validated.
type Result struct {
	Findings []string
	Counted  map[string]int
}

// Check reads the pinned schemas and the goldens under root.
func Check(root string) (Result, error) {
	tree := os.DirFS(root)
	res := Result{Counted: map[string]int{}}
	fail := func(rule, at, format string, a ...any) {
		res.Findings = append(res.Findings, fmt.Sprintf("FAIL %s %s: %s", rule, at, fmt.Sprintf(format, a...)))
	}
	compiled := map[string]*schema{}
	for _, k := range Kinds {
		b, err := fs.ReadFile(tree, k.schema)
		if err != nil {
			return res, err
		}
		sum := sha256.Sum256(b)
		if got := hex.EncodeToString(sum[:]); got != k.sha256 {
			fail("pin", k.schema, "SHA-256 is %s, not the pinned %s of the NIST OSCAL v1.1.2 release asset; copy the asset back unchanged", got, k.sha256)
		}
		x, err := decode(b)
		if err != nil {
			return res, fmt.Errorf("%s: %w", k.schema, err)
		}
		m, ok := x.(map[string]any)
		if !ok {
			return res, fmt.Errorf("%s: not a JSON object", k.schema)
		}
		s, err := compile(m)
		if err != nil {
			return res, fmt.Errorf("%s: %w", k.schema, err)
		}
		compiled[k.key] = s
	}
	names, err := fs.Glob(tree, GoldenDir+"/*.json")
	if err != nil {
		return res, err
	}
	seen := map[string]int{}
	for _, name := range names {
		b, err := fs.ReadFile(tree, name)
		if err != nil {
			return res, err
		}
		x, err := decode(b)
		if err != nil {
			fail("schema", name, "is not one JSON document: %v", err)
			continue
		}
		m, _ := x.(map[string]any)
		var found []string
		for _, k := range Kinds {
			if _, ok := m[k.key]; ok {
				found = append(found, k.key)
			}
		}
		if len(found) != 1 {
			fail("kind", name, "holds %d of the top-level keys component-definition and assessment-results, want exactly one", len(found))
			continue
		}
		seen[found[0]]++
		findings := compiled[found[0]].validate(x)
		for _, f := range findings {
			fail("schema", name, "%s", f)
		}
		if len(findings) == 0 {
			res.Counted[found[0]]++
		}
	}
	for _, k := range Kinds {
		if seen[k.key] == 0 {
			fail("missing", path.Join(GoldenDir, "*.json"), "no golden is a %s document: the export's tests write one, and without it this guard validates nothing of that kind", k.key)
		}
	}
	return res, nil
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("check-oscal-export", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", "", "repository root (default: the root Git reports)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			say(stderr, "check-oscal-export: find the repository root with git: %v\n", err)
			return 2
		}
		*root = strings.TrimSpace(string(top))
	}
	res, err := Check(*root)
	if err != nil {
		say(stderr, "check-oscal-export: %v\n", err)
		return 2
	}
	for _, f := range res.Findings {
		say(stdout, "%s\n", f)
	}
	if len(res.Findings) > 0 {
		say(stdout, "check-oscal-export: %d finding(s). The export must write documents the pinned NIST OSCAL 1.1.2 schemas accept.\n", len(res.Findings))
		return 1
	}
	say(stdout, "check-oscal-export: %d component-definition and %d assessment-results golden(s) validate against the pinned OSCAL 1.1.2 schemas\n",
		res.Counted["component-definition"], res.Counted["assessment-results"])
	return 0
}

func say(w io.Writer, format string, a ...any) {
	_, _ = fmt.Fprintf(w, format, a...)
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// check-commerce-offer holds the default commerce offer to its contract (BSS-101).
//
// The default offer core/controllers/pkg/offer/default-offer.json, which the
// organization-controller embeds and renders its quota from, must validate against
// the schema docs/contracts/commerce-offer.schema.json, and its content_hash must
// be the SHA-256 of its canonical JSON: the document without version, content_hash
// and published_at, object keys sorted at every level, no white space between
// tokens, numbers as written, strings as encoding/json writes them with HTML
// escaping off. That hash is computed here a second time, apart from package offer.
//
// The validator implements the JSON Schema 2020-12 keywords the schema uses;
// a schema with any other keyword stops the guard (exit 2), because a keyword
// it does not know would hold nothing. The rules beyond the schema (rules 1 to 7
// of the contract) are offer.Parse's and its tests'; this guard does not repeat them.
//
//	cd tools/guards && go run ./cmd/check-commerce-offer [-root <repository root>]
//
// Exit 0: the default offer holds; 1: findings, one line each; 2: the tree cannot be read.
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
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// The two files the guard reads, relative to the repository root.
const (
	SchemaPath  = "docs/contracts/commerce-offer.schema.json"
	DefaultPath = "core/controllers/pkg/offer/default-offer.json"
)

var keywords = map[string]bool{
	"$schema": true, "title": true, "description": true, "$defs": true, "$ref": true,
	"type": true, "const": true, "enum": true, "properties": true, "required": true,
	"additionalProperties": true, "items": true, "minItems": true,
	"minLength": true, "maxLength": true, "pattern": true, "format": true, "minimum": true, "maximum": true,
}

type validator struct {
	root     map[string]any
	findings []string
}

func (v *validator) fail(path, format string, a ...any) {
	v.findings = append(v.findings, path+": "+fmt.Sprintf(format, a...))
}

// check applies schema s to value x at path. An error is a schema it cannot apply.
func (v *validator) check(s map[string]any, x any, path string) error {
	for k := range s {
		if !keywords[k] {
			return fmt.Errorf("%s: keyword %q is not implemented", path, k)
		}
	}
	if ref, ok := s["$ref"].(string); ok {
		defs, _ := v.root["$defs"].(map[string]any)
		target, ok := defs[strings.TrimPrefix(ref, "#/$defs/")].(map[string]any)
		if !strings.HasPrefix(ref, "#/$defs/") || !ok {
			return fmt.Errorf("%s: $ref %q does not resolve", path, ref)
		}
		if err := v.check(target, x, path); err != nil {
			return err
		}
	}
	if c, ok := s["const"]; ok && !same(c, x) {
		v.fail(path, "is not %v", c)
	}
	if e, ok := s["enum"].([]any); ok {
		found := false
		for _, c := range e {
			found = found || same(c, x)
		}
		if !found {
			v.fail(path, "%v is not one of %v", x, e)
		}
	}
	if t, ok := s["type"].(string); ok && !isType(t, x) {
		v.fail(path, "is not of type %s", t)
		return nil
	}
	switch x := x.(type) {
	case map[string]any:
		return v.object(s, x, path)
	case []any:
		if n, ok := number(s, "minItems"); ok && float64(len(x)) < n {
			v.fail(path, "has %d items, fewer than %v", len(x), n)
		}
		if items, ok := s["items"].(map[string]any); ok {
			for i, e := range x {
				if err := v.check(items, e, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	case string:
		n := utf8.RuneCountInString(x)
		if m, ok := number(s, "minLength"); ok && float64(n) < m {
			v.fail(path, "is shorter than %v", m)
		}
		if m, ok := number(s, "maxLength"); ok && float64(n) > m {
			v.fail(path, "is longer than %v", m)
		}
		if p, ok := s["pattern"].(string); ok {
			re, err := regexp.Compile(p)
			if err != nil {
				return fmt.Errorf("%s: pattern %q: %w", path, p, err)
			}
			if !re.MatchString(x) {
				v.fail(path, "%q does not match %s", x, p)
			}
		}
		if f, ok := s["format"].(string); ok {
			layout := map[string]string{"date-time": time.RFC3339, "date": time.DateOnly}[f]
			if layout == "" {
				return fmt.Errorf("%s: format %q is not implemented", path, f)
			}
			if _, err := time.Parse(layout, x); err != nil {
				v.fail(path, "%q is not a %s", x, f)
			}
		}
	case json.Number:
		f, _ := x.Float64()
		if m, ok := number(s, "minimum"); ok && f < m {
			v.fail(path, "%s is below %v", x, m)
		}
		if m, ok := number(s, "maximum"); ok && f > m {
			v.fail(path, "%s is above %v", x, m)
		}
	}
	return nil
}

func (v *validator) object(s map[string]any, x map[string]any, path string) error {
	props, _ := s["properties"].(map[string]any)
	if req, ok := s["required"].([]any); ok {
		for _, r := range req {
			if name, _ := r.(string); !has(x, name) {
				v.fail(path, "%s is required", r)
			}
		}
	}
	keys := make([]string, 0, len(x))
	for k := range x {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		sub := s["additionalProperties"]
		if p, ok := props[k]; ok {
			sub = p
		}
		switch sub := sub.(type) {
		case map[string]any:
			if err := v.check(sub, x[k], path+"."+k); err != nil {
				return err
			}
		case bool:
			if !sub {
				v.fail(path, "%s is not a property of this object", k)
			}
		}
	}
	return nil
}

func number(s map[string]any, key string) (float64, bool) {
	n, ok := s[key].(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil
}

func isType(t string, x any) bool {
	switch x := x.(type) {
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

func same(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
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

// ContentHash is the content hash of the contract, computed from doc.
func ContentHash(doc map[string]any) (string, error) {
	rest := make(map[string]any, len(doc))
	for k, v := range doc {
		if k != "version" && k != "content_hash" && k != "published_at" {
			rest[k] = v
		}
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rest); err != nil {
		return "", err
	}
	sum := sha256.Sum256(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Check reads the schema and the default offer under root and returns one finding
// per place where the default offer breaks its contract.
func Check(root string) ([]string, error) {
	read := func(rel string) (any, error) {
		b, err := fs.ReadFile(os.DirFS(root), rel)
		if err != nil {
			return nil, err
		}
		x, err := decode(b)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rel, err)
		}
		return x, nil
	}
	s, err := read(SchemaPath)
	if err != nil {
		return nil, err
	}
	schema, ok := s.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: not a JSON object", SchemaPath)
	}
	d, err := read(DefaultPath)
	if err != nil {
		return nil, err
	}
	v := &validator{root: schema}
	if err := v.check(schema, d, "$"); err != nil {
		return nil, fmt.Errorf("%s: %w", SchemaPath, err)
	}
	doc, ok := d.(map[string]any)
	if !ok {
		return prefix(v.findings), nil
	}
	want, err := ContentHash(doc)
	if err != nil {
		return nil, err
	}
	if got, _ := doc["content_hash"].(string); got != want {
		v.fail("$.content_hash", "%q is not the hash of the document, %s", got, want)
	}
	return prefix(v.findings), nil
}

func prefix(findings []string) []string {
	out := make([]string, len(findings))
	for i, f := range findings {
		out[i] = DefaultPath + ": " + f
	}
	return out
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("check-commerce-offer", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", "", "repository root (default: the root Git reports)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			say(stderr, "check-commerce-offer: find the repository root with git: %v\n", err)
			return 2
		}
		*root = strings.TrimSpace(string(out))
	}
	findings, err := Check(*root)
	if err != nil {
		say(stderr, "check-commerce-offer: %v\n", err)
		return 2
	}
	for _, f := range findings {
		say(stdout, "%s\n", f)
	}
	if len(findings) > 0 {
		say(stdout, "check-commerce-offer: FAIL — %d finding(s)\n", len(findings))
		return 1
	}
	say(stdout, "check-commerce-offer: PASS — %s validates against %s and its content_hash is its hash\n", DefaultPath, SchemaPath)
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func has(x map[string]any, k string) bool {
	_, ok := x[k]
	return ok
}

func say(w io.Writer, format string, a ...any) {
	_, _ = fmt.Fprintf(w, format, a...)
}

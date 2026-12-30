package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// value is one scalar of the table: a string, or true or false.
type value struct {
	text   string
	isBool bool
}

func (v value) String() string {
	if v.isBool {
		return v.text
	}
	return "'" + v.text + "'"
}

type entry map[string]value

// contract is the table as the file holds it.
type contract struct {
	keys       []string
	schema     value
	operations []value
	routes     []entry
}

var scalarText = regexp.MustCompile(`^(?:"(?:[^"\\]|\\["\\/])*"|'[^']*'|[^\s"'{}\[\],:#&*!|>%@` + "`" + `][^"'{}\[\],:#]*)`)

// takeScalar reads one scalar at the head of text and returns the rest.
func takeScalar(text string) (value, string, bool) {
	text = strings.TrimLeft(text, " ")
	raw := scalarText.FindString(text)
	if raw == "" {
		return value{}, text, false
	}
	rest := strings.TrimLeft(text[len(raw):], " ")
	switch raw = strings.TrimSpace(raw); raw[0] {
	case '"':
		return value{text: strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\/`, `/`).Replace(raw[1 : len(raw)-1])}, rest, true
	case '\'':
		return value{text: raw[1 : len(raw)-1]}, rest, true
	}
	return value{text: raw, isBool: raw == "true" || raw == "false"}, rest, true
}

// takeItems reads "<open> item, item <close>" to the end of text; item reads one and returns the rest.
func takeItems(text, open, end string, item func(string) (string, bool)) bool {
	rest, ok := strings.CutPrefix(strings.TrimSpace(text), open)
	if !ok {
		return false
	}
	if strings.TrimSpace(rest) == end {
		return true
	}
	for {
		if rest, ok = item(rest); !ok {
			return false
		}
		if rest == end {
			return true
		}
		if rest, ok = strings.CutPrefix(rest, ","); !ok {
			return false
		}
	}
}

func takeEntry(text string) (entry, bool) {
	out := entry{}
	ok := takeItems(text, "{", "}", func(rest string) (string, bool) {
		key, rest, ok := takeScalar(rest)
		if !ok {
			return rest, false
		}
		if rest, ok = strings.CutPrefix(rest, ":"); !ok {
			return rest, false
		}
		v, rest, ok := takeScalar(rest)
		if _, twice := out[key.text]; twice || !ok {
			return rest, false
		}
		out[key.text] = v
		return rest, true
	})
	return out, ok
}

// parse reads the subset of YAML that the head of main.go names. Anything else cannot be read.
func parse(text string) (contract, error) {
	var out contract
	lines := strings.Split(text, "\n")
	inRoutes := false
	for n := 0; n < len(lines); n++ {
		line := strings.TrimRight(lines[n], " \r")
		trimmed := strings.TrimSpace(line)
		bad := unreadable("%s: line %d cannot be read: %s", table, n+1, trimmed)
		if trimmed == "" || trimmed[0] == '#' {
			continue
		}
		if inRoutes && strings.HasPrefix(trimmed, "- ") {
			whole := trimmed[2:]
			for !strings.HasSuffix(whole, "}") && n+1 < len(lines) && strings.HasPrefix(lines[n+1], "   ") {
				n++
				whole += " " + strings.TrimSpace(lines[n])
			}
			e, ok := takeEntry(whole)
			if !ok {
				return out, bad
			}
			out.routes = append(out.routes, e)
			continue
		}
		key, rest, ok := strings.Cut(line, ":")
		if !ok || line != trimmed || slices.Contains(out.keys, key) {
			return out, bad
		}
		out.keys = append(out.keys, key)
		rest = strings.TrimSpace(rest)
		inRoutes = key == "routes" && rest == ""
		switch key {
		case "operations":
			if !takeItems(rest, "[", "]", func(rest string) (string, bool) {
				v, rest, ok := takeScalar(rest)
				out.operations = append(out.operations, v)
				return rest, ok
			}) {
				return out, bad
			}
		case "routes":
			if rest != "" && rest != "[]" {
				return out, bad
			}
		default:
			v, end, ok := takeScalar(rest)
			if !ok || end != "" {
				return out, bad
			}
			if key == "schema" {
				out.schema = v
			}
		}
	}
	slices.Sort(out.keys)
	return out, nil
}

func scalar(v value, quote bool) string {
	if v.isBool || (!quote && plainScalar.MatchString(v.text) && !slices.Contains([]string{"true", "false", "null"}, v.text)) {
		return v.text
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v.text) + `"`
}

// render is the table in its form (rule 1 holds): the header, then one line per entry, sorted.
func render(t contract) string {
	entries := slices.Clone(t.routes)
	slices.SortStableFunc(entries, func(a, b entry) int {
		for _, key := range []string{"component", "path", "method"} {
			if c := strings.Compare(a[key].text, b[key].text); c != 0 {
				return c
			}
		}
		return 0
	})
	operations := make([]string, len(t.operations))
	for n, o := range t.operations {
		operations[n] = scalar(o, false)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%sschema: %s\noperations: [%s]\nroutes:\n", header, schema, strings.Join(operations, ", "))
	for _, e := range entries {
		pairs := make([]string, len(keys))
		for n, key := range keys {
			pairs[n] = key + ": " + scalar(e[key], key == "path")
		}
		fmt.Fprintf(&b, "  - {%s}\n", strings.Join(pairs, ", "))
	}
	return b.String()
}

// formErrors is rule 1. With an error here the table cannot be written in its form.
func formErrors(t contract) (out []string) {
	if !slices.Equal(t.keys, []string{"operations", "routes", "schema"}) {
		out = append(out, fmt.Sprintf("the keys are %s; they must be operations, routes and schema", strings.Join(t.keys, ", ")))
	}
	if t.schema.text != schema {
		out = append(out, fmt.Sprintf("schema is %v; it must be %s", t.schema, schema))
	}
	seen, distinct := map[string]bool{}, len(t.operations) > 0
	for _, o := range t.operations {
		distinct = distinct && !o.isBool && operationName.MatchString(o.text) && !seen[o.text]
		seen[o.text] = true
	}
	if !distinct {
		out = append(out, "operations must be a list of distinct names [a-z][a-z0-9-]*, not empty")
	}
	if len(t.routes) == 0 {
		out = append(out, "routes must be a list, not empty")
	}
	for n, e := range t.routes {
		missing := slices.ContainsFunc(keys, func(key string) bool { _, ok := e[key]; return !ok })
		if missing || len(e) != len(keys) {
			out = append(out, fmt.Sprintf("entry %d must have exactly the keys %s", n+1, strings.Join(keys, ", ")))
		}
	}
	return out
}

// valueErrors is rule 2, for one entry.
func valueErrors(e entry, operations []value, root string) (out []string) {
	fail := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	among := func(key string, allowed []string) {
		if v := e[key]; v.isBool || !slices.Contains(allowed, v.text) {
			fail("%s %v is not one of %s", key, v, strings.Join(allowed, ", "))
		}
	}
	component, method, path, operation := e["component"], e["method"], e["path"], e["operation"]
	disposition, batch, pack, merged := e["disposition"], e["batch"], e["package"], e["done"]
	among("component", components)
	switch {
	case method.text == "TOOL":
		if component.text != "openova-mcp" {
			fail("method TOOL is for component openova-mcp only")
		}
		if path.isBool || !toolName.MatchString(path.text) {
			fail("the path of a tool must be its name [a-z][a-z0-9_]*")
		}
	case slices.Contains(httpMethods, method.text):
		if component.text == "openova-mcp" {
			fail("component openova-mcp has tools only: method TOOL")
		}
		if !strings.HasPrefix(path.text, "/") || strings.ContainsAny(path.text, " \t") {
			fail("path %v must start with / and have no blank", path)
		}
	default:
		fail("method %v is not POST, PUT, PATCH, DELETE or TOOL", method)
	}
	among("today", todayClasses)
	among("writeClass", writeClasses)
	if operation != (value{}) {
		if !slices.Contains(operations, operation) {
			fail(`operation %v is not "" and not in operations`, operation)
		}
		if e["writeClass"].text != "none" {
			fail("operation %v needs writeClass none", operation)
		}
	}
	among("disposition", dispositions)
	if batch.text != "-" && !batchName.MatchString(batch.text) {
		fail(`batch %v is not "-" or one capital letter`, batch)
	} else if disposition.text == "keep" && batch.text != "-" {
		fail(`batch must be "-" with disposition keep`)
	}
	if pack.text != "-" && !areaName.MatchString(pack.text) && !packageName.MatchString(pack.text) {
		fail(`package %v is not "-", an area or a package identifier`, pack)
	} else if pack.text == "-" && disposition.text != "keep" {
		fail(`package "-" is allowed with disposition keep only`)
	}
	switch {
	case !merged.isBool:
		fail("done %v is not true or false", merged)
	case pack.text == "-" && merged.text == "false":
		fail(`done must be true when package is "-"`)
	case merged.text == "true" && packageName.MatchString(pack.text):
		record := done + "/" + pack.text + ".yaml"
		if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(record))); err != nil || info.IsDir() {
			fail("done is true but %s does not exist: %s has not merged", record, pack.text)
		}
	}
	return out
}

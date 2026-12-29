package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// The type of a kit value is decided by its substituted text, not by the quotes
// of the kit file. kustomize builds the kit before Flux substitutes it and
// writes every value without the quotes it does not need; the substituted text
// is then parsed again. '${X}' reaches the chart as an object when X is a JSON
// object, as a boolean when it is true, as a number when it is 42 or 1.10. No
// way of quoting in the kit keeps it a string: the chart takes what arrives.

// asBuilt returns the documents as kustomize writes them, the text Flux
// substitutes.
func (e *env) asBuilt(text []byte) ([]byte, error) {
	dir := filepath.Join(e.work, "as-built")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "kit.yaml"), text, 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte("resources: [kit.yaml]\n"), 0o600); err != nil {
		return nil, err
	}
	return e.cmd(nil, "", nil, "kubectl", "kustomize", dir)
}

// retyped returns the paths at which the kit writes a string and Flux delivers
// another type. An empty text is not named: it arrives as null.
func retyped(written, delivered any, path string) []string {
	var out []string
	switch w := written.(type) {
	case string:
		if _, same := delivered.(string); !same && delivered != nil {
			return []string{path}
		}
	case obj:
		d, _ := delivered.(obj)
		for k, v := range w {
			out = append(out, retyped(v, d[k], path+"."+k)...)
		}
	case []any:
		d := list(delivered)
		for i, v := range w {
			if i < len(d) {
				out = append(out, retyped(v, d[i], fmt.Sprintf("%s[%d]", path, i))...)
			}
		}
	}
	sort.Strings(out)
	return out
}

// asWritten returns delivered with the string of the kit at the given paths. An
// object or a list is put in as the text toJson gives for it: the order of the
// keys and the blanks of the kit's text carry nothing.
func asWritten(written, delivered any, path string, at []string) any {
	if contains(at, path) {
		switch delivered.(type) {
		case obj, []any:
			if b, err := json.Marshal(delivered); err == nil {
				return string(b)
			}
		}
		return written
	}
	switch d := delivered.(type) {
	case obj:
		w, _ := written.(obj)
		out := obj{}
		for k, v := range d {
			out[k] = asWritten(w[k], v, path+"."+k, at)
		}
		return out
	case []any:
		w := list(written)
		out := append([]any{}, d...)
		for i := range out {
			if i < len(w) {
				out[i] = asWritten(w[i], d[i], fmt.Sprintf("%s[%d]", path, i), at)
			}
		}
		return out
	}
	return delivered
}

// goNotation returns the text a template prints for a value it takes for a
// string, by path, where that text is Go's and not the value's: map[a:b],
// [a b], 1.5e+06.
func goNotation(v any, path string, into map[string]string) {
	switch x := v.(type) {
	case obj:
		if len(x) > 0 {
			into[path] = fmt.Sprint(x)
		}
		for k, y := range x {
			goNotation(y, path+"."+k, into)
		}
	case []any:
		if len(x) > 0 && strings.Contains(fmt.Sprint(x), " ") {
			into[path] = fmt.Sprint(x)
		}
		for i, y := range x {
			goNotation(y, fmt.Sprintf("%s[%d]", path, i), into)
		}
	case float64:
		if s := fmt.Sprint(x); strings.Contains(s, "e") {
			into[path] = s
		}
	}
}

// clock is a time a chart writes into its render.
var clock = regexp.MustCompile(`\d{8}[tT]\d{6}[zZ]`)

// settled takes out of a render what differs without a type at fault: the time,
// and "false" beside an empty text, which is what `default ""` makes of the
// boolean false; both say off. A `default true` that turns false into true
// stays a difference.
func settled(text string) string {
	return strings.ReplaceAll(clock.ReplaceAllString(text, "<time>")+"\n", ": \"false\"\n", ": \"\"\n")
}

// lineSet returns the lines of a text.
func lineSet(text string) map[string]bool {
	out := map[string]bool{}
	for _, l := range strings.Split(text, "\n") {
		out[l] = true
	}
	return out
}

// firstDifference returns a line that one of two renders holds and the other
// does not, or "". A line whose key stands in random is passed over.
func firstDifference(a, b string, random map[string]bool) string {
	inA, inB := lineSet(a), lineSet(b)
	for _, side := range [][2]map[string]bool{{inA, inB}, {inB, inA}} {
		for _, l := range sortedKeys(side[0]) {
			if !side[1][l] && !random[lineKey(l)] {
				return strings.TrimSpace(l)
			}
		}
	}
	return ""
}

// lineKey is a line up to its first colon.
func lineKey(l string) string {
	k, _, _ := strings.Cut(l, ":")
	return k
}

// checkTypes holds that a chart takes the values of the kit in the type Flux
// delivers: template gives its text for a set of values. A value the kit writes as
// a string and Flux delivers in another type must give the same text in both,
// and no value may stand in the text in Go's notation. A key whose line differs
// between two renders of the same values (a generated password) is passed over.
func checkTypes(where string, written, delivered obj, template func(obj) (string, error)) ([]string, error) {
	render := func(values obj) (string, error) {
		text, err := template(values)
		return settled(text), err
	}
	paths := retyped(written, delivered, "spec.values")
	notation := map[string]string{}
	goNotation(delivered, "spec.values", notation)
	if len(paths) == 0 && len(notation) == 0 {
		return nil, nil
	}
	text, err := render(delivered)
	if err != nil {
		return nil, err
	}
	random := map[string]bool{}
	if len(paths) > 0 {
		again, err := render(delivered)
		if err != nil {
			return nil, err
		}
		inText, inAgain := lineSet(text), lineSet(again)
		for l := range inText {
			if !inAgain[l] {
				random[lineKey(l)] = true
			}
		}
	}
	differs := func(paths []string) string {
		if len(paths) == 0 {
			return ""
		}
		changed, _ := asWritten(written, delivered, "spec.values", paths).(obj)
		other, err := render(changed)
		if err != nil {
			return "the chart does not render with the string: " + err.Error()
		}
		if l := firstDifference(text, other, random); l != "" {
			return "the string renders another text: `" + cut(l) + "` stands in one of the two only"
		}
		return ""
	}
	var out []string
	if all := differs(paths); all != "" {
		for _, p := range paths {
			if why := differs([]string{p}); why != "" {
				out = append(out, fmt.Sprintf("kit-policies: VALUE TYPE %s: %s is a string in the kit and arrives as %s; %s", where, p, typeName(valueAt(delivered, p)), why))
			}
		}
		if len(out) == 0 {
			out = append(out, fmt.Sprintf("kit-policies: VALUE TYPE %s: %s are strings in the kit and arrive in other types; %s", where, strings.Join(paths, ", "), all))
		}
	}
	for _, p := range sortedKeys(notation) {
		// What the kit writes as a string is judged above, by its two renders.
		if !within(p, paths) && strings.Contains(text, notation[p]) {
			out = append(out, fmt.Sprintf("kit-policies: VALUE TYPE %s: %s arrives as %s, and the chart prints it in Go's notation: `%s`", where, p, typeName(valueAt(delivered, p)), cut(notation[p])))
		}
	}
	return out, nil
}

// within says whether path is one of paths or lies under one.
func within(path string, paths []string) bool {
	for _, p := range paths {
		if rest, ok := strings.CutPrefix(path, p); ok && (rest == "" || rest[0] == '.' || rest[0] == '[') {
			return true
		}
	}
	return false
}

// substitute returns the releases of a kit file as Flux delivers them and, in
// the same order, as the kit writes them: a quoted value a string whatever its
// text (in single quotes, which leave the quotes of a JSON text alone).
func (e *env) substitute(text []byte, vargs []string) (delivered, written []obj, err error) {
	built, err := e.asBuilt(text)
	if err != nil {
		return nil, nil, err
	}
	read := func(t []byte) ([]obj, error) {
		sub, err := e.cmd(t, "", nil, e.imagePath, append([]string{"subst"}, vargs...)...)
		if err != nil {
			return nil, err
		}
		return e.objects(sub)
	}
	if delivered, err = read(built); err != nil {
		return nil, nil, err
	}
	single, err := e.cmd(text, "", nil, "yq", `(.. | select(style == "double")) style = "single"`, "-")
	if err != nil {
		return nil, nil, err
	}
	quoted, err := read(single)
	if err != nil {
		return nil, nil, err
	}
	for _, d := range delivered {
		for _, q := range quoted {
			if dig(q, "metadata", "name") == dig(d, "metadata", "name") && dig(q, "metadata", "namespace") == dig(d, "metadata", "namespace") {
				written = append(written, q)
				break
			}
		}
	}
	if len(written) != len(delivered) || len(quoted) != len(delivered) {
		return nil, nil, fmt.Errorf("kustomize builds %d release(s) of the %d in the file", len(delivered), len(quoted))
	}
	return delivered, written, nil
}

// judgeTypes keeps the findings of checkTypes for one release.
func (e *env) judgeTypes(file string, written, delivered obj, charts map[string]string) error {
	w, _ := dig(written, "spec", "values").(obj)
	d, _ := dig(delivered, "spec", "values").(obj)
	where := fmt.Sprintf("%s (release %s/%s)", file, str(dig(delivered, "metadata", "namespace")), str(dig(delivered, "metadata", "name")))
	found, err := checkTypes(where, w, d, func(values obj) (string, error) {
		spec := maps.Clone(dig(delivered, "spec").(obj))
		spec["values"] = values
		hr := maps.Clone(delivered)
		hr["spec"] = spec
		_, text, err := e.template(file, hr, charts)
		return string(text), err
	})
	e.types = append(e.types, found...)
	return err
}

// valueAt reads the value at a path that retyped or goNotation wrote.
func valueAt(root any, path string) any {
	found := map[string]any{}
	var walk func(v any, p string)
	walk = func(v any, p string) {
		found[p] = v
		switch x := v.(type) {
		case obj:
			for k, y := range x {
				walk(y, p+"."+k)
			}
		case []any:
			for i, y := range x {
				walk(y, fmt.Sprintf("%s[%d]", p, i))
			}
		}
	}
	walk(root, "spec.values")
	return found[path]
}

func typeName(v any) string {
	switch v.(type) {
	case obj:
		return "an object"
	case []any:
		return "a list"
	case bool:
		return "a boolean"
	case float64:
		return "a number"
	}
	return "null"
}

func cut(s string) string {
	if len(s) > 160 {
		return s[:160] + "..."
	}
	return s
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

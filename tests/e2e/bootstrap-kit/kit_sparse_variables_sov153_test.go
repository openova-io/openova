package bootstrapkit

// SOV-153: first boot writes a key of the variables document only when its
// value differs from the default of a lookup table (the write_files entry
// /var/lib/catalyst/variables.env of
// infra/providers/_shared/cloudinit-control-plane.tftpl). A region whose
// values are the defaults therefore gets a ConfigMap
// flux-system/sovereign-variables WITHOUT the keys of that table, where it
// used to get them at their defaults. Flux substitutes that ConfigMap into the
// kit (postBuild.substituteFrom; every Kustomization that reads it points
// into clusters/_template). A kit file that reads a table key in a form that
// tells an absent key from one at its default would render differently, and
// the region would change without any value having changed.
//
// TestKitSparseVariables_SOV153 substitutes every file of clusters/_template
// twice: with the full document (the fixture today.env, which holds every
// table key at its table default) and with the sparse one (the same without
// the table keys). The two texts must be identical, file by file. The
// substitution keeps an unset key apart from an empty one, as the shell does:
//
//	${K}            the value, or "" when K is unset;
//	${K:=d} ${K:-d} d (substituted) when K is unset or empty;
//	${K=d}  ${K-d}  d (substituted) only when K is unset;
//	$$              one "$", and what follows is text.
//
// That is never looser than Flux. A form it does not model (a suffix, a
// prefix, a case change, a length) is kept as written, and the test fails
// when such a form names a table key: a function of an absent key and of a
// key at a non-empty default differ. Each table key the kit reads is then set
// to a probe value: some file must change, so the walk is shown to reach
// every reader it counts.
//
// The table itself is pinned against the contract's defaults by
// TestSparseDocumentEqualsTheFullOne (core/controllers/pkg/upstream).

import (
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// ksvPair is one entry of the table: KEY = "default".
var ksvPair = regexp.MustCompile(`([A-Z0-9_]+) = "([^"]*)"`)

// ksvName is the variable name at the start of a ${...} body.
var ksvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*`)

// ksvTableRows is the number of keys first boot leaves out at their default.
const ksvTableRows = 22

// ksvTable reads the table of defaults from the first-boot template.
func ksvTable(t *testing.T, root string) map[string]string {
	t.Helper()
	b, err := fs.ReadFile(os.DirFS(root), "infra/providers/_shared/cloudinit-control-plane.tftpl")
	if err != nil {
		t.Fatalf("read the first-boot template: %v", err)
	}
	text := string(b)
	const open, closing = "if lookup({", "}, k, null) != v"
	i := strings.Index(text, open)
	if i < 0 {
		t.Fatalf("the first-boot template has no %q: the variables document is no longer filtered by a table", open)
	}
	j := strings.Index(text[i:], closing)
	if j < 0 {
		t.Fatalf("the first-boot template opens %q and never closes it with %q", open, closing)
	}
	table := map[string]string{}
	for _, m := range ksvPair.FindAllStringSubmatch(text[i+len(open):i+j], -1) {
		table[m[1]] = m[2]
	}
	if len(table) != ksvTableRows {
		t.Fatalf("the table of defaults holds %d keys, want %d", len(table), ksvTableRows)
	}
	return table
}

// ksvFixture reads tests/fixtures/variables/today.env (KEY=VALUE, # comments).
func ksvFixture(t *testing.T, root string) map[string]string {
	t.Helper()
	b, err := fs.ReadFile(os.DirFS(root), "tests/fixtures/variables/today.env")
	if err != nil {
		t.Fatalf("read the fixture today.env: %v", err)
	}
	vars := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("today.env: a line without '=': %q", line)
		}
		vars[k] = v
	}
	return vars
}

// ksvKit reads every regular file under clusters/_template, by path.
func ksvKit(t *testing.T, root string) map[string]string {
	t.Helper()
	// Paths of an fs.FS are slash-separated and relative to root, so p is
	// already the key; every name comes from the walk, none from outside.
	repo := os.DirFS(root)
	files := map[string]string{}
	err := fs.WalkDir(repo, "clusters/_template", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		b, err := fs.ReadFile(repo, p)
		if err != nil {
			return err
		}
		files[p] = string(b)
		return nil
	})
	if err != nil {
		t.Fatalf("walk clusters/_template: %v", err)
	}
	return files
}

// ksvExpander substitutes ${...} references; a key absent from vars is unset.
type ksvExpander struct {
	vars   map[string]string
	table  map[string]string
	keys   *regexp.Regexp
	read   map[string]bool
	opaque []string
}

func newKsvExpander(vars, table map[string]string) *ksvExpander {
	names := make([]string, 0, len(table))
	for k := range table {
		names = append(names, regexp.QuoteMeta(k))
	}
	sort.Strings(names)
	return &ksvExpander{
		vars:  vars,
		table: table,
		keys:  regexp.MustCompile(`\b(` + strings.Join(names, "|") + `)\b`),
		read:  map[string]bool{},
	}
}

// ksvClose returns the index of the brace that closes the one opened just
// before start, or -1.
func ksvClose(s string, start int) int {
	depth := 1
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func (e *ksvExpander) expand(s string) string {
	var b strings.Builder
	i := 0
	for i < len(s) {
		if s[i] != '$' || i+1 == len(s) {
			b.WriteByte(s[i])
			i++
			continue
		}
		if s[i+1] == '$' {
			b.WriteByte('$')
			i += 2
			continue
		}
		if s[i+1] != '{' {
			b.WriteByte('$')
			i++
			continue
		}
		end := ksvClose(s, i+2)
		if end < 0 {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(e.ref(s[i+2:end], s[i:end+1]))
		i = end + 1
	}
	return b.String()
}

// ref substitutes one reference: body is the text between the braces, raw
// the whole reference.
func (e *ksvExpander) ref(body, raw string) string {
	name := ksvName.FindString(body)
	rest := body[len(name):]
	op, arg := "?", ""
	switch {
	case name == "":
	case rest == "":
		op = ""
	case strings.HasPrefix(rest, ":="), strings.HasPrefix(rest, ":-"):
		op, arg = rest[:2], rest[2:]
	case strings.HasPrefix(rest, "="), strings.HasPrefix(rest, "-"):
		op, arg = rest[:1], rest[1:]
	}
	if op == "?" {
		if e.keys.MatchString(body) {
			e.opaque = append(e.opaque, raw)
		}
		return raw
	}
	if _, ok := e.table[name]; ok {
		e.read[name] = true
	}
	v, set := e.vars[name]
	switch op {
	case ":=", ":-":
		if !set || v == "" {
			return e.expand(arg)
		}
	case "=", "-":
		if !set {
			return e.expand(arg)
		}
	}
	return v
}

// ksvRender substitutes every file with vars; it records the table keys read
// into read and fails on a table key in a form the expander does not model.
func ksvRender(t *testing.T, files, vars, table map[string]string, read map[string]bool) map[string]string {
	t.Helper()
	out := make(map[string]string, len(files))
	for p, text := range files {
		e := newKsvExpander(vars, table)
		out[p] = e.expand(text)
		for k := range e.read {
			read[k] = true
		}
		for _, raw := range e.opaque {
			t.Errorf("%s: %s reads a table key in a form that is not a plain value or a default: an absent key and a key at its default may differ", p, raw)
		}
	}
	return out
}

// ksvFirstDiff names the first line where two texts differ.
func ksvFirstDiff(a, b string) string {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := 0; i < len(al) || i < len(bl); i++ {
		var x, y string
		if i < len(al) {
			x = al[i]
		}
		if i < len(bl) {
			y = bl[i]
		}
		if x != y || i >= len(al) || i >= len(bl) {
			return fmt.Sprintf("line %d: full %q, sparse %q", i+1, x, y)
		}
	}
	return "identical"
}

func ksvSorted(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestKitSparseVariables_SOV153(t *testing.T) {
	root := repoRoot(t)
	table := ksvTable(t, root)
	full := ksvFixture(t, root)
	sparse := map[string]string{}
	for k, v := range full {
		if _, ok := table[k]; !ok {
			sparse[k] = v
		}
	}
	for k, def := range table {
		v, ok := full[k]
		if !ok {
			t.Fatalf("today.env has no %s: it is not the full document", k)
		}
		if v != def {
			t.Fatalf("today.env holds %s=%q, the table's default is %q: it is not the full document of a region at the defaults", k, v, def)
		}
	}
	if len(full)-len(sparse) != ksvTableRows {
		t.Fatalf("the sparse document drops %d keys, want %d", len(full)-len(sparse), ksvTableRows)
	}

	files := ksvKit(t, root)
	if len(files) < 150 {
		t.Fatalf("clusters/_template holds %d files: the walk did not reach the kit", len(files))
	}
	names := make([]string, 0, len(files))
	for p := range files {
		names = append(names, p)
	}
	sort.Strings(names)

	read := map[string]bool{}
	fullOut := ksvRender(t, files, full, table, read)
	sparseOut := ksvRender(t, files, sparse, table, map[string]bool{})
	differ := 0
	for _, p := range names {
		if fullOut[p] != sparseOut[p] {
			differ++
			t.Errorf("%s renders differently without the table keys: %s", p, ksvFirstDiff(fullOut[p], sparseOut[p]))
		}
	}

	keys := ksvSorted(read)
	if len(keys) == 0 {
		t.Fatalf("no file of the kit reads a table key: the substitution found no reference")
	}
	unread := map[string]bool{}
	for k := range table {
		if !read[k] {
			unread[k] = true
		}
	}
	t.Logf("%d files, %d differ; the kit reads %d of the %d table keys: %s; it reads none of %s",
		len(files), differ, len(keys), len(table), strings.Join(keys, " "), strings.Join(ksvSorted(unread), " "))

	for _, k := range keys {
		probe := make(map[string]string, len(full))
		for n, v := range full {
			probe[n] = v
		}
		probe[k] = "sov153-probe"
		out := ksvRender(t, files, probe, table, map[string]bool{})
		changed := false
		for _, p := range names {
			if out[p] != fullOut[p] {
				changed = true
				break
			}
		}
		if !changed {
			t.Errorf("%s is counted as read, but no file changes when it holds a probe value", k)
		}
	}
}

func TestKitSparseVariables_SOV153_Expander(t *testing.T) {
	table := map[string]string{"K": "d"}
	cases := []struct {
		text, empty, unset string
		opaque             bool
	}{
		{text: "a${K}b", empty: "ab", unset: "ab"},
		{text: "${K:=x}", empty: "x", unset: "x"},
		{text: "${K:-x}", empty: "x", unset: "x"},
		{text: "${K=x}", empty: "", unset: "x"},
		{text: "${K-x}", empty: "", unset: "x"},
		{text: "${K:=${J:-y}}", empty: "y", unset: "y"},
		{text: "a$${K}b", empty: "a${K}b", unset: "a${K}b"},
		{text: "${L:=1} $x", empty: "1 $x", unset: "1 $x"},
		{text: "${K%x}", empty: "${K%x}", unset: "${K%x}", opaque: true},
		{text: "${J%${K}}", empty: "${J%${K}}", unset: "${J%${K}}", opaque: true},
		{text: "${#K}", empty: "${#K}", unset: "${#K}", opaque: true},
		{text: "${KK%x} ${K", empty: "${KK%x} ${K", unset: "${KK%x} ${K"},
	}
	for _, c := range cases {
		e := newKsvExpander(map[string]string{"K": ""}, table)
		if got := e.expand(c.text); got != c.empty {
			t.Errorf("%q with K empty: got %q, want %q", c.text, got, c.empty)
		}
		if (len(e.opaque) > 0) != c.opaque {
			t.Errorf("%q: unmodelled table-key forms %q, want any: %v", c.text, e.opaque, c.opaque)
		}
		e = newKsvExpander(map[string]string{}, table)
		if got := e.expand(c.text); got != c.unset {
			t.Errorf("%q with K unset: got %q, want %q", c.text, got, c.unset)
		}
	}
	e := newKsvExpander(map[string]string{"K": "v", "L": "w"}, table)
	if got := e.expand("${K:=x}/${L}"); got != "v/w" {
		t.Errorf("set values: got %q, want %q", got, "v/w")
	}
	if got := ksvSorted(e.read); strings.Join(got, ",") != "K" {
		t.Errorf("table keys read: got %v, want [K]", got)
	}
}

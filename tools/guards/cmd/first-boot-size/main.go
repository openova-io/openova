// Command first-boot-size holds the first-boot user data of every provider
// module plain and inside a ceiling that may only fall (SOV-153, the
// architect's decision of 19 December).
//
// The user data of a cloud has a hard limit (32 KiB; 16 KiB on AWS). It was
// once kept under it by packing entries (gz+b64), which hid how much first boot
// carried; the packing left when the content left, and first boot is written
// plain. The table ceilings.txt beside this file holds, for every worst-case
// surface scripts/cloudinit-size-check.py renders (today's two regions and the
// most regions the product accepts), a ceiling: the size measured when the
// last packed entry left (for a new surface: when it entered), rounded up to
// the next 100 bytes, written beside the hard limit. The guard has five modes.
//
// The worst case of a provider is infra/providers/<provider>/user_data_worst_case.py,
// or the data file user_data_worst_case.json the pack owns, which this guard
// renders (worstcase.go): the repository takes no new Python (the architect's
// decision of 20 December). A surface the data marks refused is NOT admitted
// to the table: its pack refuses the plan that would build it, and only the
// pack's other surfaces have rows.
//
// The table (no mode word) fails on
//
//	table      a row that is not "ceiling", "allow-encoding" or "allow-decoder"
//	           with its fields, a ceiling or a limit that is not a positive
//	           integer, a ceiling that is not a multiple of 100 or is above its
//	           limit, an allow-encoding row without the paths of its files (one
//	           or more absolute path globs) and the most bytes they carry in one
//	           render (a positive integer), a row written twice, an exception
//	           without its reason, a provider with no worst case, such a
//	           provider with no ceiling, or a row of a surface the worst-case
//	           data refuses
//
// worst-case -provider P -dir D [-root R] renders the worst case the data file
// of P states (OpenTofu evaluates the module's own locals), writes each admitted
// surface to D and prints "<label> TAB <bytes> TAB <limit>" for it, as the
// size check does, and states each surface it does not admit with its size on
// the error output.
//
// documents -provider P -dir D [-root R] renders the first-boot document of
// every control plane in every layout the data file of P lists under documents
// (documents.go), writes each to D and prints "<layout> TAB <region code> TAB
// <file name>" for it. The first-boot program's own test reads them.
//
// renders -provider P -dir D [-sizes F] reads the lines "<label> TAB <bytes>
// TAB <limit>" the size check prints (from F, or the standard input) and the
// renders it wrote to D (one file <P>_..._worst_case.yaml per label), and
// fails on
//
//	ceiling    a surface above its ceiling (first boot may not grow), a
//	           measured surface with no row, a limit that is not the row's
//	           limit, a row of P that was not measured, a surface measured twice
//	render     a render that is missing or empty, whose size is not the
//	           measured size, or that was not measured
//	plain      a write_files entry whose encoding is not absent or text/plain
//	           (b64, base64, gz, gzip, gz+b64, b64+gzip and the like), unless an
//	           allow-encoding row names the encoding and a glob its whole path
//	           matches; an entry a row covers carries its content on one line,
//	           and the entries a row covers carry at most its bytes in one render
//	decoder    a command that decodes data (base64 -d, gunzip, zcat, gzip -d,
//	           openssl enc -d, b64decode, xzcat and the like) outside the exact
//	           fragments the allow-decoder rows name
//
// ratchet -base B -head H -body-file F compares the table of H with the table
// of the merge base of B and H, and fails on
//
//	ratchet    a ceiling raised, a hard limit raised, a row removed, a new
//	           surface above its hard limit less 1,000 bytes, or a new
//	           exception (more allow-encoding rows of an encoding, a path glob
//	           or more bytes for an encoding, a new allow-decoder fragment),
//	           unless the body F carries a line "Decision: ADR-NNNN"
//	           naming a decision record of B (docs/adr/NNNN-*.md) that holds the
//	           line "Status: Accepted" and the line "Unfreezes: first-boot-size"
//	           (rule 2 of scripts/check-frozen-paths.py, the frozen-paths guard)
//
// A ceiling lowered, an exception removed, a path glob removed or a byte cap
// lowered is free. An allow-encoding row of the earlier shape (a path prefix and
// no byte cap, which covered any bytes under the prefix) takes its globs and
// its cap without a decision record: the cap is new, and the count of rows
// still holds; the table of H may not keep a row of that shape. When the merge
// base has no table (the change that brings it) only the validity of the table
// of H holds.
//
// Known limits: the renders are read as text, not as YAML: a write_files entry
// starts at a dash at the indent of the first entry, and its keys are read on
// the dash line and at the column of its first key; a line of the entry deeper
// than its keys, under the key content, is a content that spans lines; a flow
// entry {...} is read on its line only. The decoder patterns are the decoders a
// shell on the image has; a decoder the patterns do not know is not found.
//
// Usage, from tools/guards:
//
//	go run ./cmd/first-boot-size [-root R]
//	go run ./cmd/first-boot-size renders -provider P -dir D [-sizes F] [-root R]
//	go run ./cmd/first-boot-size worst-case -provider P -dir D [-root R]
//	go run ./cmd/first-boot-size documents -provider P -dir D [-root R]
//	go run ./cmd/first-boot-size ratchet -base B -head H -body-file F [-root R]
//
// Each exits 1 on a finding and 2 when a file cannot be read.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/openova-io/openova/tools/guards/internal/decisionrecord"
)

const (
	tablePath     = "tools/guards/cmd/first-boot-size/ceilings.txt"
	providersDir  = "infra/providers"
	worstCase     = "user_data_worst_case.py"
	worstCaseJSON = "user_data_worst_case.json"
	adrDir        = decisionrecord.Dir
	unfreezeID    = "first-boot-size"
	newMargin     = 1000
	grow          = "first boot may not grow: move content out (to Git, to the secret store, to a chart) in the same change; the ceiling is lowered when content leaves and is never raised"
)

var (
	reDecision = regexp.MustCompile(`(?m)^Decision:[ \t]*(ADR-[0-9]{4})[ \t\r]*$`)
	reKey      = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_-]*)[ \t]*:(?:[ \t]+(.*))?$`)
	reFlowEnc  = regexp.MustCompile(`(?:^|[{,\s])encoding[ \t]*:[ \t]*("[^"]*"|'[^']*'|[^,}]*)`)
	reFlowPath = regexp.MustCompile(`(?:^|[{,\s])path[ \t]*:[ \t]*("[^"]*"|'[^']*'|[^,}]*)`)
	reFlowBody = regexp.MustCompile(`(?:^|[{,\s])content[ \t]*:[ \t]*("[^"]*"|'[^']*'|[^,}]*)`)
	decoders   = []*regexp.Regexp{
		regexp.MustCompile(`\bbase(?:64|32)\b[^|;&\n]*?\s(?:-[a-zA-Z]*[dD][a-zA-Z]*|--decode)\b`),
		regexp.MustCompile(`\bb(?:64|32|16)decode\b`),
		regexp.MustCompile(`\bgunzip\b`),
		regexp.MustCompile(`\bzcat\b`),
		regexp.MustCompile(`\bgzip\b[^|;&\n]*?\s(?:-[a-zA-Z]*d[a-zA-Z]*|--decompress|--uncompress)\b`),
		regexp.MustCompile(`\bopenssl\s+(?:enc|base64)\b[^|;&\n]*?\s-d\b`),
		regexp.MustCompile(`\b(?:unxz|xzcat|bunzip2|bzcat|unzstd|zstdcat|uudecode)\b`),
	}
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// ceiling is one row "ceiling": the most bytes a surface may have.
type ceiling struct {
	provider, label string
	bytes, limit    int
	line            int
}

func (c ceiling) key() string { return c.provider + "\t" + c.label }

// allow is one exception to plain: an encoding for the files whose paths match
// its globs, at most cap bytes of content in one render (allow-encoding), or an
// exact command fragment (allow-decoder). A row of the earlier allow-encoding
// shape (scope a path prefix, no byte cap) has cap -1: it is read so that the
// table of a merge base parses, is refused by validate and covers no entry.
type allow struct {
	kind, value, scope, reason string
	globs                      []string
	cap                        int
	line                       int
}

func (a allow) key() string { return a.kind + "\t" + a.value + "\t" + a.scope }

type table struct {
	ceilings []ceiling
	allows   []allow
}

func (t table) find(provider, label string) (ceiling, bool) {
	for _, c := range t.ceilings {
		if c.provider == provider && c.label == label {
			return c, true
		}
	}
	return ceiling{}, false
}

type report struct {
	out      io.Writer
	findings int
}

func (r *report) fail(rule, at, format string, args ...any) {
	r.findings++
	say(r.out, "FAIL %s %s: %s\n", rule, at, fmt.Sprintf(format, args...))
}

func run(args []string, out, errw io.Writer) int {
	mode := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		mode, args = args[0], args[1:]
	}
	switch mode {
	case "":
		return runTable(args, out, errw)
	case "renders":
		return runRenders(args, out, errw)
	case "ratchet":
		return runRatchet(args, out, errw)
	case "worst-case":
		return runWorstCase(args, out, errw)
	case "documents":
		return runDocuments(args, out, errw)
	}
	say(errw, "first-boot-size: unknown mode %q (want none, renders, ratchet, worst-case or documents)\n", mode)
	return 2
}

// repoRoot is -root, or the top of the Git tree of the working folder.
func repoRoot(root string, errw io.Writer) (string, bool) {
	if root != "" {
		return root, true
	}
	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		say(errw, "first-boot-size: cannot find the repository root: %v\n", err)
		return "", false
	}
	return strings.TrimSpace(string(top)), true
}

func runTable(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("first-boot-size", flag.ContinueOnError)
	flags.SetOutput(errw)
	rootFlag := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	root, ok := repoRoot(*rootFlag, errw)
	if !ok {
		return 2
	}
	text, err := os.ReadFile(filepath.Clean(filepath.Join(root, tablePath)))
	if err != nil {
		say(errw, "first-boot-size: %v\n", err)
		return 2
	}
	measured, err := measuredProviders(os.DirFS(root))
	if err != nil {
		say(errw, "first-boot-size: %v\n", err)
		return 2
	}
	t, problems := parseTable(string(text))
	r := &report{out: out}
	for _, p := range problems {
		r.fail("table", tablePath, "%s", p)
	}
	for _, p := range validate(t, measured) {
		r.fail("table", tablePath, "%s", p)
	}
	if r.findings > 0 {
		say(out, "first-boot-size: %d finding(s) in the table of ceilings.\n", r.findings)
		return 1
	}
	say(out, "first-boot-size: the table holds %d ceilings and %d exceptions, every one valid\n", len(t.ceilings), len(t.allows))
	return 0
}

// measuredProviders: the folders of infra/providers holding a worst case
// (user_data_worst_case.json or .py), each with the surfaces its data refuses.
func measuredProviders(tree fs.FS) (map[string]refusals, error) {
	entries, err := fs.ReadDir(tree, providersDir)
	if err != nil {
		return nil, err
	}
	out := map[string]refusals{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := providersDir + "/" + e.Name() + "/"
		if text, err := fs.ReadFile(tree, dir+worstCaseJSON); err == nil {
			r, err := packRefusals(text)
			if err != nil {
				return nil, fmt.Errorf("%s%s: %w", dir, worstCaseJSON, err)
			}
			out[e.Name()] = r
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		} else if _, err := fs.Stat(tree, dir+worstCase); err == nil {
			out[e.Name()] = refusals{}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return out, nil
}

// parseTable reads ceilings.txt: one row per line, fields separated by one tab.
func parseTable(text string) (table, []string) {
	var t table
	var problems []string
	for i, raw := range strings.Split(text, "\n") {
		line := strings.TrimRight(raw, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		n := i + 1
		f := strings.Split(line, "\t")
		switch f[0] {
		case "ceiling":
			if len(f) != 5 {
				problems = append(problems, fmt.Sprintf("line %d: a ceiling row has 5 fields (ceiling, provider, label, ceiling, limit), not %d", n, len(f)))
				continue
			}
			b, errB := strconv.Atoi(f[3])
			l, errL := strconv.Atoi(f[4])
			if errB != nil || errL != nil || b <= 0 || l <= 0 || f[1] == "" || f[2] == "" {
				problems = append(problems, fmt.Sprintf("line %d: a ceiling row needs a provider, a label and two positive integers, not %q", n, line))
				continue
			}
			t.ceilings = append(t.ceilings, ceiling{provider: f[1], label: f[2], bytes: b, limit: l, line: n})
		case "allow-encoding":
			if len(f) == 4 && f[1] != "" && f[2] != "" {
				// The earlier shape, read for the table of a merge base; validate refuses it.
				t.allows = append(t.allows, allow{kind: f[0], value: strings.ToLower(f[1]), scope: f[2], cap: -1, reason: strings.TrimSpace(f[3]), line: n})
				continue
			}
			if len(f) != 5 || f[1] == "" {
				problems = append(problems, fmt.Sprintf("line %d: an allow-encoding row has 5 fields (allow-encoding, encoding, path globs, most bytes in one render, reason), not %q", n, line))
				continue
			}
			globs, why := pathGlobs(f[2])
			c, errC := strconv.Atoi(f[3])
			switch {
			case why != "":
				problems = append(problems, fmt.Sprintf("line %d: the path globs of an allow-encoding row: %s", n, why))
				continue
			case errC != nil || c <= 0:
				problems = append(problems, fmt.Sprintf("line %d: the most bytes an allow-encoding row covers in one render is a positive integer, not %q", n, f[3]))
				continue
			}
			t.allows = append(t.allows, allow{kind: f[0], value: strings.ToLower(f[1]), scope: f[2], globs: globs, cap: c, reason: strings.TrimSpace(f[4]), line: n})
		case "allow-decoder":
			if len(f) != 3 || f[1] == "" {
				problems = append(problems, fmt.Sprintf("line %d: an allow-decoder row has 3 fields (allow-decoder, fragment, reason), not %q", n, line))
				continue
			}
			t.allows = append(t.allows, allow{kind: f[0], value: f[1], reason: strings.TrimSpace(f[2]), line: n})
		default:
			problems = append(problems, fmt.Sprintf("line %d: unknown row %q (want ceiling, allow-encoding or allow-decoder)", n, f[0]))
		}
	}
	return t, problems
}

// pathGlobs reads the paths of the files an allow-encoding row covers: globs
// of path.Match separated by spaces, each a clean absolute path whose last
// element names files (not wildcards alone), none written twice.
func pathGlobs(field string) ([]string, string) {
	globs := strings.Fields(field)
	if len(globs) == 0 {
		return nil, "none is written"
	}
	seen := map[string]bool{}
	for _, g := range globs {
		if _, err := path.Match(g, ""); err != nil {
			return nil, fmt.Sprintf("%q is not a glob (%v)", g, err)
		}
		if !strings.HasPrefix(g, "/") || path.Clean(g) != g {
			return nil, fmt.Sprintf("%q is not a clean absolute path", g)
		}
		if strings.Trim(path.Base(g), "*?") == "" {
			return nil, fmt.Sprintf("%q names every file of a folder: name the files", g)
		}
		if seen[g] {
			return nil, fmt.Sprintf("%q is written twice", g)
		}
		seen[g] = true
	}
	return globs, ""
}

// covers: the row is an allow-encoding row of the encoding enc whose globs
// match the whole path p.
func (a allow) covers(enc, p string) bool {
	if a.kind != "allow-encoding" || a.cap < 0 || a.value != enc {
		return false
	}
	for _, g := range a.globs {
		if ok, _ := path.Match(g, p); ok {
			return true
		}
	}
	return false
}

// validate holds the rows to their own rules; measured is the providers with
// a worst case, each with the surfaces its data refuses.
func validate(t table, measured map[string]refusals) []string {
	var out []string
	seen := map[string]int{}
	has := map[string]bool{}
	for _, c := range t.ceilings {
		at := fmt.Sprintf("line %d (%s %q)", c.line, c.provider, c.label)
		if c.bytes%100 != 0 {
			out = append(out, fmt.Sprintf("%s: the ceiling %d is not rounded up to a multiple of 100", at, c.bytes))
		}
		if c.bytes > c.limit {
			out = append(out, fmt.Sprintf("%s: the ceiling %d is above the hard limit %d", at, c.bytes, c.limit))
		}
		if first, dup := seen[c.key()]; dup {
			out = append(out, fmt.Sprintf("%s: the surface has a row already, on line %d", at, first))
		}
		seen[c.key()] = c.line
		r, ok := measured[c.provider]
		if !ok {
			out = append(out, fmt.Sprintf("%s: no worst case (%s/%s/%s or %s) measures the provider %s", at, providersDir, c.provider, worstCaseJSON, worstCase, c.provider))
		}
		if why, refused := r.of(c.label); refused {
			out = append(out, fmt.Sprintf("%s: not admitted: %s", at, why))
		}
		has[c.provider] = true
	}
	for _, a := range t.allows {
		at := fmt.Sprintf("line %d (%s %q)", a.line, a.kind, a.value)
		if a.reason == "" {
			out = append(out, fmt.Sprintf("%s: an exception states its reason", at))
		}
		if a.kind == "allow-encoding" && a.cap < 0 {
			out = append(out, fmt.Sprintf("%s: the row names a path prefix and no byte cap: an allow-encoding row names the paths of its files (globs) and the most bytes they carry in one render (5 fields)", at))
		}
		if first, dup := seen[a.key()]; dup {
			out = append(out, fmt.Sprintf("%s: the exception has a row already, on line %d", at, first))
		}
		seen[a.key()] = a.line
	}
	for _, p := range sortedKeys(measured) {
		if !has[p] {
			out = append(out, fmt.Sprintf("the provider %s has a worst case and no ceiling", p))
		}
	}
	return out
}

// renderName is the file the size check writes a render to (the label with
// ",", "(" and ")" removed and every space made "_").
func renderName(provider, label string) string {
	s := strings.NewReplacer(",", "", "(", "", ")", "").Replace(provider + " " + label)
	return strings.ReplaceAll(s, " ", "_") + ".yaml"
}

func runRenders(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("first-boot-size renders", flag.ContinueOnError)
	flags.SetOutput(errw)
	rootFlag := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	provider := flags.String("provider", "", "the provider the renders are of")
	dir := flags.String("dir", "", "the folder the size check wrote the renders to")
	sizesFile := flags.String("sizes", "", "the lines <label> TAB <bytes> TAB <limit> (default: the standard input)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *provider == "" || *dir == "" {
		say(errw, "first-boot-size renders: -provider and -dir are required\n")
		return 2
	}
	root, ok := repoRoot(*rootFlag, errw)
	if !ok {
		return 2
	}
	text, err := os.ReadFile(filepath.Clean(filepath.Join(root, tablePath)))
	if err != nil {
		say(errw, "first-boot-size: %v\n", err)
		return 2
	}
	var sizes []byte
	if *sizesFile != "" {
		sizes, err = os.ReadFile(*sizesFile)
	} else {
		sizes, err = io.ReadAll(os.Stdin)
	}
	if err != nil {
		say(errw, "first-boot-size: the sizes: %v\n", err)
		return 2
	}
	names, err := filepath.Glob(filepath.Join(*dir, *provider+"_*_worst_case.yaml"))
	if err != nil {
		say(errw, "first-boot-size: %v\n", err)
		return 2
	}
	files := map[string][]byte{}
	for _, n := range names {
		b, err := os.ReadFile(filepath.Clean(n))
		if err != nil {
			say(errw, "first-boot-size: %v\n", err)
			return 2
		}
		files[filepath.Base(n)] = b
	}
	t, problems := parseTable(string(text))
	r := &report{out: out}
	for _, p := range problems {
		r.fail("table", tablePath, "%s", p)
	}
	judgeRenders(r, t, *provider, string(sizes), files)
	if r.findings > 0 {
		say(out, "first-boot-size: %d finding(s) in the renders of %s. %s.\n", r.findings, *provider, grow)
		return 1
	}
	say(out, "first-boot-size: every render of %s is plain and inside its ceiling\n", *provider)
	return 0
}

// judgeRenders holds the measured sizes of provider to the table, and every
// render (files, by base name) to plain.
func judgeRenders(r *report, t table, provider, sizes string, files map[string][]byte) {
	measured := map[string]bool{}
	for i, raw := range strings.Split(sizes, "\n") {
		line := strings.TrimRight(raw, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		at := fmt.Sprintf("sizes:%d", i+1)
		f := strings.Split(line, "\t")
		if len(f) != 3 {
			r.fail("ceiling", at, "a size line is <label> TAB <bytes> TAB <limit>, not %q", line)
			continue
		}
		label := f[0]
		n, errN := strconv.Atoi(f[1])
		limit, errL := strconv.Atoi(f[2])
		if errN != nil || errL != nil {
			r.fail("ceiling", at, "a size line is <label> TAB <bytes> TAB <limit>, not %q", line)
			continue
		}
		at = fmt.Sprintf("%s %q", provider, label)
		if measured[label] {
			r.fail("ceiling", at, "the surface is measured twice")
			continue
		}
		measured[label] = true
		name := renderName(provider, label)
		body, found := files[name]
		switch {
		case !found:
			r.fail("render", at, "no render %s beside the sizes", name)
		case len(body) == 0:
			r.fail("render", at, "the render %s is empty", name)
		case len(body) != n:
			r.fail("render", at, "the render %s has %d bytes, and the size check measured %d", name, len(body), n)
		}
		c, ok := t.find(provider, label)
		switch {
		case !ok:
			r.fail("ceiling", at, "%d bytes and no row in %s: a new surface gets a row at most %d bytes under its hard limit", n, tablePath, newMargin)
		case c.limit != limit:
			r.fail("ceiling", at, "the size check holds it to the limit %d, and its row (line %d) to %d", limit, c.line, c.limit)
		case n > c.bytes:
			r.fail("ceiling", at, "%d bytes, %d above its ceiling %d (line %d; hard limit %d): %s", n, n-c.bytes, c.bytes, c.line, c.limit, grow)
		default:
			say(r.out, "ok %s: %d bytes, ceiling %d (%d under it), hard limit %d (%d under it)\n", at, n, c.bytes, c.bytes-n, c.limit, c.limit-n)
		}
	}
	if len(measured) == 0 {
		r.fail("ceiling", provider, "no surface was measured")
	}
	for _, c := range t.ceilings {
		if c.provider == provider && !measured[c.label] {
			r.fail("ceiling", fmt.Sprintf("%s %q", provider, c.label), "the row (line %d) has a ceiling and the size check did not measure the surface", c.line)
		}
	}
	var names []string
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		label := ""
		for l := range measured {
			if renderName(provider, l) == name {
				label = l
			}
		}
		if label == "" {
			r.fail("render", name, "a render the size check did not measure")
		}
		for _, f := range plainFindings(string(files[name]), t.allows) {
			r.fail(f.rule, fmt.Sprintf("%s:%d", name, f.line), "%s", f.text)
		}
	}
}

type finding struct {
	rule string
	line int
	text string
}

// entry is one write_files entry: its path, its encoding and its content, as
// written. contentRaw is the value on the key line (a block indicator such as
// "|" included); contentSpans is a content that goes on under its key line.
type entry struct {
	line                         int
	path, encoding               string
	content, contentRaw, lastKey string
	hasEncoding, contentSpans    bool
}

// oneLine: the content is a plain scalar on its key line.
func (e entry) oneLine() bool {
	return e.content != "" && !e.contentSpans && !strings.ContainsAny(e.contentRaw[:1], "|>&*!")
}

// plainFindings: every write_files entry with an encoding, and every command
// that decodes, the exceptions aside. An entry an allow-encoding row covers
// carries its content on one line, and the entries one row covers carry at
// most the row's bytes in this render.
func plainFindings(text string, allows []allow) []finding {
	var out []finding
	lines := strings.Split(text, "\n")
	carried := make([]int, len(allows))
	first := make([]int, len(allows))
	for _, e := range writeFiles(lines, &out) {
		enc := strings.ToLower(e.encoding)
		if !e.hasEncoding || enc == "text/plain" {
			continue
		}
		row := -1
		for i, a := range allows {
			if a.covers(enc, e.path) {
				row = i
				break
			}
		}
		switch {
		case row < 0:
			out = append(out, finding{"plain", e.line, fmt.Sprintf("the write_files entry %q has the encoding %q: first boot is written plain (no encoding, or text/plain); move the content out, never pack it", e.path, e.encoding)})
		case !e.oneLine():
			out = append(out, finding{"plain", e.line, fmt.Sprintf("the write_files entry %q has the encoding %q and its content is not one line: the exception of line %d covers a content on its key line only", e.path, e.encoding, allows[row].line)})
		default:
			if carried[row] == 0 {
				first[row] = e.line
			}
			carried[row] += len(e.content)
		}
	}
	for i, a := range allows {
		if carried[i] > a.cap && a.cap >= 0 {
			out = append(out, finding{"plain", first[i], fmt.Sprintf("the entries the exception of line %d covers (%s %s) carry %d bytes of content in this render, above its %d: first boot is written plain; move the content out, never pack it", a.line, a.value, a.scope, carried[i], a.cap)})
		}
	}
	for i, raw := range lines {
		line := raw
		for _, a := range allows {
			if a.kind == "allow-decoder" {
				line = strings.ReplaceAll(line, a.value, "")
			}
		}
		for _, rx := range decoders {
			if m := rx.FindString(line); m != "" {
				out = append(out, finding{"decoder", i + 1, fmt.Sprintf("the command %q decodes data carried in the user data: first boot is written plain; move the content out, never pack it", strings.TrimSpace(m))})
				break
			}
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].line < out[b].line })
	return out
}

// writeFiles reads the entries of the top-level key write_files.
func writeFiles(lines []string, out *[]finding) []entry {
	start := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "write_files:") {
			rest := strings.TrimSpace(strings.TrimPrefix(l, "write_files:"))
			if rest != "" && !strings.HasPrefix(rest, "#") {
				*out = append(*out, finding{"plain", i + 1, "write_files is not a block list; the guard reads only a block list"})
				return nil
			}
			start = i + 1
			break
		}
	}
	if start < 0 {
		return nil
	}
	var entries []entry
	itemIndent, keyCol := -1, -1
	for i := start; i < len(lines); i++ {
		l := strings.TrimRight(lines[i], "\r")
		trimmed := strings.TrimLeft(l, " ")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(l) - len(trimmed)
		if indent == 0 && !strings.HasPrefix(trimmed, "-") {
			break
		}
		if itemIndent < 0 && strings.HasPrefix(trimmed, "-") {
			itemIndent = indent
		}
		if indent == itemIndent && (trimmed == "-" || strings.HasPrefix(trimmed, "- ")) {
			rest := strings.TrimLeft(strings.TrimPrefix(trimmed, "-"), " ")
			e := entry{line: i + 1}
			keyCol = -1
			if rest != "" {
				keyCol = len(l) - len(rest)
			}
			if strings.HasPrefix(rest, "{") {
				if m := reFlowEnc.FindStringSubmatch(rest); m != nil {
					e.encoding, e.hasEncoding = unquote(m[1]), true
				}
				if m := reFlowPath.FindStringSubmatch(rest); m != nil {
					e.path = unquote(m[1])
				}
				if m := reFlowBody.FindStringSubmatch(rest); m != nil {
					e.content, e.contentRaw = unquote(m[1]), strings.TrimSpace(m[1])
					// A flow entry not closed on its line goes on under it.
					e.contentSpans = !strings.HasSuffix(unquote(rest), "}")
				}
			} else {
				readKey(&e, rest, i+1)
			}
			entries = append(entries, e)
			continue
		}
		if len(entries) == 0 {
			continue
		}
		if keyCol < 0 && indent > itemIndent {
			keyCol = indent
		}
		last := &entries[len(entries)-1]
		if indent == keyCol {
			readKey(last, trimmed, i+1)
		} else if keyCol >= 0 && indent > keyCol && last.lastKey == "content" {
			last.contentSpans = true
		}
	}
	return entries
}

func readKey(e *entry, text string, line int) {
	m := reKey.FindStringSubmatch(text)
	if m == nil {
		e.lastKey = ""
		return
	}
	e.lastKey = m[1]
	switch m[1] {
	case "path":
		e.path = unquote(m[2])
	case "encoding":
		e.encoding, e.hasEncoding = unquote(m[2]), true
		e.line = line
	case "content":
		e.content, e.contentRaw = unquote(m[2]), strings.TrimSpace(m[2])
	}
}

// unquote drops a trailing comment and the quotes of a scalar.
func unquote(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') {
		if end := strings.IndexByte(v[1:], v[0]); end >= 0 {
			return v[1 : end+1]
		}
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}

func runRatchet(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("first-boot-size ratchet", flag.ContinueOnError)
	flags.SetOutput(errw)
	rootFlag := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	base := flags.String("base", "", "the commit the change is made on (the tip of the base branch)")
	head := flags.String("head", "", "the commit of the change")
	bodyFile := flags.String("body-file", "", "the body of the pull request")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *base == "" || *head == "" || *bodyFile == "" {
		say(errw, "first-boot-size ratchet: -base, -head and -body-file are required\n")
		return 2
	}
	root, ok := repoRoot(*rootFlag, errw)
	if !ok {
		return 2
	}
	body, err := os.ReadFile(*bodyFile)
	if err != nil {
		say(errw, "first-boot-size: the body: %v\n", err)
		return 2
	}
	mb, err := git(root, "merge-base", *base, *head)
	if err != nil {
		say(errw, "first-boot-size: %v\n", err)
		return 2
	}
	mb = strings.TrimSpace(mb)
	baseText, baseExists, err := showIfExists(root, mb, tablePath)
	if err != nil {
		say(errw, "first-boot-size: %v\n", err)
		return 2
	}
	headText, _, err := showIfExists(root, *head, tablePath)
	if err != nil {
		say(errw, "first-boot-size: %v\n", err)
		return 2
	}
	baseTable, baseProblems := parseTable(baseText)
	if len(baseProblems) > 0 {
		say(errw, "first-boot-size: the table of the merge base %s: %s\n", mb, strings.Join(baseProblems, "; "))
		return 2
	}
	headTable, problems := parseTable(headText)
	measured, err := headWorstCases(root, *head, headTable)
	if err != nil {
		say(errw, "first-boot-size: %v\n", err)
		return 2
	}
	r := &report{out: out}
	for _, p := range append(problems, validate(headTable, measured)...) {
		r.fail("table", *head+":"+tablePath, "%s", p)
	}
	if !baseExists {
		say(out, "first-boot-size: the merge base %s has no %s: the change brings the table, and only its validity holds\n", mb, tablePath)
	}
	losses := loosenings(baseTable, headTable, baseExists)
	if len(losses) > 0 {
		problems, err := decision(string(body), func(num string) ([][]string, error) { return adrRecords(root, *base, num) })
		if err != nil {
			say(errw, "first-boot-size: %v\n", err)
			return 2
		}
		if len(problems) > 0 {
			for _, l := range losses {
				r.fail("ratchet", tablePath, "%s", l)
			}
			for _, p := range problems {
				r.fail("ratchet", "the body", "%s", p)
			}
		} else {
			say(out, "first-boot-size: %d loosening(s) of the table, made under the decision record the body names: %s\n", len(losses), strings.Join(losses, "; "))
		}
	}
	if r.findings > 0 {
		say(out, "first-boot-size: %d finding(s). The table of ceilings may only fall: a ceiling is lowered when content leaves first boot and is never raised; a raise names an accepted decision record that unfreezes %s.\n", r.findings, unfreezeID)
		return 1
	}
	say(out, "first-boot-size: no ceiling of %s is above the merge base %s\n", *head, mb)
	return 0
}

// headWorstCases is measuredProviders at the commit head, for the providers of
// its table: a pack whose worst case is the data file enters as a pack whose
// worst case is a script does, its new rows held to the new-surface margin.
func headWorstCases(root, head string, t table) (map[string]refusals, error) {
	out := map[string]refusals{}
	for _, c := range t.ceilings {
		dir := providersDir + "/" + c.provider + "/"
		text, found, err := showIfExists(root, head, dir+worstCaseJSON)
		if err != nil {
			return nil, err
		}
		if found {
			if out[c.provider], err = packRefusals([]byte(text)); err != nil {
				return nil, fmt.Errorf("%s:%s%s: %w", head, dir, worstCaseJSON, err)
			}
			continue
		}
		if _, found, err = showIfExists(root, head, dir+worstCase); err != nil {
			return nil, err
		} else if found {
			out[c.provider] = refusals{}
		}
	}
	return out, nil
}

// loosenings: every way the head table lets first boot carry more than the base
// table; none when the base has no table.
func loosenings(base, head table, baseExists bool) []string {
	if !baseExists {
		return nil
	}
	var out []string
	inBase := map[string]bool{}
	for _, b := range base.ceilings {
		inBase[b.key()] = true
		h, ok := head.find(b.provider, b.label)
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("the surface %s %q is removed (its ceiling %d stands)", b.provider, b.label, b.bytes))
			continue
		case h.bytes > b.bytes:
			out = append(out, fmt.Sprintf("the ceiling of %s %q is raised from %d to %d", b.provider, b.label, b.bytes, h.bytes))
		}
		if h.limit > b.limit {
			out = append(out, fmt.Sprintf("the hard limit of %s %q is raised from %d to %d", b.provider, b.label, b.limit, h.limit))
		}
	}
	for _, h := range head.ceilings {
		if !inBase[h.key()] && h.bytes > h.limit-newMargin {
			out = append(out, fmt.Sprintf("the new surface %s %q enters at %d, above %d (its hard limit %d less %d)", h.provider, h.label, h.bytes, h.limit-newMargin, h.limit, newMargin))
		}
	}
	decoders := map[string]bool{}
	for _, a := range base.allows {
		if a.kind == "allow-decoder" {
			decoders[a.key()] = true
		}
	}
	for _, a := range head.allows {
		if a.kind == "allow-decoder" && !decoders[a.key()] {
			out = append(out, fmt.Sprintf("a new exception %s %q is added", a.kind, a.value))
		}
	}
	return append(out, encodingLoosenings(base.allows, head.allows)...)
}

// exceptions is what the allow-encoding rows of one encoding let through.
type exceptions struct {
	rows, capped, bytes int
	globs, prefixes     map[string]bool
}

func readExceptions(rows []allow) map[string]*exceptions {
	m := map[string]*exceptions{}
	for _, a := range rows {
		if a.kind != "allow-encoding" {
			continue
		}
		s := m[a.value]
		if s == nil {
			s = &exceptions{globs: map[string]bool{}, prefixes: map[string]bool{}}
			m[a.value] = s
		}
		s.rows++
		if a.cap < 0 {
			s.prefixes[a.scope] = true
			continue
		}
		s.capped++
		s.bytes += a.cap
		for _, g := range a.globs {
			s.globs[g] = true
		}
	}
	return m
}

// encodingLoosenings compares the allow-encoding rows one encoding at a time.
// More rows is a new exception. Against bounded base rows, more bytes per
// render or a path glob the base does not name lets more through. Base rows of
// the earlier shape (a path prefix, no byte cap) give way to bounded rows
// without a decision, once, so long as the rows are not more: a bounded row
// lets through less than a prefix with no cap.
func encodingLoosenings(base, head []allow) []string {
	b, h := readExceptions(base), readExceptions(head)
	var out []string
	for _, enc := range sortedKeys(h) {
		hs, bs := h[enc], b[enc]
		if bs == nil {
			bs = &exceptions{globs: map[string]bool{}, prefixes: map[string]bool{}}
		}
		if hs.rows > bs.rows {
			out = append(out, fmt.Sprintf("a new exception allow-encoding %q is added (%d rows, the base has %d)", enc, hs.rows, bs.rows))
		}
		for _, p := range sortedKeys(hs.prefixes) {
			if !bs.prefixes[p] {
				out = append(out, fmt.Sprintf("the exception allow-encoding %q names the path prefix %q with no byte cap", enc, p))
			}
		}
		if bs.capped == 0 {
			continue
		}
		if hs.bytes > bs.bytes {
			out = append(out, fmt.Sprintf("the exceptions allow-encoding %q let %d bytes per render through, the base %d", enc, hs.bytes, bs.bytes))
		}
		for _, g := range sortedKeys(hs.globs) {
			if !bs.globs[g] {
				out = append(out, fmt.Sprintf("the exception allow-encoding %q names the path %q, which the base does not", enc, g))
			}
		}
	}
	return out
}

// decision is rule 2 of scripts/check-frozen-paths.py for the entry
// first-boot-size: the body names decision records (Decision: ADR-NNNN), each
// has a file docs/adr/NNNN-*.md on the base holding "Status: Accepted", and one
// of them holds "Unfreezes: first-boot-size". adr gives the lines of every file
// of a number, one list per file. One line per failure.
func decision(body string, adr func(num string) ([][]string, error)) ([]string, error) {
	seen := map[string]bool{}
	var cited []string
	for _, m := range reDecision.FindAllStringSubmatch(body, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			cited = append(cited, m[1])
		}
	}
	sort.Strings(cited)
	if len(cited) == 0 {
		return []string{fmt.Sprintf("the body must carry a line 'Decision: ADR-NNNN' naming an accepted decision record that holds the line 'Unfreezes: %s'", unfreezeID)}, nil
	}
	var out []string
	var accepted [][]string
	for _, d := range cited {
		texts, err := adr(d[4:])
		if err != nil {
			return nil, err
		}
		if len(texts) == 0 {
			out = append(out, fmt.Sprintf("%s names no file %s/%s-*.md on the base", d, adrDir, d[4:]))
			continue
		}
		good := 0
		for _, lines := range texts {
			if holds(lines, "Status: Accepted") {
				accepted = append(accepted, lines)
				good++
			}
		}
		if good == 0 {
			out = append(out, fmt.Sprintf("decision record %s does not hold the line 'Status: Accepted'", d))
		}
	}
	unfrozen := false
	for _, lines := range accepted {
		if holds(lines, "Unfreezes: "+unfreezeID) {
			unfrozen = true
		}
	}
	if !unfrozen {
		out = append(out, fmt.Sprintf("no accepted decision record named in the body holds the line 'Unfreezes: %s'", unfreezeID))
	}
	return out, nil
}

func holds(lines []string, want string) bool { return decisionrecord.Holds(lines, want) }

// adrRecords: the lines (each with its trailing space removed) of every file
// docs/adr/<num>-*.md at rev, read by the shared reader of decision records.
func adrRecords(root, rev, num string) ([][]string, error) {
	records, err := decisionrecord.At(root, rev, num)
	if err != nil {
		return nil, err
	}
	var out [][]string
	for _, r := range records {
		out = append(out, r.Lines)
	}
	return out, nil
}

// showIfExists is the file p at rev, and whether rev has it.
func showIfExists(root, rev, p string) (string, bool, error) {
	list, err := git(root, "ls-tree", "--name-only", rev, "--", p)
	if err != nil {
		return "", false, err
	}
	if strings.TrimSpace(list) == "" {
		return "", false, nil
	}
	text, err := git(root, "show", rev+":"+p)
	return text, err == nil, err
}

func git(root string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(b), nil
}

func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

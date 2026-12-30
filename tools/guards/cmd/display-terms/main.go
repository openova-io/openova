// Command display-terms writes the table of display terms that the API and the
// console share: the casing a word of a cloud takes in a name built from a slug
// (a job name of the API, an install tile of the console's treemap), declared by
// the provider pack that owns the word in spec.displayTerms of its pack.yaml.
//
// Input: every infra/providers/<pack>/pack.yaml. The map is written in flow form on
// one line under spec, `  displayTerms: {word: Term, other: OTHER}`: a word is
// lower-case letters and digits, a term letters and digits. The table is the union
// of every pack's terms, sorted by word. It writes two files:
//
//	products/catalyst/bootstrap/api/internal/jobs/displayterms.generated.go
//	products/catalyst/bootstrap/ui/src/shared/constants/displayTerms.generated.ts
//
// Run it through the generator of the job "regenerate and prove no diff":
//
//	sh tools/guards/cmd/kit-rings/write.sh           write the tables
//	sh tools/guards/cmd/kit-rings/write.sh --check   write nothing; exit 1 when a committed table differs
//
// Exit codes: 0 written or in sync; 1 --check found a committed table stale; 2 an
// input is wrong: a pack.yaml cannot be read, its displayTerms is not one flow-form
// line of words and terms, or two packs give one word different terms.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	packsDir = "infra/providers"
	goPath   = "products/catalyst/bootstrap/api/internal/jobs/displayterms.generated.go"
	tsPath   = "products/catalyst/bootstrap/ui/src/shared/constants/displayTerms.generated.ts"
	command  = "sh tools/guards/cmd/kit-rings/write.sh"
)

var (
	// anyKey finds the key at any indent, so a block-form map is an error
	// rather than a silently empty table.
	anyKey   = regexp.MustCompile(`^\s*displayTerms\s*:`)
	flowLine = regexp.MustCompile(`^  displayTerms:\s*\{(.*)\}\s*$`)
	word     = regexp.MustCompile(`^[a-z0-9]+$`)
	term     = regexp.MustCompile(`^[A-Za-z0-9]+$`)
)

// packTerms reads the displayTerms of one pack.yaml text.
func packTerms(text string) (map[string]string, error) {
	out := map[string]string{}
	seen := false
	for _, ln := range strings.Split(text, "\n") {
		if !anyKey.MatchString(ln) {
			continue
		}
		if seen {
			return nil, errors.New("displayTerms appears twice")
		}
		seen = true
		m := flowLine.FindStringSubmatch(ln)
		if m == nil {
			return nil, errors.New("displayTerms must be one flow-form line under spec: `  displayTerms: {word: Term}`")
		}
		for _, entry := range strings.Split(m[1], ",") {
			if strings.TrimSpace(entry) == "" {
				continue
			}
			k, v, ok := strings.Cut(entry, ":")
			k, v = strings.TrimSpace(k), strings.TrimSpace(v)
			if !ok || !word.MatchString(k) || !term.MatchString(v) {
				return nil, fmt.Errorf("displayTerms entry %q is not `word: Term` (word: lower-case letters and digits; Term: letters and digits)", strings.TrimSpace(entry))
			}
			if _, dup := out[k]; dup {
				return nil, fmt.Errorf("displayTerms gives %q twice", k)
			}
			out[k] = v
		}
	}
	return out, nil
}

// collect returns the union of every pack's terms and the input errors.
func collect(root string) (map[string]string, []string) {
	files, err := filepath.Glob(filepath.Join(root, packsDir, "*", "pack.yaml"))
	if err != nil {
		return nil, []string{err.Error()}
	}
	sort.Strings(files)
	terms := map[string]string{}
	owner := map[string]string{}
	var errs []string
	for _, f := range files {
		pack := filepath.Base(filepath.Dir(f))
		b, err := os.ReadFile(f) // #nosec G304 -- a pack.yaml of the repository
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		got, err := packTerms(string(b))
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s/%s/pack.yaml: %v", packsDir, pack, err))
			continue
		}
		for k, v := range got {
			if old, ok := terms[k]; ok && old != v {
				errs = append(errs, fmt.Sprintf("%s/%s/pack.yaml: displayTerms gives %q the term %q, but pack %s gives %q", packsDir, pack, k, v, owner[k], old))
				continue
			}
			terms[k], owner[k] = v, pack
		}
	}
	sort.Strings(errs)
	return terms, errs
}

// render returns the Go table and the TypeScript table.
func render(terms map[string]string) (string, string, error) {
	keys := make([]string, 0, len(terms))
	for k := range terms {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var g, t strings.Builder
	g.WriteString(goHead)
	t.WriteString(tsHead)
	for _, k := range keys {
		fmt.Fprintf(&g, "\t%s: %s,\n", strconv.Quote(k), strconv.Quote(terms[k]))
		fmt.Fprintf(&t, "  %s: %s,\n", strconv.Quote(k), strconv.Quote(terms[k]))
	}
	g.WriteString("}\n")
	t.WriteString("}\n")
	src, err := format.Source([]byte(g.String()))
	if err != nil {
		return "", "", err
	}
	return string(src), t.String(), nil
}

func run(args []string, root string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("display-terms", flag.ContinueOnError)
	fs.SetOutput(stderr)
	check := fs.Bool("check", false, "write nothing; exit 1 when a committed table differs")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	terms, errs := collect(root)
	if len(errs) > 0 {
		for _, e := range errs {
			_, _ = fmt.Fprintln(stderr, "display-terms: "+e)
		}
		return 2
	}
	goText, tsText, err := render(terms)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "display-terms: "+err.Error())
		return 2
	}
	code := 0
	for _, out := range []struct{ path, text string }{{goPath, goText}, {tsPath, tsText}} {
		target := filepath.Join(root, out.path)
		if *check {
			old, err := os.ReadFile(target) // #nosec G304 -- the committed table
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				_, _ = fmt.Fprintln(stderr, "display-terms: "+err.Error())
				return 2
			}
			if !bytes.Equal(old, []byte(out.text)) {
				_, _ = fmt.Fprintf(stderr, "display-terms: %s is stale; run %s and commit the result\n", out.path, command)
				code = 1
				continue
			}
			_, _ = fmt.Fprintf(stdout, "display-terms: %s is in sync\n", out.path)
			continue
		}
		err := os.WriteFile(target, []byte(out.text), 0o644) // #nosec G306 -- a committed file of the repository
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "display-terms: "+err.Error())
			return 2
		}
		_, _ = fmt.Fprintf(stdout, "display-terms: wrote %s\n", out.path)
	}
	return code
}

// repoRoot is the repository root: two folders above tools/guards, where go run starts.
func repoRoot() string {
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}

func main() {
	os.Exit(run(os.Args[1:], repoRoot(), os.Stdout, os.Stderr))
}

const goHead = `// Code generated by ` + command + ` (tools/guards/cmd/display-terms); DO NOT EDIT.
//
// From spec.displayTerms of every infra/providers/*/pack.yaml: the casing a word of
// a cloud takes in a name built from a slug. The console reads the same table from
// products/catalyst/bootstrap/ui/src/shared/constants/displayTerms.generated.ts.

package jobs

// displayTerms maps a lower-case slug token onto the casing the provider pack
// that owns the word declares for it.
var displayTerms = map[string]string{
`

const tsHead = `// AUTO-GENERATED — do not edit by hand.
//
// Generated by ` + command + ` (tools/guards/cmd/display-terms) from
// spec.displayTerms of every infra/providers/*/pack.yaml: the casing a word of a cloud takes
// in a name built from a slug. The API reads the same table from
// products/catalyst/bootstrap/api/internal/jobs/displayterms.generated.go.

/** The casing the provider pack that owns a lower-case slug token declares for it. */
export const DISPLAY_TERMS: Readonly<Record<string, string>> = {
`

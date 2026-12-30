// Command registry-asks keeps a check from making a registry fetch an image.
//
// The parent registry of the platform holds pull-through projects: a read of a
// manifest below one makes the registry fetch the whole image by itself, some
// minutes later. A check that asks there about images nobody installs through
// it fills the disk of the registry's node. So a check asks the registry an
// image is published on, by HEAD of the manifest, through one helper:
//
//	core/controllers/pkg/imageorigin                  Go
//	tests/acceptance/sovereign/internal/imageorigin   its copy: that module has the standard library alone
//	scripts/lib/image-origin.sh                       shell
//
// Every file with a line that talks to a registry about an image is one line of
// register.tsv beside this file: class, number of such lines, path, what it
// does. The classes:
//
//	check    asks whether an image exists, through the helper
//	helper   the helper itself
//	copy     brings what a release carries to the parent registry, or reads that copy back
//	origin   builds, publishes, signs or reads at the registry an artifact is published on
//	release  reads the document of a release, a small artifact of a project that fetches nothing
//	own      talks to the registry of an installation
//	node     prepares a machine: what it reads, the machine runs
//	text     names such a call and makes none
//
// The guard fails on:
//
//	unlisted  a file with such a line and no line in the register
//	count     another number of such lines than the register says: read the new
//	          one, then set the number
//	stale     a line of the register whose file has none, or a line that cannot be read
//	helper    a check in Go or shell that does not use the helper
//	parent    a file of any class but copy and helper names the parent registry
//	          on such a line
//	copies    the two copies of the Go helper differ
//	name      the constant ParentRegistry is not in core/controllers/pkg/fluxsource/fluxsource.go,
//	          where the guard and the helpers read the name of the parent registry
//
// Comments, documentation and tests are not read: a test asks a registry it
// starts itself. The guard reads lines, not programs: a call put together from
// parts that no line shows is not seen. The helper refuses it at run time when
// it goes through the helper; otherwise a reader has to.
//
// Usage, from tools/guards:
//
//	go run ./cmd/registry-asks [-root R] [-list]   exit 1 on a finding, 2 when a file cannot be read
package main

import (
	"bytes"
	_ "embed"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

//go:embed register.tsv
var register string

const (
	parentAt   = "core/controllers/pkg/fluxsource/fluxsource.go" // names the parent registry
	helperGo   = "core/controllers/pkg/imageorigin/imageorigin.go"
	helperCopy = "tests/acceptance/sovereign/internal/imageorigin/imageorigin.go"
	helperSh   = "scripts/lib/image-origin.sh"
	importGo   = `/imageorigin"`
	registerAt = "tools/guards/cmd/registry-asks/register.tsv"
)

var classes = map[string]bool{
	"check": true, "helper": true, "copy": true, "origin": true,
	"release": true, "own": true, "node": true, "text": true,
}

// parentLine is the line of parentAt with the host of the parent registry;
// scripts/lib/image-origin.sh reads the same line.
var parentLine = regexp.MustCompile(`(?m)^const ParentRegistry = "([^"]+)"$`)

// call is a line that talks to a registry about an image. The address of an ask
// is /v2/<name>/(manifests|blobs)/<reference>. Where a line holds only its end,
// that end is a string of its own ("/manifests/" + ref), or it stands between a
// variable and a reference ($u/manifests/$tag). A folder named manifests in a
// path (tools/guards/manifests/a.json, $ROOT/manifests/a.yaml) is no ask.
var call = regexp.MustCompile(strings.Join([]string{
	`/v2/[^ ]*(manifests|blobs)`,
	"[\"'`]/(manifests|blobs)/",
	`([$%][A-Za-z0-9_]+|[})])/(manifests|blobs)/(["'$%{<]|sha256:|latest\b|v?[0-9])`,
	`\bskopeo\b[^|;]*[ "](copy|inspect|list-tags|sync)\b`,
	`\b(crane|oras) +[a-z]+ +["'$a-z]`,
	`\b(docker|podman|nerdctl) +(buildx +imagetools|manifest)\b`,
	`\b(docker|podman|nerdctl|crictl|images) +pull\b`,
	`\bhelm +(pull|push|show)\b[^|]*oci:`,
	`"(pull|push|show)", *"(chart|values|all|oci)`,
	`\bcosign +(sign|verify|attest|copy)\b`,
	`Command(Context)?\([^)]*"(skopeo|crane|oras|cosign)"`,
}, "|"))

// skipped are the files that are no program of this repository, or a test.
var skipped = regexp.MustCompile(`(^|/)(docs|testdata|fixtures|node_modules)/|^tests/(hermetic|registry-drain)/|^scripts/tests/|/chart/tests/|_test\.go$|\.(md|tgz|svg|png|snap)$|^tools/guards/cmd/registry-asks/`)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

type report struct {
	out      io.Writer
	findings int
}

func (r *report) fail(rule, at, format string, args ...any) {
	r.findings++
	say(r.out, "FAIL %s %s: %s\n", rule, at, fmt.Sprintf(format, args...))
}

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("registry-asks", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	list := flags.Bool("list", false, "print every line found, with its class")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			say(errw, "registry-asks: cannot find the repository root: %v\n", err)
			return 2
		}
		*root = strings.TrimSpace(string(top))
	}
	names, err := exec.Command("git", "-C", *root, "ls-files", "-z", "--cached", "--others", "--exclude-standard").Output() // #nosec G204 -- git with the root given
	if err != nil {
		say(errw, "registry-asks: cannot list the files of %s: %v\n", *root, err)
		return 2
	}
	r := &report{out: out}
	n, err := judge(r, os.DirFS(*root), strings.Split(strings.TrimRight(string(names), "\x00"), "\x00"), register, *list)
	if err != nil {
		say(errw, "registry-asks: %v\n", err)
		return 2
	}
	if r.findings > 0 {
		say(out, "registry-asks: %d finding(s). A check asks an image through %s or %s; every other place that talks to a registry is a line of %s.\n", r.findings, path.Dir(helperGo), helperSh, registerAt)
		return 1
	}
	say(out, "registry-asks: %d files talk to a registry about an image, each listed; every check uses the helper\n", n)
	return 0
}

type entry struct {
	class, what string
	count       int
}

// readRegister reads class, count, path and text, separated by tabs.
func readRegister(r *report, text string) map[string]entry {
	out := map[string]entry{}
	for i, l := range strings.Split(text, "\n") {
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		at := fmt.Sprintf("%s:%d", registerAt, i+1)
		f := strings.Split(l, "\t")
		if len(f) != 4 || !classes[f[0]] || f[3] == "" {
			r.fail("stale", at, "not <class><tab><number><tab><path><tab><what it does> with a known class")
			continue
		}
		n, err := strconv.Atoi(f[1])
		if err != nil || n < 1 {
			r.fail("stale", at, "the number %q is not a number above 0", f[1])
			continue
		}
		if _, twice := out[f[2]]; twice {
			r.fail("stale", at, "%s is listed twice", f[2])
			continue
		}
		out[f[2]] = entry{class: f[0], count: n, what: f[3]}
	}
	return out
}

type hit struct {
	line int
	text string
}

// hits returns the lines of a file that talk to a registry, comments left out.
func hits(name string, b []byte) []hit {
	if bytes.IndexByte(b, 0) >= 0 {
		return nil
	}
	var out []hit
	for i, l := range strings.Split(string(b), "\n") {
		t := strings.TrimSpace(l)
		if comment(name, t) || !call.MatchString(t) {
			continue
		}
		out = append(out, hit{i + 1, t})
	}
	return out
}

func comment(name, t string) bool {
	switch path.Ext(name) {
	case ".go", ".ts", ".tsx", ".js", ".mjs", ".svelte", ".astro":
		return strings.HasPrefix(t, "//") || strings.HasPrefix(t, "* ") || strings.HasPrefix(t, "/*")
	}
	return strings.HasPrefix(t, "#") || strings.HasPrefix(t, "{{/*") || strings.HasPrefix(t, "//")
}

// judge returns the number of files that talk to a registry.
func judge(r *report, tree fs.FS, names []string, text string, list bool) (int, error) {
	listed := readRegister(r, text)
	src, err := fs.ReadFile(tree, parentAt)
	if err != nil {
		return 0, err
	}
	parent := ""
	if m := parentLine.FindSubmatch(src); m != nil {
		parent = string(m[1])
	} else {
		r.fail("name", parentAt, "no line const ParentRegistry = \"<host>\"")
	}
	seen := map[string]bool{}
	sort.Strings(names)
	for _, name := range names {
		if name == "" || skipped.MatchString(name) || seen[name] {
			continue
		}
		if st, err := fs.Stat(tree, name); err != nil || !st.Mode().IsRegular() {
			continue // removed in the working tree, a link, a submodule
		}
		b, err := fs.ReadFile(tree, name)
		if err != nil {
			return 0, err
		}
		found := hits(name, b)
		if len(found) == 0 {
			continue
		}
		seen[name] = true
		e, ok := listed[name]
		if list {
			for _, h := range found {
				say(r.out, "%s\t%s:%d\t%s\n", e.class, name, h.line, h.text)
			}
		}
		if !ok {
			r.fail("unlisted", fmt.Sprintf("%s:%d", name, found[0].line), "this line talks to a registry about an image: %s", found[0].text)
			continue
		}
		judgeFile(r, parent, name, string(b), e, found)
	}
	for name := range listed {
		if !seen[name] {
			r.fail("stale", registerAt, "%s has no line that talks to a registry", name)
		}
	}
	a, err := fs.ReadFile(tree, helperGo)
	if err != nil {
		return 0, err
	}
	c, err := fs.ReadFile(tree, helperCopy)
	if err != nil {
		return 0, err
	}
	if !bytes.Equal(a, c) {
		r.fail("copies", helperCopy, "it is not the same as %s: copy that file over it", helperGo)
	}
	return len(seen), nil
}

func judgeFile(r *report, parent, name, text string, e entry, found []hit) {
	if len(found) != e.count {
		var at []string
		for _, h := range found {
			at = append(at, strconv.Itoa(h.line))
		}
		r.fail("count", name, "%d lines talk to a registry (%s), the register says %d", len(found), strings.Join(at, ", "), e.count)
	}
	if e.class == "check" {
		switch path.Ext(name) {
		case ".go":
			if !strings.Contains(text, importGo) {
				r.fail("helper", name, "a check that does not import %s", path.Dir(helperGo))
			}
		case ".sh":
			if !sources(text) {
				r.fail("helper", name, "a check that does not source %s", helperSh)
			}
		default:
			r.fail("helper", name, "a check is Go or shell, where the helper is")
		}
	}
	if parent == "" || e.class == "copy" || e.class == "helper" {
		return
	}
	for _, h := range found {
		if strings.Contains(h.text, parent) {
			r.fail("parent", fmt.Sprintf("%s:%d", name, h.line), "class %s names the parent registry: %s", e.class, h.text)
		}
	}
}

var sourceLine = regexp.MustCompile(`(?m)^\s*(\.|source)\s+\S*lib/image-origin\.sh"?\s*$`)

func sources(text string) bool { return sourceLine.MatchString(text) }

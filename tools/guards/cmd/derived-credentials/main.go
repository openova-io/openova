// Command derived-credentials is secret guard G4: no new credential derived
// with sha256sum in an own chart template. A credential computed from public
// inputs can be computed by anyone.
//
// The rule looks at where the result of a sum GOES, not at the words around it.
// It parses every template of the own charts under platform/ and products/,
// and follows each sum through variables, dicts, lists, set, printf, toJson
// and fromJson, and named templates, to the YAML keys it is printed under:
//
//   - harmless: a name (name, secretName, claimName, secretProviderClass and
//     the other keys of nameKeys), a label, a selector, an annotation, a
//     checksum/ key, a YAML comment;
//   - a finding: data, stringData, binaryData, args, command, the content of a
//     block scalar (a file or a script), the values of a HelmRelease, a key
//     that names a credential, an annotation whose key ends in a credential
//     word or whose value is a block text;
//   - every other place (an environment value, a key this list does not know, an
//     annotation whose key the template prints, a template no file of the tree
//     includes) is a finding too: the text does not say what reads it. The
//     allow-list with the reason in the commit is the way out.
//
// What the text cannot decide keeps the older rule of nearness, a finding when
// the line or one of the four above it holds secret, password, token, seed or
// salt: a sum computed by a shell inside a script, and a place without a
// known key in a file that holds no object. A file that does not parse has a
// finding for each of its sums.
//
// It does not see a script that reads the name of an object and uses it as a
// password, a name on the allow-list that is also used as a password, or a
// password that derivePassword or htpasswd computes from guessable input.
//
// Allow-list: scripts/secret-guard-baselines/check-no-derived-credentials.txt,
// one path:count line per file. A credential is never added to it. The one
// reason for a new line is a name made of public words that a container or a
// ConfigMap also reads; the commit says so.
//
// Usage: derived-credentials -root <repository> [--self-test | --count <path> | --list <path>]
//
// Exit codes: 0 pass, 1 a finding above the allow-list or a failed self-test,
// 2 a usage or setup error.
package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	guard    = "no-derived-credentials"
	title    = "G4: no new credential derived by sha256sum in an own chart template"
	baseline = "scripts/secret-guard-baselines/check-no-derived-credentials.txt"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	root := "."
	if len(args) >= 2 && args[0] == "-root" {
		root, args = args[1], args[2:]
	}
	if len(args) == 1 && args[0] == "--self-test" {
		return selfTest(stdout)
	}
	list := len(args) == 2 && (args[0] == "--count" || args[0] == "--list")
	if len(args) > 0 && !list {
		say(stderr, "unknown arguments: %s", strings.Join(args, " "))
		return 2
	}
	files, err := readTree(root)
	if err != nil {
		say(stderr, "ERROR %s: %v", guard, err)
		return 2
	}
	if list {
		found := selectPath(findings(files), args[1])
		if args[0] == "--count" {
			say(stdout, "%d", total(found))
			return 0
		}
		for _, p := range sorted(found) {
			say(stdout, "%s:%d", p, len(found[p]))
		}
		return 0
	}
	code, err := check(files, stdout)
	if err != nil {
		say(stderr, "ERROR %s: %v", guard, err)
		return 2
	}
	return code
}

func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format+"\n", args...)
}

// readTree returns the tracked files the guard reads, by path from the root.
func readTree(root string) (map[string]string, error) {
	cmd := exec.Command("git", "-C", root, "ls-files", "-z")
	// A GIT_* variable of the caller would point git at another repository.
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files failed in %s: %w", root, err)
	}
	files := map[string]string{}
	for _, p := range strings.Split(string(out), "\x00") {
		if p != baseline && !strings.HasSuffix(p, "/Chart.yaml") && !strings.Contains(p, "/templates/") {
			continue
		}
		if !strings.HasPrefix(p, "platform/") && !strings.HasPrefix(p, "products/") && p != baseline {
			continue
		}
		full := filepath.Join(root, filepath.FromSlash(p))
		if info, err := os.Lstat(full); err != nil || !info.Mode().IsRegular() {
			continue
		}
		b, err := os.ReadFile(full) // #nosec G304 -- a file Git tracks in the tree is the input of the guard
		if err != nil || strings.Contains(string(b), "\x00") {
			continue
		}
		files[p] = string(b)
	}
	return files, nil
}

var (
	chartName      = regexp.MustCompile(`(?m)^name:\s*["']?([\w.-]+)`)
	dependencyName = regexp.MustCompile(`(?m)^(?:\s+|\s*-\s+)name:\s*["']?([\w.-]+)`)
)

func contains(all []string, s string) bool {
	for _, a := range all {
		if a == s {
			return true
		}
	}
	return false
}

// findings scans the templates of the own charts among files: a folder with a
// Chart.yaml under platform/ or products/ that is not a vendored subchart.
func findings(files map[string]string) map[string][]finding {
	templates := map[string]string{}
	chartOf := func(p string) string {
		for i := 0; i < len(p); {
			n := strings.Index(p[i:], "/templates/")
			if n < 0 {
				break
			}
			root := p[:i+n]
			if _, ok := files[root+"/Chart.yaml"]; ok {
				return root
			}
			i += n + 1
		}
		return ""
	}
	for p, s := range files {
		root := chartOf(p)
		own := strings.HasPrefix(p, "platform/") || strings.HasPrefix(p, "products/")
		if own && root != "" && !strings.Contains(root+"/", "/charts/") {
			templates[p] = s
		}
	}
	named := map[string][]string{} // a chart's name to its folders
	for p := range templates {
		root := chartOf(p)
		if n := chartName.FindStringSubmatch(files[root+"/Chart.yaml"]); n != nil && !contains(named[n[1]], root) {
			named[n[1]] = append(named[n[1]], root)
		}
	}
	uses := func(chart string) map[string]bool {
		out := map[string]bool{}
		for _, n := range dependencyName.FindAllStringSubmatch(files[chart+"/Chart.yaml"], -1) {
			for _, root := range named[n[1]] {
				out[root] = true
			}
		}
		return out
	}
	return scan(templates, chartOf, uses)
}

func selectPath(found map[string][]finding, path string) map[string][]finding {
	path = strings.Trim(path, "/")
	if path == "" || path == "." {
		return found
	}
	out := map[string][]finding{}
	for p, f := range found {
		if p == path || strings.HasPrefix(p, path+"/") {
			out[p] = f
		}
	}
	return out
}

func total(found map[string][]finding) int {
	n := 0
	for _, f := range found {
		n += len(f)
	}
	return n
}

func sorted[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var allowLine = regexp.MustCompile(`^([^:\s]+):([1-9][0-9]*)$`)

func readAllowList(files map[string]string) (map[string]int, error) {
	body, ok := files[baseline]
	if !ok {
		return nil, fmt.Errorf("the allow-list %s does not exist", baseline)
	}
	allowed := map[string]int{}
	for i, l := range strings.Split(body, "\n") {
		if strings.TrimSpace(l) == "" {
			continue
		}
		m := allowLine.FindStringSubmatch(l)
		n := 0
		if m != nil {
			n, _ = strconv.Atoi(m[2])
		}
		if n == 0 || allowed[m[1]] != 0 {
			return nil, fmt.Errorf("%s line %d is not a new 'path:count' line: %q", baseline, i+1, l)
		}
		allowed[m[1]] = n
	}
	return allowed, nil
}

// check compares the findings with the allow-list.
func check(files map[string]string, w io.Writer) (int, error) {
	allowed, err := readAllowList(files)
	if err != nil {
		return 2, err
	}
	found := findings(files)
	above := 0
	for _, p := range sorted(found) {
		n := len(found[p])
		if n <= allowed[p] {
			continue
		}
		above++
		if allowed[p] == 0 {
			say(w, "FAIL %s: %s has %d finding(s) and is not in the allow-list", guard, p, n)
		} else {
			say(w, "FAIL %s: %s has %d finding(s), the allow-list allows %d", guard, p, n, allowed[p])
		}
		for _, f := range found[p] {
			say(w, "  %s:%d: %.160s", p, f.line, f.text)
			say(w, "    %s", f.why)
		}
	}
	for _, p := range sorted(allowed) {
		switch n := len(found[p]); {
		case n == 0:
			say(w, "LOWER %s: delete the line '%s:%d'", baseline, p, allowed[p])
		case n < allowed[p]:
			say(w, "LOWER %s: replace the line '%s:%d' with '%s:%d'", baseline, p, allowed[p], p, n)
		}
	}
	if above > 0 {
		say(w, "FAIL %s: %d file(s) above the allow-list %s. Remove the new finding(s): never add a credential. Only a name made of public words that a container also reads gets a line, with the reason in the commit.", title, above, baseline)
		return 1, nil
	}
	say(w, "OK %s: %d finding(s) in %d file(s), none above the allow-list.", title, total(found), len(found))
	return 0, nil
}

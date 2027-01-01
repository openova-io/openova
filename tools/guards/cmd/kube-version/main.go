// Command kube-version holds every render of the tree to the Kubernetes of a Sovereign. One file
// names the K3s of a node (k3sVersion of infra/node-content/manifest.yaml); a render reads it
// there, so a rise of K3s reaches every render at once.
//
// It reads every file Git tracks under the root, but documents (docs/, *.md), files with a NUL
// byte and lines that are a comment, and refuses
//   - a version written after the Helm flag --kube-version, in the form of a shell, of YAML or of
//     a list in Go or Python. A version that reaches the flag through a variable is not followed;
//   - a default of the variable k3s_version of a provider pack (infra/providers/**/variables.tf)
//     that is not the k3sVersion of the file: a node would install another K3s than the renders name.
//
// allowed names each file that must name versions of its own, with the reason. An entry whose file
// is gone or names no version any more is refused too.
//
// Exit 0: nothing found. Exit 1: a finding, each named "<file>:<line>: ...". Exit 2: the file of
// the version, the list of files or a file cannot be read, or no provider pack was read.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/openova-io/openova/tools/guards/internal/kubeversion"
)

const name = "kube-version"

var (
	// written is the flag and a version, with nothing but white space, an equals sign and the
	// marks of a list or a line's continuation between them.
	written = regexp.MustCompile("--kube-version[\\s=,\"'`\\\\-]*(v?[0-9]+\\.[0-9]+[0-9.]*)")
	comment = regexp.MustCompile(`(?m)^[ \t]*(?:#|//).*$`)
	// packDefault is the variable's block up to its default.
	packDefault = regexp.MustCompile(`(?m)^variable "k3s_version" \{\n(?:[ \t].*\n)*?[ \t]+default[ \t]*=[ \t]*"([^"]*)"`)
)

// allowed names each file that names versions of its own, with its reason.
var allowed = map[string]string{
	"platform/gateway-api/chart/tests/crd-render.sh": "it proves the two sides of the chart's own kubeVersion: " +
		"the last minor it refuses and the first it accepts",
}

// listFiles returns the files Git tracks under root, as paths relative to it.
func listFiles(root string) ([]string, error) {
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 }), nil
}

// judged tells whether a path is one the guard reads.
func judged(f string) bool { return !strings.HasPrefix(f, "docs/") && path.Ext(f) != ".md" }

// judge reads the files (paths relative to root) and returns the lines to print and the exit code.
func judge(root string, files []string, allowed map[string]string) ([]string, int) {
	k3s, kube, err := kubeversion.K3s(root)
	if err != nil {
		return []string{err.Error()}, 2
	}
	var findings []string
	packs := 0
	used := map[string]bool{}
	for _, f := range files {
		if !judged(f) {
			continue
		}
		p := filepath.Join(root, filepath.FromSlash(f))
		info, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
			continue
		}
		var data []byte
		if err == nil {
			data, err = os.ReadFile(p) // #nosec G304 -- a file Git tracks in the tree is the input of the guard
		}
		if err != nil {
			return []string{"cannot read " + f + ": " + err.Error()}, 2
		}
		if bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		at := func(i int) string { return fmt.Sprintf("%s:%d: ", f, 1+bytes.Count(data[:i], []byte("\n"))) }
		// A comment becomes blanks, so every offset stays.
		code := comment.ReplaceAllFunc(data, func(b []byte) []byte { return bytes.Repeat([]byte(" "), len(b)) })
		for _, m := range written.FindAllSubmatchIndex(code, -1) {
			if _, ok := allowed[f]; ok {
				used[f] = true
				continue
			}
			findings = append(findings, fmt.Sprintf("%sa render names Kubernetes %s by hand: read k3sVersion of %s",
				at(m[0]), code[m[2]:m[3]], kubeversion.Manifest))
		}
		if strings.HasPrefix(f, "infra/providers/") && path.Base(f) == "variables.tf" {
			if m := packDefault.FindSubmatchIndex(data); m != nil {
				packs++
				if got := string(data[m[2]:m[3]]); got != k3s {
					findings = append(findings, fmt.Sprintf("%sa node of this pack gets K3s %s by default, "+
						"and k3sVersion of %s is %s", at(m[2]), got, kubeversion.Manifest, k3s))
				}
			}
		}
	}
	for f := range allowed {
		if !used[f] {
			findings = append(findings, f+": it names no version after --kube-version any more: remove its entry from allowed")
		}
	}
	if len(findings) > 0 {
		sort.Strings(findings)
		return findings, 1
	}
	if packs == 0 {
		return []string{"no default of k3s_version was read under infra/providers"}, 2
	}
	return []string{fmt.Sprintf("every render reads its Kubernetes (%s) from %s, and %d default(s) of the provider packs agree",
		kube, kubeversion.Manifest, packs)}, 0
}

func main() {
	root := flag.String("root", "", "the repository root (default: the top of the Git work tree of the current folder)")
	flag.Parse()
	if *root == "" {
		out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			fmt.Println(name + ": cannot find the repository root: " + err.Error())
			os.Exit(2)
		}
		*root = strings.TrimSpace(string(out))
	}
	files, err := listFiles(*root)
	if err != nil {
		fmt.Println(name + ": cannot list the files of the tree: " + err.Error())
		os.Exit(2)
	}
	lines, code := judge(*root, files, allowed)
	for _, l := range lines {
		fmt.Println(name + ": " + l)
	}
	os.Exit(code)
}

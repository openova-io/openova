// Command kit-flux-schema holds every HelmRelease and every Flux Kustomization of the kit
// (clusters/_template) to the fields that the oldest Flux which reads it declares (CTL-833).
//
// The API server refuses an object with a field its definition does not declare, and one refused
// object stops the whole kit. A release therefore moves the Flux of an older installation first:
// the Job flux-first in clusters/_template/bootstrap-secrets, whose program names two versions
// (core/cmd/sovereign-ops/internal/fluxfirst/fluxfirst.go):
//
//   - Minimum: the Flux that runs at least when clusters/_template/bootstrap-kit is applied. The
//     files of that folder are judged against it.
//   - Floor: the oldest Flux the Job can move. Every other file of the template may be applied
//     before the Job has ended, so it is judged against this one.
//
// A field that only a newer Flux declares comes into the kit together with a higher Minimum: that
// needs the field list of the new version here.
//
// Read are the documents of the kind, the strategic patches (key "patch") that name it, and the
// JSON patches whose target names it. Keys that begin with "$" are the patch language. The guard
// judges the names of fields under spec, not their values.
//
// The lists flux-<version>.txt beside this file are the leaves of openAPIV3Schema of the served v2
// HelmRelease and v1 Kustomization in the install.yaml of that release of fluxcd/flux2; their
// checksums stand below, so that no line is added by hand to turn a finding green.
//
// Usage: go run ./cmd/kit-flux-schema [-root <repository root>]
//
// Exit: 0 clean, 1 a finding, 2 nothing was judged or a file cannot be read.
//
// It needs git and yq (mikefarah v4) on the PATH.
package main

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	name    = "kit-flux-schema"
	kit     = "clusters/_template/"
	slots   = kit + "bootstrap-kit/"
	program = "core/cmd/sovereign-ops/internal/fluxfirst/fluxfirst.go"
)

//go:embed flux-*.txt
var lists embed.FS

// sums are the checksums of the lists, by the version of Flux.
var sums = map[string]string{
	"2.7.0": "ddb619c830bf43f7a8c943caae1111554fab059461e94fd9be908def3b0b94c0",
	"2.8.0": "8b792aecaa393b22182101e175363a2caa32e6949c4c73ce0c3e3bc1df0305e4",
}

var (
	toolkit  = regexp.MustCompile(`(kustomize|helm)\.toolkit\.fluxcd\.io/`)
	versions = regexp.MustCompile(`(?m)^\s*(Minimum|Floor)\s*=\s*"([^"]+)"`)
)

// field is one declared field; free holds any name below it.
type field struct {
	below map[string]*field
	free  bool
}

// flux is one version with its declared fields by "<apiVersion> <kind>".
type flux struct {
	version string
	kinds   map[string]*field
}

func readFlux(version string) (*flux, error) {
	raw, err := lists.ReadFile("flux-" + version + ".txt")
	if err != nil {
		return nil, fmt.Errorf("no field list for Flux %s: %w", version, err)
	}
	if sum := fmt.Sprintf("%x", sha256.Sum256(raw)); sum != sums[version] {
		return nil, fmt.Errorf("the field list of Flux %s has the checksum %s, not the one of the release's definitions", version, sum)
	}
	f := &flux{version: version, kinds: map[string]*field{}}
	var top *field
	for _, line := range strings.Split(string(raw), "\n") {
		if kind, ok := strings.CutPrefix(line, "== "); ok {
			top = &field{below: map[string]*field{}}
			f.kinds[kind] = top
			continue
		}
		if !strings.HasPrefix(line, ".") {
			continue
		}
		at := top
		for _, part := range strings.Split(strings.ReplaceAll(line[1:], "[]", ""), ".") {
			if part == "*" {
				at.free = true
				break
			}
			if at.below[part] == nil {
				at.below[part] = &field{below: map[string]*field{}}
			}
			at = at.below[part]
		}
	}
	return f, nil
}

// judgement collects what one run finds.
type judgement struct {
	findings []string
	objects  int
}

// undeclared calls fn for every key of v that at does not declare.
func undeclared(at *field, path string, v any, fn func(path string)) {
	switch v := v.(type) {
	case []any:
		for i, e := range v {
			undeclared(at, fmt.Sprintf("%s[%d]", path, i), e, fn)
		}
	case map[string]any:
		if at.free || len(at.below) == 0 {
			return
		}
		for _, k := range sortedKeys(v) {
			if strings.HasPrefix(k, "$") {
				continue
			}
			if at.below[k] == nil {
				fn(path + "." + k)
				continue
			}
			undeclared(at.below[k], path+"."+k, v[k], fn)
		}
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// object judges d when it is one of the two kinds.
func (j *judgement) object(file string, f *flux, d map[string]any) {
	version, _ := d["apiVersion"].(string)
	kind, _ := d["kind"].(string)
	if !toolkit.MatchString(version) || (kind != "HelmRelease" && kind != "Kustomization") {
		return
	}
	j.objects++
	who := kind
	if m, ok := d["metadata"].(map[string]any); ok {
		who = fmt.Sprintf("%s %v", kind, m["name"])
	}
	top := f.kinds[version+" "+kind]
	if top == nil {
		j.findings = append(j.findings, fmt.Sprintf("%s: %s: it is written at %s, which Flux %s does not serve in the kit", file, who, version, f.version))
		return
	}
	spec, there := d["spec"]
	if !there {
		return
	}
	undeclared(top.below["spec"], "spec", spec, func(path string) {
		j.findings = append(j.findings, fmt.Sprintf("%s: %s: %s is a field Flux %s does not declare, and this file can be applied by that Flux", file, who, path, f.version))
	})
}

// operation turns the path and value of one JSON patch operation into the object it writes.
func operation(path string, value any) any {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i := len(parts) - 1; i >= 0; i-- {
		p := strings.NewReplacer("~1", "/", "~0", "~").Replace(parts[i])
		if p == "-" || strings.Trim(p, "0123456789") == "" {
			value = []any{value}
		} else {
			value = map[string]any{p: value}
		}
	}
	return value
}

// patches judges every patch below v that names one of the two kinds.
func (j *judgement) patches(file string, f *flux, v any) error {
	switch v := v.(type) {
	case []any:
		for _, e := range v {
			if err := j.patches(file, f, e); err != nil {
				return err
			}
		}
	case map[string]any:
		target, _ := v["target"].(map[string]any)
		text, _ := v["patch"].(string)
		if toolkit.MatchString(text) || target["kind"] == "HelmRelease" || target["kind"] == "Kustomization" {
			docs, err := read(text)
			if err != nil {
				return fmt.Errorf("a patch: %w", err)
			}
			for _, d := range docs {
				j.patch(file, f, target, d)
			}
		}
		for _, k := range sortedKeys(v) {
			if err := j.patches(file, f, v[k]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (j *judgement) patch(file string, f *flux, target map[string]any, d any) {
	switch d := d.(type) {
	case map[string]any:
		j.object(file, f, d)
	case []any:
		version := map[any]string{"HelmRelease": "helm.toolkit.fluxcd.io/v2", "Kustomization": "kustomize.toolkit.fluxcd.io/v1"}[target["kind"]]
		for _, e := range d {
			op, _ := e.(map[string]any)
			path, _ := op["path"].(string)
			if version == "" || op["op"] == "remove" || !strings.HasPrefix(path, "/") {
				continue
			}
			written, _ := operation(path, op["value"]).(map[string]any)
			written["apiVersion"], written["kind"] = version, target["kind"]
			j.object(file, f, written)
		}
	}
}

// read returns the documents of a YAML text.
func read(text string) ([]any, error) {
	cmd := exec.Command("yq", "-o=json", "-I=0", ".", "-")
	cmd.Stdin = strings.NewReader(text)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("yq: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	var docs []any
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var d any
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			return docs, nil
		} else if err != nil {
			return nil, err
		}
		docs = append(docs, d)
	}
}

// accepted returns the Flux of the slots and the Flux of every other file.
func accepted(root string) (minimum, floor *flux, err error) {
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(program))) // #nosec G304 -- a constant path of the repository
	if err != nil {
		return nil, nil, err
	}
	found := map[string]string{}
	for _, m := range versions.FindAllStringSubmatch(string(raw), -1) {
		found[m[1]] = m[2]
	}
	if len(found) != 2 {
		return nil, nil, fmt.Errorf("%s does not name Minimum and Floor", program)
	}
	if minimum, err = readFlux(found["Minimum"]); err != nil {
		return nil, nil, err
	}
	floor, err = readFlux(found["Floor"])
	return minimum, floor, err
}

func (j *judgement) file(path, text string, f *flux) error {
	docs, err := read(text)
	if err != nil {
		return err
	}
	for _, d := range docs {
		if m, ok := d.(map[string]any); ok {
			j.object(path, f, m)
		}
		if err := j.patches(path, f, d); err != nil {
			return err
		}
	}
	return nil
}

func judge(root string, out io.Writer) int {
	fail := func(err error) int {
		_, _ = fmt.Fprintf(out, "%s: %v\n", name, err)
		return 2
	}
	minimum, floor, err := accepted(root)
	if err != nil {
		return fail(err)
	}
	list, err := exec.Command("git", "-C", root, "ls-files", "-z", "--cached", "--", kit+"*.yaml", kit+"*.yml").Output() // #nosec G204 -- fixed program; root is this command's own flag
	if err != nil {
		return fail(fmt.Errorf("git ls-files: %w", err))
	}
	j := &judgement{}
	for _, path := range strings.Split(strings.TrimRight(string(list), "\x00"), "\x00") {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path))) // #nosec G304 -- a tracked file of the repository
		if errors.Is(err, os.ErrNotExist) {
			continue // removed in the work tree
		}
		if err != nil {
			return fail(err)
		}
		if !bytes.Contains(raw, []byte("HelmRelease")) && !bytes.Contains(raw, []byte("Kustomization")) {
			continue
		}
		f := floor
		if strings.HasPrefix(path, slots) {
			f = minimum
		}
		if err := j.file(path, string(raw), f); err != nil {
			return fail(fmt.Errorf("%s: %w", path, err))
		}
	}
	if j.objects == 0 {
		return fail(errors.New("no HelmRelease and no Kustomization was found: nothing was judged"))
	}
	for _, f := range j.findings {
		_, _ = fmt.Fprintf(out, "FINDING %s\n", f)
	}
	_, _ = fmt.Fprintf(out, "%s: %d objects and patches, slots against Flux %s, the rest against Flux %s, %d findings\n", name, j.objects, minimum.version, floor.version, len(j.findings))
	if len(j.findings) > 0 {
		return 1
	}
	return 0
}

func main() {
	root := flag.String("root", "", "repository root (default: git rev-parse --show-toplevel)")
	flag.Parse()
	if *root == "" {
		top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: git rev-parse --show-toplevel: %v\n", name, err)
			os.Exit(2)
		}
		*root = strings.TrimSpace(string(top))
	}
	os.Exit(judge(*root, os.Stdout))
}

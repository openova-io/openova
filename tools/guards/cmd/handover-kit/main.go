// Command handover-kit writes the reduced kit of the hand-over scenario (SOV-210):
// tests/hermetic/handover/fixtures/kit/kustomization.yaml. It is the closure step of the
// scenario (the design names it closure.py; it is Go, docs/PRINCIPLES.md IV.4).
//
// Input:
//
//	clusters/_template/bootstrap-kit/kustomization.yaml   the slot files, in their order
//	clusters/_template/bootstrap-kit/<slot file>          each listed slot file
//	tests/hermetic/handover/fixtures/roots.txt            the releases the scenario runs
//	clusters/_template/providers/local/kit/*.yaml         the local pack's own files
//	clusters/_template/providers/local/variables/provider-variables.yaml   the names the pack fills
//
// The reduced kit holds the slot file of every root and of every release a root depends on,
// directly or through others (spec.dependsOn of a HelmRelease or of a Flux Kustomization,
// matched by metadata.name), listed in the order of the shared kit by a path relative to the
// output folder; then the local pack's own files (every *.yaml of its kit folder except
// kustomization.yaml), by name. A kept slot file is applied whole, so every release it defines
// is kept and its spec.dependsOn followed, not only the release that was reached by name. Every
// root and every name in spec.dependsOn of a kept release is defined in a listed slot file, and
// no name is defined twice; a name written ${NAME:=default} is the release the pack names in its
// provider-variables (slot 15b: STORAGE_DRIVER_RELEASE), and that one may also be a release of the
// pack's own files, which are always in. The roots file names at least one release. The output carries no
// chart version, so a version that CI writes on main never makes it stale.
//
//	cd tools/guards && go run ./cmd/handover-kit           write the file
//	cd tools/guards && go run ./cmd/handover-kit -check    write nothing; exit 1 when the committed file differs
//	cd tools/guards && go run ./cmd/handover-kit -prune <tree> -keep <file>
//
// -prune is the prune of the fixture source (prune_tree of tests/hermetic/handover/handover.sh,
// rules in prune.go): <file> names the slot files that stay, one per line; it prints, sorted and
// relative to <tree>, every entry of the tree's clusters/_template/bootstrap-kit but
// kustomization.yaml that the file does not name, and every file of clusters/_template that only
// removed files name, to closure (a folder whose every file goes as the folder). It writes
// nothing, and fails when a removed file holds a reference it cannot classify.
//
// Exit codes: 0 written, in sync or pruned; 1 -check found the committed file stale or absent; 2
// an input is missing, cannot be read, or breaks a rule above. It reads YAML with yq (v4).
package main

import (
	"bufio"
	"bytes"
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
	kitDir    = "clusters/_template/bootstrap-kit"
	packKit   = "clusters/_template/providers/local/kit"
	packVars  = "clusters/_template/providers/local/variables/provider-variables.yaml"
	rootsPath = "tests/hermetic/handover/fixtures/roots.txt"
	outPath   = "tests/hermetic/handover/fixtures/kit/kustomization.yaml"
	command   = "cd tools/guards && go run ./cmd/handover-kit"
)

// errInput marks an input that is missing, unreadable or breaks a rule (exit 2).
var errInput = errors.New("input")

func inputErr(format string, a ...interface{}) error {
	return fmt.Errorf("%w: %s", errInput, fmt.Sprintf(format, a...))
}

// release is one HelmRelease or Flux Kustomization of a slot file.
type release struct {
	file  string
	needs []string
}

// documents reads every YAML document of a file through yq into JSON objects; an empty
// document is skipped.
func documents(path string) ([]map[string]interface{}, error) {
	c := exec.Command("yq", "-o=json", "-I=0", ".", path) // #nosec G204 -- yq on a file of the tree
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		return nil, fmt.Errorf("yq cannot read it: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	var docs []map[string]interface{}
	sc := bufio.NewScanner(&out)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line == "null" {
			continue
		}
		var d map[string]interface{}
		if err := json.Unmarshal([]byte(line), &d); err != nil {
			return nil, fmt.Errorf("a document is not an object: %v", err)
		}
		docs = append(docs, d)
	}
	return docs, sc.Err()
}

// slotFiles returns the resources of the shared kit's kustomization.yaml, in order.
func slotFiles(root string) ([]string, error) {
	p := filepath.Join(root, kitDir, "kustomization.yaml")
	docs, err := documents(p)
	if err != nil {
		return nil, inputErr("%s/kustomization.yaml: %v", kitDir, err)
	}
	if len(docs) != 1 {
		return nil, inputErr("%s/kustomization.yaml: holds %d documents, not 1", kitDir, len(docs))
	}
	list, ok := docs[0]["resources"].([]interface{})
	if !ok || len(list) == 0 {
		return nil, inputErr("%s/kustomization.yaml: has no list under the key resources", kitDir)
	}
	var out []string
	for _, r := range list {
		s, ok := r.(string)
		if !ok || s == "" {
			return nil, inputErr("%s/kustomization.yaml: an entry of resources is not a file name", kitDir)
		}
		out = append(out, s)
	}
	return out, nil
}

// releases returns, for every HelmRelease and Kustomization of the listed slot files, its
// slot file and the names of its spec.dependsOn.
func releases(root string, files []string) (map[string]release, error) {
	found := map[string]release{}
	for _, f := range files {
		docs, err := documents(filepath.Join(root, kitDir, f))
		if err != nil {
			return nil, inputErr("%s/%s: %v", kitDir, f, err)
		}
		for _, d := range docs {
			kind, _ := d["kind"].(string)
			if kind != "HelmRelease" && kind != "Kustomization" {
				continue
			}
			meta, _ := d["metadata"].(map[string]interface{})
			name, _ := meta["name"].(string)
			if name == "" {
				return nil, inputErr("%s/%s: a %s has no metadata.name", kitDir, f, kind)
			}
			if prev, ok := found[name]; ok {
				return nil, inputErr("%s/%s: the release %s is also defined in %s/%s", kitDir, f, name, kitDir, prev.file)
			}
			r := release{file: f}
			spec, _ := d["spec"].(map[string]interface{})
			deps, _ := spec["dependsOn"].([]interface{})
			for _, item := range deps {
				m, _ := item.(map[string]interface{})
				n, _ := m["name"].(string)
				if n == "" {
					return nil, inputErr("%s/%s: an entry of spec.dependsOn of %s has no name", kitDir, f, name)
				}
				r.needs = append(r.needs, n)
			}
			found[name] = r
		}
	}
	return found, nil
}

// packName is a dependency the provider pack names: ${NAME} or ${NAME:=default}.
var packName = regexp.MustCompile(`^\$\{([A-Z][A-Z0-9_]*)(?::=[^}]*)?\}$`)

// namedByThePack replaces every ${NAME:=default} in known by the value the local pack gives NAME.
// The name of a release of the pack's own files is dropped: those files are always in the kit.
func namedByThePack(root string, known map[string]release) error {
	var own map[string]bool
	values := map[string]string{}
	for name, r := range known {
		var needs []string
		for _, need := range r.needs {
			m := packName.FindStringSubmatch(need)
			if m == nil {
				needs = append(needs, need)
				continue
			}
			if own == nil {
				own = map[string]bool{}
				if err := readPack(root, values, own); err != nil {
					return err
				}
			}
			value := values[m[1]]
			if value == "" {
				return inputErr("%s: does not set %s, which %s of %s/%s depends on", packVars, m[1], name, kitDir, r.file)
			}
			if !own[value] {
				needs = append(needs, value)
			}
		}
		r.needs = needs
		known[name] = r
	}
	return nil
}

// readPack reads the variables of the local pack into values and the names of the releases of its
// own files into own.
func readPack(root string, values map[string]string, own map[string]bool) error {
	docs, err := documents(filepath.Join(root, packVars))
	if err != nil {
		return inputErr("%s: %v", packVars, err)
	}
	for _, d := range docs {
		data, _ := d["data"].(map[string]interface{})
		for k, v := range data {
			values[k], _ = v.(string)
		}
	}
	files, err := ownFiles(root)
	if err != nil {
		return err
	}
	for _, f := range files {
		docs, err := documents(filepath.Join(root, packKit, f))
		if err != nil {
			return inputErr("%s/%s: %v", packKit, f, err)
		}
		for _, d := range docs {
			meta, _ := d["metadata"].(map[string]interface{})
			if name, _ := meta["name"].(string); d["kind"] == "HelmRelease" && name != "" {
				own[name] = true
			}
		}
	}
	return nil
}

// roots reads the roots file: one release name per line; blank lines and lines starting with
// # are skipped.
func roots(root string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(root, rootsPath)) // #nosec G304 -- a file of the tree
	if err != nil {
		return nil, inputErr("%s: cannot be read: %v", rootsPath, err)
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	if len(out) == 0 {
		return nil, inputErr("%s: names no release", rootsPath)
	}
	return out, nil
}

// ownFiles returns the local pack's own kit files, by name.
func ownFiles(root string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, packKit))
	if err != nil {
		return nil, inputErr("%s: cannot be listed: %v", packKit, err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".yaml") && e.Name() != "kustomization.yaml" {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

// generate returns the text of the reduced kit.
func generate(root string) (string, error) {
	files, err := slotFiles(root)
	if err != nil {
		return "", err
	}
	known, err := releases(root, files)
	if err != nil {
		return "", err
	}
	if err := namedByThePack(root, known); err != nil {
		return "", err
	}
	want, err := roots(root)
	if err != nil {
		return "", err
	}
	for _, n := range want {
		if _, ok := known[n]; !ok {
			return "", inputErr("%s: the root release %s is defined in no listed slot file", rootsPath, n)
		}
	}
	// A kept release keeps its whole slot file, and Flux applies every release of that file: so
	// every release of a kept file is kept, and its spec.dependsOn followed, like a root's.
	inFile := map[string][]string{}
	for n, r := range known {
		inFile[r.file] = append(inFile[r.file], n)
	}
	for _, names := range inFile {
		sort.Strings(names)
	}
	keep := map[string]bool{}
	stack := append([]string(nil), want...)
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if keep[n] {
			continue
		}
		keep[n] = true
		for _, need := range known[n].needs {
			if _, ok := known[need]; !ok {
				return "", inputErr("%s/%s: %s depends on %s, which no listed slot file defines", kitDir, known[n].file, n, need)
			}
			stack = append(stack, need)
		}
		stack = append(stack, inFile[known[n].file]...)
	}
	kept := map[string]bool{}
	for n := range keep {
		kept[known[n].file] = true
	}
	own, err := ownFiles(root)
	if err != nil {
		return "", err
	}
	// The output folder's way up to the root of the tree: one ../ per folder of its path.
	up := strings.Repeat("../", strings.Count(filepath.Dir(outPath), "/")+1)
	var b strings.Builder
	b.WriteString("# Generated by " + command + ". Do not edit.\n")
	b.WriteString("# The reduced kit of the hand-over scenario (SOV-210): the slot files of the releases of\n")
	b.WriteString("# " + rootsPath + " and of every release they depend on, then the\n")
	b.WriteString("# local pack's own files. To change it, change an input and run: " + command + "\n")
	b.WriteString("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n")
	for _, f := range files {
		if kept[f] {
			b.WriteString("  - " + up + kitDir + "/" + f + "\n")
		}
	}
	for _, f := range own {
		b.WriteString("  - " + up + packKit + "/" + f + "\n")
	}
	return b.String(), nil
}

// run writes or checks the reduced kit of the tree root and returns the exit code.
func run(root string, check bool, stdout, stderr io.Writer) int {
	text, err := generate(root)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "handover-kit: %v\n", err)
		return 2
	}
	path := filepath.Join(root, outPath)
	if !check {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			_, _ = fmt.Fprintf(stderr, "handover-kit: %v\n", err)
			return 2
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			_, _ = fmt.Fprintf(stderr, "handover-kit: %v\n", err)
			return 2
		}
		_, _ = fmt.Fprintf(stdout, "wrote: %s\n", outPath)
		return 0
	}
	on, err := os.ReadFile(path) // #nosec G304 -- the output file of the tree
	if err == nil && string(on) == text {
		_, _ = fmt.Fprintf(stdout, "current: %s\n", outPath)
		return 0
	}
	if err != nil {
		_, _ = fmt.Fprintf(stdout, "%s does not exist\n", outPath)
	} else {
		have := strings.Split(string(on), "\n")
		got := strings.Split(text, "\n")
		for i := 0; i < len(have) || i < len(got); i++ {
			var a, c string
			if i < len(have) {
				a = have[i]
			}
			if i < len(got) {
				c = got[i]
			}
			if a != c {
				_, _ = fmt.Fprintf(stdout, "line %d: on disk %q, generated %q\n", i+1, a, c)
				break
			}
		}
	}
	_, _ = fmt.Fprintf(stdout, "stale: %s. Run: %s  and commit that file.\n", outPath, command)
	return 1
}

func main() {
	check := flag.Bool("check", false, "write nothing; exit 1 when the committed file differs")
	prune := flag.String("prune", "", "a tree: print the paths of its clusters/_template that go with the slot files -keep does not name")
	keep := flag.String("keep", "", "with -prune: the file of the slot file names that stay, one per line")
	flag.Parse()
	if *prune != "" || *keep != "" {
		os.Exit(runPrune(*prune, *keep, os.Stdout, os.Stderr))
	}
	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "handover-kit: the repository root cannot be found: %v\n", err)
		os.Exit(2)
	}
	os.Exit(run(strings.TrimSpace(string(top)), *check, os.Stdout, os.Stderr))
}

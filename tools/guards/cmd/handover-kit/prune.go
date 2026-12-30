package main

// The prune of the fixture source (prune_tree of tests/hermetic/handover/handover.sh): which
// paths of the kit go with the slot files that the reduced kit leaves out.
//
// sovereign-ops release-build reads every YAML file under clusters/_template, applied or not.
// A slot file that the prune removes can name other files of the kit: its Flux Kustomization a
// folder (slot 12b names clusters/_template/sovereign-object), its HelmRelease a chart folder of
// this repository. When the prune keeps such a file, release-build still reads it, without what
// the removed slot gave it (12b's images entry gives the Job of sovereign-object its image tag),
// so the rule is: the files that only removed files name go too, to closure.
//
// What a document names, as a path from the root of the tree:
//   - a kustomization (kustomize.config.k8s.io, or a file named kustomization.yaml): each entry of
//     resources, components and bases, and the path of each entry of patches, from the file's
//     folder (a remote entry names no file of the tree); an inline patch is read as below;
//   - a Flux Kustomization: spec.path, from the root of the kit artifact (which holds the kit at
//     its path in this repository), when its source is the OCIRepository catalog (in an inline patch, a Kustomization without a source is the one it
//     patches, a Kustomization of the kit); and each inline patch of spec.patches;
//   - a HelmRelease: no file of the tree. A HelmRepository, an OCIRepository, a GitRepository or
//     a spec.chartRef holds the chart elsewhere (the catalogue is the kit artifact, SOV-510); spec.valuesFrom names a ConfigMap or a Secret, an
//     object of the cluster, not a file (the file that defines that object is applied through
//     one of the references above, which the rule follows).
//
// A folder names every file under it. A reference the prune cannot classify is a key of a
// kustomization whose files it does not follow, a Flux source it does not read, a path with a
// variable that may lie in the kit, a path that holds the whole kit, a named path the tree does
// not hold, or an inline patch that is not YAML. In a file the prune removes such a reference
// is an error: the prune could keep a file that only that one names, which is the defect this
// rule exists for. In a kept file it is not followed: at worst a file it needs goes, and the
// build of the kit that prune_tree runs next, or release-build, fails on it by name.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// template is the kit of the tree, every file of which release-build reads.
const template = "clusters/_template"

// ownKind and ownSource are the source through which every Flux Kustomization of the kit
// names a folder of this repository: the OCIRepository catalog, the kit artifact (SOV-510).
const ownKind, ownSource = "OCIRepository", "catalog"

// quietKeys are the keys of a kustomization that name no file.
var quietKeys = map[string]bool{"apiVersion": true, "kind": true, "metadata": true, "namespace": true,
	"namePrefix": true, "nameSuffix": true, "images": true, "labels": true, "commonLabels": true,
	"commonAnnotations": true, "replicas": true, "buildMetadata": true, "sortOptions": true}

// refs is what one file names: paths of the kit from the root of the tree, and the references
// the prune cannot classify.
type refs struct{ paths, unknown []string }

func obj(v interface{}) map[string]interface{} { m, _ := v.(map[string]interface{}); return m }
func str(v interface{}) string                 { s, _ := v.(string); return s }
func list(v interface{}) []interface{}         { l, _ := v.([]interface{}); return l }

// fromRoot is a path of a Flux object (spec.path, a chart folder) from the root of the
// repository; "", "." and "/" are the root itself.
func fromRoot(p string) string {
	c := path.Clean("/" + p)
	if c == "/" {
		return "."
	}
	return c[1:]
}

// fromFile is an entry of the kustomization file, from that file's folder.
func fromFile(file, entry string) string { return path.Clean(path.Join(path.Dir(file), entry)) }

// overlaps tells whether one path is the other or lies in it.
func overlaps(a, b string) bool {
	return a == b || a == "." || b == "." || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// name records the path p that what names: a path of the kit, or nothing for a path outside it.
func (r *refs) name(p, what string) {
	if i := strings.Index(p, "${"); i >= 0 {
		pre := strings.TrimSuffix(p[:i], "/")
		if pre == "" || strings.HasPrefix(template, pre) || strings.HasPrefix(pre, template) {
			r.unknown = append(r.unknown, fmt.Sprintf("%s names %s, a path with a variable that may lie in %s", what, p, template))
		}
		return
	}
	switch {
	case p != template && overlaps(p, template) && !strings.HasPrefix(p, template+"/"):
		r.unknown = append(r.unknown, fmt.Sprintf("%s names %s, which holds the whole of %s", what, p, template))
	case strings.HasPrefix(p, template+"/") || p == template:
		r.paths = append(r.paths, p)
	}
}

// inline reads an inline patch of what: a patch object as a document of the kit, a JSON 6902
// patch by each operation that sets /spec/path.
func (r *refs) inline(file, text, what string) {
	vals, err := yqValues(text)
	if err != nil {
		r.unknown = append(r.unknown, fmt.Sprintf("%s holds an inline patch that is not YAML: %v", what, err))
		return
	}
	for _, v := range vals {
		if d := obj(v); d != nil {
			r.document(file, d, true)
			continue
		}
		for _, op := range list(v) {
			o := obj(op)
			if s := str(o["value"]); str(o["path"]) == "/spec/path" && s != "" {
				r.name(fromRoot(s), what+" (an inline patch of spec.path)")
			}
		}
	}
}

// document reads one document of file; patch is true for an inline patch.
func (r *refs) document(file string, d map[string]interface{}, patch bool) {
	group, _, _ := strings.Cut(str(d["apiVersion"]), "/")
	kind, name := str(d["kind"]), str(obj(d["metadata"])["name"])
	spec := obj(d["spec"])
	base := path.Base(file)
	switch {
	case !patch && (group == "kustomize.config.k8s.io" || base == "kustomization.yaml" || base == "kustomization.yml"):
		keys := make([]string, 0, len(d))
		for k := range d {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		what := "the kustomization " + file
		for _, k := range keys {
			switch k {
			case "resources", "components", "bases":
				for _, e := range list(d[k]) {
					s := str(e)
					switch {
					case s == "":
						r.unknown = append(r.unknown, fmt.Sprintf("%s: an entry of %s is not a path", what, k))
					case strings.Contains(s, "://") || strings.HasPrefix(s, "github.com/") || strings.Contains(s, "?ref="):
					default:
						r.name(fromFile(file, s), what)
					}
				}
			case "patches":
				for _, e := range list(d[k]) {
					if p := str(obj(e)["path"]); p != "" {
						r.name(fromFile(file, p), what)
					}
					if t := str(obj(e)["patch"]); t != "" {
						r.inline(file, t, what)
					}
				}
			default:
				if !quietKeys[k] {
					r.unknown = append(r.unknown, fmt.Sprintf("%s: the key %s, whose files the prune does not follow", what, k))
				}
			}
		}
	case group == "kustomize.toolkit.fluxcd.io" && kind == "Kustomization":
		what := "the Kustomization " + name
		src := obj(spec["sourceRef"])
		sk, sn := str(src["kind"]), str(src["name"])
		_, hasPath := spec["path"]
		switch {
		case patch && !hasPath:
		case (sk == ownKind && sn == ownSource) || (patch && sk == ""):
			r.name(fromRoot(str(spec["path"])), what)
		default:
			r.unknown = append(r.unknown, fmt.Sprintf("%s takes spec.path %q from the %s %s, a source the prune does not read", what, str(spec["path"]), sk, sn))
		}
		for _, e := range list(spec["patches"]) {
			if t := str(obj(e)["patch"]); t != "" {
				r.inline(file, t, what)
			}
		}
	case group == "helm.toolkit.fluxcd.io" && kind == "HelmRelease":
		what := "the HelmRelease " + name
		chart := obj(obj(spec["chart"])["spec"])
		src := obj(chart["sourceRef"])
		switch sk := str(src["kind"]); {
		case sk == "HelmRepository" || sk == "OCIRepository":
		case sk == "GitRepository":
		case sk == "" && (str(obj(spec["chartRef"])["kind"]) == "OCIRepository" || str(obj(spec["chartRef"])["kind"]) == "HelmChart"):
		case sk == "" && patch && spec["chartRef"] == nil:
		default:
			r.unknown = append(r.unknown, fmt.Sprintf("%s takes its chart from the %s %s, a source the prune does not read", what, sk, str(src["name"])))
		}
		for _, e := range list(spec["valuesFrom"]) {
			if k := str(obj(e)["kind"]); k != "ConfigMap" && k != "Secret" {
				r.unknown = append(r.unknown, fmt.Sprintf("%s takes values from a %q, which the prune does not read", what, k))
			}
		}
	}
}

// yqValues reads every YAML document of text through yq into JSON values; an empty document is
// skipped.
func yqValues(text string) ([]interface{}, error) {
	c := exec.Command("yq", "-o=json", "-I=0", ".", "-") // #nosec G204 -- yq with fixed arguments
	var out, errb bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = strings.NewReader(text), &out, &errb
	if err := c.Run(); err != nil {
		return nil, fmt.Errorf("%v: %s", err, strings.TrimSpace(errb.String()))
	}
	var vals []interface{}
	sc := bufio.NewScanner(&out)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line == "null" {
			continue
		}
		var v interface{}
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			return nil, err
		}
		vals = append(vals, v)
	}
	return vals, sc.Err()
}

// under returns the files of all that are p or lie in the folder p.
func under(p string, all []string) []string {
	var out []string
	for _, f := range all {
		if f == p || strings.HasPrefix(f, p+"/") {
			out = append(out, f)
		}
	}
	return out
}

// prunePaths returns, sorted and relative to tree, the paths the prune removes: every entry of
// the slot folder but kustomization.yaml that keep does not name, and every file of the kit that
// a removed file names and no kept file names, to closure; a folder whose every file goes is
// given as the folder. It removes nothing.
func prunePaths(tree string, keep []string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(tree, kitDir))
	if err != nil {
		return nil, inputErr("%s: cannot be listed: %v", kitDir, err)
	}
	if len(keep) == 0 {
		return nil, inputErr("the list of slot files to keep names none")
	}
	kept := map[string]bool{kitDir + "/kustomization.yaml": true}
	for _, k := range keep {
		if _, err := os.Stat(filepath.Join(tree, kitDir, k)); err != nil || strings.Contains(k, "/") {
			return nil, inputErr("%s/%s: a slot file to keep is not in the tree", kitDir, k)
		}
		kept[kitDir+"/"+k] = true
	}
	var all []string
	err = filepath.WalkDir(filepath.Join(tree, template), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(tree, p)
		all = append(all, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		return nil, inputErr("%s: cannot be listed: %v", template, err)
	}
	sort.Strings(all)
	removed := map[string]bool{}
	var out []string
	for _, e := range entries {
		p := kitDir + "/" + e.Name()
		if kept[p] {
			continue
		}
		out = append(out, p)
		for _, f := range under(p, all) {
			removed[f] = true
		}
	}
	named, unknown := map[string][]string{}, map[string][]string{}
	for _, f := range all {
		if !strings.HasSuffix(f, ".yaml") && !strings.HasSuffix(f, ".yml") {
			continue
		}
		docs, err := documents(filepath.Join(tree, filepath.FromSlash(f)))
		if err != nil {
			return nil, inputErr("%s: %v", f, err)
		}
		var r refs
		for _, d := range docs {
			r.document(f, d, false)
		}
		for _, p := range r.paths {
			files := under(p, all)
			if len(files) == 0 {
				r.unknown = append(r.unknown, fmt.Sprintf("it names %s, which the tree does not hold", p))
			}
			named[f] = append(named[f], files...)
		}
		unknown[f] = r.unknown
	}
	namedByKept := func(c string) bool {
		for _, g := range all {
			if removed[g] || g == c {
				continue
			}
			for _, n := range named[g] {
				if n == c {
					return true
				}
			}
		}
		return false
	}
	for changed := true; changed; {
		changed = false
		for _, f := range all {
			if !removed[f] {
				continue
			}
			if len(unknown[f]) > 0 {
				return nil, inputErr("%s, which the prune removes, holds a reference the prune cannot classify: %s", f, strings.Join(unknown[f], "; "))
			}
			for _, c := range named[f] {
				if !removed[c] && !kept[c] && !namedByKept(c) {
					removed[c], changed = true, true
				}
			}
		}
	}
	// The files that go besides the slot entries, as the topmost folder whose every file goes.
	seen := map[string]bool{}
	for _, f := range all {
		if !removed[f] || strings.HasPrefix(f, kitDir+"/") {
			continue
		}
		top := f
		for d := path.Dir(f); d != template && strings.HasPrefix(d, template+"/"); d = path.Dir(d) {
			whole := true
			for _, g := range under(d, all) {
				whole = whole && removed[g]
			}
			if whole {
				top = d
			}
		}
		if !seen[top] {
			seen[top] = true
			out = append(out, top)
		}
	}
	sort.Strings(out)
	return out, nil
}

// keepList reads the file of slot file names that stay: one per line; blank lines and lines
// starting with # are skipped.
func keepList(file string) ([]string, error) {
	b, err := os.ReadFile(file) // #nosec G304 -- the list the caller names
	if err != nil {
		return nil, inputErr("%s: cannot be read: %v", file, err)
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out, nil
}

// runPrune prints the paths of prunePaths, one per line, and returns the exit code.
func runPrune(tree, keepFile string, stdout, stderr io.Writer) int {
	if tree == "" || keepFile == "" {
		_, _ = fmt.Fprintln(stderr, "handover-kit: -prune <tree> needs -keep <file>")
		return 2
	}
	keep, err := keepList(keepFile)
	var paths []string
	if err == nil {
		paths, err = prunePaths(tree, keep)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "handover-kit: %v\n", err)
		return 2
	}
	for _, p := range paths {
		_, _ = fmt.Fprintln(stdout, p)
	}
	return 0
}

// module_stage_test.go: the workdir of a deployment holds every file that the
// staged configuration reads.
//
// The engine runs OpenTofu in a copy of the provider module. A file that is in
// the repository and not in the copy passes every test that runs in the
// repository and fails the first real plan with `no file exists at
// "./profile.yaml"`. These tests stage each pack of the repository, and each
// unit module of it, with the engine's own functions, then look up each path
// the staged configuration names.
package provisioner

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// readsFiles names the functions of OpenTofu whose first argument is a path.
var readsFiles = map[string]bool{
	"file": true, "fileexists": true, "fileset": true, "filebase64": true, "templatefile": true,
	"filemd5": true, "filesha1": true, "filesha256": true, "filesha512": true,
	"filebase64sha256": true, "filebase64sha512": true,
}

// callerFiles are the variables that name a file outside the module: the
// caller mounts it, so it is not staged.
var callerFiles = map[string]bool{"openbao_token_file": true}

// stagedReads collects the paths that one staged root module reads.
type stagedReads struct {
	t     *testing.T
	root  string // the folder OpenTofu runs in
	seen  map[string]bool
	count int
}

// module checks the staged module in dir, then each local child module it calls.
func (r *stagedReads) module(dir string) {
	if r.seen[dir] {
		return
	}
	r.seen[dir] = true
	files, err := filepath.Glob(filepath.Join(dir, "*.tf"))
	if err != nil || len(files) == 0 {
		r.t.Errorf("%s: a module without a .tf file is staged there (%v)", r.rel(dir), err)
		return
	}
	for _, f := range files {
		src, err := os.ReadFile(f) //nolint:gosec // a file of the test's own staged copy
		if err != nil {
			r.t.Fatal(err)
		}
		parsed, diags := hclsyntax.ParseConfig(src, f, hcl.InitialPos)
		if diags.HasErrors() {
			r.t.Fatal(diags)
		}
		body := parsed.Body.(*hclsyntax.Body)
		r.expressions(body, dir)
		for _, b := range body.Blocks {
			source, ok := b.Body.Attributes["source"]
			if b.Type != "module" || !ok {
				continue
			}
			if p, whole := r.path(source.Expr, dir); whole && strings.HasPrefix(p, ".") {
				r.count++
				r.module(filepath.Join(dir, p))
			}
		}
	}
}

// expressions checks each file a function call below node reads, and each other
// string that starts with path.module (a build context, a key file).
func (r *stagedReads) expressions(node hclsyntax.Node, dir string) {
	args := map[hclsyntax.Expression]bool{}
	_ = hclsyntax.VisitAll(node, func(n hclsyntax.Node) hcl.Diagnostics {
		switch e := n.(type) {
		case *hclsyntax.FunctionCallExpr:
			if !readsFiles[e.Name] || len(e.Args) == 0 {
				return nil
			}
			args[e.Args[0]] = true
			if v, ok := e.Args[0].(*hclsyntax.ScopeTraversalExpr); ok && isCallerFile(v.Traversal) {
				return nil
			}
			p, whole := r.path(e.Args[0], dir)
			if p == "" {
				r.t.Errorf("%s: this test cannot tell which file %s() reads: extend it", r.rel(e.Range().String()), e.Name)
				return nil
			}
			r.exists(p, whole, e.Range())
			if e.Name == "templatefile" && whole {
				r.template(r.abs(p))
			}
		case *hclsyntax.TemplateExpr:
			if args[e] || len(e.Parts) == 0 || !isPathOf(e.Parts[0]) {
				return nil
			}
			p, whole := r.path(e, dir)
			r.exists(p, whole, e.Range())
		}
		return nil
	})
}

// template checks the files a staged template reads itself. A template has no
// path.module; a relative path in it starts at the folder OpenTofu runs in.
func (r *stagedReads) template(file string) {
	src, err := os.ReadFile(file) //nolint:gosec // a file of the test's own staged copy
	if err != nil || r.seen[file] {
		return // exists reported the missing file
	}
	r.seen[file] = true
	expr, diags := hclsyntax.ParseTemplate(src, file, hcl.InitialPos)
	if diags.HasErrors() {
		r.t.Fatal(diags)
	}
	r.expressions(expr, r.root)
}

// path returns the path that expr names, up to its first part that only a run
// knows, and whether that is the whole path. "" means that nothing is known.
func (r *stagedReads) path(expr hclsyntax.Expression, dir string) (string, bool) {
	parts := []hclsyntax.Expression{expr}
	if t, ok := expr.(*hclsyntax.TemplateExpr); ok {
		parts = t.Parts
	}
	p := ""
	for _, part := range parts {
		if isPathOf(part) {
			root := part.(*hclsyntax.ScopeTraversalExpr).Traversal[1].(hcl.TraverseAttr).Name
			if root == "module" {
				p += dir
			} else {
				p += r.root // path.root, path.cwd
			}
			continue
		}
		lit, ok := part.(*hclsyntax.LiteralValueExpr)
		if !ok || lit.Val.Type() != cty.String {
			return p, false
		}
		p += lit.Val.AsString()
	}
	return p, true
}

func (r *stagedReads) exists(p string, whole bool, at hcl.Range) {
	r.count++
	p = r.abs(p)
	if !whole {
		p = filepath.Dir(p + "x") // the folder of a name that only a run knows
	}
	info, err := os.Stat(p)
	if err != nil {
		r.t.Errorf("%s reads %s, which is not in the staged copy", r.rel(at.String()), r.rel(p))
		return
	}
	if info.IsDir() {
		if entries, err := os.ReadDir(p); err != nil || len(entries) == 0 {
			r.t.Errorf("%s reads the folder %s, which is empty in the staged copy (%v)", r.rel(at.String()), r.rel(p), err)
		}
	}
}

func (r *stagedReads) abs(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(r.root, p)
}

// rel shortens a path for a message.
func (r *stagedReads) rel(p string) string {
	return strings.ReplaceAll(p, filepath.Dir(r.root)+"/", "")
}

func isPathOf(e hclsyntax.Expression) bool {
	v, ok := e.(*hclsyntax.ScopeTraversalExpr)
	return ok && len(v.Traversal) == 2 && v.Traversal.RootName() == "path"
}

func isCallerFile(t hcl.Traversal) bool {
	if len(t) != 2 || t.RootName() != "var" {
		return false
	}
	name, ok := t[1].(hcl.TraverseAttr)
	return ok && callerFiles[name.Name]
}

// TestStagedModule_HoldsEveryFileItReads stages each provider pack under
// infra/providers and each unit module of it, as a provision and a wipe do.
func TestStagedModule_HoldsEveryFileItReads(t *testing.T) {
	entries, err := os.ReadDir(ProvidersDir)
	if err != nil {
		t.Fatal(err)
	}
	packs := map[string]bool{}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), "_") {
			continue
		}
		pack, src := e.Name(), filepath.Join(ProvidersDir, e.Name())
		packs[pack] = true
		deployDir := filepath.Join(t.TempDir(), "deployment")
		if err := stageModule(src, deployDir); err != nil {
			t.Fatalf("stageModule(%s): %v", pack, err)
		}
		// A pack reads at least its two node templates, its seal hook and one
		// more file. A pack that makes no worker machine has no worker template
		// (given-server: its one machine is the control plane).
		least, reads := 4, "its two node templates, its seal hook and one more file"
		if _, err := os.Stat(filepath.Join(src, "cloudinit-worker.tftpl")); os.IsNotExist(err) {
			least, reads = 3, "its control-plane template, its seal hook and one more file (it has no worker template)"
		}
		check := func(name, dir string) {
			t.Run(name, func(t *testing.T) {
				r := &stagedReads{t: t, root: dir, seen: map[string]bool{}}
				r.module(dir)
				if name == pack && r.count < least {
					t.Errorf("found %d reads: a pack reads at least %s", r.count, reads)
				}
			})
		}
		check(pack, deployDir)
		units, err := os.ReadDir(filepath.Join(src, unitModulesDir))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for _, u := range units {
			if !u.IsDir() {
				continue
			}
			dir, err := stageUnit(src, deployDir, u.Name())
			if err != nil {
				t.Fatalf("stageUnit(%s, %s): %v", pack, u.Name(), err)
			}
			check(pack+"/"+u.Name(), dir)
		}
	}
	for _, want := range []string{"aws", "hetzner", "huawei", "local"} {
		if !packs[want] {
			t.Errorf("the pack %s was not staged", want)
		}
	}
}

// TestStageModule_LeavesOutOnlyWhatMustNotBeThere: every file is staged in the
// module's own layout, whatever its name, except the kinds notStaged names.
func TestStageModule_LeavesOutOnlyWhatMustNotBeThere(t *testing.T) {
	root := t.TempDir()
	staged := []string{"main.tf", "profile.yaml", "iam/policy.json", "seal/main.tf", "image/Containerfile", "a/b/c.unknown", "NOTICE"}
	files := map[string]string{"p/_shared/cloudinit.tftpl": "x", "p/_shared/tests/golden.auto.tfvars.json": "{}", "p/_shared/testdata/x": "x"}
	for _, f := range append([]string{
		".terraform/providers/x", ".terraform.lock.hcl", "terraform.tfstate", "terraform.tfstate.backup", "tfplan", "a.tfplan",
		"terraform.tfvars", "x.auto.tfvars", "x.auto.tfvars.json", "a/terraform.tfvars.json",
		"tests/contract.auto.tfvars.json", "a/tests/x.tf", "a/testdata/x.json", "x.tftest.hcl",
	}, staged...) {
		files["p/m/"+f] = "content of " + f
	}
	writeTree(t, root, files)
	if err := os.Chmod(filepath.Join(root, "p/m/image/Containerfile"), 0o700); err != nil { //nolint:gosec // the test needs an executable file
		t.Fatal(err)
	}
	// A link is staged as what it points to, a folder too.
	writeTree(t, root, map[string]string{"elsewhere/linked.json": "x"})
	if err := os.Symlink(filepath.Join(root, "elsewhere"), filepath.Join(root, "p/m/link")); err != nil {
		t.Fatal(err)
	}
	staged = append(staged, "link/linked.json")
	work := filepath.Join(root, "work")
	dst := filepath.Join(work, "dep")
	// The deployment's own files are neither removed nor changed.
	writeTree(t, dst, map[string]string{tfvarsFile: "own", stateFile: "own"})
	stage := func() {
		t.Helper()
		if err := stageModule(filepath.Join(root, "p/m"), dst); err != nil {
			t.Fatal(err)
		}
	}
	stage()

	want := []string{"_shared/cloudinit.tftpl", "dep/" + tfvarsFile, "dep/" + stateFile}
	for _, f := range staged {
		want = append(want, "dep/"+f)
	}
	sort.Strings(want)
	var got []string
	err := fs.WalkDir(os.DirFS(work), ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			got = append(got, p)
		}
		return err
	})
	sort.Strings(got)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("workdir holds %v (%v)\nwant %v", got, err, want)
	}
	for _, own := range []string{tfvarsFile, stateFile} {
		if raw, err := os.ReadFile(filepath.Join(dst, own)); err != nil || string(raw) != "own" { //nolint:gosec // a file of the test's own staged copy
			t.Errorf("%s = %q (%v): the deployment's own file changed", own, raw, err)
		}
	}
	if info, err := os.Stat(filepath.Join(dst, "image/Containerfile")); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("an executable file of the module is not executable in the copy: %v (%v)", info, err)
	}

	// An unchanged file is not written again, a changed one is.
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, f := range []string{"main.tf", "profile.yaml"} {
		if err := os.Chtimes(filepath.Join(dst, f), past, past); err != nil {
			t.Fatal(err)
		}
	}
	writeTree(t, root, map[string]string{"p/m/profile.yaml": "changed"})
	stage()
	if info, err := os.Stat(filepath.Join(dst, "main.tf")); err != nil || !info.ModTime().Equal(past) {
		t.Errorf("the unchanged main.tf was written again (%v)", err)
	}
	if raw, err := os.ReadFile(filepath.Join(dst, "profile.yaml")); err != nil || string(raw) != "changed" { //nolint:gosec // a file of the test's own staged copy
		t.Errorf("profile.yaml = %q (%v), want the changed content", raw, err)
	}
}

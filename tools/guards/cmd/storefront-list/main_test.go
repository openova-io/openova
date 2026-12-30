package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Every rule is shown to fail on a tree built here. No state of this repository is read.

const fixtureCatalog = `{"comment":"x","blueprints":[
 {"id":"bp-mail","slug":"mail","visibility":"listed","class":"application","lifecycle":"experimental","version":"1.0.0"},
 {"id":"bp-blog","slug":"blog","visibility":"listed","class":"application","lifecycle":"supported"},
 {"id":"bp-agent","slug":"agent","visibility":"listed","class":"ai-service","lifecycle":"supported"},
 {"id":"bp-git","slug":"git","visibility":"unlisted","class":"platform-component","lifecycle":"experimental"},
 {"id":"bp-db","slug":"db","visibility":"listed","class":"data-service","lifecycle":"experimental"}
],"bootstrapKit":[]}`

// mailYAML declares its block between other keys: the name under owner and the label under metadata must
// not be read into the block.
const mailYAML = `apiVersion: catalyst.openova.io/v1alpha1
kind: Blueprint
metadata:
  name: bp-mail
  labels:
    name: not-the-blueprint
spec:
  version: 1.0.0
  # Sold before it is supported.
  storefront:
    product: "mail-app"
    name: "Mail"

    tags: ["email", "smtp"]
    ramMB: 400
    featured: true
    helmChart: "stalwart"
    helmRepo: ""
  owner:
    name: "not-the-product"
`

func fixture() map[string]string {
	return map[string]string{
		catalogFile:                     fixtureCatalog,
		baselineFile:                    "# Blueprints sold before they are supported.\n\nmail\n",
		"platform/mail/blueprint.yaml":  mailYAML,
		"platform/blog/blueprint.yaml":  "metadata:\n  name: bp-blog\nspec:\n  storefront:\n    product: \"blog\"\n    name: \"Blog\"\n    dependencies: [\"mysql\"]\n    relatedApps: [\"mail-app\"]\n",
		"products/agent/blueprint.yaml": "metadata:\n  name: bp-agent\nspec:\n  storefront:\n    sold: false\n",
		"platform/git/blueprint.yaml":   "metadata:\n  name: bp-git\nspec:\n  version: 1.0.0\n",
		"platform/db/blueprint.yaml":    "metadata:\n  name: \"bp-db\"\nspec:\n  storefront:\n    product: \"db\"\n    name: \"Database\"\n",
	}
}

// wantRows is the list the fixture sells, written by hand: blog because it is supported, mail because the
// baseline names it. agent declares sold: false, git is an unlisted platform component, db is neither
// supported nor in the baseline.
func wantRows() []row {
	return []row{
		{Blueprint: "bp-blog", App: app{Slug: "blog", Name: "Blog", Dependencies: []string{"mysql"}, RelatedApps: []string{"mail-app"}}},
		{Blueprint: "bp-mail", App: app{Slug: "mail-app", Name: "Mail", Tags: []string{"email", "smtp"}, RamMB: 400, Featured: true, HelmChart: "stalwart"}},
	}
}

func put(t *testing.T, root, rel, text string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(outputFile)), 0o750); err != nil {
		t.Fatal(err)
	}
	for rel, text := range files {
		put(t, root, rel, text)
	}
	return root
}

func runIn(root string, args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	rc := run(args, root, &out, &errOut)
	return rc, out.String(), errOut.String()
}

func readList(t *testing.T, root string) list {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, outputFile)) // #nosec G304 -- the list the test's own tree holds
	if err != nil {
		t.Fatal(err)
	}
	var l list
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestWritesTheRowsOfTheBlueprintsSold(t *testing.T) {
	root := tree(t, fixture())
	rc, out, errOut := runIn(root)
	if rc != 0 || !strings.Contains(out, "2 rows") {
		t.Fatalf("write: rc %d, %q, %q", rc, out, errOut)
	}
	l := readList(t, root)
	if !reflect.DeepEqual(l.Rows, wantRows()) {
		t.Errorf("rows\n got %+v\nwant %+v", l.Rows, wantRows())
	}
	if !strings.Contains(l.WrittenBy, "do not edit by hand") {
		t.Errorf("writtenBy %q does not say the file is generated", l.WrittenBy)
	}
	if rc, out, errOut := runIn(root, "--check"); rc != 0 || !strings.Contains(out, "in sync: 2 rows") {
		t.Errorf("check after write: rc %d, %q, %q", rc, out, errOut)
	}
}

func TestCheckFailsOnAStaleListAndWritesNothing(t *testing.T) {
	root := tree(t, fixture())
	if rc, _, errOut := runIn(root); rc != 0 {
		t.Fatal(errOut)
	}
	target := filepath.Join(root, outputFile)
	raw, err := os.ReadFile(target) // #nosec G304 -- the list the test's own tree holds
	if err != nil {
		t.Fatal(err)
	}
	stale := bytes.Replace(raw, []byte(`"Blog"`), []byte(`"Blog!"`), 1)
	if bytes.Equal(stale, raw) {
		t.Fatal("the fixture's output holds no \"Blog\" to change")
	}
	put(t, root, outputFile, string(stale))
	rc, _, errOut := runIn(root, "--check")
	if rc != 1 || !strings.Contains(errOut, outputFile+" is stale") {
		t.Errorf("check of a hand-edited list: rc %d, %q", rc, errOut)
	}
	now, _ := os.ReadFile(target) // #nosec G304 -- the list the test's own tree holds
	if !bytes.Equal(now, stale) {
		t.Error("--check rewrote the list")
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if rc, _, errOut := runIn(root, "--check"); rc != 1 || !strings.Contains(errOut, "is stale") {
		t.Errorf("check without a list: rc %d, %q", rc, errOut)
	}
}

// TestWhichBlueprintsAreSold is the combinations table of the end rule: listed, of class application,
// data-service or ai-service, not declaring sold: false, and supported or named in the baseline.
func TestWhichBlueprintsAreSold(t *testing.T) {
	cases := []struct {
		name                         string
		visibility, class, lifecycle string
		inBaseline, soldFalse, want  bool
	}{
		{"listed supported application", "listed", "application", "supported", false, false, true},
		{"listed supported data-service", "listed", "data-service", "supported", false, false, true},
		{"listed supported ai-service", "listed", "ai-service", "supported", false, false, true},
		{"listed supported ai-service declaring sold false", "listed", "ai-service", "supported", false, true, false},
		{"listed supported application declaring sold false", "listed", "application", "supported", false, true, false},
		{"listed experimental application", "listed", "application", "experimental", false, false, false},
		{"listed experimental application in the baseline", "listed", "application", "experimental", true, false, true},
		{"listed deprecated data-service in the baseline", "listed", "data-service", "deprecated", true, false, true},
		{"unlisted supported application", "unlisted", "application", "supported", false, false, false},
		{"listed supported platform-component", "listed", "platform-component", "supported", false, false, false},
		{"listed supported infrastructure", "listed", "infrastructure", "supported", false, false, false},
	}
	no := false
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			catalog := []blueprint{{ID: "bp-x", Slug: "x", Visibility: c.visibility, Class: c.class, Lifecycle: c.lifecycle}}
			blk := block{file: "platform/x/blueprint.yaml", keys: 2, decl: declared{Product: "x-app", Name: "X"}}
			if c.soldFalse {
				blk = block{file: "platform/x/blueprint.yaml", keys: 1, decl: declared{Sold: &no}}
			}
			var baseline []string
			if c.inBaseline {
				baseline = []string{"x"}
			}
			rows, problems := sold(catalog, map[string]block{"bp-x": blk}, baseline)
			if len(problems) > 0 {
				t.Fatalf("problems %v", problems)
			}
			got := len(rows) == 1 && rows[0].Blueprint == "bp-x" && rows[0].App.Slug == "x-app" && rows[0].App.Name == "X"
			if got != c.want || len(rows) > 1 {
				t.Errorf("sold %v (rows %+v), want %v", got, rows, c.want)
			}
		})
	}
}

// TestDeclaringSoldTrueSells: a block that declares sold: true beside its product and name is sold as a
// block that does not declare sold; only sold: false keeps a Blueprint out.
func TestDeclaringSoldTrueSells(t *testing.T) {
	yes := true
	catalog := []blueprint{{ID: "bp-x", Slug: "x", Visibility: "listed", Class: "application", Lifecycle: "supported"}}
	blk := block{file: "platform/x/blueprint.yaml", keys: 3, decl: declared{Sold: &yes, Product: "x-app", Name: "X"}}
	rows, problems := sold(catalog, map[string]block{"bp-x": blk}, nil)
	if len(problems) > 0 || len(rows) != 1 || rows[0].App.Slug != "x-app" {
		t.Errorf("sold: true: rows %+v, problems %v; want the one row x-app", rows, problems)
	}
}

type state struct {
	catalog  []blueprint
	blocks   map[string]block
	baseline []string
}

func fixtureState(t *testing.T) state {
	t.Helper()
	root := tree(t, fixture())
	catalog, err := readCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	blocks, err := readBlocks(root)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := readBaseline(filepath.Join(root, baselineFile))
	if err != nil {
		t.Fatal(err)
	}
	return state{catalog, blocks, baseline}
}

func TestEachBrokenRuleIsNamed(t *testing.T) {
	no := false
	cases := []struct {
		name string
		edit func(*state)
		want string
	}{
		{"the baseline names no Blueprint", func(s *state) { s.baseline = append(s.baseline, "ghost") },
			baselineFile + " names ghost, which is no Blueprint"},
		{"the baseline names a supported Blueprint", func(s *state) { s.baseline = append(s.baseline, "blog") },
			"names blog, which is supported and so sold without it"},
		{"the baseline names a Blueprint twice", func(s *state) { s.baseline = append(s.baseline, "mail") },
			"names mail twice"},
		{"the baseline names an unlisted Blueprint", func(s *state) { s.baseline = append(s.baseline, "git") },
			"names git, which the storefront never sells"},
		{"the baseline names a Blueprint declaring sold false", func(s *state) {
			s.catalog[2].Lifecycle = "experimental"
			s.baseline = append(s.baseline, "agent")
		}, "names agent, which the storefront never sells"},
		{"a sold Blueprint declares no block", func(s *state) { delete(s.blocks, "bp-blog") },
			"bp-blog is sold, but its blueprint.yaml declares no spec.storefront"},
		{"two Blueprints sell one product", func(s *state) {
			b := s.blocks["bp-blog"]
			b.decl.Product = "mail-app"
			s.blocks["bp-blog"] = b
		}, "bp-mail and bp-blog both sell the product mail-app"},
		{"a block of no Blueprint", func(s *state) {
			s.blocks["bp-gone"] = block{file: "platform/gone/blueprint.yaml", keys: 2, decl: declared{Product: "gone", Name: "Gone"}}
		}, "platform/gone/blueprint.yaml declares spec.storefront, but " + catalogFile + " holds no Blueprint bp-gone"},
		{"sold false with another key", func(s *state) {
			s.blocks["bp-agent"] = block{file: "products/agent/blueprint.yaml", keys: 2, decl: declared{Sold: &no, Product: "agent"}}
		}, "says sold: false and so holds no other key"},
		{"a product that is no slug", func(s *state) {
			b := s.blocks["bp-blog"]
			b.decl.Product = "Blog"
			s.blocks["bp-blog"] = b
		}, `spec.storefront.product "Blog" is not a lower-case slug`},
		{"a block without the name a customer sees", func(s *state) {
			b := s.blocks["bp-blog"]
			b.decl.Name = ""
			s.blocks["bp-blog"] = b
		}, "platform/blog/blueprint.yaml: spec.storefront holds no name"},
	}
	// CONTROL: the fixture breaks no rule and sells the two rows written by hand.
	s := fixtureState(t)
	if rows, problems := sold(s.catalog, s.blocks, s.baseline); len(problems) > 0 || !reflect.DeepEqual(rows, wantRows()) {
		t.Fatalf("CONTROL: the fixture gives %+v, %v", rows, problems)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := fixtureState(t)
			c.edit(&s)
			_, problems := sold(s.catalog, s.blocks, s.baseline)
			if len(problems) != 1 || !strings.Contains(problems[0], c.want) {
				t.Errorf("problems %q, want exactly one containing %q", problems, c.want)
			}
		})
	}
}

func TestParseReadsOnlyTheBlock(t *testing.T) {
	name, blk, err := parse(mailYAML)
	if err != nil {
		t.Fatal(err)
	}
	want := declared{Product: "mail-app", Name: "Mail", Tags: []string{"email", "smtp"}, RamMB: 400, Featured: true, HelmChart: "stalwart"}
	if name != "bp-mail" || blk == nil || blk.keys != 7 || !reflect.DeepEqual(blk.decl, want) {
		t.Fatalf("parse gives %q, %+v", name, blk)
	}
	name, blk, err = parse("metadata:\n  name: 'bp-git'\nspec:\n  version: 1.0.0\n")
	if err != nil || name != "bp-git" || blk != nil {
		t.Errorf("a Blueprint without a block gives %q, %+v, %v", name, blk, err)
	}
	name, blk, err = parse("metadata:\n  name: bp-c\n  storefront:\n    sold: false\nspec:\n  version: 1.0.0\n")
	if err != nil || name != "bp-c" || blk != nil {
		t.Errorf("a storefront key outside spec gives %q, %+v, %v", name, blk, err)
	}
	head := "metadata:\n  name: bp-a\nspec:\n"
	cases := []struct{ name, text, want string }{
		{"a block written inline", head + "  storefront: {sold: false}\n", "write spec.storefront one key per line"},
		{"a value that is not JSON", head + "  storefront:\n    name: Mail\n", "its value in JSON"},
		{"a key indented six spaces", head + "  storefront:\n      name: \"Mail\"\n", "indented four spaces"},
		{"an unknown key", head + "  storefront:\n    price: 1\n", `unknown field "price"`},
		{"a value of the wrong type", head + "  storefront:\n    ramMB: \"400\"\n", "spec.storefront: json"},
		{"a key twice", head + "  storefront:\n    name: \"A\"\n    name: \"B\"\n", "holds name twice"},
		{"a block declared twice", head + "  storefront:\n    sold: false\n  version: 1\n  storefront:\n    product: \"a\"\n", "declared 2 times"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, _, err := parse(c.text); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %v, want one containing %q", err, c.want)
			}
		})
	}
}

func TestAnInputThatCannotBeReadExitsTwo(t *testing.T) {
	cases := []struct {
		name string
		edit func(map[string]string)
		want string
	}{
		{"an empty catalog", func(f map[string]string) { f[catalogFile] = `{"blueprints":[]}` }, "holds no Blueprint"},
		{"no catalog", func(f map[string]string) { delete(f, catalogFile) }, "blueprints.json"},
		{"a catalog that is no JSON", func(f map[string]string) { f[catalogFile] = "{" }, catalogFile},
		{"no baseline", func(f map[string]string) { delete(f, baselineFile) }, "storefront-sold-before-supported.txt"},
		{"no blueprint.yaml", func(f map[string]string) {
			for rel := range f {
				if strings.HasSuffix(rel, "blueprint.yaml") {
					delete(f, rel)
				}
			}
		}, "no platform/*/blueprint.yaml"},
		{"a block that does not parse", func(f map[string]string) {
			f["platform/blog/blueprint.yaml"] = "metadata:\n  name: bp-blog\nspec:\n  storefront:\n    name: Blog\n"
		}, "platform/blog/blueprint.yaml: line 5"},
		{"a block without metadata.name", func(f map[string]string) {
			f["platform/blog/blueprint.yaml"] = "spec:\n  storefront:\n    sold: false\n"
		}, "declares spec.storefront but no metadata.name"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			files := fixture()
			c.edit(files)
			rc, _, errOut := runIn(tree(t, files), "--check")
			if rc != 2 || !strings.Contains(errOut, c.want) {
				t.Errorf("rc %d, %q; want 2 and %q", rc, errOut, c.want)
			}
		})
	}
	if rc, _, _ := runIn(tree(t, fixture()), "--no-such-flag"); rc != 2 {
		t.Errorf("an unknown flag gives rc %d, want 2", rc)
	}
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// repo builds a Git repository of the fixture with its list written, committed once.
func repo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := tree(t, files)
	if rc, _, errOut := runIn(root); rc != 0 {
		t.Fatal(errOut)
	}
	gitRun(t, root, "init", "-q")
	gitRun(t, root, "add", "-A")
	gitRun(t, root, "-c", "user.name=guard-test", "-c", "user.email=guard-test@example.invalid",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "fixture")
	return root
}

func TestTheBaselineOnlyShrinks(t *testing.T) {
	t.Run("an entry added since the base", func(t *testing.T) {
		root := repo(t, fixture())
		put(t, root, baselineFile, "# Blueprints sold before they are supported.\nmail\ndb\n")
		if rc, out, errOut := runIn(root); rc != 0 || !strings.Contains(out, "3 rows") {
			t.Fatalf("CONTROL: without --base the grown baseline is valid and sells db: rc %d, %q, %q", rc, out, errOut)
		}
		rc, _, errOut := runIn(root, "--check", "--base", "HEAD")
		want := baselineFile + " names db, which it does not name at HEAD: the list only shrinks"
		if rc != 1 || !strings.Contains(errOut, want) {
			t.Errorf("rc %d, %q; want 1 and %q", rc, errOut, want)
		}
		if strings.Contains(errOut, "names mail") {
			t.Errorf("mail, named at the base, is reported: %q", errOut)
		}
	})
	t.Run("an entry removed since the base", func(t *testing.T) {
		root := repo(t, fixture())
		put(t, root, baselineFile, "# Blueprints sold before they are supported.\n")
		if rc, out, errOut := runIn(root); rc != 0 || !strings.Contains(out, "1 rows") {
			t.Fatalf("write: rc %d, %q, %q", rc, out, errOut)
		}
		if rc, out, errOut := runIn(root, "--check", "--base", "HEAD"); rc != 0 || !strings.Contains(out, "in sync: 1 rows") {
			t.Errorf("rc %d, %q, %q; a shrinking baseline passes", rc, out, errOut)
		}
	})
	t.Run("no baseline at the base", func(t *testing.T) {
		files := fixture()
		root := tree(t, files)
		gitRun(t, root, "init", "-q")
		gitRun(t, root, "-c", "user.name=guard-test", "-c", "user.email=guard-test@example.invalid",
			"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-q", "--allow-empty", "-m", "empty")
		if rc, _, errOut := runIn(root); rc != 0 {
			t.Fatal(errOut)
		}
		rc, out, errOut := runIn(root, "--check", "--base", "HEAD")
		if rc != 0 || !strings.Contains(out, "does not exist at HEAD: the growth check has nothing to compare") {
			t.Errorf("rc %d, %q, %q", rc, out, errOut)
		}
	})
	t.Run("a base that is no revision", func(t *testing.T) {
		root := repo(t, fixture())
		if rc, _, errOut := runIn(root, "--check", "--base", "no-such-revision"); rc != 2 || !strings.Contains(errOut, "no-such-revision") {
			t.Errorf("rc %d, %q; want 2", rc, errOut)
		}
	})
}

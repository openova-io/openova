package main

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The literals are written with escapes here too, so that no scanner of the
// tree reads this file as holding them.
var (
	litA = "\x6bom4dc"
	litB = "\x6de-east-215"
	litC = "\x3212.\x372.1.2"
	litH = "\x68w307"
	litU = "\x6de_east_215"
	litJ = "\x62astion-\x6fpenova"
	litR = "\x68arbor.\x6fpenova.io"
	litW = "\x63onsole.\x6fpenova.io"
)

func TestTheLiterals(t *testing.T) {
	cases := map[string][]string{
		"name: uat-" + litH:              {litH},
		"name: " + litH + "_x":           {litH},
		"name: \x48W307":                 {"\x48W307"},
		"id=" + litH + "1":               nil,
		"id=x" + litH:                    nil,
		"see " + litH + " and \x68w30":   {litH},
		"region: " + litU:                {litU},
		"region: " + litB:                {litB},
		"ssh " + litJ:                    {litJ},
		"image: " + litR + "/x":          {litR},
		"url: https://" + litW + "/a":    {litW},
		"addr: " + litC + " via " + litA: {litC, litA},
	}
	for l, want := range cases {
		var got []string
		for _, m := range findLiterals(l) {
			got = append(got, l[m[0]:m[1]])
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("findLiterals(%q) = %q, want %q", l, got, want)
		}
	}
}

func TestTheCommentsOfAFile(t *testing.T) {
	cases := []struct {
		name, text string
		comment    bool
	}{
		{"a.yaml", "# " + litA, true},
		{"a.yaml", "key: x # " + litA, true},
		{"a.yaml", "key: " + litA + " # note", false},
		{"a.yaml", "name: \"a # " + litA + "\"", false},
		{"a.yaml", "name: 'it''s # " + litA + "'", false},
		{"a.yaml", "name: a#" + litA, false},
		{"a.yaml", "key: it's # " + litA, true},
		{"a.yaml", "run: |\n  echo x # " + litA, false},
		{"a.yaml", "run: >-\n  echo x\n# " + litA, true},
		{"a.sh", "echo x\t# " + litA, true},
		{"a.sh", "echo x#" + litA, false},
		{"a.sh", "url=http://" + litA, false},
		{"a.sh", "echo \"x # " + litA + "\"", false},
		{"a.sh", "echo 'x # " + litA + "'", false},
		{"a.sh", "echo \"a\nb # " + litA + "\"", false},
		{"a.sh", "echo \\# " + litA, false},
		{"a.sh", "echo \\\" # " + litA, true},
		{"a.sh", "echo \"a \\\" # " + litA + "\"", false},
		{"a.sh", "cat <<EOF\n# " + litA + "\nEOF", false},
		{"a.sh", "cat <<-'EOF'\n\t# x\n\tEOF\n# " + litA, true},
		{"a.py", "x = 1  # " + litA, true},
		{"a.py", "s = 'a # " + litA + "'", false},
		{"a.py", "s = \"\"\"\n# " + litA + "\n\"\"\"", false},
		{"Dockerfile", "# " + litA, true},
		{"Dockerfile", "RUN echo x # " + litA, false},
		{"Makefile", "# " + litA, true},
		{"Makefile", "x:\n\techo # " + litA, false},
		{"Makefile", "X = it's\n# " + litA, true},
		{"a.tf", "# " + litA, true},
		{"a.tf", "x = \"a # " + litA + "\"", false},
		{"a.tf", "x = 1 // it's # " + litA, true},
		{"a.tf", "x = <<EOT\n# " + litA + "\nEOT", false},
		{"a.go", "// " + litA, true},
		{"a.go", "x := 1 // " + litA, true},
		{"a.go", "x := 1 /* " + litA + " */", true},
		{"a.go", "/*\nsee\n * " + litA + "\n*/", true},
		{"a.go", " * " + litA, false},
		{"a.go", "x := \"// " + litA + "\"", false},
		{"a.go", "x := `/* " + litA + " */`", false},
		{"a.go", "/* a */ x := \"" + litA + "\"", false},
		{"a.go", "/* a */" + litA, false},
		{"a.go", "/* a\n*/ x := \"" + litA + "\"", false},
		{"a.sql", "-- " + litA, false},
		{"a.ts", "// " + litA, false},
		{"a.html", "<!-- " + litA + " -->", false},
		{"t.yaml", "{{/* " + litA + " */}}", false},
		{"a.json", "{\"x\": \"# " + litA + "\"}", false},
	}
	for _, c := range cases {
		h := scanFile(c.name, c.text)
		if h == nil {
			t.Fatalf("%s %q: no literal found", c.name, c.text)
		}
		if got := len(h.outside) == 0; got != c.comment {
			t.Errorf("%s %q: comment = %v, want %v", c.name, c.text, got, c.comment)
		}
	}
}

func TestTheTiers(t *testing.T) {
	cases := map[string]bool{
		"scripts/x.sh":          true,
		"CLAUDE.md":             true,
		"a/tests.go":            true,
		"a/e2e":                 true,
		"README.md":             false,
		"a/CLAUDE.md":           false,
		"a/notes.txt":           false,
		"a/NOTES.MD":            false,
		"docs/x.md":             false,
		"a/testdata/x.yaml":     false,
		"a/node_modules/x.js":   false,
		"a/e2e/x.ts":            false,
		"a/b_test.go":           false,
		"ui/x.spec.ts":          false,
		"ui/x.test.tsx":         false,
		"infra/x.tftest.hcl":    false,
		"ui/pnpm-lock.yaml":     false,
		"ui/package-lock.json":  false,
		"Cargo.lock":            false,
		"a/__tests__/x.test.js": false,
		// Helm renders templates/tests/ into every installation as test hooks.
		"platform/x/chart/templates/tests/function-test.yaml": true,
		"products/x/chart/templates/e2e/mock/x.yaml":          true,
		"platform/x/chart/tests/render.sh":                    false,
		"a/testdata/c/chart/templates/x.yaml":                 false,
	}
	for p, want := range cases {
		if got := isCode(p); got != want {
			t.Errorf("isCode(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestWhatMustChange(t *testing.T) {
	h := scanFile("a.sh", "a="+litH+" b="+litJ+" c="+litR+" d="+litW+" e="+litA+" f="+litU+"\n")
	want := "take the jump host's name from the installation's configuration; " +
		"take the console's address from the installation's configuration; " +
		"take the registry from the chart's or the installation's registry value; " +
		"take the installation's name from its configuration; " +
		"take the value from the installation's configuration"
	if got := changeFor(h); got != want {
		t.Errorf("changeFor = %q, want %q", got, want)
	}
}

func TestTheEncodingRoundTrips(t *testing.T) {
	for _, s := range []string{"platform/abc-def/x1.yaml", litA, litB, litC, litH, litU, litJ, litR, litW, "a\"b\\c", "tab\there", "Ünï 9"} {
		enc := jsonString(s, true)
		var back string
		if err := json.Unmarshal([]byte(enc), &back); err != nil || back != s {
			t.Errorf("jsonString(%q) = %s, reads back as %q (%v)", s, enc, back, err)
		}
		if literal.MatchString(enc) {
			t.Errorf("jsonString(%q) = %s still holds the literal as written", s, enc)
		}
	}
	if got := jsonString("ab cd", false); got != `"ab cd"` {
		t.Errorf("a plain string is written %s", got)
	}
	if got := jsonString("ab cd", true); got != `"\u0061b \u0063d"` {
		t.Errorf("a hidden string is written %s", got)
	}
	if got := jsonCounts(map[string]int{"b": 2, "a": 1}); got != `{"\u0061": 1, "\u0062": 2}` {
		t.Errorf("the counts are written %s", got)
	}
}

func goodEntries() []entry {
	return []entry{
		{File: "app/notes.yaml", Class: "comment", Literals: map[string]int{litA: 1}, Reason: commentReason},
		{File: "app/run.sh", Class: "behaviour", Literals: map[string]int{litB: 1}, Reason: "the script names the region", Change: "read the region from the cluster"},
		{File: "charts/x/Chart.yaml", Class: "release-owned", Literals: map[string]int{litA: 1}, Reason: "the release writes it"},
		{File: "gen/out.json", Class: "generated", Literals: map[string]int{litB: 1}, Reason: "written from the script", Sources: []string{"app/run.sh"}},
		{File: cutoverDir + "chart/a.yaml", Class: "not-editable-here", Literals: map[string]int{litA: 1}, Reason: "the cutover chart"},
	}
}

func register(es ...entry) string {
	s := registerHeader
	for _, e := range es {
		s += formatEntry(e)
	}
	return s
}

func fixture() map[string]string {
	return map[string]string{
		"app/run.sh":                "#!/bin/sh\nregion=" + litB + "\n",
		"app/notes.yaml":            "# the cluster lives in " + litA + "\nname: x\n",
		"charts/x/Chart.yaml":       "name: x\ndescription: runs on " + litA + "\n",
		cutoverDir + "chart/a.yaml": "host: " + litA + "\n",
		"gen/out.json":              "{\"region\": \"" + litB + "\"}\n",
		"docs/guide.md":             "one " + litA + "\ntwo " + litB + "\nthree\n",
		"app/run_test.go":           "package app // " + litC + "\n",
		registerPath:                register(goodEntries()...),
		baselinePath:                baselineHeader + jsonString("app/run_test.go", true) + ": 1\n" + jsonString("docs/guide.md", true) + ": 2\n",
	}
}

func edit(f func([]entry) []entry) func(map[string]string) {
	return func(files map[string]string) { files[registerPath] = register(f(goodEntries())...) }
}

func put(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func gitIn(t *testing.T, root string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=commit.gpgsign", "GIT_CONFIG_VALUE_0=false")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func newTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	gitIn(t, root, "init", "-q")
	put(t, root, files)
	return root
}

func runIn(root string, args ...string) (int, string) {
	var out, errw bytes.Buffer
	code := run(append([]string{"--root", root}, args...), &out, &errw)
	return code, out.String() + errw.String()
}

func readIn(t *testing.T, root, name string) string {
	t.Helper()
	b, err := fs.ReadFile(os.DirFS(root), name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunOnATree(t *testing.T) {
	cases := []struct {
		name   string
		change func(map[string]string)
		code   int
		want   string
	}{
		{"a tree whose literals are all registered passes", nil, 0, "0 findings"},
		{"the classes are counted", nil, 0, "behaviour 1, release-owned 1, generated 1, not-editable-here 1, comment 1"},
		{"the guard's own folder, a frozen ledger file, a module checksum list and a binary file are not read", func(f map[string]string) {
			f[guardDir+"testdata/x.txt"] = litA
			f["docs/ledger/plan.yaml"] = litA
			f["app/go.sum"] = "x/" + litH + " v1\n"
			f["app/blob.bin"] = "\x00" + litA
		}, 0, "0 findings"},
		{"a line holding a literal twice counts once", func(f map[string]string) {
			f["app/run.sh"] = "#!/bin/sh\nregion=" + litB + " " + litB + "\n"
		}, 0, "0 findings"},
		{"a longer word holding hw and three digits is no literal", func(f map[string]string) {
			f["app/ok.sh"] = "id=x" + litH + " n=" + litH + "1\n"
		}, 0, "0 findings"},
		{"(a) a code file with a literal and no entry fails", func(f map[string]string) {
			f["app/new.sh"] = "x=1\nhost=" + litA + "\n"
		}, 1, "FAIL unregistered app/new.sh:2: the file holds \"" + litA + "\" and has no register entry"},
		{"(a) an installation's name is a literal", func(f map[string]string) {
			f["app/env.sh"] = "name=uat-" + litH + "\n"
		}, 1, "FAIL unregistered app/env.sh:1: the file holds \"" + litH + "\""},
		{"(a) the project instructions are code", func(f map[string]string) {
			f["CLAUDE.md"] = "never touch " + litJ + "\n"
		}, 1, "FAIL unregistered CLAUDE.md:1: the file holds \"" + litJ + "\""},
		{"(a) a literal the entry does not list fails, naming its line", func(f map[string]string) {
			f["app/run.sh"] += "addr=" + litC + "\n"
		}, 1, "FAIL unregistered app/run.sh:3: the file holds \"" + litC + "\", which its entry does not list"},
		{"(a) more lines of a literal than the entry counts fail, naming the first line of the excess", func(f map[string]string) {
			f["app/run.sh"] += "x=1\nagain=" + litB + "\n"
		}, 1, "FAIL unregistered app/run.sh:4: \"" + litB + "\" stands on 2 lines, above the register's 1"},
		{"(b) fewer lines of a literal than the entry counts fail until the count is lowered", edit(func(es []entry) []entry {
			es[1].Literals = map[string]int{litB: 2}
			return es
		}), 1, "FAIL stale app/run.sh: \"" + litB + "\" stands on 1 lines, below the register's 2: lower the count to 1"},
		{"(b) a listed literal the file no longer holds fails", edit(func(es []entry) []entry {
			es[1].Literals = map[string]int{litA: 1, litB: 1}
			return es
		}), 1, "FAIL stale app/run.sh: the entry lists \"" + litA + "\", which the file no longer holds"},
		{"(b) an entry for a file that holds no literal fails", func(f map[string]string) {
			f["app/run.sh"] = "region=x\n"
		}, 1, "FAIL stale app/run.sh: the file holds no literal"},
		{"(b) an entry for a file that is gone fails", func(f map[string]string) {
			delete(f, "app/run.sh")
		}, 1, "FAIL stale app/run.sh: the file is gone"},
		{"(b) an entry for a document fails", edit(func(es []entry) []entry {
			return append(es, entry{File: "docs/guide.md", Class: "comment", Literals: map[string]int{litA: 1, litB: 1}, Reason: "prose"})
		}), 1, "FAIL stale docs/guide.md: the file is a document or a test"},
		{"(b) an entry for a test that no longer holds a literal fails", func(f map[string]string) {
			f["app/run_test.go"] = "package app\n"
			edit(func(es []entry) []entry {
				return append(es, entry{File: "app/run_test.go", Class: "comment", Literals: map[string]int{litC: 1}, Reason: "prose"})
			})(f)
		}, 1, "FAIL stale app/run_test.go: the file is a document or a test"},
		{"register: a second entry for a file fails", edit(func(es []entry) []entry {
			return append(es, es[0])
		}), 1, "FAIL register app/notes.yaml: a second entry for the file"},
		{"register: an entry without a reason fails", edit(func(es []entry) []entry {
			es[0].Reason = " "
			return es
		}), 1, "FAIL register app/notes.yaml: an entry lists its literals and gives a reason"},
		{"register: an entry without literals fails", edit(func(es []entry) []entry {
			es[2].Literals = nil
			return es
		}), 1, "FAIL register charts/x/Chart.yaml: an entry lists its literals and gives a reason"},
		{"register: a count below one fails", edit(func(es []entry) []entry {
			es[1].Literals = map[string]int{litB: 0}
			return es
		}), 1, "FAIL register app/run.sh: \"" + litB + "\" is counted on 0 lines; a count is 1 or more"},
		{"register: an unknown class fails", edit(func(es []entry) []entry {
			es[0].Class = "later"
			return es
		}), 1, "FAIL register app/notes.yaml: unknown class \"later\""},
		{"class: behaviour without a change fails", edit(func(es []entry) []entry {
			es[1].Change = ""
			return es
		}), 1, "FAIL class app/run.sh: a behaviour entry names what must change"},
		{"class: release-owned on a file that is not a Chart.yaml fails", edit(func(es []entry) []entry {
			es[1].Class = "release-owned"
			return es
		}), 1, "FAIL class app/run.sh: release-owned is for a Chart.yaml"},
		{"class: not-editable-here outside the cutover chart fails", edit(func(es []entry) []entry {
			es[1].Class = "not-editable-here"
			return es
		}), 1, "FAIL class app/run.sh: not-editable-here is for the files of " + cutoverDir},
		{"class: generated without sources fails", edit(func(es []entry) []entry {
			es[3].Sources = nil
			return es
		}), 1, "FAIL class gen/out.json: a generated entry names its sources"},
		{"class: a generated source without an entry fails", edit(func(es []entry) []entry {
			es[3].Sources = []string{"docs/guide.md"}
			return es
		}), 1, "FAIL class gen/out.json: the source docs/guide.md is not a file of the tree with its own entry"},
		{"class: a generated source that is gone fails", func(f map[string]string) {
			delete(f, "app/run.sh")
		}, 1, "FAIL class gen/out.json: the source app/run.sh is not a file of the tree with its own entry"},
		{"class: comment with a literal outside a comment fails", func(f map[string]string) {
			f["app/notes.yaml"] += "zone: " + litA + "\n"
		}, 1, "FAIL class app/notes.yaml:3: class comment, but \"" + litA + "\" stands outside a comment"},
		{"class: comment with a literal in a quoted string after a blank and a # fails", func(f map[string]string) {
			f["app/notes.yaml"] = "name: \"x # " + litA + "\"\n"
		}, 1, "FAIL class app/notes.yaml:1: class comment, but \"" + litA + "\" stands outside a comment"},
		{"baseline: a document above its baseline fails", func(f map[string]string) {
			f["docs/guide.md"] += "four " + litC + "\n"
		}, 1, "FAIL baseline docs/guide.md:1: 3 lines hold a literal, above the baseline of 2"},
		{"baseline: a document below its baseline fails until the baseline is lowered", func(f map[string]string) {
			f["docs/guide.md"] = "one " + litA + "\n"
		}, 1, "FAIL baseline docs/guide.md: 1 lines hold a literal, below the baseline of 2: lower the baseline to 1"},
		{"baseline: a document without a baseline line fails", func(f map[string]string) {
			f["docs/new.md"] = "x\n" + litA + "\n"
		}, 1, "FAIL baseline docs/new.md:2: 1 lines hold a literal and the file has no baseline line"},
		{"baseline: a text file is a document", func(f map[string]string) {
			f["app/notes.txt"] = "host: " + litA + "\n"
		}, 1, "FAIL baseline app/notes.txt:1: 1 lines hold a literal and the file has no baseline line"},
		{"baseline: a fixture folder is the document and test tier", func(f map[string]string) {
			f["app/testdata/x.yaml"] = "host: " + litA + "\n"
		}, 1, "FAIL baseline app/testdata/x.yaml:1: 1 lines hold a literal and the file has no baseline line"},
		{"baseline: a line for a file that holds no literal fails", func(f map[string]string) {
			f["app/run_test.go"] = "package app\n"
		}, 1, "FAIL baseline app/run_test.go: a baseline line for a file that is not a document or test holding a literal"},
		{"baseline: a line for a code file fails", func(f map[string]string) {
			f[baselinePath] += jsonString("app/run.sh", true) + ": 1\n"
		}, 1, "FAIL baseline app/run.sh: a baseline line for a file that is not a document or test holding a literal"},
		{"baseline: a second line for a file fails", func(f map[string]string) {
			f[baselinePath] += jsonString("docs/guide.md", true) + ": 2\n"
		}, 1, "FAIL baseline docs/guide.md: a second baseline line for the file"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			files := fixture()
			if c.change != nil {
				c.change(files)
			}
			code, out := runIn(newTree(t, files))
			if code != c.code || !strings.Contains(out, c.want) {
				t.Errorf("exit %d, want %d; output lacks %q:\n%s", code, c.code, c.want, out)
			}
		})
	}
}

// changeCase is a change from a base commit to a head commit, both made from
// the fixture.
type changeCase struct {
	name       string
	base, head func(map[string]string)
	msg        []string
	body       string
	args       []string
	code       int
	want       string
}

func runChange(t *testing.T, c changeCase) (int, string) {
	t.Helper()
	files := fixture()
	if c.base != nil {
		c.base(files)
	}
	root := newTree(t, files)
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-q", "-m", "base")
	gitIn(t, root, "rm", "-q", "-r", "--", ".")
	files = fixture()
	if c.head != nil {
		c.head(files)
	}
	put(t, root, files)
	gitIn(t, root, "add", "-A")
	commit := []string{"commit", "-q", "--allow-empty", "-m", "head"}
	for _, m := range c.msg {
		commit = append(commit, "-m", m)
	}
	gitIn(t, root, commit...)
	args := []string{"--base", "HEAD~1"}
	if c.body != "" {
		f := filepath.Join(t.TempDir(), "body.txt")
		if err := os.WriteFile(f, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-body-file", f)
	}
	return runIn(root, append(args, c.args...)...)
}

func both(fs ...func(map[string]string)) func(map[string]string) {
	return func(f map[string]string) {
		for _, g := range fs {
			g(f)
		}
	}
}

// accepted writes the decision record 0001 with the status given.
func accepted(status string) func(map[string]string) {
	return func(f map[string]string) { f["docs/adr/0001-x.md"] = "# 0001\n\nStatus: " + status + "\n" }
}

// addScript adds a script holding a literal, registered as behaviour with a
// made-up reason.
func addScript(f map[string]string) {
	f["app/new.sh"] = "host=" + litA + "\n"
	f[registerPath] = register(append(goodEntries(), entry{File: "app/new.sh", Class: "behaviour", Literals: map[string]int{litA: 1}, Reason: "the script needs it", Change: "later"})...)
}

// hookTest is a chart's Helm test template: code by the tier rule, counted in
// the baseline before it.
const hookTest = "platform/x/chart/templates/tests/t.yaml"

// counted puts hookTest, with n lines holding litA, in the baseline.
func counted(n int) func(map[string]string) {
	return func(f map[string]string) {
		f[hookTest] = strings.Repeat("image: "+litA+"/x\n", n)
		f[baselinePath] += jsonString(hookTest, true) + ": " + strconv.Itoa(n) + "\n"
	}
}

// registered puts hookTest, with n lines holding litA, in the register.
func registered(n int) func(map[string]string) {
	return func(f map[string]string) {
		f[hookTest] = strings.Repeat("image: "+litA+"/x\n", n)
		f[registerPath] = register(append(goodEntries(), entry{File: hookTest, Class: "behaviour", Literals: map[string]int{litA: n}, Reason: textReason, Change: "later"})...)
	}
}

// flip moves the comment entry of app/notes.yaml to behaviour.
var flip = edit(func(es []entry) []entry {
	es[0].Class, es[0].Change = "behaviour", "later"
	return es
})

// rename renames app/notes.yaml to app/notes2.yaml and registers the new name
// with the class given.
func rename(class string) func(map[string]string) {
	return func(f map[string]string) {
		f["app/notes2.yaml"] = f["app/notes.yaml"]
		delete(f, "app/notes.yaml")
		es := goodEntries()
		es[0].File, es[0].Class = "app/notes2.yaml", class
		if class == "behaviour" {
			es[0].Change = "later"
		}
		f[registerPath] = register(es...)
	}
}

const touchedRule = "the change touches a file whose literal stands only in comments (class comment in the base's register or the head's)"

func TestTheChange(t *testing.T) {
	cases := []changeCase{
		{name: "(c) a change touching a file whose literal stands only in comments fails, naming the line and the literal", head: func(f map[string]string) {
			f["app/notes.yaml"] += "other: 1\n"
		}, code: 1, want: "FAIL touched app/notes.yaml:1: " + touchedRule + "; clear \"" + litA + "\" from the line and remove the entry"},
		{name: "(c) moving the entry to behaviour does not switch the touch rule off, even with an accepted record", base: accepted("Accepted"), head: both(accepted("Accepted"), flip, func(f map[string]string) {
			f["app/notes.yaml"] += "other: 1\n"
		}), body: "Decision: ADR-0001\n", code: 1, want: "FAIL touched app/notes.yaml:1: " + touchedRule},
		{name: "(c) a renamed file whose entry moves to behaviour is touched", base: accepted("Accepted"), head: both(accepted("Accepted"), rename("behaviour")), body: "Decision: ADR-0001\n", code: 1,
			want: "FAIL touched app/notes2.yaml:1: the file is added while app/notes.yaml, whose literal stands only in comments, is deleted (a renamed file is a touched file); clear \"" + litA + "\" from the line and remove the entry"},
		{name: "(c) a renamed file that keeps its comment entry is touched", base: accepted("Accepted"), head: both(accepted("Accepted"), rename("comment")), body: "Decision: ADR-0001\n", code: 1,
			want: "FAIL touched app/notes2.yaml:1: " + touchedRule},
		{name: "(c) a change touching a behaviour file passes", head: func(f map[string]string) {
			f["app/run.sh"] += "x=1\n"
		}, want: "0 findings"},
		{name: "(c) a change removing the literal and the entry of a comment file passes", head: func(f map[string]string) {
			f["app/notes.yaml"] = "name: x\n"
			f[registerPath] = register(goodEntries()[1:]...)
		}, want: "0 findings"},
		{name: "grown: a new entry with a made-up reason fails", head: addScript, code: 1,
			want: "FAIL grown app/new.sh: the entry is new to the register" + grownTail},
		{name: "grown: a literal new to an entry fails", head: func(f map[string]string) {
			f["app/run.sh"] += "addr=" + litC + "\n"
			edit(func(es []entry) []entry {
				es[1].Literals = map[string]int{litB: 1, litC: 1}
				return es
			})(f)
		}, code: 1, want: "FAIL grown app/run.sh: \"" + litC + "\" is new to the entry"},
		{name: "grown: a count above the base's fails", head: func(f map[string]string) {
			f["app/run.sh"] += "again=" + litB + "\n"
			edit(func(es []entry) []entry {
				es[1].Literals = map[string]int{litB: 2}
				return es
			})(f)
		}, code: 1, want: "FAIL grown app/run.sh: \"" + litB + "\" is counted on 2 lines, above the base's 1"},
		{name: "grown: an entry moved away from comment fails", head: flip, code: 1,
			want: "FAIL grown app/notes.yaml: the class moves from comment to behaviour"},
		{name: "grown: an accepted record named in the body allows the growth", base: accepted("Accepted"), head: both(accepted("Accepted"), addScript), body: "Why.\n\nDecision: ADR-0001\n",
			want: "note: grown app/new.sh: the entry is new to the register (allowed by the decision the body names)"},
		{name: "grown: without a body file, the message of the head commit is the body", base: accepted("Accepted"), head: both(accepted("Accepted"), addScript), msg: []string{"Decision: ADR-0001"},
			want: "0 findings"},
		{name: "grown: a Helm test template the base's baseline counted moves to the register without a decision", base: counted(1), head: registered(1),
			want: "note: " + hookTest + " moves from the baseline (1 lines) to the register"},
		{name: "grown: a moved file with more lines than the base's baseline counted fails", base: counted(1), head: registered(2), code: 1,
			want: "FAIL grown " + hookTest + ": the entry is new to the register" + grownTail},
		{name: "decision: a record the base does not hold fails", head: addScript, body: "Decision: ADR-0002\n", code: 1,
			want: "FAIL decision ADR-0002: names no file docs/adr/0002-*.md on the base"},
		{name: "decision: another accepted record of the base does not stand for the one named", base: accepted("Accepted"), head: both(accepted("Accepted"), addScript), body: "Decision: ADR-0002\n", code: 1,
			want: "FAIL decision ADR-0002: names no file docs/adr/0002-*.md on the base"},
		{name: "decision: a record added by the change itself does not count", head: both(accepted("Accepted"), addScript), body: "Decision: ADR-0001\n", code: 1,
			want: "FAIL decision ADR-0001: names no file docs/adr/0001-*.md on the base"},
		{name: "decision: a record that is not accepted fails", base: accepted("Proposed"), head: both(accepted("Proposed"), addScript), body: "Decision: ADR-0001\n", code: 1,
			want: "FAIL decision ADR-0001: the record does not hold the line 'Status: Accepted'"},
		{name: "decision: the growth still fails beside a bad record", head: addScript, body: "Decision: ADR-0002\n", code: 1,
			want: "FAIL grown app/new.sh: the entry is new to the register"},
		{name: "removing an entry and its file passes", head: func(f map[string]string) {
			delete(f, cutoverDir+"chart/a.yaml")
			f[registerPath] = register(goodEntries()[:4]...)
		}, want: "0 findings"},
		{name: "lowering a count passes", base: func(f map[string]string) {
			f["app/run.sh"] += "again=" + litB + "\n"
			edit(func(es []entry) []entry {
				es[1].Literals = map[string]int{litB: 2}
				return es
			})(f)
		}, want: "0 findings"},
		{name: "a baseline above the base's fails", head: func(f map[string]string) {
			f["docs/guide.md"] += "four " + litC + "\n"
			f[baselinePath] = baselineHeader + jsonString("app/run_test.go", true) + ": 1\n" + jsonString("docs/guide.md", true) + ": 3\n"
		}, code: 1, want: "FAIL baseline docs/guide.md: 3, above the base's 2; the baseline only falls"},
		{name: "a baseline line new to the base fails", head: func(f map[string]string) {
			f["docs/new.md"] = litA + "\n"
			f[baselinePath] += jsonString("docs/new.md", true) + ": 1\n"
		}, code: 1, want: "FAIL baseline docs/new.md: the line is new to the baseline"},
		{name: "a lowered baseline passes", head: func(f map[string]string) {
			f["docs/guide.md"] = "one " + litA + "\n"
			f[baselinePath] = baselineHeader + jsonString("app/run_test.go", true) + ": 1\n" + jsonString("docs/guide.md", true) + ": 1\n"
		}, want: "0 findings"},
		{name: "a base without a register is a note", base: func(f map[string]string) {
			delete(f, registerPath)
		}, want: "note: the base HEAD~1 has no " + registerPath + "; the register is not compared with it"},
		{name: "a base without a baseline is a note", base: func(f map[string]string) {
			delete(f, baselinePath)
		}, want: "note: the base HEAD~1 has no " + baselinePath + "; the baseline is not compared with it"},
		{name: "a body file that cannot be read exits 2", head: addScript, args: []string{"-body-file", "/no/such/body.txt"}, code: 2,
			want: "the body file cannot be read"},
		{name: "a register of the base that cannot be read exits 2", base: func(f map[string]string) {
			f[registerPath] += "- file: x\n"
		}, code: 2, want: "HEAD~1:" + registerPath},
		{name: "a baseline of the base that cannot be read exits 2", base: func(f map[string]string) {
			f[baselinePath] += "docs/x.md: 1\n"
		}, code: 2, want: "HEAD~1:" + baselinePath},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out := runChange(t, c)
			if code != c.code || !strings.Contains(out, c.want) {
				t.Errorf("exit %d, want %d; output lacks %q:\n%s", code, c.code, c.want, out)
			}
		})
	}
}

func TestWriteThenCheck(t *testing.T) {
	files := fixture()
	delete(files, registerPath)
	delete(files, baselinePath)
	root := newTree(t, files)
	if code, out := runIn(root, "-write"); code != 0 || !strings.Contains(out, "wrote 5 register entries and 2 baseline lines") {
		t.Fatalf("-write on a tree without a register: exit %d\n%s", code, out)
	}
	const value = "take the value from the installation's configuration"
	written := readIn(t, root, registerPath)
	for _, e := range []entry{
		{File: "app/notes.yaml", Class: "comment", Literals: map[string]int{litA: 1}, Reason: commentReason},
		{File: "charts/x/Chart.yaml", Class: "release-owned", Literals: map[string]int{litA: 1}, Reason: "the release writes the chart file"},
		{File: cutoverDir + "chart/a.yaml", Class: "not-editable-here", Literals: map[string]int{litA: 1}, Reason: "the file belongs to the cutover chart, which a change of this kind does not edit"},
		{File: "app/run.sh", Class: "behaviour", Literals: map[string]int{litB: 1}, Reason: textReason, Change: value},
		{File: "gen/out.json", Class: "behaviour", Literals: map[string]int{litB: 1}, Reason: textReason, Change: value},
	} {
		if !strings.Contains(written, formatEntry(e)) {
			t.Errorf("the written register lacks %s", formatEntry(e))
		}
	}
	if code, out := runIn(root); code != 0 || !strings.Contains(out, "0 findings") {
		t.Errorf("a written register must pass: exit %d\n%s", code, out)
	}

	es := goodEntries()
	es[1].Literals = map[string]int{litA: 3}
	es[0].Reason = "an older reason"
	instr := entry{File: "CLAUDE.md", Class: "behaviour", Literals: map[string]int{litJ: 1}, Reason: "the protected node is named so that nobody touches it", Change: "nothing: the name stays"}
	put(t, root, map[string]string{registerPath: register(append(es, instr)...), baselinePath: "# empty\n", "CLAUDE.md": "never touch " + litJ + "\n"})
	if code, out := runIn(root, "-write"); code != 0 {
		t.Fatalf("-write over a register: exit %d\n%s", code, out)
	}
	if code, out := runIn(root); code != 0 || !strings.Contains(out, "0 findings") {
		t.Errorf("-write keeps the written fields and recomputes the literals; the check must pass: exit %d\n%s", code, out)
	}
	written = readIn(t, root, registerPath)
	for _, e := range []entry{goodEntries()[0], goodEntries()[1], instr} {
		if !strings.Contains(written, formatEntry(e)) {
			t.Errorf("-write lost the fields of %s:\n%s", e.File, written)
		}
	}

	put(t, root, map[string]string{"app/notes.yaml": "zone: \"a # " + litA + "\"\n"})
	if code, out := runIn(root, "-write"); code != 0 {
		t.Fatalf("-write over a comment entry whose literal left the comment: exit %d\n%s", code, out)
	}
	moved := entry{File: "app/notes.yaml", Class: "behaviour", Literals: map[string]int{litA: 1}, Reason: textReason, Change: value}
	if written = readIn(t, root, registerPath); !strings.Contains(written, formatEntry(moved)) {
		t.Errorf("a comment entry whose literal stands in a string must become behaviour:\n%s", written)
	}
	if code, out := runIn(root); code != 0 {
		t.Errorf("the check after the move must pass: exit %d\n%s", code, out)
	}
}

func TestNothingReadIsNotAPass(t *testing.T) {
	for _, args := range [][]string{nil, {"-write"}} {
		if code, out := runIn(newTree(t, nil), args...); code != 2 || !strings.Contains(out, "no file was read") {
			t.Errorf("an empty tree with %v: exit %d, want 2 and the note that no file was read\n%s", args, code, out)
		}
	}
}

func TestBadInputExitsTwo(t *testing.T) {
	missing := fixture()
	delete(missing, registerPath)
	noBaseline := fixture()
	delete(noBaseline, baselinePath)
	badEntry := fixture()
	badEntry[registerPath] += "- file: x\n"
	unknownField := fixture()
	unknownField[registerPath] += `- {"file": "x", "owner": "y"}` + "\n"
	trailing := fixture()
	trailing[registerPath] += `- {"file": "x"} {"file": "y"}` + "\n"
	badLine := fixture()
	badLine[baselinePath] += "docs/x.md: 1\n"
	cases := []struct {
		name   string
		files  map[string]string
		args   []string
		commit bool
	}{
		{"an unknown flag", fixture(), []string{"--nope"}, false},
		{"an extra argument", fixture(), []string{"extra"}, false},
		{"a base that is no revision", fixture(), []string{"--base", "no-such-revision"}, true},
		{"a head that is no revision", fixture(), []string{"--base", "HEAD", "--head", "no-such-revision"}, true},
		{"a missing register", missing, nil, false},
		{"a missing baseline", noBaseline, nil, false},
		{"an entry that is not one JSON object", badEntry, nil, false},
		{"an entry with an unknown field", unknownField, nil, false},
		{"text after an entry", trailing, nil, false},
		{"a baseline line that is not a JSON pair", badLine, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := newTree(t, c.files)
			if c.commit {
				gitIn(t, root, "add", "-A")
				gitIn(t, root, "commit", "-q", "-m", "one")
			}
			if code, out := runIn(root, c.args...); code != 2 {
				t.Errorf("exit %d, want 2\n%s", code, out)
			}
		})
	}
}

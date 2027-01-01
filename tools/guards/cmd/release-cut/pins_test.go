package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// nextCut is the time of the cut after the fixture's first cut.
const nextCut = "20261220T000000Z"

// signingKey makes an SSH key without a passphrase the release writer's signing key of the
// checkout dir and returns its line of an allowed-signers file.
func signingKey(t *testing.T, dir string) string {
	t.Helper()
	needTools(t, "ssh-keygen")
	keys := t.TempDir()
	gen := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "release-writer", "-f", "key")
	gen.Dir = keys
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v\n%s", err, out)
	}
	key := filepath.Join(keys, "key")
	mustGit(t, dir, "config", "gpg.format", "ssh")
	mustGit(t, dir, "config", "user.signingkey", key)
	pub, err := fs.ReadFile(os.DirFS(keys), "key.pub")
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(pub))
	if len(fields) < 2 {
		t.Fatalf("%s.pub is %q", key, pub)
	}
	return "release-writer " + fields[0] + " " + fields[1]
}

// pinText is the line of pins.jsonl that holds p.
func pinText(t *testing.T, p pin) string {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

// afterACut is the cut fixture after its first cut, the checkout on main's new head.
func afterACut(t *testing.T) *fixture {
	t.Helper()
	f := cutFixture(t, appPR, "1.0.0")
	if _, err := cut(f.options(t)); err != nil {
		t.Fatalf("the first cut: %v", err)
	}
	mustGit(t, f.work, "fetch", "--quiet", "origin", "main")
	mustGit(t, f.work, "reset", "--hard", "--quiet", "origin/main")
	return f
}

// onMain merges a pull request that writes the files.
func (f *fixture) onMain(t *testing.T, msg string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		writeFile(t, f.work, name, text)
	}
	commitAll(t, f.work, msg)
	mustGit(t, f.work, "push", "--quiet", "origin", "main")
}

// cutAt runs the next cut and returns its commit.
func (f *fixture) cutAt(t *testing.T, at string) string {
	t.Helper()
	o := f.options(t)
	o.time = at
	sha, err := cut(o)
	if err != nil {
		t.Fatalf("the cut at %s: %v", at, err)
	}
	if main := f.ref(t, "main"); main != sha {
		t.Fatalf("main is %s, want the cut %s", main, sha)
	}
	return sha
}

// Q1: release/pending is one data file that image writers append to by compare and swap; two
// writers at once both land, neither by merge nor by force.
func TestHoldTwoWritersBothLand(t *testing.T) {
	t.Parallel()
	origin, work := scratchRemote(t)
	a, b := "services/a/values.yaml", "services/b/values.yaml"
	writeFile(t, work, a, "tag: 1.0.0\n")
	writeFile(t, work, b, "tag: 1.0.0\n")
	commitAll(t, work, "two services")
	mustGit(t, work, "push", "--quiet", "origin", "main")
	g := gitRepo{dir: work}

	// A write on a release/pending that another writer moved is refused; the append reads it
	// again and lands on top of the other writer's entry.
	first := pin{Site: a, Key: "tag: <v>", From: "tag: 1.0.0", Value: "tag: 1.0.1", Time: "2026-12-18T00:00:00Z"}
	second := first
	second.Site = b
	if _, err := appendPins(g, "origin", []pin{first}, "deploy: a", 1, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := writePending(g, "origin", "", pinText(t, second), "deploy: b on a stale release/pending", false); err != nil || ok {
		t.Fatalf("a write on a stale release/pending: pushed %v, %v; want refused", ok, err)
	}
	if _, err := appendPins(g, "origin", []pin{second}, "deploy: b", 1, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, f, err := fetchPending(g, "origin"); err != nil || len(f.pins) != 2 || f.pins[0] != first || f.pins[1] != second {
		t.Fatalf("release/pending holds %+v (%v), want the first writer's entry, then the second's", f.pins, err)
	}

	// Two image workflows at once, each in its own checkout of main.
	root := t.TempDir()
	sites := []string{a, b}
	dirs := make([]string, len(sites))
	for i, site := range sites {
		dirs[i] = filepath.Join(root, fmt.Sprintf("build%d", i))
		mustGit(t, root, "clone", "--quiet", origin, dirs[i])
		writeFile(t, dirs[i], site, "tag: 1.0.2\n")
	}
	codes := make([]int, len(sites))
	logs := make([]bytes.Buffer, len(sites))
	var wg sync.WaitGroup
	for i, site := range sites {
		wg.Add(1)
		go func(i int, site string) {
			defer wg.Done()
			var out bytes.Buffer
			codes[i] = run([]string{"hold", "-workflow", testWorkflow, "-source", "HEAD", "-repo", dirs[i], "-message", "deploy: " + site, "-time", "2026-12-18T01:00:00Z", "--", site}, &out, &logs[i])
		}(i, site)
	}
	wg.Wait()
	for i := range sites {
		if codes[i] != 0 {
			t.Errorf("writer %d = %d\n%s", i, codes[i], logs[i].String())
		}
	}
	_, held, err := fetchPending(g, "origin")
	list := held.pins
	if err != nil || len(list) != 4 {
		t.Fatalf("release/pending holds %+v (%v), want the 2 earlier entries and one of each writer", list, err)
	}
	landed := map[string]string{}
	for _, p := range list[2:] {
		landed[p.Site] = p.Value
	}
	for _, site := range sites {
		if landed[site] != "tag: 1.0.2" {
			t.Errorf("the writer of %s did not land: %+v", site, list)
		}
	}
	if tree := mustGit(t, work, "ls-tree", "--name-only", "refs/release-cut/pending"); tree != pinsFile {
		t.Errorf("release/pending holds %q, want only %s", tree, pinsFile)
	}
}

// A re-run of an image workflow finds its value held already and leaves release/pending where it
// was: no second entry, no new commit.
func TestHoldRerunLeavesPendingUnmoved(t *testing.T) {
	t.Parallel()
	origin, work := scratchRemote(t)
	site := "services/a/values.yaml"
	writeFile(t, work, site, "tag: 1.0.0\n")
	commitAll(t, work, "a service")
	mustGit(t, work, "push", "--quiet", "origin", "main")
	writeFile(t, work, site, "tag: 1.0.1\n")
	hold := func(at string) string {
		var out, log bytes.Buffer
		if code := run([]string{"hold", "-workflow", testWorkflow, "-source", "HEAD", "-repo", work, "-message", "deploy: a", "-time", at, "--", site}, &out, &log); code != 0 {
			t.Fatalf("hold = %d\n%s", code, log.String())
		}
		return mustGit(t, work, "ls-remote", origin, pendingRef)
	}
	first := hold("2026-12-18T00:00:00Z")
	if again := hold("2026-12-18T00:05:00Z"); again != first {
		t.Errorf("a re-run moved release/pending: %s -> %s", first, again)
	}
	if _, f, err := fetchPending(gitRepo{dir: work}, "origin"); err != nil || len(f.pins) != 1 || len(f.lines) != 1 {
		t.Errorf("release/pending holds %+v (%v), want one entry", f.lines, err)
	}
}

// Q1: a re-run holds nothing twice only when the newest held entry of its line has the same value
// from the same source. A new value, another source, or an older writer's value held again after a
// newer one is held, so the cut applies the last value written.
func TestHoldUnheldReadsTheNewestEntry(t *testing.T) {
	e := func(value, source, at string) pin {
		return pin{Site: "services/a/values.yaml", Key: "tag", From: "1.0.0", Value: value, Source: source, Time: at}
	}
	older, newer := e("1.0.1", "s1", "2026-12-18T00:00:00Z"), e("1.0.2", "s2", "2026-12-18T00:05:00Z")
	list := []pin{newer, older} // out of order: the newest is read by time, not by place
	for _, c := range []struct {
		name  string
		entry pin
		want  int
	}{
		{"a re-run of the newest writer", e("1.0.2", "s2", "2026-12-18T00:10:00Z"), 0},
		{"the older writer again after the newer one", e("1.0.1", "s1", "2026-12-18T00:10:00Z"), 1},
		{"a new value from the same source", e("1.0.3", "s2", "2026-12-18T00:10:00Z"), 1},
		{"the same value from another source", e("1.0.2", "s3", "2026-12-18T00:10:00Z"), 1},
	} {
		if got := unheld(list, []pin{c.entry}); len(got) != c.want {
			t.Errorf("%s: unheld = %+v, want %d entries", c.name, got, c.want)
		}
	}
}

// Q1: hold moves only a value of a line. A new or removed file, a changed number of lines, or a
// change beyond the value is refused (exit 1), and release/pending is not written.
func TestHoldRefusesMoreThanAValue(t *testing.T) {
	t.Parallel()
	const site = "services/a/values.yaml"
	for _, c := range []struct {
		name, path string
		change     func(t *testing.T, work string)
	}{
		{"a new file", "services/a/extra.yaml", func(t *testing.T, work string) {
			writeFile(t, work, "services/a/extra.yaml", "tag: 1.0.0\n")
		}},
		{"a removed file", site, func(t *testing.T, work string) {
			if err := os.Remove(filepath.Join(work, site)); err != nil {
				t.Fatal(err)
			}
		}},
		{"a removed line", site, func(t *testing.T, work string) { writeFile(t, work, site, "tag: 1.0.1\n") }},
		{"more than a value", site, func(t *testing.T, work string) { writeFile(t, work, site, "tag: 1.0.1\nname: b\n") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			origin, work := scratchRemote(t)
			writeFile(t, work, site, "tag: 1.0.0\nname: a\n")
			commitAll(t, work, "a service")
			mustGit(t, work, "push", "--quiet", "origin", "main")
			c.change(t, work)
			var out, log bytes.Buffer
			code := run([]string{"hold", "-workflow", testWorkflow, "-source", "HEAD", "-repo", work, "-message", "deploy: a", "-time", "2026-12-18T00:00:00Z", "--", c.path}, &out, &log)
			if code != 1 {
				t.Errorf("hold = %d, want the refusal 1\n%s", code, log.String())
			}
			if got := mustGit(t, work, "ls-remote", origin, pendingRef); got != "" {
				t.Errorf("a refused hold wrote release/pending: %s", got)
			}
		})
	}
}

// Q1: a held line main no longer holds once (removed, or now held twice) is skipped and reported at
// the cut; the other sites are still applied.
func TestCutReportsALineMainNoLongerHoldsOnce(t *testing.T) {
	dir := t.TempDir()
	key := lineKeys(splitLines("tag: 1.0.0\n"))[0]
	writeFile(t, dir, "services/a/values.yaml", "tag: 1.0.0\ntag: 1.0.0\n")
	writeFile(t, dir, "services/b/values.yaml", "tag: 1.0.0\n")
	var pins []pin
	for _, site := range []string{"services/a/values.yaml", "services/b/values.yaml"} {
		pins = append(pins, pin{Site: site, Key: key, From: "tag: 1.0.0", Value: "tag: 1.0.1", Source: "s1", Time: "2026-12-18T00:00:00Z"})
	}
	changed, skipped, err := applyPins(dir, pins)
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 1 || changed[0] != "services/b/values.yaml" {
		t.Errorf("changed = %v, want services/b/values.yaml", changed)
	}
	if len(skipped) != 1 || !strings.Contains(skipped[0], "services/a/values.yaml") || !strings.Contains(skipped[0], "on main 0 times") {
		t.Errorf("skipped = %q, want the line of services/a/values.yaml reported", skipped)
	}
	if got, _ := fs.ReadFile(os.DirFS(dir), "services/a/values.yaml"); string(got) != "tag: 1.0.0\ntag: 1.0.0\n" {
		t.Errorf("a skipped site was written: %q", got)
	}
}

// Q1: a file main added after the last cut gets its held pin at the next cut: nothing is held as
// a file, so there is no file of release/pending that main's new file is missing from.
func TestCutAppliesAHeldPinToAFileAddedOnMain(t *testing.T) {
	t.Parallel()
	f := afterACut(t)
	const site = "services/newsvc/values.yaml"
	f.onMain(t, "feat: a new service", map[string]string{site: "image:\n  tag: 1.0.0\n"})
	writeFile(t, f.work, site, "image:\n  tag: 1.0.1\n")
	holdPins(t, f.work, "2026-12-19T06:00:00Z", "deploy: newsvc 1.0.1", site)
	sha := f.cutAt(t, nextCut)
	if got := mustGit(t, f.work, "show", sha+":"+site); got != "image:\n  tag: 1.0.1" {
		t.Errorf("%s at the cut is %q, want the held tag 1.0.1", site, got)
	}
	f.wantPins(t, 0, "")
}

// Q1: a held pin whose file main deleted is reported in the cut's message and skipped; the cut
// applies the other pins and release/pending is empty after it.
func TestCutReportsADeletedSite(t *testing.T) {
	t.Parallel()
	f := afterACut(t)
	a, b := "services/a/values.yaml", "services/b/values.yaml"
	f.onMain(t, "feat: two services", map[string]string{a: "tag: 1.0.0\n", b: "tag: 1.0.0\n"})
	writeFile(t, f.work, a, "tag: 1.0.1\n")
	writeFile(t, f.work, b, "tag: 1.0.1\n")
	holdPins(t, f.work, "2026-12-19T06:00:00Z", "deploy: a and b 1.0.1", a, b)
	mustGit(t, f.work, "rm", "--quiet", b)
	commitAll(t, f.work, "feat: service b is retired")
	mustGit(t, f.work, "push", "--quiet", "origin", "main")
	sha := f.cutAt(t, nextCut)
	if got := mustGit(t, f.work, "show", sha+":"+a); got != "tag: 1.0.1" {
		t.Errorf("%s at the cut is %q, want the held tag 1.0.1", a, got)
	}
	msg := mustGit(t, f.work, "log", "-1", "--format=%B", sha)
	for _, want := range []string{"Held pins skipped (reported, the cut applies the rest):\n", "  " + b + ": the file is no longer on main\n"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the cut's message lacks %q:\n%s", want, msg)
		}
	}
	f.wantPins(t, 0, "")
}

// Q1, the review's reproduction: a pull request changes a line of an image's file that is no
// version (the registry) between two builds. release/pending then held main's file as content,
// so it carried the other line, every cut refused and every pull request's pending-pins check
// failed. Now release/pending holds only pins.jsonl: the check passes, and the cut keeps main's
// line and applies the newest tag.
func TestHoldNeverCarriesMainsContent(t *testing.T) {
	t.Parallel()
	f := afterACut(t)
	const site = "services/api/values.yaml"
	values := func(repo, tag string) string { return "api:\n  repository: " + repo + "\n  tag: " + tag + "\n" }
	f.onMain(t, "feat: the api", map[string]string{site: values("ghcr.io/x/api", "aaaaaa1")})
	writeFile(t, f.work, site, values("ghcr.io/x/api", "aaaaaa2"))
	holdPins(t, f.work, "2026-12-19T06:00:00Z", "deploy: api aaaaaa2", site)
	f.onMain(t, "feat: the api's image moves registry", map[string]string{site: values("harbor.example/x/api", "aaaaaa1")})
	writeFile(t, f.work, site, values("harbor.example/x/api", "aaaaaa3"))
	pending := holdPins(t, f.work, "2026-12-19T07:00:00Z", "deploy: api aaaaaa3", site)
	if tree := mustGit(t, f.work, "ls-tree", "--name-only", pending); tree != pinsFile {
		t.Fatalf("release/pending holds %q, want only %s: never a file of main", tree, pinsFile)
	}

	var out, errb bytes.Buffer
	if code := run([]string{"pending-pins", "-repo", f.work}, &out, &errb); code != 0 || strings.TrimSpace(out.String()) != site {
		t.Fatalf("pending-pins on the next pull request = %d, printed %q\n%s", code, out.String(), errb.String())
	}
	got, err := os.ReadFile(filepath.Join(f.work, filepath.FromSlash(site)))
	if err != nil || string(got) != values("harbor.example/x/api", "aaaaaa3") {
		t.Errorf("the pull request is tested with %q (%v), want main's registry and the newest tag", got, err)
	}
	mustGit(t, f.work, "reset", "--hard", "--quiet")

	sha := f.cutAt(t, nextCut)
	if got := mustGit(t, f.work, "show", sha+":"+site); got != strings.TrimSpace(values("harbor.example/x/api", "aaaaaa3")) {
		t.Errorf("%s at the cut is %q, want main's registry and the newest tag", site, got)
	}
	f.wantPins(t, 0, "")
}

// Q4: the direct-pin class is computed from main, by rule: a manifest of the kit that names an
// image of ours by tag or digest. The known members are in it, a comment is not, and a new
// manifest of that shape joins it without a list to edit.
func TestDirectPinClassOnMain(t *testing.T) {
	class, err := directPinClass(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the direct-pin class on main (%d): %v", len(class), class)
	in := map[string]bool{}
	for _, site := range class {
		in[site] = true
	}
	for _, site := range []string{
		"clusters/_template/bootstrap-kit/06c-release-sync.yaml",
		"clusters/_template/bootstrap-kit/12b-sovereign-object.yaml",
		"clusters/_template/bootstrap-kit/64-bp-machine-operations.yaml",
		"clusters/_template/bootstrap-kit/99-bp-conformance.yaml",
		"clusters/_template/infrastructure/providers/infrastructure-config-kustomization.yaml",
		"clusters/_template/sovereign-region/base/seed-repo-kustomization.yaml",
	} {
		if !in[site] {
			t.Errorf("%s names an image of ours directly and is not in the class", site)
		}
	}
	if in["clusters/_template/bootstrap-kit/52-bp-guacamole.yaml"] {
		t.Error("52-bp-guacamole.yaml names an image of ours only in a comment and is in the class")
	}
	for _, c := range []struct {
		site, content string
		want          bool
	}{
		{"clusters/_template/x.yaml", "images:\n- name: ghcr.io/openova-io/x\n  newTag: abc1234\n", true},
		{"clusters/_template/x.yaml", "image: ghcr.io/openova-io/x:1.2.3\n", true},
		{"clusters/_template/x.yaml", "image: ghcr.io/openova-io/x@sha256:" + strings.Repeat("a", 64) + "\n", true},
		{"clusters/_template/x.yaml", "# image: ghcr.io/openova-io/x:1.2.3\n", false},
		{"clusters/_template/x.yaml", "url: oci://ghcr.io/openova-io\nversion: 1.2.3\n", false},
		{"clusters/_template/x.yaml", "image: ghcr.io/openova-io/x\n", false},
		{"clusters/_template/README.md", "image: ghcr.io/openova-io/x:1.2.3\n", false},
		{"platform/x/chart/values.yaml", "image: ghcr.io/openova-io/x:1.2.3\n", false},
		// T5, the rule: a `tag:` key beside an `image:`/`repository:` key that names an image of
		// ours is a direct pin (99-bp-conformance's tag line); beside another registry's image, or
		// a git ref, it is not.
		{"clusters/_template/x.yaml", "    image:\n      repository: ghcr.io/openova-io/openova/conformance\n      tag: \"3cdd10a\"\n", true},
		{"clusters/_template/x.yaml", "image:\n  tag: \"1.2.3\"\n  repository: ghcr.io/openova-io/x\n", true},
		{"clusters/_template/x.yaml", "image:\n  repository: docker.io/openbao/openbao\n  tag: \"2.1.0\"\n", false},
		{"clusters/_template/x.yaml", "ref:\n  tag: v1.2.3\nurl: https://github.com/openova-io/openova\n", false},
	} {
		if got := directPin(c.site, c.content); got != c.want {
			t.Errorf("directPin(%s, %q) = %v, want %v", c.site, c.content, got, c.want)
		}
	}
	text, err := os.ReadFile(filepath.Join(repoRoot(t), "clusters/_template/bootstrap-kit/99-bp-conformance.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	// The tag line is found in the file by its place (the `tag:` key beside the
	// conformance image's `repository:`), never by its value: every release
	// re-pins it (9521dc3da6 moved 3cdd10a to 1945456), so a tag written here
	// goes stale on main by itself.
	lines := strings.Split(string(text), "\n")
	repoAt, tagAt := conformanceTagLine(t, lines)
	t.Logf("the conformance tag on main: %s", lines[tagAt])
	if !pinLines(lines)[tagAt] {
		t.Errorf("the tag line of 99-bp-conformance.yaml (%q) is not a pin line of the class", lines[tagAt])
	}
	// Known answer: the same file with the image named in another registry has
	// no pin on that line, so the check above can fail.
	other := append([]string(nil), lines...)
	other[repoAt] = strings.Replace(other[repoAt], "ghcr.io/openova-io/", "docker.io/elsewhere/", 1)
	if pinLines(other)[tagAt] {
		t.Errorf("the tag line beside another registry's image is a pin line: %q", other[tagAt])
	}
}

// conformanceTagLine finds, in 99-bp-conformance.yaml, the one `repository:`
// line naming the conformance image and the one `tag:` key of the same
// mapping (same indentation, no shallower line between). A file of another
// shape fails the test rather than passing it with nothing compared.
func conformanceTagLine(t *testing.T, lines []string) (repoAt, tagAt int) {
	t.Helper()
	indent := func(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }
	repoAt, tagAt = -1, -1
	for i, l := range lines {
		if s := strings.TrimSpace(l); strings.HasPrefix(s, "repository:") && strings.HasSuffix(s, "/conformance") {
			if repoAt >= 0 {
				t.Fatalf("two repository lines of the conformance image: %d and %d", repoAt+1, i+1)
			}
			repoAt = i
		}
	}
	if repoAt < 0 {
		t.Fatal("99-bp-conformance.yaml names no conformance image repository")
	}
	in := indent(lines[repoAt])
	for _, step := range []int{-1, 1} {
		for i := repoAt + step; i >= 0 && i < len(lines); i += step {
			s := strings.TrimSpace(lines[i])
			if s == "" || strings.HasPrefix(s, "#") {
				continue
			}
			if indent(lines[i]) < in {
				break
			}
			if indent(lines[i]) == in && strings.HasPrefix(s, "tag:") {
				if tagAt >= 0 {
					t.Fatalf("two tag keys beside the conformance image: %d and %d", tagAt+1, i+1)
				}
				tagAt = i
			}
		}
	}
	if tagAt < 0 || strings.Trim(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[tagAt]), "tag:")), `"'`) == "" {
		t.Fatal("99-bp-conformance.yaml has no tag value beside the conformance image")
	}
	return repoAt, tagAt
}

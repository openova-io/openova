package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	programFile          = "core/cmd/sovereign-ops/main.go"
	contentContainerfile = "FROM go AS program\nCOPY core/cmd/sovereign-ops/ ./\nCOPY infra/providers/ /src/infra/providers/\nFROM scratch\nCOPY --from=program /out/ /\n"
	otherDigest          = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

func builtFromText(commit, digest string) string {
	return "# the build writes it\nbuiltFrom: \"" + commit + "@" + digest + "\"\n"
}

// push commits the files to main as one change; the fixture's head moves to it.
func (f *fixture) push(t *testing.T, msg string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		writeFile(t, f.work, name, text)
	}
	f.p = commitAll(t, f.work, msg)
	mustGit(t, f.work, "push", "--quiet", "origin", "main")
}

// builtFrom puts the pin of a build on main: digest was built from commit.
func (f *fixture) builtFrom(t *testing.T, commit, digest string) {
	t.Helper()
	f.push(t, "the pin of a build", map[string]string{"infra/node-content/pin.yaml": builtFromText(commit, digest)})
}

// A program that changed under an unchanged content version refuses the cut, with the file, the
// commit and the build named and nothing published; a change that is not in the content does not.
func TestCutRefusesNodeContentOlderThanWhatItIsBuiltFrom(t *testing.T) {
	needTools(t, "bash")
	const newer = "package main\n\n// a newer first-boot program\n"
	for _, c := range []struct {
		name  string
		after func(t *testing.T, f *fixture)
		want  int
		says  []string
	}{
		{"nothing changed", func(*testing.T, *fixture) {}, 0, nil},
		{"the program changed", func(t *testing.T, f *fixture) {
			f.push(t, "feat: a newer program", map[string]string{programFile: newer})
		}, 1, []string{programFile, "feat: a newer program", nodeContentBuild}},
		{"a pack's Terraform file came", func(t *testing.T, f *fixture) {
			f.push(t, "feat: a pack", map[string]string{"infra/providers/cloud/main.tf": "# user\n"})
		}, 1, []string{"infra/providers/cloud/main.tf", "feat: a pack", nodeContentBuild}},
		{"the assembly changed", func(t *testing.T, f *fixture) {
			f.push(t, "feat: another assembly", map[string]string{"infra/node-content/Containerfile": contentContainerfile + "LABEL a=b\n"})
		}, 1, []string{"infra/node-content/Containerfile", nodeContentBuild}},
		{"changes beside the content", func(t *testing.T, f *fixture) {
			f.push(t, "test: beside it", map[string]string{
				"core/cmd/sovereign-ops/main_test.go": "package main\n",
				"core/cmd/sovereign-ops-other/a.go":   "package main\n",
				"infra/providers/cloud/README.md":     "text\n",
				"infra/providers/cloud/boot.tftpl":    "text\n",
				"infra/node-content/notes.yaml":       "a: b\n",
			})
		}, 0, nil},
		{"a change that was taken back", func(t *testing.T, f *fixture) {
			f.push(t, "feat: a newer program", map[string]string{programFile: newer})
			f.push(t, "revert: the newer program", map[string]string{programFile: "package main\n"})
		}, 0, nil},
		{"a change whose build is held", func(t *testing.T, f *fixture) {
			f.push(t, "feat: a newer program", map[string]string{programFile: newer})
			writeFile(t, f.work, nodeContentValues, "app: 1.0.0\n"+nodeContentPinValues(otherDigest, "v1.35.10-k3s1-1"))
			writeFile(t, f.work, "infra/node-content/pin.yaml", builtFromText(f.p, otherDigest))
			holdPins(t, f.work, "2026-12-18T00:00:01Z", "deploy: node content", nodeContentValues, "infra/node-content/pin.yaml")
		}, 0, nil},
		{"the commit of another build", func(t *testing.T, f *fixture) { f.builtFrom(t, f.p, otherDigest) }, 1, []string{"different builds"}},
		{"a pin of another shape", func(t *testing.T, f *fixture) { f.builtFrom(t, f.p[:7], fixtureDigest) }, 1, []string{"not <commit>@sha256:"}},
		{"no pin file", func(t *testing.T, f *fixture) {
			mustGit(t, f.work, "rm", "--quiet", "infra/node-content/pin.yaml")
			f.push(t, "no pin", nil)
		}, 1, []string{"from which commit"}},
		{"a commit off main", func(t *testing.T, f *fixture) {
			off := mustGit(t, f.work, "commit-tree", f.p+"^{tree}", "-p", f.p, "-m", "off main")
			f.builtFrom(t, off, fixtureDigest)
		}, 1, []string{"not in the history"}},
		{"a commit nobody has", func(t *testing.T, f *fixture) {
			f.builtFrom(t, strings.Repeat("1", 40), fixtureDigest)
		}, 2, []string{"whole history"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, ft := cutFixture(t, nodeContentPR(t, needsContent, fixtureDigest, "v1.35.10-k3s1-1"), "1.0.0"), newFakeTools()
			f.builtFrom(t, f.p, fixtureDigest)
			c.after(t, f)
			code, sha, log := batchE2E(t, f, ft)
			if code != c.want {
				t.Fatalf("exit %d, want %d", code, c.want)
			}
			for _, s := range c.says {
				if !strings.Contains(log, s) {
					t.Errorf("the refusal does not name %q", s)
				}
			}
			if c.want != 0 && (len(ft.pushes) != 0 || f.ref(t, "main") != f.p) {
				t.Errorf("a refused cut published %v and left main at %s", ft.pushes, f.ref(t, "main"))
			}
			judged := f.p
			if c.want == 0 {
				judged = sha // with the held pin applied, as release-candidate.sh cut --commit gets it
			}
			var out, errb bytes.Buffer
			if got := run([]string{"node-content", "-repo", f.work, "-commit", judged}, &out, &errb); got != c.want {
				t.Errorf("node-content of the commit: exit %d, want %d: %s", got, c.want, errb.String())
			}
		})
	}
}

// Two builds move the builtFrom line past each other when a cut applies the first while the second
// runs. The second gives the digest its checkout named (its change was taken back): merged value by
// value the line would pair the second's commit with the first's digest.
func TestBuiltFromIsAppliedWhole(t *testing.T) {
	line := func(c, d string) string {
		return `builtFrom: "` + strings.Repeat(c, 40) + "@sha256:" + strings.Repeat(d, 64) + `"`
	}
	base, first, second := line("a", "0"), line("b", "1"), line("c", "0")
	if got, err := mergeLine(first, base, second); err != nil || got != second {
		t.Errorf("mergeLine = %q, %v; want the second build's line whole", got, err)
	}
}

func TestContentSources(t *testing.T) {
	got, err := contentSources(contentContainerfile)
	if err != nil || strings.Join(got, " ") != "core/cmd/sovereign-ops/ infra/providers/" {
		t.Errorf("sources %v, %v", got, err)
	}
	for _, l := range []string{"COPY --chmod=0755 a /b", `COPY ["a", "/b"]`, "COPY a/* /b/", "COPY a \\", "ADD a /b", "FROM scratch"} {
		if got, err := contentSources(l + "\n"); err == nil {
			t.Errorf("%q is read as %v; a form that is not read must be an error", l, got)
		}
	}
}

// What the cut holds against this repository's own build: each source the Containerfile copies
// starts the build when it changes (else a cut would ask for a build that nothing started), and no
// file that is judged as beside the content is embedded in the program.
func TestThisRepositoryBuildsTheContentFromWhatIsJudged(t *testing.T) {
	root := repoRoot(t)
	read := func(name string) string {
		text, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name))) // #nosec G304 -- a path of the repository
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	sources, err := contentSources(read(nodeContentImage))
	if err != nil {
		t.Fatal(err)
	}
	push, _, ok := strings.Cut(read(nodeContentBuild), "\n  pull_request:")
	if !ok {
		t.Fatalf("%s: no pull_request after push", nodeContentBuild)
	}
	var starts []string
	for _, m := range regexp.MustCompile(`(?m)^      - '([^']+)'$`).FindAllStringSubmatch(push, -1) {
		starts = append(starts, m[1])
	}
	if !strings.Contains(push, "\n      - '!"+nodeContentPin+"'\n") {
		t.Errorf("%s: a push of %s alone starts the build, so every cut that applies a pin would make the next one", nodeContentBuild, nodeContentPin)
	}
	for _, s := range append(sources, nodeContentImage) {
		covered := false
		for _, p := range starts {
			folder, isFolder := strings.CutSuffix(p, "**")
			covered = covered || p == s || isFolder && strings.HasPrefix(s, folder) ||
				packFile.MatchString(s) && p == s+"**/*.tf"
		}
		if !covered {
			t.Errorf("%s copies %s, and no push path of %s starts the build for it (%v)", nodeContentImage, s, nodeContentBuild, starts)
		}
	}

	embed := regexp.MustCompile(`(?m)^//go:embed (.+)$`)
	seen := 0
	for _, s := range sources {
		err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(s)), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			text, err := os.ReadFile(filepath.Clean(p))
			if err != nil {
				return err
			}
			for _, m := range embed.FindAllStringSubmatch(string(text), -1) {
				for _, f := range strings.Fields(m[1]) {
					seen++
					if strings.ContainsAny(f, "*?[") || notInContent.MatchString("/"+f+"/") || notInContent.MatchString("/"+f) {
						t.Errorf("%s embeds %s: the cut could judge a file of it as beside the content", p, f)
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if seen == 0 {
		t.Error("no go:embed was read; the program embeds files")
	}
}

// The build's own step writes the pin: run on a copy of the files, it names the commit it runs on
// with the digest, the writer holds every line it moved, and the cut's rules take the result.
func TestTheBuildRecordsWhatItBuiltFrom(t *testing.T) {
	needTools(t, "bash", "sed", "grep")
	setGitEnv(t)
	_, work := scratchRemote(t)
	root := repoRoot(t)
	files := []string{nodeContentValues, nodeContentManifest, nodeContentImage, nodeContentPin}
	for _, name := range files {
		text, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name))) // #nosec G304 -- a path of the repository
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, work, name, string(text))
	}
	head := commitAll(t, work, "main")
	mustGit(t, work, "push", "--quiet", "origin", "main")

	workflow, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(nodeContentBuild))) // #nosec G304 -- a path of the repository
	if err != nil {
		t.Fatal(err)
	}
	_, step, ok := strings.Cut(string(workflow), "      - name: Record the artifact digest in the manifest\n")
	_, step, ok2 := strings.Cut(step, "        run: |\n")
	script, _, ok3 := strings.Cut(step, "\n\n")
	if !ok || !ok2 || !ok3 {
		t.Fatalf("%s: the step that records the pin is not read", nodeContentBuild)
	}
	cmd := command(work, "bash", "-e", "-c", strings.ReplaceAll(script, "\n          ", "\n"))
	cmd.Env = append(os.Environ(), "DIGEST="+otherDigest)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the step: %v\n%s", err, out)
	}

	_, rest, ok := strings.Cut(string(workflow), "        uses: ./.github/actions/deploy-bump\n")
	_, rest, ok2 = strings.Cut(rest, "          paths: |\n")
	paths, _, ok3 := strings.Cut(rest, "          commit-message:")
	if !ok || !ok2 || !ok3 {
		t.Fatalf("%s: the paths of the pin's writer are not read", nodeContentBuild)
	}
	holdPins(t, work, "2026-12-18T00:00:00Z", "deploy: node content", strings.Fields(paths)...)
	_, held, err := fetchPending(gitRepo{dir: work}, "origin")
	if err != nil {
		t.Fatal(err)
	}
	if _, skipped, err := applyPins(work, held.pins); err != nil || len(skipped) != 0 {
		t.Fatalf("the held pins: skipped %v, %v", skipped, err)
	}
	pin, err := os.ReadFile(filepath.Join(work, filepath.FromSlash(nodeContentPin))) // #nosec G304 -- the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	if got, err := oneValue(string(pin), nodeContentPin, builtFromLine); err != nil || got != head+"@"+otherDigest {
		t.Errorf("builtFrom %q, %v; want %s@%s", got, err, head, otherDigest)
	}
	after := commitAll(t, work, "the cut")
	if err := checkNodeContent(gitRepo{dir: work}, after, after); err != nil {
		t.Errorf("the pin of a build of main's head is refused: %v", err)
	}
}

// A rebuild of later code that ends in the digest already pinned moves the line builtFrom alone. That
// line names the digest, so the judgment of the images learns the commit of the rebuild from it.
func TestARebuildThatMovesBuiltFromAloneIsASource(t *testing.T) {
	setGitEnv(t)
	_, work := scratchRemote(t)
	line := func(commit string) string { return "builtFrom: \"" + commit + "@" + otherDigest + "\"\n" }
	writeFile(t, work, "app.go", "package main\n")
	first := commitAll(t, work, "the first build")
	writeFile(t, work, nodeContentPin, line(first))
	later := commitAll(t, work, "later code")
	mustGit(t, work, "push", "--quiet", "origin", "main")
	writeFile(t, work, nodeContentPin, line(later))
	holdPins(t, work, "2026-12-18T00:00:00Z", "deploy: node content", nodeContentPin)
	at, _, err := fetchPending(gitRepo{dir: work}, "origin")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := heldSources(gitRepo{dir: work}, []string{at}); err != nil || len(got[otherDigest]) == 0 || got[otherDigest][0] != later {
		t.Errorf("the sources of the digest are %q, %v; want %s first", got[otherDigest], err, later)
	}
}

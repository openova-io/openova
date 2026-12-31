package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// chartOf is the Chart.yaml of a version a cut published with the content hash.
func chartOf(name, version, hash string) []byte {
	return []byte("apiVersion: v2\nname: " + name + "\nversion: " + version + "\nannotations:\n  openova.io/content-hash: \"" + hash + "\"\n")
}

// A list of versions that lacks one the registry holds is not whole: a version chosen from it may
// be published already. The cut stops before it publishes anything and names the chart, on a dry
// run too.
func TestCutRefusesAShortListOfVersions(t *testing.T) {
	needTools(t, "bash")
	other := strings.Repeat("0", 64)
	for _, c := range []struct {
		name string
		set  func(*fakeTools)
		want string
	}{
		{"it lacks the version main has", func(ft *fakeTools) {
			ft.packages["bp-catalyst-platform"]["1.3.9"] = chartOf("bp-catalyst-platform", "1.3.9", other)
			ft.unlisted = map[string]map[string]bool{"bp-catalyst-platform": {"1.4.0": true}}
		}, "the versions of bp-catalyst-platform is not whole: it lacks 1.4.0"},
		{"it lacks the version it leads to", func(ft *fakeTools) {
			ft.packages["bp-catalyst-platform"]["1.4.1"] = chartOf("bp-catalyst-platform", "1.4.1", other)
			ft.unlisted = map[string]map[string]bool{"bp-catalyst-platform": {"1.4.1": true}}
		}, "holds bp-catalyst-platform 1.4.1 already"},
	} {
		for _, flags := range [][]string{{"-dry-run"}, nil} {
			t.Run(c.name+strings.Join(flags, ""), func(t *testing.T) {
				f, ft := cutFixture(t, e2ePR(t), "1.0.0"), newFakeTools()
				c.set(ft)
				code, _, log := batchE2E(t, f, ft, flags...)
				if code != 1 || !strings.Contains(log, c.want) || len(ft.pushes) != 0 || f.ref(t, "main") != f.p {
					t.Errorf("exit %d, pushed %v, main %s; want 1, nothing, %s and %q in the log", code, ft.pushes, f.ref(t, "main"), f.p, c.want)
				}
			})
		}
	}
}

// A cut that published the umbrella and stopped, then a cut whose list of versions does not name
// what the first pushed: the version is used again, never pushed twice.
func TestCutNeverPushesAVersionTwice(t *testing.T) {
	needTools(t, "bash")
	f, ft := cutFixture(t, e2ePR(t), "1.0.0"), newFakeTools()
	ft.failAttest = 2 // the umbrella's
	if code, _, _ := batchE2E(t, f, ft); code != 2 || ft.pushes["bp-catalyst-platform"] != 1 {
		t.Fatalf("the first cut: exit %d, pushed %v; want it to stop behind the umbrella's push", code, ft.pushes)
	}
	ft.failAttest = 0
	ft.unlisted = map[string]map[string]bool{"bp-catalyst-platform": {"1.4.1": true}}
	first := string(ft.packages["bp-catalyst-platform"]["1.4.1"])
	if code, _, _ := batchE2E(t, f, ft); code != 0 {
		t.Fatalf("the second cut: exit %d, want 0", code)
	}
	if ft.pushes["bp-catalyst-platform"] != 1 || string(ft.packages["bp-catalyst-platform"]["1.4.1"]) != first {
		t.Errorf("the umbrella's 1.4.1 was pushed %d times, want once", ft.pushes["bp-catalyst-platform"])
	}
}

// The registry is read for the version right before the push: one that another run published after
// the version was chosen is not replaced. With this content it is signed, with other content the
// cut stops and names the chart.
func TestPublishReadsTheRegistryRightBeforeThePush(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustGit(t, dir, "init", "--quiet")
	writeFile(t, dir, appDir+"/Chart.yaml", "apiVersion: v2\nname: bp-app\nversion: 1.0.1\n")
	commitAll(t, dir, "app")
	mine := strings.Repeat("ef", 32)
	for _, c := range []struct {
		name, theirs string
		refused      bool
	}{{"the same content", mine, false}, {"other content", strings.Repeat("0", 64), true}} {
		ft := newFakeTools()
		ft.onPackage = func(name, version string) { ft.packages[name][version] = chartOf(name, version, c.theirs) }
		reg := ociRegistry{repo: testRepo, org: "openova-io", signKey: "env://RELEASE_KEY", syft: "syft", tmp: t.TempDir(), run: ft.runner()}
		err := reg.Publish(dir, appDir, "1.0.1", mine)
		var r refusal
		if c.refused != errors.As(err, &r) || (!c.refused && err != nil) || (c.refused && !strings.Contains(err.Error(), "bp-app 1.0.1")) {
			t.Errorf("%s: Publish = %v, want a refusal that names the chart: %v", c.name, err, c.refused)
		}
		if ft.pushes["bp-app"] != 0 || (ft.attests == 1) == c.refused {
			t.Errorf("%s: %d pushes and %d attestations", c.name, ft.pushes["bp-app"], ft.attests)
		}
	}
}

// A new chart that a cut published and could not sign is signed by the next cut: its pin is
// satisfied and it is in no release set, so nothing else names it. A cut after that signs nothing.
func TestCutSignsAPinnedChartAnEarlierCutLeftUnsigned(t *testing.T) {
	needTools(t, "bash")
	f, ft := cutFixture(t, newChartPR(t), "1.0.0"), newFakeTools()
	ft.failAttest = 2 // bp-new's, after bp-app's
	if code, _, _ := batchE2E(t, f, ft); code != 2 || ft.pushes["bp-new"] != 1 {
		t.Fatalf("the first cut: exit %d, pushed %v", code, ft.pushes)
	}
	image := " ghcr.io/openova-io/bp-new@" + digestOf(ft.packages["bp-new"]["0.1.0"])
	attested := func() int {
		n := 0
		for _, l := range ft.log {
			if strings.HasPrefix(l, "cosign attest ") && strings.HasSuffix(l, image) {
				n++
			}
		}
		return n
	}
	ft.failAttest, ft.log = 0, nil
	code, _, log := batchE2E(t, f, ft, "-dry-run")
	if code != 0 || !strings.Contains(log, "dry run: bp-new 0.1.0 would be signed again") || attested() != 0 {
		t.Errorf("the dry run: exit %d, %d attestations; want it to say bp-new is signed again", code, attested())
	}
	code, sha, _ := batchE2E(t, f, ft)
	if code != 0 || attested() != 1 || ft.pushes["bp-new"] != 1 {
		t.Fatalf("the second cut: exit %d, bp-new attested %d times and pushed %d times; want 0, once, once", code, attested(), ft.pushes["bp-new"])
	}
	if msg := mustGit(t, f.work, "log", "-1", "--format=%B", sha); !strings.Contains(msg, "\nSigned (published by a cut that stopped before the signature):\n  bp-new 0.1.0\n") {
		t.Errorf("the cut's message does not say what it signed:\n%s", msg)
	}
	ft.log = nil
	if code, _, _ := batchE2E(t, f, ft); code != 0 || ft.count("cosign ") != 0 {
		t.Errorf("a cut of a signed release: exit %d, %d signatures; want none", code, ft.count("cosign "))
	}
}

// On the repository's runner (its push mode) the cut starts only when the job image's gh says it
// reads every page of a chart's versions; an image built before that has no answer.
func TestCutRefusesAJobImageWithTheOnePageReader(t *testing.T) {
	needTools(t, "bash")
	for _, c := range []struct {
		name, mode, reader string
		want               int
	}{
		{"an image without the answer", "/ownci-dispatch", "", 1},
		{"an image that names another ability", "/ownci-dispatch", "another", 1},
		{"an image that reads every page", "/ownci-dispatch", "another\n" + tagReaderWord, 0},
		{"no push mode: the GitHub CLI follows the pages", "", "", 0},
	} {
		for _, flags := range [][]string{{"-dry-run"}, nil} {
			t.Run(c.name+strings.Join(flags, ""), func(t *testing.T) {
				f, ft := cutFixture(t, e2ePR(t), "1.0.0"), newFakeTools()
				t.Setenv(runnerPushMode, c.mode)
				ft.reader = c.reader
				code, _, log := batchE2E(t, f, ft, flags...)
				if code != c.want || (c.want == 1) != strings.Contains(log, "scripts/ci-runner/install.sh") {
					t.Errorf("exit %d, want %d, with install.sh named when refused", code, c.want)
				}
				if c.want == 1 && len(ft.pushes)+ft.probes != 0 {
					t.Errorf("a refused cut pushed %v and %d probes", ft.pushes, ft.probes)
				}
			})
		}
	}
}

// cutGuards are the guards of scripts/release-candidate.sh, in their order.
func cutGuards(t *testing.T) []string {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", "release-candidate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	_, guards, _ := strings.Cut(string(text), "\nCUT_GUARDS='")
	guards, _, _ = strings.Cut(guards, "'\n")
	return strings.Split(guards, "\n")
}

// A rehearsal shows an incoherent release: the coherence check is one of the guards that judge the
// cut's commit before its first publish, on a dry run too. The slowest guard is the last one.
func TestTheCutRunsTheCoherenceCheckBeforeThePush(t *testing.T) {
	guards := cutGuards(t)
	if !contains(guards, "bash scripts/check-train-coherent.sh --no-ghcr --no-fetch >&2") {
		t.Errorf("CUT_GUARDS lacks scripts/check-train-coherent.sh: %q", guards)
	}
	if last := guards[len(guards)-1]; !strings.Contains(last, "check-release-lockstep-writer.py") {
		t.Errorf("the last guard is %q, want the slowest: a refusal of another comes sooner", last)
	}
}

// imagedPR is a pull request that brings a chart whose Chart.yaml names the image.
func imagedPR(image string) map[string]string {
	return map[string]string{
		"core/cmd/sovereign-ops/main.go": "package main\n",
		appDir + "/templates/app.yaml":   "kind: Deployment\nimage: " + image + "\n",
	}
}

// FND-652: the cut judges the whole release of its commit before its first publish. A chart that
// names an image that does not exist refuses the cut with the chart and the image, and nothing is
// published or pushed. The guard is the line of scripts/release-candidate.sh itself. A stand-in of
// go answers for the builder: it reads each chart of CUT_PUBLISHES at the commit named beside it, as
// the builder does, and knows the one image that exists.
func TestTheCutRefusesAChartWithAnImageThatDoesNotExist(t *testing.T) {
	needTools(t, "bash")
	var builder []string
	for _, g := range cutGuards(t) {
		if strings.Contains(g, "release-build") {
			builder = append(builder, g)
		}
	}
	if len(builder) != 1 {
		t.Fatalf("CUT_GUARDS runs the release builder %d times, want once: %q", len(builder), builder)
	}
	bin := t.TempDir()
	writeFile(t, bin, "go", `#!/bin/sh
case "$*" in *" --tofu-providers") exit 0 ;; esac
[ "$GOTOOLCHAIN $1 $2 $3 $4 $5 $6 $7 $8 $9" = "auto run . release-build --repo ../../.. --commit $CUT_COMMIT --version 0.0.0" ] || exit 9
shift 9
[ "$#" = 2 ] && [ "$1" = --before-publish ] || exit 8
printf '%s\n' "$2" | while read -r name version dir commit; do
  image="$(git -C ../../.. show "$commit:$dir/templates/app.yaml" 2>/dev/null | sed -n 's/^image: //p')"
  case "$image" in "" | ghcr.io/fixture/there:1) continue ;; esac
  echo "$name $version: $image: the registry does not hold it"
  exit 1
done
`)
	if err := os.Chmod(filepath.Join(bin, "go"), 0o700); err != nil { //nolint:gosec // G302: the stand-in go the guard runs, so executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, c := range []struct {
		image   string
		refused bool
	}{{"ghcr.io/fixture/there:1", false}, {"ghcr.io/fixture/gone:1", true}} {
		t.Run(c.image, func(t *testing.T) {
			f := cutFixture(t, imagedPR(c.image), "1.0.0")
			o := f.options(t)
			var log bytes.Buffer
			o.guards, o.stderr = builder, &log
			_, err := cut(o)
			if !c.refused {
				if err != nil || len(f.reg.order) != 2 {
					t.Fatalf("cut returned %v and published %q, want both charts published\n%s", err, f.reg.order, log.String())
				}
				return
			}
			var r refusal
			if !errors.As(err, &r) {
				t.Errorf("cut returned %v, want a refusal", err)
			}
			if !strings.Contains(log.String(), "bp-app 1.0.1: "+c.image) {
				t.Errorf("the log does not name the chart and the image:\n%s", log.String())
			}
			if main := f.ref(t, "main"); main != f.p || len(f.reg.order) != 0 {
				t.Errorf("main is %s (was %s), published %q; want nothing pushed or published", main, f.p, f.reg.order)
			}
		})
	}
}

// CUT_PUBLISHES names each chart with the commit it is packaged from: the cut's own, or the earlier
// cut that is completed. A version that is only signed is in the registry and is not named.
func TestPublishesNamesTheChartsOnlyTheCutPushes(t *testing.T) {
	p := &plan{jobs: []job{{at: "c1", dir: "platform/a/chart", name: "bp-a", version: "1.0.1"},
		{dir: "platform/b/chart", name: "bp-b", version: "2.0.0", signOnly: true}, {dir: appDir, name: "bp-app", version: "1.0.2"}}}
	want := "bp-a 1.0.1 platform/a/chart c1\nbp-app 1.0.2 " + appDir + " c2"
	if got := p.publishes("c2"); got != want {
		t.Errorf("publishes = %q, want %q", got, want)
	}
}

// A head of main that needs no commit of the cut is judged like one that does, and so is a head that
// is itself a cut: every cut runs the guards on the one commit it takes.
func TestCutWithNothingToWriteJudgesTheHead(t *testing.T) {
	f := cutFixture(t, appPR, "1.0.0")
	f.writer(t)
	o := f.signed(t)
	sha, err := cut(o)
	if err != nil {
		t.Fatal(err)
	}
	o.guards = []string{`test -z "$CUT_PUBLISHES"`}
	if again, err := cut(o); err != nil || again != sha {
		t.Errorf("a cut on a whole cut returned %s, %v; want %s and no chart to publish", again, err, sha)
	}
	o.guards = []string{"exit 3"}
	var r refusal
	if _, err := cut(o); !errors.As(err, &r) {
		t.Errorf("a cut on a cut whose guard refuses: %v, want its refusal", err)
	}
	mustGit(t, f.work, "reset", "--quiet", "--hard", sha)
	f.onMain(t, "docs: a page", map[string]string{"docs/page.md": "a page\n"})
	if _, err := cut(o); !errors.As(err, &r) {
		t.Errorf("a head the guards never judged: %v, want their refusal", err)
	}
}

// SOV-672: a listed OpenTofu provider package that the origin lacks, or that could not be read
// there, stops the cut before its first publish, and the log names it. The guard is the line of
// scripts/release-candidate.sh itself; a stand-in of go answers for the release builder.
func TestTheCutAsksForTheProviderPackagesBeforeThePush(t *testing.T) {
	needTools(t, "bash")
	const line = "cd core/cmd/sovereign-ops && GOTOOLCHAIN=auto CGO_ENABLED=0 go run . release-build --repo ../../.. --commit \"$CUT_COMMIT\" --version 0.0.0 --before-publish \"$CUT_PUBLISHES\" >&2"
	if guards := cutGuards(t); !contains(guards, line) { // the whole builder asks for them too
		t.Fatalf("CUT_GUARDS does not ask for the provider packages: %q", guards)
	}
	bin := t.TempDir()
	writeFile(t, bin, "go", `#!/bin/sh
[ "$GOTOOLCHAIN $*" = "auto run . release-build --repo ../../.. --commit $CUT_COMMIT --version 0.0.0 --before-publish $CUT_PUBLISHES" ] || exit 9
[ "$(git -C ../../.. rev-parse HEAD)" = "$CUT_COMMIT" ] || exit 8
echo "$ANSWER"
exit "$CODE"
`)
	if err := os.Chmod(filepath.Join(bin, "go"), 0o700); err != nil { //nolint:gosec // G302: the stand-in go the guard runs, so executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, c := range []struct {
		name, answer, code string
		refused            bool
	}{
		{"all there", "the origin holds all 7 listed OpenTofu provider packages", "0", false},
		{"absent", "acme/shared 1.0.0 linux/amd64: the origin does not hold it", "1", true},
		{"not read", "acme/shared 1.0.0 linux/amd64: not read at the origin, so not known to be there", "75", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("ANSWER", c.answer)
			t.Setenv("CODE", c.code)
			f := cutFixture(t, appPR, "1.0.0")
			f.onMain(t, "feat: the release builder", map[string]string{"core/cmd/sovereign-ops/main.go": "package main\n"})
			before := f.ref(t, "main")
			o := f.options(t)
			var log bytes.Buffer
			o.guards, o.stderr = []string{line}, &log
			_, err := cut(o)
			if !strings.Contains(log.String(), c.answer) {
				t.Errorf("the log lacks the builder's words %q:\n%s", c.answer, log.String())
			}
			if !c.refused {
				if err != nil || len(f.reg.order) == 0 {
					t.Fatalf("cut returned %v and published %q, want the cut to go on", err, f.reg.order)
				}
				return
			}
			var r refusal
			if !errors.As(err, &r) {
				t.Fatalf("cut returned %v, want a refusal", err)
			}
			if main := f.ref(t, "main"); main != before || len(f.reg.order) != 0 {
				t.Errorf("main is %s (was %s), published %q; want nothing pushed or published", main, before, f.reg.order)
			}
		})
	}
}

// The registry gives 1000 tags a page: the runner's answer to the packages API follows the pages,
// or the version of a chart with more versions looks unpublished. A page that is not whole fails
// the read: a shorter list is never given as the list.
func TestRunnerReadsEveryPageOfTheTags(t *testing.T) {
	needTools(t, "sh", "jq", "sed", "grep")
	dir := t.TempDir()
	// Three pages; PAGE2 says how the second one arrives, LINK2 what it names as the next.
	curl := "#!/bin/sh\n" + `for a; do url="$a"; done
while [ $# -gt 0 ]; do case "$1" in -D) head="$2"; shift ;; -o) out="$2"; shift ;; esac; shift; done
page() { printf 'HTTP/2 200 \r\n%b\r\n' "$1" > "$head"; printf '%s' "$2" > "$out"; }
case "$url" in
  https://ghcr.io/token*) echo '{"token":"t"}'; exit 0 ;;
  *"/bp-none/"*) : > "$head"; : > "$out"; printf 404; exit 0 ;;
  *"/bp-empty/"*) page '' '{"name":"bp-empty","tags":null}' ;;
  *last=2*) page '' '{"tags":["1.0.3"]}' ;;
  *last=1*)
    link="link: </v2/openova-io/bp-new/tags/list?last=2&n=1000>; rel=\"next\"\r\n"
    case "$PAGE2" in
      whole) page "$link" '{"tags":["1.0.2"]}' ;;
      cut) page "$link" '{"tags":["1.0.2"]}'; printf 200; exit 18 ;;
      half) page "$link" '{"tags":["1.0.2","1.0' ;;
      html) page "$link" '<html>busy</html>' ;;
      nothing) page "$link" '' ;;
      error) page "$link" '{"errors":[{"code":"DENIED"}]}' ;;
      shape) page "$link" '{"tags":"1.0.2"}' ;;
      loop) page 'link: </v2/openova-io/bp-new/tags/list?last=1&n=1000>; rel="next"\r\n' '{"tags":["1.0.2"]}' ;;
      link) page 'link: rel="next"\r\n' '{"tags":["1.0.2"]}' ;;
      lost) printf 000; exit 6 ;;
      *) page "$link" '{"tags":[]}'; printf '%s' "$PAGE2"; exit 0 ;;
    esac ;;
  *) page 'Link: </v2/openova-io/bp-new/tags/list?last=1&n=1000>; rel="next"\r\n' '{"tags":["1.0.1"]}' ;;
esac
printf 200
`
	writeFile(t, dir, "bin/curl", curl)
	writeFile(t, dir, ".docker/config.json", `{"auths":{"ghcr.io":{"auth":"eA=="}}}`)
	// The two calls the cut makes: the tags of the package $NAME, or with no name what gh can do.
	const calls = `chmod u+x "$HOME/bin/curl"
[ -n "$NAME" ] || exec sh "$SHIM" api ownci/capabilities
exec sh "$SHIM" api "/orgs/openova-io/packages/container/$NAME/versions" --paginate --jq '.[].metadata.container.tags[]?'`
	tags := func(page2, name string) (string, string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second) // a reader that goes round for ever fails here
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", calls)
		cmd.Env = append(os.Environ(), "SHIM="+filepath.Join(repoRoot(t), "scripts", "ci-runner", "image", "gh-dispatch.sh"), "NAME="+name, "OWNCI_DISPATCH_DIR="+dir, "HOME="+dir, "PAGE2="+page2, "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"))
		var errb bytes.Buffer
		cmd.Stderr = &errb
		out, err := cmd.Output()
		return string(out), errb.String(), err
	}
	if out, errs, err := tags("whole", "bp-new"); err != nil || out != "1.0.1\n1.0.2\n1.0.3\n" {
		t.Errorf("the tags: %q, %v, %s; want those of the three pages", out, err, errs)
	}
	if out, _, err := tags("whole", "bp-empty"); err != nil || out != "" {
		t.Errorf("a package without a tag: %q, %v; want none and no error", out, err)
	}
	for _, page2 := range []string{"cut", "half", "html", "nothing", "error", "shape", "loop", "link", "lost", "404", "429", "500"} {
		if out, errs, err := tags(page2, "bp-new"); err == nil || out != "" || strings.Contains(errs, "Not Found") || !strings.Contains(errs, "page 2") {
			t.Errorf("a second page that is %q: %q, %v, %s; want an error that names the page and no tag", page2, out, err, errs)
		}
	}
	if out, errs, err := tags("whole", "bp-none"); err == nil || out != "" || !strings.Contains(errs, "HTTP 404") {
		t.Errorf("a package never published: %q, %v, %s; want HTTP 404", out, err, errs)
	}
	if out, errs, err := tags("whole", ""); err != nil || !contains(strings.Fields(out), tagReaderWord) {
		t.Errorf("gh api %s: %q, %v, %s; want %s, which the cut asks for", tagReaderPath, out, err, errs, tagReaderWord)
	}
}

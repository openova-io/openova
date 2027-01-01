package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const imageValues = "platform/app/chart/values.yaml"

// buildWorkflow is a workflow that builds the image and starts on a push that changes a path.
func buildWorkflow(image, on string) string {
	return "name: build\non:\n" + on + "\nenv:\n  IMAGE: ghcr.io/openova-io/openova/" + image + "\njobs:\n  build:\n    permissions:\n      packages: write\n    steps:\n      - uses: docker/build-push-action@v6\n"
}

const onAppPaths = "  push:\n    branches: [main]\n    paths:\n      - 'app/**'\n      - '!app/docs/**'\n      - .github/workflows/build-app.yaml\n  workflow_dispatch:"

// imageRepo is a repository with one image, app, built from its first commit and pinned to it by
// pinLine (%s: the short commit).
func imageRepo(t *testing.T, pinLine string) (work, first string) {
	t.Helper()
	_, work = scratchRemote(t)
	writeFile(t, work, ".github/workflows/build-app.yaml", buildWorkflow("app", onAppPaths))
	writeFile(t, work, "app/main.go", "package main\n")
	first = commitAll(t, work, "feat: the app")
	writeFile(t, work, imageValues, "image:\n  repository: ghcr.io/openova-io/openova/app\n  "+strings.ReplaceAll(pinLine, "%s", first[:7])+"\n")
	commitAll(t, work, "deploy: the chart")
	mustGit(t, work, "push", "--quiet", "origin", "main")
	return work, first
}

// images runs the command and returns its exit, the state it gives the image and its whole report.
func images(t *testing.T, work, image string, args ...string) (code int, state, report string) {
	t.Helper()
	before := mustGit(t, work, "status", "--porcelain") + mustGit(t, work, "for-each-ref")
	code, out, errs := runBuf(append([]string{"images", "-repo", work}, args...)...)
	if after := mustGit(t, work, "status", "--porcelain") + mustGit(t, work, "for-each-ref"); after != before {
		t.Errorf("the command wrote in the repository:\n%s\nbefore:\n%s", after, before)
	}
	for _, l := range strings.Split(out, "\n") {
		if s, rest, ok := strings.Cut(l, "  openova-io/openova/"+image+"  "); ok && rest != "" {
			state = strings.TrimSpace(s)
		}
	}
	return code, state, out + errs
}

func wantImage(t *testing.T, work string, code int, state, says string, args ...string) {
	t.Helper()
	gotCode, gotState, report := images(t, work, "app", args...)
	if gotCode != code || gotState != state || !strings.Contains(report, says) {
		t.Errorf("exit %d, %q; want exit %d, %q and %q in:\n%s", gotCode, gotState, code, state, says, report)
	}
}

func TestImagesNamesTheChangeAnImageLacks(t *testing.T) {
	work, first := imageRepo(t, `tag: "%s"`)
	wantImage(t, work, 0, stateFresh, "built from "+short(first))

	// Nothing of these starts the build, or is code of the image.
	writeFile(t, work, "app/docs/guide.md", "words\n")
	writeFile(t, work, "other/main.go", "package other\n")
	commitAll(t, work, "docs: beside the image")
	wantImage(t, work, 0, stateFresh, "built from "+short(first))
	writeFile(t, work, ".github/workflows/build-app.yaml", buildWorkflow("app", onAppPaths)+"      - run: echo done\n")
	flow := commitAll(t, work, "ci: a step after the build")
	wantImage(t, work, 0, stateFresh, "its workflow alone changed in "+short(flow))
	writeFile(t, work, "app/generated.json", "{}\n")
	mustGit(t, work, "add", ".")
	mustGit(t, work, "commit", "--quiet", "-m", "chore(release): cut 20261201T000000Z [skip ci]\n\nCandidate-Cut: 20261201T000000Z\nPending-Applied: none")
	wantImage(t, work, 0, stateFresh, "built from "+short(first))

	writeFile(t, work, "app/main.go", "package main // later\n")
	later := commitAll(t, work, "fix: the app")
	wantImage(t, work, 1, stateOlder, "lacks "+short(later)+" 2026-12-01 fix: the app (app/main.go)")
	// An earlier commit is judged by its own tree and history.
	wantImage(t, work, 0, stateFresh, "built from "+short(first), "-commit", later+"~1")
}

func TestImagesCountsAPinHeldUntilTheCut(t *testing.T) {
	work, first := imageRepo(t, `tag: "%s"`)
	writeFile(t, work, "app/main.go", "package main // later\n")
	later := commitAll(t, work, "fix: the app")
	mustGit(t, work, "push", "--quiet", "origin", "main")
	text, err := os.ReadFile(filepath.Clean(filepath.Join(work, filepath.FromSlash(imageValues))))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, work, imageValues, strings.Replace(string(text), first[:7], later[:7], 1))
	if code, _, errs := runBuf("hold", "-workflow", testWorkflow, "-source", "HEAD", "-repo", work, "-message", "deploy: app", "-time", "2026-12-18T02:00:00Z", "--", imageValues); code != 0 {
		t.Fatalf("hold: exit %d\n%s", code, errs)
	}
	mustGit(t, work, "reset", "--quiet", "--hard")
	mustGit(t, work, "fetch", "--quiet", "origin")
	wantImage(t, work, 1, stateOlder, "fix: the app")
	wantImage(t, work, 0, stateFresh, "built from "+short(later), "-held")
	wantImage(t, work, 2, "", "is not in this checkout", "-held", "-pending", "refs/heads/none")
}

func TestImagesReadsTheSourceOfADigest(t *testing.T) {
	old, now := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	work, first := imageRepo(t, "digest: "+old)
	wantImage(t, work, 1, stateNotJudged, "nothing says which commit its digest sha256:aaaaaaaaaaaa was built from")

	hold := func(digest, at string) {
		t.Helper()
		writeFile(t, work, imageValues, "image:\n  repository: ghcr.io/openova-io/openova/app\n  digest: "+digest+"\n")
		if code, _, errs := runBuf("hold", "-workflow", testWorkflow, "-source", "HEAD", "-repo", work, "-message", "deploy: app "+digest, "-time", at, "--", imageValues); code != 0 {
			t.Fatalf("hold: exit %d\n%s", code, errs)
		}
		mustGit(t, work, "fetch", "--quiet", "origin")
	}
	hold(now, "2026-12-18T02:00:00Z")
	commitAll(t, work, "chore: the cut applies the pin")
	source := mustGit(t, work, "rev-parse", "HEAD~1")
	wantImage(t, work, 0, stateFresh, "built from "+short(source))

	writeFile(t, work, "app/main_test.go", "package main\n")
	test := commitAll(t, work, "test: the app")
	wantImage(t, work, 1, stateOlder, "test: the app")
	// The build of that commit ends in the same digest: the hold says so, and moves no line.
	hold(now, "2026-12-18T03:00:00Z")
	wantImage(t, work, 0, stateFresh, "built from "+short(test))
	wantImage(t, work, 0, stateFresh, "built from "+short(test), "-held")
	// The commit before it holds that digest too: it is judged by the build it contains.
	wantImage(t, work, 0, stateFresh, "built from "+short(source), "-commit", test+"~1")

	writeFile(t, work, imageValues, "image: ghcr.io/openova-io/openova/app@"+old+"\n")
	commitAll(t, work, "fix: the chart pins the image\nbuilt from commit "+first[:7]+".")
	wantImage(t, work, 1, stateOlder, "test: the app")
}

// A pin job that runs after the build checks out main as it is by then, not the commit that was
// built (services-build.yaml, build-bp-model-gateway.yaml, build-bp-notification.yaml): the image of
// commit A is older as soon as main holds later code, also when the job wrote its pin from there.
func TestImagesReadsTheBuiltCommitNotTheCheckoutOfThePinJob(t *testing.T) {
	old, now := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	for name, c := range map[string]struct {
		message string // %s: the built commit, shortened
		source  func(built string) []string
	}{
		"held before -source was passed": {"deploy: bump app image of bp-app to %s [skip ci]", func(string) []string { return nil }},
		"held as built from":             {"deploy: pin app image " + now + " (built from %s) [skip ci]", func(string) []string { return nil }},
		"the built commit is passed":     {"deploy: bump app image of bp-app [skip ci]", func(built string) []string { return []string{"-source", built} }},
	} {
		t.Run(name, func(t *testing.T) {
			work, built := imageRepo(t, "digest: "+old)
			writeFile(t, work, "app/main.go", "package main // later\n")
			later := commitAll(t, work, "fix: the app")
			mustGit(t, work, "push", "--quiet", "origin", "main")

			// The job's checkout holds main's head alone: the built commit is not in it.
			job := filepath.Join(t.TempDir(), "job")
			mustGit(t, work, "clone", "--quiet", "--depth", "1", "--branch", "main", "file://"+mustGit(t, work, "remote", "get-url", "origin"), job)
			if head := mustGit(t, job, "rev-parse", "HEAD"); head != later {
				t.Fatalf("the job checked out %s, want %s", head, later)
			}
			writeFile(t, job, imageValues, "image:\n  repository: ghcr.io/openova-io/openova/app\n  digest: "+now+"\n")
			args := append([]string{"hold", "-workflow", testWorkflow, "-source", "HEAD", "-repo", job, "-message", strings.ReplaceAll(c.message, "%s", built[:7]), "-time", "2026-12-18T02:00:00Z"}, c.source(built)...)
			if code, _, errs := runBuf(append(args, "--", imageValues)...); code != 0 {
				t.Fatalf("hold: exit %d\n%s", code, errs)
			}
			mustGit(t, work, "fetch", "--quiet", "origin")
			wantImage(t, work, 1, stateOlder, "built from "+short(built)+", 1 change(s) behind", "-held")
			wantImage(t, work, 1, stateOlder, "lacks "+short(later)+" 2026-12-01 fix: the app (app/main.go)", "-held")
		})
	}
}

// A commit the message names and this checkout lacks is not judged: the recorded source, the head
// of the pin job's checkout, never stands in for it.
func TestImagesDoesNotJudgeABuiltCommitItLacks(t *testing.T) {
	now := "sha256:" + strings.Repeat("b", 64)
	work, _ := imageRepo(t, "digest: sha256:"+strings.Repeat("a", 64))
	writeFile(t, work, imageValues, "image:\n  repository: ghcr.io/openova-io/openova/app\n  digest: "+now+"\n")
	if code, _, errs := runBuf("hold", "-workflow", testWorkflow, "-source", "HEAD", "-repo", work, "-message", "deploy: bump app image of bp-app to 0000000 [skip ci]", "-time", "2026-12-18T02:00:00Z", "--", imageValues); code != 0 {
		t.Fatalf("hold: exit %d\n%s", code, errs)
	}
	mustGit(t, work, "reset", "--quiet", "--hard")
	mustGit(t, work, "fetch", "--quiet", "origin")
	wantImage(t, work, 1, stateNotJudged, "the commit 0000000", "-held")
}

// Every pin job that checks out main by name says which commit its image was built from, and the
// action hands it to the hold.
func TestAPinJobOnMainPassesTheBuiltCommit(t *testing.T) {
	root := repoRoot(t)
	files, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	jobStart := regexp.MustCompile(`(?m)^  [\w-]+:\s*$`)
	onMain := regexp.MustCompile(`(?m)^\s+ref: ["']?(refs/heads/)?main["']?\s*$`)
	source := regexp.MustCompile(`(?m)^          source: \$\{\{ (github\.sha|env\.BUILT_SHA) \}\}$`)
	jobs := 0
	for _, file := range files {
		data, err := os.ReadFile(filepath.Clean(file))
		if err != nil {
			t.Fatal(err)
		}
		for _, job := range jobStart.Split(string(data), -1) {
			steps := strings.Count(job, "uses: ./.github/actions/deploy-bump")
			if steps == 0 || !onMain.MatchString(job) {
				continue
			}
			jobs++
			if n := len(source.FindAllString(job, -1)); n != steps {
				t.Errorf("%s: a job checks out main and passes the built commit as source: in %d of its %d deploy-bump step(s)", filepath.Base(file), n, steps)
			}
		}
	}
	if jobs == 0 {
		t.Error("no pin job that checks out main was found: this test reads nothing")
	}
	action, err := os.ReadFile(filepath.Clean(filepath.Join(root, ".github", "actions", "deploy-bump", "action.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"DEPLOY_BUMP_SOURCE: ${{ inputs.source || github.sha }}", `-source "${DEPLOY_BUMP_SOURCE:?the commit the image was built from}"`} {
		if !strings.Contains(string(action), want) {
			t.Errorf("the action deploy-bump lacks %s", want)
		}
	}
}

func TestImagesJudgesAVersionByTheCommitThatWroteIt(t *testing.T) {
	work, _ := imageRepo(t, `tag: ""`)
	writeFile(t, work, "platform/app/chart/Chart.yaml", "name: bp-app\nappVersion: \"1.2.0\"\n")
	writeFile(t, work, "platform/app/chart/templates/app.yaml", "image: {{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}\n")
	commitAll(t, work, "feat: 1.2.0")
	writeFile(t, work, "app/README.txt", "words\n")
	commitAll(t, work, "docs: no source file")
	wantImage(t, work, 0, stateFresh, "platform/app/chart/Chart.yaml:2")
	writeFile(t, work, "app/main.go", "package main // later\n")
	commitAll(t, work, "fix: the app")
	wantImage(t, work, 1, stateOlder, "fix: the app (app/main.go)")
	writeFile(t, work, "platform/app/chart/Chart.yaml", "name: bp-app\nappVersion: \"1.2.1\"\n")
	commitAll(t, work, "feat: 1.2.1")
	wantImage(t, work, 0, stateFresh, "platform/app/chart/Chart.yaml:2")
}

func TestImagesSaysWhatItCannotJudge(t *testing.T) {
	for name, c := range map[string]struct{ workflow, values, state, says string }{
		"paths-ignore":        {buildWorkflow("app", "  push:\n    paths-ignore: [docs/**]"), "", stateNotJudged, "on.push.paths-ignore is not read"},
		"no list of paths":    {buildWorkflow("app", "  push:\n    paths: *shared"), "", stateNotJudged, "on.push.paths cannot be read"},
		"inline triggers":     {strings.Replace(buildWorkflow("app", "@"), "on:\n@", "on: [push]", 1), "", stateNotJudged, "cannot be read from"},
		"no push":             {buildWorkflow("app", "  workflow_dispatch:"), "", stateNotJudged, "no push starts it"},
		"unknown commit":      {buildWorkflow("app", onAppPaths), "image: ghcr.io/openova-io/openova/app:0000000\n", stateNotJudged, "its tag 0000000 is no commit"},
		"unknown version":     {buildWorkflow("app", onAppPaths), "image: ghcr.io/openova-io/openova/app:v9\n", stateNotJudged, "its tag v9 is neither"},
		"no pin":              {buildWorkflow("app", onAppPaths), "replicas: 1\n", stateNotJudged, "no file of the release that can be read pins it"},
		"an empty pin":        {buildWorkflow("app", onAppPaths), "image:\n  repository: ghcr.io/openova-io/openova/app\n  tag: \"\"\n", stateOutside, "pins no build of it"},
		"no path: every push": {buildWorkflow("app", "  push:\n    branches: [main]"), "", stateOlder, "the case (" + imageValues + ")"},
	} {
		t.Run(name, func(t *testing.T) {
			work, first := imageRepo(t, `tag: "%s"`)
			writeFile(t, work, ".github/workflows/build-app.yaml", c.workflow)
			if c.values == "" {
				c.values = "image: ghcr.io/openova-io/openova/app:" + first[:7] + "\n"
			}
			writeFile(t, work, imageValues, c.values)
			commitAll(t, work, "the case")
			code := 1
			if c.state == stateOutside {
				code = 0
			}
			wantImage(t, work, code, c.state, c.says)
		})
	}
	work, _ := imageRepo(t, `tag: "%s"`)
	writeFile(t, work, ".github/workflows/build-app.yaml", strings.Replace(buildWorkflow("app", onAppPaths), "ghcr.io/openova-io/openova/app", "${{ vars.IMAGE }}", 1))
	commitAll(t, work, "a name nobody can read")
	if code, _, report := images(t, work, "app"); code != 1 || !strings.Contains(report, "unknown image of build-app.yaml") {
		t.Errorf("exit %d; want 1 and the workflow named:\n%s", code, report)
	}
}

func TestImagesReadsAMatrixAndTheOrderOfPaths(t *testing.T) {
	names, err := workflowImages(strings.Split("env:\n  IMAGE_BASE: ghcr.io/openova-io/openova/services\njobs:\n  b:\n    strategy:\n      matrix:\n        service:\n          - auth\n          - billing # later\n    steps:\n      - run: docker build -t ${{ env.IMAGE_BASE }}-${{ matrix.service }}:x .", "\n"))
	if want := "openova-io/openova/services-auth openova-io/openova/services-billing"; err != nil || strings.Join(names, " ") != want {
		t.Errorf("the matrix names %q (%v), want %q", names, err, want)
	}
	f, err := newPathFilter([]string{"a/**", "!a/chart/**", "a/chart/Chart.yaml", "**/*.proto", "b/*.go"})
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]bool{"a/x/y.go": true, "a/chart/values.yaml": false, "a/chart/Chart.yaml": true, "top.proto": true, "c/d.proto": true, "b/x.go": true, "b/c/x.go": false} {
		if f.match(file) != want {
			t.Errorf("%s passes the filter: %v, want %v", file, !want, want)
		}
	}
}

// Every image a workflow of this repository builds has a pin the command can read, or a reason in
// outsideTheRelease, and no reason outlives its image or a pin of it.
func TestEveryImageOfThisRepositoryCanBeJudged(t *testing.T) {
	j := &imageJudge{g: gitRepo{dir: repoRoot(t)}, commit: "HEAD"}
	builds, err := j.read()
	if err != nil || len(builds) < 20 {
		t.Fatalf("%d workflows build an image (%v)", len(builds), err)
	}
	built := map[string]bool{}
	for _, b := range builds {
		if b.why != "" {
			t.Errorf("%s: %s", b.workflow, b.why)
		}
		for _, image := range b.images {
			built[image] = true
			pins, empty := j.imagePins(image)
			if reason := outsideTheRelease[image]; reason != "" && len(pins) > 0 {
				t.Errorf("%s is pinned at %s, and outsideTheRelease says: %s", image, pins[0].at(), reason)
			} else if reason == "" && len(pins) == 0 && empty == "" {
				t.Errorf("%s (%s): no pin that can be read, and no reason in outsideTheRelease", image, b.workflow)
			}
		}
	}
	for image := range outsideTheRelease {
		if !built[image] {
			t.Errorf("outsideTheRelease names %s, which no workflow builds", image)
		}
	}
}

// The cut runs the command, and what it calls code of a version is what the merge gate calls it.
func TestTheCutRefusesAnOlderImage(t *testing.T) {
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Clean(filepath.Join(repoRoot(t), "scripts", name)))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	_, list, _ := strings.Cut(read("release-candidate.sh"), "\nCUT_GUARDS='")
	list, _, _ = strings.Cut(list, "'")
	if !strings.Contains("\n"+list+"\n", "\ncd tools/guards && go run ./cmd/release-cut images >&2\n") {
		t.Errorf("CUT_GUARDS does not run the command:\n%s", list)
	}
	m := regexp.MustCompile(`(?m)^SRC_RE='(.*)'$`).FindStringSubmatch(read("check-appversion-bumped-with-source.sh"))
	if m == nil || m[1] != sourceCode.String() {
		t.Errorf("SRC_RE of the merge gate is %q, sourceCode is %q", m, sourceCode)
	}
}

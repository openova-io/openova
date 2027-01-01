package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Each image that is older says what to do, by the way its pin is moved.
func TestImagesSaysWhatToDo(t *testing.T) {
	work, _ := imageRepo(t, `tag: "%s"`)
	writeFile(t, work, "app/main.go", "package main // later\n")
	commitAll(t, work, "fix: the app")
	wantImage(t, work, 1, stateOlder, "\n    to do: run build-app.yaml on main: it moves this pin, which is held until the cut\n")

	// Another workflow names the image and moves the pin of this file: it is named too. One that
	// only reads the image, one that moves the pins of another file and one that moves the pin of
	// another image are not.
	pinner := func(use, file string) string {
		return "on:\n  workflow_dispatch:\nenv:\n  IMAGE: ghcr.io/openova-io/openova/app\njobs:\n  pin:\n    steps:\n      - uses: " + use + "\n        with:\n          paths: " + file + "\n"
	}
	const bump = "./.github/actions/deploy-bump"
	writeFile(t, work, ".github/workflows/other-file.yaml", pinner(bump, "platform/other/chart/values.yaml"))
	writeFile(t, work, ".github/workflows/reader.yaml", pinner("./.github/actions/look", imageValues)+"      # not "+bump+"\n")
	writeFile(t, work, ".github/workflows/other-image.yaml", strings.Replace(pinner(bump, imageValues), "openova/app\n", "openova/other\n", 1))
	commitAll(t, work, "ci: three that do not move the pin")
	wantImage(t, work, 1, stateOlder, "\n    to do: run build-app.yaml on main: it moves this pin,")
	writeFile(t, work, ".github/workflows/pin-app.yaml", pinner(bump, imageValues))
	commitAll(t, work, "ci: the pin has its own workflow")
	wantImage(t, work, 1, stateOlder, "\n    to do: run build-app.yaml on main, then pin-app.yaml for the commit it built: that one moves this pin, which is held until the cut\n")
	wantImage(t, work, 1, stateOlder, "what to do stands below each older one")
}

// A workflow that publishes only for a push, or has no other trigger, is run for the push of the
// newest commit the image lacks.
func TestImagesSaysWhenOnlyAPushPublishes(t *testing.T) {
	const step = "      - if: github.event_name == 'push' && github.ref == 'refs/heads/main'\n"
	for name, c := range map[string]struct {
		workflow string
		push     bool
	}{
		"a step of a push alone":   {buildWorkflow("app", onAppPaths) + step, true},
		"no trigger by hand":       {strings.Replace(buildWorkflow("app", onAppPaths), "\n  workflow_dispatch:", "", 1), true},
		"the step is a comment":    {buildWorkflow("app", onAppPaths) + "      # " + strings.TrimSpace(step) + "\n", false},
		"the trigger is a comment": {strings.Replace(buildWorkflow("app", onAppPaths), "\n  workflow_dispatch:", "\n  # workflow_dispatch:", 1), true},
		"not for a pull request":   {buildWorkflow("app", onAppPaths) + "      - if: github.event_name != 'pull_request'\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			work, _ := imageRepo(t, `tag: "%s"`)
			writeFile(t, work, ".github/workflows/build-app.yaml", c.workflow)
			writeFile(t, work, "app/main.go", "package main // later\n")
			commitAll(t, work, "fix: the app")
			writeFile(t, work, "app/main.go", "package main // latest\n")
			newest := commitAll(t, work, "fix: the app again")
			writeFile(t, work, "other/main.go", "package other\n")
			commitAll(t, work, "feat: beside the image")
			want := "\n    to do: run build-app.yaml on main: it moves this pin, which is held until the cut\n"
			if c.push {
				want = "\n    to do: run build-app.yaml for the push of " + short(newest) + ": it moves this pin, which is held until the cut; a run started by hand does not publish and pin it\n"
			}
			wantImage(t, work, 1, stateOlder, want)
		})
	}
}

func TestImagesSaysWhichVersionToRaise(t *testing.T) {
	work, _ := imageRepo(t, `tag: ""`)
	writeFile(t, work, "platform/app/chart/Chart.yaml", "name: bp-app\nappVersion: \"1.2.0\"\n")
	writeFile(t, work, "platform/app/chart/templates/app.yaml", "image: {{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}\n")
	commitAll(t, work, "feat: 1.2.0")
	writeFile(t, work, "app/main.go", "package main // later\n")
	commitAll(t, work, "fix: the app")
	wantImage(t, work, 1, stateOlder, "\n    to do: raise appVersion (now 1.2.0) in platform/app/chart/Chart.yaml: a published version is never built again, and build-app.yaml builds the new one\n")

	// A version its workflow states stands at the pin too: both places are named.
	work, _ = imageRepo(t, `tag: v1`)
	writeFile(t, work, ".github/workflows/build-app.yaml", strings.Replace(buildWorkflow("app", onAppPaths), "\nenv:\n", "\nenv:\n  APP_TAG: v1\n", 1))
	commitAll(t, work, "ci: v1")
	writeFile(t, work, "app/main.go", "package main // later\n")
	commitAll(t, work, "fix: the app")
	wantImage(t, work, 1, stateOlder, "to do: raise APP_TAG (now v1) in .github/workflows/build-app.yaml and "+imageValues+":3: a published version")
}

// The workflows of this repository that move a pin of an image another one builds.
func TestThePinWritersOfThisRepository(t *testing.T) {
	j := &imageJudge{g: gitRepo{dir: repoRoot(t)}, commit: "HEAD"}
	builds, err := j.read()
	if err != nil {
		t.Fatal(err)
	}
	const image = "openova-io/openova/services-model-meter"
	pins, _ := j.imagePins(image)
	if len(pins) == 0 {
		t.Fatalf("no pin of %s", image)
	}
	for _, b := range builds {
		for _, i := range b.images {
			if i != image {
				continue
			}
			for _, p := range pins {
				if got := j.toDo(b, image, p, []imagePin{p}, "0123456"); !strings.Contains(got, "run services-build.yaml on main, then build-bp-model-gateway.yaml") {
					t.Errorf("%s: %s", p.at(), got)
				}
			}
			return
		}
	}
	t.Errorf("no workflow builds %s", image)
}

// A "to do" line names workflows a person starts on the runner (run-push.sh -dispatch). The runner says
// "not run here" of one without a line in push-run.txt and ends green, and a pin that is moved without the
// release writer's key in push-secrets.txt is not held: both lines stand for every workflow any pin of this
// repository can name.
func TestTheRunnerRunsEveryWorkflowAToDoLineNames(t *testing.T) {
	lines := func(name string) map[string]bool {
		raw, err := os.ReadFile(filepath.Clean(filepath.Join(repoRoot(t), "scripts/ci-runner", name)))
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, l := range strings.Split(string(raw), "\n") {
			if f := strings.Fields(l); len(f) > 0 && !strings.HasPrefix(f[0], "#") {
				out[f[0]] = true
				if len(f) > 1 {
					out[f[0]+" "+f[1]] = true
				}
			}
		}
		return out
	}
	run, secrets := lines("push-run.txt"), lines("push-secrets.txt")
	j := &imageJudge{g: gitRepo{dir: repoRoot(t)}, commit: "HEAD"}
	builds, err := j.read()
	if err != nil {
		t.Fatal(err)
	}
	named := map[string]string{}
	for _, b := range builds {
		for _, image := range b.images {
			pins, _ := j.imagePins(image)
			for _, p := range pins {
				line := j.toDo(b, image, p, pins, "0123456")
				for _, w := range regexp.MustCompile(`[\w.-]+\.ya?ml\b`).FindAllString(line, -1) {
					if _, err := os.Stat(filepath.Join(repoRoot(t), workflowDir, w)); err == nil {
						named[w] = p.at() + ": " + line
					}
				}
			}
		}
	}
	writers := 0
	for _, b := range j.writers {
		w := strings.TrimPrefix(b.workflow, workflowDir)
		if named[w] == "" {
			continue // it copies another project's image, which no workflow here builds
		}
		writers++
		if !secrets[w+" RELEASE_WRITER_KEY"] {
			t.Errorf("push-secrets.txt gives %s no RELEASE_WRITER_KEY: %s", w, named[w])
		}
	}
	for w, line := range named {
		if !run[w] {
			t.Errorf("push-run.txt has no line for %s: %s", w, line)
		}
	}
	if len(named) < 10 || writers < 2 {
		t.Errorf("%d workflows are named and %d only move a pin: this test reads the repository wrongly", len(named), writers)
	}
}

// A Markdown file is documentation and ages no image, unless the image is told to hold it.
func TestImagesADocumentIsNoCode(t *testing.T) {
	work, first := imageRepo(t, `tag: "%s"`)
	writeFile(t, work, "app/DESIGN.md", "words\n")
	commitAll(t, work, "docs: the design of the app")
	wantImage(t, work, 0, stateFresh, "built from "+short(first))
	writeFile(t, work, "app/keys.txt", "a\n")
	keys := commitAll(t, work, "feat: a list the program reads")
	wantImage(t, work, 1, stateOlder, "lacks "+short(keys))

	for name, c := range map[string]struct{ file, holder, text string }{
		"a COPY line":          {"app/LICENSES.md", "app/Containerfile", "FROM scratch\nCOPY app/LICENSES.md /doc/\n"},
		"a COPY line, a glob":  {"app/doc/a.md", "app/Containerfile", "FROM scratch\nCOPY --chown=1 main.go \\\n  doc/*.md /doc/\n"},
		"a COPY line, a list":  {"app/a.md", "app/web.Dockerfile", "FROM scratch\nCOPY [\"a.md\", \"/doc/\"]\n"},
		"an embedded file":     {"app/help.md", "app/help.go", "package main\n\n//go:embed help.md\nvar help string\n"},
		"an embedded folder":   {"app/mail/en/a.md", "app/help.go", "package main\n\n//go:embed all:mail\nvar help embed.FS\n"},
		"an embedded glob":     {"app/mail/a.md", "app/help.go", "package main\n\n//go:embed x.json \"mail/*.md\"\nvar help embed.FS\n"},
		"only a comment of it": {"app/a.md", "app/Containerfile", "# COPY app/a.md /doc/\nFROM scratch\n"},
		"another folder's":     {"app/a.md", "lib/help.go", "package lib\n\n//go:embed a.md\nvar help string\n"},
	} {
		t.Run(name, func(t *testing.T) {
			work, _ := imageRepo(t, `tag: "%s"`)
			writeFile(t, work, c.holder, c.text)
			writeFile(t, work, c.file, "one\n")
			built := commitAll(t, work, "feat: the document")
			writeFile(t, work, imageValues, "image: ghcr.io/openova-io/openova/app:"+built[:7]+"\n")
			commitAll(t, work, "deploy: the app")
			writeFile(t, work, c.file, "two\n")
			commitAll(t, work, "docs: later words")
			if strings.HasPrefix(name, "a") && !strings.HasPrefix(name, "another") {
				wantImage(t, work, 1, stateOlder, "docs: later words ("+c.file+")")
			} else {
				wantImage(t, work, 0, stateFresh, "built from "+short(built))
			}
		})
	}
}

// The documents of this repository that its images are told to hold, and one that they are not.
func TestTheDocumentsThatImagesOfThisRepositoryHold(t *testing.T) {
	j := &imageJudge{g: gitRepo{dir: repoRoot(t)}, commit: "HEAD"}
	want := map[string]bool{"products/machine-runner/LICENSES.md": false, "products/chargeback/internal/offer/icons/LICENSES.md": false, "core/cmd/projector/DESIGN.md": true}
	var c change
	for f := range want {
		c.files = append(c.files, f)
	}
	got, err := j.documents([]change{c})
	if err != nil {
		t.Fatal(err)
	}
	for f, document := range want {
		if got[f] != document {
			t.Errorf("%s is documentation: %v, want %v", f, got[f], document)
		}
	}
}

// The tag of a commit the judged one does not contain says nothing about the code it lacks.
func TestImagesATagOutsideTheHistoryIsNotJudged(t *testing.T) {
	work, _ := imageRepo(t, `tag: "%s"`)
	mustGit(t, work, "checkout", "--quiet", "-b", "side")
	writeFile(t, work, "app/main.go", "package main // on the side\n")
	side := commitAll(t, work, "feat: on a side branch")
	mustGit(t, work, "checkout", "--quiet", "main")
	writeFile(t, work, imageValues, "image: ghcr.io/openova-io/openova/app:"+side[:7]+"\n")
	commitAll(t, work, "deploy: a build of the side branch")
	wantImage(t, work, 1, stateNotJudged, "it was built from "+short(side)+", which is not in the history of the judged commit")
}

// A moved pin is a commit of the release writer that says [skip ci]; both are needed.
func TestImagesOnlyTheReleaseWritersSkippedCommitsAgeNothing(t *testing.T) {
	bot := releaseWriter.name + " <" + releaseWriter.email + ">"
	for _, c := range []struct {
		name, author, subject string
		older                 bool
	}{
		{"the writer, skipped", bot, "deploy: app [skip ci]", false},
		{"the writer, not skipped", bot, "deploy: app", true},
		{"somebody else, skipped", "a person <person@example.invalid>", "deploy: app [skip ci]", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			work, first := imageRepo(t, `tag: "%s"`)
			writeFile(t, work, "app/pin.json", "{}\n")
			mustGit(t, work, "add", "app/pin.json")
			mustGit(t, work, "commit", "--quiet", "--author", c.author, "-m", c.subject)
			if c.older {
				wantImage(t, work, 1, stateOlder, c.subject+" (app/pin.json)")
			} else {
				wantImage(t, work, 0, stateFresh, "built from "+short(first))
			}
		})
	}
}

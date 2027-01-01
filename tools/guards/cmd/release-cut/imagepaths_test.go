package main

import (
	"path"
	"sort"
	"strings"
	"testing"
)

// The program app lives in the module go/app, which replaces the module go/lib: it compiles
// lib/a, which compiles lib/b; nothing compiles lib/c.
var appTree = map[string]string{
	"go/app/go.mod":                  "module example.test/app\n\ngo 1.22\n\nrequire example.test/lib v0.0.0\n\nreplace example.test/lib => ../lib\n",
	"go/app/cmd/app/main.go":         "package main\n\nimport (\n\t_ \"example.test/app/internal/x\"\n\t_ \"example.test/lib/a\"\n)\n\nfunc main() {}\n",
	"go/app/internal/x/x.go":         "package x\n\nimport _ \"embed\"\n\n//go:embed data/one.txt\nvar One string\n",
	"go/app/internal/x/data/one.txt": "one\n",
	"go/app/internal/x/data/two.txt": "two\n",
	"go/app/internal/x/x_test.go":    "package x\n",
	"go/app/internal/x/x_windows.go": "package x\n\nimport _ \"example.test/lib/c\"\n",
	"go/lib/go.mod":                  "module example.test/lib\n\ngo 1.22\n",
	"go/lib/a/a.go":                  "package a\n\nimport _ \"example.test/lib/b\"\n",
	"go/lib/b/b.go":                  "package b\n",
	"go/lib/c/c.go":                  "package c\n",
	"app/config.yaml":                "a: b\n",
	"app/Containerfile":              appContainerfile,
	"docs/words.md":                  "words\n",
}

const appContainerfile = `FROM golang:1.22 AS build
WORKDIR /src
COPY go/app/go.mod go/app/go.sum* ./go/app/
COPY go/lib ./go/lib
# the program
COPY go/app ./go/app
RUN cd go/app && CGO_ENABLED=0 go build -trimpath \
    # a comment inside the command
    -ldflags "-s -w; -X main.v=1" -o /out/app ./cmd/app
FROM scratch
COPY --from=build /out/app /app
COPY app/config.yaml /etc/app/
`

const appBuild = "      - uses: docker/build-push-action@v6\n        with:\n          context: .\n          file: app/Containerfile\n          push: true\n          tags: ghcr.io/openova-io/openova/app:1\n"

// appPaths are the push paths that match every file app is built from, and no more.
var appPaths = []string{"app/**", "go/app/go.mod", "go/app/cmd/app/**", "go/app/internal/x/x.go", "go/app/internal/x/data/one.txt", "go/lib/go.mod", "go/lib/a/**", "go/lib/b/**"}

func minus(list []string, one string) []string {
	var out []string
	for _, l := range list {
		if l != one {
			out = append(out, l)
		}
	}
	return out
}

// pathsWorkflow builds app with the steps, on a push and, when pull is not nil, on a pull request.
func pathsWorkflow(push, pull []string, steps string) string {
	on := "on:\n  push:\n    branches: [main]\n    paths:\n      - '" + strings.Join(push, "'\n      - '") + "'\n"
	if pull != nil {
		on += "  pull_request:\n    paths:\n      - '" + strings.Join(pull, "'\n      - '") + "'\n"
	}
	return "name: build\n" + on + "env:\n  IMAGE: ghcr.io/openova-io/openova/app\n  FILE: app/Containerfile\njobs:\n  build:\n    permissions:\n      packages: write\n    steps:\n" + steps
}

// imagePaths runs the check on a repository of appTree with the files on top ("" takes one away).
func imagePaths(t *testing.T, workflow string, files map[string]string) (code int, report string) {
	t.Helper()
	setGitEnv(t)
	_, work := scratchRemote(t)
	tree := map[string]string{".github/workflows/build-app.yaml": workflow}
	for _, m := range []map[string]string{appTree, files} {
		for name, text := range m {
			tree[name] = text
		}
	}
	for name, text := range tree {
		if text != "" {
			writeFile(t, work, name, text)
		}
	}
	commitAll(t, work, "feat: the app")
	code, out, errs := runBuf("image-paths", "-repo", work)
	return code, out + errs
}

func TestImagePathsIsGreenWhenEveryFileStartsTheBuild(t *testing.T) {
	code, report := imagePaths(t, pathsWorkflow(appPaths, appPaths, appBuild), nil)
	if code != 0 || !strings.Contains(report, "every file that 1 image build(s) are made from") {
		t.Fatalf("exit %d, want 0:\n%s", code, report)
	}
}

// Each path taken away is named with its workflow and image: a package of the program, of the
// module it replaces and of a package that one imports, an embedded file, a module file, a copied
// file and the Containerfile.
func TestImagePathsNamesTheMissingPath(t *testing.T) {
	for gone, file := range map[string]string{
		"app/**":                         "app/Containerfile and 1 more file(s) of app",
		"go/app/go.mod":                  "go/app/go.mod",
		"go/app/cmd/app/**":              "go/app/cmd/app/main.go",
		"go/app/internal/x/x.go":         "go/app/internal/x/x.go",
		"go/app/internal/x/data/one.txt": "go/app/internal/x/data/one.txt",
		"go/lib/go.mod":                  "go/lib/go.mod",
		"go/lib/a/**":                    "go/lib/a/a.go",
		"go/lib/b/**":                    "go/lib/b/b.go",
	} {
		t.Run(gone, func(t *testing.T) {
			code, report := imagePaths(t, pathsWorkflow(minus(appPaths, gone), nil, appBuild), nil)
			want := ".github/workflows/build-app.yaml: on.push.paths misses " + file + ", which openova-io/openova/app is built from\n"
			if code != 1 || !strings.HasPrefix(report, want) || strings.Count(report, "\n") != 2 {
				t.Fatalf("exit %d, want 1 and only %q:\n%s", code, want, report)
			}
		})
	}
}

// A package that a change adds to the program without a path is found, also when the change adds it
// deep in the replaced module; a path that takes a folder out again counts.
func TestImagePathsFindsAPlantedPackage(t *testing.T) {
	code, report := imagePaths(t, pathsWorkflow(appPaths, nil, appBuild), map[string]string{
		"go/lib/b/b.go": "package b\n\nimport _ \"example.test/lib/planted\"\n", "go/lib/planted/p.go": "package planted\n"})
	if code != 1 || !strings.Contains(report, "on.push.paths misses go/lib/planted/p.go, which openova-io/openova/app") {
		t.Errorf("exit %d, want the planted package:\n%s", code, report)
	}
	code, report = imagePaths(t, pathsWorkflow([]string{"**", "!go/lib/b/**"}, nil, appBuild), nil)
	if code != 1 || !strings.Contains(report, "misses go/lib/b/b.go") {
		t.Errorf("exit %d, want the package a ! takes out:\n%s", code, report)
	}
}

func TestImagePathsSaysWhatAPullRequestPathAloneDoes(t *testing.T) {
	less := minus(appPaths, "go/lib/b/**")
	code, report := imagePaths(t, pathsWorkflow(less, appPaths, appBuild), nil)
	if code != 1 || !strings.Contains(report, "on.push.paths misses go/lib/b/b.go, which openova-io/openova/app is built from (on.pull_request.paths names it: the pull request builds and publishes nothing, and its merge starts no build)") {
		t.Errorf("only the pull request names it: exit %d\n%s", code, report)
	}
	code, report = imagePaths(t, pathsWorkflow(appPaths, less, appBuild), nil)
	if code != 1 || !strings.Contains(report, "on.pull_request.paths misses go/lib/b/b.go") || strings.Contains(report, "on.push.paths") {
		t.Errorf("only the push names it: exit %d\n%s", code, report)
	}
}

// The forms of a workflow step that build an image: each finds go/lib/b, which no path names.
func TestImagePathsReadsTheStepsThatBuildAnImage(t *testing.T) {
	filled := "      - name: Fill the context\n        run: |\n          ctx=\"$RUNNER_TEMP/ctx\"\n          (cd go/app && CGO_ENABLED=0 go build \\\n            -o \"$ctx/app\" ./cmd/app)\n          cp app/config.yaml \"$ctx/\"\n          cp -r docs/ \"$ctx/docs\"\n"
	for name, c := range map[string]struct {
		steps string
		files map[string]string
		says  string
	}{
		"variables of the workflow": {strings.NewReplacer("app/Containerfile", "${{ env.FILE }}", "ghcr.io/openova-io/openova/app", "${{ env.IMAGE }}").Replace(appBuild), nil, "openova/app is"},
		"tags in a block":           {strings.Replace(appBuild, "tags: ghcr.io/openova-io/openova/app:1", "tags: |\n            ${{ env.IMAGE }}-two:${{ steps.v.outputs.v }}", 1), nil, "openova/app-two is"},
		"a checkout in a folder": {"      - uses: actions/checkout@v4\n        with:\n          path: src\n" +
			strings.NewReplacer("context: .", "context: src", "app/Containerfile", "src/app/Containerfile").Replace(appBuild), nil, "misses go/lib/b"},
		"a stage that is tested first": {strings.NewReplacer("push: true", "target: build", "app/Containerfile", "app/Gone").Replace(appBuild) + appBuild, nil, "misses go/lib/b"},
		"docker on the command line":   {"      - run: |\n          docker buildx build --push \\\n            --tag \"${IMAGE}:1\" --file app/Containerfile \\\n            \"${GITHUB_WORKSPACE}\"\n", nil, "misses go/lib/b"},
		"a matrix": {strings.Replace(appBuild, "file: app/Containerfile", "file: ${{ matrix.service }}/Containerfile", 1),
			map[string]string{"one/Containerfile": "FROM scratch\nCOPY app /app\n", "two/Containerfile": appContainerfile}, "misses go/lib/b"},
		"a context the workflow fills": {filled + strings.Replace(appBuild, "context: .", "context: ${{ runner.temp }}/ctx", 1),
			map[string]string{"app/Containerfile": "FROM scratch\nCOPY app docs config.yaml /\n"}, "misses go/lib/b"},
	} {
		t.Run(name, func(t *testing.T) {
			flow := pathsWorkflow(append(minus(appPaths, "go/lib/b/**"), "one/**", "two/**", "docs/**"), nil, c.steps)
			if name == "a matrix" {
				flow = strings.Replace(flow, "    permissions:", "    strategy:\n      matrix:\n        service: [one, two]\n    permissions:", 1)
			}
			code, report := imagePaths(t, flow, c.files)
			if code != 1 || !strings.Contains(report, c.says) || strings.Count(report, "misses") != 1 || !strings.Contains(report, "misses go/lib/b/b.go") {
				t.Fatalf("exit %d, want go/lib/b alone and %q:\n%s", code, c.says, report)
			}
		})
	}
	flow := pathsWorkflow(minus(appPaths, "app/**"), nil, filled+strings.Replace(appBuild, "context: .", "context: ${{ runner.temp }}/ctx", 1))
	_, report := imagePaths(t, flow, map[string]string{"app/Containerfile": "FROM scratch\nCOPY app /\n"})
	for _, want := range []string{"misses app/Containerfile and 1 more file(s) of app", "misses docs/words.md"} {
		if !strings.Contains(report, want) {
			t.Errorf("a path a filling step names is not found, want %q:\n%s", want, report)
		}
	}
}

// The forms of a Containerfile, each with the files its image is built from (all of the tree is a
// finding, since no path matches a file).
func TestImagePathsReadsAContainerfile(t *testing.T) {
	program := "go/app/cmd/app/main.go go/app/go.mod go/app/internal/x/data/one.txt go/app/internal/x/x.go go/lib/a/a.go go/lib/b/b.go go/lib/go.mod"
	libC := " go/lib/c/c.go go/lib/go.mod"
	for name, c := range map[string]struct{ text, want string }{
		"the whole repository beside a build": {"FROM golang\nCOPY . .\nRUN cd go/app && go build ./cmd/app\n", program},
		"a folder no build reads":             {"FROM alpine\nCOPY docs /docs\n", "docs/words.md"},
		"a file beside a program's folder":    {"FROM golang\nWORKDIR /src\nCOPY . .\nCOPY docs/words.md /words\nWORKDIR go/app\nRUN go build -o /app ./cmd/app\n", program + " docs/words.md"},
		"a stage nothing takes from":          {"FROM golang AS test\nCOPY docs /docs\nFROM alpine\nCOPY app/config.yaml /\n", "app/config.yaml"},
		"a stage under the last one":          {"FROM alpine AS base\nCOPY docs /docs\nFROM base\nCOPY app/config.yaml /\n", "app/config.yaml docs/words.md"},
		"a file out of a stage":               {"FROM golang AS b\nCOPY . /src\nRUN cd /src/go/app && go build ./cmd/app\nFROM alpine\nCOPY --from=b /src/docs /docs\n", program + " docs/words.md"},
		"code from a stage":                   {"FROM alpine AS s\nCOPY go /go\nFROM golang\nCOPY --from=s /go /w\nWORKDIR /w/app\nRUN go build ./cmd/app\n", program + " docs-of-stage"},
		"exec form":                           {"FROM golang\nWORKDIR /s\nCOPY go go\nWORKDIR /s/go/app\nRUN [\"go\", \"build\", \"-o\", \"/a\", \"./cmd/app\"]\n", program},
		"a loop and a variable":               {"FROM golang\nARG M=go/lib\nCOPY go /s/go\nRUN cd /s/$M && for c in c b; do go build -o \"/out/$c\" \"./$c\"; done\n", "go/lib/b/b.go" + libC},
		"no package named":                    {"FROM golang\nCOPY go /s/go\nWORKDIR /s/go/lib/c\nRUN if true; then go build -o /c; fi\n", strings.TrimSpace(libC)},
		"a subshell ends":                     {"FROM golang\nCOPY go /s/go\nWORKDIR /s/go/lib\nRUN (cd ../app && true) && go build ./c\n", strings.TrimSpace(libC)},
		"a tool of another repository":        {"FROM golang\nCOPY docs /docs\nRUN go install example.org/tool@v1.2.3\n", "docs/words.md"},
		"another repository's program":        {"FROM alpine AS src\nRUN git clone https://example.org/x /x\nFROM golang\nCOPY --from=src /x /x\nWORKDIR /x\nRUN go build .\nCOPY docs /docs\n", "docs/words.md"},
		"an image of a registry":              {"FROM alpine\nCOPY --from=example.org/tool:1 /go /go\nCOPY [\"docs\", \"/docs\"]\n", "docs/words.md"},
		"all: takes the hidden files":         {"FROM golang\nCOPY . .\nRUN cd go/hidden && go build .\n", "go/hidden/all/.x go/hidden/all/y go/hidden/go.mod go/hidden/main.go go/hidden/some/y"},
	} {
		t.Run(name, func(t *testing.T) {
			setGitEnv(t)
			_, work := scratchRemote(t)
			for f, text := range appTree {
				writeFile(t, work, f, text)
			}
			for f, text := range map[string]string{
				"app/Containerfile": c.text, "go/hidden/go.mod": "module example.test/hidden\n", "go/hidden/main.go": "package main\n\nimport \"embed\"\n\n//go:embed all:all some made/by/a/stage\nvar f embed.FS\n\nfunc main() { _ = f }\n",
				"go/hidden/all/.x": "", "go/hidden/all/y": "", "go/hidden/some/.x": "", "go/hidden/some/y": "",
			} {
				writeFile(t, work, f, text)
			}
			commitAll(t, work, "feat: the app")
			tree, err := readTree(gitRepo{dir: work}, "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			files, err := tree.sources(imageStep{file: "app/Containerfile", context: "."})
			if err != nil {
				t.Fatal(err)
			}
			delete(files, "app/Containerfile")
			want := strings.Fields(strings.TrimSuffix(c.want, " docs-of-stage"))
			sort.Strings(want)
			got := sortedKeys(files)
			if name == "code from a stage" { // the stage s compiles nothing, so all it copies counts
				for _, w := range want {
					if !files[w] {
						t.Errorf("%s is not in %q", w, got)
					}
				}
				return
			}
			if strings.Join(got, " ") != strings.Join(want, " ") {
				t.Errorf("the image is built from\n%q, want\n%q", got, want)
			}
		})
	}
}

// What the check does not read stops it with the place, and is never a file left out.
func TestImagePathsRefusesAFormItDoesNotRead(t *testing.T) {
	on := "FROM golang\nCOPY go /go\nWORKDIR /go/app\n"
	for name, c := range map[string]struct{ containerfile, steps, says string }{
		"build tags":                {on + "RUN go build -tags x ./cmd/app\n", appBuild, "`go build -tags` is not read"},
		"build tags of the flags":   {on + "RUN GOFLAGS=-tags=x go build ./cmd/app\n", appBuild, "GOFLAGS=-tags=x is not read"},
		"every program":             {on + "RUN go build ./...\n", appBuild, "cannot be read; name its folder"},
		"an unknown variable":       {on + "RUN go build ./cmd/$NAME\n", appBuild, "the value of $NAME is not known"},
		"a build inside a word":     {on + "RUN sh -c 'go build ./cmd/app'\n", appBuild, "names go build 1 time(s) and 0 can be read"},
		"a script behind <<":        {on + "RUN <<EOF\n", appBuild, "a script behind <<"},
		"a bind mount":              {on + "RUN --mount=type=bind,target=/x true\n", appBuild, "a bind mount is not read"},
		"--parents":                 {"FROM alpine\nCOPY --parents go /x\n", appBuild, "--parents is not read"},
		"a source that is not here": {"FROM alpine\nCOPY none /x\n", appBuild, "it copies none, which the commit does not hold"},
		"a program no COPY brings":  {"FROM golang\nCOPY docs /docs\nWORKDIR /go/app\nRUN go build ./cmd/app\n", appBuild, "no COPY brings that folder"},
		"a folder without a module": {"FROM golang\nCOPY docs /docs\nWORKDIR /docs\nRUN go build .\n", appBuild, "lies in no Go module"},
		"a package without code":    {on + "RUN go build ./internal\n", appBuild, "go/app/internal is compiled into the image and cannot be read"},
		"a quote left open":         {on + "RUN go build -ldflags \"-s ./cmd/app\n", appBuild, "is not closed"},
		"no Containerfile":          {"", appBuild, "app/Containerfile: the commit holds no such file"},
		"a step without a context":  {appContainerfile, strings.Replace(appBuild, "context: .", "platforms: x", 1), "the build names no context"},
		"an unknown expression":     {appContainerfile, strings.Replace(appBuild, "app/Containerfile", "${{ inputs.file }}", 1), `"${{ inputs.file }}" cannot be read`},
		"a stage that is pushed":    {appContainerfile, strings.Replace(appBuild, "push: true", "push: true\n          target: build", 1), "a build that pushes the stage build alone is not read"},
		"docker without a file":     {appContainerfile, "      - run: docker build --tag ghcr.io/openova-io/openova/app:1 .\n", "names no --file"},
		"a context somewhere else":  {appContainerfile, strings.Replace(appBuild, "context: .", "context: $HOME/x", 1), "the build context"},
	} {
		t.Run(name, func(t *testing.T) {
			code, report := imagePaths(t, pathsWorkflow([]string{"**"}, nil, c.steps), map[string]string{"app/Containerfile": c.containerfile})
			if code != 1 || !strings.Contains(report, ".github/workflows/build-app.yaml: ") || !strings.Contains(report, c.says) {
				t.Errorf("exit %d, want 1 and %q:\n%s", code, c.says, report)
			}
		})
	}
	code, report := imagePaths(t, pathsWorkflow([]string{"**"}, nil, appBuild), map[string]string{
		"go/lib/b/b.go": "package b\n\nimport _ \"github.com/openova-io/openova/core/x\"\n"})
	if code != 1 || !strings.Contains(report, "imports github.com/openova-io/openova/core/x, and go.mod replaces no module that holds it") {
		t.Errorf("a package of ours outside every module: exit %d\n%s", code, report)
	}
}

// The compiled files are those the go command itself finds, so the check and the build agree.
func TestCompiledFilesAreThoseOfTheGoCommand(t *testing.T) {
	setGitEnv(t)
	for k, v := range map[string]string{"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "0", "GOPROXY": "off", "GOFLAGS": "-mod=mod", "GOWORK": "off", "GOTOOLCHAIN": "local"} {
		t.Setenv(k, v)
	}
	_, work := scratchRemote(t)
	for f, text := range appTree {
		writeFile(t, work, f, text)
	}
	for f, text := range map[string]string{"go/lib/b/b_amd64.s": "\n", "go/lib/b/b.h": "\n", "go/lib/b/b_arm64.s": "\n", "go/app/go.sum": "\n"} {
		writeFile(t, work, f, text)
	}
	commitAll(t, work, "feat: the app")
	const form = `{{if not .Standard}}{{$d := .Dir}}{{range .GoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{range .SFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{range .HFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{range .EmbedFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{end}}`
	out, err := command(path.Join(work, "go/app"), "go", "list", "-deps", "-f", form, "./cmd/app").Output()
	if err != nil {
		t.Fatal(err)
	}
	top := mustGit(t, work, "rev-parse", "--show-toplevel")
	want := strings.Fields(strings.ReplaceAll(string(out), top+"/", ""))
	sort.Strings(want)
	tree, err := readTree(gitRepo{dir: work}, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]bool{}
	if _, err := tree.compile("go/app/cmd/app", set); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"go/app/go.mod", "go/app/go.sum", "go/lib/go.mod"} {
		if !set[f] {
			t.Errorf("%s is not among the files the program is compiled from", f)
		}
		delete(set, f)
	}
	if got := sortedKeys(set); len(want) == 0 || strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("compiled %q, the go command names %q", got, want)
	}
}

// The node content has one definition of its code, the one the cut compares (builtfrom.go).
func TestImagePathsTakesTheNodeContentsOwnDefinition(t *testing.T) {
	flow := pathsWorkflow([]string{"none/**"}, nil, strings.Replace(appBuild, "app/Containerfile", nodeContentImage, 1))
	_, report := imagePaths(t, flow, map[string]string{
		nodeContentImage:               "FROM scratch\nCOPY infra/providers /p\nCOPY docs /d\n",
		"infra/providers/x/main.tf":    "x\n",
		"infra/providers/x/other.yaml": "x\n",
		"docs/run.txt":                 "x\n",
	})
	for file, in := range map[string]bool{nodeContentImage: true, "infra/providers/x/main.tf": true, "docs/run.txt": true, "other.yaml": false, "words.md": false, "more file(s)": false} {
		if strings.Contains(report, file) != in {
			t.Errorf("%s named: %v, want %v:\n%s", file, !in, in, report)
		}
	}
}

// The check holds this repository: it reads every workflow that builds an image of ours, and the
// builds of the platform's programs are among them.
func TestEveryImageOfThisRepositoryIsBuiltWhenItsCodeChanges(t *testing.T) {
	g := gitRepo{dir: repoRoot(t)}
	found, judged, err := judgePaths(g, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if judged < 40 {
		t.Errorf("%d image builds were read, want every one of the repository", judged)
	}
	for _, f := range found {
		t.Error(f)
	}
}

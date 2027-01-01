package main

// imagepaths.go: does a change of any file an image is built from start the build of that image?
//
// The push paths of a build workflow are this repository's one definition of an image's code:
// `release-cut images` finds an image older than its code by them. `release-cut image-paths` holds
// that definition to the truth: it computes from one commit the files each image is built from and
// refuses every file that the workflow's push paths do not match. The pull request paths, where a
// workflow has them, are held to the same files, so that a change is built before it is merged; a
// path that only they name builds in the pull request, publishes nothing, and starts nothing on main.
//
// The files of an image, for each step of a workflow that builds one:
//
//   - its Containerfile, and what the stages that reach the image copy from the build context;
//   - for each `go build`, `go install` and `go run` of those stages, every package of this
//     repository the program is compiled from, as `go list -deps` finds them (go/build reads the
//     commit's files for linux/amd64 without cgo; a module that a local `replace` names is read where
//     it lies), with the files they embed, and the module files. Of a folder such a stage copies that
//     holds, or lies in, a module it compiles, only these count: `COPY . .` before a build does not
//     make the whole repository the image's code. A command of the stage that reads another file of
//     that folder is not seen;
//   - for the image of the node content, the files builtfrom.go compares: one definition, not two;
//   - for a context the workflow fills itself (a folder of runner.temp), the programs the steps before
//     compile and the paths they name (a word with a / in it, from the folder the step runs in). A
//     file that a script they call reads is not seen.
//
// A form it does not read is an error that names the line, never a file left out. A path that is
// wider than the image is no finding: it costs a build, not a release.

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/build"
	"io"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

func runImagePaths(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("image-paths", flag.ContinueOnError)
	fl.SetOutput(stderr)
	repo := fl.String("repo", ".", "the checkout")
	commit := fl.String("commit", "HEAD", "the commit that is judged")
	if err := fl.Parse(args); err != nil || fl.NArg() != 0 {
		return 2
	}
	found, judged, err := judgePaths(gitRepo{dir: *repo}, *commit)
	if err != nil {
		return exitCode(stderr, "image-paths", err)
	}
	for _, f := range found {
		say(stderr, "%s\n", f)
	}
	if len(found) > 0 {
		say(stderr, "image-paths: %d finding(s) above. A change of a missing path is merged and starts no build of the image: add the path to the workflow. A form that is not read is written as imagepaths.go reads it\n", len(found))
		return 1
	}
	say(stdout, "image-paths: every file that %d image build(s) are made from starts its build\n", judged)
	return 0
}

// judgePaths names each folder whose files an image is built from and a workflow's paths miss.
func judgePaths(g gitRepo, commit string) (found []string, judged int, err error) {
	if g.dir, err = g.line("rev-parse", "--show-toplevel"); err != nil {
		return nil, 0, err
	}
	workflows, err := (&imageJudge{g: g, commit: commit}).imageBuilds()
	if err != nil {
		return nil, 0, err
	}
	t, err := readTree(g, commit)
	if err != nil {
		return nil, 0, err
	}
	for _, w := range workflows {
		if w.why != "" {
			found = append(found, w.workflow+": "+w.why)
			continue
		}
		steps, err := buildSteps(w)
		if err != nil {
			found = append(found, fmt.Sprintf("%s: %v", w.workflow, err))
			continue
		}
		requested, err := eventPaths(w.lines, "pull_request")
		if err != nil && !errors.Is(err, errNotStarted) {
			return nil, 0, refuse("%s: %v", w.workflow, err)
		}
		push, err := newPathFilter(w.paths)
		if err != nil {
			return nil, 0, refuse("%s: %v", w.workflow, err)
		}
		pull, err := newPathFilter(requested)
		if err != nil {
			return nil, 0, refuse("%s: %v", w.workflow, err)
		}
		for _, s := range steps {
			files, err := t.sources(s)
			judged++
			if err != nil {
				found = append(found, fmt.Sprintf("%s: %s: %v", w.workflow, s.file, err))
				continue
			}
			image := strings.Join(s.images, ", ")
			missing := func(event string, f pathFilter, note func(string) string) {
				byFolder := map[string][]string{}
				for file := range files {
					if !f.match(file) {
						byFolder[path.Dir(file)] = append(byFolder[path.Dir(file)], file)
					}
				}
				for _, folder := range sortedKeys(byFolder) {
					list := byFolder[folder]
					sort.Strings(list)
					more := ""
					if len(list) > 1 {
						more = fmt.Sprintf(" and %d more file(s) of %s", len(list)-1, folder)
					}
					found = append(found, fmt.Sprintf("%s: on.%s.paths misses %s%s, which %s is built from%s", w.workflow, event, list[0], more, image, note(list[0])))
				}
			}
			missing("push", push, func(file string) string {
				if len(requested) > 0 && pull.match(file) {
					return " (on.pull_request.paths names it: the pull request builds and publishes nothing, and its merge starts no build)"
				}
				return ""
			})
			missing("pull_request", pull, func(string) string { return "" })
		}
	}
	return found, judged, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// imageStep is one image build of a workflow: the Containerfile and the folder of the repository
// that is its context. filled: the workflow fills the context with these scripts instead.
type imageStep struct {
	images  []string
	file    string
	context string
	filled  []script
}

// script is a piece of shell and the folder it starts in.
type script struct {
	text, dir string
	vars      map[string][]string
}

var (
	buildAction   = regexp.MustCompile(`uses:\s*docker/build-push-action@`)
	dockerCommand = regexp.MustCompile(`\bdocker (?:buildx )?build\s.*`)
	expression    = regexp.MustCompile(`\$\{\{\s*([\w.-]+)\s*\}\}`)
	ourImage      = regexp.MustCompile(`ghcr\.io/(openova-io/[^\s"':@$,]+)`)
)

// buildSteps are the image builds of a workflow, each Containerfile and context once. A build of
// one stage (target:) that pushes nothing is a test of that stage; the image is built by another step.
func buildSteps(w imageBuild) ([]imageStep, error) {
	lines := w.lines
	env := workflowEnv(lines)
	checkout := ""
	for i, l := range lines {
		if !blankOrComment(l) && strings.Contains(l, "uses: actions/checkout@") {
			if p := withOf(lines, i)["path"].value; p != "" {
				checkout = p + "/"
			}
		}
	}
	var out []imageStep
	seen := map[string]bool{}
	add := func(i int, context, file, tags string) error {
		var services []string
		if m := regexp.MustCompile(`\$\{\{\s*matrix\.([\w-]+)\s*\}\}`).FindStringSubmatch(context + file); m != nil {
			v, err := matrixValues(lines, m[1])
			if err != nil {
				return err
			}
			services = v
		} else {
			services = []string{""}
		}
		for _, service := range services {
			at := func(s string) (string, error) {
				s, err := expandExpressions(s, env, service)
				if err != nil {
					return "", fmt.Errorf("line %d: %w", i+1, err)
				}
				return path.Clean(strings.TrimPrefix(s+"/", checkout)), nil
			}
			s := imageStep{images: w.images}
			var err error
			if s.context, err = at(context); err != nil {
				return err
			}
			if s.file, err = at(file); err != nil {
				return err
			}
			if named := namedImages(tags, env, service); len(named) > 0 {
				s.images = named
			}
			if strings.HasPrefix(s.context, "$RUNNER_TEMP") {
				s.filled = stepsBefore(lines, i, env)
			} else if strings.ContainsAny(s.context, "$:") {
				return fmt.Errorf("line %d: the build context %q cannot be read", i+1, context)
			}
			if k := s.context + "\n" + s.file; !seen[k] {
				seen[k] = true
				out = append(out, s)
			}
		}
		return nil
	}
	for i, l := range lines {
		switch {
		case blankOrComment(l):
		case buildAction.MatchString(l):
			with := withOf(lines, i)
			if target := with["target"].value; target != "" {
				if push := with["push"].value; push != "" && push != "false" {
					return nil, fmt.Errorf("line %d: a build that pushes the stage %s alone is not read", i+1, target)
				}
				continue
			}
			context, file := with["context"].value, with["file"].value
			if context == "" || file == "" {
				return nil, fmt.Errorf("line %d: the build names no context or no file", i+1)
			}
			tags := with["tags"].value
			if n := with["tags"].line; n > 0 {
				tags += "\n" + block(lines, n)
			}
			if err := add(i, context, file, tags); err != nil {
				return nil, err
			}
		case dockerCommand.MatchString(l):
			text := l
			for n := i; strings.HasSuffix(strings.TrimSpace(lines[n]), `\`) && n+1 < len(lines); n++ {
				text = strings.TrimSuffix(strings.TrimSpace(text), `\`) + " " + strings.TrimSpace(lines[n+1])
			}
			context, file, err := dockerBuild(dockerCommand.FindString(text))
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", i+1, err)
			}
			if err := add(i, context, file, ""); err != nil {
				return nil, err
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("it builds an image and no step that builds one can be read")
	}
	return out, nil
}

// dockerBuild reads the context and the file of a `docker build` line.
func dockerBuild(line string) (context, file string, err error) {
	commands, err := shellCommands(line)
	if err != nil || len(commands) == 0 {
		return "", "", fmt.Errorf("the docker build cannot be read: %q (%w)", line, err)
	}
	words := commands[0]
	context = words[len(words)-1]
	for i, w := range words {
		if (w == "--file" || w == "-f") && i+1 < len(words) {
			file = words[i+1]
		} else if f, ok := strings.CutPrefix(w, "--file="); ok {
			file = f
		}
	}
	switch context {
	case "${GITHUB_WORKSPACE}", "$GITHUB_WORKSPACE":
		context = "."
	}
	if file == "" || strings.HasPrefix(context, "-") {
		return "", "", fmt.Errorf("the docker build names no --file or no context: %q", line)
	}
	return context, file, nil
}

// withOf is the mapping with: of the step that holds line i.
func withOf(lines []string, i int) map[string]valueLine {
	at, ok := keysBeside(lines, i)["with"]
	if !ok || at.value != "" {
		return nil
	}
	for n := at.line + 1; n < len(lines); n++ {
		if !blankOrComment(lines[n]) {
			return keysBeside(lines, n)
		}
	}
	return nil
}

// block is the lines below line i that are indented deeper: a block scalar, or a mapping.
func block(lines []string, i int) string {
	var out []string
	for _, l := range lines[i+1:] {
		if strings.TrimSpace(l) != "" && indent(l) <= keyColumn(lines[i]) {
			break
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

// workflowEnv are the variables of every env: of a workflow. One that has two values is not read.
func workflowEnv(lines []string) map[string]string {
	out := map[string]string{}
	for i, l := range lines {
		if blankOrComment(l) || strings.TrimSpace(body(l)) != "env:" {
			continue
		}
		for _, v := range strings.Split(block(lines, i), "\n") {
			k, value := plainPair(v)
			if k == "" || blankOrComment(v) {
				continue
			}
			if old, ok := out[k]; ok && old != value {
				value = ""
			}
			out[k] = value
		}
	}
	return out
}

func expandExpressions(s string, env map[string]string, service string) (string, error) {
	for depth := 0; depth < 4 && strings.Contains(s, "${{"); depth++ {
		s = expression.ReplaceAllStringFunc(s, func(e string) string {
			name := expression.FindStringSubmatch(e)[1]
			key, ofEnv := strings.CutPrefix(name, "env.")
			switch {
			case ofEnv && env[key] != "":
				return env[key]
			case strings.HasPrefix(name, "matrix.") && service != "":
				return service
			case name == "github.workspace":
				return "."
			case name == "runner.temp":
				return "$RUNNER_TEMP"
			}
			return e
		})
	}
	if strings.Contains(s, "${{") {
		return "", fmt.Errorf("%q cannot be read", s)
	}
	return s, nil
}

// namedImages are the images of ours that the tags of a step name.
func namedImages(tags string, env map[string]string, service string) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range strings.Split(tags, "\n") {
		s := expression.ReplaceAllStringFunc(l, func(e string) string {
			if v, err := expandExpressions(e, env, service); err == nil {
				return v
			}
			return "$"
		})
		if m := ourImage.FindStringSubmatch(s); m != nil && !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

// stepsBefore are the scripts of the job that run before line i.
func stepsBefore(lines []string, i int, env map[string]string) []script {
	job := i
	for job > 0 && (blankOrComment(lines[job]) || indent(lines[job]) > 2) {
		job--
	}
	vars := map[string][]string{}
	for k, v := range env {
		vars[k] = []string{v}
	}
	var out []script
	for n := job; n < i; n++ {
		if blankOrComment(lines[n]) {
			continue
		}
		k, v := plainPair(lines[n])
		if k != "run" {
			continue
		}
		if strings.HasPrefix(v, "|") || strings.HasPrefix(v, ">") {
			v = block(lines, n)
		}
		dir := keysBeside(lines, n)["working-directory"].value
		out = append(out, script{text: strings.ReplaceAll(v, "\\\n", " "), dir: path.Clean(dir), vars: vars})
	}
	return out
}

// sourceTree is the files of one commit.
type sourceTree struct {
	files   map[string]bool
	folders map[string][]fs.FileInfo // of each folder, by name
	text    map[string]string        // of the files a build is computed from
	ctx     build.Context
}

// treeEntry is a file or folder of the commit as go/build asks for it.
type treeEntry struct {
	name string
	dir  bool
}

func (e treeEntry) Name() string       { return e.name }
func (e treeEntry) Size() int64        { return 0 }
func (e treeEntry) ModTime() time.Time { return time.Time{} }
func (e treeEntry) IsDir() bool        { return e.dir }
func (e treeEntry) Sys() any           { return nil }
func (e treeEntry) Mode() fs.FileMode {
	if e.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}

func readTree(g gitRepo, commit string) (*sourceTree, error) {
	list, err := g.run("ls-tree", "-r", "-z", "--name-only", "--full-tree", commit)
	if err != nil {
		return nil, err
	}
	t := &sourceTree{files: map[string]bool{}, folders: map[string][]fs.FileInfo{}, text: map[string]string{}}
	t.folders["."] = nil
	var read []string
	for _, f := range strings.Split(strings.TrimSuffix(list, "\x00"), "\x00") {
		t.files[f] = true
		t.folders[path.Dir(f)] = append(t.folders[path.Dir(f)], treeEntry{name: path.Base(f)})
		switch base := path.Base(f); {
		case strings.HasSuffix(base, "_test.go"), strings.Contains(f, "\n"):
		case path.Ext(base) == ".go", path.Ext(base) == ".s", path.Ext(base) == ".h", base == "go.mod",
			strings.HasPrefix(base, "Containerfile"), strings.HasPrefix(base, "Dockerfile"):
			read = append(read, f)
		}
	}
	for d := range t.folders {
		for d != "." {
			up := path.Dir(d)
			_, known := t.folders[up]
			t.folders[up] = append(t.folders[up], treeEntry{name: path.Base(d), dir: true})
			if known {
				break
			}
			d = up
		}
	}
	if err := t.readText(g, commit, read); err != nil {
		return nil, err
	}
	t.ctx = build.Context{
		GOOS: "linux", GOARCH: "amd64", Compiler: "gc", ReleaseTags: build.Default.ReleaseTags,
		JoinPath:  path.Join,
		IsAbsPath: path.IsAbs,
		HasSubdir: func(string, string) (string, bool) { return "", false },
		IsDir:     func(p string) bool { _, ok := t.folders[path.Clean(p)]; return ok },
		ReadDir: func(p string) (list []fs.FileInfo, err error) {
			for _, e := range t.folders[path.Clean(p)] { // go/build opens what it lists: no tests
				if _, read := t.text[path.Join(p, e.Name())]; read {
					list = append(list, e)
				}
			}
			return list, nil
		},
		OpenFile: func(p string) (io.ReadCloser, error) {
			text, ok := t.text[path.Clean(p)]
			if !ok {
				return nil, fs.ErrNotExist
			}
			return io.NopCloser(strings.NewReader(text)), nil
		},
	}
	return t, nil
}

// readText reads the files in one run of git.
func (t *sourceTree) readText(g gitRepo, commit string, files []string) error {
	cmd := g.git("cat-file", "--batch")
	var in strings.Builder
	for _, f := range files {
		in.WriteString(commit + ":" + f + "\n")
	}
	var out, errb bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(in.String()), &out, &errb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git cat-file --batch: %w: %s", err, strings.TrimSpace(errb.String()))
	}
	for _, f := range files {
		head, err := out.ReadString('\n')
		h := strings.Fields(head)
		if err != nil || len(h) != 3 {
			return fmt.Errorf("git cat-file --batch: %s: %q (%v)", f, strings.TrimSpace(head), err)
		}
		n, err := strconv.Atoi(h[2])
		if err != nil || out.Len() < n+1 {
			return fmt.Errorf("git cat-file --batch: %s: %q is cut off", f, strings.TrimSpace(head))
		}
		t.text[f] = string(out.Next(n))
		out.Next(1)
	}
	return nil
}

func (t *sourceTree) has(p string) bool {
	_, folder := t.folders[p]
	return folder || t.files[p]
}

// take adds the file p, or every file of the folder p.
func (t *sourceTree) take(set map[string]bool, p string) {
	if t.files[p] {
		set[p] = true
		return
	}
	for f := range t.files {
		if under(f, p) {
			set[f] = true
		}
	}
}

// under: p is folder or lies in it (. is the repository, / the root of a stage).
func under(p, folder string) bool {
	return folder == "." || folder == "/" || p == folder || strings.HasPrefix(p, folder+"/")
}

// sources are the files the image of one step is built from.
func (t *sourceTree) sources(s imageStep) (map[string]bool, error) {
	text, ok := t.text[s.file]
	if !ok {
		return nil, errors.New("the commit holds no such file")
	}
	set := map[string]bool{s.file: true}
	if s.file == nodeContentImage {
		from, err := contentSources(text)
		if err != nil {
			return nil, err
		}
		for f := range t.files {
			if inContent(from, f) {
				set[f] = true
			}
		}
		return set, nil
	}
	stages, err := readStages(text)
	if err != nil {
		return nil, err
	}
	c := imageFiles{t: t, step: s, stages: stages, set: set}
	if s.filled != nil {
		if err := c.filled(); err != nil {
			return nil, err
		}
	}
	return set, c.stage(len(stages)-1, map[int]bool{})
}

// imageFiles collects the files of one image.
type imageFiles struct {
	t      *sourceTree
	step   imageStep
	stages []stage
	set    map[string]bool
}

// filled reads the scripts that fill a context: what they compile, and each path of the
// repository they name.
func (c *imageFiles) filled() error {
	var modules, named []string
	for _, s := range c.step.filled {
		builds, err := goBuilds(s)
		if err != nil {
			return err
		}
		for _, b := range builds {
			compiled, err := c.t.compile(b, c.set)
			if err != nil {
				return err
			}
			modules = append(modules, compiled...)
		}
		words, err := expandWords(strings.FieldsFunc(s.text, func(r rune) bool { return strings.ContainsRune(" \t\n\"'();|&=:", r) }), s.vars, true)
		if err != nil {
			return err
		}
		for _, w := range words {
			p := path.Join(s.dir, strings.TrimPrefix(w, "$PWD/"))
			if strings.Contains(w+p, "/") && c.t.has(p) {
				named = append(named, p)
			}
		}
	}
	for _, p := range named {
		if c.t.files[p] || !touchesModule(p, modules) {
			c.t.take(c.set, p)
		}
	}
	return nil
}

func touchesModule(folder string, modules []string) bool {
	for _, m := range modules {
		if under(folder, m) || under(m, folder) {
			return true
		}
	}
	return false
}

// stage collects the files of one stage and of the stages it takes from.
func (c *imageFiles) stage(n int, seen map[int]bool) error {
	if n < 0 || seen[n] {
		return nil
	}
	seen[n] = true
	s := c.stages[n]
	if err := c.stage(s.base, seen); err != nil {
		return err
	}
	var modules []string
	for _, run := range s.scripts {
		builds, err := goBuilds(run)
		if err != nil {
			return err
		}
		for _, b := range builds {
			dir, known, err := c.repoPath(n, b)
			if err != nil {
				return err
			}
			if !known {
				return fmt.Errorf("it compiles %s, and no COPY brings that folder", b)
			}
			if dir == "" {
				continue // code of another repository, fetched by a stage
			}
			compiled, err := c.t.compile(dir, c.set)
			if err != nil {
				return err
			}
			modules = append(modules, compiled...)
		}
	}
	for _, y := range s.copies {
		if y.stage >= 0 {
			if err := c.stage(y.stage, seen); err != nil {
				return err
			}
			for _, src := range y.sources {
				p, _, err := c.repoPath(y.stage, src)
				if err != nil {
					return err
				}
				if p != "" && c.t.has(p) {
					c.t.take(c.set, p)
				}
			}
			continue
		}
		if y.external || c.step.filled != nil {
			continue
		}
		for _, src := range y.sources {
			list, err := c.contextPaths(src)
			if err != nil {
				return err
			}
			for _, p := range list {
				if c.t.files[p] || !touchesModule(p, modules) {
					c.t.take(c.set, p)
				}
			}
		}
	}
	return nil
}

// contextPaths are the files and folders of the repository one source of a COPY names.
func (c *imageFiles) contextPaths(src string) ([]string, error) {
	p := path.Join(c.step.context, src)
	if !strings.ContainsAny(src, "*?[") {
		if !c.t.has(p) {
			return nil, fmt.Errorf("it copies %s, which the commit does not hold", p)
		}
		return []string{p}, nil
	}
	var out []string
	for _, e := range c.t.folders[path.Dir(p)] {
		if ok, err := path.Match(path.Base(p), e.Name()); err != nil {
			return nil, err
		} else if ok {
			out = append(out, path.Join(path.Dir(p), e.Name()))
		}
	}
	return out, nil
}

// repoPath is the path of the repository that lies at p in stage n. known: a COPY brings p; an
// empty path with it is something a stage made or fetched itself.
func (c *imageFiles) repoPath(n int, p string) (repo string, known bool, err error) {
	best := -1
	s := c.stages[n]
	for i, y := range s.copies {
		if under(p, y.to) && (best < 0 || len(y.to) >= len(s.copies[best].to)) {
			if y.stage < 0 && !y.external && !c.anyFolder(y.sources) && p == y.to {
				continue // a COPY of files into the folder p, not of the folder itself
			}
			best = i
		}
	}
	if best < 0 {
		if s.base >= 0 {
			return c.repoPath(s.base, p)
		}
		return "", false, nil
	}
	y := s.copies[best]
	rest := strings.TrimPrefix(strings.TrimPrefix(p, y.to), "/")
	if y.external {
		return "", true, nil
	}
	if y.stage >= 0 {
		for _, src := range y.sources {
			if repo, _, err = c.repoPath(y.stage, path.Join(src, rest)); err != nil || repo != "" {
				return repo, true, err
			}
		}
		return "", true, nil
	}
	if c.step.filled != nil {
		return "", true, nil
	}
	for _, src := range y.sources {
		list, err := c.contextPaths(src)
		if err != nil {
			return "", false, err
		}
		for _, l := range list {
			if c.t.files[l] && path.Base(l) == rest || c.t.files[l] && rest == "" {
				return l, true, nil
			}
			if !c.t.files[l] && c.t.has(path.Join(l, rest)) {
				return path.Join(l, rest), true, nil
			}
		}
	}
	return "", true, nil
}

func (c *imageFiles) anyFolder(sources []string) bool {
	for _, src := range sources {
		if _, ok := c.t.folders[path.Join(c.step.context, src)]; ok {
			return true
		}
	}
	return false
}

var (
	moduleLine  = regexp.MustCompile(`(?m)^module\s+(\S+)`)
	replaceLine = regexp.MustCompile(`(?m)^\s*(?:replace\s+)?(\S+)(?:\s+v\S+)?\s+=>\s+(\.\S*)`)
)

// compile adds every file of this repository that the program in the folder dir is compiled from,
// and names the folders of its module and of the modules a `replace` of it names.
func (t *sourceTree) compile(dir string, set map[string]bool) ([]string, error) {
	module := dir
	for !t.files[path.Join(module, "go.mod")] {
		if module == "." {
			return nil, fmt.Errorf("it compiles %s, which lies in no Go module", dir)
		}
		module = path.Dir(module)
	}
	mod := t.text[path.Join(module, "go.mod")]
	name := moduleLine.FindStringSubmatch(mod)
	if name == nil {
		return nil, fmt.Errorf("%s/go.mod names no module", module)
	}
	at := map[string]string{name[1]: module}
	modules := []string{module}
	set[path.Join(module, "go.mod")] = true
	if sum := path.Join(module, "go.sum"); t.files[sum] {
		set[sum] = true
	}
	for _, r := range replaceLine.FindAllStringSubmatch(mod, -1) {
		at[r[1]] = path.Join(module, r[2])
		modules = append(modules, at[r[1]])
		// the module file of a replaced module holds the versions its packages ask for
		set[path.Join(at[r[1]], "go.mod")] = true
	}
	todo, seen := []string{dir}, map[string]bool{dir: true}
	for len(todo) > 0 {
		folder := todo[0]
		todo = todo[1:]
		p, err := t.ctx.ImportDir(folder, 0)
		if err != nil {
			return nil, fmt.Errorf("%s is compiled into the image and cannot be read: %w", folder, err)
		}
		for _, list := range [][]string{p.GoFiles, p.SFiles, p.HFiles} {
			for _, f := range list {
				set[path.Join(folder, f)] = true
			}
		}
		for _, pattern := range p.EmbedPatterns {
			t.embedded(folder, pattern, set)
		}
		for _, i := range p.Imports {
			next, ours, err := packageFolder(i, at)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", folder, err)
			}
			if ours && !seen[next] {
				seen[next] = true
				todo = append(todo, next)
			}
		}
	}
	return modules, nil
}

// packageFolder is the folder of an imported package; ours: it is one of this repository.
func packageFolder(imported string, modules map[string]string) (folder string, ours bool, err error) {
	best := ""
	for m := range modules {
		if under(imported, m) && len(m) > len(best) {
			best = m
		}
	}
	if best != "" {
		return path.Join(modules[best], strings.TrimPrefix(imported, best)), true, nil
	}
	if under(imported, "github.com/openova-io/openova") {
		return "", false, fmt.Errorf("it imports %s, and go.mod replaces no module that holds it", imported)
	}
	return "", false, nil
}

// embedded adds the files a //go:embed pattern of the folder names, as Go reads it: of a folder,
// without the names that begin with . or _ unless the pattern begins with all:. A pattern that no
// file of the commit matches names what another stage makes; that stage's files count there.
func (t *sourceTree) embedded(folder, pattern string, set map[string]bool) {
	pattern, all := strings.CutPrefix(pattern, "all:")
	for f := range t.files {
		if f == folder || !under(f, folder) {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(f, strings.TrimPrefix(folder+"/", "./")), "/")
		for n := 1; n <= len(parts); n++ {
			if ok, _ := path.Match(path.Clean(pattern), strings.Join(parts[:n], "/")); !ok && pattern != "." {
				continue
			}
			hidden := false
			for _, p := range parts[n:] {
				hidden = hidden || p[0] == '.' || p[0] == '_'
			}
			if all || !hidden {
				set[f] = true
			}
		}
	}
}

// stage is one FROM of a Containerfile.
type stage struct {
	name    string
	base    int // the stage it starts from, -1: an image of a registry
	dir     string
	vars    map[string][]string
	copies  []stageCopy
	scripts []script
}

// stageCopy is one COPY or ADD; stage is the stage it copies from (-1: the build context), external
// an image of a registry or an address.
type stageCopy struct {
	stage    int
	external bool
	sources  []string
	to       string
}

// readStages reads the stages of a Containerfile.
func readStages(text string) ([]stage, error) {
	var out []stage
	global := map[string][]string{}
	named := func(name string) int {
		for i := len(out) - 1; i >= 0; i-- {
			if strings.EqualFold(out[i].name, name) || strconv.Itoa(i) == name {
				return i
			}
		}
		return -1
	}
	for _, l := range instructions(text) {
		op, rest, _ := strings.Cut(l, " ")
		op, rest = strings.ToUpper(op), strings.TrimSpace(rest)
		vars := global
		var s *stage
		if len(out) > 0 {
			s = &out[len(out)-1]
			vars = s.vars
		}
		if op == "ARG" || op == "ENV" {
			for _, w := range strings.Fields(rest) {
				if k, v, ok := strings.Cut(w, "="); ok {
					vars[k] = []string{strings.Trim(v, `"'`)}
				}
			}
			continue
		}
		if op == "FROM" {
			f := strings.Fields(rest)
			for len(f) > 0 && strings.HasPrefix(f[0], "--") {
				f = f[1:]
			}
			if len(f) == 0 {
				return nil, fmt.Errorf("%q cannot be read", l)
			}
			n := stage{base: named(f[0]), dir: "/", vars: map[string][]string{}}
			if n.base >= 0 {
				n.dir = out[n.base].dir
				for k, v := range out[n.base].vars {
					n.vars[k] = v
				}
			}
			if len(f) == 3 {
				n.name = f[2]
			}
			out = append(out, n)
			continue
		}
		if s == nil {
			return nil, fmt.Errorf("%q stands before the first FROM", l)
		}
		var err error
		switch op {
		case "WORKDIR":
			var to []string
			if to, err = expandWords([]string{strings.Trim(rest, `"'`)}, s.vars, false); err == nil {
				s.dir = joinAbs(s.dir, to[0])
			}
		case "COPY", "ADD":
			var y stageCopy
			if y, err = readCopy(rest, *s, named); err == nil {
				s.copies = append(s.copies, y)
			}
		case "RUN":
			err = readRun(rest, s)
		}
		if err != nil {
			return nil, fmt.Errorf("%q: %w", l, err)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("it has no FROM")
	}
	return out, nil
}

// instructions are the instructions of a Containerfile, each on one line.
func instructions(text string) []string {
	var out []string
	open := false
	for _, l := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		part, more := strings.CutSuffix(t, `\`)
		if open {
			out[len(out)-1] += " " + part
		} else {
			out = append(out, part)
		}
		open = more
	}
	return out
}

func joinAbs(dir, p string) string {
	if path.IsAbs(p) {
		return path.Clean(p)
	}
	return path.Join(dir, p)
}

func readCopy(rest string, s stage, named func(string) int) (stageCopy, error) {
	y := stageCopy{stage: -1}
	for strings.HasPrefix(rest, "--") {
		var option string
		option, rest, _ = strings.Cut(rest, " ")
		rest = strings.TrimSpace(rest)
		if option == "--parents" {
			return y, errors.New("--parents is not read")
		}
		if from, ok := strings.CutPrefix(option, "--from="); ok {
			y.stage = named(from)
			y.external = y.stage < 0
		}
	}
	words := strings.Fields(rest)
	if strings.HasPrefix(rest, "[") {
		words = nil
		if err := json.Unmarshal([]byte(rest), &words); err != nil {
			return y, err
		}
	}
	if len(words) < 2 || strings.HasPrefix(rest, "<<") {
		return y, errors.New("its sources cannot be read")
	}
	words, err := expandWords(words, s.vars, false)
	if err != nil {
		return y, err
	}
	for i, w := range words {
		words[i] = strings.Trim(w, `"'`)
	}
	if strings.Contains(words[0], "://") {
		y.external = true
	}
	y.sources = words[:len(words)-1]
	if y.stage >= 0 {
		for i, src := range y.sources {
			y.sources[i] = path.Join("/", src)
		}
	}
	y.to = joinAbs(s.dir, words[len(words)-1])
	return y, nil
}

func readRun(rest string, s *stage) error {
	for strings.HasPrefix(rest, "--") {
		var option string
		option, rest, _ = strings.Cut(rest, " ")
		if strings.Contains(option, "type=bind") {
			return errors.New("a bind mount is not read")
		}
		rest = strings.TrimSpace(rest)
	}
	if strings.HasPrefix(rest, "<<") {
		return errors.New("a script behind << is not read")
	}
	if strings.HasPrefix(rest, "[") {
		var words []string
		if err := json.Unmarshal([]byte(rest), &words); err != nil {
			return err
		}
		for i, w := range words {
			words[i] = "'" + w + "'"
		}
		rest = strings.Join(words, " ")
	}
	s.scripts = append(s.scripts, script{text: rest, dir: s.dir, vars: s.vars})
	return nil
}

var (
	goBuildText = regexp.MustCompile(`\bgo["']?[ ,]+["']?(?:build|install|run)\b`)
	assignment  = regexp.MustCompile(`^([A-Za-z_]\w*)=(.*)$`)
	variable    = regexp.MustCompile(`\$(?:\{(\w+)\}|(\w+))`)
	// the options of go build, install and run that are followed by their value.
	goOptionValue = map[string]bool{"o": true, "ldflags": true, "gcflags": true, "asmflags": true, "buildmode": true, "p": true, "mod": true, "exec": true}
	// the options that change which files are compiled.
	goOptionUnread = map[string]bool{"tags": true, "C": true, "modfile": true, "overlay": true}
)

// goBuilds are the folders of the programs a script compiles, joined with the folder it runs in; a
// program named by its module and version (path@v1) is not of this repository.
func goBuilds(s script) ([]string, error) {
	if !goBuildText.MatchString(s.text) {
		return nil, nil
	}
	commands, err := shellCommands(s.text)
	if err != nil {
		return nil, err
	}
	vars := map[string][]string{}
	for k, v := range s.vars {
		vars[k] = v
	}
	var out, before []string
	dir, read := s.dir, 0
	for _, c := range commands {
		for len(c) > 0 {
			switch c[0] {
			case "do", "then", "else", "elif", "if", "while", "until", "!", "{", "}", "exec":
				c = c[1:]
				continue
			case "(":
				before = append(before, dir)
				c = c[1:]
				continue
			case ")":
				if n := len(before); n > 0 {
					dir, before = before[n-1], before[:n-1]
				}
				c = c[1:]
				continue
			}
			m := assignment.FindStringSubmatch(c[0])
			if m == nil {
				break
			}
			if strings.HasPrefix(c[0], "GOFLAGS=") && strings.Contains(c[0], "-tags") {
				return nil, fmt.Errorf("%s is not read", c[0])
			}
			if len(c) == 1 {
				vars[m[1]] = []string{m[2]}
			}
			c = c[1:]
		}
		if len(c) < 2 {
			continue
		}
		switch {
		case c[0] == "for" && len(c) > 3 && c[2] == "in":
			vars[c[1]] = c[3:]
		case c[0] == "cd":
			to, err := expandWords(c[1:2], vars, true)
			if err != nil {
				return nil, err
			}
			dir = joinAbs(dir, to[0])
		case path.Base(c[0]) == "go" && (c[1] == "build" || c[1] == "install" || c[1] == "run"):
			read++
			packages, err := goPackages(c)
			if err != nil {
				return nil, err
			}
			if packages, err = expandWords(packages, vars, false); err != nil {
				return nil, err
			}
			for _, p := range packages {
				if strings.Contains(p, "@") {
					continue
				}
				if strings.Contains(p, "...") || strings.HasSuffix(p, ".go") || p != "." && !strings.HasPrefix(p, "./") && !strings.HasPrefix(p, "../") {
					return nil, fmt.Errorf("the program %q of `go %s` cannot be read; name its folder as ./<path>", p, c[1])
				}
				out = append(out, joinAbs(dir, p))
			}
		}
	}
	if n := len(goBuildText.FindAllString(s.text, -1)); n != read {
		return nil, fmt.Errorf("it names go build %d time(s) and %d can be read", n, read)
	}
	return out, nil
}

// goPackages are the packages a go command names: the folder it runs in when it names none.
func goPackages(c []string) ([]string, error) {
	for i := 2; i < len(c); i++ {
		if !strings.HasPrefix(c[i], "-") {
			if c[1] == "run" {
				return c[i : i+1], nil
			}
			return c[i:], nil
		}
		name, _, whole := strings.Cut(strings.TrimLeft(c[i], "-"), "=")
		if goOptionUnread[name] {
			return nil, fmt.Errorf("`go %s -%s` is not read", c[1], name)
		}
		if !whole && goOptionValue[name] {
			i++
		}
	}
	return []string{"."}, nil
}

// expandWords replaces the variables of the words, one word for each value. A variable without a
// known value is an error, or stays as it is.
func expandWords(words []string, vars map[string][]string, keep bool) ([]string, error) {
	var out []string
	for _, w := range words {
		m := variable.FindStringSubmatchIndex(w)
		if m == nil {
			out = append(out, w)
			continue
		}
		name := variable.FindStringSubmatch(w)
		values, ok := vars[name[1]+name[2]]
		if !ok || len(values) == 1 && (values[0] == "" || strings.Contains(values[0], name[0])) {
			if !keep {
				return nil, fmt.Errorf("the value of %s is not known", name[0])
			}
			out = append(out, w)
			continue
		}
		for _, v := range values {
			more, err := expandWords([]string{w[:m[0]] + v + w[m[1]:]}, vars, keep)
			if err != nil {
				return nil, err
			}
			out = append(out, more...)
		}
	}
	return out, nil
}

// shellCommands splits a script into its commands and each into its words, without their quotes. A
// parenthesis is a command of its own.
func shellCommands(text string) ([][]string, error) {
	var out [][]string
	var words []string
	var word strings.Builder
	in := false // a word is open
	quote := rune(0)
	endWord := func() {
		if in {
			words = append(words, word.String())
			word.Reset()
			in = false
		}
	}
	end := func() {
		endWord()
		if len(words) > 0 {
			out = append(out, words)
			words = nil
		}
	}
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case r == '\\' && quote != '\'' && i+1 < len(runes):
			i++
			if runes[i] != '\n' {
				word.WriteRune(runes[i])
				in = true
			}
		case quote != 0:
			word.WriteRune(r)
		case r == '\'' || r == '"':
			quote, in = r, true
		case r == ' ' || r == '\t':
			endWord()
		case r == '#' && !in:
			for i+1 < len(runes) && runes[i+1] != '\n' {
				i++
			}
		case strings.ContainsRune(";&|\n", r):
			end()
		case r == '(' || r == ')':
			end()
			out = append(out, []string{string(r)})
		default:
			word.WriteRune(r)
			in = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("a quote %c of the script is not closed", quote)
	}
	end()
	return out, nil
}

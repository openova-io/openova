package main

// images.go: is each image of ours that a release names built from the code the release shows?
//
// An image is built by a workflow when a push to main changes one of the workflow's push paths, and
// the workflow then moves the pin that names the image. A build that did not run, failed, or ran
// before a later change leaves a release whose image lacks code its commit shows. `release-cut
// images` compares the three for every such workflow of one commit, from Git alone: it starts
// nothing, asks no registry and writes nothing in the repository.
//
//   - the workflows: every file of .github/workflows that builds an image and may write to the
//     registry (imageBuilds), the images it names, and its push paths, matched as GitHub matches
//     them (pathFilter: in their order, a later pattern wins);
//   - the pin: every place of the commit that names the image by tag or digest (imagePins);
//   - the commit the pin's image was built from (sourceOf): the tag when it is a commit; for a
//     digest the commit the writer named when it held the pin on release/pending, whose history
//     keeps every entry, or the commit its deploy commit on main names; for a version the commit
//     that wrote the version, because a published version is never moved.
//
// A commit after that one that changes a push path is a change the image lacks, with two
// exceptions. The release writer's own commits (a cut, a moved pin) write the release's lines, not
// code, and start no build. The workflow's own file is on its push paths and not in the image: a
// change of it alone is named and refuses nothing. A Markdown file is documentation, unless the
// image is told to hold it (documents). For an image pinned by a version, code is what
// the merge gate scripts/check-appversion-bumped-with-source.sh asks a new version for (sourceFile).

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// outsideTheRelease are the images a workflow builds and no file of a release pins, each with what
// it is for. An image that is neither pinned nor listed here is not judged, and refuses the cut:
// a pin in a form this file cannot read is never taken for an image nobody uses.
var outsideTheRelease = map[string]string{
	"openova-io/openova/cert-manager-dynadot-webhook": "no chart or kit file installs it",
	"openova-io/openova/ci-job":                       "the tools of the checks of this repository; no file of a release installs it",
	"openova-io/openova/d31-acceptance":               "a test image, run by hand against an installation",
	"openova-io/openova/pool-domain-manager":          "it runs beside the parent installation only, never from a release",
	"openova-io/vm-migration-controller":              "its chart names no image until it is installed: images.controller is empty",
	"openova-io/vm-migration-worker":                  "its chart names no image until it is installed: images.worker is empty",
}

// nodeContentRepository is pinned by a value whose name, not an image name beside it, says what it is.
const nodeContentRepository = "openova-io/openova/node-content"

const workflowDir = ".github/workflows/"

// imageBuild is one workflow that builds images of ours.
type imageBuild struct {
	workflow string
	lines    []string
	images   []string // without the registry
	paths    []string // the push paths; nil: every push
	why      string   // why the workflow could not be read
}

// imagePin is one place of the commit that names an image.
type imagePin struct {
	file        string
	line        int // from 1
	tag, digest string
	key         string // for a version: the key that holds it in the file version
	version     string // for a version: the file that states it
}

func (p imagePin) at() string { return fmt.Sprintf("%s:%d", p.file, p.line) }

func (p imagePin) name() string {
	if p.tag != "" {
		return p.tag
	}
	return p.digest
}

// change is one commit of main that changes a file.
type change struct {
	sha, date, subject string
	files              []string
	own                bool // the release writer's
}

// imageState is the judgment of one image.
type imageState struct {
	image, workflow, state string
	why                    []string
}

const (
	stateFresh     = "fresh"
	stateOlder     = "older"
	stateNotJudged = "not judged"
	stateOutside   = "not in the release"
)

func runImages(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("images", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "a checkout with the whole history of main")
	commit := fs.String("commit", "HEAD", "the commit to judge: the cut's, or one of main")
	pending := fs.String("pending", "refs/remotes/origin/release/pending", "the fetched release/pending: its history names the commit each held digest was built from")
	held := fs.Bool("held", false, "count the pins release/pending holds now, as the next cut applies them")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		say(stderr, "usage: release-cut images [-repo <dir>] [-commit <commit>] [-pending <ref>] [-held]\n")
		return 2
	}
	states, sha, err := judgeImages(gitRepo{dir: filepath.Clean(*repo)}, *commit, *pending, *held)
	if err == nil {
		err = reportImages(stdout, sha, states)
	}
	return exitCode(stderr, "images", err)
}

// reportImages prints one line per image, what makes it older or not judged below it, and refuses
// while one is older or not judged.
func reportImages(w io.Writer, sha string, states []imageState) error {
	n := map[string]int{}
	for _, s := range states {
		n[s.state]++
		say(w, "%-18s  %s  (%s)\n", s.state, s.image, s.workflow)
		for _, l := range s.why {
			say(w, "    %s\n", l)
		}
	}
	say(w, "images of %s: %d fresh, %d older, %d not judged, %d not in the release\n", short(sha), n[stateFresh], n[stateOlder], n[stateNotJudged], n[stateOutside])
	if n[stateOlder]+n[stateNotJudged] > 0 {
		return refuse("%d image(s) are older than the code of %s and %d could not be judged, each named above: what to do stands below each older one (to do), the reason below each one not judged. Then cut again", n[stateOlder], short(sha), n[stateNotJudged])
	}
	return nil
}

// imageJudge holds what the judgments of one commit share.
type imageJudge struct {
	g       gitRepo
	commit  string
	files   map[string][]string // the files that can name an image, without line ends
	sources map[string][]string // digest -> the commits it was built from, as held, the newest build first
	changes map[string][]change // since a commit

	todoReads // what todo.go reads of the commit
}

func judgeImages(g gitRepo, commit, pending string, held bool) ([]imageState, string, error) {
	top, err := g.line("rev-parse", "--show-toplevel")
	if err != nil {
		return nil, "", err
	}
	g.dir = top // a path of Git is read from the root
	sha, err := g.line("rev-parse", "--verify", "--quiet", commit+"^{commit}")
	if err != nil {
		return nil, "", fmt.Errorf("%s is no commit of this checkout: %w", commit, err)
	}
	if shallow, err := g.line("rev-parse", "--is-shallow-repository"); err != nil || shallow != "false" {
		return nil, "", fmt.Errorf("the checkout does not hold the whole history of main (shallow: %s, %v)", shallow, err)
	}
	j := &imageJudge{g: g, commit: sha, changes: map[string][]change{}}
	builds, err := j.read()
	if err != nil || len(builds) == 0 {
		return nil, sha, err
	}
	at, err := j.pendingCommits(pending)
	if err != nil {
		return nil, sha, err
	}
	if held {
		if len(at) == 0 {
			return nil, sha, fmt.Errorf("-held: %s is not in this checkout", pending)
		}
		if err := j.applyHeld(at[0]); err != nil {
			return nil, sha, err
		}
	}
	if j.sources, err = heldSources(g, at); err != nil {
		return nil, sha, err
	}
	var out []imageState
	for _, b := range builds {
		for _, image := range b.images {
			s, err := j.judge(b, image)
			if err != nil {
				return nil, sha, err
			}
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].image < out[b].image })
	return out, sha, nil
}

// read reads the workflows that build images and the files of the release that can pin one.
func (j *imageJudge) read() ([]imageBuild, error) {
	builds, err := j.imageBuilds()
	if err != nil || len(builds) == 0 {
		return nil, err
	}
	if j.files, err = j.readFiles(`openova-io|# [a-z0-9-]+ pin|nodeContentDigest:|^appVersion:|\.Chart\.AppVersion|\.Values\.images\.`,
		"clusters/_template", "platform", "products", "infra"); err != nil {
		return nil, err
	}
	for f := range j.files {
		if strings.Contains(f, "/tests/") || strings.Contains(f, "/testdata/") || strings.Contains(f, "/ci/") {
			delete(j.files, f)
		}
	}
	return builds, nil
}

// readFiles reads the files of the commit under dirs that hold a match of the pattern and can pin
// an image: YAML, a chart's templates and OpenTofu files.
func (j *imageJudge) readFiles(pattern string, dirs ...string) (map[string][]string, error) {
	out := map[string][]string{}
	list, err := j.g.run(append([]string{"ls-tree", "-r", "--name-only", j.commit, "--"}, dirs...)...)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(list) == "" {
		return out, nil
	}
	hits, err := j.g.run(append([]string{"grep", "-l", "-I", "-E", "-e", pattern, j.commit, "--"}, dirs...)...)
	if err != nil && strings.TrimSpace(hits) == "" {
		if strings.Contains(err.Error(), "exit status 1:") {
			return out, nil // no file holds a match
		}
		return nil, err
	}
	for _, f := range strings.Split(strings.TrimSpace(hits), "\n") {
		f = strings.TrimPrefix(f, j.commit+":")
		switch path.Ext(f) {
		case ".yaml", ".yml", ".tpl", ".tf", ".tftpl":
		default:
			continue
		}
		text, err := j.g.run("cat-file", "blob", j.commit+":"+f)
		if err != nil {
			return nil, err
		}
		out[f] = strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	}
	return out, nil
}

var (
	buildStep     = regexp.MustCompile(`uses:\s*docker/build-push-action@|\bdocker (?:buildx )?build\s`)
	mayPush       = regexp.MustCompile(`^\s*packages:\s*write\b`)
	workflowImage = regexp.MustCompile(`^\s*([A-Z][A-Z0-9_]*):\s*["']?ghcr\.io/(openova-io/[^\s"':@$]+)["']?\s*$`)
	taggedImage   = regexp.MustCompile(`^\s*(?:tags:\s*|-\s+)?["']?ghcr\.io/(openova-io/[^\s"':@$]+):\$\{\{`)
)

// imageBuilds are the workflows of the commit that build an image and may write to the registry.
func (j *imageJudge) imageBuilds() ([]imageBuild, error) {
	files, err := j.readFiles("docker|"+bumpAction, ".github/workflows")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(files))
	for f := range files {
		names = append(names, f)
	}
	sort.Strings(names)
	var out []imageBuild
	for _, f := range names {
		if b, ok := readBuild(f, files[f]); ok {
			out = append(out, b)
		} else {
			j.readPinWriter(b)
		}
	}
	return out, nil
}

// readBuild reads one workflow; false: it builds no image, or may not write to the registry.
func readBuild(name string, lines []string) (imageBuild, bool) {
	b := imageBuild{workflow: name, lines: lines}
	builds, pushes := false, false
	for _, l := range lines {
		if !blankOrComment(l) {
			builds = builds || buildStep.MatchString(l)
			pushes = pushes || mayPush.MatchString(l)
		}
	}
	if !builds || !pushes {
		return b, false
	}
	var err error
	if b.images, err = workflowImages(lines); err != nil {
		b.why = err.Error()
	}
	if b.paths, err = pushPaths(lines); err != nil {
		b.why = err.Error()
	}
	if len(b.images) == 0 {
		b.images = []string{"unknown image of " + strings.TrimPrefix(name, workflowDir)}
		if b.why == "" {
			b.why = "it builds an image and names none of ghcr.io/openova-io that can be read"
		}
	}
	return b, true
}

// workflowImages are the images the workflow's variables and tags name. A variable that is used
// with a value of the job's matrix behind it (IMAGE_BASE and matrix.service) names one image per
// value of the matrix.
func workflowImages(lines []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, l := range lines {
		if blankOrComment(l) {
			continue
		}
		if m := taggedImage.FindStringSubmatch(l); m != nil {
			add(m[1])
			continue
		}
		m := workflowImage.FindStringSubmatch(body(l))
		if m == nil {
			continue
		}
		use := regexp.MustCompile(`\$\{\{\s*env\.` + m[1] + `\s*\}\}([\w/.-]*)\$\{\{\s*matrix\.([\w-]+)\s*\}\}`)
		var matrix []string
		for _, k := range lines {
			if !blankOrComment(k) {
				if matrix = use.FindStringSubmatch(k); matrix != nil {
					break
				}
			}
		}
		if matrix == nil {
			add(m[2])
			continue
		}
		values, err := matrixValues(lines, matrix[2])
		if err != nil {
			return nil, err
		}
		for _, v := range values {
			add(m[2] + matrix[1] + v)
		}
	}
	return out, nil
}

// matrixValues are the values of one key of a job's matrix.
func matrixValues(lines []string, key string) ([]string, error) {
	in := -1
	for i, l := range lines {
		if blankOrComment(l) {
			continue
		}
		if in >= 0 && indent(l) <= in {
			in = -1
		}
		if strings.TrimSpace(body(l)) == "matrix:" {
			in = indent(l)
			continue
		}
		if in >= 0 && strings.HasPrefix(strings.TrimSpace(l), key+":") {
			v, err := listAt(lines, i)
			if err == nil && len(v) == 0 {
				err = errors.New("it is empty")
			}
			if err != nil {
				return nil, fmt.Errorf("matrix.%s cannot be read: %w", key, err)
			}
			return v, nil
		}
	}
	return nil, fmt.Errorf("matrix.%s names the images and is not a list of a job's matrix", key)
}

// listAt is the list of strings that is the value of the key on line i, in either form of YAML.
func listAt(lines []string, i int) ([]string, error) {
	head := body(lines[i])
	_, v, _ := strings.Cut(head, ":")
	v = strings.TrimSpace(v)
	var raw []string
	switch {
	case strings.HasPrefix(v, "[") && strings.HasSuffix(v, "]"):
		raw = strings.Split(strings.Trim(v, "[]"), ",")
	case v != "":
		return nil, fmt.Errorf("line %d is not a list: %q", i+1, strings.TrimSpace(head))
	default:
		for _, l := range lines[i+1:] {
			if blankOrComment(l) {
				continue
			}
			t := strings.TrimSpace(body(l))
			if indent(l) < indent(head) || !strings.HasPrefix(t, "- ") {
				if indent(l) > indent(head) {
					return nil, fmt.Errorf("the list of line %d holds %q", i+1, t)
				}
				break
			}
			raw = append(raw, t[2:])
		}
	}
	var out []string
	for _, r := range raw {
		s := strings.TrimSpace(r)
		if n := len(s); n > 1 && (s[0] == '\'' || s[0] == '"') && s[n-1] == s[0] {
			s = s[1 : n-1]
		} else if s != "" && strings.ContainsRune("*&{}|>'\"%@`!", rune(s[0])) {
			return nil, fmt.Errorf("the list of line %d holds %q", i+1, s)
		}
		if s == "" || strings.Contains(s, "${{") {
			return nil, fmt.Errorf("the list of line %d holds %q", i+1, strings.TrimSpace(r))
		}
		out = append(out, s)
	}
	return out, nil
}

// errNotStarted: the event does not start the workflow.
var errNotStarted = errors.New("the event does not start it")

// pushPaths are the items of on.push.paths; nil when every push starts the workflow.
func pushPaths(lines []string) ([]string, error) {
	paths, err := eventPaths(lines, "push")
	if errors.Is(err, errNotStarted) {
		err = errors.New("no push starts it, so nothing says which code its image holds")
	}
	return paths, err
}

// eventPaths are the items of on.<event>.paths; nil when every such event starts the workflow. A
// form it does not read is an error, never an empty list.
func eventPaths(lines []string, event string) ([]string, error) {
	on, push := -1, -1
	for i, l := range lines {
		if blankOrComment(l) {
			continue
		}
		t := strings.TrimSpace(body(l))
		switch in := indent(l); {
		case strings.HasPrefix(l, "\t"):
			return nil, fmt.Errorf("line %d is indented by a tab", i+1)
		case on < 0:
			key, rest, ok := strings.Cut(t, ":")
			if in != 0 || !ok || strings.Trim(key, `"'`) != "on" {
				continue
			}
			if strings.TrimSpace(rest) != "" {
				return nil, fmt.Errorf("line %d: the paths that start it cannot be read from %q", i+1, t)
			}
			on = i
		case in == 0:
			if push < 0 {
				return nil, errNotStarted
			}
			return nil, nil
		case push < 0:
			if strings.HasPrefix(t, event+":") && in == firstIndent(lines, on) {
				if t != event+":" {
					return nil, fmt.Errorf("line %d: the paths that start it cannot be read from %q", i+1, t)
				}
				push = i
			}
		case in <= indent(lines[push]):
			return nil, nil
		case strings.HasPrefix(t, "paths-ignore:"):
			return nil, fmt.Errorf("line %d: on.%s.paths-ignore is not read, only on.%s.paths", i+1, event, event)
		case strings.HasPrefix(t, "paths:") && in == firstIndent(lines, push):
			v, err := listAt(lines, i)
			if err == nil && len(v) == 0 {
				err = errors.New("it is empty")
			}
			if err != nil {
				return nil, fmt.Errorf("on.%s.paths cannot be read: %w", event, err)
			}
			return v, nil
		}
	}
	return nil, errors.New("it has no block on: that can be read")
}

// firstIndent is the indent of the first key under line i.
func firstIndent(lines []string, i int) int {
	for _, l := range lines[i+1:] {
		if !blankOrComment(l) {
			return indent(l)
		}
	}
	return -1
}

// pathFilter is GitHub's filter: a file passes when the last pattern that matches it is not an
// exclusion. No pattern: every file passes.
type pathFilter []struct {
	re  *regexp.Regexp
	not bool
}

func newPathFilter(patterns []string) (pathFilter, error) {
	out := make(pathFilter, len(patterns))
	for i, p := range patterns {
		glob, not := strings.CutPrefix(p, "!")
		var b strings.Builder
		for r := glob; r != ""; {
			switch {
			case strings.HasPrefix(r, "**/"):
				b.WriteString(`(?:.*/)?`)
				r = r[3:]
			case strings.HasPrefix(r, "**"):
				b.WriteString(`.*`)
				r = r[2:]
			case r[0] == '*':
				b.WriteString(`[^/]*`)
				r = r[1:]
			case strings.ContainsRune("?+[]", rune(r[0])):
				b.WriteByte(r[0])
				r = r[1:]
			default:
				b.WriteString(regexp.QuoteMeta(r[:1]))
				r = r[1:]
			}
		}
		re, err := regexp.Compile(`^(?:` + b.String() + `)$`)
		if err != nil {
			return nil, fmt.Errorf("the push path %q cannot be read: %w", p, err)
		}
		out[i].re, out[i].not = re, not
	}
	return out, nil
}

func (f pathFilter) match(file string) bool {
	in := len(f) == 0
	for _, p := range f {
		if p.re.MatchString(file) {
			in = !p.not
		}
	}
	return in
}

var (
	commitTag     = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	digestForm    = regexp.MustCompile(`sha256:[0-9a-f]{64}`)
	namedImage    = regexp.MustCompile(`(?:^|[^\w.-])ghcr\.io/(openova-io/[^\s"'@:{]+)(?::(\w[\w.-]*))?(?:@(sha256:[0-9a-f]{64}))?`)
	markedTag     = regexp.MustCompile(`^\s*tag:\s*["']?(\w[\w.-]*)["']?\s+#\s*([a-z0-9-]+) pin\s*$`)
	templatedTag  = regexp.MustCompile(`(?:openova-io.*|\.Values\.images\.organization\s*\}\})/([a-z0-9-]+):\{\{([^}]*)\}\}`)
	templateValue = regexp.MustCompile(`\.Values\.([\w.]+)`)
	imageName     = regexp.MustCompile(`^\s*(?:-\s+)?(repository|name):\s*["']?(?:ghcr\.io/)?(openova-io/[^\s"'@:{]+)["']?\s*$`)
	versionByName = regexp.MustCompile(`default \.Chart\.AppVersion`)
)

// imagePins are the places of the commit that name the image, in the forms the platform writes a
// pin in; empty is a place that names the image and leaves its tag and digest empty.
func (j *imageJudge) imagePins(image string) (pins []imagePin, empty string) {
	seen := map[string]bool{}
	add := func(p imagePin) {
		if !seen[p.at()] {
			seen[p.at()] = true
			pins = append(pins, p)
		}
	}
	names := make([]string, 0, len(j.files))
	for f := range j.files {
		names = append(names, f)
	}
	sort.Strings(names)
	for _, f := range names {
		lines := j.files[f]
		for i, l := range lines {
			if blankOrComment(l) {
				continue
			}
			// a tag with the marker of its image, beside no image name.
			if m := markedTag.FindStringSubmatch(l); m != nil && m[2] == path.Base(image) {
				add(imagePin{file: f, line: i + 1, tag: m[1]})
				continue
			}
			// the image and its tag or digest on one line.
			for _, m := range namedImage.FindAllStringSubmatch(body(l), -1) {
				if m[1] == image && m[2]+m[3] != "" {
					add(imagePin{file: f, line: i + 1, tag: m[2], digest: m[3]})
				}
			}
			// a template that takes the tag from the chart's values; of `default <a> <b>` the last
			// value that is set wins.
			if m := templatedTag.FindStringSubmatch(l); m != nil && m[1] == path.Base(image) {
				chart, _, _ := strings.Cut(f, "/templates/")
				values, set := chart+"/values.yaml", false
				for _, key := range templateValue.FindAllStringSubmatch(m[2], -1) {
					if n, v := valueAt(j.files[values], strings.Split(key[1], ".")); v != "" {
						if set {
							pins = pins[:len(pins)-1]
						}
						before := len(pins)
						add(imagePin{file: values, line: n + 1, tag: v})
						set = len(pins) > before
					}
				}
				if !set && len(pins) == 0 {
					empty = f
				}
			}
			// the image named by a key, its tag or digest by keys beside it.
			if m := imageName.FindStringSubmatch(body(l)); m != nil && m[2] == image {
				beside := keysBeside(lines, i)
				tag, digest := beside["tag"], beside["digest"]
				if m[1] == "name" {
					tag = beside["newTag"]
				}
				switch dir, inChart := strings.CutSuffix(f, "/values.yaml"); {
				case tag.value+digest.value != "":
					at := tag.line
					if tag.value == "" {
						at = digest.line
					}
					add(imagePin{file: f, line: at + 1, tag: tag.value, digest: digest.value})
				case m[1] == "name":
				case inChart && j.defaultsToAppVersion(dir):
					if n, v := valueAt(j.files[dir+"/Chart.yaml"], []string{"appVersion"}); v != "" {
						add(imagePin{file: dir + "/Chart.yaml", line: n + 1, tag: v, version: dir + "/Chart.yaml", key: "appVersion"})
					}
				default:
					empty = fmt.Sprintf("%s:%d", f, i+1)
				}
			}
			if m := nodeContentDigestLine.FindStringSubmatch(l); m != nil && image == nodeContentRepository && f == nodeContentValues {
				if m[1] == "" {
					empty = f
					continue
				}
				add(imagePin{file: f, line: i + 1, digest: m[1]})
			}
		}
	}
	return pins, empty
}

// defaultsToAppVersion: a template of the chart takes the chart's appVersion for an empty tag.
func (j *imageJudge) defaultsToAppVersion(chart string) bool {
	for f, lines := range j.files {
		if strings.HasPrefix(f, chart+"/templates/") {
			for _, l := range lines {
				if versionByName.MatchString(l) {
					return true
				}
			}
		}
	}
	return false
}

// plainPair is the plain value of a line `key: value`.
func plainPair(l string) (key, value string) {
	t := strings.TrimPrefix(strings.TrimSpace(body(l)), "- ")
	key, value, ok := strings.Cut(t, ":")
	if !ok {
		return "", ""
	}
	return strings.TrimSpace(key), strings.Trim(strings.TrimSpace(value), `"'`)
}

type valueLine struct {
	line  int
	value string
}

// keysBeside are the keys of the mapping that holds line i, with their values.
func keysBeside(lines []string, i int) map[string]valueLine {
	col := keyColumn(lines[i])
	out := map[string]valueLine{}
	take := func(n int) {
		if k, v := plainPair(lines[n]); k != "" {
			out[k] = valueLine{n, v}
		}
	}
	for n := i; n >= 0; n-- {
		if blankOrComment(lines[n]) || indent(lines[n]) > col {
			continue
		}
		if keyColumn(lines[n]) != col {
			break // the parent
		}
		take(n)
		if indent(lines[n]) < col {
			break // the list item that opens the mapping
		}
	}
	for n := i + 1; n < len(lines); n++ {
		if blankOrComment(lines[n]) || indent(lines[n]) > col {
			continue
		}
		if indent(lines[n]) < col {
			break
		}
		take(n)
	}
	return out
}

// valueAt is the value of a path of keys of a YAML file and its line (from 0).
func valueAt(lines []string, keys []string) (int, string) {
	depth := make([]int, 0, len(keys))
	for i, l := range lines {
		if blankOrComment(l) {
			continue
		}
		for len(depth) > 0 && indent(l) <= depth[len(depth)-1] {
			depth = depth[:len(depth)-1]
		}
		k, v := plainPair(l)
		if k != keys[len(depth)] || (len(depth) == 0 && indent(l) != 0) {
			continue
		}
		if len(depth) == len(keys)-1 {
			return i, v
		}
		depth = append(depth, indent(l))
	}
	return 0, ""
}

// pendingCommits are the commits of release/pending this checkout knows: the fetched ref, and the
// one the judged commit says its cut applied.
func (j *imageJudge) pendingCommits(ref string) ([]string, error) {
	msg, err := j.g.run("log", "-1", "--format=%B", j.commit)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range []string{ref, trailer(msg, "Pending-Applied")} {
		if r == "" || r == "none" {
			continue
		}
		if sha, err := j.g.line("rev-parse", "--verify", "--quiet", r+"^{commit}"); err == nil && sha != "" {
			out = append(out, sha)
		}
	}
	return out, nil
}

// namedCommit is the commit the subject of a hold says the image was built from.
var namedCommit = regexp.MustCompile(`\b(?:to|built from)\s+([0-9a-f]{7,40})\b`)

// heldSources are the commits each digest was built from, as its workflow recorded them when it held
// the pin: every entry the history of release/pending ever held, the newest build of a digest first
// (two builds of the same files can end in one digest). The commit the subject of the hold
// names wins over the entry's source: the pin jobs that check out main recorded main's head there
// before they passed the built commit (deploy-bump, input source).
func heldSources(g gitRepo, at []string) (map[string][]string, error) {
	type build struct{ source, time string }
	builds, out := map[string][]build{}, map[string][]string{}
	if len(at) == 0 {
		return out, nil
	}
	diff, err := g.run(append(append([]string{"log", "-p", "--format=%x1e%s"}, at...), "--", pinsFile)...)
	if err != nil {
		return nil, err
	}
	named := ""
	for _, l := range strings.Split(diff, "\n") {
		if subject, ok := strings.CutPrefix(l, "\x1e"); ok {
			named = ""
			if m := namedCommit.FindStringSubmatch(subject); m != nil {
				named = m[1]
			}
			continue
		}
		entry, ok := strings.CutPrefix(l, "+{")
		if !ok {
			continue
		}
		p, why := readLine("{" + entry)
		if why != "" {
			continue
		}
		if !strings.HasPrefix(p.Source, named) {
			p.Source = named
		}
		if p.Source == "" {
			continue
		}
		when, err := time.Parse(time.RFC3339, p.Time)
		if err != nil {
			continue
		}
		t := when.UTC().Format(time.RFC3339)
		if d := digestForm.FindString(p.Value); d != "" {
			builds[d] = append(builds[d], build{p.Source, t})
		}
	}
	for d, of := range builds {
		slices.Reverse(of) // of two builds of one time the one held first leads
		slices.SortStableFunc(of, func(a, b build) int { return strings.Compare(b.time, a.time) })
		for _, b := range of {
			out[d] = append(out[d], b.source)
		}
	}
	return out, nil
}

// builtBefore is the newest build of a digest from a commit that the judged commit contains. main
// goes on while an earlier commit is cut: a later build that ended in the same digest says nothing
// about that commit. Where it contains none, the newest build is named, which sourceOf refuses.
func (j *imageJudge) builtBefore(sources []string) (string, error) {
	for _, s := range sources {
		sha := j.resolve(s)
		if sha == "" {
			continue
		}
		if in, err := ancestor(j.g, sha, j.commit); err != nil || in {
			return s, err
		}
	}
	return sources[0], nil
}

// applyHeld applies the pins release/pending holds to the files read, by the function the cut uses.
func (j *imageJudge) applyHeld(at string) error {
	f, err := readPending(j.g, at)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "release-cut-images-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	for _, p := range f.pins {
		lines, ok := j.files[p.Site]
		if !ok || !filepath.IsLocal(filepath.FromSlash(p.Site)) {
			continue // the file names no image, or is no longer on main
		}
		file := filepath.Join(dir, filepath.FromSlash(p.Site))
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
			return err
		}
	}
	changed, _, err := applyPins(dir, f.pins)
	if err != nil {
		return err
	}
	for _, site := range changed {
		text, err := os.ReadFile(filepath.Clean(filepath.Join(dir, filepath.FromSlash(site))))
		if err != nil {
			return err
		}
		j.files[site] = strings.Split(string(text), "\n")
	}
	return nil
}

var (
	hexWord   = regexp.MustCompile(`\b[0-9a-f]{7,40}\b`)
	builtFrom = regexp.MustCompile(`\bbuilt\s+from\s+(?:commit\s+)?([0-9a-f]{7,40})\b`)
)

// sourceOf is the commit the image of the pin was built from; why says what could not be read.
func (j *imageJudge) sourceOf(b imageBuild, p *imagePin) (sha, why string, err error) {
	switch {
	case commitTag.MatchString(p.tag):
		if sha = j.resolve(p.tag); sha == "" {
			return "", fmt.Sprintf("its tag %s is no commit of this checkout", p.tag), nil
		}
	case p.tag != "":
		if p.version == "" {
			for i, l := range b.lines {
				if k, v := plainPair(l); v == p.tag && k != "" && !blankOrComment(b.lines[i]) {
					p.version, p.key = b.workflow, k
					break
				}
			}
		}
		if p.version == "" {
			return "", fmt.Sprintf("its tag %s is neither a commit, the chart's appVersion nor a version its workflow states", p.tag), nil
		}
		if sha, err = j.versionWrittenBy(p.version, p.key, p.tag); err != nil {
			return "", "", err
		}
		if sha == "" {
			return "", fmt.Sprintf("no commit of the history writes %s %s in %s", p.key, p.tag, p.version), nil
		}
	default:
		if held := j.sources[p.digest]; len(held) > 0 {
			source, err := j.builtBefore(held)
			if err != nil {
				return "", "", err
			}
			if sha = j.resolve(source); sha == "" {
				return "", fmt.Sprintf("the commit %s its digest was built from is not in this checkout", short(source)), nil
			}
			break
		}
		// written on main at once, beside release/pending: the commit that wrote it names the source,
		// in the words "built from <commit>" or, a deploy commit of a workflow, in its subject.
		out, err := j.g.run("log", "--first-parent", "--format=%x1e%H%x1f%an%x1f%s%x1f%B", "-S"+p.digest, j.commit, "--", p.file)
		if err != nil {
			return "", "", err
		}
		writer := "unknown"
		for _, c := range strings.Split(out, "\x1e") {
			f := strings.Split(c, "\x1f")
			if len(f) != 4 || j.count(f[0], p.file, p.digest) <= j.count(f[0]+"^", p.file, p.digest) {
				continue // it took the digest out
			}
			writer = f[0]
			if m := builtFrom.FindStringSubmatch(f[3]); m != nil {
				sha = j.resolve(m[1])
			} else if w := hexWord.FindString(digestForm.ReplaceAllString(f[2], "")); w != "" && f[1] == releaseWriter.name {
				sha = j.resolve(w)
			}
			break
		}
		if sha == "" {
			return "", fmt.Sprintf("nothing says which commit its digest %.19s was built from: no entry of release/pending ever held it, and the commit that wrote it (%.10s) does not name it as \"built from <commit>\"", p.digest, writer), nil
		}
	}
	if _, err := j.g.run("merge-base", "--is-ancestor", sha, j.commit); err != nil {
		if strings.Contains(err.Error(), "exit status 1:") {
			return "", fmt.Sprintf("it was built from %s, which is not in the history of the judged commit", short(sha)), nil
		}
		return "", "", err
	}
	return sha, "", nil
}

// count is how often the file of the commit holds the text; a file that is not there holds none.
func (j *imageJudge) count(commit, file, text string) int {
	blob, err := j.g.run("cat-file", "blob", commit+":"+file)
	if err != nil {
		return 0
	}
	return strings.Count(blob, text)
}

func (j *imageJudge) resolve(name string) string {
	sha, err := j.g.line("rev-parse", "--verify", "--quiet", name+"^{commit}")
	if err != nil {
		return ""
	}
	return sha
}

// versionWrittenBy is the commit since which the key of the file reads the version.
func (j *imageJudge) versionWrittenBy(file, key, version string) (string, error) {
	out, err := j.g.run("log", "--first-parent", "--format=%H", `-G^ *`+regexp.QuoteMeta(key)+`:`, j.commit, "--", file)
	if err != nil {
		return "", err
	}
	found := ""
	for _, c := range strings.Fields(out) {
		text, err := j.g.run("cat-file", "blob", c+":"+file)
		if err != nil {
			break // the file was removed there: the version was written again later
		}
		reads := false
		for _, l := range strings.Split(text, "\n") {
			if k, v := plainPair(l); !blankOrComment(l) && k == key {
				reads = v == version
				break
			}
		}
		if !reads {
			break
		}
		found = c
	}
	return found, nil
}

// since are the commits of main after the commit sha, newest first.
func (j *imageJudge) since(sha string) ([]change, error) {
	if c, ok := j.changes[sha]; ok {
		return c, nil
	}
	// each commit of the first-parent line with the files it changed against its first parent.
	out, err := j.g.run("-c", "core.quotePath=false", "-c", "log.showSignature=false", "log", "--first-parent", "-m", "--no-renames", "--name-only",
		"--format=%x1e%H%x1f%cs%x1f%s%x1f%an%x1f%(trailers:key=Candidate-Cut,valueonly,separator=%x2C)%x1f", sha+".."+j.commit)
	if err != nil {
		return nil, err
	}
	list := []change{}
	for _, r := range strings.Split(out, "\x1e") {
		f := strings.Split(r, "\x1f")
		if len(f) != 6 {
			continue
		}
		list = append(list, change{
			sha: f[0], date: f[1], subject: f[2], files: strings.Split(strings.TrimSpace(f[5]), "\n"),
			own: f[3] == releaseWriter.name && strings.Contains(f[2], "[skip ci]") || f[4] != "",
		})
	}
	j.changes[sha] = list
	return list, nil
}

// sourceCode and besideCode are what the merge gate check-appversion-bumped-with-source.sh calls a
// source file. A published version is never built again under its name, so a change of any other
// file asks for no new version, and none ever comes.
var (
	sourceCode = regexp.MustCompile(`\.(go|ts|tsx|js|jsx|mjs|svelte|sql|mod|sum|json|svg|css|html)$|(^|/)(Containerfile|Dockerfile)$`)
	besideCode = regexp.MustCompile(`/(chart|README|docs)/`)
)

func sourceFile(f string) bool { return sourceCode.MatchString(f) && !besideCode.MatchString(f) }

// lacks are the changes the image of a pin does not hold; workflows are the commits that changed
// the workflow and nothing of the image.
func (j *imageJudge) lacks(filter pathFilter, p imagePin, workflow, sha string) (out, workflows []string, err error) {
	list, err := j.since(sha)
	if err != nil {
		return nil, nil, err
	}
	document, err := j.documents(list)
	if err != nil {
		return nil, nil, err
	}
	for _, c := range list {
		if c.own {
			continue
		}
		of, code := "", false
		for _, f := range c.files {
			if filter.match(f) && !code && (p.version == "" && !document[f] || f == workflow || sourceFile(f)) {
				of, code = f, f != workflow
			}
		}
		if code {
			out = append(out, fmt.Sprintf("lacks %s %s %s (%s)", short(c.sha), c.date, c.subject, of))
		} else if of != "" {
			workflows = append(workflows, short(c.sha))
		}
	}
	return out, workflows, nil
}

func (j *imageJudge) judge(b imageBuild, image string) (imageState, error) {
	s := imageState{image: image, workflow: strings.TrimPrefix(b.workflow, workflowDir), state: stateNotJudged}
	pins, empty := j.imagePins(image)
	if len(pins) == 0 {
		switch why := outsideTheRelease[image]; {
		case why != "":
			s.state, s.why = stateOutside, []string{why}
			return s, nil
		case b.why == "" && empty != "":
			s.state, s.why = stateOutside, []string{empty + " names the image and pins no build of it"}
			return s, nil
		}
	}
	if b.why != "" {
		s.why = []string{"the workflow cannot be read: " + b.why}
		return s, nil
	}
	if len(pins) == 0 {
		s.why = []string{"no file of the release that can be read pins it"}
		return s, nil
	}
	filter, err := newPathFilter(b.paths)
	if err != nil {
		s.why = []string{"the workflow cannot be read: " + err.Error()}
		return s, nil
	}
	s.state = stateFresh
	// One judgment per name a pin gives the image; the places that give the same name follow it.
	places := map[string][]string{}
	var order []imagePin
	for _, p := range pins {
		if places[p.name()] == nil {
			order = append(order, p)
		}
		places[p.name()] = append(places[p.name()], p.at())
	}
	for _, p := range order {
		where := strings.Join(places[p.name()], ", ")
		sha, why, err := j.sourceOf(b, &p)
		if err != nil {
			return s, err
		}
		if why != "" {
			s.state = stateNotJudged
			s.why = append(s.why, where+": "+why)
			continue
		}
		lacks, workflows, err := j.lacks(filter, p, b.workflow, sha)
		if err != nil {
			return s, err
		}
		if len(workflows) > 0 {
			where += "; its workflow alone changed in " + strings.Join(workflows, ", ")
		}
		if len(lacks) == 0 {
			s.why = append(s.why, fmt.Sprintf("built from %s: %s", short(sha), where))
			continue
		}
		if s.state == stateFresh {
			s.state = stateOlder
		}
		s.why = append(s.why, fmt.Sprintf("built from %s, %d change(s) behind: %s", short(sha), len(lacks), where))
		s.why = append(s.why, lacks...)
		s.why = append(s.why, j.toDo(b, image, p, pins, strings.Fields(lacks[0])[1]))
	}
	return s, nil
}

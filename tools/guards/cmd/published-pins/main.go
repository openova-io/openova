// Command published-pins fails a build workflow that publishes an image a
// chart, a kit slot or a kustomization names by a moving pin, when no step of
// that workflow holds that pin, or that publishes an image of the bootstrap kit
// and does not end with its copy in the parent registry.
//
// A build never publishes what it will not pin. A moving pin is a reference to
// one of our images (ghcr.io/openova-io/...) by a commit-shaped tag (7 to 40
// hex characters) or by a digest: the line a build moves each time it
// publishes. A version pin (a semantic version, or an empty tag that falls
// back to the chart's appVersion) moves with a chart release and is not read
// here. Since the release-cut story a build holds its moved pin on the branch
// release/pending through the deploy-bump action (.github/actions/deploy-bump),
// and the next cut applies it.
//
// For every job of a workflow under .github/workflows with a publish step
// (docker/build-push-action with a push: input that is not false, or a run:
// script with docker, podman or buildah push, docker buildx imagetools create,
// crane push, copy or tag, oras push, or a --push flag), for every image the
// step names and every file that names that image by a moving pin:
//
//	R1  a deploy-bump step of the same workflow lists that file in its paths:
//	    (a glob such as platform/*/chart/values.yaml covers its matches).
//	R2  that step runs after the publish and cannot be skipped by a failure the
//	    image does not depend on: it is a later step of the publishing job, or
//	    it is in a job whose needs: reach the publishing job and wait on no job
//	    that is not upstream of it. A deploy job that needs two builds leaves
//	    the first build's published image unpinned when the second build fails.
//
// For every image such a step publishes that the bootstrap kit names (in a chart
// a slot of the kit installs or in clusters/_template, by a pin of any shape and
// also behind a switch):
//
//	R3  a job of the same workflow calls the copy step
//	    (.github/workflows/warmup-bastion-harbor.yaml), waits for the publishing
//	    job and on no job that is not upstream of it, and is handed an output of
//	    the publishing job, the reference it has just published (copies.go).
//
// Pins are read from the files of a chart folder (any path with a chart/
// segment), from clusters/ and from kustomization files. A pin is the image
// line itself (repository:tag or repository@digest) or a tag:, newTag: or
// digest: key beside the key that names the image.
//
// What it cannot see: an image named only through a matrix value, a step
// output or a file the step reads; a pin written as a Helm expression; a
// mirror (skopeo copy) of an image someone else builds; a pin moved by a
// dispatch to another workflow (the release chain holds pins by deploy-bump
// only, so such a build is reported).
//
// Usage (from tools/guards):
//
//	go run ./cmd/published-pins [--root <repository root>] [--images]
//
// Exit 0 when every moving pin of every published image is held and every
// published image of the kit is copied, 1 with a finding for each that is not, 2
// when the tree cannot be read.
//
// With --images it judges nothing: it prints one line
// "<image>\t<workflow>\t<build file>" for every image whose version tag a
// workflow publishes on a push (images.go), which `sovereign-ops release-chart
// --builds` reads. Exit 2 when it finds none.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strings"
)

const (
	// Workflows is the folder of the build workflows.
	Workflows = ".github/workflows"
	// HoldUses is the uses: value of the step that holds a pin.
	HoldUses = "./.github/actions/deploy-bump"
)

// Finding is one published image whose moving pin no step holds.
type Finding struct {
	Rule  string
	Where string
	Text  string
}

func (f Finding) String() string { return f.Rule + " " + f.Where + ": " + f.Text }

// Report is the outcome of one walk.
type Report struct {
	Findings []Finding
	// Held lists every moving pin a publishing job holds.
	Held []string
	// Copied lists every published image of the kit a job copies.
	Copied []string
}

type step struct {
	start, end int // line indexes, end exclusive
	col        int // column of the step's "- "
	env        map[string]string
}

type job struct {
	name       string
	start, end int
	needs      []string
	env        map[string]string
	steps      []step
}

type workflow struct {
	file  string
	ls    []string
	env   map[string]string
	jobs  map[string]*job
	order []string
}

type hold struct {
	job   string
	step  int
	line  int // 1-based
	paths []string
}

type site struct {
	file string
	line int // 1-based
}

var (
	jobHeadRE  = regexp.MustCompile(`^  ([A-Za-z0-9_-]+):\s*(#.*)?$`)
	keyValRE   = regexp.MustCompile(`^\s*(?:- )?([A-Za-z0-9_.-]+):\s*(.*)$`)
	assignRE   = regexp.MustCompile(`(?m)^\s*(?:export\s+|local\s+|readonly\s+)?([A-Za-z_][A-Za-z0-9_]*)=("([^"]*)"|'([^']*)'|(\S*))`)
	envExprRE  = regexp.MustCompile(`\$\{\{\s*env\.([A-Za-z0-9_]+)\s*\}\}`)
	repoExprRE = regexp.MustCompile(`\$\{\{\s*github\.repository\s*\}\}`)
	ownerRE    = regexp.MustCompile(`\$\{\{\s*github\.repository_owner\s*\}\}`)
	shBraceRE  = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?:,,)?\}`)
	shBareRE   = regexp.MustCompile(`\$([A-Za-z_][A-Za-z0-9_]*)`)
	repoRE     = regexp.MustCompile(`ghcr\.io/(openova-io/[a-z0-9._/-]*[a-z0-9])`)
	siteRefRE  = regexp.MustCompile(`(?:^|[^a-z0-9._-])(openova-io/[a-z0-9._/-]*[a-z0-9])`)
	movingRE   = regexp.MustCompile(`^(?::[0-9a-f]{7,40}(?:@sha256:[0-9a-f]{64})?|@sha256:[0-9a-f]{64})(?:["'\s]|$)`)
	pinKeyRE   = regexp.MustCompile(`^\s*(?:- )?(?:tag|newTag|digest):\s*["']?(?:[0-9a-f]{7,40}|sha256:[0-9a-f]{64})["']?\s*(?:#.*)?$`)
	pushRE     = regexp.MustCompile(`(?:^|[\s;&|(])(?:(?:docker|podman|buildah) (?:image )?push|docker buildx imagetools create|crane (?:push|copy|cp|tag)|oras push|--push)(?:\s|$)|\btype=(?:image|registry)[^\s"']*,push=(?:true|"?\$)`)
	jobsRE     = regexp.MustCompile(`^jobs:\s*(#.*)?$`)
)

// Check walks the workflows and the pin files of the tree at root.
func Check(root string) (Report, error) { return check(os.DirFS(root)) }

func check(fsys fs.FS) (Report, error) {
	var r Report
	sites, err := pinSites(fsys)
	if err != nil {
		return r, err
	}
	kit, err := kitImages(fsys)
	if err != nil {
		return r, err
	}
	entries, err := fs.ReadDir(fsys, Workflows)
	if err != nil {
		return r, err
	}
	seen := map[string]bool{}
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || (!strings.HasSuffix(n, ".yaml") && !strings.HasSuffix(n, ".yml")) {
			continue
		}
		file := Workflows + "/" + n
		b, err := fs.ReadFile(fsys, file)
		if err != nil {
			return r, err
		}
		w := parse(file, string(b))
		holds := w.holds()
		copies := w.copyJobs()
		for _, jn := range w.order {
			j := w.jobs[jn]
			for si, s := range j.steps {
				at := w.publishLine(s)
				if at < 0 {
					continue
				}
				for _, repo := range w.published(j, s, kit) {
					key := file + "|" + jn + "|" + repo
					if !seen[key] {
						seen[key] = true
						w.judgeCopy(&r, j, at, repo, kit[repo], copies)
					}
				}
				for _, repo := range w.repos(j, s) {
					for _, st := range sites[repo] {
						key := file + "|" + jn + "|" + repo + "|" + st.file
						if seen[key] {
							continue
						}
						seen[key] = true
						w.judge(&r, j, si, at, repo, st, holds)
					}
				}
			}
		}
	}
	return r, nil
}

// judge records whether a hold of the workflow covers one pin of an image the
// job publishes at line at (0-based).
func (w *workflow) judge(r *Report, j *job, si, at int, repo string, st site, holds []hold) {
	where := fmt.Sprintf("%s:%d", w.file, at+1)
	named := fmt.Sprintf("job %s publishes ghcr.io/%s, which %s:%d names", j.name, repo, st.file, st.line)
	why := ""
	for _, h := range holds {
		if !covered(h.paths, st.file) {
			continue
		}
		if h.job == j.name {
			if h.step > si {
				r.Held = append(r.Held, fmt.Sprintf("%s job %s: ghcr.io/%s at %s:%d, held at line %d", w.file, j.name, repo, st.file, st.line, h.line))
				return
			}
			why = fmt.Sprintf("the step that holds it (line %d) runs before the publish", h.line)
			continue
		}
		down := w.closure(h.job)
		if !down[j.name] {
			why = fmt.Sprintf("the step that holds it (job %s, line %d) does not wait for job %s", h.job, h.line, j.name)
			continue
		}
		up := w.closure(j.name)
		var extra []string
		for k := range down {
			if k != j.name && k != h.job && !up[k] {
				extra = append(extra, k)
			}
		}
		if len(extra) == 0 {
			r.Held = append(r.Held, fmt.Sprintf("%s job %s: ghcr.io/%s at %s:%d, held in job %s at line %d", w.file, j.name, repo, st.file, st.line, h.job, h.line))
			return
		}
		sort.Strings(extra)
		why = fmt.Sprintf("the step that holds it (job %s, line %d) also waits on job %s, which is not upstream of %s: a failure there leaves the published image unpinned", h.job, h.line, strings.Join(extra, ", "), j.name)
	}
	if why == "" {
		r.Findings = append(r.Findings, Finding{"R1", where, named + ", and no step of this workflow holds that pin (a deploy-bump step whose paths: cover " + st.file + ")"})
		return
	}
	r.Findings = append(r.Findings, Finding{"R2", where, named + ", but " + why})
}

// closure is the job and every job its needs: reach.
func (w *workflow) closure(name string) map[string]bool {
	out := map[string]bool{}
	var walk func(string)
	walk = func(n string) {
		if out[n] {
			return
		}
		out[n] = true
		if j := w.jobs[n]; j != nil {
			for _, d := range j.needs {
				walk(d)
			}
		}
	}
	walk(name)
	return out
}

func parse(file, src string) *workflow {
	w := &workflow{file: file, ls: lines(src), jobs: map[string]*job{}}
	ls := w.ls
	jobsAt, end := -1, len(ls)
	for i, l := range ls {
		if jobsRE.MatchString(l) {
			jobsAt = i
			break
		}
	}
	if jobsAt < 0 {
		w.env = envBlock(ls, 0, len(ls), 0)
		return w
	}
	var cur *job
	for i := jobsAt + 1; i < len(ls); i++ {
		l := ls[i]
		if blank(l) || isComment(l) {
			continue
		}
		if indent(l) == 0 {
			end = i
			break
		}
		if m := jobHeadRE.FindStringSubmatch(l); m != nil {
			if cur != nil {
				cur.end = i
			}
			cur = &job{name: m[1], start: i}
			w.jobs[m[1]] = cur
			w.order = append(w.order, m[1])
		}
	}
	if cur != nil {
		cur.end = end
	}
	w.env = envBlock(ls, 0, jobsAt, 0)
	if end < len(ls) {
		for k, v := range envBlock(ls, end, len(ls), 0) {
			w.env[k] = v
		}
	}
	for _, jn := range w.order {
		j := w.jobs[jn]
		j.env = envBlock(ls, j.start+1, j.end, 4)
		j.needs = needsOf(ls, j.start+1, j.end)
		j.steps = stepsOf(ls, j.start+1, j.end)
	}
	return w
}

// envBlock reads the env: mapping whose key sits at column col.
func envBlock(ls []string, from, to, col int) map[string]string {
	out := map[string]string{}
	for i := from; i < to; i++ {
		l := ls[i]
		if blank(l) || isComment(l) || indent(l) != col || !strings.HasPrefix(strings.TrimSpace(l), "env:") {
			continue
		}
		if v := clean(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "env:"))); v != "" {
			continue
		}
		child := -1
		for k := i + 1; k < to; k++ {
			c := ls[k]
			if blank(c) || isComment(c) {
				continue
			}
			if indent(c) <= col {
				break
			}
			if child < 0 {
				child = indent(c)
			}
			if indent(c) != child {
				continue
			}
			if m := keyValRE.FindStringSubmatch(c); m != nil {
				out[m[1]] = clean(m[2])
			}
		}
		break
	}
	return out
}

func needsOf(ls []string, from, to int) []string {
	for i := from; i < to; i++ {
		l := ls[i]
		if indent(l) != 4 || !strings.HasPrefix(strings.TrimSpace(l), "needs:") {
			continue
		}
		v := clean(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "needs:")))
		if v != "" {
			v = strings.Trim(v, "[]")
			var out []string
			for _, p := range strings.Split(v, ",") {
				if p = strings.Trim(strings.TrimSpace(p), `"'`); p != "" {
					out = append(out, p)
				}
			}
			return out
		}
		var out []string
		for k := i + 1; k < to; k++ {
			c := ls[k]
			if blank(c) || isComment(c) {
				continue
			}
			if indent(c) <= 4 || !item(c) {
				break
			}
			out = append(out, strings.Trim(clean(strings.TrimSpace(strings.TrimSpace(c)[1:])), `"'`))
		}
		return out
	}
	return nil
}

func stepsOf(ls []string, from, to int) []step {
	at := -1
	for i := from; i < to; i++ {
		if indent(ls[i]) == 4 && strings.HasPrefix(strings.TrimSpace(ls[i]), "steps:") {
			at = i
			break
		}
	}
	if at < 0 {
		return nil
	}
	col := -1
	var out []step
	for i := at + 1; i < to; i++ {
		l := ls[i]
		if blank(l) || isComment(l) {
			continue
		}
		if col < 0 {
			if !item(l) {
				return nil
			}
			col = indent(l)
		}
		if indent(l) < col {
			to = i
			break
		}
		if indent(l) == col && item(l) {
			if len(out) > 0 {
				out[len(out)-1].end = i
			}
			out = append(out, step{start: i, col: col})
		}
	}
	if len(out) > 0 {
		out[len(out)-1].end = to
	}
	for k := range out {
		out[k].env = envBlock(ls, out[k].start, out[k].end, out[k].col+2)
	}
	return out
}

// key returns the value and line index of a key of the step itself.
func (w *workflow) key(s step, name string) (string, int) {
	for i := s.start; i < s.end; i++ {
		l := w.ls[i]
		if i != s.start && indent(l) != s.col+2 {
			continue
		}
		if m := keyValRE.FindStringSubmatch(l); m != nil && m[1] == name {
			return clean(m[2]), i
		}
	}
	return "", -1
}

// publishLine is the 0-based line at which the step publishes, or -1.
func (w *workflow) publishLine(s step) int {
	uses, at := w.key(s, "uses")
	if strings.HasPrefix(uses, "docker/build-push-action") {
		for i := s.start; i < s.end; i++ {
			t := strings.TrimSpace(w.ls[i])
			if strings.HasPrefix(t, "push:") {
				if clean(strings.TrimSpace(strings.TrimPrefix(t, "push:"))) == "false" {
					return -1
				}
				return at
			}
		}
		return -1
	}
	_, run := w.key(s, "run")
	if run < 0 {
		return -1
	}
	for i := run; i < s.end; i++ {
		l := w.ls[i]
		if i == run {
			l = strings.TrimPrefix(strings.TrimSpace(l), "- ")
			l = strings.TrimPrefix(l, "run:")
		}
		if isComment(l) {
			continue
		}
		if pushRE.MatchString(l) {
			return i
		}
	}
	return -1
}

// repos lists the images the publish step names: from the step's own text, or
// from the job's text when the step names none (tags from another step).
func (w *workflow) repos(j *job, s step) []string {
	text := strings.Join(w.ls[s.start:s.end], "\n")
	out := findRepos(subst(text, s.env, j.env, w.env))
	if len(out) == 0 {
		all := map[string]string{}
		for _, t := range j.steps {
			for k, v := range t.env {
				all[k] = v
			}
		}
		out = findRepos(subst(strings.Join(w.ls[j.start:j.end], "\n"), all, j.env, w.env))
	}
	return out
}

func findRepos(text string) []string {
	text = strings.ToLower(text)
	seen := map[string]bool{}
	var out []string
	for _, m := range repoRE.FindAllStringSubmatchIndex(text, -1) {
		if e := m[1]; e < len(text) && (text[e] == '/' || text[e] == '$' || text[e] == '{') {
			continue // the name goes on through an expression this walk cannot read
		}
		r := text[m[2]:m[3]]
		if !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	return out
}

// subst replaces env and shell references with the values the step, the job,
// the workflow and the step's own assignments give them.
func subst(text string, envs ...map[string]string) string {
	local := map[string]string{}
	for _, m := range assignRE.FindAllStringSubmatch(text, -1) {
		v := m[3] + m[4] + m[5]
		if _, ok := local[m[1]]; !ok {
			local[m[1]] = v
		}
	}
	look := func(k string) (string, bool) {
		if v, ok := local[k]; ok {
			return v, true
		}
		for _, e := range envs {
			if v, ok := e[k]; ok {
				return v, true
			}
		}
		return "", false
	}
	for range 3 {
		text = repoExprRE.ReplaceAllString(text, "openova-io/openova")
		text = ownerRE.ReplaceAllString(text, "openova-io")
		text = envExprRE.ReplaceAllStringFunc(text, func(s string) string {
			if v, ok := look(envExprRE.FindStringSubmatch(s)[1]); ok {
				return v
			}
			return s
		})
		text = shBraceRE.ReplaceAllStringFunc(text, func(s string) string {
			if v, ok := look(shBraceRE.FindStringSubmatch(s)[1]); ok {
				return v
			}
			return s
		})
		text = shBareRE.ReplaceAllStringFunc(text, func(s string) string {
			if v, ok := look(shBareRE.FindStringSubmatch(s)[1]); ok {
				return v
			}
			return s
		})
	}
	return text
}

// holds lists the deploy-bump steps of the workflow and the paths they hold.
func (w *workflow) holds() []hold {
	var out []hold
	for _, jn := range w.order {
		j := w.jobs[jn]
		for si, s := range j.steps {
			uses, at := w.key(s, "uses")
			if uses != HoldUses {
				continue
			}
			h := hold{job: jn, step: si, line: at + 1}
			for i := s.start; i < s.end; i++ {
				t := strings.TrimSpace(w.ls[i])
				if !strings.HasPrefix(t, "paths:") {
					continue
				}
				v := clean(strings.TrimSpace(strings.TrimPrefix(t, "paths:")))
				var raw []string
				if v != "" && !strings.HasPrefix(v, "|") && !strings.HasPrefix(v, ">") {
					raw = append(raw, v)
				} else {
					for k := i + 1; k < s.end; k++ {
						c := w.ls[k]
						if blank(c) {
							continue
						}
						if indent(c) <= indent(w.ls[i]) {
							break
						}
						if !isComment(c) {
							raw = append(raw, clean(strings.TrimSpace(c)))
						}
					}
				}
				for _, r := range raw {
					h.paths = append(h.paths, strings.Fields(subst(r, s.env, j.env, w.env))...)
				}
				break
			}
			out = append(out, h)
		}
	}
	return out
}

func covered(paths []string, file string) bool {
	for _, p := range paths {
		if p == file {
			return true
		}
		if ok, err := path.Match(p, file); err == nil && ok {
			return true
		}
		if strings.HasSuffix(p, "/") && strings.HasPrefix(file, p) {
			return true
		}
	}
	return false
}

// pinSites maps each image to the files that name it by a moving pin, one
// site (the first) per file.
func pinSites(fsys fs.FS) (map[string][]site, error) {
	out := map[string][]site{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".github", "docs", "node_modules":
				return fs.SkipDir
			}
			return nil
		}
		base := d.Name()
		if !strings.HasSuffix(base, ".yaml") && !strings.HasSuffix(base, ".yml") {
			return nil
		}
		if !strings.Contains("/"+p, "/chart/") && !strings.HasPrefix(p, "clusters/") && base != "kustomization.yaml" && base != "kustomization.yml" {
			return nil
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		ls := lines(string(b))
		done := map[string]bool{}
		for i, l := range ls {
			if isComment(l) {
				continue
			}
			for _, m := range siteRefRE.FindAllStringSubmatchIndex(l, -1) {
				repo := l[m[2]:m[3]]
				if done[repo] {
					continue
				}
				if at := moving(ls, i, m[3]); at >= 0 {
					done[repo] = true
					out[repo] = append(out[repo], site{file: p, line: at + 1})
				}
			}
		}
		return nil
	})
	return out, err
}

// moving is the 0-based line of the moving pin of the image named on line i
// (ending at column e), or -1 for a version pin or none.
func moving(ls []string, i, e int) int {
	if movingRE.MatchString(ls[i][e:]) {
		return i
	}
	kc := keyCol(ls[i])
	if !item(ls[i]) {
		for j := i - 1; j >= 0 && j >= i-4; j-- {
			l := ls[j]
			if blank(l) || isComment(l) {
				continue
			}
			if indent(l) < kc {
				if item(l) && keyCol(l) == kc && pinKeyRE.MatchString(l) {
					return j
				}
				break
			}
			if indent(l) == kc && pinKeyRE.MatchString(l) {
				return j
			}
		}
	}
	for j := i + 1; j < len(ls) && j <= i+4; j++ {
		l := ls[j]
		if blank(l) || isComment(l) {
			continue
		}
		if indent(l) < kc {
			break
		}
		if indent(l) == kc && pinKeyRE.MatchString(l) {
			return j
		}
	}
	return -1
}

func lines(s string) []string { return strings.Split(strings.TrimSuffix(s, "\n"), "\n") }

func indent(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

func keyCol(l string) int {
	if item(l) {
		return indent(l) + 2
	}
	return indent(l)
}

func item(l string) bool {
	t := strings.TrimLeft(l, " ")
	return t == "-" || strings.HasPrefix(t, "- ")
}

func blank(l string) bool { return strings.TrimSpace(l) == "" }

func isComment(l string) bool { return strings.HasPrefix(strings.TrimSpace(l), "#") }

// clean drops a trailing comment and the quotes around a scalar.
func clean(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > 1 && (v[0] == '"' || v[0] == '\'') {
		if k := strings.IndexByte(v[1:], v[0]); k >= 0 {
			return v[1 : k+1]
		}
	}
	if k := strings.Index(v, " #"); k >= 0 {
		v = strings.TrimSpace(v[:k])
	}
	return v
}

func repositoryRoot() (string, error) {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", errors.New("not inside a git checkout; pass --root")
	}
	return strings.TrimSpace(string(out)), nil
}

func run(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("published-pins", flag.ContinueOnError)
	fl.SetOutput(stderr)
	root := fl.String("root", "", "repository root (default: the git checkout around the working directory)")
	images := fl.Bool("images", false, "print the images whose version tags the workflows publish on a push, and judge nothing")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		r, err := repositoryRoot()
		if err != nil {
			say(stderr, "published-pins: %v\n", err)
			return 2
		}
		*root = r
	}
	if *images {
		list, err := versionImages(os.DirFS(*root))
		if err != nil {
			say(stderr, "published-pins: %v\n", err)
			return 2
		}
		for _, im := range list {
			say(stdout, "%s\t%s\t%s\n", im.Name, im.Workflow, im.Build)
		}
		return 0
	}
	r, err := Check(*root)
	if err != nil {
		say(stderr, "published-pins: cannot read the tree: %v\n", err)
		return 2
	}
	if len(r.Findings) > 0 {
		for _, f := range r.Findings {
			say(stdout, "%s\n", f)
		}
		say(stdout, "published-pins: FAIL — %d finding(s). R1, R2: a build never publishes what it will not pin; hold the pin with the deploy-bump action in the publishing job or in a job that needs only it and its upstream jobs. R3: the build of an image of the kit ends with its copy in the parent registry; call %s in a job that needs only the publishing job and hand it the published reference\n", len(r.Findings), CopyUses)
		return 1
	}
	for _, h := range r.Held {
		say(stdout, "held: %s\n", h)
	}
	for _, c := range r.Copied {
		say(stdout, "copied: %s\n", c)
	}
	say(stdout, "published-pins: ok — %d moving pin(s) of published images, every one held; %d published image(s) of the kit, every one copied\n", len(r.Held), len(r.Copied))
	return 0
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// say writes to a report stream; a failed write to it has nowhere to go.
func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

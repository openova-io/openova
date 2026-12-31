package main

import (
	"errors"
	"io/fs"
	"regexp"
	"sort"
	"strings"
)

// VersionTag is the one script by which a workflow publishes a version tag
// (scripts/check-version-tags-immutable.py holds that). A commit-shaped tag or
// a digest is known only after its build, so no change can name one before it.
const VersionTag = "scripts/ci/push-version-tag.sh"

var pushTriggerRE = regexp.MustCompile(`^  push:\s*(#.*)?$`)

// Image is one of our images whose version tag a workflow publishes on a push,
// built from a file of the tree. A mirror of an image someone else builds has
// no such file and is no Image.
type Image struct {
	Name, Workflow, Build string
}

// versionImages lists the images whose version tags the workflows of the tree
// publish on a push, in the order of their names.
func versionImages(fsys fs.FS) ([]Image, error) {
	entries, err := fs.ReadDir(fsys, Workflows)
	if err != nil {
		return nil, err
	}
	var out []Image
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || (!strings.HasSuffix(n, ".yaml") && !strings.HasSuffix(n, ".yml")) {
			continue
		}
		b, err := fs.ReadFile(fsys, Workflows+"/"+n)
		if err != nil {
			return nil, err
		}
		w := parse(Workflows+"/"+n, string(b))
		if !w.onPush() {
			continue
		}
		seen := map[Image]bool{}
		for _, jn := range w.order {
			j := w.jobs[jn]
			for _, s := range j.steps {
				if !w.tagsVersion(s) {
					continue
				}
				text := strings.Join(w.ls[s.start:s.end], "\n")
				for _, repo := range findRepos(subst(text, s.env, j.env, w.env)) {
					im := Image{Name: "ghcr.io/" + repo, Workflow: w.file, Build: w.buildFile(j, repo)}
					if im.Build != "" && !seen[im] {
						seen[im] = true
						out = append(out, im)
					}
				}
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no workflow publishes a version tag with " + VersionTag)
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

// onPush says whether a push starts the workflow, as a merge does.
func (w *workflow) onPush() bool {
	for _, l := range w.ls {
		if jobsRE.MatchString(l) {
			break
		}
		if pushTriggerRE.MatchString(l) {
			return true
		}
	}
	return false
}

// tagsVersion says whether the run: script of the step publishes a version tag.
func (w *workflow) tagsVersion(s step) bool {
	_, run := w.key(s, "run")
	if run < 0 {
		return false
	}
	for _, l := range w.ls[run:s.end] {
		if !isComment(l) && strings.Contains(l, VersionTag) && !strings.Contains(l, "--self-test") {
			return true
		}
	}
	return false
}

// buildFile is the file from which the job builds the image: the file: input
// of the build step that names the image, else the one file every build step of
// the job names (a job that builds under a local name first), else empty.
func (w *workflow) buildFile(j *job, repo string) string {
	named, all := map[string]bool{}, map[string]bool{}
	for _, s := range j.steps {
		if uses, _ := w.key(s, "uses"); !strings.HasPrefix(uses, "docker/build-push-action") {
			continue
		}
		for _, l := range w.ls[s.start:s.end] {
			v, ok := strings.CutPrefix(strings.TrimSpace(l), "file:")
			if !ok {
				continue
			}
			file := subst(clean(v), s.env, j.env, w.env)
			all[file] = true
			for _, r := range findRepos(subst(strings.Join(w.ls[s.start:s.end], "\n"), s.env, j.env, w.env)) {
				if r == repo {
					named[file] = true
				}
			}
		}
	}
	if len(named) == 0 {
		named = all
	}
	if len(named) != 1 {
		return ""
	}
	for f := range named {
		return f
	}
	return ""
}

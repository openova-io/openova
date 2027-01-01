package main

// todo.go: what `release-cut images` says to do for an older image, and which files under an
// image's push paths are documentation.

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

const bumpAction = "/actions/deploy-bump"

// todoReads is what the judgments of one commit read once for the two questions.
type todoReads struct {
	writers  []imageBuild    // the workflows that move a pin and build no image
	held     []string        // the patterns of files an image is told to hold, from the root; nil: not read
	document map[string]bool // the files documents has judged
}

// readPinWriter keeps a workflow that builds no image, names some and calls deploy-bump.
func (j *imageJudge) readPinWriter(b imageBuild) {
	bumps := false
	for _, l := range b.lines {
		if blankOrComment(l) {
			continue
		}
		if buildStep.MatchString(l) {
			return
		}
		bumps = bumps || strings.Contains(l, bumpAction)
	}
	if images, err := workflowImages(b.lines); bumps && err == nil && len(images) > 0 {
		b.images = images
		j.writers = append(j.writers, b)
	}
}

// writerOf is the workflow that moves the pins of the file for the image; empty: the one that builds it.
func (j *imageJudge) writerOf(image, file string) string {
	for _, w := range j.writers {
		names, writes := false, false
		for _, i := range w.images {
			names = names || i == image
		}
		for _, l := range w.lines {
			writes = writes || !blankOrComment(l) && strings.Contains(l, file)
		}
		if names && writes {
			return strings.TrimPrefix(w.workflow, workflowDir)
		}
	}
	return ""
}

// toDo is the line that says how the image of the older pin p gets its newest code; pins are all
// pins of the image, of which those with p's name move with it, and newest is the newest commit the
// image lacks: the push of it starts the build.
func (j *imageJudge) toDo(b imageBuild, image string, p imagePin, pins []imagePin, newest string) string {
	build := strings.TrimPrefix(b.workflow, workflowDir)
	if p.version != "" {
		places := p.version
		for _, same := range pins {
			if same.name() == p.name() && same.file != p.version {
				places += " and " + same.at()
			}
		}
		return fmt.Sprintf("to do: raise %s (now %s) in %s: a published version is never built again, and %s builds the new one", p.key, p.tag, places, build)
	}
	run, hand := build+" on main", ""
	if pushOnly(b.lines) {
		run, hand = build+" for the push of "+newest, "; a run started by hand does not publish and pin it"
	}
	for _, same := range pins {
		if same.name() != p.name() {
			continue
		}
		if writer := j.writerOf(image, same.file); writer != "" {
			return fmt.Sprintf("to do: run %s, then %s for the commit it built: that one moves this pin, which is held until the cut%s", run, writer, hand)
		}
	}
	return fmt.Sprintf("to do: run %s: it moves this pin, which is held until the cut%s", run, hand)
}

// pushOnly says whether a run started by hand leaves out a step of the workflow, or cannot be started.
func pushOnly(lines []string) bool {
	byHand := false
	for _, l := range lines {
		if blankOrComment(l) {
			continue
		}
		if onlyOnPush.MatchString(l) {
			return true
		}
		byHand = byHand || strings.Contains(l, "workflow_dispatch")
	}
	return !byHand
}

var (
	containerFile = regexp.MustCompile(`(^|/|\.)(Containerfile|Dockerfile)(\.[^/]*)?$`)
	onlyOnPush    = regexp.MustCompile(`github\.event_name\s*==\s*['"]push['"]`)
	embedLine     = regexp.MustCompile(`^//go:embed\s+(.*)$`)
)

// documents are the changed files that are documentation: a Markdown file that no line of a
// Containerfile and no go:embed line of the commit names. A Markdown file that reaches an image only
// with its whole folder counts as documentation too; a text file of another kind never does, because
// programs here read lists and mail texts from .txt files.
func (j *imageJudge) documents(list []change) (map[string]bool, error) {
	for _, c := range list {
		for _, f := range c.files {
			if _, judged := j.document[f]; judged || path.Ext(f) != ".md" {
				continue
			}
			if j.held == nil {
				if err := j.readHeld(); err != nil {
					return nil, err
				}
			}
			if j.document == nil {
				j.document = map[string]bool{}
			}
			j.document[f] = !holds(j.held, f)
		}
	}
	return j.document, nil
}

// holds says whether a pattern names the file or a folder above it.
func holds(patterns []string, file string) bool {
	for _, p := range patterns {
		anywhere := strings.TrimPrefix(p, "**/")
		for q := file; q != "."; q = path.Dir(q) {
			name := q
			if anywhere != p { // the folder a COPY line starts from is not known: the last parts decide
				if parts := strings.Split(q, "/"); q == file && len(parts) > strings.Count(anywhere, "/") {
					name = strings.Join(parts[len(parts)-1-strings.Count(anywhere, "/"):], "/")
				}
			}
			if ok, _ := path.Match(anywhere, name); ok {
				return true
			}
		}
	}
	return false
}

// readHeld reads the patterns: each word of a Containerfile that ends in .md, and each go:embed
// pattern from the folder of its file.
func (j *imageJudge) readHeld() error {
	j.held = []string{}
	out, err := j.g.run("-c", "core.quotePath=false", "grep", "-I", "-E", "-e", `\.md|^//go:embed`, j.commit, "--", "*.go", "*Containerfile*", "*Dockerfile*")
	if err != nil {
		if strings.Contains(err.Error(), "exit status 1:") {
			return nil // no file holds a match
		}
		return err
	}
	for _, l := range strings.Split(out, "\n") {
		file, text, ok := strings.Cut(strings.TrimPrefix(l, j.commit+":"), ":")
		if !ok {
			continue
		}
		if m := embedLine.FindStringSubmatch(text); m != nil && path.Ext(file) == ".go" {
			for _, p := range strings.Fields(m[1]) {
				j.held = append(j.held, path.Join(path.Dir(file), strings.TrimPrefix(strings.Trim(p, "\"`"), "all:")))
			}
			continue
		}
		if !containerFile.MatchString(file) || blankOrComment(text) {
			continue
		}
		for _, w := range strings.Fields(text) {
			if w = strings.TrimPrefix(strings.Trim(w, `[]",`), "./"); path.Ext(w) == ".md" {
				j.held = append(j.held, "**/"+w)
			}
		}
	}
	return nil
}

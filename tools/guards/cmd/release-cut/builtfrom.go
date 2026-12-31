package main

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// The content version is raised by hand, so it does not say whether the first-boot program in the
// pinned content is the one of the release: a program that changed under an unchanged version has
// the same pair of values. So the build also pins the commit it built from, on one line with the
// digest it built (infra/node-content/pin.yaml). The build is reproducible, and a rebuild that
// gives the digest main already names moves the commit alone: with the digest on the same line, a
// commit never vouches for the artifact of another build.
const (
	nodeContentPin   = "infra/node-content/pin.yaml"
	nodeContentImage = "infra/node-content/Containerfile"
)

var (
	builtFromLine  = regexp.MustCompile(`^builtFrom: *"([^"]*)" *(?:#.*)?$`)
	builtFromShape = regexp.MustCompile(`^([0-9a-f]{40})@(sha256:[0-9a-f]{64})$`)

	// notInContent are files the Containerfile copies with their folder and no build step reads:
	// Go compiles no test and no testdata, and of the packs only the Terraform files are read (the
	// pull user of the first-boot defaults). builtfrom_test.go holds that no go:embed names one.
	notInContent = regexp.MustCompile(`_test\.go$|/testdata/|\.md$`)
	packFile     = regexp.MustCompile(`^infra/providers/`)
	terraform    = regexp.MustCompile(`\.tf$`)
)

// contentSources are the paths of the repository a Containerfile copies, in its order; a folder
// ends in "/". A copy from another stage is none. A form this does not read is an error, so that a
// source is never left out unseen.
func contentSources(containerfile string) ([]string, error) {
	var out []string
	for _, l := range strings.Split(containerfile, "\n") {
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		op := strings.ToUpper(f[0])
		if op != "COPY" && op != "ADD" {
			continue
		}
		if len(f) > 1 && strings.HasPrefix(f[1], "--from=") {
			continue
		}
		if op == "ADD" || len(f) < 3 || strings.HasPrefix(f[1], "-") || strings.HasPrefix(f[1], "[") ||
			strings.HasSuffix(l, `\`) || strings.ContainsAny(l, `*?$"'`) {
			return nil, fmt.Errorf("%s: the sources of %q cannot be read; write COPY <path>... <destination> on one line", nodeContentImage, l)
		}
		out = append(out, f[1:len(f)-1]...)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s copies no file of the repository", nodeContentImage)
	}
	return out, nil
}

// inContent: the node content is built from the file p.
func inContent(sources []string, p string) bool {
	if p == nodeContentImage {
		return true
	}
	if notInContent.MatchString(p) || packFile.MatchString(p) && !terraform.MatchString(p) {
		return false
	}
	for _, s := range sources {
		if p == s || strings.HasPrefix(p, strings.TrimSuffix(s, "/")+"/") {
			return true
		}
	}
	return false
}

// checkBuiltFrom refuses a tree whose pinned content (digest) is not known to be built from the
// tree's own files: the pin names another digest, or a commit in which a file the content is built
// from differs. The files are compared, not the history, so a change that was taken back stops
// nothing; the commits that made a difference are read from the history of head, the commit the
// tree is or is made on.
func checkBuiltFrom(g gitRepo, tree, head, digest string) error {
	pinText, err := g.run("ls-tree", "--name-only", "--full-tree", tree, "--", nodeContentPin)
	if err != nil {
		return err
	}
	if pinText == "" {
		return refuse("%s is not in the release, so nothing says from which commit the node content %s was built", nodeContentPin, digest)
	}
	if pinText, err = g.run("cat-file", "blob", tree+":"+nodeContentPin); err != nil {
		return err
	}
	value, err := oneValue(pinText, nodeContentPin, builtFromLine)
	if err != nil {
		return refuse("%v", err)
	}
	m := builtFromShape.FindStringSubmatch(value)
	if m == nil {
		return refuse("%s holds builtFrom %q, not <commit>@sha256:<64 hex>", nodeContentPin, value)
	}
	built := m[1]
	if m[2] != digest {
		return refuse("%s says that %s was built from %s, and %s pins %s: the two are of different builds (a build that gives a digest main named before moves only the first). When the build of main's newest commit does not settle it, raise contentVersion in %s and %s", nodeContentPin, m[2], short(built), nodeContentValues, digest, nodeContentManifest, nodeContentImage)
	}
	if _, err := g.run("cat-file", "-e", built+"^{commit}"); err != nil {
		return fmt.Errorf("the commit %s, from which %s says the node content was built, is not in this checkout (the cut needs the whole history): %w", built, nodeContentPin, err)
	}
	outside, err := g.line("rev-list", "-1", built, "^"+head)
	if err != nil {
		return err
	}
	if outside != "" {
		return refuse("the node content was built from %s, which is not in the history of %s, the commit the cut starts from", short(built), short(head))
	}

	containerfile, err := g.run("cat-file", "blob", tree+":"+nodeContentImage)
	if err != nil {
		return err
	}
	sources, err := contentSources(containerfile)
	if err != nil {
		return err
	}
	names, err := g.run("diff", "--no-renames", "--name-only", "-z", built, tree)
	if err != nil {
		return err
	}
	var changed []string
	for _, p := range strings.Split(strings.TrimSuffix(names, "\x00"), "\x00") {
		if p != "" && inContent(sources, p) {
			changed = append(changed, p)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	sort.Strings(changed)
	args := []string{"--literal-pathspecs", "-c", "log.showSignature=false", "log", "--format=%h %cs %s", built + ".." + head, "--"}
	commits, err := g.line(append(args, changed...)...)
	if err != nil {
		return err
	}
	return refuse("the pinned node content was built from %s, and %d file(s) it is built from changed since: a new installation would boot with an older first-boot program than this release's\n  files:\n    %s\n  commits:\n    %s",
		short(built), len(changed), strings.Join(changed, "\n    "), strings.ReplaceAll(commits, "\n", "\n    "))
}

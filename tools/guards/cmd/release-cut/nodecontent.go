package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"
)

// The pin of the node content is one pair on the parent's chart: build-node-content.yaml's step
// "Record the artifact digest in the manifest" writes the digest of the artifact it built and the
// contentVersion of infra/node-content/manifest.yaml (the one source of the version) to these two
// values on release/pending, and the cut applies both, as it applies the API's image tag. The API
// passes them to every deployment as the module inputs node_content_digest and
// node_content_version. It refuses every request while the pair is half set or malformed, and a
// control plane on a provider whose profile declares controlPlaneNeedsNodeContent while the pair
// is empty (CheckNodeContentPin of products/catalyst/bootstrap/api/internal/provisioner). A release
// with such a pair cannot be repaired by its installation, so the cut judges it by the same rules,
// and then holds the content to the files it is built from (builtfrom.go).
const (
	nodeContentValues   = umbrellaDir + "/values.yaml"
	nodeContentManifest = "infra/node-content/manifest.yaml"
	nodeContentBuild    = ".github/workflows/build-node-content.yaml"
)

var (
	nodeContentDigestLine  = regexp.MustCompile(`^  nodeContentDigest: *"([^"]*)" *(?:#.*)?$`)
	nodeContentVersionLine = regexp.MustCompile(`^  nodeContentVersion: *"([^"]*)" *(?:#.*)?$`)
	manifestVersionLine    = regexp.MustCompile(`^contentVersion: *"?([^"]*?)"? *$`)
	nodeContentDigestShape = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	nodeContentKey         = regexp.MustCompile(`(?m)^  nodeContent(?:Digest|Version):`)
	providerProfile        = regexp.MustCompile(`^infra/providers/[^/]+/profile\.yaml$`)
	needsNodeContent       = regexp.MustCompile(`\bcontrolPlaneNeedsNodeContent["']?:[ \t]*([^\s,}#]*)`)
)

// oneValue is the first group of the one line of text that re matches; not exactly one is an error.
func oneValue(text, name string, re *regexp.Regexp) (string, error) {
	var found []string
	for _, line := range strings.Split(text, "\n") {
		if m := re.FindStringSubmatch(line); m != nil {
			found = append(found, m[1])
		}
	}
	if len(found) != 1 {
		return "", fmt.Errorf("%s holds %d lines of %s, the pin step needs exactly one", name, len(found), re)
	}
	return found[0], nil
}

// checkNodeContentPin holds the pair: both empty (unpinned: the module keeps the shell form and
// its refusal), or the digest of the artifact with the contentVersion the manifest holds. With
// neededBy, the profiles that boot their control plane only from that content, empty is refused.
func checkNodeContentPin(values, manifest string, neededBy []string) error {
	digest, err := oneValue(values, nodeContentValues, nodeContentDigestLine)
	if err != nil {
		return err
	}
	version, err := oneValue(values, nodeContentValues, nodeContentVersionLine)
	if err != nil {
		return err
	}
	want, err := oneValue(manifest, nodeContentManifest, manifestVersionLine)
	if err != nil {
		return err
	}
	switch {
	case digest == "" && version == "" && len(neededBy) == 0:
		return nil
	case digest == "" && version == "":
		return fmt.Errorf("%s pins no node content (nodeContentDigest and nodeContentVersion are empty), and %s declares controlPlaneNeedsNodeContent: no control plane could be created there from this release", nodeContentValues, strings.Join(neededBy, ", "))
	case digest == "" || version == "":
		return fmt.Errorf("%s pins nodeContentDigest %q and nodeContentVersion %q: both set or both empty, never one without the other", nodeContentValues, digest, version)
	case !nodeContentDigestShape.MatchString(digest):
		return fmt.Errorf("%s pins nodeContentDigest %q, not sha256: and 64 hex", nodeContentValues, digest)
	case version != want:
		return fmt.Errorf("%s pins nodeContentVersion %q while %s holds contentVersion %q: the pin step writes the version it built from the manifest", nodeContentValues, version, nodeContentManifest, want)
	}
	return nil
}

// profileNeedsNodeContent reads spec.bootstrap.controlPlaneNeedsNodeContent of a provider's
// profile; absent is false, as the API reads it.
func profileNeedsNodeContent(text string) (bool, error) {
	need := false
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		m := needsNodeContent.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		switch m[1] {
		case "true":
			need = true
		case "false":
		default:
			return false, fmt.Errorf("controlPlaneNeedsNodeContent is %q, neither true nor false", m[1])
		}
	}
	return need, nil
}

// checkNodeContent judges the node content a tree (a commit or a tree of g) releases, and refuses
// one its own rules do not allow. A tree that has neither the two values nor a profile that needs
// them has nothing to judge. head is the commit the tree is or is made on.
func checkNodeContent(g gitRepo, tree, head string) error {
	files, err := g.run("ls-tree", "-r", "--full-tree", "--name-only", tree, "--", "infra/providers", nodeContentValues, nodeContentManifest)
	if err != nil {
		return err
	}
	text := map[string]string{}
	var neededBy []string
	for _, f := range strings.Split(strings.TrimSpace(files), "\n") {
		if f != nodeContentValues && f != nodeContentManifest && !providerProfile.MatchString(f) {
			continue
		}
		if text[f], err = g.run("cat-file", "blob", tree+":"+f); err != nil {
			return err
		}
		if !providerProfile.MatchString(f) {
			continue
		}
		need, err := profileNeedsNodeContent(text[f])
		if err != nil {
			return refuse("%s: %v", f, err)
		}
		if need {
			neededBy = append(neededBy, f)
		}
	}
	if len(neededBy) == 0 && !nodeContentKey.MatchString(text[nodeContentValues]) {
		return nil
	}
	const repair = "%v; nothing is published. Run %s on main: it builds the node content and holds its pin on release/pending, and the next cut applies it"
	if err := checkNodeContentPin(text[nodeContentValues], text[nodeContentManifest], neededBy); err != nil {
		return refuse(repair, err, nodeContentBuild)
	}
	digest, err := oneValue(text[nodeContentValues], nodeContentValues, nodeContentDigestLine)
	if err != nil || digest == "" {
		return err
	}
	err = checkBuiltFrom(g, tree, head, digest)
	var r refusal
	if errors.As(err, &r) {
		return refuse(repair, err, nodeContentBuild)
	}
	return err
}

// runNodeContent judges the node content of one commit (release-candidate.sh cut --commit, which
// makes no commit of its own; batch judges the tree of every other cut).
func runNodeContent(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("node-content", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "the checkout")
	commit := fs.String("commit", "HEAD", "the commit to judge")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return 2
	}
	abs, err := filepath.Abs(*repo)
	if err == nil {
		err = checkNodeContent(gitRepo{dir: abs}, *commit, *commit)
	}
	return exitCode(stderr, "node-content", err)
}

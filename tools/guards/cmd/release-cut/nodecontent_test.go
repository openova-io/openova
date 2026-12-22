package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The pin of the node content is one pair on the parent's chart: build-node-content.yaml's step
// "Record the artifact digest in the manifest" writes the digest of the artifact it built and the
// contentVersion of infra/node-content/manifest.yaml (the one source of the version) to these two
// values on release/pending, and the cut applies both, as it applies the API's image tag. The API
// passes them to every deployment as the module inputs node_content_digest and
// node_content_version.
const (
	nodeContentValues   = "products/catalyst/chart/values.yaml"
	nodeContentManifest = "infra/node-content/manifest.yaml"
)

var (
	nodeContentDigestLine  = regexp.MustCompile(`^  nodeContentDigest: *"([^"]*)" *(?:#.*)?$`)
	nodeContentVersionLine = regexp.MustCompile(`^  nodeContentVersion: *"([^"]*)" *(?:#.*)?$`)
	manifestVersionLine    = regexp.MustCompile(`^contentVersion: *"?([^"]*?)"? *$`)
	nodeContentDigestShape = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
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
// its refusal), or the digest of the artifact with the contentVersion the manifest holds.
func checkNodeContentPin(values, manifest string) error {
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
	case digest == "" && version == "":
		return nil
	case digest == "" || version == "":
		return fmt.Errorf("%s pins nodeContentDigest %q and nodeContentVersion %q: both set or both empty, never one without the other", nodeContentValues, digest, version)
	case !nodeContentDigestShape.MatchString(digest):
		return fmt.Errorf("%s pins nodeContentDigest %q, not sha256: and 64 hex", nodeContentValues, digest)
	case version != want:
		return fmt.Errorf("%s pins nodeContentVersion %q while %s holds contentVersion %q: the pin step writes the version it built from the manifest", nodeContentValues, version, nodeContentManifest, want)
	}
	return nil
}

const fixtureDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func nodeContentPinValues(digest, version string) string {
	return "provisioner:\n  egressCIDRs: \"\"\n  nodeContentDigest: \"" + digest + "\"\n  nodeContentVersion: \"" + version + "\"\n"
}

func TestNodeContentPinPair(t *testing.T) {
	manifest := "schemaVersion: 1\ncontentVersion: \"v1.35.10-k3s1-1\"\n"
	for _, tc := range []struct {
		name, values string
		ok           bool
	}{
		{"both empty", nodeContentPinValues("", ""), true},
		{"pinned to the manifest's version", nodeContentPinValues(fixtureDigest, "v1.35.10-k3s1-1"), true},
		{"pinned to another version", nodeContentPinValues(fixtureDigest, "v1.35.9-k3s1-1"), false},
		{"digest without version", nodeContentPinValues(fixtureDigest, ""), false},
		{"version without digest", nodeContentPinValues("", "v1.35.10-k3s1-1"), false},
		{"digest of another shape", nodeContentPinValues("sha256:abc", "v1.35.10-k3s1-1"), false},
		{"no digest line", "provisioner:\n  nodeContentVersion: \"\"\n", false},
	} {
		err := checkNodeContentPin(tc.values, manifest)
		if (err == nil) != tc.ok {
			t.Errorf("%s: error %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

// TestNodeContentPinOnMain holds the checkout: on main the pair is empty until a cut applies the
// pin the build held, and after the cut it is the build's digest with the manifest's version.
func TestNodeContentPinOnMain(t *testing.T) {
	root := repoRoot(t)
	values, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(nodeContentValues))) // #nosec G304 -- a fixed path of the repository
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(nodeContentManifest))) // #nosec G304 -- a fixed path of the repository
	if err != nil {
		t.Fatal(err)
	}
	if err := checkNodeContentPin(string(values), string(manifest)); err != nil {
		t.Fatal(err)
	}
}

// TestNodeContentPinIsHeldAndApplied holds that the two lines the pin step writes are moves the
// hold takes and the cut applies (version values only), like the API's image tag.
func TestNodeContentPinIsHeldAndApplied(t *testing.T) {
	for _, pair := range [][2]string{
		{`  nodeContentDigest: ""`, `  nodeContentDigest: "` + fixtureDigest + `"`},
		{`  nodeContentVersion: ""`, `  nodeContentVersion: "v1.35.10-k3s1-1"`},
	} {
		if masked(pair[0]) != masked(pair[1]) {
			t.Errorf("%q -> %q is more than a version value: the cut would refuse it", pair[0], pair[1])
		}
		got, err := mergeLine(pair[0], pair[0], pair[1])
		if err != nil || got != pair[1] {
			t.Errorf("the cut applies %q -> %q as %q (%v)", pair[0], pair[1], got, err)
		}
	}
}

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
		err := checkNodeContentPin(tc.values, manifest, nil)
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
	if err := checkNodeContentPin(string(values), string(manifest), nil); err != nil {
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

const (
	cloudProfile = "infra/providers/cloud/profile.yaml"
	needsContent = "spec:\n  bootstrap: {userDataLimitBytes: 16384, controlPlaneNeedsNodeContent: true}\n"
)

// nodeContentPR is the pull request of the end-to-end cut on a tree with a provider's profile and
// the pair of values.
func nodeContentPR(t *testing.T, profile, digest, version string) map[string]string {
	pr := e2ePR(t)
	pr[cloudProfile] = profile
	pr[nodeContentManifest] = "contentVersion: v1.35.10-k3s1-1\n"
	pr[nodeContentValues] = "app: 1.0.0\n" + nodeContentPinValues(digest, version)
	return pr
}

// A release whose tree has a provider that boots its control plane only from the pinned node
// content, and no such content, is refused before anything is published, on a dry run too, and the
// refusal names the build that fills the pin.
func TestCutRefusesAReleaseWithoutTheNodeContentAProviderNeeds(t *testing.T) {
	needTools(t, "bash")
	for _, c := range []struct {
		name, profile, digest, version string
		want                           int
	}{
		{"needed and empty", needsContent, "", "", 1},
		{"needed and half set", needsContent, fixtureDigest, "", 1},
		{"needed and of another content version", needsContent, fixtureDigest, "v1.35.9-k3s1-1", 1},
		{"needed and set", needsContent, fixtureDigest, "v1.35.10-k3s1-1", 0},
		{"not needed and empty", "spec:\n  bootstrap: {controlPlaneNeedsNodeContent: false}\n  # controlPlaneNeedsNodeContent: true\n", "", "", 0},
		{"not needed and half set: the API refuses every request", "spec: {}\n", fixtureDigest, "", 1},
	} {
		for _, flags := range [][]string{{"-dry-run"}, nil} {
			t.Run(c.name+strings.Join(flags, ""), func(t *testing.T) {
				f, ft := cutFixture(t, nodeContentPR(t, c.profile, c.digest, c.version), "1.0.0"), newFakeTools()
				code, _, log := batchE2E(t, f, ft, flags...)
				if code != c.want || (c.want == 1) != strings.Contains(log, nodeContentBuild) {
					t.Errorf("exit %d, want %d, with %s named when refused", code, c.want, nodeContentBuild)
				}
				if c.want == 1 && (len(ft.pushes) != 0 || f.ref(t, "main") != f.p) {
					t.Errorf("a refused cut published %v and left main at %s", ft.pushes, f.ref(t, "main"))
				}
				var out, errb bytes.Buffer
				if got := run([]string{"node-content", "-repo", f.work, "-commit", f.p}, &out, &errb); got != c.want {
					t.Errorf("node-content of the commit: exit %d, want %d: %s", got, c.want, errb.String())
				}
			})
		}
	}
}

// The profiles of this repository are read: were the word written another way, the cut would judge
// nothing. The API's test of the packs holds that aws is the one that declares it.
func TestThisRepositoryNeedsTheNodeContent(t *testing.T) {
	text, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "providers", "aws", "profile.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if need, err := profileNeedsNodeContent(string(text)); err != nil || !need {
		t.Errorf("infra/providers/aws/profile.yaml: need %v, %v; want true", need, err)
	}
	if _, err := profileNeedsNodeContent("bootstrap: {controlPlaneNeedsNodeContent: yes}"); err == nil {
		t.Error("a value that is neither true nor false is read as absent")
	}
}

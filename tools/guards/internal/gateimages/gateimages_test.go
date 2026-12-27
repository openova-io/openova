// Package gateimages holds one rule: every image that the acceptance gate names for a pod of its
// own is in the annotation artifacthub.io/images of the conformance chart. The release builder
// reads that annotation into the release's bill (core/cmd/sovereign-ops/internal/releasebuild),
// and after its cutover a Sovereign's nodes can pull only what the bill lists. An image that is
// missing there ends in ImagePullBackOff, and the check that starts it is red although the
// product is right.
//
// It reads the gate's sources as text, so it does not see an image that a check puts together
// from parts, takes from the environment or reads from the cluster or another file. A literal
// without a registry host is seen only as the value of a key `image`.
package gateimages

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

const (
	root  = "../../../.."
	chart = "platform/conformance/chart/Chart.yaml"
)

// gateSources are the folders whose files start pods on a Sovereign during the gate.
var gateSources = []string{
	"tests/acceptance/sovereign",
	"products/catalyst/bootstrap/ui/e2e/gate",
}

// notInTheRelease are the images the gate names because a Sovereign must not have them.
var notInTheRelease = map[string]string{
	"mcr.microsoft.com/cbl-mariner/busybox:2.0": "check_no_outside_source.go: the check passes when this pull is refused",
}

const reference = `[a-z0-9][a-z0-9._/-]*(?::[0-9]+/[a-z0-9._/-]+)?(?::[A-Za-z0-9_][A-Za-z0-9._-]*(?:@sha256:[0-9a-f]{64})?|@sha256:[0-9a-f]{64})`

var (
	// hosted is a whole string literal that is a reference with a registry host.
	hosted = regexp.MustCompile("[\"'`]((?:[a-z0-9-]+\\.)+[a-z]+(?::[0-9]+)?/" + reference + ")[\"'`]")
	// keyed is a reference as the value of a key image, in YAML, JSON, Go or TypeScript.
	keyed = regexp.MustCompile(`\bimage["']?:\s*["'` + "`" + `]?(` + reference + `)["'` + "`" + `]?\s*(?:[,}#]|$)`)
	// entry is one image of the annotation.
	entry = regexp.MustCompile(`^\s+image:\s*(\S+)\s*$`)
)

// proxied is the start of a reference to a proxy project, and upstream the registry behind it. The
// release builder gives both names the same path in the bill (mapper in releasebuild/refs.go).
var (
	proxied  = regexp.MustCompile(`^[^/]+/(proxy-[a-z0-9]+)/`)
	upstream = map[string]string{"proxy-dockerhub": "docker.io/", "proxy-quay": "quay.io/"}
)

// atUpstream names an image of a proxy project at its upstream registry.
func atUpstream(ref string) string {
	if m := proxied.FindStringSubmatch(ref); m != nil && upstream[m[1]] != "" {
		return upstream[m[1]] + ref[len(m[0]):]
	}
	return ref
}

// imagesIn returns the image references that a source text names.
func imagesIn(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		for _, re := range []*regexp.Regexp{hosted, keyed} {
			for _, m := range re.FindAllStringSubmatch(line, -1) {
				out = append(out, m[1])
			}
		}
	}
	return out
}

// annotated returns the images of the annotation artifacthub.io/images of a Chart.yaml.
func annotated(chartYAML string) []string {
	var out []string
	in := false
	for _, line := range strings.Split(chartYAML, "\n") {
		if strings.HasPrefix(line, "  artifacthub.io/images: |") {
			in = true
			continue
		}
		if in && line != "" && !strings.HasPrefix(line, "    ") {
			break
		}
		if m := entry.FindStringSubmatch(line); in && m != nil {
			out = append(out, m[1])
		}
	}
	return out
}

// covers says whether the bill's entry e serves a pull of ref: the entry itself, or, for an entry
// with tag and digest, its tag alone or its digest alone. An entry with only a tag does not serve
// a digest: the bill then holds the digest the tag had on the day of the release.
func covers(e, ref string) bool {
	if e == ref {
		return true
	}
	tagged, digest, pinned := strings.Cut(e, "@")
	if !pinned {
		return false
	}
	repo := tagged
	if i := strings.LastIndex(tagged, ":"); i > strings.LastIndex(tagged, "/") {
		repo = tagged[:i]
	}
	return ref == tagged || ref == repo+"@"+digest
}

// findings compares what the gate names (image to the files that name it) with the annotation.
func findings(named map[string][]string, list []string) []string {
	var out []string
	used := map[string]bool{}
	for ref, files := range named {
		if notInTheRelease[ref] != "" {
			continue
		}
		found := false
		for _, e := range list {
			if covers(e, atUpstream(ref)) {
				used[e], found = true, true
			}
		}
		if !found {
			out = append(out, ref+" is started by "+strings.Join(files, ", ")+" and is not in artifacthub.io/images of "+chart)
		}
	}
	for _, e := range list {
		if !used[e] {
			out = append(out, e+" is in artifacthub.io/images of "+chart+" and nothing of the gate names it")
		}
	}
	sort.Strings(out)
	return out
}

func TestEveryImageOfTheGateIsInTheRelease(t *testing.T) {
	named := map[string][]string{}
	for _, dir := range gateSources {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "node_modules" || d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			switch filepath.Ext(p) {
			case ".go", ".ts", ".yaml", ".yml", ".json", ".sh":
			default:
				return nil
			}
			if strings.HasSuffix(p, "_test.go") {
				return nil
			}
			b, err := os.ReadFile(p) // #nosec G304 -- a file of this repository
			if err != nil {
				return err
			}
			seen := map[string]bool{}
			for _, ref := range imagesIn(string(b)) {
				if !seen[ref] {
					seen[ref] = true
					named[ref] = append(named[ref], filepath.Base(p))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(filepath.Join(root, chart))
	if err != nil {
		t.Fatal(err)
	}
	for ref, files := range named {
		t.Logf("%s: %s", ref, strings.Join(files, ", "))
	}
	for _, f := range findings(named, annotated(string(b))) {
		t.Error(f)
	}
	for ref := range notInTheRelease {
		if len(named[ref]) == 0 {
			t.Errorf("%s is excepted here and nothing of the gate names it", ref)
		}
	}
}

func TestImagesIn(t *testing.T) {
	d := "sha256:" + strings.Repeat("a", 64)
	for text, want := range map[string]string{
		`const i = "registry.example.com/team/probe:1.2"`:            "registry.example.com/team/probe:1.2",
		`const I = 'registry.example.com/team/probe:1.2@` + d + `'`:  "registry.example.com/team/probe:1.2@" + d,
		`const I = 'registry.example.com:5000/team/probe@` + d + `'`: "registry.example.com:5000/team/probe@" + d,
		"      image: busybox:1.36":                                  "busybox:1.36",
		`"containers":[{"image":"busybox:1.36","name":"a"}]`:         "busybox:1.36",
		"      image: ${IMAGE}":                                      "",
		`"image": %q, "command": ["sleep"]`:                          "",
		`"image": probeImage,`:                                       "",
		"fetch(`https://registry.example.com/v2/${repo}:pull`)":      "",
		`c := "helm.example.com/v2"`:                                 "",
	} {
		if got := strings.Join(imagesIn(text), " "); got != want {
			t.Errorf("%s: got %q, want %q", text, got, want)
		}
	}
}

func TestAtUpstream(t *testing.T) {
	for ref, want := range map[string]string{
		"registry.example.com/proxy-dockerhub/library/probe:1": "docker.io/library/probe:1",
		"registry.example.com/proxy-quay/team/probe:1":         "quay.io/team/probe:1",
		"registry.example.com/proxy-other/team/probe:1":        "registry.example.com/proxy-other/team/probe:1",
		"docker.io/team/probe:1":                               "docker.io/team/probe:1",
	} {
		if got := atUpstream(ref); got != want {
			t.Errorf("%s: got %s, want %s", ref, got, want)
		}
	}
}

func TestFindings(t *testing.T) {
	d := "sha256:" + strings.Repeat("a", 64)
	yaml := "annotations:\n  artifacthub.io/images: |\n    - name: a\n      image: r.example/a:1@" + d +
		"\n    - name: b\n      image: r.example/b:1\nmaintainers:\n  - name: x\n    image: r.example/no:1\n"
	list := annotated(yaml)
	if got := strings.Join(list, " "); got != "r.example/a:1@"+d+" r.example/b:1" {
		t.Fatalf("the annotation reads as %q", got)
	}
	f := []string{"x.go"}
	for _, c := range []struct {
		name  string
		named map[string][]string
		want  int
	}{
		{"all named", map[string][]string{"r.example/a:1": f, "r.example/a@" + d: f, "r.example/a:1@" + d: f, "r.example/b:1": f}, 0},
		{"a new image", map[string][]string{"r.example/a:1": f, "r.example/b:1": f, "r.example/c:1": f}, 1},
		{"a digest of an entry with a tag alone", map[string][]string{"r.example/a:1": f, "r.example/b:1": f, "r.example/b:1@" + d: f}, 1},
		{"an unused entry", map[string][]string{"r.example/a:1": f}, 1},
	} {
		if got := findings(c.named, list); len(got) != c.want {
			t.Errorf("%s: %d findings, want %d: %v", c.name, len(got), c.want, got)
		}
	}
}

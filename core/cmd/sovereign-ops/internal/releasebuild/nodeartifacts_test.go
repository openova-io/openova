package releasebuild

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// repoRoot is the repository of this package's checkout.
const repoRoot = "../../../../.."

// rawArtifact returns the digest of the artifact name of the layout, whose one
// layer is the fixture's file at the address that holds the name's version,
// byte for byte.
func rawArtifact(t *testing.T, out, name string) string {
	t.Helper()
	blob := func(d string) []byte {
		return readFile(filepath.Join(out, "oci", "blobs", "sha256", strings.TrimPrefix(d, "sha256:")))
	}
	var idx struct{ Manifests []descriptor }
	_ = json.Unmarshal(readFile(filepath.Join(out, "oci", "index.json")), &idx)
	for _, m := range idx.Manifests {
		if m.Annotations[refAnnotation] != name {
			continue
		}
		var man struct{ Layers []descriptor }
		if json.Unmarshal(blob(m.Digest), &man) != nil || len(man.Layers) != 1 {
			t.Fatalf("%s has not one layer", name)
		}
		b := blob(man.Layers[0].Digest)
		sum := sha256.Sum256(b)
		if version := name[strings.LastIndex(name, ":")+1:]; !strings.HasPrefix(string(b), "the file at https://") ||
			nodeFileTag(strings.TrimSpace(strings.TrimPrefix(string(b), "the file at "))) != version || "sha256:"+hex.EncodeToString(sum[:]) != man.Layers[0].Digest {
			t.Errorf("the layer of %s holds %q", name, b)
		}
		return m.Digest
	}
	t.Fatalf("oci/index.json names no %s", name)
	return ""
}

// asked is a call of oci_fetch or of the program's helper for it: the
// repository name and, first in the rest of the line, the tag. The tag of the
// k3s script is the k3s version of the installation.
var asked = regexp.MustCompile(`(?:oci_fetch"?|\.fetch\(ctx,) "?([a-z][a-z0-9-]*)"?,? (.*)$`)

var k3sVersion = regexp.MustCompile(`(?i)k3s_?version`)

// TestAFirstBootAsksOnlyForPublishedFiles: every file a first boot asks the
// origin registry for, in a cloud-init template of a pack or of the autoscaler
// chart or in the first-boot program, is a node artifact the release
// publishes, under that name and at that tag; no template takes the k3s
// script from the internet directly.
func TestAFirstBootAsksOnlyForPublishedFiles(t *testing.T) {
	files, err := readNodeFiles(readFile(filepath.Join(repoRoot, nodeContentManifest)))
	if err != nil {
		t.Fatal(err)
	}
	published := map[string]string{}
	for _, f := range files {
		published[f.name] = f.tag
	}
	sources := []string{"platform/cluster-autoscaler-hcloud/chart/templates/_worker-cloudinit.tpl", "core/cmd/sovereign-ops/internal/firstboot/steps.go"}
	for _, g := range []string{"infra/providers/*/*.tftpl", "infra/providers/*/day2/*/*.tftpl"} {
		m, _ := filepath.Glob(filepath.Join(repoRoot, g))
		for _, p := range m {
			rel, _ := filepath.Rel(repoRoot, p)
			sources = append(sources, rel)
		}
	}
	calls := map[string]int{}
	for _, s := range sources {
		text := string(readFile(filepath.Join(repoRoot, s)))
		for _, line := range strings.Split(text, "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "#") || strings.HasPrefix(code, "//") {
				continue
			}
			if strings.Contains(code, "get.k3s.io") && !strings.Contains(code, "k3s-install") {
				t.Errorf("%s takes the k3s script from the internet directly: %s", s, code)
			}
			c := asked.FindStringSubmatch(code)
			if c == nil {
				continue
			}
			calls[s]++
			tag, ok := published[c[1]]
			first := strings.Trim(strings.Fields(c[2])[0], `",`)
			switch version := k3sVersion.MatchString(c[2]); {
			case !ok:
				t.Errorf("%s asks for %s, which no release publishes", s, c[1])
			case c[1] == "k3s-install" != version || !version && first != tag:
				t.Errorf("%s asks for %s at %s; the release publishes %s", s, c[1], c[2], tag)
			}
		}
	}
	for s, n := range map[string]int{
		"infra/providers/_shared/cloudinit-control-plane.tftpl": 3, "core/cmd/sovereign-ops/internal/firstboot/steps.go": 3,
		"infra/providers/hetzner/cloudinit-worker.tftpl": 1, "infra/providers/huawei/cloudinit-worker.tftpl": 1,
		"infra/providers/huawei/day2/nodepool/cloudinit-worker.tftpl":              1,
		"platform/cluster-autoscaler-hcloud/chart/templates/_worker-cloudinit.tpl": 1,
	} {
		if calls[s] != n {
			t.Errorf("%s: %d calls of oci_fetch read, want %d", s, calls[s], n)
		}
	}
}

// TestWorkersCarryTheControlPlanesFetch: a worker's oci_fetch is the control
// plane's, byte for byte; the chart of the autoscaler carries it without the
// escapes of an OpenTofu template.
func TestWorkersCarryTheControlPlanesFetch(t *testing.T) {
	entry := func(file string) string {
		text := string(readFile(filepath.Join(repoRoot, file)))
		start := strings.Index(text, "  - path: /var/lib/catalyst/oci_fetch\n")
		if start < 0 {
			t.Fatalf("%s writes no oci_fetch", file)
		}
		body, _, _ := strings.Cut(text[start:], "\n\n")
		return body
	}
	want := entry("infra/providers/_shared/cloudinit-control-plane.tftpl")
	for _, f := range []string{"infra/providers/hetzner/cloudinit-worker.tftpl", "infra/providers/huawei/cloudinit-worker.tftpl", "infra/providers/huawei/day2/nodepool/cloudinit-worker.tftpl"} {
		if got := entry(f); got != want {
			t.Errorf("%s has another oci_fetch than the control plane:\n%s\nwant:\n%s", f, got, want)
		}
	}
	want = strings.NewReplacer("%%{", "%{", "$${", "${").Replace(want)
	if got := entry("platform/cluster-autoscaler-hcloud/chart/templates/_worker-cloudinit.tpl"); got != want {
		t.Errorf("the autoscaler's worker has another oci_fetch than the control plane:\n%s\nwant:\n%s", got, want)
	}
}

// TestBuildRefusesAChangedInstallFile: a file that is not the pinned one is
// published by no release.
func TestBuildRefusesAChangedInstallFile(t *testing.T) {
	repo, sha := fixtureRepo(t)
	d := testDeps(registry(), filepath.Join(fixture, "charts"))
	d.download = func(context.Context, string) ([]byte, error) { return []byte("another file\n"), nil }
	_, err := runBuild(t, repo, sha, filepath.Join(t.TempDir(), "out"), d)
	if err == nil || !strings.Contains(err.Error(), "the install file flux-install: ") || !strings.Contains(err.Error(), nodeContentManifest+" pins ") {
		t.Errorf("the build with a changed install file: %v", err)
	}
}

// TestReadNodeFilesRefuses: an input that is missing, names no version or has
// no sha256.
func TestReadNodeFilesRefuses(t *testing.T) {
	b := string(readFile(filepath.Join(fixture, nodeContentManifest)))
	for name, bad := range map[string]string{
		"missing":    strings.Replace(b, "name: flux-install", "name: other", 1),
		"no version": strings.Replace(b, "/v2.1.0/", "/latest/", 1),
		"no sha256":  strings.Replace(b, "sha256: f0ef", "sha256: none", 1),
	} {
		if _, err := readNodeFiles([]byte(bad)); bad == b || err == nil || !strings.Contains(err.Error(), "the input flux-install needs") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := nodeFileTag("https://host/v1.35.10+k3s1/install.sh"); got != "v1.35.10-k3s1" {
		t.Errorf("the tag of a version with a plus is %q", got)
	}
}

// TestDownload: a file is read whole, a server fault is asked again, and an
// answer that is not the file is an error.
func TestDownload(t *testing.T) {
	n := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n++; r.URL.Path != "/file" {
			http.NotFound(w, r)
		} else if n == 1 {
			w.WriteHeader(http.StatusBadGateway)
		} else {
			_, _ = w.Write([]byte("text"))
		}
	}))
	defer s.Close()
	rs := newResolver()
	rs.wait = time.Millisecond
	if b, err := rs.Download(context.Background(), s.URL+"/file"); err != nil || string(b) != "text" {
		t.Errorf("Download: %q %v", b, err)
	}
	if _, err := rs.Download(context.Background(), s.URL+"/other"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("Download of a missing file: %v", err)
	}
}

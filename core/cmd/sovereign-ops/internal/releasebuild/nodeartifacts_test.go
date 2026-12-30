package releasebuild

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
var asked = regexp.MustCompile(`(?:oci_fetch"? |\.fetch\(ctx, |^r=.*/)"?([a-z][a-z0-9-]*)"?,? (.*)$`)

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

// workerFiles are the four copies of a worker's short fetch; the chart's holds
// Helm's spelling of the same four values.
var workerFiles = []string{
	"infra/providers/hetzner/cloudinit-worker.tftpl", "infra/providers/huawei/cloudinit-worker.tftpl",
	"infra/providers/huawei/day2/nodepool/cloudinit-worker.tftpl", "platform/cluster-autoscaler-hcloud/chart/templates/_worker-cloudinit.tpl",
}

// workerFetch is the short fetch of one worker file, without its indent.
func workerFetch(t *testing.T, file string) string {
	t.Helper()
	text := string(readFile(filepath.Join(repoRoot, file)))
	m := regexp.MustCompile(`(?ms)^( +)r=[^\n]*/k3s-install t=.*?^ +\};rm k3s\.auth\n`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("%s has no fetch of the k3s script", file)
	}
	return strings.ReplaceAll("\n"+m[0], "\n"+m[1], "\n")
}

// TestWorkersCarryOneFetch: the fetch of the k3s script is the same in the
// worker of every pack, of a node pool and of the autoscaler.
func TestWorkersCarryOneFetch(t *testing.T) {
	want := workerFetch(t, workerFiles[0])
	for _, f := range workerFiles[1:3] {
		if got := workerFetch(t, f); got != want {
			t.Errorf("%s has another fetch:\n%s\nwant:\n%s", f, got, want)
		}
	}
	want = strings.NewReplacer(
		"${registry_path_node_artifacts}", "{{ .w.registryPathNodeArtifacts }}",
		`${replace(k3s_version, "+", "-")}`, `{{ .w.k3sVersion | replace "+" "-" }}`,
		"${origin_registry_scheme}", `{{ .originOn | ternary .w.originRegistryScheme "https" }}`,
		"${origin_registry_host}", "{{ .originOn | ternary .w.originRegistryHost .w.localRegistryHost }}").Replace(want)
	if got := workerFetch(t, workerFiles[3]); got != want {
		t.Errorf("the autoscaler's worker has another fetch:\n%s\nwant:\n%s", got, want)
	}
}

// TestAWorkersFetchRuns runs the fetch, as each pack's shell runs it, against
// a registry: open, behind an anonymous token, without the file, and with a
// changed layer.
func TestAWorkersFetchRuns(t *testing.T) {
	const script, upstream = "echo from the origin\n", "echo from upstream\n"
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(script)))
	for name, tc := range map[string]struct {
		token, missing, upstreamDown bool
		layer, want, report          string
	}{
		"open":             {layer: script, want: script},
		"token":            {token: true, layer: script, want: script},
		"missing":          {missing: true, want: upstream, report: "oci_fetch: k3s-install:v1.2.3-k3s1 not at the origin (), fallback "},
		"changed layer":    {layer: "other", want: upstream, report: "oci_fetch: k3s-install:v1.2.3-k3s1 not at the origin (" + digest[7:] + "), fallback "},
		"nothing anywhere": {missing: true, upstreamDown: true, report: "oci_fetch: k3s-install:v1.2.3-k3s1 not at the origin (), fallback "},
	} {
		for _, shell := range [][]string{{"sh", "-c"}, {"bash", "-euo", "pipefail", "-c"}} {
			t.Run(name+"/"+shell[0], func(t *testing.T) {
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					base := "/v2/some/path/k3s-install/"
					switch {
					case r.URL.Path == "/upstream" && !tc.upstreamDown:
						_, _ = w.Write([]byte(upstream))
					case r.URL.Path == "/token" && r.URL.Query().Get("scope") == "repository:some/path/k3s-install:pull" && r.URL.Query().Get("service") == "reg":
						_, _ = w.Write([]byte("{\n  \"token\": \"abc.d-e_f\",\n  \"access_token\": \"\"\n}"))
					case tc.token && r.Header.Get("Authorization") != "Bearer abc.d-e_f":
						w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+r.Host+`/token",service="reg",scope="repository:some/path/k3s-install:pull"`)
						w.WriteHeader(http.StatusUnauthorized)
					case !tc.missing && r.URL.Path == base+"manifests/v1.2.3-k3s1":
						_, _ = w.Write([]byte(`{"schemaVersion":2,"config":{"digest":"sha256:` + strings.Repeat("0", 64) + `","size":2},"layers":[{"digest":"` + digest + `","size":1}]}`))
					case !tc.missing && r.URL.Path == base+"blobs/"+digest:
						_, _ = w.Write([]byte(tc.layer))
					default:
						http.NotFound(w, r)
					}
				}))
				defer s.Close()
				code := strings.NewReplacer("${registry_path_node_artifacts}", "some/path", `${replace(k3s_version, "+", "-")}`, "v1.2.3-k3s1",
					"${origin_registry_scheme}://${origin_registry_host}", s.URL,
					"curl -fsSLm60 https://get.k3s.io", "curl -fsSLm60 "+s.URL+"/upstream").Replace(workerFetch(t, workerFiles[0]))
				cmd := exec.Command(shell[0], append(append([]string{}, shell[1:]...), code)...) //nolint:gosec // G204: the shells of the table above run the text this repository ships
				cmd.Dir = t.TempDir()
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				got, err := os.ReadFile(filepath.Join(cmd.Dir, "k3s.sh"))
				if string(got) != tc.want || (tc.want == "") != os.IsNotExist(err) {
					t.Errorf("the script is %q (%v), want %q\n%s", got, err, tc.want, out)
				}
				if _, err := os.Stat(filepath.Join(cmd.Dir, "k3s.auth")); !os.IsNotExist(err) {
					t.Errorf("the pull token stays on the node (%v)", err)
				}
				if tc.report == "" && strings.Contains(string(out), "oci_fetch:") || !strings.Contains(string(out), tc.report) {
					t.Errorf("the log is %q, want the report %q", out, tc.report)
				}
			})
		}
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

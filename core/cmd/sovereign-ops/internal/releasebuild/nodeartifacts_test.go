package releasebuild

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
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
			case strings.HasPrefix(c[1], "k3s") != version || !version && first != tag:
				t.Errorf("%s asks for %s at %s; the release publishes %s", s, c[1], c[2], tag)
			}
		}
	}
	for s, n := range map[string]int{
		"infra/providers/_shared/cloudinit-control-plane.tftpl": 6, "core/cmd/sovereign-ops/internal/firstboot/steps.go": 6,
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

// ownFetchRe is the fetch of a worker of an independent Sovereign: its first
// line names the registry, its private address, the path and the tag.
var ownFetchRe = regexp.MustCompile(`(?ms)^( *)(h=[^\n]* a=[^\n]* r=[^\n]* t=[^\n]*\n)(.*?^ *chmod 755 /usr/local/bin/k3s\n)`)

// ownFetch is that fetch of one file without its indent, in its two parts.
func ownFetch(text string) (head, body string) {
	m := ownFetchRe.FindStringSubmatch(text)
	if m == nil {
		return "", ""
	}
	return m[2], strings.ReplaceAll("\n"+m[3], "\n"+m[1], "\n")[1:]
}

// joinTemplates are the first-boot documents of a machine that joins a
// cluster, found by what they do: a template of a pack or of a chart that
// writes the node registry file and starts no cluster of its own.
func joinTemplates(t *testing.T) map[string]string {
	t.Helper()
	found := map[string]string{}
	for _, g := range []string{"infra/providers/*/*.tftpl", "infra/providers/*/day2/*/*.tftpl", "platform/*/chart/templates/*", "products/*/chart/templates/*"} {
		m, _ := filepath.Glob(filepath.Join(repoRoot, g))
		for _, p := range m {
			if i, err := os.Stat(p); err != nil || i.IsDir() {
				continue
			}
			text := string(readFile(p))
			if strings.Contains(text, "#cloud-config") && strings.Contains(text, "/etc/rancher/k3s/registries.yaml") && !strings.Contains(text, "--cluster-init") {
				rel, _ := filepath.Rel(repoRoot, p)
				found[rel] = text
			}
		}
	}
	return found
}

// TestOwnFetchIsOne: every machine that joins a cluster of an independent
// Sovereign fetches k3s the same way, from the Sovereign's own registry. A
// template that runs its own unit file leaves out the install script.
func TestOwnFetchIsOne(t *testing.T) {
	files := joinTemplates(t)
	if len(files) < 8 {
		t.Errorf("%d templates of a joining machine found, want the 8 of today or more", len(files))
	}
	_, want := ownFetch(files["infra/providers/hetzner/cloudinit-worker.tftpl"])
	const script = "f k3s-install k3s.sh&&"
	if want == "" || strings.Count(want, script) != 1 || strings.Count(want, "://") != 2 || strings.Count(want, "https://$h/v2/") != 2 {
		t.Fatalf("the fetch of the hetzner worker is not the one this test knows:\n%s", want)
	}
	for f, text := range files {
		_, got := ownFetch(text)
		if got != want && got != strings.Replace(want, script, "", 1) {
			t.Errorf("%s has another fetch for an independent Sovereign:\n%s\nwant:\n%s", f, got, want)
		}
		if runsScript := strings.Contains(text, "sh k3s.sh"); runsScript != strings.Contains(got, script) {
			t.Errorf("%s runs the install script: %v, and its fetch takes the other way", f, runsScript)
		}
	}
	published, err := readNodeFiles(readFile(filepath.Join(repoRoot, nodeContentManifest)))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range published {
		names[f.name] = true
	}
	if !names["k3s"] || !names["k3s-install"] {
		t.Errorf("the release publishes %v, without k3s or k3s-install", names)
	}
}

// TestOwnFetchRuns runs that fetch, as each pack's shell runs it, against a
// registry that wants the login of the node registry file: one that answers,
// one that is down at first, and one whose file is changed at first. The log
// names the registry, never the login. The private address takes turns with
// the name and stays where it is the one that answers.
func TestOwnFetchRuns(t *testing.T) {
	_, body := ownFetch(joinTemplates(t)["infra/providers/hetzner/cloudinit-worker.tftpl"])
	const user, password, private = "robot$own", "MadeUpPassword0123", "10.9.8.7"
	files := map[string]string{"k3s-install": "echo install\n", "k3s": "the program\n"}
	for name, tc := range map[string]struct {
		down, changed int
		address       string
		pinned        bool
	}{
		"answers":                       {address: private},
		"down once":                     {down: 1, address: private, pinned: true},
		"down twice":                    {down: 2, address: private},
		"down three times":              {down: 3, address: private, pinned: true},
		"down, no private address":      {down: 3},
		"a changed file, then the file": {changed: 1},
	} {
		for _, shell := range [][]string{{"sh", "-c"}, {"bash", "-euo", "pipefail", "-c"}} {
			t.Run(name+"/"+shell[0], func(t *testing.T) {
				down, changed := tc.down, tc.changed
				var wrong []string
				s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if u, p, _ := r.BasicAuth(); u != user || p != password {
						wrong = append(wrong, r.URL.Path)
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					if down > 0 {
						down--
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					for file, text := range files {
						digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(text)))
						switch r.URL.Path {
						case "/v2/some/path/" + file + "/manifests/v1.2.3-k3s1":
							_, _ = w.Write([]byte(`{"schemaVersion":2,"config":{"digest":"sha256:` + strings.Repeat("0", 64) + `","size":2},"layers":[{"digest":"` + digest + `","size":1}]}`))
							return
						case "/v2/some/path/" + file + "/blobs/" + digest:
							if changed > 0 {
								changed--
								text = "another text\n"
							}
							_, _ = w.Write([]byte(text))
							return
						}
					}
					http.NotFound(w, r)
				}))
				defer s.Close()
				dir := t.TempDir()
				host := s.Listener.Addr().String()
				write := func(name string, b []byte) {
					if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				write("registries.yaml", []byte(`{"configs":{"`+host+`":{"auth":{"password":"`+password+`","username":"`+user+`"}}},"mirrors":{"*":{"endpoint":["https://`+host+`"]}}}`))
				write("hosts", []byte("127.0.0.1 localhost\n"))
				write("ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}))
				code := "h=" + host + " a=" + tc.address + " r=some/path t=v1.2.3-k3s1\n" + strings.NewReplacer(
					"/etc/rancher/k3s/registries.yaml", dir+"/registries.yaml", "/etc/hosts", dir+"/hosts",
					"/usr/local/bin/k3s", dir+"/k3s", "sleep 15", "sleep 0.05").Replace(body)
				cmd := exec.Command(shell[0], append(append([]string{}, shell[1:]...), code)...) //nolint:gosec // G204: the shells of the table above run the text this repository ships
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "CURL_CA_BUNDLE="+filepath.Join(dir, "ca.pem"))
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				for file, want := range map[string]string{"k3s.sh": files["k3s-install"], "k3s": files["k3s"]} {
					got, err := os.ReadFile(filepath.Join(dir, file)) // #nosec G304 -- a file of the test
					if string(got) != want {
						t.Errorf("%s is %q (%v), want %q\n%s", file, got, err, want, out)
					}
				}
				if strings.Contains(string(out), password) || strings.Contains(string(out), user) || len(wrong) > 0 {
					t.Errorf("the login is in the log, or was not sent to %v:\n%s", wrong, out)
				}
				if n := strings.Count(string(out), "own registry "+host+" does not give k3s v1.2.3-k3s1, next try in 15s"); n != tc.down+tc.changed {
					t.Errorf("%d waits in the log, want %d:\n%s", n, tc.down+tc.changed, out)
				}
				want := "127.0.0.1 localhost\n"
				if tc.pinned {
					want += private + " " + host + "\n"
				}
				if got := string(readFile(filepath.Join(dir, "hosts"))); got != want {
					t.Errorf("the hosts file is %q, want %q", got, want)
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
	if err == nil || !strings.Contains(err.Error(), "the install file cilium-chart: ") || !strings.Contains(err.Error(), nodeContentManifest+" pins ") {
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
	for url, want := range map[string]string{"https://host/v1.35.10+k3s1/install.sh": "v1.35.10-k3s1", "https://host/helm-v3.18.4-linux-amd64.tar.gz": "v3.18.4",
		"https://host/cilium-1.20.4.tgz": "1.20.4", "https://host/cilium-latest.tgz": ""} {
		if got := nodeFileTag(url); got != want {
			t.Errorf("the tag of %s is %q, want %q", url, got, want)
		}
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
	rs.Wait = time.Millisecond
	if b, err := rs.Download(context.Background(), s.URL+"/file"); err != nil || string(b) != "text" {
		t.Errorf("Download: %q %v", b, err)
	}
	if _, err := rs.Download(context.Background(), s.URL+"/other"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("Download of a missing file: %v", err)
	}
	defer func(n int64) { maxDownload = n }(maxDownload)
	maxDownload = 3
	if _, err := rs.Download(context.Background(), s.URL+"/file"); err == nil || !strings.Contains(err.Error(), "is larger than 3 bytes") {
		t.Errorf("Download of a file above the limit: %v", err)
	}
}

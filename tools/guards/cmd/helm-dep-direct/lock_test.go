package main

// The build from a Chart.lock: helm refuses each http(s) repository of the lock that the
// repository configuration does not define ("no repository definition for <url>"), and
// the first build of a tree writes the lock, so before this a second build in the same
// tree with no repository added failed (pull request 9733, story SEC-229, 5 December
// 2026). No chart of the tree commits its Chart.lock (.gitignore), so these tests make
// their own. The stand-in tests show what the script hands helm; the real tests run the
// helm on PATH against a chart repository served on 127.0.0.1 and skip without one.

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// managerName is the name helm gives a repository it was not given: helm-manager- and
// the SHA-256 of its URL.
func managerName(url string) string {
	sum := sha256.Sum256([]byte(url))
	return "helm-manager-" + hex.EncodeToString(sum[:])
}

// home is an empty helm configuration, cache and temporary folder of one test, and no
// kubeconfig.
type home struct {
	env                []string
	config, cache, tmp string
}

func newHome(t *testing.T) home {
	t.Helper()
	h := t.TempDir()
	tmp := filepath.Join(h, "tmp")
	if err := os.Mkdir(tmp, 0o750); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(h, "config", "repositories.yaml")
	cache := filepath.Join(h, "cache", "repository")
	return home{
		env: []string{
			"HELM_CONFIG_HOME=" + filepath.Join(h, "config"),
			"HELM_CACHE_HOME=" + filepath.Join(h, "cache"),
			"HELM_DATA_HOME=" + filepath.Join(h, "data"),
			"HELM_REPOSITORY_CONFIG=" + config,
			"HELM_REPOSITORY_CACHE=" + cache,
			"TMPDIR=" + tmp,
			"KUBECONFIG=" + filepath.Join(h, "no-kubeconfig"),
		},
		config: config, cache: cache, tmp: tmp,
	}
}

// writeConfig writes the caller's own repositories.yaml and returns its bytes.
func (h home) writeConfig(t *testing.T, body string) []byte {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(h.config), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return []byte(body)
}

// left fails the test when the script left a file in its temporary folder, or when the
// caller's repositories.yaml is not want (nil: it does not exist).
func (h home) left(t *testing.T, when string, want []byte) {
	t.Helper()
	if es, err := os.ReadDir(h.tmp); err != nil || len(es) != 0 {
		t.Errorf("%s: the temporary folder holds %v (%v), want nothing", when, es, err)
	}
	got, err := os.ReadFile(h.config)
	switch {
	case want == nil && !os.IsNotExist(err):
		t.Errorf("%s: the caller's repositories.yaml was written: %q (%v)", when, got, err)
	case want != nil && string(got) != string(want):
		t.Errorf("%s: the caller's repositories.yaml is\n%s\nwant it byte-identical to\n%s", when, got, want)
	}
}

// lockStandIn writes a helm that logs each call to calls; answers `repo list` with the
// file list (none: no repositories, as helm says) and `env HELM_REPOSITORY_CONFIG`; and
// for `dependency ...` writes the HELM_REPOSITORY_CONFIG it was given to seen-path and
// that file's content to seen, waits while the file hold exists (writing held), and fails
// with the content of the file fail when it exists.
func lockStandIn(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	body := `#!/bin/sh
d='` + dir + `'
echo "$*" >> "$d/calls"
case "$1 $2" in
  "repo list")
    [ -f "$d/list" ] || { echo "Error: no repositories to show" >&2; exit 1; }
    cat "$d/list" ;;
  "env HELM_REPOSITORY_CONFIG") echo "$HELM_REPOSITORY_CONFIG" ;;
  "dependency "*)
    echo "${HELM_REPOSITORY_CONFIG-}" > "$d/seen-path"
    cat "${HELM_REPOSITORY_CONFIG-}" > "$d/seen" 2> /dev/null
    if [ -f "$d/hold" ]; then : > "$d/held"; while [ -f "$d/hold" ]; do sleep 0.1; done; fi
    if [ -f "$d/fail" ]; then cat "$d/fail" >&2; exit 1; fi
    echo "helm $*" ;;
  *) echo "the stand-in does not know: $*" >&2; exit 9 ;;
esac
`
	err := os.WriteFile(filepath.Join(dir, "helm"), []byte(body), 0o700) // #nosec G306 -- a stand-in helm the test runs, so executable
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- a file of the test's own folders
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

const (
	repoA = "https://charts.example.org/stable"
	repoB = "https://charts.example.org/other"
	// lockAB names two http(s) repositories (one quoted, one twice), a file:// and an
	// oci:// dependency.
	lockAB = "dependencies:\n- name: a\n  repository: " + repoA + "\n  version: 1.0.0\n" +
		"- name: a2\n  repository: \"" + repoA + "\"\n  version: 1.0.1\n" +
		"- name: b\n  repository: '" + repoB + "'\n  version: 2.0.0\n" +
		"- name: lib\n  repository: file://../lib\n  version: 0.1.0\n" +
		"- name: o\n  repository: oci://ghcr.io/example/charts\n  version: 3.0.0\n" +
		"digest: sha256:0\ngenerated: \"2026-12-05T00:00:00Z\"\n"
	callerOther = "apiVersion: \"\"\ngenerated: \"0001-01-01T00:00:00Z\"\nrepositories:\n- caFile: \"\"\n  name: other\n  url: https://other.example.org\n"
)

// What the script hands helm for each shape of chart and caller's configuration.
func TestScriptDefinesWhatTheLockNeedsInATemporaryConfiguration(t *testing.T) {
	entries := func(ind string, names ...string) string {
		s := ""
		for i := 0; i < len(names); i += 2 {
			s += ind + "- name: " + names[i] + "\n" + ind + "  url: " + names[i+1] + "\n"
		}
		return s
	}
	ab := []string{managerName(repoB), repoB, managerName(repoA), repoA}
	cases := []struct {
		name, lock, list, caller string
		args                     []string
		calls                    []string // after the first word of each call
		seen                     string   // the configuration helm was given; "" the caller's own
	}{
		{"a lock and no configuration: the lock's two http(s) repositories, sorted, under helm's own names",
			lockAB, "", "", []string{"build", "CHART"},
			[]string{"repo list", "dependency build CHART"}, "repositories:\n" + entries("", ab...)},
		{"a configuration with another repository: the entries go first in its sequence",
			lockAB, "NAME \tURL\nother\thttps://other.example.org\n", callerOther, []string{"build", "--skip-refresh", "CHART"},
			[]string{"repo list", "env HELM_REPOSITORY_CONFIG", "dependency build --skip-refresh CHART"},
			"apiVersion: \"\"\ngenerated: \"0001-01-01T00:00:00Z\"\nrepositories:\n" + entries("", ab...) + "- caFile: \"\"\n  name: other\n  url: https://other.example.org\n"},
		{"a configuration whose items are indented: the entries are indented as they are",
			lockAB, "NAME\tURL\nother\thttps://other.example.org\n", "# mine\nrepositories: # the list\n\n  - name: other\n    url: https://other.example.org\n", []string{"build", "CHART"},
			[]string{"repo list", "env HELM_REPOSITORY_CONFIG", "dependency build CHART"},
			"# mine\nrepositories: # the list\n\n" + entries("  ", ab...) + "  - name: other\n    url: https://other.example.org\n"},
		{"a configuration that defines one URL (with a slash after it) under its own name: only the other is added",
			lockAB, "NAME\tURL\nmine\t" + repoA + "/\n", "repositories:\n- name: mine\n  url: " + repoA + "/\n", []string{"build", "CHART"},
			[]string{"repo list", "env HELM_REPOSITORY_CONFIG", "dependency build CHART"},
			"repositories:\n" + entries("", managerName(repoB), repoB) + "- name: mine\n  url: " + repoA + "/\n"},
		{"a configuration that defines both URLs: it is used as it is",
			lockAB, "NAME\tURL\nmine\t" + repoA + "\ntheirs\t" + repoB + "\n", "repositories:\n- name: mine\n  url: " + repoA + "\n- name: theirs\n  url: " + repoB + "\n", []string{"build", "CHART"},
			[]string{"repo list", "dependency build CHART"}, ""},
		{"a configuration that has helm's name for another URL: the name gets -0, no entry of the caller is shadowed",
			"dependencies:\n- name: b\n  repository: " + repoB + "\n  version: 2.0.0\n", "NAME\tURL\n" + managerName(repoB) + "\thttps://elsewhere.example.org\n",
			"repositories:\n- name: " + managerName(repoB) + "\n  url: https://elsewhere.example.org\n", []string{"build", "CHART"},
			[]string{"repo list", "env HELM_REPOSITORY_CONFIG", "dependency build CHART"},
			"repositories:\n" + entries("", managerName(repoB)+"-0", repoB) + "- name: " + managerName(repoB) + "\n  url: https://elsewhere.example.org\n"},
		{"a configuration that is not a block sequence: it is used as it is",
			lockAB, "NAME\tURL\nother\thttps://other.example.org\n", "repositories: [{name: other, url: \"https://other.example.org\"}]\n", []string{"build", "CHART"},
			[]string{"repo list", "env HELM_REPOSITORY_CONFIG", "dependency build CHART"}, ""},
		{"a lock of file:// and oci:// dependencies only: nothing is asked",
			"dependencies:\n- name: lib\n  repository: file://../lib\n  version: 0.1.0\n- name: o\n  repository: oci://ghcr.io/example/charts\n  version: 3.0.0\n", "", "", []string{"build", "CHART"},
			[]string{"dependency build CHART"}, ""},
		{"no lock: nothing is asked (helm fetches by URL itself)",
			"", "", "", []string{"build", "CHART"}, []string{"dependency build CHART"}, ""},
		{"an update: nothing is asked",
			lockAB, "", "", []string{"update", "CHART"}, []string{"dependency update CHART"}, ""},
		{"a caller that names its own --repository-config: nothing is asked",
			lockAB, "", "", []string{"build", "CHART", "--repository-config", "x.yaml"}, []string{"dependency build CHART --repository-config x.yaml"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := lockStandIn(t)
			h := newHome(t)
			chart := filepath.Join(t.TempDir(), "chart")
			files := map[string]string{filepath.Join(chart, "Chart.yaml"): "apiVersion: v2\nname: c\nversion: 0.1.0\n"}
			if c.lock != "" {
				files[filepath.Join(chart, "Chart.lock")] = c.lock
			}
			if c.list != "" {
				files[filepath.Join(dir, "list")] = c.list
			}
			for p, body := range files {
				if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var caller []byte
			if c.caller != "" {
				caller = h.writeConfig(t, c.caller)
			}
			args := make([]string, len(c.args))
			for i, a := range c.args {
				args[i] = strings.ReplaceAll(a, "CHART", chart)
			}
			out, errs, code, calls := runScript(t, dir, filepath.Join(dir, "calls"), h.env, args...)
			want := strings.ReplaceAll(strings.Join(c.calls, "\n"), "CHART", chart)
			if code != 0 || calls != want {
				t.Fatalf("exit %d, calls\n%s\nwant 0 and\n%s\n%s%s", code, calls, want, out, errs)
			}
			path := strings.TrimSpace(readFile(t, filepath.Join(dir, "seen-path")))
			seen := readFile(t, filepath.Join(dir, "seen"))
			if c.seen == "" {
				if path != h.config {
					t.Errorf("helm was given the configuration %q, want the caller's own %q", path, h.config)
				}
			} else {
				if path == h.config || !strings.HasPrefix(path, h.tmp+string(filepath.Separator)) {
					t.Errorf("helm was given the configuration %q, want a temporary one under %s", path, h.tmp)
				}
				if seen != c.seen {
					t.Errorf("helm was given\n%s\nwant\n%s", seen, c.seen)
				}
			}
			h.left(t, "after the run", caller)
		})
	}
}

// The temporary configuration goes when helm fails and when the script gets SIGTERM, and
// the caller's file stays as it was.
func TestScriptRemovesItsConfigurationOnFailureAndOnSIGTERM(t *testing.T) {
	setup := func(t *testing.T) (string, home, string, []byte) {
		dir := lockStandIn(t)
		h := newHome(t)
		chart := write(t, map[string]string{"chart/Chart.yaml": "apiVersion: v2\nname: c\nversion: 0.1.0\n", "chart/Chart.lock": lockAB})
		if err := os.WriteFile(filepath.Join(dir, "list"), []byte("NAME\tURL\nother\thttps://other.example.org\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir, h, filepath.Join(chart, "chart"), h.writeConfig(t, callerOther)
	}
	t.Run("failure", func(t *testing.T) {
		dir, h, chart, caller := setup(t)
		if err := os.WriteFile(filepath.Join(dir, "fail"), []byte("Error: chart \"a\" version \"1.0.0\" not found in "+repoA+" repository\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, errs, code, _ := runScript(t, dir, filepath.Join(dir, "calls"), h.env, "build", chart)
		if code != 1 || !strings.Contains(errs, "not retried") {
			t.Fatalf("exit %d, want 1 not retried\n%s", code, errs)
		}
		if !strings.HasPrefix(readFile(t, filepath.Join(dir, "seen-path")), h.tmp) {
			t.Fatalf("helm was not given a temporary configuration")
		}
		h.left(t, "after a failure", caller)
	})
	t.Run("SIGTERM", func(t *testing.T) {
		dir, h, chart, caller := setup(t)
		if err := os.WriteFile(filepath.Join(dir, "hold"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := scriptCmd(t, dir, h.env, "build", chart)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		for i := 0; ; i++ {
			if _, err := os.Stat(filepath.Join(dir, "held")); err == nil {
				break
			}
			if i == 300 {
				_ = cmd.Process.Kill()
				t.Fatal("the stand-in was not called within 30s")
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, "hold")); err != nil {
			t.Fatal(err)
		}
		err := cmd.Wait()
		if cmd.ProcessState.ExitCode() != 143 {
			t.Fatalf("exit %d (%v), want 143 after SIGTERM", cmd.ProcessState.ExitCode(), err)
		}
		h.left(t, "after SIGTERM", caller)
	})
}

// chartRepo serves a chart repository on 127.0.0.1 that holds dep 0.1.0 (and an empty
// one under /other/), and counts the requests of each path. When gone is set it answers
// 404 to all; with auth it answers 401 without that user:password; see holdArchive.
type chartRepo struct {
	srv           *httptest.Server
	mu            sync.Mutex
	hits          map[string]int
	gone          atomic.Bool
	auth          string
	held, release chan struct{}
}

// holdArchive makes the next archive request close held and wait until release is closed.
func (r *chartRepo) holdArchive() (held, release chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held, r.release = make(chan struct{}), make(chan struct{})
	return r.held, r.release
}

func realHelm(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("no helm on PATH:", err)
	}
}

func runHelm(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("helm", args...) // #nosec G204 -- helm with the test's own arguments
	cmd.Env = append(os.Environ(), "KUBECONFIG="+filepath.Join(t.TempDir(), "no-kubeconfig"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("helm %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func newChartRepo(t *testing.T, auth string) *chartRepo {
	t.Helper()
	served := t.TempDir()
	r := &chartRepo{hits: map[string]int{}, auth: auth}
	files := http.FileServer(http.Dir(served))
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		var wait chan struct{}
		r.mu.Lock()
		r.hits[q.URL.Path]++
		if r.held != nil && strings.HasSuffix(q.URL.Path, ".tgz") {
			close(r.held)
			r.held, wait = nil, r.release
		}
		r.mu.Unlock()
		if wait != nil {
			<-wait
		}
		if r.gone.Load() {
			http.NotFound(w, q)
			return
		}
		if u, p, ok := q.BasicAuth(); r.auth != "" && (!ok || u+":"+p != r.auth) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		files.ServeHTTP(w, q)
	}))
	t.Cleanup(r.srv.Close)
	src := write(t, map[string]string{
		"dep/Chart.yaml":          "apiVersion: v2\nname: dep\nversion: 0.1.0\n",
		"dep/templates/cm.yaml":   "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: dep\n",
		"served/other/index.yaml": "apiVersion: v1\nentries: {}\n",
	})
	if err := os.Rename(filepath.Join(src, "served", "other"), filepath.Join(served, "other")); err != nil {
		t.Fatal(err)
	}
	runHelm(t, "package", filepath.Join(src, "dep"), "--destination", served)
	runHelm(t, "repo", "index", served, "--url", r.srv.URL)
	return r
}

func (r *chartRepo) count(path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hits[path]
}

// newChart lays out a chart that depends on dep 0.1.0 of url, and returns its folder.
func newChart(t *testing.T, url string) string {
	t.Helper()
	root := write(t, map[string]string{
		"chart/Chart.yaml": "apiVersion: v2\nname: app\nversion: 0.1.0\ndependencies:\n  - name: dep\n    version: 0.1.0\n    repository: \"" + url + "\"\n",
	})
	return filepath.Join(root, "chart")
}

// build runs the script with the helm on PATH and wants exit 0.
func (h home) build(t *testing.T, when string, args ...string) {
	t.Helper()
	out, errs, code, _ := runScript(t, t.TempDir(), filepath.Join(t.TempDir(), "none"), h.env, args...)
	if code != 0 {
		t.Fatalf("%s: exit %d, want 0\n%s%s", when, code, out, errs)
	}
}

// (a) Two builds in one tree with an empty configuration both pass (on main the second
// failed: "no repository definition"). The first, without a lock, fetches the index twice
// (helm refreshes it, then looks the archive up by URL again: v3.16.3 and v3.18.4) and the
// archive. The second fetches what helm fetches for any repository it is given: the index
// once (its refresh) and the archive (a Helm 3 build fetches every archive of the lock
// again, also of a defined repository). With --skip-refresh it reads the index the first
// build cached under the same name and fetches only the archive.
func TestRealHelmBuildsASecondTimeInOneTreeWithNoRepositoryDefined(t *testing.T) {
	realHelm(t)
	r := newChartRepo(t, "")
	h := newHome(t)
	chart := newChart(t, r.srv.URL)
	h.build(t, "the first build", "build", chart)
	if _, err := os.Stat(filepath.Join(chart, "Chart.lock")); err != nil {
		t.Fatalf("the first build wrote no Chart.lock: %v", err)
	}
	i1, a1 := r.count("/index.yaml"), r.count("/dep-0.1.0.tgz")
	if a1 != 1 || i1 < 1 {
		t.Fatalf("the first build fetched the index %d times and the archive %d, want at least 1 and 1", i1, a1)
	}
	t.Logf("the first build fetched the index %d times and the archive %d", i1, a1)
	h.build(t, "the second build", "build", chart)
	if i, a := r.count("/index.yaml"), r.count("/dep-0.1.0.tgz"); i != i1+1 || a != 2 {
		t.Errorf("the second build fetched the index %d times and the archive %d, want 1 (helm's refresh) and 1", i-i1, a-a1)
	}
	h.build(t, "a third build with --skip-refresh", "build", "--skip-refresh", chart)
	if i, a := r.count("/index.yaml"), r.count("/dep-0.1.0.tgz"); i != i1+1 || a != 3 {
		t.Errorf("the build with --skip-refresh fetched the index %d times and the archive %d, want 0 (the first build cached it) and 1", i-i1-1, a-2)
	}
	if _, err := os.Stat(filepath.Join(chart, "charts", "dep-0.1.0.tgz")); err != nil {
		t.Error(err)
	}
	h.left(t, "after the builds", nil)
}

// (b) A tree that commits its Chart.lock (a fresh checkout: no charts/, an empty cache and
// configuration) builds from the lock: the lock stays as committed.
func TestRealHelmBuildsFromACommittedLockWithNoRepositoryDefined(t *testing.T) {
	realHelm(t)
	r := newChartRepo(t, "")
	first := newChart(t, r.srv.URL)
	newHome(t).build(t, "the build that writes the lock", "build", first)
	lock := readFile(t, filepath.Join(first, "Chart.lock"))
	chart := newChart(t, r.srv.URL)
	if err := os.WriteFile(filepath.Join(chart, "Chart.lock"), []byte(lock), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHome(t)
	h.build(t, "the build of the fresh checkout", "build", chart)
	if _, err := os.Stat(filepath.Join(chart, "charts", "dep-0.1.0.tgz")); err != nil {
		t.Error(err)
	}
	if got := readFile(t, filepath.Join(chart, "Chart.lock")); got != lock {
		t.Errorf("the lock changed (an update ran, not a build from the lock):\n%s\nwant\n%s", got, lock)
	}
	h.left(t, "after the build", nil)
}

// (c) The caller's repositories.yaml (here with a repository of its own) is byte-identical
// after a build from the lock that passes, one that fails, and one that gets SIGTERM, and
// no temporary file is left. The caller's repository is in what helm was given: its
// index is refreshed with the build.
func TestRealHelmLeavesTheCallersConfigurationAsItWas(t *testing.T) {
	realHelm(t)
	r := newChartRepo(t, "")
	h := newHome(t)
	caller := h.writeConfig(t, "apiVersion: \"\"\ngenerated: \"0001-01-01T00:00:00Z\"\nrepositories:\n- name: mine\n  url: "+r.srv.URL+"/other\n")
	chart := newChart(t, r.srv.URL)
	h.build(t, "the first build", "build", chart)
	before := r.count("/other/index.yaml")
	h.build(t, "the build from the lock", "build", chart)
	if r.count("/other/index.yaml") != before+1 {
		t.Errorf("the caller's own repository was not refreshed with the build from the lock: it was not in the configuration helm was given")
	}
	h.left(t, "after a build that passed", caller)

	r.gone.Store(true)
	if _, errs, code, _ := runScript(t, t.TempDir(), filepath.Join(t.TempDir(), "none"), h.env, "build", chart); code == 0 {
		t.Fatalf("a build against a repository that answers 404 passed\n%s", errs)
	}
	h.left(t, "after a build that failed", caller)

	r.gone.Store(false)
	held, release := r.holdArchive()
	cmd := scriptCmd(t, t.TempDir(), h.env, "build", chart)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-held:
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		close(release)
		t.Fatal("helm did not ask for the archive within 60s")
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	close(release)
	err := cmd.Wait()
	if cmd.ProcessState.ExitCode() != 143 {
		t.Fatalf("exit %d (%v), want 143 after SIGTERM", cmd.ProcessState.ExitCode(), err)
	}
	h.left(t, "after SIGTERM", caller)
}

// (d) A caller's configuration that defines the repository under its own name, here with
// the user and password the repository asks for, is used as it is: both builds pass and
// the cache holds no index under helm's own name.
func TestRealHelmUsesTheCallersOwnDefinition(t *testing.T) {
	realHelm(t)
	r := newChartRepo(t, "reader:test-only")
	h := newHome(t)
	caller := h.writeConfig(t, "apiVersion: \"\"\ngenerated: \"0001-01-01T00:00:00Z\"\nrepositories:\n- name: mine\n  url: "+r.srv.URL+"\n  username: reader\n  password: test-only\n")
	chart := newChart(t, r.srv.URL)
	h.build(t, "the first build", "build", chart)
	h.build(t, "the build from the lock", "build", chart)
	es, err := os.ReadDir(h.cache)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if strings.HasPrefix(e.Name(), "helm-manager-") {
			t.Errorf("the cache holds %s: a repository the caller defines was defined again", e.Name())
		}
	}
	h.left(t, "after the builds", caller)
}

// (e) A repository that answers 404 is returned at once, its URL in the message.
func TestRealHelmReturnsARepositoryThatAnswers404AtOnce(t *testing.T) {
	realHelm(t)
	r := newChartRepo(t, "")
	h := newHome(t)
	chart := newChart(t, r.srv.URL)
	h.build(t, "the first build", "build", chart)
	r.gone.Store(true)
	_, errs, code, _ := runScript(t, t.TempDir(), filepath.Join(t.TempDir(), "none"), h.env, "build", chart)
	if code == 0 || !strings.Contains(errs, "refused a download with a 4xx status: not retried") || strings.Contains(errs, "attempt 2") {
		t.Errorf("exit %d, want a failure not retried\n%s", code, errs)
	}
	if !strings.Contains(errs, r.srv.URL) {
		t.Errorf("stderr does not name %s:\n%s", r.srv.URL, errs)
	}
	h.left(t, "after the build", nil)
}

// (f) An update works as before: twice in one tree with an empty configuration.
func TestRealHelmUpdatesAsBefore(t *testing.T) {
	realHelm(t)
	r := newChartRepo(t, "")
	h := newHome(t)
	chart := newChart(t, r.srv.URL)
	h.build(t, "the first update", "update", chart)
	h.build(t, "the second update", "update", chart)
	if _, err := os.Stat(filepath.Join(chart, "charts", "dep-0.1.0.tgz")); err != nil {
		t.Error(err)
	}
	h.left(t, "after the updates", nil)
}

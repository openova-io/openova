package main

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The two stand-ins for the registry logins; neither is a token of anything.
const (
	standInRead  = "stand-in-that-reads"
	standInWrite = "stand-in-that-publishes"
)

// standInGitHub answers with the rights of each stand-in, as GitHub does for a token (classic).
func standInGitHub(t *testing.T) string {
	t.Helper()
	loginsPause = 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") {
		case standInRead:
			w.Header().Set("X-OAuth-Scopes", readScope)
		case standInWrite:
			w.Header().Set("X-OAuth-Scopes", "read:packages, write:packages")
		case "of-another-kind":
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func dockerLogin(token string) string {
	return `{"auths":{"ghcr.io":{"auth":"` + base64.StdEncoding.EncodeToString([]byte("u:"+token)) + `"}}}`
}

// The machine's check with each of the two logins, in every place a round can reach.
func TestLoginsOfARound(t *testing.T) {
	api := standInGitHub(t)
	const docker, helm, cache = "root/.docker/config.json", "root/.config/helm/registry/config.json", "etc/regcache/ghcr.yml"
	for _, c := range []struct {
		name  string
		files map[string]string
		want  string // empty: green
	}{
		{"the login that reads, everywhere", map[string]string{docker: dockerLogin(standInRead), helm: dockerLogin(standInRead), cache: "  password: \"" + standInRead + "\"\n"}, ""},
		{"another registry's login is not judged", map[string]string{docker: strings.ReplaceAll(dockerLogin("x"), "ghcr.io", "registry.invalid")}, ""},
		{"the login that publishes is given to the rounds", map[string]string{"etc/" + readLogin: standInWrite + "\n"}, `not "read:packages" alone`},
		{"a login whose rights GitHub does not name", map[string]string{"etc/" + readLogin: "of-another-kind"}, `its rights are ""`},
		{"a login GitHub refuses", map[string]string{"etc/" + readLogin: "ended"}, "401"},
		{"no login", map[string]string{"etc/" + readLogin: " \n"}, "is missing"},
		{"the login that publishes lies here", map[string]string{"etc/ghcr-push.token": standInWrite}, "ghcr-push.token is here"},
		{"... under the name it had", map[string]string{"etc/ghcr-pull.token": standInWrite}, "ghcr-pull.token is here"},
		{"the robot's login lies here", map[string]string{"etc/bastion-harbor-robot.token": "x"}, "robot.token is here"},
		{"docker is logged in with it", map[string]string{docker: dockerLogin(standInWrite)}, "run registry-login.sh"},
		{"helm is logged in with it", map[string]string{helm: dockerLogin(standInWrite)}, "run registry-login.sh"},
		{"docker's login cannot be read", map[string]string{docker: "{"}, "run registry-login.sh"},
		{"the cache is logged in with it", map[string]string{cache: "  password: \"" + standInWrite + "\"\n"}, "run regcache.sh"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			put(t, filepath.Join(dir, "etc", readLogin), standInRead+"\n", 0o600)
			for f, text := range c.files {
				put(t, filepath.Join(dir, f), text, 0o600)
			}
			var out, errOut bytes.Buffer
			rc := runLogins([]string{"-etc", filepath.Join(dir, "etc"), "-home", filepath.Join(dir, "root"), "-api", api}, &out, &errOut)
			said := out.String() + errOut.String()
			if (rc == 0) != (c.want == "") || !strings.Contains(said, c.want) {
				t.Errorf("exit %d, %q; want %q", rc, said, c.want)
			}
			if strings.Contains(said, "stand-in-that") {
				t.Errorf("the check prints a login: %q", said)
			}
		})
	}
}

// What run-workflow.sh hands act, for every workflow that job-secrets.txt gives a secret, on a machine
// with stand-in files: a pull request's job holds the login that reads, and the login that publishes
// neither by name nor by path nor by value; where that login lies, the workflow is handed nothing.
func TestAPullRequestsJobHoldsNoLoginThatPublishes(t *testing.T) {
	api, dir := standInGitHub(t), t.TempDir()
	etc, root := filepath.Join(dir, "etc"), filepath.Join(dir, "root")
	real := filepath.Join(dir, "ownci-real")
	build := exec.Command("go", "build", "-o", real, ".") // #nosec G204 -- this package
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	put(t, filepath.Join(dir, "bin", "ownci"), "#!/bin/sh\n[ \"$1\" != logins ] || exec "+real+" logins -etc "+etc+" -home "+root+" -api "+api+"\nexec "+real+" \"$@\"\n", 0o700)
	here := func(text string) string {
		return strings.NewReplacer("/etc/ownci", etc, "/root/", root+"/").Replace(text)
	}
	for _, list := range []string{"job-secrets.txt", "push-secrets.txt"} {
		put(t, filepath.Join(dir, "src", list), here(slurp(t, "../"+list)), 0o600)
	}
	put(t, filepath.Join(etc, readLogin), standInRead, 0o600)
	put(t, filepath.Join(etc, "partner-redact.regex"), "x", 0o600)
	put(t, filepath.Join(root, ".config/ownci/token"), "statuses", 0o600)
	put(t, filepath.Join(dir, "run", "event.json"), "{}", 0o600)

	script := "set -eu\nrun=" + dir + "/run here=" + dir + "/src\n" +
		here(part(t, slurp(t, "../run-workflow.sh"), `if [ "$EVENT" = pull_request ] && [ "$PR" != 0 ]`, "# The variables of this workflow")) +
		"\necho \"handed $secret_flags $leak_pairs\"\nenv\n"
	play := func(wf, event, pr, mode, turn string) (string, int) {
		return runScript(script, filepath.Join(dir, "bin"), "wf="+wf, "EVENT="+event, "PR="+pr, "mode="+mode, "OWNCI_TURN="+turn)
	}

	readers := 0
	for _, l := range readSecretsList(t, "job-secrets.txt") {
		out, code := play(l.workflow, "pull_request", "1", "light", "1")
		if code != 0 || !strings.Contains(out, "handed  -s ") {
			t.Fatalf("%s: exit %d\n%s", l.workflow, code, out)
		}
		if strings.Contains(out, standInRead) {
			readers++
		}
		for _, bad := range append([]string{standInWrite, "OWNCI_REGISTRY_TOKEN", "RELEASE_"}, writeLogins...) {
			if strings.Contains(out, bad) {
				t.Errorf("a pull request's %s is handed %s", l.workflow, bad)
			}
		}
	}
	if readers == 0 {
		t.Error("no pull request's workflow is handed the login that reads")
	}

	// The releasing machine: a push has its login, a round is sent away, main's own code runs.
	put(t, filepath.Join(etc, "ghcr-push.token"), standInWrite, 0o600)
	if out, code := play("any.yaml", "push", "0", "light", ""); code != 0 || !strings.Contains(out, "OWNCI_REGISTRY_TOKEN="+standInWrite) {
		t.Errorf("a push: exit %d, without the login that publishes\n%s", code, out)
	}
	if out, code := play("chart-tests-pr.yaml", "pull_request", "0", "light", ""); code != 0 || strings.Contains(out, standInWrite) {
		t.Errorf("main's own code: exit %d\n%s", code, out)
	}
	for _, c := range []struct {
		mode, turn string
		want       int
	}{{"light", "1", 78}, {"light", "", 2}, {"host", "", 77}} {
		if out, code := play("chart-tests-pr.yaml", "pull_request", "1", c.mode, c.turn); code != c.want || strings.Contains(out, "handed") {
			t.Errorf("a round where the login that publishes lies (%s, turn %q): exit %d, want %d\n%s", c.mode, c.turn, code, c.want, out)
		}
	}
}

// The folders and files of the machine that a job container is given, and the files a worker is given.
func TestNoLoginIsMountedOrCopied(t *testing.T) {
	allowed := map[string]string{
		"$run/dispatch":       "what a release workflow's dispatch step leaves for the runner",
		"/usr/local/bin/tofu": "the stored OpenTofu, read only",
		"$GO_CACHE/build":     "what earlier runs of the same pull request compiled (go-cache.sh): written by its jobs, never by the machine",
		"$GO_CACHE/mod":       "the modules they downloaded, in the same folder",
	}
	mounts := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?:-v|--volume|--mount)[ =]+([^ ":]+):`).FindAllStringSubmatch(slurp(t, "../run-workflow.sh"), -1) {
		mounts[m[1]] = true
	}
	for m := range mounts {
		if allowed[m] == "" {
			t.Errorf("run-workflow.sh mounts %s into the jobs: no reason is written here why it holds no login", m)
		}
	}
	for m, why := range allowed {
		if !mounts[m] {
			t.Errorf("run-workflow.sh no longer mounts %s (%s): take its line out", m, why)
		}
	}
	// The two folders of Go's caches are the pull request's own or the run's own, and nothing else.
	for _, text := range []string{slurp(t, "../run-workflow.sh"), slurp(t, "../go-cache.sh")} {
		for _, m := range regexp.MustCompile(`\bGO_CACHE=("[^"]*"|\S*)`).FindAllStringSubmatch(text, -1) {
			if m[1] != `""` && m[1] != `"$JOB/go"` && m[1] != `"$c"` {
				t.Errorf("GO_CACHE is set to %s, not to a folder of the pull request or of the run", m[1])
			}
		}
	}
	if !strings.Contains(slurp(t, "../go-cache.sh"), `c="$go_cache_dir/pr-$PR"`) {
		t.Error("go-cache.sh does not give each pull request a folder of its own")
	}
	copied := part(t, slurp(t, "../worker-files.sh"), "for f in ", "for f in ")
	for _, name := range writeLogins {
		if strings.Contains(copied, name) {
			t.Errorf("worker-files.sh copies %s to a machine that runs rounds", name)
		}
	}
	for _, f := range []string{"registry-login.sh", "regcache.sh"} {
		if text := slurp(t, "../"+f); !strings.Contains(text, readLogin) || strings.Contains(text, "ghcr-push") || strings.Contains(text, "ghcr-pull") {
			t.Errorf("%s does not log the machine in with %s alone", f, readLogin)
		}
	}
}

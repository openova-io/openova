package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// restoreGitRepo makes a repository of two commits and its bundle, as
// `git bundle create --all` writes it. It returns the bundle, the head and the
// first commit.
func restoreGitRepo(t *testing.T) (bundle []byte, head, first string) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) string {
		cmd := exec.Command("git")
		cmd.Args = append(append(cmd.Args, "-C", dir, "-c", "user.name=drill", "-c", "user.email=drill@example.test", "-c", "init.defaultBranch=main"), args...)
		cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "one")
	first = git("rev-parse", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "two")
	head = git("rev-parse", "HEAD")
	git("bundle", "create", "-q", filepath.Join(dir, "b.bundle"), "--all")
	bundle, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "b.bundle")))
	if err != nil {
		t.Fatal(err)
	}
	return bundle, head, first
}

const restoreCronJob = `{"items": [{"metadata": {"name": "bp-gitea-git-bundle", "namespace": "gitea"},
  "spec": {"schedule": "*/15 * * * *", "jobTemplate": {"spec": {"template": {"spec": {
    "containers": [{"name": "bundle", "image": "harbor.openova.io/proxy-dockerhub/gitea/gitea:1.22.3-rootless",
      "env": [{"name": "GITEA_URL", "value": "http://gitea-http.gitea.svc.cluster.local:3000"}, {"name": "BUCKET", "value": "bkt"},
        {"name": "ENDPOINT", "value": "https://obs.example.test"}, {"name": "KEEP", "value": "10"}]}],
    "volumes": [{"name": "gitea-admin", "secret": {"secretName": "gitea-admin-secret"}},
      {"name": "object-storage", "secret": {"secretName": "object-storage"}}, {"name": "tmp", "emptyDir": {}}]}}}}}}]}`

// gitDrillFake answers kubectl for check FND-G18: region-b runs the bundle
// CronJob. Its create of the drill Pod runs the real drill script, with the
// files of the copied Secret, against the fake bucket and the git of the host.
type gitDrillFake struct {
	t                *testing.T
	bucket           *fakeBucket
	cronJobs         string // the CronJobs of region-b
	created, deleted []string
	secret           kube.Object
	logs             []byte
	exit             int
}

func (f *gitDrillFake) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	switch {
	case line == "-n gitea get cronjobs -l catalyst.openova.io/component=git-bundle -o json":
		if r.ID == "region-b" {
			return []byte(f.cronJobs), nil
		}
		return []byte(`{"items": []}`), nil
	case r.ID != "region-b":
		return nil, errors.New("unexpected kubectl in " + r.ID + ": " + line)
	case line == "-n gitea get secret object-storage -o json":
		return []byte(restoreSecretJSON()), nil
	case len(args) == 3 && args[0] == "create" && args[1] == "namespace":
		f.created = append(f.created, args[2])
		return nil, nil
	case len(args) > 2 && args[0] == "delete" && args[1] == "namespace":
		f.deleted = append(f.deleted, args[2])
		return nil, nil
	case len(args) < 3 || args[0] != "-n":
		return nil, errors.New("unexpected kubectl " + line)
	}
	ns, rest := args[1], strings.Join(args[2:], " ")
	switch rest {
	case "create -f -":
		var o kube.Object
		body, _ := io.ReadAll(stdin)
		if err := json.Unmarshal(body, &o); err != nil || o.Namespace() != ns {
			f.t.Fatalf("create -f - got an object outside its namespace %s: %s", ns, body)
		}
		if o.Str("kind") == "Secret" {
			f.secret = o
			return nil, nil
		}
		f.runPod(o, body)
		return nil, nil
	case "get pod " + restoreGitPod + " -o json":
		phase := "Succeeded"
		if f.exit != 0 {
			phase = "Failed"
		}
		return []byte(fmt.Sprintf(`{"status": {"phase": %q, "containerStatuses": [{"name": "drill", "state": {"terminated": {"exitCode": %d}}}]}}`, phase, f.exit)), nil
	case "logs " + restoreGitPod + " -c drill":
		return f.logs, nil
	}
	return nil, errors.New("unexpected kubectl " + line)
}

// runPod checks the drill Pod and runs its script with the copied Secret.
func (f *gitDrillFake) runPod(p kube.Object, body []byte) {
	containers := p.Objects("spec", "containers")
	if p.Str("kind") != "Pod" || len(containers) != 1 || containers[0].Str("image") != "harbor.openova.io/proxy-dockerhub/gitea/gitea:1.22.3-rootless" ||
		containers[0].Int("securityContext", "runAsUser") != 1000 {
		f.t.Fatalf("the drill Pod does not run one container with the CronJob's image as user 1000: %s", body)
	}
	if strings.Contains(string(body), restoreFixtureSecret) {
		f.t.Errorf("the drill Pod carries the secret key: %s", body)
	}
	if vols := p.Objects("spec", "volumes"); len(vols) == 0 || vols[0].Str("secret", "secretName") != restoreBucketSecret {
		f.t.Errorf("the drill Pod does not mount the copied Secret %s: %s", restoreBucketSecret, body)
	}
	store, work := f.t.TempDir(), f.t.TempDir()
	data, _ := f.secret.Get("data").(map[string]any)
	for k, v := range data {
		s, _ := v.(string)
		value, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			f.t.Fatal(err)
		}
		hostFile(f.t, store, k, 0o600, value)
	}
	env := []string{}
	for _, e := range containers[0].Objects("env") {
		env = append(env, e.Str("name")+"="+e.Str("value"))
	}
	env = append(env, "HOME="+work, "GIT_CONFIG_NOSYSTEM=1")
	command, _ := containers[0].Get("command").([]any)
	f.logs, f.exit = runDrillScript(f.t, f.bucket, command, map[string]string{"/etc/object-storage": store, "/tmp": work}, env...)
	if _, err := os.Stat(filepath.Join(work, "scratch.git")); f.exit == 0 && !errors.Is(err, os.ErrNotExist) {
		f.t.Errorf("the scratch repository is still there after the drill: %v", err)
	}
}

// gitDrill is one scenario of FND-G18: the listing has two pages, and the
// newest bundle, of repository openova/fleet, is on the second.
type gitDrill struct {
	fake        *gitDrillFake
	head, first string
	newest      string // the key of the newest bundle
}

func newGitDrill(t *testing.T) *gitDrill {
	bundle, head, first := restoreGitRepo(t)
	b := newFakeBucket(t)
	d := &gitDrill{head: head, first: first, newest: "git/openova/fleet/" + head + ".bundle",
		fake: &gitDrillFake{t: t, bucket: b, cronJobs: restoreCronJob}}
	older := "git/acme/site/" + first + ".bundle"
	b.serve("https://obs.example.test/bkt/?list-type=2&prefix=git%2F", s3Listing(true,
		[2]string{older, "2026-11-30T11:00:00.000Z"}, [2]string{"git/acme/site/README", "2026-11-30T11:59:00.000Z"}))
	b.serve("https://obs.example.test/bkt/?list-type=2&prefix=git%2F&start-after="+strings.ReplaceAll("git/acme/site/README", "/", "%2F"), s3Listing(false,
		[2]string{"git/openova/fleet/" + first + ".bundle", "2026-11-30T11:30:00.000Z"}, [2]string{d.newest, "2026-11-30T11:45:00.000Z"}))
	b.serve("https://obs.example.test/bkt/"+d.newest, bundle)
	return d
}

func (d *gitDrill) run(t *testing.T) *runner {
	c := restoreGitCheck{kubectl: d.fake.kubectl, wait: restoreWaits{ready: time.Second, every: time.Millisecond, gone: time.Minute}}
	return runCheck(t, "restore-git", c, &CheckContext{})
}

func TestRestoreGitCheck_ClonesTheNewestBundle(t *testing.T) {
	d := newGitDrill(t)
	r := d.run(t)
	if failed := failedSteps(r); r.run.Checks[0].Status != Pass || len(failed) != 0 || len(r.run.Steps) != 3 {
		t.Fatalf("want PASS in 3 steps, got %+v, %d steps and failed steps %q", r.run.Checks[0], len(r.run.Steps), failed)
	}
	if ev := r.run.Steps[0].Evidence; ev["region"] != "region-b" || ev["secret"] != "object-storage" || ev["endpoint"] != "https://obs.example.test" {
		t.Errorf("evidence %v: want the CronJob of region-b, the first region that runs one", ev)
	}
	ev := r.run.Steps[1].Evidence
	if ev["bundle"] != d.newest || ev["restored_head"] != d.head || ev["commit"] != d.head || ev["commits"] != "2" || ev["bundles"] != 3 {
		t.Errorf("evidence %v: want the bundle %s of the second page restored with head %s and 2 commits, of 3 bundles listed", ev, d.newest, d.head)
	}
	for k, want := range map[string]string{"s3-access-key": restoreFixtureKey, "s3-secret-key": restoreFixtureSecret, "s3-region": "me-east-1"} {
		if got, _ := base64.StdEncoding.DecodeString(d.fake.secret.Str("data", k)); string(got) != want {
			t.Errorf("the copied Secret holds %q under %s, want %q", got, k, want)
		}
	}
	if creds := d.fake.bucket.read("credentials"); strings.Count(creds, `user = "`+restoreFixtureKey+":"+restoreFixtureSecret+`"`) != 3 ||
		strings.Contains(d.fake.bucket.read("argv"), restoreFixtureSecret) {
		t.Errorf("curl did not read the key pair on its standard input for each of 3 requests, or saw it on its command line: %q", creds)
	}
	if len(d.fake.created) != 1 || fmt.Sprint(d.fake.deleted) != fmt.Sprint(d.fake.created) || !strings.HasPrefix(d.fake.created[0], "fnd-g18-") {
		t.Errorf("namespaces created %q, deleted %q: want one fnd-g18-<run>, deleted", d.fake.created, d.fake.deleted)
	}
}

func TestRestoreGitCheck_Fails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(d *gitDrill)
		want    string
		created int
	}{
		{"a bundle whose head is not the commit of its name", func(d *gitDrill) {
			misnamed := "git/openova/fleet/" + d.first + ".bundle"
			d.fake.bucket.serve("https://obs.example.test/bkt/?list-type=2&prefix=git%2F", s3Listing(false, [2]string{misnamed, "2026-11-30T11:50:00.000Z"}))
			bundle, err := os.ReadFile(filepath.Clean(filepath.Join(d.fake.bucket.dir, fakeURLName("https://obs.example.test/bkt/"+d.newest))))
			if err != nil {
				t.Fatal(err)
			}
			d.fake.bucket.serve("https://obs.example.test/bkt/"+misnamed, bundle)
		}, "has the head", 1},
		{"no bundle in the bucket", func(d *gitDrill) {
			d.fake.bucket.serve("https://obs.example.test/bkt/?list-type=2&prefix=git%2F", s3Listing(false, [2]string{"git/acme/site/README", "2026-11-30T11:59:00.000Z"}))
		}, "the drill stopped with error=no-bundle", 1},
		{"a bundle that does not verify", func(d *gitDrill) {
			d.fake.bucket.serve("https://obs.example.test/bkt/"+d.newest, []byte("not a bundle"))
		}, "the drill stopped with error=bundle-verify-failed", 1},
		{"no region runs the bundle CronJob", func(d *gitDrill) { d.fake.cronJobs = `{"items": []}` }, "no repository is bundled, nothing was measured", 0},
		{"a CronJob without its bucket", func(d *gitDrill) {
			d.fake.cronJobs = strings.Replace(restoreCronJob, `{"name": "BUCKET", "value": "bkt"},`, "", 1)
		}, "names no BUCKET", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newGitDrill(t)
			tc.change(d)
			r := d.run(t)
			failed := failedSteps(r)
			if r.run.Checks[0].Status != Fail || len(failed) != 1 || !strings.Contains(failed[0], tc.want) {
				t.Fatalf("want FAIL with %q, got %+v and failed steps %q", tc.want, r.run.Checks[0], failed)
			}
			if len(d.fake.created) != tc.created || fmt.Sprint(d.fake.deleted) != fmt.Sprint(d.fake.created) {
				t.Errorf("namespaces created %q, deleted %q: want %d, each deleted", d.fake.created, d.fake.deleted, tc.created)
			}
		})
	}
	if newest, ok := restoreNewestGit([]string{"2026-11-30T11:00:00.000Z,git/a/b/" + strings.Repeat("a", 40) + ".bundle",
		"2026-11-30T11:00:00.000Z,git/a/c/" + strings.Repeat("b", 40) + ".bundle", "2026-11-30T12:00:00.000Z,git/a/c/notes.txt"}); !ok ||
		newest != "git/a/c/"+strings.Repeat("b", 40)+".bundle" {
		t.Errorf("restoreNewestGit took %q, want the larger key of the two newest bundles and never a key that is no bundle", newest)
	}
	if _, ok := registry[restoreGitID]; !ok || restoreGitID != "FND-G18" {
		t.Errorf("check %s is not registered", restoreGitID)
	}
}

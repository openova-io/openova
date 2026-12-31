package suite

import (
	"bytes"
	"context"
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

// fakeCurl stands in for curl when a test runs a drill script. It serves the
// folder $FAKE_S3: the answer to a URL is the file whose name is the URL with
// every character other than a letter or a digit written as _ (fakeURLName),
// and a URL without one fails as curl -f does on a 404. It appends its
// arguments to $FAKE_S3/argv, its standard input (the curl configuration that
// holds the key pair) to $FAKE_S3/credentials, and the URL to $FAKE_S3/requests.
const fakeCurl = `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_S3/argv"
out= url=
while [ $# -gt 0 ]; do
	case $1 in
	-o) out=$2; shift ;;
	http://*|https://*) url=$1 ;;
	esac
	shift
done
cat >> "$FAKE_S3/credentials"
printf '%s\n' "$url" >> "$FAKE_S3/requests"
name=$(printf '%s' "$url" | tr -c 'A-Za-z0-9' '_')
[ -f "$FAKE_S3/$name" ] || { echo "fake curl: no answer for $url" >&2; exit 22; }
cat "$FAKE_S3/$name" > "$out"
`

// fakeBucket is the folder that fakeCurl serves and the folder that holds it.
type fakeBucket struct {
	t        *testing.T
	dir, bin string
}

func newFakeBucket(t *testing.T) *fakeBucket {
	b := &fakeBucket{t: t, dir: t.TempDir(), bin: t.TempDir()}
	hostFile(t, b.bin, "curl", 0o700, []byte(fakeCurl))
	return b
}

// fakeURLName is the file name under which fakeCurl finds the answer to url.
func fakeURLName(url string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, url)
}

// serve makes fakeCurl answer url with body.
func (b *fakeBucket) serve(url string, body []byte) {
	if err := os.WriteFile(filepath.Join(b.dir, fakeURLName(url)), body, 0o600); err != nil {
		b.t.Fatal(err)
	}
}

// read returns what fakeCurl appended to file name.
func (b *fakeBucket) read(name string) string {
	data, err := os.ReadFile(filepath.Clean(filepath.Join(b.dir, name)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		b.t.Fatal(err)
	}
	return string(data)
}

// s3Listing is a ListObjectsV2 answer with the objects key, last modified.
func s3Listing(truncated bool, objects ...[2]string) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>bkt</Name>`)
	fmt.Fprintf(&b, "\n  <IsTruncated>%t</IsTruncated>", truncated)
	for _, o := range objects {
		fmt.Fprintf(&b, "\n  <Contents>\n    <Key>%s</Key>\n    <LastModified>%s</LastModified>\n    <Size>7</Size>\n  </Contents>", o[0], o[1])
	}
	b.WriteString("\n</ListBucketResult>\n")
	return []byte(b.String())
}

// runDrillScript runs the command of a drill container (sh -c SCRIPT NAME
// ARGUMENTS) with each argument that paths names replaced by its folder, with
// fakeCurl first on PATH and env added. It returns the output and exit code.
func runDrillScript(t *testing.T, b *fakeBucket, command []any, paths map[string]string, env ...string) ([]byte, int) {
	t.Helper()
	args := []string{}
	for _, a := range command {
		s, _ := a.(string)
		if p, ok := paths[s]; ok {
			s = p
		}
		args = append(args, s)
	}
	if len(args) < 3 || args[0] != "sh" || args[1] != "-c" {
		t.Fatalf("the container does not run sh -c SCRIPT: %q", args)
	}
	cmd := exec.Command("sh")
	cmd.Args = append(cmd.Args, args[1:]...)
	// The Pod's working folder is no Git repository: run in an empty folder
	// above which git looks for none, not in the checkout go test runs in.
	cmd.Dir = t.TempDir()
	cmd.Env = append(append(os.Environ(), "PATH="+b.bin+":"+os.Getenv("PATH"), "FAKE_S3="+b.dir,
		"GIT_CEILING_DIRECTORIES="+filepath.Dir(cmd.Dir)), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return out, 0
	case errors.As(err, &exit):
		return out, exit.ExitCode()
	}
	t.Fatalf("the drill script did not run: %v %s", err, stderr.String())
	return nil, 0
}

const (
	restoreFixtureKey    = "AKIDFIXTURE"
	restoreFixtureSecret = "SECRETFIXTURE"
)

// restoreK3sFile is /etc/rancher/k3s/config.yaml.d/etcd-s3.yaml as FND-182 renders it.
func restoreK3sFile(folder string) string {
	return `etcd-snapshot-schedule-cron: "0 */12 * * *"
etcd-snapshot-retention: 5
etcd-s3: true
etcd-s3-endpoint: "obs.example.test"
etcd-s3-region: "me-east-1"
etcd-s3-bucket: "bkt"
etcd-s3-folder: "` + folder + `"
etcd-s3-access-key: "` + restoreFixtureKey + `"
etcd-s3-secret-key: "` + restoreFixtureSecret + `"
`
}

// etcdDrillFake answers kubectl for check FND-G16. Its create of the drill Pod
// runs the real fetch script against the k3s file and the fake bucket.
type etcdDrillFake struct {
	t                *testing.T
	bucket           *fakeBucket
	k3sFile          string   // the k3s file; "" when the node has none
	restoreExit      int      // the exit code of the init container restore
	restored         []string // the keys etcdctl prints
	live             string   // kubectl get namespaces -o json
	created, deleted []string
	logs             map[string][]byte // namespace -> what the fetch printed
	exits            map[string]int    // namespace -> the exit code of the fetch
}

func (f *etcdDrillFake) kubectl(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	switch {
	case line == "get nodes -l node-role.kubernetes.io/control-plane=true -o jsonpath={.items[*].metadata.name}":
		return []byte("cp-b cp-a"), nil
	case line == "get namespaces -o json":
		return []byte(f.live), nil
	case len(args) == 3 && args[0] == "create" && args[1] == "namespace":
		f.created = append(f.created, args[2])
		return nil, nil
	case len(args) > 2 && args[0] == "delete" && args[1] == "namespace":
		f.deleted = append(f.deleted, args[2])
		return nil, nil
	case len(args) < 4 || args[0] != "-n":
		return nil, errors.New("unexpected kubectl " + line)
	}
	ns := args[1]
	switch rest := strings.Join(args[2:], " "); rest {
	case "create -f -":
		f.createPod(ns, stdin)
		return nil, nil
	case "get pod " + restoreEtcdPod + " -o json":
		return []byte(f.podStatus(ns)), nil
	case "logs " + restoreEtcdPod + " -c fetch", "logs " + restoreEtcdPod + " -c fetch --tail=20":
		return f.logs[ns], nil
	case "logs " + restoreEtcdPod + " -c restore --tail=20":
		return []byte("Error: snapshot file integrity check failed.\n"), nil
	case "exec " + restoreEtcdPod + " -c etcd -- etcdctl --endpoints=http://127.0.0.1:2379 get /registry/namespaces/ --prefix --keys-only":
		return []byte(strings.Join(f.restored, "\n\n") + "\n"), nil
	}
	return nil, errors.New("unexpected kubectl " + line)
}

// createPod checks the drill Pod and runs its fetch script.
func (f *etcdDrillFake) createPod(ns string, stdin io.Reader) {
	body, _ := io.ReadAll(stdin)
	var p kube.Object
	if err := json.Unmarshal(body, &p); err != nil || p.Str("kind") != "Pod" || p.Namespace() != ns || p.Str("spec", "nodeName") != "cp-a" {
		f.t.Fatalf("the drill Pod is not a Pod of %s on the first control-plane node cp-a: %s", ns, body)
	}
	if strings.Contains(string(body), restoreFixtureSecret) || strings.Contains(string(body), restoreFixtureKey) {
		f.t.Errorf("the drill Pod carries the key pair: %s", body)
	}
	inits, containers, volumes := p.Objects("spec", "initContainers"), p.Objects("spec", "containers"), p.Objects("spec", "volumes")
	if len(inits) != 2 || inits[0].Str("image") != restoreCurlImage || inits[1].Str("image") != restoreEtcdImage ||
		len(containers) != 1 || containers[0].Str("image") != restoreEtcdImage {
		f.t.Fatalf("the drill Pod does not run fetch, restore and etcd with the pinned images: %s", body)
	}
	if m := inits[0].Objects("volumeMounts"); len(m) == 0 || len(volumes) == 0 || m[0].Str("mountPath") != "/host/k3s" || m[0].Get("readOnly") != true ||
		volumes[0].Str("hostPath", "path") != "/etc/rancher/k3s" {
		f.t.Errorf("the fetch does not mount /etc/rancher/k3s read-only at /host/k3s: %s", body)
	}
	if cmd, _ := containers[0].Get("command").([]any); !strings.Contains(fmt.Sprint(cmd), "--listen-client-urls http://127.0.0.1:2379") {
		f.t.Errorf("the restored etcd does not serve on 127.0.0.1 only: %v", cmd)
	}
	host, work := f.t.TempDir(), f.t.TempDir()
	if f.k3sFile != "" {
		hostFile(f.t, host, "config.yaml.d/etcd-s3.yaml", 0o600, []byte(f.k3sFile))
	}
	command, _ := inits[0].Get("command").([]any)
	out, code := runDrillScript(f.t, f.bucket, command, map[string]string{"/host/k3s": host, "/work": work})
	if f.logs == nil {
		f.logs, f.exits = map[string][]byte{}, map[string]int{}
	}
	f.logs[ns], f.exits[ns] = out, code
	if code == 0 {
		if got, err := os.ReadFile(filepath.Clean(filepath.Join(work, "snapshot.db"))); err != nil || string(got) != "snapshot" {
			f.t.Errorf("the fetch wrote %q to /work/snapshot.db (%v), want the object", got, err)
		}
	}
}

// podStatus is the drill Pod as kubectl prints it after its fetch ran.
func (f *etcdDrillFake) podStatus(ns string) string {
	ended := func(name string, code int) string {
		return fmt.Sprintf(`{"name": %q, "state": {"terminated": {"exitCode": %d}}}`, name, code)
	}
	switch {
	case f.exits[ns] != 0:
		return `{"status": {"phase": "Failed", "initContainerStatuses": [` + ended("fetch", f.exits[ns]) + `, {"name": "restore", "state": {"waiting": {"reason": "PodInitializing"}}}]}}`
	case f.restoreExit != 0:
		return `{"status": {"phase": "Failed", "initContainerStatuses": [` + ended("fetch", 0) + `, ` + ended("restore", f.restoreExit) + `]}}`
	}
	return `{"status": {"phase": "Running", "conditions": [{"type": "Ready", "status": "True"}],
	  "initContainerStatuses": [` + ended("fetch", 0) + `, ` + ended("restore", 0) + `], "containerStatuses": [{"name": "etcd", "state": {"running": {}}}]}}`
}

// restoreNamespaces is kubectl get namespaces -o json with each name created at.
func restoreNamespaces(created map[string]time.Time) string {
	items := []string{}
	for name, at := range created {
		items = append(items, fmt.Sprintf(`{"metadata": {"name": %q, "creationTimestamp": %q}}`, name, at.UTC().Format(time.RFC3339)))
	}
	return `{"items": [` + strings.Join(items, ", ") + `]}`
}

// etcdDrill is one scenario of FND-G16: the newest scheduled snapshot was
// taken at newest, the listing has two pages, and the snapshot is on the second.
type etcdDrill struct {
	fake   *etcdDrillFake
	now    time.Time
	newest string // the key of the newest scheduled snapshot
}

func newEtcdDrill(t *testing.T, folder string, newestAge time.Duration) *etcdDrill {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	newest := now.Add(-newestAge)
	b := newFakeBucket(t)
	key := func(name string, at time.Time) string { return fmt.Sprintf("%s/%s-%d", folder, name, at.Unix()) }
	lm := now.Add(-time.Hour).Format("2006-01-02T15:04:05.000Z")
	first := key("etcd-snapshot-cp-b", newest.Add(-12*time.Hour))
	b.serve("https://obs.example.test/bkt/?list-type=2&prefix="+strings.ReplaceAll(folder, "/", "%2F")+"%2F", s3Listing(true,
		[2]string{key(".metadata/etcd-snapshot-cp-a", now), lm}, // the metadata k3s writes beside a snapshot
		[2]string{key("etcd-snapshot-cp-a", newest.Add(-12*time.Hour)), lm},
		[2]string{first, lm}))
	d := &etcdDrill{now: now, newest: key("etcd-snapshot-cp-c", newest)}
	b.serve("https://obs.example.test/bkt/?list-type=2&prefix="+strings.ReplaceAll(folder, "/", "%2F")+"%2F&start-after="+strings.ReplaceAll(first, "/", "%2F"),
		s3Listing(false, [2]string{d.newest, lm}, [2]string{key("on-demand-cp-a", now.Add(-time.Minute)), lm}))
	b.serve("https://obs.example.test/bkt/"+d.newest, []byte("snapshot"))
	d.fake = &etcdDrillFake{t: t, bucket: b, k3sFile: restoreK3sFile(folder),
		restored: []string{"/registry/namespaces/catalyst", "/registry/namespaces/default", "/registry/namespaces/kube-system", "/registry/namespaces/gone"},
		live: restoreNamespaces(map[string]time.Time{"kube-system": now.Add(-30 * 24 * time.Hour), "default": now.Add(-30 * 24 * time.Hour),
			"catalyst": now.Add(-10 * 24 * time.Hour), "near": newest.Add(-30 * time.Second), "fresh": now.Add(-time.Hour)})}
	return d
}

func (d *etcdDrill) run(t *testing.T) *runner {
	c := restoreEtcdCheck{kubectl: d.fake.kubectl, now: func() time.Time { return d.now }, wait: restoreWaits{ready: time.Second, every: time.Millisecond, gone: time.Minute}}
	return runCheck(t, "restore-etcd", c, &CheckContext{})
}

func TestRestoreEtcdCheck_RestoresTheNewestSnapshotOfEveryRegion(t *testing.T) {
	d := newEtcdDrill(t, "etcd/hw-a", 3*time.Hour)
	r := d.run(t)
	if failed := failedSteps(r); r.run.Checks[0].Status != Pass || len(failed) != 0 {
		t.Fatalf("want PASS, got %+v and failed steps %q", r.run.Checks[0], failed)
	}
	if n := len(r.run.Steps); n != 6 {
		t.Fatalf("%d steps, want restore, compare and delete in each of two regions", n)
	}
	ev := r.run.Steps[0].Evidence
	if ev["snapshot"] != d.newest || ev["node"] != "cp-a" || ev["age_minutes"] != 180 || ev["folder"] != "etcd/hw-a" || ev["objects"] != 5 {
		t.Errorf("evidence %v: want the snapshot %s of the second page, 180 minutes old, fetched on cp-a among 5 objects", ev, d.newest)
	}
	if ev := r.run.Steps[1].Evidence; ev["namespaces_required"] != 3 || ev["namespaces_restored"] != 4 {
		t.Errorf("evidence %v: want 3 namespaces created more than a minute before the snapshot, 4 restored", ev)
	}
	if len(d.fake.created) != 2 || fmt.Sprint(d.fake.deleted) != fmt.Sprint(d.fake.created) || !strings.HasPrefix(d.fake.created[0], "fnd-g16-") {
		t.Errorf("namespaces created %q, deleted %q: want one fnd-g16-<run> per region, each deleted", d.fake.created, d.fake.deleted)
	}
	want := `user = "` + restoreFixtureKey + ":" + restoreFixtureSecret + `"`
	if creds := strings.Split(strings.TrimSpace(d.fake.bucket.read("credentials")), "\n"); len(creds) != 6 || creds[0] != want || creds[5] != want {
		t.Errorf("curl read %q on its standard input, want %q for each of the 3 requests of each region", creds, want)
	}
	if argv := d.fake.bucket.read("argv"); strings.Contains(argv, restoreFixtureSecret) || !strings.Contains(argv, "--aws-sigv4 aws:amz:me-east-1:s3") {
		t.Errorf("the curl command lines hold the secret key or no SigV4 signature of region me-east-1: %s", argv)
	}
}

func TestRestoreEtcdCheck_Fails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		folder string
		age    time.Duration
		change func(d *etcdDrill)
		want   string
	}{
		{"a newest snapshot 24 hours old or more", "etcd/hw-a", 25 * time.Hour, nil, "is 25h0m0s old, 24 hours or more"},
		{"a namespace of the region missing from the restored store", "etcd/hw-a", 3 * time.Hour,
			func(d *etcdDrill) { d.fake.restored = d.fake.restored[1:] }, "1 of the 3 namespaces created before the snapshot"},
		{"no namespace created before the snapshot", "etcd/hw-a", 3 * time.Hour,
			func(d *etcdDrill) {
				d.fake.live = restoreNamespaces(map[string]time.Time{"fresh": d.now.Add(-time.Hour)})
			}, "nothing to compare"},
		{"a node without the k3s file", "etcd/hw-a", 3 * time.Hour,
			func(d *etcdDrill) { d.fake.k3sFile = "" }, "error=no-etcd-s3-file"},
		{"a folder outside etcd/<region>", "backups/hw-a", 3 * time.Hour, nil, `the k3s file names the folder "backups/hw-a"`},
		{"a snapshot that does not restore", "etcd/hw-a", 3 * time.Hour,
			func(d *etcdDrill) { d.fake.restoreExit = 1 }, "restore ended with exit code 1; the log of restore ends: Error: snapshot file integrity check failed."},
		{"a bucket that answers no listing", "etcd/hw-a", 3 * time.Hour,
			func(d *etcdDrill) { d.fake.bucket = newFakeBucket(t) }, "error=list-failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newEtcdDrill(t, tc.folder, tc.age)
			if tc.change != nil {
				tc.change(d)
			}
			r := d.run(t)
			failed := failedSteps(r)
			if r.run.Checks[0].Status != Fail || len(failed) != 2 || !strings.Contains(failed[0], tc.want) {
				t.Fatalf("want FAIL in both regions with %q, got %+v and failed steps %q", tc.want, r.run.Checks[0], failed)
			}
			if len(d.fake.created) != 2 || fmt.Sprint(d.fake.deleted) != fmt.Sprint(d.fake.created) {
				t.Errorf("namespaces created %q, deleted %q: a failed drill deletes its namespace too", d.fake.created, d.fake.deleted)
			}
		})
	}
}

// TestRestoreEtcdCheck_ReadsOldAndNewPlaces: a region whose bucket holds the
// flat snapshots from before decision record 0067 and the folders of its
// servers. The drill restores the newest of the region wherever it lies, also
// in the folder of a server that is gone, and whichever place the file of the
// first server names. What K3s writes under .metadata is never a snapshot.
func TestRestoreEtcdCheck_ReadsOldAndNewPlaces(t *testing.T) {
	for _, tc := range []struct{ name, folder, newest string }{
		{"the newest in another server's folder", "etcd/hw-a/cp-a", "etcd/hw-a/cp-a0/etcd-snapshot-cp-a0-%d"},
		{"the newest in the server's own folder", "etcd/hw-a/cp-a", "etcd/hw-a/cp-a/etcd-snapshot-cp-a-%d"},
		{"the newest from before the change", "etcd/hw-a/cp-a", "etcd/hw-a/etcd-snapshot-cp-b-%d"},
		{"a first server that still names the region's folder", "etcd/hw-a", "etcd/hw-a/cp-gone/etcd-snapshot-cp-gone-%d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newEtcdDrill(t, tc.folder, 3*time.Hour)
			at, lm := d.now.Add(-3*time.Hour).Unix(), "2026-11-30T11:00:00.000Z"
			d.newest = fmt.Sprintf(tc.newest, at)
			var objects [][2]string
			for _, key := range []string{
				fmt.Sprintf("etcd/hw-a/.metadata/etcd-snapshot-cp-b-%d", at+60),
				fmt.Sprintf("etcd/hw-a/cp-a/.metadata/etcd-snapshot-cp-a-%d", at+60),
				fmt.Sprintf("etcd/hw-a/cp-a/etcd-snapshot-cp-a-%d", at-60),
				fmt.Sprintf("etcd/hw-a/cp-a/on-demand-cp-a-%d", at+60),
				fmt.Sprintf("etcd/hw-a/cp-a0/etcd-snapshot-cp-a0-%d", at-60),
				fmt.Sprintf("etcd/hw-a/etcd-snapshot-cp-b-%d", at-60),
				d.newest,
			} {
				objects = append(objects, [2]string{key, lm})
			}
			d.fake.bucket.serve("https://obs.example.test/bkt/?list-type=2&prefix=etcd%2Fhw-a%2F", s3Listing(false, objects...))
			d.fake.bucket.serve("https://obs.example.test/bkt/"+d.newest, []byte("snapshot"))
			r := d.run(t)
			if failed := failedSteps(r); len(failed) != 0 {
				t.Fatalf("failed steps %q, want the newest snapshot of the region restored", failed)
			}
			if ev := r.run.Steps[0].Evidence; ev["snapshot"] != d.newest {
				t.Errorf("restored %v, want %s", ev["snapshot"], d.newest)
			}
		})
	}
}

// TestRestoreEtcdCheck_OnlyScheduledSnapshots: an on-demand snapshot is never
// the newest scheduled one, and a listing without a scheduled snapshot stops
// the fetch.
func TestRestoreEtcdCheck_OnlyScheduledSnapshots(t *testing.T) {
	keys := []string{"etcd/hw-a/on-demand-cp-a-1900000000", "etcd/hw-a/.metadata/etcd-snapshot-cp-a-1900000000", "etcd/hw-b/etcd-snapshot-cp-a-1900000000"}
	if snap, ok := restoreNewestEtcd("etcd/hw-a", keys); ok {
		t.Errorf("restoreNewestEtcd took %q from a listing with no scheduled snapshot of the folder", snap.key)
	}
	keys = append(keys, "etcd/hw-a/etcd-snapshot-cp-a-1800000000", "etcd/hw-a/etcd-snapshot-cp-b-1800000000")
	if snap, ok := restoreNewestEtcd("etcd/hw-a", keys); !ok || snap.key != "etcd/hw-a/etcd-snapshot-cp-a-1800000000" || snap.at.Unix() != 1800000000 {
		t.Errorf("restoreNewestEtcd took %q at %v, want the first of the two newest scheduled snapshots", snap.key, snap.at)
	}
	d := newEtcdDrill(t, "etcd/hw-a", 3*time.Hour)
	d.fake.bucket.serve("https://obs.example.test/bkt/?list-type=2&prefix=etcd%2Fhw-a%2F", s3Listing(false, [2]string{"etcd/hw-a/on-demand-cp-a-1764500000", "2026-11-30T11:00:00.000Z"}))
	if failed := failedSteps(d.run(t)); len(failed) != 2 || !strings.Contains(failed[0], "error=no-scheduled-snapshot") {
		t.Errorf("failed steps %q, want the fetch to stop with no scheduled snapshot in both regions", failed)
	}
	if _, ok := registry[restoreEtcdID]; !ok || restoreEtcdID != "FND-G16" {
		t.Errorf("check %s is not registered", restoreEtcdID)
	}
}

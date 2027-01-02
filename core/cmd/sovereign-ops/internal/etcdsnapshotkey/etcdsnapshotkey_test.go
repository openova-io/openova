package etcdsnapshotkey

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

func keys(n string) map[string]string {
	return map[string]string{bringup.StorageAccessKey: "access-" + n, bringup.StorageSecretKey: "se/cr+et=" + n}
}

var first, second = keys("first"), keys("second")

const fileText = `etcd-snapshot-schedule-cron: "0 */12 * * *"
etcd-snapshot-retention: 5
etcd-s3: true
etcd-s3-endpoint: "storage.example"
etcd-s3-region: "region"
etcd-s3-bucket: "bucket"
etcd-s3-folder: "etcd/a"
etcd-s3-access-key: "%s"
etcd-s3-secret-key: "%s"
`

func text(pair map[string]string) string {
	return fmt.Sprintf(fileText, pair[bringup.StorageAccessKey], pair[bringup.StorageSecretKey])
}

// cp is one control-plane node with its k3s, its systemd, its API server, the
// bucket and the region's store, each as far as the subcommand uses it. events
// is the order of everything that changes something.
type cp struct {
	t       *testing.T
	root    string
	node    string
	server  *httptest.Server
	events  []string
	marks   map[string]string
	stored  map[string]string
	valid   map[string]bool // access keys the storage takes
	bucket  []string        // names of whole snapshots
	failed  []string        // names of uploads that failed: a record without a location
	clock   time.Time
	pid     int
	etcd    bool
	silent  bool            // an upload fails and save ends well, as k3s does
	during  func(op string) // what happens beside a call of k3s
	deny    string          // a mark whose write the API server refuses
	reads   []string        // paths read from the store
	refused int
}

func node(t *testing.T) *cp {
	t.Helper()
	n := &cp{t: t, root: t.TempDir(), node: "cp-1", marks: map[string]string{}, stored: second, etcd: true, pid: 100,
		valid: map[string]bool{"access-first": true, "access-second": true}, clock: time.Unix(1_900_000_000, 0)}
	for _, d := range []string{filepath.Dir(bringup.SnapshotFile), filepath.Dir(timerUnit)} {
		if err := os.MkdirAll(n.path(d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	n.write(bringup.SnapshotFile, text(first))
	n.write("/self", "this program")
	n.boot()

	n.server = httptest.NewServer(http.HandlerFunc(n.answer))
	oldServer, oldRun, oldPause, oldProc, oldSelf, oldNow := localServer, run, pause, proc, executable, now
	oldHealth, oldArrival := healthWait, arrivalWait
	localServer, run, pause, proc = n.server.URL, n.run, time.Millisecond, n.path("/proc")
	executable = func() (string, error) { return n.path("/self"), nil }
	now = func() time.Time { return n.clock }
	healthWait, arrivalWait = 30*time.Millisecond, 30*time.Millisecond
	t.Cleanup(func() {
		n.server.Close()
		localServer, run, pause, proc, executable, now = oldServer, oldRun, oldPause, oldProc, oldSelf, oldNow
		healthWait, arrivalWait = oldHealth, oldArrival
		for _, e := range n.events {
			if strings.HasPrefix(e, "systemctl") && strings.Contains(e, "k3s") && e != "systemctl show k3s --property=MainPID --value" {
				t.Errorf("the subcommand touched k3s: %s", e)
			}
		}
	})
	return n
}

func (n *cp) path(p string) string { return filepath.Join(n.root, p) }

func (n *cp) write(p, s string) {
	n.t.Helper()
	if err := os.MkdirAll(filepath.Dir(n.path(p)), 0o750); err != nil {
		n.t.Fatal(err)
	}
	if err := os.WriteFile(n.path(p), []byte(s), 0o600); err != nil {
		n.t.Fatal(err)
	}
}

func (n *cp) file() string {
	b, err := os.ReadFile(n.path(bringup.SnapshotFile))
	if err != nil {
		n.t.Fatal(err)
	}
	return string(b)
}

// boot writes what /proc says of the running k3s.
func (n *cp) boot() {
	n.write("/proc/sys/kernel/random/boot_id", "boot-1\n")
	n.write(fmt.Sprintf("/proc/%d/stat", n.pid), fmt.Sprintf("%d (k3s server) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 %d 20 21\n", n.pid, 1000+n.pid))
}

// restartK3s is what an upgrade or a reboot does, never the subcommand.
func (n *cp) restartK3s() { n.pid++; n.boot() }

func (n *cp) name(server string) string {
	return fmt.Sprintf("%s-%s-%d", scheduled, server, n.clock.Unix())
}

func (n *cp) run(_ context.Context, root, program string, args ...string) ([]byte, []byte, error) {
	if root != n.root {
		n.t.Errorf("%s runs in the root %s", program, root)
	}
	line := filepath.Base(program) + " " + strings.Join(args, " ")
	n.events = append(n.events, line)
	if program == systemctl {
		if args[0] == "show" {
			return []byte(fmt.Sprintln(n.pid)), nil, nil
		}
		return nil, nil, nil
	}
	if args[0] == "kubectl" {
		name, value, _ := strings.Cut(args[len(args)-1], "=")
		n.marks[name] = value
		return nil, nil, nil
	}
	if n.during != nil {
		n.during(args[1])
	}
	from := bringup.SnapshotFile
	if i := slices.Index(args, "--config"); i > 0 {
		from = args[i+1]
	}
	body, err := os.ReadFile(n.path(from))
	if err != nil {
		return nil, nil, err
	}
	f, err := parseFile(body)
	if err != nil {
		return nil, nil, err
	}
	key := f.pair[bringup.StorageAccessKey]
	if !n.valid[key] {
		return nil, []byte("level=fatal msg=\"the key " + key + " with " + f.pair[bringup.StorageSecretKey] + " is refused\""), errors.New("exit status 1")
	}
	switch args[1] {
	case "ls":
		items := []any{map[string]any{"spec": map[string]any{"snapshotName": n.name("local"), "location": "file:///db/x"}, "status": map[string]any{"size": "9"}}}
		for _, s := range n.bucket {
			items = append(items, map[string]any{"spec": map[string]any{"snapshotName": s, "location": "s3://bucket/etcd/a/" + s}, "status": map[string]any{"size": "4Mi"}})
		}
		for _, s := range n.failed {
			items = append(items, map[string]any{"spec": map[string]any{"snapshotName": s, "location": ""}, "status": map[string]any{"size": "4Mi"}})
		}
		b, _ := json.Marshal(map[string]any{"items": items})
		return b, nil, nil
	case "save":
		if n.silent {
			n.failed = append(n.failed, n.name(n.node))
			return nil, []byte("level=info msg=\"Snapshot " + n.name(n.node) + " saved.\""), nil
		}
		n.bucket = append(n.bucket, n.name(n.node))
		return nil, []byte("level=info msg=\"Snapshot " + n.name(n.node) + " saved.\""), nil
	}
	return nil, nil, nil
}

func (n *cp) answer(w http.ResponseWriter, req *http.Request) {
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	var body map[string]any
	_ = json.NewDecoder(req.Body).Decode(&body)
	switch p := req.URL.Path; {
	case p == "/v1/auth/kubernetes/login":
		if body["jwt"] != "requested" || body["role"] != "etcd-snapshot-key" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reply(map[string]any{"auth": map[string]any{"client_token": "s"}})
	case strings.HasPrefix(p, "/v1/"):
		if req.Header.Get("X-Vault-Token") != "s" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		n.reads = append(n.reads, p)
		reply(map[string]any{"data": map[string]any{"data": n.stored}})
	case req.Header.Get("Authorization") != "Bearer t":
		w.WriteHeader(http.StatusUnauthorized)
	case p == "/readyz":
		if !n.etcd {
			_, _ = io.WriteString(w, "[+]ping ok\nreadyz check passed\n")
			return
		}
		_, _ = io.WriteString(w, "[+]ping ok\n[+]etcd ok\nreadyz check passed\n")
	case p == "/api/v1/namespaces/kube-system/serviceaccounts/etcd-snapshot-key/token":
		w.WriteHeader(http.StatusCreated)
		reply(map[string]any{"status": map[string]any{"token": "requested"}})
	case p == "/api/v1/nodes/"+n.node:
		if req.Method == http.MethodPatch {
			for k, v := range body["metadata"].(map[string]any)["annotations"].(map[string]any) {
				if v == n.deny {
					n.refused++
					w.WriteHeader(http.StatusForbidden)
					return
				}
				n.marks[k] = v.(string)
				n.events = append(n.events, "mark "+k[strings.LastIndex(k, "/")+1:]+"="+v.(string)+" file="+n.holds())
			}
		}
		reply(map[string]any{"metadata": map[string]any{"annotations": n.marks}})
	default:
		n.t.Errorf("unexpected call %s %s", req.Method, p)
		http.NotFound(w, req)
	}
}

// holds names the pair in the file.
func (n *cp) holds() string {
	switch n.file() {
	case text(first):
		return "first"
	case text(second):
		return "second"
	}
	return "other"
}

const request = "0123abcd-0000-4000-8000-000000000000"

func versionOf(t *testing.T, pair map[string]string, back bool) string {
	t.Helper()
	v, err := Version(pair, request, back)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (n *cp) job(planVersion string) (string, error) {
	n.t.Helper()
	k := &kube{http: http.DefaultClient, bearer: "t"}
	s := &store{http: http.DefaultClient, addr: n.server.URL}
	o := options{host: n.root, node: n.node, namespace: "kube-system", account: "etcd-snapshot-key"}
	ev, err := converge(context.Background(), k, s, &host{root: n.root, node: n.node}, o, planVersion)
	n.noKey(strings.Join(ev, "; ") + fmt.Sprint(err))
	return strings.Join(ev, "; "), err
}

func (n *cp) timer() (string, error) {
	n.t.Helper()
	ev, err := (&host{root: n.root, node: n.node}).upload(context.Background())
	n.noKey(strings.Join(ev, "; ") + fmt.Sprint(err))
	return strings.Join(ev, "; "), err
}

// noKey: what is printed is in the log of the Job and in the node's journal.
func (n *cp) noKey(s string) {
	n.t.Helper()
	for _, p := range []map[string]string{first, second} {
		for _, v := range p {
			if strings.Contains(s, v) {
				n.t.Errorf("a key value is printed: %s", s)
			}
		}
	}
}

func (n *cp) mark() string { return n.marks[bringup.SnapshotMark] }

func (n *cp) count(prefix string) (c int) {
	for _, e := range n.events {
		if strings.HasPrefix(e, prefix) {
			c++
		}
	}
	return c
}

func TestTheNodeTakesTheNewPair(t *testing.T) {
	n := node(t)
	if _, err := n.job(versionOf(t, second, false)); err != nil {
		t.Fatal(err)
	}
	if n.file() != text(second) {
		t.Fatalf("the file differs in more than the two values:\n%s", n.file())
	}
	if n.mark() != bringup.Fingerprint(second) {
		t.Fatalf("mark %q", n.mark())
	}
	info, err := os.Stat(n.path(bringup.SnapshotFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", info.Mode(), err)
	}
	// `changing` is written while the file still holds the first pair, and the
	// fingerprint only after the snapshot of the new one.
	want := []string{"k3s etcd-snapshot ls -o json --config /etc/rancher/k3s/config.yaml.d/.etcd-s3.yaml.next",
		"mark etcd-snapshot-key=" + Changing + " file=first",
		"k3s etcd-snapshot save --name etcd-snapshot",
		"mark etcd-snapshot-key=" + bringup.Fingerprint(second) + " file=second"}
	at := 0
	for _, e := range n.events {
		if at < len(want) && e == want[at] {
			at++
		}
	}
	if at != len(want) {
		t.Fatalf("no %q in this order:\n%s", want[at], strings.Join(n.events, "\n"))
	}
	if len(n.reads) != 1 || n.reads[0] != "/v1/secret/data/"+cloudvalues.ReaderPath(ReaderPath) {
		t.Fatalf("read from the store: %v", n.reads)
	}
	if left, _ := filepath.Glob(n.path("/etc/rancher/k3s/config.yaml.d/.*")); len(left) != 0 {
		t.Fatalf("left on the node: %v", left)
	}

	saves, marks := n.count("k3s etcd-snapshot save"), n.count("mark")
	if _, err := n.job(versionOf(t, second, false)); err != nil {
		t.Fatal(err)
	}
	if n.count("k3s etcd-snapshot save") != saves || n.count("mark") != marks {
		t.Fatalf("a second run changed something:\n%s", strings.Join(n.events, "\n"))
	}
}

func TestAKeyTheStorageRefusesChangesNothing(t *testing.T) {
	n := node(t)
	n.marks[bringup.SnapshotMark] = bringup.Fingerprint(first)
	delete(n.valid, "access-second")
	if _, err := n.job(versionOf(t, second, false)); err == nil || !strings.Contains(err.Error(), "nothing is changed") {
		t.Fatalf("error %v", err)
	}
	if n.holds() != "first" || n.mark() != bringup.Fingerprint(first) || n.count("k3s etcd-snapshot save") != 0 {
		t.Fatalf("file %s, mark %q", n.holds(), n.mark())
	}
}

func TestAFailedUploadPutsTheOldFileBack(t *testing.T) {
	for name, fail := range map[string]func(*cp){
		"the upload fails and k3s ends well": func(n *cp) { n.silent = true },
		// The server's own schedule still uploads with the pair it read at its
		// start: its snapshot is no proof of the new one.
		"k3s's own snapshot arrives instead": func(n *cp) {
			n.silent = true
			n.during = func(op string) {
				if op == "save" {
					n.bucket = append(n.bucket, fmt.Sprintf("etcd-snapshot-cp-1-%d", n.clock.Unix()-1))
				}
			}
		},
		"etcd is not healthy afterwards": func(n *cp) {
			n.during = func(op string) { n.etcd = n.etcd && op != "save" }
		},
		"the storage stops taking the key": func(n *cp) {
			n.during = func(op string) {
				if op == "save" {
					delete(n.valid, "access-second")
				}
			}
		},
		"the last mark is refused": func(n *cp) { n.deny = bringup.Fingerprint(second) },
	} {
		t.Run(name, func(t *testing.T) {
			n := node(t)
			n.marks[bringup.SnapshotMark] = bringup.Fingerprint(first)
			fail(n)
			if _, err := n.job(versionOf(t, second, false)); err == nil || !strings.Contains(err.Error(), "is back") {
				t.Fatalf("error %v", err)
			}
			if n.holds() != "first" || n.mark() != Changing {
				t.Fatalf("the file holds the %s pair, mark %q", n.holds(), n.mark())
			}
		})
	}
}

// A process that is killed after the rename leaves a node that no reader takes
// for one with the first key, and the next Job finishes it.
func TestADeathAfterTheRenameIsNeverAnOldMark(t *testing.T) {
	n := node(t)
	n.marks[bringup.SnapshotMark] = bringup.Fingerprint(first)
	n.during = func(op string) {
		if op == "save" {
			panic("killed")
		}
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = n.job(versionOf(t, second, false))
	}()
	if n.holds() != "second" || n.mark() != Changing {
		t.Fatalf("the file holds the %s pair, mark %q", n.holds(), n.mark())
	}
	n.during = nil
	if _, err := n.job(versionOf(t, second, false)); err != nil {
		t.Fatal(err)
	}
	if n.mark() != bringup.Fingerprint(second) || n.count("k3s etcd-snapshot save") != 2 {
		t.Fatalf("mark %q after %v", n.mark(), n.events)
	}
}

func TestARefusedMarkStopsBeforeTheRename(t *testing.T) {
	n := node(t)
	n.deny = Changing
	if _, err := n.job(versionOf(t, second, false)); err == nil || n.refused != 1 || n.holds() != "first" {
		t.Fatalf("error %v, the file holds the %s pair", err, n.holds())
	}
}

func TestTheWayBack(t *testing.T) {
	n := node(t)
	if _, err := n.job(versionOf(t, second, false)); err != nil {
		t.Fatal(err)
	}
	n.stored = first
	if _, err := n.job(versionOf(t, first, true)); err != nil {
		t.Fatal(err)
	}
	if n.holds() != "first" || n.mark() != bringup.Fingerprint(first) {
		t.Fatalf("the file holds the %s pair, mark %q", n.holds(), n.mark())
	}
}

func TestNothingChangesOnAnUnreadyNode(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(*cp)
		want string
		wait bool
	}{
		"etcd is not named as ok":       {func(n *cp) { n.etcd = false }, "etcd", true},
		"the store is not in step":      {func(n *cp) { n.stored = keys("third") }, "not written yet", true},
		"the store holds no secret key": {func(n *cp) { n.stored = map[string]string{bringup.StorageAccessKey: "a"} }, "holds no secret-key", false},
		"the file is missing": {func(n *cp) {
			if err := os.Remove(n.path(bringup.SnapshotFile)); err != nil {
				n.t.Fatal(err)
			}
			n.write(filepath.Dir(bringup.SnapshotFile)+"/other", "")
		}, "no such file", false},
		"another file sets a key":  {func(n *cp) { n.write("/etc/rancher/k3s/config.yaml.d/z.yaml", "etcd-s3-secret-key: x\n") }, "does not decide", false},
		"the main file sets a key": {func(n *cp) { n.write("/etc/rancher/k3s/config.yaml", "s3-access-key: x\n") }, "does not decide", false},
		"another schedule": {func(n *cp) {
			n.write(bringup.SnapshotFile, strings.Replace(text(first), "*/12", "*/6", 1))
		}, "the timer covers", false},
		"a key is set twice in one file": {func(n *cp) { n.write(bringup.SnapshotFile, text(first)+"etcd-s3-access-key: x\n") }, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			n := node(t)
			tc.set(n)
			before, _ := os.ReadFile(n.path(bringup.SnapshotFile))
			_, err := n.job(versionOf(t, second, false))
			if err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, ops.ErrTransient) != tc.wait {
				t.Fatalf("error %v", err)
			}
			after, _ := os.ReadFile(n.path(bringup.SnapshotFile))
			if !bytes.Equal(before, after) || len(n.marks) != 0 {
				t.Fatalf("changed: marks %v, file\n%s", n.marks, after)
			}
		})
	}
}

func TestAVersionThatIsNoneIsRefused(t *testing.T) {
	n := node(t)
	if _, err := n.job("latest"); err == nil || !strings.Contains(err.Error(), "not a version") || len(n.reads) != 0 {
		t.Fatalf("error %v, read %v", err, n.reads)
	}
}

func TestVersion(t *testing.T) {
	to, back := versionOf(t, first, false), versionOf(t, first, true)
	if to == back || !version.MatchString(to) || !version.MatchString(back) || len(to) > 63 || len(back) > 63 {
		t.Fatalf("%q, %q", to, back)
	}
	other, err := Version(first, "fedcba98-0000", false)
	if err != nil || other == to {
		t.Fatalf("a second request gives the version %q, %v", other, err)
	}
	if _, err := Version(first, "A/", false); err == nil {
		t.Fatal("a request id with other characters is taken")
	}
}

func TestTheTimerIsSilentAfterK3sUploaded(t *testing.T) {
	n := node(t)
	n.bucket = []string{n.name(n.node)}
	n.clock = n.clock.Add(30 * time.Minute)
	ev, err := n.timer()
	if err != nil || !strings.Contains(ev, "nothing to do") || n.count("k3s etcd-snapshot save") != 0 {
		t.Fatalf("%q, %v:\n%s", ev, err, strings.Join(n.events, "\n"))
	}
}

// TestTheTimerRestsWithoutAStoreOutside: first boot lays the timer onto every
// server. One whose snapshots stay on its disk has nothing for it to do, and a
// unit that fails twice a day would hide a real failure.
func TestTheTimerRestsWithoutAStoreOutside(t *testing.T) {
	for upload, silent := range map[string]bool{"true": false, "false": true} {
		n := node(t)
		n.valid = nil // no store answers
		n.write(bringup.SnapshotFile, strings.Replace(text(first), "etcd-s3: true", "etcd-s3: "+upload, 1))
		n.events = nil
		ev, err := Main(context.Background(), []string{"--timer", "--host", n.root, "--node", n.node}, io.Discard)
		if (err == nil) != silent || (len(n.events) == 0) != silent || silent && !strings.Contains(strings.Join(ev, "; "), "on its own disk") {
			t.Errorf("etcd-s3 %s: %q, %v:\n%s", upload, ev, err, strings.Join(n.events, "\n"))
		}
	}
}

func TestTheTimerUploadsWhatK3sCouldNot(t *testing.T) {
	n := node(t)
	// An old one of this server, a young one of a server whose name starts with
	// this one's, and a snapshot that somebody took by hand.
	young := n.clock.Unix()
	n.bucket = []string{fmt.Sprintf("etcd-snapshot-cp-1-%d", young-12*3600), fmt.Sprintf("etcd-snapshot-cp-1-b-%d", young), fmt.Sprintf("on-demand-cp-1-%d", young)}
	if _, err := n.timer(); err != nil {
		t.Fatal(err)
	}
	if n.count("k3s etcd-snapshot save --name etcd-snapshot") != 1 || n.count("k3s etcd-snapshot prune --name etcd-snapshot-cp-1-") != 1 || n.holds() != "first" || n.mark() != "" {
		t.Fatalf("mark %q:\n%s", n.mark(), strings.Join(n.events, "\n"))
	}

	n = node(t)
	n.silent = true
	if _, err := n.timer(); err == nil || !strings.Contains(err.Error(), "did not reach the bucket") {
		t.Fatalf("error %v", err)
	}
	n = node(t)
	n.valid = nil
	if _, err := n.timer(); err == nil || !strings.Contains(err.Error(), "<key>") {
		t.Fatalf("error %v", err)
	}
}

func TestLoadedOnlyAfterK3sStartedWithThePair(t *testing.T) {
	n := node(t)
	if _, err := n.job(versionOf(t, second, false)); err != nil {
		t.Fatal(err)
	}
	if _, err := n.timer(); err != nil {
		t.Fatal(err)
	}
	if v, ok := n.marks[LoadedMark]; ok {
		t.Fatalf("k3s was not started since, and the node says it loaded %s", v)
	}
	n.restartK3s()
	if _, err := n.timer(); err != nil {
		t.Fatal(err)
	}
	if n.marks[LoadedMark] != bringup.Fingerprint(second) {
		t.Fatalf("loaded %q", n.marks[LoadedMark])
	}

	// The way back: k3s still holds the second pair until it starts again, also
	// after a failed attempt.
	n.stored = first
	n.silent = true
	n.clock = n.clock.Add(time.Minute)
	if _, err := n.job(versionOf(t, first, true)); err == nil {
		t.Fatal("no error")
	}
	n.silent = false
	n.clock = n.clock.Add(time.Minute)
	if _, err := n.job(versionOf(t, first, true)); err != nil {
		t.Fatal(err)
	}
	if n.marks[LoadedMark] != bringup.Fingerprint(second) || n.mark() != bringup.Fingerprint(first) {
		t.Fatalf("marks %v", n.marks)
	}
	n.restartK3s()
	if _, err := n.timer(); err != nil {
		t.Fatal(err)
	}
	if n.marks[LoadedMark] != bringup.Fingerprint(first) {
		t.Fatalf("loaded %q", n.marks[LoadedMark])
	}
}

// A k3s that was started since the last change is asked before the next one, or
// the value would be lost with the old file.
func TestTheJobSaysWhatK3sLoadedBeforeItChangesTheFile(t *testing.T) {
	n := node(t)
	if _, err := n.job(versionOf(t, second, false)); err != nil {
		t.Fatal(err)
	}
	n.restartK3s()
	n.stored = first
	if _, err := n.job(versionOf(t, first, true)); err != nil {
		t.Fatal(err)
	}
	if n.marks[LoadedMark] != bringup.Fingerprint(second) {
		t.Fatalf("loaded %q", n.marks[LoadedMark])
	}
}

// k3s starts with the old pair after an attempt whose way back did not end: the
// next attempt must not read that start as one with the new pair.
func TestLoadedIsNeverTheNewPairAfterAWayBackThatDidNotEnd(t *testing.T) {
	for name, killed := range map[string]bool{"k3s is down at the way back": false, "the process dies between the old file and its record": true} {
		t.Run(name, func(t *testing.T) {
			n := node(t)
			n.marks[bringup.SnapshotMark] = bringup.Fingerprint(first)
			n.silent = true
			inner, shows := run, 0
			run = func(ctx context.Context, root, program string, args ...string) ([]byte, []byte, error) {
				if program == systemctl && args[0] == "show" {
					if shows++; shows == 2 { // 1 is the record of the new pair, 2 the one of the way back
						if killed {
							panic("killed")
						}
						return []byte("0\n"), nil, nil
					}
				}
				return inner(ctx, root, program, args...)
			}
			func() {
				defer func() { _ = recover() }()
				_, _ = n.job(versionOf(t, second, false))
			}()
			if shows != 2 || n.holds() != "first" {
				t.Fatalf("%d calls, the file holds the %s pair", shows, n.holds())
			}
			n.restartK3s() // with the first pair, which is in the file
			n.silent = false
			n.clock = n.clock.Add(time.Minute)
			if _, err := n.job(versionOf(t, second, false)); err != nil {
				t.Fatal(err)
			}
			if _, err := n.timer(); err != nil {
				t.Fatal(err)
			}
			if n.marks[LoadedMark] == bringup.Fingerprint(second) {
				t.Fatal("the node says k3s has loaded the new pair, and k3s runs with the first")
			}
			n.restartK3s()
			if _, err := n.timer(); err != nil {
				t.Fatal(err)
			}
			if n.marks[LoadedMark] != bringup.Fingerprint(second) {
				t.Fatalf("loaded %q after a start with the new pair", n.marks[LoadedMark])
			}
		})
	}
}

// A record for the same pair stays: k3s may have been started since.
func TestARecordForTheSamePairStays(t *testing.T) {
	n, ctx := node(t), context.Background()
	h := &host{root: n.root, node: n.node}
	pair := bringup.Fingerprint(first)
	if err := h.record(ctx, pair); err != nil {
		t.Fatal(err)
	}
	n.restartK3s()
	if err := h.record(ctx, pair); err != nil {
		t.Fatal(err)
	}
	if ev, err := h.loaded(ctx, h.annotate); err != nil || ev == "" || n.marks[LoadedMark] != pair {
		t.Fatalf("%q, %v, marks %v", ev, err, n.marks)
	}
}

func TestTheTimerIsOnTheNodeBeforeTheFileChanges(t *testing.T) {
	n := node(t)
	if _, err := n.job(versionOf(t, second, false)); err != nil {
		t.Fatal(err)
	}
	enabled := slices.Index(n.events, "systemctl enable etcd-snapshot-key.timer")
	changing := slices.IndexFunc(n.events, func(e string) bool { return strings.HasPrefix(e, "mark etcd-snapshot-key="+Changing) })
	if enabled < 0 || changing < enabled {
		t.Fatalf("order:\n%s", strings.Join(n.events, "\n"))
	}
	for p, want := range map[string]string{program: "this program", timerUnit: timerText, serviceUnit: fmt.Sprintf(serviceText, program, "cp-1")} {
		if b, err := os.ReadFile(n.path(p)); err != nil || string(b) != want {
			t.Errorf("%s holds %q, %v", p, b, err)
		}
	}
	// The unit's own arguments are ones the subcommand takes.
	_, line, _ := strings.Cut(fmt.Sprintf(serviceText, program, "cp-1"), "ExecStart=")
	args := strings.Fields(strings.SplitN(line, "\n", 2)[0])
	if o, err := parse(args[2:], io.Discard); err != nil || !o.timer || o.node != "cp-1" || args[1] != "etcd-snapshot-key" {
		t.Fatalf("%v: %+v, %v", args, o, err)
	}

	// A new release of this program replaces the copy and starts the timer anew.
	n.write("/self", "a newer program")
	if _, err := n.job(versionOf(t, second, false)); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(n.path(program)); string(b) != "a newer program" || n.count("systemctl restart etcd-snapshot-key.timer") != 2 {
		t.Fatalf("the node holds %q:\n%s", b, strings.Join(n.events, "\n"))
	}
}

func TestParse(t *testing.T) {
	good := []string{"--host", "/host", "--node", "cp-1", "--store", "https://store:8202", "--namespace", "kube-system", "--account", "a"}
	if o, err := parse(good, io.Discard); err != nil || o.timer {
		t.Fatalf("%+v, %v", o, err)
	}
	for i, bad := range [][]string{
		{}, {"x"}, append([]string{"--unknown"}, good...), append(slices.Clone(good), "x"), append(slices.Clone(good), "--timer"),
		{"--timer", "--host", "/"}, {"--timer", "--host", "/", "--node", "a b"}, {"--timer", "--host", "/", "--node", "$(NODE)"},
		{"--host", "host", "--node", "cp-1", "--store", "https://store", "--namespace", "n", "--account", "a"},
		{"--host", "/host", "--node", "cp-1", "--store", "store:8200", "--namespace", "n", "--account", "a"},
		{"--host", "/host", "--node", "cp-1", "--store", "http://store:8200", "--namespace", "n", "--account", "a"},
	} {
		if _, err := parse(bad, io.Discard); err == nil || err.Error() != usage {
			t.Errorf("case %d: error %v", i, err)
		}
	}
}

func TestMain_(t *testing.T) {
	old := serviceAccount
	serviceAccount = t.TempDir()
	defer func() { serviceAccount = old }()
	args := []string{"--host", "/host", "--node", "cp-1", "--store", "https://store", "--namespace", "n", "--account", "a"}
	if _, err := Main(context.Background(), args, io.Discard); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error %v", err)
	}
	if _, err := storeClient("https://store", " "); !errors.Is(err, ops.ErrTransient) {
		t.Fatalf("a store with TLS and no authority: %v", err)
	}
	if _, err := storeClient("https://store", "x"); err == nil {
		t.Fatal("an authority that is no certificate is taken")
	}
	if _, err := storeClient("http://store", ""); err == nil || errors.Is(err, ops.ErrTransient) {
		t.Fatalf("a store without TLS is taken: %v", err)
	}
}

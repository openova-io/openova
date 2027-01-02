package runner

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

const (
	testUID    = "11111111-2222-3333-4444-555555555555"
	testSecret = "K10" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" + "::abcdef.0123456789abcdef"
)

// standIn is a machine of its own folder: it runs the commands of the worker
// tasks with a real shell, every path of the machine moved below root, and the
// programs that would touch a system replaced by stand-ins in bin.
type standIn struct {
	t    *testing.T
	root string
	bin  string
	off  string // what is not on the machine's disk: the content of an unmounted file system, the list of busy mounts

	mu       sync.Mutex
	commands []string // every command as the runner sent it
	stop     string   // a command that holds this text is not run: the machine broke off
	said     string   // what the installer prints before it fails
}

var machinePath = regexp.MustCompile(`(^|[\s"'=(])/(etc|var|usr|opt|run|sys|proc)/`)

func newStandIn(t *testing.T) *standIn {
	t.Helper()
	s := &standIn{t: t, root: realDir(t), bin: t.TempDir(), off: t.TempDir()}
	for path, content := range map[string]string{
		"etc/os-release":                             "ID=ubuntu\nVERSION_ID=\"24.04\"\n",
		"etc/machine-id":                             "0123456789abcdef0123456789abcdef\n",
		"proc/meminfo":                               "MemTotal:       16384000 kB\n",
		"proc/mounts":                                "/dev/sda1 / ext4 rw 0 0\n",
		"sys/fs/cgroup/cgroup.controllers":           "memory\n",
		"etc/sudoers.d/catalyst-ops":                 "x\n",
		"etc/ssh/catalyst_user_ca.pub":               "x\n",
		"etc/ssh/auth_principals/catalyst-ops":       "x\n",
		"etc/ssh/sshd_config.d/00-catalyst-ops.conf": "x\n",
		"etc/passwd-of-the-stand-in":                 "catalyst-ops\n",
	} {
		s.put(path, content)
	}
	for _, d := range []string{"run/systemd/system", "var/lib", "etc/sysctl.d", "usr/local/bin", "etc/systemd/system"} {
		must(t, os.MkdirAll(filepath.Join(s.root, d), 0o750))
	}
	for name, body := range map[string]string{
		"uname": "cat " + s.root + "/arch", "nproc": "cat " + s.root + "/cpus",
		"df":       "echo Filesystem; echo x 1 1 $(cat " + s.root + "/disk)",
		"modprobe": "for a in \"$@\"; do :; done; ! grep -qxF \"$a\" " + s.root + "/missing-modules 2>/dev/null",
		"ip":       "exit 1", "sysctl": "test -f \"$3\"", "id": "grep -q \"$2\" " + s.root + "/etc/passwd-of-the-stand-in",
		"userdel":   "rm -f " + s.root + "/etc/passwd-of-the-stand-in",
		"systemctl": "case \"$1\" in is-active) test -f " + s.root + "/active;; disable) rm -f " + s.root + "/active " + s.root + "/enabled;; esac",
		// rm cannot remove the files of the kernel in a mounted control group.
		"rm": `c=0; for p in "$@"; do case "$p" in -*) continue;; esac
if test ! -L "$p" && awk -v p="$p/" 'index($2 "/", p) == 1 && $3 == "cgroup2" {f = 1} END {exit !f}' ` + s.root + `/proc/mounts; then
echo "rm: cannot remove '$p/cgroup.procs': Operation not permitted" >&2; c=1; else /bin/rm -rf "$p" || c=1; fi; done; exit $c`,
		// umount refuses what is busy or has a mount below it, takes the content of
		// the file system away with it and shows what was there before.
		"umount": `for p in "$@"; do :; done
m=` + s.root + `/proc/mounts; o=` + s.off + `
awk -v p="$p" '$2 == p {f = 1; b = 0} index($2, p "/") == 1 {b = 1} END {exit !f || b}' $m && ! grep -qxF "$p" $o/busy 2>/dev/null || { echo "umount: $p: target is busy." >&2; exit 32; }
awk -v p="$p" 'NR == FNR {if ($2 == p) n = FNR; next} FNR != n' $m $m > $o/mounts && cat $o/mounts > $m
k="$o/$(echo "$p" | tr / _)"; mv "$p" "$k" && { mv "$k.under" "$p" 2>/dev/null || mkdir "$p"; }`,
		// curl answers the addresses that stand in the file reach. The registry
		// gives its manifest and the installer of K3s, which makes what the real
		// one leaves on a disk, only for the pull token of its own realm.
		"curl": `out=; code=0; for a in "$@"; do case "$last" in -o) out=$a;; esac; last=$a; done
case "$last" in
https://harbor.t99.omani.works/token\?service=harbor-registry\&scope=repository:node-artifacts/k3s-install:pull) echo '{"token":"anonymous-pull"}'; exit;;
https://harbor.t99.omani.works/v2/node-artifacts/k3s-install/*)
  case "$*" in *"Authorization: Bearer anonymous-pull"*) ;; *)
    echo 'www-authenticate: Bearer realm="https://harbor.t99.omani.works/token",service="harbor-registry"'
    case "$*" in *-I*) exit;; *) exit 22;; esac;; esac
  sum=$(sha256sum ` + s.root + `/installer | cut -d' ' -f1)
  case "$last" in
  */manifests/v1.35.10-k3s1) test -s ` + s.root + `/installer || exit 22
    echo "{\"config\":{\"digest\":\"sha256:0000\"},\"layers\":[{\"digest\":\"sha256:$sum\"}]}"; exit;;
  */blobs/sha256:$sum) cat ` + s.root + `/installer ` + s.root + `/added > "$out" 2>/dev/null; exit 0;;
  esac; exit 22;;
esac
grep -qxF "$last" ` + s.root + `/reach && printf 200 || { printf 000; exit 7; }`,
	} {
		must(t, os.WriteFile(filepath.Join(s.bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o750)) //nolint:gosec // G306: a stand-in program
	}
	s.put("arch", "aarch64\n")
	s.put("cpus", "8\n")
	s.put("disk", "104857600\n")
	s.put("reach", "https://10.0.0.11:6443/cacerts\nhttps://harbor.t99.omani.works/v2/\n"+
		"https://github.com/k3s-io/k3s/releases/download/v1.35.10+k3s1/sha256sum-arm64.txt\n")
	s.put("installer", `set -e
test "$INSTALL_K3S_VERSION" = v1.35.10+k3s1 && test "$INSTALL_K3S_EXEC" = agent
cd `+s.root+`
mkdir -p var/lib/rancher/k3s var/lib/kubelet run/k3s var/log/pods var/log/containers
echo k3s > usr/local/bin/k3s
ln -sf k3s usr/local/bin/kubectl
echo unit > etc/systemd/system/k3s-agent.service
cp `+s.off+`/k3s-killall.sh `+s.off+`/k3s-agent-uninstall.sh usr/local/bin/
touch active enabled
`)
	// What the two scripts of K3s v1.35.10+k3s1 do to a disk, in their order.
	for name, body := range map[string]string{
		"k3s-killall.sh": `rm -f active
awk '{print $2}' proc/mounts | grep -E "^$PWD/(run/k3s|var/lib/kubelet/(pods|plugins))" | sort -r | while read -r p; do umount -f "$p" && rm -rf "$p"; done
exit 2`, // as iptables-restore may end it
		"k3s-agent-uninstall.sh": `usr/local/bin/k3s-killall.sh
rm -f etc/systemd/system/k3s-agent.service etc/systemd/system/k3s-agent.service.env usr/local/bin/kubectl
rm -rf etc/rancher/k3s run/k3s var/lib/rancher/k3s
rm -rf var/lib/kubelet
rm -f usr/local/bin/k3s usr/local/bin/k3s-killall.sh usr/local/bin/k3s-agent-uninstall.sh`,
	} {
		must(t, os.WriteFile(filepath.Join(s.off, name), []byte("#!/bin/sh\ncd "+s.root+" || exit 1\n"+body+"\n"), 0o750)) //nolint:gosec // G306: a stand-in program
	}
	return s
}

// realDir is a folder of the test with no symbolic link in its path.
func realDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	return d
}

// mount puts a file system with one file at a path of the machine. A busy one
// stays there until the machine restarts. What an earlier mount shows there is
// hidden by this one.
func (s *standIn) mount(path, kind, file, content string, busy bool) {
	s.t.Helper()
	if at, err := filepath.EvalSymlinks(filepath.Join(s.root, path)); err == nil {
		must(s.t, os.Rename(at, filepath.Join(s.off, strings.ReplaceAll(at, "/", "_")+".under")))
	}
	s.put(path+"/"+file, content)
	p, err := filepath.EvalSymlinks(filepath.Join(s.root, path))
	must(s.t, err)
	s.add(filepath.Join(s.root, "proc/mounts"), "none "+p+" "+kind+" rw 0 0\n")
	if busy {
		s.add(filepath.Join(s.off, "busy"), p+"\n")
	}
}

func (s *standIn) add(path, line string) {
	s.t.Helper()
	old, err := os.ReadFile(path) //nolint:gosec // G304: a file of the test's own folder
	if err != nil && !os.IsNotExist(err) {
		s.t.Fatal(err)
	}
	must(s.t, os.WriteFile(path, append(old, line...), 0o600))
}

// restart ends every mount, and starts the agent when it is still enabled.
func (s *standIn) restart() {
	s.t.Helper()
	must(s.t, os.WriteFile(filepath.Join(s.off, "busy"), nil, 0o600))
	b, err := os.ReadFile(filepath.Join(s.root, "proc/mounts"))
	must(s.t, err)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	slices.Reverse(lines)
	for _, line := range lines {
		if f := strings.Fields(line); f[0] == "none" {
			out, err := exec.Command("env", "PATH="+s.bin+":"+os.Getenv("PATH"), "umount", f[1]).CombinedOutput() //nolint:gosec // G204: the stand-in program
			if err != nil {
				s.t.Fatalf("%v: %s", err, out)
			}
		}
	}
	if _, ok := s.files()["enabled"]; ok {
		s.put("active", "")
	}
}

func (s *standIn) put(path, content string) {
	s.t.Helper()
	p := filepath.Join(s.root, path)
	must(s.t, os.MkdirAll(filepath.Dir(p), 0o750))
	must(s.t, os.WriteFile(p, []byte(content), 0o600))
}

// files is every file of the machine with its content.
func (s *standIn) files() map[string]string {
	s.t.Helper()
	out := map[string]string{}
	must(s.t, filepath.WalkDir(s.root, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: a file of the test's own folder
		out[strings.TrimPrefix(p, s.root+"/")] = string(b)
		return err
	}))
	return out
}

func (s *standIn) exec(command string, stdin io.Reader, stdout io.Writer) uint32 {
	line, ok := strings.CutPrefix(command, "sudo -n sh -c ")
	if !ok {
		return 1
	}
	line = unquote(s.t, line)
	s.mu.Lock()
	s.commands = append(s.commands, line)
	stop, said := s.stop, s.said
	s.mu.Unlock()
	if stop != "" && strings.Contains(line, stop) {
		return killed
	}
	if ch, ok := stdout.(ssh.Channel); ok && said != "" && strings.Contains(line, "INSTALL_K3S_EXEC") {
		_, _ = io.WriteString(ch.Stderr(), said)
		return 1
	}
	for machinePath.MatchString(line) {
		line = machinePath.ReplaceAllString(line, "${1}"+s.root+"/${2}/")
	}
	cmd := exec.Command("sh", "-c", line) //nolint:gosec // G204: the runner's own commands, below the test's folder
	cmd.Env = []string{"PATH=" + s.bin + ":" + os.Getenv("PATH")}
	cmd.Stdin, cmd.Stdout = stdin, stdout
	if ch, ok := stdout.(ssh.Channel); ok {
		cmd.Stderr = ch.Stderr()
	}
	if err := cmd.Run(); err != nil {
		return 1
	}
	return 0
}

func (s *standIn) sent() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.commands, "\n")
}

func workerSetup(t *testing.T, task string) (Config, Env, *fakeBao, *standIn) {
	t.Helper()
	cfg, env, _, bao, m := factsSetup(t)
	cfg.Task, cfg.PinnedHostKeys = task, []runresult.HostKey{m.pin()}
	cfg.Worker = WorkerPlan{UID: testUID, Node: "arm-1", Servers: []string{"10.0.0.10:6443", "10.0.0.11:6443"},
		K3sVersion: "v1.35.10+k3s1", Encryption: EncryptionWireGuard, RegistryHost: "harbor.t99.omani.works", NodeArtifacts: "node-artifacts", Registries: []byte("mirrors: {}\n"), SecretVersion: 3}
	bao.join, bao.joinAt = map[string]string{"token": testSecret}, "3"
	s := newStandIn(t)
	m.handle(s.exec)
	return cfg, env, bao, s
}

func TestWorkerThatFitsIsReadAndNotChanged(t *testing.T) {
	cfg, env, bao, s := workerSetup(t, TaskWorkerCheck)
	before := s.files()
	doc := runFacts(t, cfg, env)
	want := runresult.Worker{System: "ubuntu 24.04", Architecture: "arm64", CPUs: 8, MemoryMiB: 16000, DiskMiB: 102400,
		MachineID: "0123456789abcdef0123456789abcdef", Server: "10.0.0.11:6443"}
	if doc.Outcome != runresult.Succeeded || !doc.Completed || doc.Worker == nil || *doc.Worker != want {
		t.Fatalf("document %+v, worker %+v", doc, doc.Worker)
	}
	if !mapsEqual(before, s.files()) || bao.joinReads != 0 {
		t.Error("the check changed the machine or read the join secret")
	}
}

// Every machine that does not fit is refused by the join itself too, with one
// plain reason, and has the files it had.
func TestWorkerThatDoesNotFitIsRefusedWithNothingChanged(t *testing.T) {
	for _, c := range []struct {
		name, path, content, reason string
	}{
		{"another system", "etc/os-release", "ID=debian\nVERSION_ID=\"12\"\n", ReasonSystem},
		{"another version", "etc/os-release", "ID=ubuntu\nVERSION_ID=\"20.04\"\n", ReasonSystem},
		{"unknown architecture", "arch", "riscv64\n", ReasonArchitecture},
		{"little memory", "proc/meminfo", "MemTotal: 1024000 kB\n", ReasonRoom},
		{"little room", "disk", "1048576\n", ReasonRoom},
		{"one processor", "cpus", "1\n", ReasonRoom},
		{"a node of another cluster", "var/lib/kubelet/config", "x", ReasonOtherCluster},
		{"the worker of another", workerClaim[1:], "99999999-2222-3333-4444-555555555555\n", ReasonOtherCluster},
		{"no way to the cluster", "reach", "https://harbor.t99.omani.works/v2/\n", ReasonNoWay},
		{"no way to the registry", "reach", "https://10.0.0.10:6443/cacerts\n", ReasonNoRegistry},
		{"no way to the release", "reach", "https://10.0.0.10:6443/cacerts\nhttps://harbor.t99.omani.works/v2/\n", ReasonNoRelease},
		{"no installer in the registry", "installer", "", ReasonNoRelease},
	} {
		for _, task := range []string{TaskWorkerCheck, TaskWorkerJoin} {
			t.Run(c.name+"/"+task, func(t *testing.T) {
				cfg, env, bao, s := workerSetup(t, task)
				s.put(c.path, c.content)
				before := s.files()
				doc := runFacts(t, cfg, env)
				if doc.Outcome != runresult.Refused || doc.Worker == nil || doc.Worker.Reason != c.reason || doc.Message == "" {
					t.Fatalf("document %+v, worker %+v, want the reason %s", doc, doc.Worker, c.reason)
				}
				if !mapsEqual(before, s.files()) || bao.joinReads != 0 {
					t.Error("the refused machine was changed, or its join secret was read")
				}
			})
		}
	}
}

func TestWorkerJoinsWithTheSettingsOfEveryNodeAndShowsNoSecret(t *testing.T) {
	cfg, env, _, s := workerSetup(t, TaskWorkerJoin)
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded {
		t.Fatalf("document %+v", doc)
	}
	f := s.files()
	if f["etc/rancher/k3s/registries.yaml"] != "mirrors: {}\n" || f["etc/rancher/k3s/join"] != testSecret+"\n" || f[workerClaim[1:]] != testUID+"\n" {
		t.Errorf("files %v", f)
	}
	for _, want := range []string{"server: https://10.0.0.11:6443", "node-name: arm-1", "- machines.openova.io/joined=true:NoSchedule",
		"- machines.openova.io/joined=arm-1", "disable-default-registry-endpoint: true", "- image-gc-high-threshold=70",
		"- feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true"} {
		if !strings.Contains(f["etc/rancher/k3s/config.yaml"], want) {
			t.Errorf("config.yaml has no %q:\n%s", want, f["etc/rancher/k3s/config.yaml"])
		}
	}
	info, err := os.Stat(filepath.Join(s.root, "etc/rancher/k3s/join"))
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the file of the join secret has the mode %v", info.Mode())
	}
	out, err := json.Marshal(doc)
	must(t, err)
	if secret := testSecret[len(testSecret)-23:]; strings.Contains(s.sent(), secret) || strings.Contains(string(out), secret) {
		t.Error("the join secret stands on a command line or in the result document")
	}
}

// An installer that is not the one the registry's manifest names never runs.
func TestWorkerJoinRunsOnlyTheInstallerOfTheRegistry(t *testing.T) {
	cfg, env, _, s := workerSetup(t, TaskWorkerJoin)
	s.put("added", "echo changed on the way\n")
	doc := runFacts(t, cfg, env)
	if doc.Outcome == runresult.Succeeded || !strings.Contains(doc.Message, "Fetch the installer") {
		t.Fatalf("document %+v", doc)
	}
	if strings.Contains(s.sent(), "INSTALL_K3S_EXEC") {
		t.Error("an installer with another checksum ran")
	}
}

// An installer that fails may print the join secret. No message shows a part of
// it, also not where the text is cut in the middle of the secret.
func TestWorkerFailedJoinShowsNoSecret(t *testing.T) {
	part := testSecret[len(testSecret)-16:]
	for name, said := range map[string]string{
		"whole":                   "token " + testSecret + " refused",
		"cut in front":            testSecret + strings.Repeat("y", 504),
		"cut at the longest text": strings.Repeat("y", maxOutput-8) + part + strings.Repeat("y", 16),
	} {
		t.Run(name, func(t *testing.T) {
			cfg, env, _, s := workerSetup(t, TaskWorkerJoin)
			s.said = said
			doc := runFacts(t, cfg, env)
			if doc.Outcome != runresult.Failed || !strings.Contains(doc.Message, "Install and start the agent") {
				t.Fatalf("document %+v", doc)
			}
			if strings.Contains(doc.Message, part[:8]) || strings.Contains(doc.Message, part[8:]) {
				t.Errorf("the message shows a part of the join secret: %s", doc.Message)
			}
		})
	}
}

// A join may break off at every one of its steps; the next run finishes it, and
// a removal takes everything off whatever the join had done.
func TestWorkerBrokenOffJoinIsFinishedAndIsRemovable(t *testing.T) {
	for _, at := range []string{"mkdir -p " + workerK3sDir, "sysctl -q", "registries.yaml", "config.yaml", workerSecret + ".new", "-o " + workerInstall, "INSTALL_K3S_EXEC"} {
		for _, next := range []string{TaskWorkerJoin, TaskWorkerLeave} {
			t.Run(at+"/"+next, func(t *testing.T) {
				cfg, env, _, s := workerSetup(t, TaskWorkerJoin)
				clean := s.files()
				s.stop = at
				if doc := runFacts(t, cfg, env); doc.Outcome == runresult.Succeeded || strings.Contains(doc.Message, testSecret) {
					t.Fatalf("the broken-off join gave %+v", doc)
				}
				s.stop = ""
				cfg.Task = next
				if doc := runFacts(t, cfg, env); doc.Outcome != runresult.Succeeded {
					t.Fatalf("%s after it gave %+v", next, doc)
				}
				if next == TaskWorkerLeave && !mapsEqual(clean, s.files()) {
					t.Errorf("left over: %v", s.files())
				}
			})
		}
	}
}

func TestWorkerSecretOfAnotherFormIsNotWritten(t *testing.T) {
	hash := testSecret[:67]
	for name, secret := range map[string]string{"lasting agent token": hash + "::node:0123456789abcdef", "server token": hash + "::server:0123456789abcdef",
		"no hash of the CA": "abcdef.0123456789abcdef", "two lines": testSecret + "\nx", "empty": ""} {
		t.Run(name, func(t *testing.T) {
			cfg, env, bao, s := workerSetup(t, TaskWorkerJoin)
			bao.join = map[string]string{"token": secret}
			before := s.files()
			doc := runFacts(t, cfg, env)
			if doc.Outcome != runresult.Refused || doc.Worker == nil || doc.Worker.Reason != ReasonJoinSecret || !mapsEqual(before, s.files()) {
				t.Errorf("document %+v, worker %+v", doc, doc.Worker)
			}
		})
	}
}

func TestWorkerLeavesAndIsForgotten(t *testing.T) {
	cfg, env, _, s := workerSetup(t, TaskWorkerJoin)
	before := s.files()
	run := func(task string, want runresult.Outcome) {
		t.Helper()
		cfg.Task = task
		if doc := runFacts(t, cfg, env); doc.Outcome != want {
			t.Fatalf("%s gave %+v, want %s", task, doc, want)
		}
	}
	run(TaskWorkerJoin, runresult.Succeeded)
	run(TaskWorkerForget, runresult.Refused) // the login stays while the machine is a worker
	run(TaskWorkerLeave, runresult.Succeeded)
	if !mapsEqual(before, s.files()) {
		t.Errorf("the machine has %v", s.files())
	}
	run(TaskWorkerLeave, runresult.Succeeded) // a second run finds nothing to do
	run(TaskWorkerForget, runresult.Succeeded)
	for path := range s.files() {
		if strings.Contains(path, "catalyst") || strings.Contains(path, "passwd") {
			t.Errorf("the login left %s", path)
		}
	}
}

// joinedStandIn is a machine that joined, its disk before the join, and the
// setup for its removal. A link puts /var/lib on another disk of the machine.
func joinedStandIn(t *testing.T, link bool) (Config, Env, *standIn, map[string]string) {
	t.Helper()
	cfg, env, _, s := workerSetup(t, TaskWorkerJoin)
	if link {
		must(t, os.Mkdir(filepath.Join(s.root, "data"), 0o750))
		must(t, os.Rename(filepath.Join(s.root, "var/lib"), filepath.Join(s.root, "data/lib")))
		must(t, os.Symlink(filepath.Join(s.root, "data/lib"), filepath.Join(s.root, "var/lib")))
	}
	before := s.files()
	if doc := runFacts(t, cfg, env); doc.Outcome != runresult.Succeeded {
		t.Fatalf("the join gave %+v", doc)
	}
	cfg.Task = TaskWorkerLeave
	return cfg, env, s, before
}

// A volume that is still mounted below the kubelet's folder keeps its data: the
// removal stops before the uninstaller, which removes that folder, and goes on
// once the machine restarted.
func TestWorkerLeaveStopsAtAMountedVolume(t *testing.T) {
	for name, c := range map[string]struct {
		link bool
		lib  string // where /var/lib is
	}{"plain": {false, "var/lib"}, "behind a symbolic link": {true, "data/lib"}} {
		t.Run(name, func(t *testing.T) {
			cfg, env, s, before := joinedStandIn(t, c.link)
			const volume = "/kubelet/pods/p/volumes/data"
			s.mount("var/lib"+volume, "ext4", "file", "the owner's data", true)
			doc := runFacts(t, cfg, env)
			if doc.Outcome != runresult.Failed || !strings.Contains(doc.Message, "a volume is still mounted at "+s.root+"/"+c.lib+volume) {
				t.Errorf("with a mounted volume: %+v", doc)
			}
			files := s.files()
			for _, f := range []string{c.lib + volume + "/file", workerClaim[1:], "usr/local/bin/k3s-agent-uninstall.sh", "usr/local/bin/k3s-killall.sh"} {
				if files[f] == "" {
					t.Errorf("%s is gone while the volume is mounted", f)
				}
			}
			if t.Failed() {
				return
			}
			s.restart()
			if _, ok := s.files()["active"]; ok {
				t.Error("the agent runs again after the restart")
			}
			if doc := runFacts(t, cfg, env); doc.Outcome != runresult.Succeeded || !mapsEqual(before, s.files()) {
				t.Errorf("after the restart: %+v, files %v", doc, s.files())
			}
		})
	}
}

// Two volumes, one mounted over the other: K3s's script unmounts the upper one
// and empties the path, which then shows the lower one. The removal stops before
// that script and goes on once the machine restarted.
func TestWorkerLeaveStopsAtAVolumeOverAnother(t *testing.T) {
	const pod = "var/lib/kubelet/pods/p"
	for name, c := range map[string]struct {
		link  bool
		upper string
	}{
		"at the same path":      {false, pod + "/volumes/data"},
		"above it":              {false, pod},
		"behind a symlink":      {true, pod + "/volumes/data"},
		"at the kubelet's root": {false, "var/lib/kubelet"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, env, s, before := joinedStandIn(t, c.link)
			s.mount(pod+"/volumes/data", "ext4", "file", "the owner's data", false)
			s.mount(c.upper, "tmpfs", "other", "x", false)
			doc := runFacts(t, cfg, env)
			if doc.Outcome != runresult.Failed || !strings.Contains(doc.Message, "a volume is mounted over another one at ") {
				t.Errorf("the removal gave %+v", doc)
			}
			if _, ok := s.files()["active"]; ok {
				t.Error("the agent still runs")
			}
			s.restart()
			if doc := runFacts(t, cfg, env); doc.Outcome != runresult.Succeeded || !mapsEqual(before, s.files()) {
				t.Errorf("after the restart: %+v, files %v", doc, s.files())
			}
			kept := 0
			must(t, filepath.WalkDir(s.off, func(p string, d os.DirEntry, err error) error {
				if err != nil || d.Name() != "file" {
					return err
				}
				b, err := os.ReadFile(p) //nolint:gosec // G304: a file of the test's own folder
				if string(b) == "the owner's data" {
					kept++
				}
				return err
			}))
			if kept != 1 {
				t.Errorf("the lower volume is there %d times", kept)
			}
		})
	}
}

// A volume that can be unmounted does not hold the removal up, and keeps its data.
func TestWorkerLeaveUnmountsAVolume(t *testing.T) {
	cfg, env, s, before := joinedStandIn(t, false)
	path := "var/lib/kubelet/pods/p/volumes/data"
	s.mount(path, "ext4", "file", "the owner's data", false)
	if doc := runFacts(t, cfg, env); doc.Outcome != runresult.Succeeded || !mapsEqual(before, s.files()) {
		t.Errorf("document %+v, files %v", doc, s.files())
	}
	kept, err := os.ReadFile(filepath.Join(s.off, strings.ReplaceAll(s.root+"/"+path, "/", "_"), "file")) //nolint:gosec // G304: a file of the test's own folder
	if err != nil || string(kept) != "the owner's data" {
		t.Errorf("the volume has %q (%v)", kept, err)
	}
}

// Cilium leaves the control groups of the machine mounted below /run/cilium:
// they are unmounted, the deepest first, before a file is removed.
func TestWorkerLeaveUnmountsTheFolderOfTheClusterNetwork(t *testing.T) {
	const groups = "run/cilium/cgroupv2"
	for _, busy := range []bool{false, true} {
		cfg, env, s, before := joinedStandIn(t, false)
		s.mount(groups, "cgroup2", "cgroup.procs", "1", busy)
		s.mount(groups+"/inner", "cgroup2", "cgroup.procs", "1", false)
		if busy {
			doc := runFacts(t, cfg, env)
			if doc.Outcome != runresult.Failed || !strings.Contains(doc.Message, s.root+"/"+groups+" is still mounted") {
				t.Errorf("with a busy mount: %+v", doc)
			}
			files := s.files()
			for _, f := range []string{groups + "/cgroup.procs", workerClaim[1:], "usr/local/bin/k3s", "usr/local/bin/k3s-agent-uninstall.sh", "etc/rancher/k3s/config.yaml"} {
				if files[f] == "" {
					t.Errorf("%s is gone after the refusal", f)
				}
			}
			s.restart()
		}
		if doc := runFacts(t, cfg, env); doc.Outcome != runresult.Succeeded || !mapsEqual(before, s.files()) {
			t.Errorf("busy %v: %+v, files %v", busy, doc, s.files())
		}
	}
}

func TestWorkerLeaveDoesNotTouchAnotherCluster(t *testing.T) {
	cfg, env, _, s := workerSetup(t, TaskWorkerLeave)
	s.put("var/lib/rancher/k3s/server/db", "x")
	before := s.files()
	if doc := runFacts(t, cfg, env); doc.Outcome != runresult.Refused || !mapsEqual(before, s.files()) {
		t.Errorf("document %+v", doc)
	}
}

func TestWorkerNeedsAPinnedHostKeyAndTheMachineOfTheInventory(t *testing.T) {
	cfg, env, _, s := workerSetup(t, TaskWorkerJoin)
	pins := cfg.PinnedHostKeys
	cfg.PinnedHostKeys = nil
	if doc := runFacts(t, cfg, env); doc.Outcome != runresult.Refused {
		t.Errorf("without a pin: %+v", doc)
	}
	cfg.PinnedHostKeys = []runresult.HostKey{{Type: pins[0].Type, SHA256: "SHA256:" + strings.Repeat("A", 43)}}
	if doc := runFacts(t, cfg, env); doc.Outcome != runresult.IdentityMismatch {
		t.Errorf("with another pin: %+v", doc)
	}
	if s.sent() != "" {
		t.Errorf("commands were sent: %s", s.sent())
	}
}

func TestWorkerArguments(t *testing.T) {
	plan := WorkerPlan{UID: testUID, Node: "arm-1", Servers: []string{"10.0.0.11:6443"}, K3sVersion: "v1.35.10+k3s1",
		RegistryHost: "harbor.t99.omani.works", NodeArtifacts: "node-artifacts", Registries: []byte("x"), SecretVersion: 1, Encryption: EncryptionIPsec}
	args := func(task string, change func(*WorkerPlan)) []string {
		p := plan
		p.Servers = slices.Clone(plan.Servers)
		change(&p)
		b, err := json.Marshal(p)
		must(t, err)
		return []string{"--task=" + task, "--mode=ssh", "--machine=acme/ledger-db-1", "--run=machine-ops/arm-1", "--address=10.0.0.5",
			"--os-family=ubuntu", "--os-version=24.04", "--openbao-address=https://bao.example.test", "--worker=" + string(b),
			"--evidence-endpoint=https://s3.example.test", "--evidence-region=us-east-1", "--evidence-bucket=machine-evidence",
			"--evidence-prefix=acme/ledger-db-1/arm-1/"}
	}
	for _, task := range workerTasks {
		cfg, err := ParseArgs(args(task, func(*WorkerPlan) {}))
		if err != nil || cfg.Worker.Node != "arm-1" {
			t.Errorf("%s: %v, %+v", task, err, cfg.Worker)
		}
	}
	for name, change := range map[string]func(*WorkerPlan){
		"encryption": func(p *WorkerPlan) { p.Encryption = "none" },
		"uid":        func(p *WorkerPlan) { p.UID = "x" }, "node": func(p *WorkerPlan) { p.Node = "a;b" },
		"server": func(p *WorkerPlan) { p.Servers[0] = "api.example.test:6443" }, "no server": func(p *WorkerPlan) { p.Servers = nil },
		"version": func(p *WorkerPlan) { p.K3sVersion = "latest" }, "registry": func(p *WorkerPlan) { p.RegistryHost = "a b" },
		"artifacts":  func(p *WorkerPlan) { p.NodeArtifacts = "a b" },
		"registries": func(p *WorkerPlan) { p.Registries = nil }, "secret": func(p *WorkerPlan) { p.SecretVersion = 0 },
	} {
		if _, err := ParseArgs(args(TaskWorkerJoin, change)); err == nil {
			t.Errorf("a plan with a wrong %s was accepted", name)
		}
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

package firstboot

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/nodesshtrust"
)

// The removal: which disk it may write, what it takes away, what it says.

func (s *standIn) erased() bool {
	return slices.ContainsFunc(s.cmds, func(l string) bool { return strings.HasPrefix(l, zeroStep) })
}

// notErased removes with --erase-data and wants a refusal that holds want.
func (s *standIn) notErased(want string) {
	s.t.Helper()
	s.cmds = nil
	out, err := s.m.remove(context.Background(), true)
	if s.erased() {
		s.t.Fatalf("a disk this program did not prepare was written: %v", out)
	}
	if err == nil {
		s.t.Fatalf("no error: %v", out)
	}
	text := strings.Join(out, "\n")
	if !strings.Contains(text, `"state":"refused"`) || !strings.Contains(text, want) || !strings.Contains(text, `"repair":"`) {
		s.t.Errorf("the finding does not say %q, or not what to do: %s", want, text)
	}
}

// The erasing broke off, and another disk of the same size answers to the name.
func TestAfterABrokenEraseOnlyTheSameDiskIsWritten(t *testing.T) {
	const sys = "/sys/class/block/nvme0n1"
	for name, c := range map[string]struct {
		change func(*standIn)
		want   string
	}{
		"partitions of somebody else": {func(s *standIn) {
			for _, p := range []string{"p1", "p2", "p3"} {
				s.put(sys+p+"/uevent", "PARTNAME=somebody\n")
			}
		}, "did not make"},
		"another installation's table": {func(s *standIn) { s.put(sys+"/ptuuid", "another-table") }, "partition table"},
		"another disk":                 {func(s *standIn) { s.put(sys+"/wwid", "eui.another") }, "eui.another"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			s.ready(testPlan(diskA))
			s.install()
			s.failing = zeroStep
			if _, err := s.m.remove(context.Background(), true); err == nil {
				t.Fatal("no error")
			}
			s.failing = ""
			c.change(s)
			s.dirty("nvme0n1", 5<<20)
			s.notErased(c.want)
		})
	}
}

// Wherever the removal breaks off, the next one ends it, on the same disk.
func TestABrokenRemovalIsEndedByTheNext(t *testing.T) {
	for n := 0; ; n++ {
		s := newStandIn(t)
		before := s.state("/proc", "/sys", "/usr/local")
		s.ready(testPlan(diskA, diskB))
		s.install()
		s.dirty("nvme0n1", 5<<20)
		s.cmds, s.stopAt = nil, n
		_, err := s.m.remove(context.Background(), true)
		s.stopAt = -1
		if err == nil {
			if n < 20 {
				t.Fatalf("only %d places were tried", n)
			}
			return
		}
		at := s.cmds[len(s.cmds)-1]
		if out, err := s.m.remove(context.Background(), true); err != nil {
			t.Fatalf("broken off at %d (%s): %v, %v", n, at, out, err)
		}
		if d := diff(before, s.state("/proc", "/sys", "/usr/local")); d != nil {
			t.Fatalf("broken off at %d (%s), this is left: %v", n, at, d)
		}
	}
}

// The data was kept; now a disk of another installation of this program, of
// the same size, answers to the name.
func TestTheDiskOfAnotherInstallationIsNotErased(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	_, err := s.m.remove(context.Background(), false)
	s.must(err)
	s.put("/sys/class/block/nvme0n1p2/fsuuid", "of-another-installation")
	s.notErased("of-another-installation")
}

// A record of a program that did not write the disk's identity down is proven
// by the file systems it made, and by nothing less.
func TestARecordWithoutTheDisksIdentity(t *testing.T) {
	older := func(formatted bool) *standIn {
		s := newStandIn(t)
		s.ready(testPlan(diskA))
		var rec map[string]any
		s.must(json.Unmarshal([]byte(s.read(machineRecord)), &rec))
		delete(rec, "machine")
		d := rec["disks"].([]any)[0].(map[string]any)
		delete(d, "table")
		delete(d, "hardware")
		if !formatted {
			for _, p := range d["parts"].([]any) {
				delete(p.(map[string]any), "formatted")
			}
		}
		data, err := json.Marshal(rec)
		s.must(err)
		s.put(machineRecord, string(data))
		return s
	}
	s := older(true)
	if out, err := s.m.remove(context.Background(), true); err != nil || !s.erased() {
		t.Errorf("its own disk was not erased: %v, %v", out, err)
	}
	s = older(true)
	s.put("/sys/class/block/nvme0n1p1/fsuuid", "of-another-installation")
	s.notErased("of-another-installation")
	older(false).notErased("names nothing")
}

func TestARecordOfAnotherMachineRemovesNothing(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	s.put("/etc/machine-id", "another\n")
	before := s.state()
	s.notErased("another machine")
	if s.cmds != nil {
		t.Errorf("these ran: %v", s.cmds)
	}
	if d := diff(before, s.state()); d != nil {
		t.Errorf("changed: %v", d)
	}
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || !strings.Contains(err.Error(), "another machine") {
		t.Errorf("the preparation goes on with it: %v", err)
	}
}

// Another disk with the same names in its table came between the claim and
// the first formatting.
func TestAnotherTableIsNotFormatted(t *testing.T) {
	s := newStandIn(t)
	s.failing = "mkfs.ext4"
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil {
		t.Fatal("no error")
	}
	s.failing = ""
	s.put("/sys/class/block/nvme0n1/ptuuid", "another-table")
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || s.formats != nil {
		t.Fatalf("formatted %v: %v", s.formats, err)
	}
}

// A removal broke off, and a preparation is asked for: a second cluster on
// half a removal would keep what the record says is deleted.
func TestNoPreparationWhileARemovalIsOpen(t *testing.T) {
	for n := 0; ; n++ {
		s := newStandIn(t)
		s.ready(testPlan(diskA))
		s.install()
		s.cmds, s.stopAt = nil, n
		_, err := s.m.remove(context.Background(), false)
		s.stopAt = -1
		if err == nil {
			return
		}
		if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || !strings.Contains(err.Error(), "machine-remove") {
			t.Fatalf("broken off at %d (%s): %v", n, s.cmds[len(s.cmds)-1], err)
		}
	}
}

// The first boot stops after it placed its document: the content is another.
func TestTheSecretsOfAFirstBootThatStoppedAreRemoved(t *testing.T) {
	b, _, _, s0 := documentBoot(t)
	b.doc = nil
	b.docBody = func() ([]byte, error) { return s0.object, nil }
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	b.root, b.values = s.root, filepath.Join(s.root, defaultValues)
	if _, err := runBoot(context.Background(), b, ""); err == nil {
		t.Fatal("the boot had no content and ran")
	}
	if !s.m.filled(stagingDir) {
		t.Fatal("the boot stopped before it placed anything")
	}
	_, err := s.m.remove(context.Background(), true)
	s.must(err)
	for _, dir := range []string{stagingDir, filepath.Dir(sealStaged)} {
		if s.m.exists(dir) {
			t.Errorf("%s is left", dir)
		}
	}
}

// What the first boot and the kit write outside the folders of k3s.
func TestTheFilesOfTheKitAreRemoved(t *testing.T) {
	places := []string{stagingDir + "/values.json", sealStaged, "/etc/resolv.new", "/var/lib/openova/coraza-filter/x.wasm",
		"/etc/apt/apt.conf.d/20auto-upgrades", "/etc/apt/apt.conf.d/20auto-upgrades.dpkg-tmp",
		"/etc/apt/apt.conf.d/52unattended-upgrades-catalyst", "/etc/apt/apt.conf.d/52unattended-upgrades-catalyst.dpkg-tmp"}
	for _, erase := range []bool{false, true} {
		s := newStandIn(t)
		s.ready(testPlan(diskA))
		s.install()
		for _, p := range places {
			s.put(p, "of the cluster")
		}
		_, err := s.m.remove(context.Background(), erase)
		s.must(err)
		for _, p := range places {
			if s.m.exists(p) {
				t.Errorf("%s is left", p)
			}
		}
	}
}

func TestWhatCannotBeRemovedIsNamed(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	s.failing = "ip link delete cilium_host"
	out, err := s.m.remove(context.Background(), true)
	if err == nil || !strings.Contains(strings.Join(out, "\n"), `"check":"left","state":"refused","subject":"cilium_host"`) {
		t.Errorf("%v, %v", out, err)
	}
}

// The scripts k3s leaves behind take the owner's own network away by pattern:
// they are deleted as files, and what is left to do is done without a shell.
func TestTheRemovalRunsNoScript(t *testing.T) {
	for _, erase := range []bool{false, true} {
		s := newStandIn(t) // it fails the test at any shell and at any program by its path
		s.ready(testPlan(diskA))
		s.install()
		s.rules = strings.Replace(s.rules, "COMMIT", "-A FORWARD -j CNI-FORWARD\n-A FORWARD -m comment --comment \"flannel of the owner\" -j ACCEPT\nCOMMIT", 1)
		s.put("/etc/yum.repos.d/rancher-k3s-common.repo", "of the owner")
		s.put("/run/netns/cni-owner", "")
		s.cmds = nil
		_, err := s.m.remove(context.Background(), erase)
		s.must(err)
		for _, p := range []string{"/usr/local/bin/k3s-killall.sh", "/usr/local/bin/k3s-uninstall.sh", wants + "/k3s.service", "/etc/systemd/system/k3s.service"} {
			if s.m.exists(p) {
				t.Errorf("%s is left", p)
			}
		}
		for _, p := range []string{"/etc/yum.repos.d/rancher-k3s-common.repo", "/run/netns/cni-owner"} {
			if !s.m.exists(p) {
				t.Errorf("%s of the owner is gone", p)
			}
		}
		if !strings.Contains(s.rules, "CNI-FORWARD") || !strings.Contains(s.rules, "flannel of the owner") || strings.Contains(s.rules, "CILIUM_") {
			t.Errorf("packet rules: %q", s.rules)
		}
		if i, j := slices.Index(s.cmds, "systemctl stop k3s"), slices.Index(s.cmds, "systemctl disable k3s"); i < 0 || j < i {
			t.Errorf("k3s is not stopped and then switched off: %v", s.cmds)
		}
	}
}

// Stopping k3s leaves the programs that held its containers alive.
func TestOnlyTheShimsOfK3sAreEnded(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	const bin = shimsDir + "/0123abcd/bin"
	runs := func(pid, program string, there bool) {
		if there {
			s.put(program, "a program")
		}
		s.must(os.MkdirAll(filepath.Join(s.root, "/proc", pid), 0o750))
		s.must(os.Symlink(filepath.Join(s.root, program), filepath.Join(s.root, "/proc", pid, "exe")))
	}
	runs("4711", bin+"/containerd-shim-runc-v2", true)
	runs("4712", bin+"/containerd-shim-runc-v2", true)
	runs("5001", "/usr/bin/containerd-shim-runc-v2", true)
	runs("5002", "/var/lib/rancher-of-the-owner/k3s/data/x/bin/containerd-shim-runc-v2", true)
	runs("5003", bin+"/another", true)
	runs("5004", shimsDir+"/of-a-container/bin/containerd-shim-runc-v2", false) // the same path, no such file here
	var killed []int
	s.m.kill = func(pid int) error {
		killed = append(killed, pid)
		return os.RemoveAll(filepath.Join(s.root, "/proc", strconv.Itoa(pid)))
	}
	_, err := s.m.remove(context.Background(), true)
	s.must(err)
	if !slices.Equal(killed, []int{4711, 4712}) {
		t.Errorf("ended: %v", killed)
	}
}

// One that does not end holds the data: the run stops before it deletes.
func TestAShimThatStaysStopsTheRemoval(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	const program = shimsDir + "/0123abcd/bin/containerd-shim-runc-v2"
	s.put(program, "a program")
	s.must(os.MkdirAll(filepath.Join(s.root, "/proc/4711"), 0o750))
	s.must(os.Symlink(filepath.Join(s.root, program), filepath.Join(s.root, "/proc/4711/exe")))
	before := s.state("/proc", "/sys", catalystDir)
	if _, err := s.m.remove(context.Background(), true); err == nil || !strings.Contains(err.Error(), "still ending") {
		t.Fatalf("%v", err)
	}
	if d := diff(before, s.state("/proc", "/sys", catalystDir)); d != nil {
		t.Errorf("deleted or changed: %v", d)
	}
}

// The cluster made sshd trust its keys. The removal does not touch the owner's
// way in, and it does not say that nothing is left.
func TestTheSSHTrustThatStaysIsNamed(t *testing.T) {
	const included = "Include " + nodesshtrust.DropIn + "\nPort 22\n"
	for name, main := range map[string]string{"read by the machine's own line": "Include /etc/ssh/sshd_config.d/*.conf\nPort 22\n", "read by the platform's line": included} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			s.put(nodesshtrust.MainFile, main)
			s.ready(testPlan(diskA))
			s.install()
			var places []string
			for _, file := range nodesshtrust.Files("one", "a principal", []string{"a key"}) {
				s.put(file.Path, string(file.Body))
				places = append(places, file.Path)
			}
			if main == included {
				s.put(nodesshtrust.KeptMain, "Port 22\n")
				places = append(places, nodesshtrust.KeptMain, nodesshtrust.MainFile)
			}
			before := map[string]string{}
			for _, p := range places {
				before[p] = s.read(p)
			}
			s.cmds = nil
			for _, erase := range []bool{false, true} {
				out, err := s.m.remove(context.Background(), erase)
				s.must(err)
				text, last := strings.Join(out, "\n"), out[len(out)-1]
				for _, p := range places {
					if s.read(p) != before[p] || !strings.Contains(last, p) {
						t.Errorf("%s was changed, or the last line does not name it: %s", p, last)
					}
				}
				if strings.Contains(last, nothingLeft) || !strings.Contains(text, "for the logins one") || !strings.Contains(text, "sshd -t") || strings.Contains(text, "a key") {
					t.Errorf("%s", text)
				}
				if strings.Contains(text, "never delete that file") != (main == included) {
					t.Errorf("the line in %s: %s", nodesshtrust.MainFile, text)
				}
			}
			if slices.ContainsFunc(s.cmds, func(l string) bool { return strings.Contains(l, "ssh") }) {
				t.Errorf("sshd was touched: %v", s.cmds)
			}
		})
	}
}

// Principals of the owner without the platform's files are not the platform's.
func TestTheOwnersOwnSSHIsNotNamed(t *testing.T) {
	s := newStandIn(t)
	s.put(nodesshtrust.MainFile, "TrustedUserCAKeys /etc/ssh/of-the-owner.pub\n")
	s.put(nodesshtrust.PrincipalsDir+"/root", "of the owner")
	before := s.state("/proc", "/sys", "/usr/local")
	s.ready(testPlan(diskA))
	s.install()
	out, err := s.m.remove(context.Background(), true)
	s.must(err)
	if d := diff(before, s.state("/proc", "/sys", "/usr/local")); d != nil || !strings.HasSuffix(out[len(out)-1], nothingLeft) {
		t.Errorf("%v, %v", d, out)
	}
}

const updates = "/etc/apt/apt.conf.d/20auto-upgrades"

func TestTheOwnersUpdatesComeBack(t *testing.T) {
	s := newStandIn(t)
	s.put(updates, "of the owner")
	s.must(os.Chmod(filepath.Join(s.root, updates), 0o600))
	before := s.state("/proc", "/sys", "/usr/local")
	s.ready(testPlan(diskA))
	s.install()
	s.put(updates, "of the cluster")
	_, err := s.m.remove(context.Background(), true)
	s.must(err)
	if d := diff(before, s.state("/proc", "/sys", "/usr/local")); d != nil {
		t.Errorf("%v", d)
	}
}

// A machine that an older program prepared: nobody wrote the owner's file down.
func TestAFileNobodyWroteDownIsNamed(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	rec, err := s.m.loadRecord()
	s.must(err)
	rec.Files = slices.DeleteFunc(rec.Files, func(k keptFile) bool { return k.Path == updates })
	s.must(s.m.save(rec))
	s.put(updates, "of the cluster")
	s.ready(testPlan(diskA)) // a cluster runs: what stands there now is not the owner's
	out, err := s.m.remove(context.Background(), true)
	s.must(err)
	if text := strings.Join(out, "\n"); !strings.Contains(text, `"subject":"`+updates+`"`) || strings.Contains(text, "nothing of the cluster is left") {
		t.Errorf("%s", text)
	}
}

// The word where the owner, not this program, put it.
func TestTheRemovalEndsWhereverTheWordStands(t *testing.T) {
	const q = "GRUB_CMDLINE_LINUX="
	for name, c := range map[string]struct{ line, want string }{
		"alone":                 {q + `"` + kernelWord + `"`, q + `""`},
		"first":                 {q + `"` + kernelWord + ` console=tty0"`, q + `"console=tty0"`},
		"between":               {q + `"console=tty0 ` + kernelWord + ` quiet"`, q + `"console=tty0 quiet"`},
		"written twice":         {q + `"console=tty0 ` + kernelWord + " " + kernelWord + `"`, q + `"console=tty0"`},
		"a remark behind":       {q + `"console=tty0 ` + kernelWord + `" # mine: ` + kernelWord, q + `"console=tty0" # mine: ` + kernelWord},
		"in single quotes":      {q + `'console=tty0 ` + kernelWord + `'`, q + `'console=tty0'`},
		"without quotes":        {q + kernelWord, q},
		"part of another word":  {q + `"console=tty0 x` + kernelWord + `0"`, q + `"console=tty0 x` + kernelWord + `0"`},
		"a mark in the value":   {q + `"console=tty0 a#b ` + kernelWord + `"`, q + `"console=tty0 a#b"`},
		"the line lies further": {"  " + q + `"console=tty0 ` + kernelWord + `"`, "  " + q + `"console=tty0"`},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			if name == "alone" || name == "without quotes" { // the owner had no word of his own there
				s.put("/etc/default/grub", q+"\"\"\n")
				s.put("/proc/cmdline", "BOOT_IMAGE=/vmlinuz-6.6.0-test root=UUID=aa ro\n")
				s.put(testMenu, strings.Replace(oldMenu, " console=tty0", "", 1))
			}
			s.versionOne()
			_, err := s.m.prepare(context.Background(), testPlan(diskA))
			s.must(err)
			s.restart()
			s.ready(testPlan(diskA))
			s.put("/etc/default/grub", c.line+"\n")
			out, err := s.m.remove(context.Background(), true)
			if err != nil {
				t.Fatalf("the removal does not end: %v", err)
			}
			if got := s.read("/etc/default/grub"); got != c.want+"\n" {
				t.Errorf("%q, want %q", got, c.want)
			}
			if clean := strings.Contains(out[len(out)-1], "nothing of the cluster is left"); clean == slices.Contains(strings.Fields(s.read(testMenu)), kernelWord) {
				t.Errorf("%q, and the menu is %q", out[len(out)-1], s.read(testMenu))
			}
		})
	}
}

// A menu that cannot be written keeps the word: the machine starts as it runs.
func TestAMenuThatCannotBeWrittenIsNamedAndTheRemovalEnds(t *testing.T) {
	s := newStandIn(t)
	s.versionOne()
	_, err := s.m.prepare(context.Background(), testPlan(diskA))
	s.must(err)
	s.restart()
	s.ready(testPlan(diskA))
	s.badMenu = true
	out, err := s.m.remove(context.Background(), true)
	s.must(err)
	if text := strings.Join(out, "\n"); !strings.Contains(text, `"subject":"`+testMenu+`"`) || strings.Contains(text, "nothing of the cluster is left") {
		t.Errorf("%s", text)
	}
	if !strings.Contains(s.read(testMenu), "root=UUID=aa") {
		t.Error("the bad menu was taken")
	}
}

// The word stands in a comment of the menu's source, or behind a line of it.
func TestTheWordInACommentIsNotTheOwners(t *testing.T) {
	for _, text := range []string{"# " + kernelWord + " is what containers want\nGRUB_CMDLINE_LINUX=\"console=tty0\"\n", "GRUB_DISTRIBUTOR=\"" + kernelWord + "\"\nGRUB_CMDLINE_LINUX=\"console=tty0\"\n"} {
		s := newStandIn(t)
		s.versionOne()
		s.put("/etc/default/grub", text)
		before := s.state("/proc", "/sys", "/usr/local")
		s.must(s.m.check(context.Background(), testPlan(diskA), nil).refusal())
		if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err != nil {
			t.Fatalf("the check takes the machine, the preparation does not: %v", err)
		}
		s.restart()
		s.ready(testPlan(diskA))
		_, err := s.m.remove(context.Background(), true)
		s.must(err)
		if d := diff(before, s.state("/proc", "/sys", "/usr/local")); d != nil {
			t.Errorf("%v", d)
		}
	}
}

// The menu has the word and its source has not: the next kernel package writes
// the menu anew.
func TestAWordTheNextMenuLosesIsStated(t *testing.T) {
	s := newStandIn(t)
	s.oneStart()
	s.put(testMenu, strings.Replace(oldMenu, "console=tty0", "console=tty0 "+kernelWord, 1))
	if x := s.controlGroups(); x.State != findingStated || !strings.Contains(x.Repair, "/etc/default/grub") {
		t.Errorf("%+v", x)
	}
	s.put("/etc/default/grub", "GRUB_CMDLINE_LINUX=\"console=tty0 "+kernelWord+"\"\n")
	if x := s.controlGroups(); x.State != findingOK {
		t.Errorf("%+v", x)
	}
}

// One run at a time: the first boot is a run too, and it changes nothing while
// another one is at work.
func TestTheFirstBootWaitsForNoRemoval(t *testing.T) {
	b, _, _ := newTestBoot(t, newLogServer(t, 200).URL, nil)
	given(t, b)
	other, err := os.Open(b.root)
	if err != nil {
		t.Fatal(err)
	}
	if err := flock(other); err != nil {
		t.Fatal(err)
	}
	if _, err := runBoot(context.Background(), b, "v1"); err == nil || !strings.Contains(err.Error(), "another run") {
		t.Errorf("a first boot ran while a removal held the machine: %v", err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	// And it holds the machine itself while it runs.
	b.docBody = func() ([]byte, error) {
		if unlock, err := (&machine{root: b.root}).lock(); err == nil {
			unlock()
			t.Error("a removal could start while the first boot runs")
		}
		return nil, fs.ErrInvalid
	}
	if _, err := runBoot(context.Background(), b, "v1"); err == nil {
		t.Error("no error")
	}
}

// The owner's own settings stay as they are; one that undoes a limit is named.
func TestAnOwnersLowerLimitIsNamedAndStays(t *testing.T) {
	const file, text = "/etc/sysctl.d/99-inotify.conf", "fs.inotify.max_user_watches = 8192\nfs.inotify.max_user_instances=99999\n"
	s := newStandIn(t)
	s.put(file, text)
	named := 0
	for _, x := range s.m.check(context.Background(), testPlan(diskA), nil) {
		if x.Check == "file-watch-limits" && x.Subject == file && x.State == findingStated {
			named++
		}
	}
	if named != 1 {
		t.Errorf("named %d times", named)
	}
	s.ready(testPlan(diskA))
	s.install()
	_, err := s.m.remove(context.Background(), true)
	s.must(err)
	if s.read(file) != text {
		t.Errorf("%q", s.read(file))
	}
}

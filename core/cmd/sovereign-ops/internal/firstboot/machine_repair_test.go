package firstboot

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const mountPoint = kubeletDir + "/pods/one/volumes/pvc-one"

// useMenu makes text the menu of a machine with control groups version 1.
func (s *standIn) useMenu(text string) {
	s.versionOne()
	s.put(testMenu, text)
}

// The menu the machine starts from holds words /etc/default/grub does not.
func TestANewMenuThatLosesAWordIsNotTakenAndNothingChanges(t *testing.T) {
	for name, extra := range map[string]string{
		"volume group": "rd.lvm.lv=vg/root", "file system": "rootfstype=ext4", "a flag": "nokaslr", "twice": "earlycon earlycon",
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			s.put("/proc/cmdline", "BOOT_IMAGE=/vmlinuz-6.6.0-test root=UUID=aa ro console=tty0 "+extra+"\n")
			s.useMenu(strings.Replace(oldMenu, "console=tty0", "console=tty0 "+extra, 1))
			before := s.state()
			_, err := s.m.prepare(context.Background(), testPlan(diskA))
			if err == nil || !strings.Contains(err.Error(), strings.Fields(extra)[0]) || !strings.Contains(err.Error(), "GRUB_CMDLINE_LINUX") {
				t.Errorf("the lost word is not named: %v", err)
			}
			if d := diff(before, s.state()); d != nil {
				t.Errorf("the machine was changed: %v", d)
			}
		})
	}
}

func TestANewMenuWithAnotherWordIsNotTaken(t *testing.T) {
	s := newStandIn(t)
	s.versionOne()
	s.put("/etc/default/grub", "GRUB_CMDLINE_LINUX=\"console=tty0 panic=1\"\n")
	before := s.state()
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || !strings.Contains(err.Error(), "panic=1") {
		t.Errorf("%v", err)
	}
	if d := diff(before, s.state()); d != nil {
		t.Errorf("the machine was changed: %v", d)
	}
}

// Which entry starts by default, and what it needs, must be plain.
func TestAMenuThatIsNotUnderstoodIsRefused(t *testing.T) {
	const other = "menuentry 'new' --id new {\n linux /vmlinuz-7.0.0-never root=UUID=aa ro console=tty0\n initrd /initramfs-6.6.0-test.img\n}\n"
	for name, c := range map[string]struct{ menu, env, reason string }{
		"no initrd in the entry":     {strings.Replace(oldMenu, "  initrd /initramfs-6.6.0-test.img\n", "", 1) + other, "", "no initrd"},
		"initrd is not there":        {strings.Replace(oldMenu, "/initramfs-6.6.0-test.img", "/initramfs-gone.img", 1), "", "not there"},
		"first is another kernel":    {other + oldMenu, "", "vmlinuz-7.0.0-never"},
		"saved is another kernel":    {"set default=\"${saved_entry}\"\n" + oldMenu + other, "saved_entry=new\n", "vmlinuz-7.0.0-never"},
		"saved is no entry":          {"set default=\"${saved_entry}\"\n" + oldMenu, "saved_entry=gone\n", "no entry"},
		"once another":               {oldMenu, "next_entry=0\n", "next start only"},
		"a menu starts by default":   {"submenu 'more' {\n" + other + "}\n" + oldMenu, "", "a menu, not an entry"},
		"the default is not clear":   {"set default=\"0\"\nset default=\"1\"\n" + oldMenu + oldMenu, "", "not clear"},
		"two kernels in one entry":   {strings.Replace(oldMenu, "  initrd", "  linux /vmlinuz-6.6.0-test root=UUID=aa\n  initrd", 1), "", "two kernels"},
		"other words than it runs":   {strings.Replace(oldMenu, "console=tty0", "console=ttyS0", 1), "", "console=tty0"},
		"another root than it runs":  {strings.Replace(oldMenu, "UUID=aa", "UUID=bb", 1), "", "root=UUID=aa"},
		"an entry without a kernel":  {"menuentry 'x' {\n fwsetup\n}\n" + oldMenu, "", "no kernel"},
		"a default behind a program": {"set default=\"$chosen\"\n" + oldMenu, "", "not clear"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			s.useMenu(c.menu)
			s.put("/boot/vmlinuz-7.0.0-never", "x")
			if c.env != "" {
				s.put("/boot/grub2/grubenv", "# GRUB Environment Block\n"+c.env)
			}
			before := s.state()
			for range 2 {
				_, err := s.m.prepare(context.Background(), testPlan(diskA))
				if err == nil || !strings.Contains(err.Error(), c.reason) {
					t.Errorf("%v", err)
				}
			}
			if d := diff(before, s.state()); d != nil {
				t.Errorf("the machine was changed: %v", d)
			}
		})
	}
}

// The menus systems write: a saved entry by its identifier, one inside a menu.
func TestTheDefaultEntryIsFound(t *testing.T) {
	head := "if [ \"${next_entry}\" ] ; then\n   set default=\"${next_entry}\"\n   set next_entry=\nelse\n   set default=\"${saved_entry}\"\nfi\nfunction load_video {\n  insmod all_video\n}\n"
	one := "menuentry 'System (6.6.0-test)' --class os $menuentry_id_option 'os-6.6.0-test' {\n\tload_video\n\tlinux\t/vmlinuz-6.6.0-test root=UUID=aa ro console=tty0 \n\tinitrd\t/initramfs-6.6.0-test.img\n}\n"
	for name, c := range map[string]struct{ menu, saved string }{
		"by identifier":    {head + "menuentry 'x' {\n}\n" + one, "os-6.6.0-test"},
		"by title":         {head + "menuentry 'x' {\n}\n" + one, "System (6.6.0-test)"},
		"by number":        {head + "menuentry 'x' {\n}\n" + one, "1"},
		"nothing saved":    {head + one, ""},
		"inside of a menu": {head + "submenu 'more' $menuentry_id_option 'more' {\n" + one + "}\n", "more>os-6.6.0-test"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			s.useMenu(c.menu)
			s.put("/boot/grub2/grubenv", "saved_entry="+c.saved+"\n")
			if err := s.m.check(context.Background(), testPlan(diskA), nil).refusal(); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestTheOldMenuAndTheMountTableAreKeptBesideTheNew(t *testing.T) {
	s := newStandIn(t)
	s.versionOne()
	fstab := s.read("/etc/fstab")
	s.put("/etc/fstab.before-kube", "of somebody else")
	before := s.state("/proc", "/sys", "/usr/local")
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err != nil {
		t.Fatal(err)
	}
	if s.read(testMenu+".before-kube") != oldMenu {
		t.Error("the old menu is not kept")
	}
	if s.read("/etc/fstab.before-kube-2") != fstab || s.read("/etc/fstab.before-kube") != "of somebody else" {
		t.Error("the old mount table is not kept, or somebody's copy was written over")
	}
	s.restart()
	s.ready(testPlan(diskA))
	if _, err := s.m.remove(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if d := diff(before, s.state("/proc", "/sys", "/usr/local")); d != nil {
		t.Errorf("this is left: %v", d)
	}
}

func TestTheKeyOfTheSecretStoreIsKeptWithTheData(t *testing.T) {
	const key = catalystDir + "/seal/openbao-seal-1.key"
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	s.put(key, "key")
	out, err := s.m.remove(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !s.m.exists(key) || !strings.Contains(strings.Join(out, "\n"), catalystDir+"/seal") {
		t.Errorf("the key is gone, or the owner is not told: %v", out)
	}
	if s.m.exists(catalystDir + "/variables.env") {
		t.Error("the installation's variables are left")
	}
	out, err = s.m.remove(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if s.m.exists(catalystDir) || !strings.Contains(strings.Join(out, "\n"), "deleted with the data") {
		t.Errorf("the key is left, or the owner is not told: %v", out)
	}
}

func TestTheClustersLineLeavesTheHostsFile(t *testing.T) {
	s := newStandIn(t)
	const own = "127.0.0.1 localhost\n192.0.2.5 printer # of the owner\n"
	s.ready(testPlan(diskA))
	s.install()
	s.put("/etc/hosts", own+"192.0.2.77 registry.example.test # managed by bp-self-sovereign-cutover registry-pivot (#5007) — DO NOT EDIT\n")
	if _, err := s.m.remove(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if got := s.read("/etc/hosts"); got != own {
		t.Errorf("%q", got)
	}
}

func TestAMountTableThatCannotBeReadIsNeverWritten(t *testing.T) {
	s := newStandIn(t)
	s.unreadable("/etc/fstab")
	_, err := s.m.prepare(context.Background(), testPlan(diskA))
	// A table that was written is a file again: the link is gone.
	if link, linkErr := os.Readlink(filepath.Join(s.root, "/etc/fstab")); err == nil || linkErr != nil || link != "fstab" {
		t.Fatalf("%v; the table now: %q (%v) %s", err, link, linkErr, s.read("/etc/fstab"))
	}
}

func TestAReloadThatBrokeOffIsDoneByTheNextRun(t *testing.T) {
	s := newStandIn(t)
	s.broken["systemctl reload NetworkManager"] = true
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil {
		t.Fatal("no error")
	}
	delete(s.broken, "systemctl reload NetworkManager")
	s.cmds = nil
	s.ready(testPlan(diskA))
	if !slices.Contains(s.cmds, "systemctl reload NetworkManager") {
		t.Fatal("ready, and NetworkManager never read the file")
	}
}

func TestADiskThatIsBusyForAMomentIsReadAgain(t *testing.T) {
	s := newStandIn(t)
	s.broken["blockdev --rereadpt "+diskA] = true
	s.m.sleep = func(context.Context, time.Duration) error {
		delete(s.broken, "blockdev --rereadpt "+diskA)
		return nil
	}
	s.ready(testPlan(diskA))
}

func TestTheRemovalEndsAfterTheOwnerEditedTheKernelLine(t *testing.T) {
	s := newStandIn(t)
	s.versionOne()
	p := testPlan(diskA)
	_, err := s.m.prepare(context.Background(), p)
	s.must(err)
	s.restart()
	s.ready(p)
	s.put("/etc/default/grub", strings.Replace(s.read("/etc/default/grub"), kernelWord, kernelWord+" quiet", 1))
	if _, err = s.m.remove(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if got := s.read("/etc/default/grub"); strings.Contains(got, kernelWord) || !strings.Contains(got, `"console=tty0 quiet"`) {
		t.Errorf("%q", got)
	}
	if got := s.read(testMenu); strings.Contains(got, kernelWord) || !strings.Contains(got, "quiet") {
		t.Errorf("%q", got)
	}
}

// controlGroups is the one finding of the check about control groups.
func (s *standIn) controlGroups() finding {
	s.t.Helper()
	f := s.m.check(context.Background(), testPlan(diskA), nil)
	i := slices.IndexFunc(f, func(x finding) bool { return x.Check == "control-groups" })
	if i < 0 {
		s.t.Fatal("no finding about control groups")
	}
	return f[i]
}

// restartsOnVersionTwo starts the machine again; only its menu can give it
// version 2.
func (s *standIn) restartsOnVersionTwo() {
	s.t.Helper()
	s.versionOne()
	s.restart()
	if !s.m.exists("/sys/fs/cgroup/cgroup.controllers") {
		s.t.Fatal("the machine that was ready came back with version 1")
	}
}

// A removal took the word out of the menu, and the machine was not restarted:
// it still runs version 2, and its next start would bring version 1.
func TestAMachineThatLosesVersionTwoWithItsNextStartIsNotReady(t *testing.T) {
	s := newStandIn(t)
	s.versionOne()
	p := testPlan(diskA)
	before := s.state("/proc", "/sys", "/usr/local")
	_, err := s.m.prepare(context.Background(), p)
	s.must(err)
	s.restart()
	s.ready(p)
	_, err = s.m.remove(context.Background(), true)
	s.must(err)

	if x := s.controlGroups(); x.State != findingChange || !strings.Contains(x.Reason, "lacks") {
		t.Errorf("%+v", x)
	}
	s.ready(p) // in this one run, without a restart
	if !strings.Contains(s.read(testMenu), kernelWord) || !strings.Contains(s.read("/etc/default/grub"), kernelWord) {
		t.Error("the word is not in the menu and its source")
	}
	if s.read(testMenu+".before-kube") != oldMenu {
		t.Error("the old menu is not kept")
	}
	if x := s.controlGroups(); x.State != findingOK {
		t.Errorf("%+v", x)
	}
	s.restartsOnVersionTwo()
	s.ready(p)
	if _, err := s.m.remove(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if d := diff(before, s.state("/proc", "/sys", "/usr/local")); d != nil {
		t.Errorf("this is left: %v", d)
	}
}

// oneStart makes it a machine whose word was typed at the boot prompt.
func (s *standIn) oneStart() {
	s.put("/proc/cmdline", strings.TrimSpace(s.read("/proc/cmdline"))+" "+kernelWord+"\n")
}

// The menu for the next start is judged as strictly as the one for a restart.
func TestTheWordOfOneStartIsNotWrittenIntoAMenuThatDiffers(t *testing.T) {
	for name, c := range map[string]struct {
		reason string
		make   func(*standIn)
	}{
		"the new menu differs": {"root=UUID=aa", func(s *standIn) { s.badMenu = true }},
		"the menu starts another kernel": {"7.0.0", func(s *standIn) {
			s.put(testMenu, strings.Replace(oldMenu, "/vmlinuz-6.6.0-test", "/vmlinuz-7.0.0-test", 1))
		}},
		"its program is missing": {"grub2-mkconfig", func(s *standIn) {
			s.must(os.Remove(filepath.Join(s.root, "/usr/bin/grub2-mkconfig")))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			s.oneStart()
			c.make(s)
			before := s.state()
			if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || !strings.Contains(err.Error(), c.reason) {
				t.Errorf("%v", err)
			}
			if d := diff(before, s.state()); d != nil {
				t.Errorf("the machine was changed: %v", d)
			}
		})
	}
}

func TestARunThatBrokeOffBeforeTheMenuIsFinishedOnVersionTwo(t *testing.T) {
	for n := 0; ; n++ {
		s := newStandIn(t)
		s.oneStart()
		before := s.state("/proc", "/sys", "/usr/local")
		s.stopAt = n
		_, err := s.m.prepare(context.Background(), testPlan(diskA))
		if err == nil {
			break
		}
		s.stopAt = -1
		s.ready(testPlan(diskA))
		s.restartsOnVersionTwo()
		if _, err := s.m.remove(context.Background(), true); err != nil {
			t.Fatal(err)
		}
		if d := diff(before, s.state("/proc", "/sys", "/usr/local")); d != nil {
			t.Fatalf("broken off at %d, this is left: %v", n, d)
		}
	}
}

// Nothing is written where the next start brings version 2 already, and where
// the menu cannot be read the owner is told and not refused.
func TestTheMenuIsLeftAloneWhenVersionTwoStays(t *testing.T) {
	with := func(word string) string { return strings.Replace(oldMenu, "console=tty0", "console=tty0 "+word, 1) }
	for name, c := range map[string]struct {
		typed       bool
		menu, state string
	}{
		"the system's default":                {false, oldMenu, findingOK},
		"the system's default, no menu":       {false, "", findingOK},
		"the system's default, menu apart":    {false, "blscfg\n", findingOK},
		"the word is in the menu":             {true, with(kernelWord), findingStated},
		"the word in another form":            {true, with(hierarchyKey + "yes"), findingStated},
		"the word, and the menu lies apart":   {true, "blscfg\n", findingStated},
		"the word in the menu from now on":    {false, with(kernelWord), findingOK},
		"the last word of the line is for it": {true, with(hierarchyKey + "0 " + kernelWord), findingStated},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			s.put(testMenu, c.menu)
			if c.typed {
				s.oneStart()
			}
			source := s.read("/etc/default/grub")
			if x := s.controlGroups(); x.State != c.state {
				t.Errorf("%+v", x)
			}
			s.ready(testPlan(diskA))
			if s.read(testMenu) != c.menu || s.read("/etc/default/grub") != source || s.m.exists(testMenu+".before-kube") {
				t.Error("the menu or its source was written")
			}
		})
	}
}

// The mirror case: the owner's menu asks for version 1 from the next start on.
func TestAMenuThatAsksForVersionOneIsRefused(t *testing.T) {
	for _, typed := range []bool{false, true} {
		for _, value := range []string{"0", "no", "false"} {
			s := newStandIn(t)
			s.put(testMenu, strings.Replace(oldMenu, "console=tty0", "console=tty0 "+hierarchyKey+value, 1))
			if typed {
				s.oneStart()
			}
			before := s.state()
			if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || !strings.Contains(err.Error(), hierarchyKey+value) {
				t.Errorf("%v %s: %v", typed, value, err)
			}
			if d := diff(before, s.state()); d != nil {
				t.Errorf("the machine was changed: %v", d)
			}
		}
	}
}

// A kernel before 5.14 has no cgroup.kill.
func TestTheContainersAreEndedOnEveryKernel(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	const procs = "/sys/fs/cgroup/kubepods.slice/pod-one/box/cgroup.procs"
	s.put(procs, "4711\n4712\n")
	s.broken["umount "+mountPoint] = true // while a container holds it
	var killed []int
	s.m.kill = func(pid int) error {
		if killed = append(killed, pid); len(killed) == 2 {
			s.put(procs, "")
			delete(s.broken, "umount "+mountPoint)
		}
		return nil
	}
	if _, err := s.m.remove(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(killed, []int{4711, 4712}) {
		t.Errorf("ended: %v", killed)
	}
}

func TestTheNetworksRefusedNameOthersThatAreFree(t *testing.T) {
	s := newStandIn(t)
	old := s.m.addrs
	s.m.addrs = func() ([]netip.Addr, error) {
		l, err := old()
		return append(l, netip.MustParseAddr("10.42.7.7")), err
	}
	s.routes += "10.96.128.0/20 via 192.0.2.1 dev eth0 table 77\n"
	err := s.m.check(context.Background(), testPlan(diskA), nil).refusal()
	if err == nil {
		t.Fatal("the owner's own way in would be cut off")
	}
	for _, want := range []string{"10.42.0.0/16 meets 10.42.7.7/32", "10.96.0.0/16 meets 10.96.128.0/20", "10.43.0.0/16 for the Pods"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q is missing: %v", want, err)
		}
	}
}

func TestTwoRunsAtOnceDoNotMix(t *testing.T) {
	s := newStandIn(t)
	p := testPlan(diskA)
	other, err := os.Open(s.root)
	s.must(err)
	defer func() { _ = other.Close() }()
	s.must(flock(other))
	before := s.state()
	if _, err := s.m.prepare(context.Background(), p); err == nil || !strings.Contains(err.Error(), "another run") {
		t.Errorf("prepare: %v", err)
	}
	if _, err := s.m.remove(context.Background(), true); err == nil || !strings.Contains(err.Error(), "another run") {
		t.Errorf("remove: %v", err)
	}
	if d := diff(before, s.state()); d != nil {
		t.Errorf("changed: %v", d)
	}
}

func TestTheRecordGoesLast(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	s.addMount("8:9", "/usr/local/bin/sovereign-ops", "/dev/other") // the last step but one fails
	if _, err := s.m.remove(context.Background(), true); err == nil {
		t.Fatal("no error")
	}
	if !s.m.exists(machineRecord) || s.m.exists(catalystDir+"/variables.env") {
		t.Error("the record went before the rest")
	}
	s.must(s.umount("/usr/local/bin/sovereign-ops"))
	if _, err := s.m.remove(context.Background(), true); err != nil || s.m.exists(catalystDir) {
		t.Errorf("%v", err)
	}
}

func TestTheNetworksProgramsLeaveTheMachinesCard(t *testing.T) {
	s := newStandIn(t)
	s.must(os.WriteFile(filepath.Join(s.root, "/usr/bin/tc"), nil, 0o700)) // #nosec G306 -- a program has to be one that can run
	s.ready(testPlan(diskA))
	s.install()
	s.filters = []string{
		"filter protocol all pref 1 bpf chain 0 handle 0x1 cil_from_netdev-eth0 direct-action not_in_hw id 9",
		"filter protocol all pref 7 bpf chain 0 handle 0x1 of_the_owner direct-action not_in_hw id 10",
	}
	if _, err := s.m.remove(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if len(s.filters) != 1 || !strings.Contains(s.filters[0], "of_the_owner") {
		t.Errorf("%v", s.filters)
	}
}

func TestTheMachinesOwnFirstLogStays(t *testing.T) {
	s := newStandIn(t)
	s.put(nodeLog, "of the owner\n")
	s.ready(testPlan(diskA))
	if out, err := s.m.remove(context.Background(), true); err != nil || strings.Contains(strings.Join(out, "\n"), nodeLog) {
		t.Fatalf("%v, %v", out, err)
	}
	if s.read(nodeLog) != "of the owner\n" {
		t.Error("the owner's log is gone")
	}
}

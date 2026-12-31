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

package convert

// How the hermetic test (hermetic_test.go) boots the converted guest and reads
// its serial console. These parts carry no build tag, so that their tests run
// with every go test, without qemu.

import (
	"bytes"
	"errors"
	"io/fs"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The deadlines of signing in on the serial console: the login prompt, the root
// shell's prompt after signing in, and the line of the interface.
//
// They are the same under both accelerators. They were set for KVM, and they
// hold for software emulation with a wide margin. The CI runners have no
// /dev/kvm, so all 11 boots of this guest recorded there in December 2026 ran
// under TCG: the login prompt appeared 27 to 78 seconds after the kernel
// started, by the guest's clock, which under TCG keeps the host's time. The
// root prompt and the interface line followed within seconds. The three runs
// among them that failed did not fail on time: see console.
const (
	loginDeadline = 20 * time.Minute
	shellDeadline = 5 * time.Minute
	linkDeadline  = 2 * time.Minute
)

// guestBoot is how the guest is booted: the accelerator, why it was chosen, the
// qemu arguments that depend on it and the deadlines of signing in.
type guestBoot struct {
	accel, why         string
	accelArgs          []string
	login, shell, link time.Duration
}

// planGuestBoot chooses the accelerator from the result of opening /dev/kvm for
// reading and writing: KVM when it opened, software emulation (TCG) otherwise.
func planGuestBoot(kvm error) guestBoot {
	b := guestBoot{login: loginDeadline, shell: shellDeadline, link: linkDeadline}
	if kvm == nil {
		b.accel, b.why = "kvm", "/dev/kvm opened for reading and writing"
		b.accelArgs = []string{"-machine", "q35,accel=kvm"}
		return b
	}
	b.accel, b.why = "tcg", "/dev/kvm absent: software emulation"
	if !errors.Is(kvm, fs.ErrNotExist) {
		b.why = "/dev/kvm not usable (" + kvm.Error() + "): software emulation"
	}
	// One host thread per virtual CPU (multi-threaded TCG) and two virtual CPUs,
	// so that systemd's parallel start is not serialised on one emulated CPU.
	// qemu refuses -accel next to -machine accel=. qemu64 is the model the guest
	// was measured booting with under TCG.
	b.accelArgs = []string{"-machine", "q35", "-accel", "tcg,thread=multi", "-smp", "2", "-cpu", "qemu64"}
	return b
}

// qemuArgs is the qemu command line that boots the raw disk with one virtio
// network card of the address mac and the serial console on standard input and
// output.
func (b guestBoot) qemuArgs(raw, mac string) []string {
	return append(slices.Clone(b.accelArgs), "-m", "1024",
		"-display", "none", "-serial", "stdio", "-monitor", "none",
		"-nic", "user,model=virtio-net-pci,mac="+mac,
		"-drive", "file="+raw+",format=raw,if=virtio",
		// The guest-agent channel. The conversion installs qemu-guest-agent and
		// starts it at first boot; its service waits for this port, and without
		// it systemd gives up after 90 seconds and fails the service.
		"-device", "virtio-serial",
		"-chardev", "null,id=qga0",
		"-device", "virtserialport,chardev=qga0,name=org.qemu.guest_agent.0")
}

// The text of each step of signing in, looked for by console.next.
var (
	// loginPrompt is getty's prompt, "localhost login: ".
	loginPrompt = regexp.MustCompile(`\S+ login: `)
	// shellPrompt is the root shell's prompt, "root@localhost:~# ".
	shellPrompt = regexp.MustCompile(`root@\S+# `)
)

// linkLine matches the line of "ip -o link show" for the interface name with
// the address mac.
func linkLine(name, mac string) *regexp.Regexp {
	return regexp.MustCompile(`\d+: ` + regexp.QuoteMeta(name) + `: [^\n]*link/ether ` + regexp.QuoteMeta(mac))
}

// console is the output of the serial console, read while the guest runs.
//
// The guest's first-boot scripts write to the same console as getty and the
// shell, so a prompt is often followed at once by their lines. On 14 and 16
// December the test looked for a prompt only at the very end of the output,
// once a second: a firstboot line printed within that second hid
// "localhost login: " or "root@localhost:~# ", and the test then waited out its
// whole deadline (20 or 5 minutes) for a prompt that had already appeared.
// So each step looks for its text anywhere after the previous step's text.
type console struct {
	mu  sync.Mutex
	out bytes.Buffer
	// done is the length of the output, carriage returns removed, that the
	// steps so far have read.
	done int
}

func (c *console) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.Write(p)
}

func (c *console) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

// next reports whether re matches the output after the previous step's match,
// carriage returns removed, and if so marks the output up to the end of the
// match as read.
func (c *console) next(re *regexp.Regexp) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	text := strings.ReplaceAll(c.out.String(), "\r", "")
	m := re.FindStringIndex(text[c.done:])
	if m == nil {
		return false
	}
	c.done += m[1]
	return true
}

var kvmAbsent = &fs.PathError{Op: "open", Path: "/dev/kvm", Err: fs.ErrNotExist}

func TestAccelKVMKeepsTheMachineAndAddsTheGuestAgentChannel(t *testing.T) {
	b := planGuestBoot(nil)
	if b.accel != "kvm" {
		t.Fatalf("the accelerator is %q, want kvm", b.accel)
	}
	want := []string{"-machine", "q35,accel=kvm", "-m", "1024",
		"-display", "none", "-serial", "stdio", "-monitor", "none",
		"-nic", "user,model=virtio-net-pci,mac=52:54:00:aa:bb:cc",
		"-drive", "file=/work/linux.raw,format=raw,if=virtio",
		"-device", "virtio-serial",
		"-chardev", "null,id=qga0",
		"-device", "virtserialport,chardev=qga0,name=org.qemu.guest_agent.0"}
	if got := b.qemuArgs("/work/linux.raw", "52:54:00:aa:bb:cc"); !reflect.DeepEqual(got, want) {
		t.Fatalf("the qemu arguments are\n%q\nwant\n%q", got, want)
	}
}

func TestAccelSoftwareEmulationWhenKVMCannotBeOpened(t *testing.T) {
	denied := &fs.PathError{Op: "open", Path: "/dev/kvm", Err: fs.ErrPermission}
	for _, tc := range []struct {
		kvm error
		why string
	}{
		{kvmAbsent, "/dev/kvm absent: software emulation"},
		{denied, "/dev/kvm not usable (open /dev/kvm: permission denied): software emulation"},
	} {
		b := planGuestBoot(tc.kvm)
		if b.accel != "tcg" || b.why != tc.why {
			t.Errorf("with %v the accelerator is %q because %q, want tcg because %q", tc.kvm, b.accel, b.why, tc.why)
		}
		args := strings.Join(b.qemuArgs("/work/linux.raw", "52:54:00:aa:bb:cc"), " ")
		for _, part := range []string{"-machine q35 -accel tcg,thread=multi -smp 2 -cpu qemu64 -m 1024",
			"-device virtserialport,chardev=qga0,name=org.qemu.guest_agent.0"} {
			if !strings.Contains(args, part) {
				t.Errorf("the qemu arguments %q lack %q", args, part)
			}
		}
		if strings.Contains(args, "accel=") {
			t.Errorf("the qemu arguments %q set the accelerator twice; qemu refuses -accel with -machine accel=", args)
		}
	}
}

func TestDeadlinesHoldTheMeasuredBootUnderBothAccelerators(t *testing.T) {
	// The slowest of the 11 measured boots under TCG showed the login prompt
	// 78 seconds after the kernel started.
	const slowestLoginPrompt = 78 * time.Second
	for _, b := range []guestBoot{planGuestBoot(nil), planGuestBoot(kvmAbsent)} {
		if b.login != 20*time.Minute || b.shell != 5*time.Minute || b.link != 2*time.Minute {
			t.Errorf("under %s the deadlines are %s, %s and %s, want 20m0s, 5m0s and 2m0s", b.accel, b.login, b.shell, b.link)
		}
		if b.login < 10*slowestLoginPrompt {
			t.Errorf("under %s the login deadline %s is less than ten times the slowest measured prompt, %s", b.accel, b.login, slowestLoginPrompt)
		}
	}
}

// Serial-console output of the CI runs, byte for byte, with lines in between
// left out.
const (
	// The login prompt of the run that failed on 16 December (pull request
	// 10645, commit bf9fdcda): a firstboot line follows it on the same line.
	failedLogin = "\r\r\nDebian GNU/Linux 12 localhost ttyS0\r\n\r\n" +
		"localhost login: [   33.746560] firstboot.sh[309]: Get:8 https://deb.debian.org/debian bookworm/main amd64 Packages [8790 kB]\r\n" +
		"[   36.069504] firstboot.sh[309]: Get:9 https://deb.debian.org/debian bookworm/main Translation-en [6107 kB]\r\n"
	// The root prompt of the run that failed on 16 December (pull request
	// 10645, commit 47c96e10): the same, after signing in.
	failedShell = "localhost login: root\r\r\n" +
		"Linux localhost 6.1.0-54-amd64 #1 SMP PREEMPT_DYNAMIC Debian 6.1.190-1 (2026-10-16) x86_64\r\n" +
		"permitted by applicable law.\r\n" +
		"[   33.358052] firstboot.sh[309]: Get:3 https://deb.debian.org/debian bookworm InRelease [151 kB]\r\n" +
		"\x1b[?2004hroot@localhost:~# [   33.858295] firstboot.sh[309]: Get:4 https://deb.debian.org/debian bookworm-updates InRelease [55.4 kB]\r\n" +
		"[   33.997042] firstboot.sh[309]: Get:5 https://deb.debian.org/debian bookworm-backports InRelease [59.4 kB]\r\n"
	// The interface listing of a run that passed (pull request 10589, commit
	// f89af618, second attempt).
	listing = "\x1b[?2004hroot@localhost:~# ip -o link show\r\n" +
		"\x1b[?2004l\r1: lo: <LOOPBACK,UP,LOWER_UP> mtu 65536 qdisc noqueue state UNKNOWN mode DEFAULT group default qlen 1000\\    link/loopback 00:00:00:00:00:00 brd 00:00:00:00:00:00\r\n" +
		"2: mig0: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 qdisc fq_codel state UP mode DEFAULT group default qlen 1000\\    link/ether 52:54:00:aa:bb:cc brd ff:ff:ff:ff:ff:ff\\    altname enp0s2\r\n" +
		"\x1b[?2004hroot@localhost:~# [   36.046333] firstboot.sh[309]: Get:10 https://deb.debian.org/debian bookworm-updates/main Sources [3288 B]\r\n"
)

func TestConsoleSeesEachPromptWhenFirstbootWritesRightAfterIt(t *testing.T) {
	// The waits of 14 and 16 December looked for these at the end of the
	// output, and missed both prompts.
	for text, before := range map[string]*regexp.Regexp{
		failedLogin: regexp.MustCompile(`login: ?$`),
		failedShell: regexp.MustCompile(`root@[^\n]*# ?$`),
	} {
		if before.MatchString(strings.ReplaceAll(text, "\r", "")) {
			t.Fatalf("%s matches the end of %q: the output does not show the failure", before, text)
		}
	}

	var c console
	cut := strings.Index(failedLogin, "localhost login") + len("localhost log")
	_, _ = c.Write([]byte(failedLogin[:cut]))
	if c.next(loginPrompt) {
		t.Fatal("the login prompt was seen before it was written in full")
	}
	_, _ = c.Write([]byte(failedLogin[cut:]))
	if c.next(shellPrompt) {
		t.Fatal("a shell prompt was seen before signing in")
	}
	if !c.next(loginPrompt) {
		t.Fatalf("the login prompt followed by a firstboot line was not seen in\n%s", c.String())
	}
	if c.next(loginPrompt) {
		t.Fatal("the one login prompt was seen twice")
	}

	var signIn console
	_, _ = signIn.Write([]byte(failedShell))
	if !signIn.next(loginPrompt) {
		t.Fatal("the login prompt was not seen")
	}
	if !signIn.next(shellPrompt) {
		t.Fatalf("the root prompt followed by a firstboot line was not seen in\n%s", signIn.String())
	}
	if signIn.next(shellPrompt) {
		t.Fatal("the one root prompt was seen twice")
	}

	newLink := linkLine("mig0", "52:54:00:aa:bb:cc")
	if signIn.next(newLink) {
		t.Fatal("the interface line was seen before it was listed")
	}
	_, _ = signIn.Write([]byte(listing))
	if !signIn.next(newLink) {
		t.Fatalf("the line of mig0 with the new address was not seen in\n%s", signIn.String())
	}

	var old console
	_, _ = old.Write([]byte(listing))
	if old.next(linkLine("mig0", "52:54:00:00:00:01")) || old.next(linkLine("enp0s2", "52:54:00:aa:bb:cc")) {
		t.Fatal("the listing matched the old address or the slot name")
	}
}

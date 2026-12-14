package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/vm-migration/internal/convert"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

const testNIC = "52:54:00:00:00:01=52:54:00:aa:bb:cc,ip=10.0.0.5,prefix=24,gw=10.0.0.1"

// tools records the conversion tools vmcopy runs; fail decides a tool's error.
// Its guestfish answers that the guest has none of the paths asked about, and
// keeps what the write uploads by guest path.
type tools struct {
	cmds    []convert.Cmd
	uploads map[string]string
	fail    func(c convert.Cmd) (string, error)
}

var upload = regexp.MustCompile(`^upload (".*") (".*")$`)

func (f *tools) run(_ context.Context, c convert.Cmd) ([]byte, []byte, error) {
	f.cmds = append(f.cmds, c)
	if f.fail != nil {
		if stderr, err := f.fail(c); err != nil {
			return nil, []byte(stderr), err
		}
	}
	if c.Name != "guestfish" {
		return nil, nil, nil
	}
	var stdout strings.Builder
	for _, line := range strings.Split(c.Stdin, "\n") {
		if strings.HasPrefix(line, "is-") {
			stdout.WriteString("false\n")
		}
		if m := upload.FindStringSubmatch(line); m != nil {
			local, err := strconv.Unquote(m[1])
			if err != nil {
				return nil, nil, err
			}
			guest, err := strconv.Unquote(m[2])
			if err != nil {
				return nil, nil, err
			}
			raw, err := os.ReadFile(filepath.Clean(local))
			if err != nil {
				return nil, nil, err
			}
			if f.uploads == nil {
				f.uploads = map[string]string{}
			}
			f.uploads[guest] = string(raw)
		}
	}
	return []byte(stdout.String()), nil, nil
}

// convertApp is an app that runs the tools of f in a work directory of its own,
// with one disk file; it returns the app, the disk and the result file.
func convertApp(t *testing.T, f *tools) (*app, string, string) {
	t.Helper()
	dir := t.TempDir()
	diskPath := filepath.Join(dir, "disk0")
	if err := os.WriteFile(diskPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a := newApp()
	a.workDir, a.runner = t.TempDir(), f.run
	return a, diskPath, filepath.Join(dir, "result")
}

func TestConvertAWindowsGuest(t *testing.T) {
	f := &tools{}
	a, diskPath, res := convertApp(t, f)
	code, stdout, stderr := vmcopy(t, a, "convert", "--disk", diskPath, "--guest-family", "windows", "--firmware", "efi", "--nic", testNIC+",dns=10.0.0.2", "--result-file", res)
	if code != exitOK || stdout != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	r := readResult(t, res)
	if !r.OK || r.Command != "convert" || r.Error != nil || r.Disks == nil || len(r.Disks) != 0 {
		t.Fatalf("result %+v", r)
	}
	if len(f.cmds) != 1 || f.cmds[0].Name != "virt-v2v-in-place" || !strings.Contains(strings.Join(f.cmds[0].Args, " "), "--mac 52:54:00:aa:bb:cc:ip:10.0.0.5,10.0.0.1,24,10.0.0.2") {
		t.Fatalf("commands %+v", f.cmds)
	}
	if raw, err := os.ReadFile(filepath.Join(a.workDir, "domain.xml")); err != nil || !strings.Contains(string(raw), diskPath) || !strings.Contains(string(raw), `firmware="efi"`) {
		t.Fatalf("domain.xml %s %v", raw, err)
	}
}

// The kept name is mig0, not the common ens3, so that a name written into the
// code instead of the one given fails.
func TestConvertALinuxGuestKeepsTheInterfaceName(t *testing.T) {
	f := &tools{}
	a, diskPath, res := convertApp(t, f)
	code, _, stderr := vmcopy(t, a, "convert", "--disk", diskPath, "--guest-family", "linux", "--firmware", "bios", "--nic", testNIC, "--old-ifname", "52:54:00:00:00:01=mig0", "--result-file", res)
	if code != exitOK {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if len(f.cmds) != 3 || f.cmds[1].Name != "guestfish" || f.cmds[2].Name != "guestfish" || !strings.Contains(f.cmds[2].Stdin, convert.UdevRule) {
		t.Fatalf("commands %+v", f.cmds)
	}
	if got, want := f.uploads[convert.UdevRule], "SUBSYSTEM==\"net\", ACTION==\"add\", DRIVERS==\"?*\", ATTR{address}==\"52:54:00:aa:bb:cc\", NAME=\"mig0\"\n"; got != want {
		t.Fatalf("the udev rule is %q, want %q", got, want)
	}
	if !readResult(t, res).OK {
		t.Fatal("the result is not ok")
	}
}

func TestAFailedConversionGivesItsReason(t *testing.T) {
	for stderr, reason := range map[string]result.Reason{
		"virt-v2v-in-place: error: inspection could not detect the source guest": result.GuestUnsupported,
		"virt-v2v-in-place: error: unable to rebuild initrd":                     result.ConversionFailed,
	} {
		f := &tools{fail: func(convert.Cmd) (string, error) { return stderr, errors.New("exit status 1") }}
		a, diskPath, res := convertApp(t, f)
		code, _, out := vmcopy(t, a, "convert", "--disk", diskPath, "--guest-family", "linux", "--firmware", "bios", "--nic", testNIC, "--result-file", res)
		if code != exitFail || !strings.Contains(out, string(reason)+": virt-v2v-in-place: exit status 1: ") {
			t.Fatalf("exit %d, stderr %q", code, out)
		}
		wantError(t, readResult(t, res), reason, stderr)
	}
}

func TestAMissingDiskIsAConversionFailure(t *testing.T) {
	a, _, res := convertApp(t, &tools{})
	code, _, _ := vmcopy(t, a, "convert", "--disk", filepath.Join(t.TempDir(), "none"), "--guest-family", "linux", "--firmware", "bios", "--nic", testNIC, "--result-file", res)
	if code != exitFail {
		t.Fatalf("exit %d", code)
	}
	wantError(t, readResult(t, res), result.ConversionFailed, "disk 0")
}

func TestAStoppedConversionIsATimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := &tools{fail: func(convert.Cmd) (string, error) { cancel(); return "", errors.New("signal: killed") }}
	a, diskPath, res := convertApp(t, f)
	code, _, _ := vmcopyCtx(ctx, t, a, "convert", "--disk", diskPath, "--guest-family", "windows", "--firmware", "bios", "--nic", testNIC, "--result-file", res)
	if code != exitFail {
		t.Fatalf("exit %d", code)
	}
	wantError(t, readResult(t, res), result.Timeout, "context canceled")
}

func TestConvertUsageErrorsWriteNoResult(t *testing.T) {
	good := []string{"convert", "--disk", "/dev/vdb", "--guest-family", "linux", "--firmware", "bios"}
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"no disk", []string{"convert", "--guest-family", "linux", "--firmware", "bios", "--nic", testNIC}, "--disk is required"},
		{"family", []string{"convert", "--disk", "/dev/vdb", "--guest-family", "bsd", "--firmware", "bios", "--nic", testNIC}, `--guest-family is "bsd"`},
		{"no family", []string{"convert", "--disk", "/dev/vdb", "--firmware", "bios", "--nic", testNIC}, `--guest-family is ""`},
		{"firmware", []string{"convert", "--disk", "/dev/vdb", "--guest-family", "linux", "--firmware", "uefi", "--nic", testNIC}, `--firmware is "uefi"`},
		{"no nic", good, "--nic is given 0 times"},
		{"two nics", append(good, "--nic", testNIC, "--nic", testNIC), "--nic is given 2 times"},
		{"bad nic", append(good, "--nic", "52:54:00:00:00:01=52:54:00:aa:bb:cc,ip=10.0.0.5"), "--nic: prefix is required"},
		{"two old names", append(good, "--nic", testNIC, "--old-ifname", "52:54:00:00:00:01=a", "--old-ifname", "52:54:00:00:00:01=b"), "--old-ifname is given twice"},
		{"old name on windows", []string{"convert", "--disk", "/dev/vdb", "--guest-family", "windows", "--firmware", "bios", "--nic", testNIC, "--old-ifname", "52:54:00:00:00:01=a"}, "for a linux guest only"},
		{"old name of another interface", append(good, "--nic", testNIC, "--old-ifname", "52:54:00:00:00:02=ens3"), "52:54:00:00:00:02 is not the old hardware address"},
		{"bad old name", append(good, "--nic", testNIC, "--old-ifname", "52:54:00:00:00:01=a/b"), "--old-ifname: "},
		{"disk twice", append(good, "--nic", testNIC, "--disk", "/dev/vdb"), "given twice"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &tools{}
			a, _, res := convertApp(t, f)
			code, stdout, stderr := vmcopy(t, a, append(c.args, "--result-file", res)...)
			if code != exitUsage || stdout != "" || !strings.Contains(stderr, "vmcopy convert: ") || !strings.Contains(stderr, c.want) {
				t.Fatalf("exit %d, stdout %q, stderr %q lacks %q", code, stdout, stderr, c.want)
			}
			if len(f.cmds) != 0 {
				t.Fatalf("a tool ran: %+v", f.cmds)
			}
			noFile(t, res)
		})
	}
}

func TestTheHelpOfConvert(t *testing.T) {
	code, _, stderr := vmcopy(t, newApp(), "convert", "-h")
	if code != exitOK {
		t.Fatalf("exit %d", code)
	}
	for _, flag := range []string{"-disk", "-guest-family", "-firmware", "-nic", "-old-ifname", "-result-file"} {
		if !strings.Contains(stderr, flag) {
			t.Fatalf("the help lacks %s:\n%s", flag, stderr)
		}
	}
}

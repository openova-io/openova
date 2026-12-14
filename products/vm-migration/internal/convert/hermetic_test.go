//go:build hermetic

// The hermetic test converts a real Linux guest with the tools of the worker
// image and boots it. It runs inside that image, where vmcopy, virt-v2v,
// guestfish, qemu-img and qemu-system-x86_64 are installed:
//
//	go test -c -tags hermetic -o hermetic.test ./internal/convert
//	./hermetic.test -test.run Hermetic -test.v -test.timeout 50m
//
// VMCOPY names the vmcopy binary when it is not /usr/local/bin/vmcopy.

package convert

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// The guest is a Debian 12 cloud image that lets root sign in on the serial
// console without a password, pinned by its digest and by the digest of its raw
// form.
const (
	guestURL    = "https://cloud.debian.org/images/cloud/bookworm/20261026-2643/debian-12-nocloud-amd64-20261026-2643.qcow2"
	guestSHA256 = "6e3b51890412842822d09925744543b8f60185fa73964efa7107a379457c8a20"
	rawSHA256   = "7a4e0182d5588c2e6c9ad656023b76e74f37444827f555c03d5d058cba4367a9"

	oldMAC = "52:54:00:00:00:01"
	newMAC = "52:54:00:aa:bb:cc"
	// keptName is the interface name kept: not ens3, a name the guest may take
	// by itself, so that only the udev rule can give it.
	keptName = "mig0"
)

func TestHermeticConversion(t *testing.T) {
	dir := t.TempDir()
	image := download(t, dir)

	t.Run("a linux guest boots with its interface name under the new address", func(t *testing.T) {
		raw := toRaw(t, image, filepath.Join(dir, "linux.raw"), true)
		vmcopyConvert(t, raw, "--old-ifname", oldMAC+"="+keptName)
		rule := tool(t, "guestfish", "--ro", "--format=raw", "-a", raw, "-i", "cat", UdevRule)
		if !strings.Contains(rule, `DRIVERS=="?*"`) || !strings.Contains(rule, `ATTR{address}=="`+newMAC+`"`) || !strings.Contains(rule, `NAME="`+keptName+`"`) {
			t.Fatalf("the udev rule is %q", rule)
		}
		boot(t, raw)
	})

	t.Run("a guest with a second, empty disk converts", func(t *testing.T) {
		raw := toRaw(t, image, filepath.Join(dir, "two.raw"), false)
		empty := filepath.Join(dir, "empty.raw")
		if err := os.WriteFile(empty, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(empty, 64<<20); err != nil {
			t.Fatal(err)
		}
		vmcopyConvert(t, raw, "--disk", empty)
	})
}

// download fetches the guest image into dir and checks its digest.
func download(t *testing.T, dir string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, guestURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("download the guest: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("download the guest: %s", resp.Status)
	}
	path := filepath.Join(dir, "guest.qcow2")
	f, err := os.Create(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		t.Fatalf("download the guest: %v", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != guestSHA256 {
		t.Fatalf("the guest image has sha256 %s, want %s", got, guestSHA256)
	}
	return path
}

// toRaw writes the guest as a raw disk, the form a copied disk has, and checks
// the digest of the raw form when check is set.
func toRaw(t *testing.T, image, raw string, check bool) string {
	t.Helper()
	tool(t, "qemu-img", "convert", "-f", "qcow2", "-O", "raw", image, raw)
	if !check {
		return raw
	}
	f, err := os.Open(filepath.Clean(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != rawSHA256 {
		t.Fatalf("the raw guest has sha256 %s, want %s", got, rawSHA256)
	}
	return raw
}

// vmcopyConvert runs vmcopy convert on the linux guest on raw and checks its
// exit code and its own result file, so no conversion reads another's result.
func vmcopyConvert(t *testing.T, raw string, extra ...string) {
	t.Helper()
	bin := os.Getenv("VMCOPY")
	if bin == "" {
		bin = "/usr/local/bin/vmcopy"
	}
	res := filepath.Join(t.TempDir(), "result.json")
	args := append([]string{"convert", "--disk", raw, "--guest-family", "linux", "--firmware", "bios",
		"--nic", oldMAC + "=" + newMAC + ",ip=10.0.2.15,prefix=24,gw=10.0.2.2", "--result-file", res}, extra...)
	tool(t, bin, args...)
	data, err := os.ReadFile(filepath.Clean(res))
	if err != nil {
		t.Fatal(err)
	}
	var r struct {
		OK      bool   `json:"ok"`
		Command string `json:"command"`
	}
	if err := json.Unmarshal(data, &r); err != nil || !r.OK || r.Command != "convert" {
		t.Fatalf("the result is %s (%v)", data, err)
	}
}

// tool runs a program, logs what it printed and fails the test when it fails.
func tool(t *testing.T, name string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	t.Logf("%s %s\n%s%s", name, strings.Join(args, " "), stdout.String(), stderr.String())
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return stdout.String()
}

// boot starts the guest with one virtio network card of the new address, signs
// in as root on the serial console and waits for the interface to have its old
// name: without the udev rule it would be named after its slot.
func boot(t *testing.T, raw string) {
	t.Helper()
	accel := "tcg"
	if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err == nil {
		_ = f.Close()
		accel = "kvm"
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// #nosec G204 -- the program is fixed; the disk is the test's own temporary file, passed in an argument vector, never a shell line
	cmd := exec.CommandContext(ctx, "qemu-system-x86_64", "-machine", "q35,accel="+accel, "-m", "1024",
		"-display", "none", "-serial", "stdio", "-monitor", "none",
		"-nic", "user,model=virtio-net-pci,mac="+newMAC,
		"-drive", "file="+raw+",format=raw,if=virtio")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var console console
	cmd.Stdout, cmd.Stderr = &console, &console
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
		t.Logf("the serial console:\n%s", console.String())
	}()
	console.wait(t, regexp.MustCompile(`login: ?$`), 20*time.Minute)
	say(stdin, "root\n")
	console.wait(t, regexp.MustCompile(`root@[^\n]*# ?$`), 5*time.Minute)
	say(stdin, "ip -o link show\n")
	console.wait(t, regexp.MustCompile(`\d+: `+keptName+`: [^\n]*link/ether `+newMAC), 2*time.Minute)
	say(stdin, "poweroff\n")
}

// console is the output of the serial console, read while the guest runs.
type console struct {
	mu  sync.Mutex
	out bytes.Buffer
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

// wait waits until the console output, with carriage returns removed, matches re.
func (c *console) wait(t *testing.T, re *regexp.Regexp, limit time.Duration) {
	t.Helper()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(time.Second) {
		if re.MatchString(strings.ReplaceAll(c.String(), "\r", "")) {
			return
		}
	}
	t.Fatalf("the serial console did not show %s within %s", re, limit)
}

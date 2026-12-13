package runner

import (
	"bufio"
	"context"
	"regexp"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// The task facts reads, over SSH, what identifies a machine and its operating
// system. The reads are the tasks of the playbook content/playbooks/facts.yml
// of the runner image, one read per task of the same name; a test holds the
// two in step.
const (
	FileFacts = "facts.json"
	KindFacts = "facts"
)

// commander runs one command on the machine and returns its standard output.
type commander interface {
	output(ctx context.Context, command string) (string, error)
}

// factRead is one read of the task facts: a command, and whether the file it
// reads is readable only by root.
type factRead struct {
	name    string
	command string
	root    bool
}

// factReads are the reads, in the order of the playbook.
var factReads = []factRead{
	{name: "firmwareUUID", command: "cat /sys/class/dmi/id/product_uuid", root: true},
	{name: "instanceUUID", command: "cat /var/lib/cloud/data/instance-id"},
	{name: "serial", command: "cat /sys/class/dmi/id/product_serial", root: true},
	{name: "machineID", command: "cat /etc/machine-id"},
	{name: "kernel", command: "uname -r"},
	{name: "arch", command: "uname -m"},
	{name: "osRelease", command: "cat /etc/os-release"},
}

// uuidRE is the form of a UUID. A cloud's instance identifier is kept only in
// this form: some clouds write a name of their own there, which identifies
// nothing.
var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// readFacts runs the reads. A read that fails, or that prints nothing, leaves
// its value empty. A read of a root-only file tries `sudo -n` first, then the
// command as the user.
func readFacts(ctx context.Context, c commander) (runresult.Fingerprint, runresult.OS) {
	v := map[string]string{}
	for _, r := range factReads {
		var out string
		var err error
		if r.root {
			out, err = c.output(ctx, "sudo -n "+r.command)
		}
		if !r.root || err != nil || strings.TrimSpace(out) == "" {
			out, err = c.output(ctx, r.command)
		}
		if err == nil {
			v[r.name] = out
		}
	}
	fp := runresult.Fingerprint{
		FirmwareUUID: strings.ToLower(strings.TrimSpace(v["firmwareUUID"])),
		Serial:       strings.TrimSpace(v["serial"]),
		MachineID:    strings.TrimSpace(v["machineID"]),
	}
	if id := strings.TrimSpace(v["instanceUUID"]); uuidRE.MatchString(id) {
		fp.InstanceUUID = strings.ToLower(id)
	}
	family, version := osRelease(v["osRelease"])
	return fp, runresult.OS{
		Family:  family,
		Version: version,
		Arch:    strings.TrimSpace(v["arch"]),
		Kernel:  strings.TrimSpace(v["kernel"]),
	}
}

// osRelease returns ID and VERSION_ID of an os-release file, unquoted.
func osRelease(s string) (string, string) {
	var id, version string
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		k, val, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		val = strings.Trim(val, `"'`)
		switch k {
		case "ID":
			id = val
		case "VERSION_ID":
			version = val
		}
	}
	return id, version
}

// FingerprintMismatch reports whether got is the fingerprint of another
// machine than want: some field set on both sides differs (see
// CompareFingerprint). When no field is set on both sides nothing is known and
// there is no mismatch; a caller that needs a proof asks CompareFingerprint
// whether anything was compared.
func FingerprintMismatch(want *runresult.Fingerprint, got runresult.Fingerprint) bool {
	_, mismatch := CompareFingerprint(want, got)
	return mismatch
}

// CompareFingerprint compares every field that is set on both sides, firmware
// UUID, instance UUID, serial and machine identifier, without regard to case.
// compared says that at least one field was set on both sides; mismatch says
// that at least one of them differs. A clone that kept one identifier of the
// machine it was copied from and changed another is a mismatch.
func CompareFingerprint(want *runresult.Fingerprint, got runresult.Fingerprint) (compared, mismatch bool) {
	if want == nil {
		return false, false
	}
	pairs := [][2]string{
		{want.FirmwareUUID, got.FirmwareUUID},
		{want.InstanceUUID, got.InstanceUUID},
		{want.Serial, got.Serial},
		{want.MachineID, got.MachineID},
	}
	for _, p := range pairs {
		if p[0] != "" && p[1] != "" {
			compared = true
			mismatch = mismatch || !strings.EqualFold(p[0], p[1])
		}
	}
	return compared, mismatch
}

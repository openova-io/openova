package runner

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// oscapPackage gives the package manager of an operating-system family and the package
// of the OpenSCAP scanner for one of its versions; ok is false for a family that is
// neither of the Debian nor of the RHEL family. Debian before 13 and Ubuntu before 24.04
// ship the scanner in libopenscap8; the later releases and the RHEL family in
// openscap-scanner. The playbook hardening.yml makes the same choice.
func oscapPackage(family, version string) (manager, pkg string, ok bool) {
	major, _ := strconv.Atoi(strings.SplitN(version, ".", 2)[0])
	switch family {
	case "ubuntu":
		if major < 24 {
			return "apt", "libopenscap8", true
		}
		return "apt", "openscap-scanner", true
	case "debian":
		if major < 13 {
			return "apt", "libopenscap8", true
		}
		return "apt", "openscap-scanner", true
	case "rhel", "almalinux", "oraclelinux", "rocky", "centos":
		return "dnf", "openscap-scanner", true
	}
	return "", "", false
}

// aptLockSeconds is how long apt-get waits for the dpkg lock, within the scan budget. The
// playbook hardening.yml waits as long (lock_timeout of its apt task).
const aptLockSeconds = "600"

// installCommands are the commands that install the package of the OpenSCAP scanner
// with the package manager, as root, under timeout(1) with budget seconds. apt-get waits
// up to aptLockSeconds for the dpkg lock that cloud-init, apt-daily or unattended-upgrades
// hold right after a machine boots, as dnf waits for its lock by itself.
func installCommands(manager, pkg, budget string) []string {
	if manager == "apt" {
		apt := "sudo -n timeout " + budget + " env DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=" + aptLockSeconds + " "
		return []string{apt + "update -q", apt + "install -y -q --no-install-recommends " + shellWord(pkg)}
	}
	return []string{"sudo -n timeout " + budget + " dnf install -y -q " + shellWord(pkg)}
}

// oscapArgs is the command line of the evaluation e on the machine, under timeout(1) with
// budget seconds, of the profile of the data stream ds in the work folder dir. A tailored
// evaluation reads the tailoring file of the folder. The remediating evaluation adds
// --remediate, with which oscap runs the fix the data stream holds for each selected rule
// that failed and evaluates that rule again. The playbooks hardening.yml and harden.yml
// run the same command lines.
func oscapArgs(e evaluation, dir, budget, ds, profile string, tailored bool) []string {
	args := []string{"timeout", budget, "oscap", "xccdf", "eval"}
	if e.remediate {
		args = append(args, "--remediate")
	}
	if tailored {
		args = append(args, "--tailoring-file", dir+"/"+fileTailoring)
	}
	return append(args, "--profile", profile, "--results-arf", dir+"/"+e.arf, dir+"/"+ds)
}

// fileTailoring is the name of the tailoring file of an evaluation.
const fileTailoring = "hardening.tailoring.xml"

// PatchThenHardenBudget is the time a Job that runs the patch and then the harden task on
// one machine needs at most. The patch waits for the apply of the updates and for the
// reboot command, each for its budget and the margin, and for the machine to come back,
// and runs the reads of the package lists and the checks around them, given one scan
// budget together. The harden task may install the scanner with two commands and runs
// the remediating evaluation, each for a scan budget, removes its work folder within the
// cleanup budget, and has ten minutes for the login, the copies and the fetch.
const PatchThenHardenBudget = applyBudget + commandMargin + rebootCommandBudget + commandMargin + rebootTimeout + scanBudget +
	3*scanBudget + cleanupBudget + 10*time.Minute

// hardeningSSH evaluates one profile on a machine reached over SSH and writes the ARF and
// results files of the evaluation e, as the task hardening does on a node; the evaluation
// of the task harden first applies the remediation of the data stream. It makes sure the
// OpenSCAP scanner of the distribution is installed, copies the data stream of the image,
// and the tailoring file when rules are disabled, into the work folder on the machine,
// runs the evaluation as root under a time budget, fetches the result document and
// removes the folder. The completion marker is written only once the folder is gone.
//
// A cancel stops the evaluation of the task hardening, which only reads the machine. It does
// not stop the remediation of the task harden: a fix cut halfway can leave a machine that
// nobody can log in to. That one goes on to its end or its budget, and its work folder stays
// on the machine, because oscap still reads and writes there; the message says both.
func hardeningSSH(ctx context.Context, cfg Config, env Env, e evaluation) taskResult {
	p, t := planHardening(cfg, env, e)
	if t != nil {
		return *t
	}
	manager, pkg, ok := oscapPackage(cfg.OSFamily, cfg.OSVersion)
	if !ok {
		return refused(messageNotSupported + "os family " + cfg.OSFamily)
	}
	ds, err := fsRead(env.ContentDir, cfg.ContentRelease+"/"+p.results.DataStream)
	if err != nil {
		return failed("the data stream cannot be read: %v", err)
	}
	s, t := openScan(ctx, cfg, env)
	if t != nil {
		return *t
	}
	t = ensureOscap(ctx, s, manager, pkg)
	if t == nil {
		t = s.put(ctx, p.results.DataStream, bytes.NewReader(ds), false)
	}
	tailored := len(cfg.DisabledRules) > 0
	profile := cfg.ProfileID
	if t == nil && tailored {
		profile = TailoredProfileID(cfg.ProfileID)
		tailoring := Tailoring(s.path(p.results.DataStream), cfg.ProfileID, cfg.DisabledRules, time.Now())
		t = s.put(ctx, fileTailoring, bytes.NewReader(tailoring), false)
	}
	if t == nil {
		line := shellLine(oscapArgs(e, s.dir, scanBudgetSeconds, p.results.DataStream, profile, tailored))
		if e.remediate {
			var goesOn bool
			if t, goesOn = s.unstoppedStep(ctx, "oscap", line, scanBudget, oscapResults...); goesOn {
				_ = s.close()
				return *t
			}
		} else {
			t = s.writingStep(ctx, "oscap", stoppable(line), nil, oscapResults...)
		}
	}
	if t == nil {
		t = s.fetch(ctx, e.arf, env)
	}
	if t = s.end(ctx, t); t != nil {
		return *t
	}
	return p.finish(env)
}

// ensureOscap installs the package of the OpenSCAP scanner when the machine has no oscap
// program, and checks that it has one afterwards.
func ensureOscap(ctx context.Context, s *scanSession, manager, pkg string) *taskResult {
	const probe = "command -v oscap"
	if s.step(ctx, "the search for oscap", probe, nil, nil, 0) == nil {
		return nil
	}
	if ctx.Err() != nil {
		return &taskResult{outcome: runresult.Cancelled, message: "cancelled during the search for oscap"}
	}
	for _, command := range installCommands(manager, pkg, scanBudgetSeconds) {
		if t := s.step(ctx, "the installation of "+pkg, command, nil, nil, 0); t != nil {
			return t
		}
	}
	return s.step(ctx, "the search for oscap after the installation of "+pkg, probe, nil, nil, 0)
}

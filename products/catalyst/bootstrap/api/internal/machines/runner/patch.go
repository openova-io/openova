package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// The classifications of the updates a patch applies.
const (
	ClassSecurity = "security"
	ClassBugfix   = "bugfix"
	ClassAll      = "all"
)

// The reboot policies of a patch.
const (
	RebootIfRequired = "IfRequired"
	RebootNever      = "Never"
)

var (
	classifications = []string{ClassSecurity, ClassBugfix, ClassAll}
	rebootPolicies  = []string{RebootIfRequired, RebootNever}
)

// The bounds of a patch. Every command runs under timeout(1) for scanBudget, but the
// apply of the updates, which runs for applyBudget, and the reboot command, which runs for
// rebootCommandBudget. A machine that rebooted must answer with a new boot marker within
// rebootTimeout; the output of one command is read up to maxPatchOutput and patch.log
// holds up to maxPatchLog. The certificate is signed again when less than certRenewBefore
// of it is left. commandMargin is the time the runner waits for a command past its budget.
const (
	rebootTimeout       = 15 * time.Minute
	applyBudget         = 60 * time.Minute
	rebootCommandBudget = time.Minute
	commandMargin       = time.Minute
	certRenewBefore     = 2 * time.Minute
	maxPatchOutput      = 4 << 20
	maxPatchLog         = 8 << 20
)

var (
	applyBudgetSeconds         = strconv.Itoa(int(applyBudget / time.Second))
	rebootCommandBudgetSeconds = strconv.Itoa(int(rebootCommandBudget / time.Second))
)

// rebootBudget and redialInterval are the wait for a rebooting machine and the pause
// between two attempts to log in to it again; applyWait and rebootCommandWait are the
// waits for the apply and the reboot command.
var (
	rebootBudget      = rebootTimeout
	redialInterval    = 5 * time.Second
	applyWait         = applyBudget + commandMargin
	rebootCommandWait = rebootCommandBudget + commandMargin
)

// clock gives the waits of a patch their time: the reboot wait, the health checks and the
// limits of the apply, of the reboot command and of the listing after the apply. A run
// uses wallClock; a test sets Env.clock to a fake that moves only when a wait sleeps on
// it, so that no test depends on how fast the machine that runs it is.
type clock interface {
	Now() time.Time
	// Sleep returns after d, or as soon as ctx ends.
	Sleep(ctx context.Context, d time.Duration)
	// WithDeadline gives a child of ctx that ends at t by this clock.
	WithDeadline(ctx context.Context, t time.Time) (context.Context, context.CancelFunc)
}

// wallClock is the clock of a run.
type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

func (wallClock) Sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (wallClock) WithDeadline(ctx context.Context, t time.Time) (context.Context, context.CancelFunc) {
	return context.WithDeadline(ctx, t)
}

// within gives a child of ctx that ends d from now by c.
func within(ctx context.Context, c clock, d time.Duration) (context.Context, context.CancelFunc) {
	return c.WithDeadline(ctx, c.Now().Add(d))
}

// indexErrors are the texts by which apt and dnf, in the C locale, report a package index
// that could not be fetched or whose signature does not verify. A refresh whose output
// holds one of them failed even when it exited 0. The playbooks hold the same list.
var indexErrors = []string{
	"Err:", "GPG error", "NO_PUBKEY", "EXPKEYSIG", "BADSIG", "KEYEXPIRED", "is not signed",
	"Failed to fetch", "failed to download", "signature verification failed", "Hash Sum mismatch",
	"is expired", "is not valid yet", "Failed to download metadata", "GPG check FAILED",
	"repomd.xml signature could not be verified", "Errors during downloading metadata",
}

var (
	aptNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]*(:[a-z0-9-]+)?$`)
	rpmNameRE = regexp.MustCompile(`^[A-Za-z0-9_+.^~-]+\.[A-Za-z0-9_]+$`)
	bootIDRE  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// aptSecurityOrigins are the package sources whose updates are security fixes. They are
// the default Allowed-Origins of unattended-upgrades on Debian and Ubuntu, matched exactly
// on the fields of the Release file that apt-cache policy prints: the Origin (o), with the
// Label (l) on Debian, or with the Archive (a) that is the Codename (n) plus a suffix on
// Ubuntu. A suite is never matched by a part of its name.
var aptSecurityOrigins = []struct{ origin, label, archiveSuffix string }{
	{origin: "Debian", label: "Debian-Security"},
	{origin: "Ubuntu", archiveSuffix: "-security"},
	{origin: "UbuntuESM", archiveSuffix: "-infra-security"},
	{origin: "UbuntuESMApps", archiveSuffix: "-apps-security"},
}

// aptDistributions are the origins of the distributions. An update that is not a security
// fix is a bugfix when it comes from one of them, and a third-party update otherwise: that
// one is applied only with the classification all.
var aptDistributions = []string{"Debian", "Ubuntu", "UbuntuESM", "UbuntuESMApps"}

var (
	// aptReleaseFieldRE reads one field of "release v=…,o=…,a=…,n=…,l=…,c=…,b=…".
	aptReleaseFieldRE = regexp.MustCompile(`(?:^|,)([a-z])=([^,]*)`)
	// aptFileRE reads a package file of apt-cache policy: its priority and its source.
	aptFileRE = regexp.MustCompile(`^ {0,3}-?[0-9]+ (\S.*)$`)
)

// patchCommands are the command lines of a patch with one package manager. Each starts
// with timeout(1) and its budget. apply takes the package names (apt) or the
// classification options (dnf), list the classification options (dnf), policy the
// package names (apt) and markAuto the packages whose automatic mark it restores. repair
// is the command that repairs a package database left half changed.
type patchCommands struct {
	audit, refresh, list, policy, holds, showAuto, apply, markAuto, installed []string
	rebootCheck, bootID, pid1Start, reboot                                    []string
	repair                                                                    string
}

// patchBudgets are the budgets of timeout(1) in the command lines of a patch.
type patchBudgets struct{ scan, apply, reboot string }

func patchCommandsFor(manager string, b patchBudgets) patchCommands {
	t := func(argv ...string) []string { return append([]string{"timeout", b.scan}, argv...) }
	c := patchCommands{
		bootID:    t("cat", "/proc/sys/kernel/random/boot_id"),
		pid1Start: t("env", "LC_ALL=C", "ps", "-o", "lstart=", "-p", "1"),
		reboot:    []string{"timeout", b.reboot, "systemctl", "reboot"},
	}
	if manager == "apt" {
		lock := "DPkg::Lock::Timeout=" + aptLockSeconds
		c.audit = t("env", "LC_ALL=C", "dpkg", "--audit")
		c.refresh = t("env", "DEBIAN_FRONTEND=noninteractive", "LC_ALL=C", "apt-get", "-o", lock, "-q", "update")
		c.list = t("env", "LC_ALL=C", "apt", "list", "--upgradable")
		c.policy = t("env", "LC_ALL=C", "apt-cache", "policy")
		c.holds = t("apt-mark", "showhold")
		c.showAuto = t("apt-mark", "showauto")
		c.apply = []string{"timeout", b.apply, "env", "DEBIAN_FRONTEND=noninteractive", "LC_ALL=C", "apt-get",
			"-o", lock, "-q", "-y", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold",
			"--no-remove", "install", "--only-upgrade"}
		c.markAuto = t("apt-mark", "auto")
		c.installed = t("dpkg-query", "-W", "-f", `${Package}:${Architecture} ${Version}\n`)
		c.rebootCheck = t("test", "-e", "/var/run/reboot-required")
		c.repair = "dpkg --configure -a"
		return c
	}
	c.refresh = t("env", "LC_ALL=C", "dnf", "-q", "makecache", "--refresh", "--setopt=skip_if_unavailable=False")
	c.list = t("env", "LC_ALL=C", "dnf", "-q", "repoquery", "--upgrades", "--qf", "%{name}.%{arch}",
		"--disableexcludes=all", "--disableplugin=versionlock")
	c.apply = []string{"timeout", b.apply, "env", "LC_ALL=C", "dnf", "-y", "--setopt=skip_if_unavailable=False", "upgrade"}
	c.installed = t("rpm", "-qa", "--qf", `%{NAME}.%{ARCH} %{EPOCHNUM}:%{VERSION}-%{RELEASE}\n`)
	c.rebootCheck = t("env", "LC_ALL=C", "dnf", "needs-restarting", "-r")
	c.repair = "dnf remove --duplicates"
	return c
}

// dnfClassFlags are the options of dnf that keep the updates of the classifications.
func dnfClassFlags(classes []string) []string {
	if slices.Contains(classes, ClassAll) {
		return nil
	}
	var flags []string
	if slices.Contains(classes, ClassSecurity) {
		flags = append(flags, "--security")
	}
	if slices.Contains(classes, ClassBugfix) {
		flags = append(flags, "--bugfix")
	}
	return flags
}

// indexError returns the first line of the output of a refresh that reports an index
// that could not be fetched or verified, or "".
func indexError(out string) string {
	for _, line := range strings.Split(out, "\n") {
		for _, e := range indexErrors {
			if strings.Contains(line, e) {
				return strings.TrimSpace(line)
			}
		}
	}
	return ""
}

// parseAptList reads the names of the packages of apt list --upgradable.
func parseAptList(out string) ([]string, error) {
	var names []string
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, "[upgradable from:") {
			continue
		}
		slash, space := strings.IndexByte(line, '/'), strings.IndexByte(line, ' ')
		if slash <= 0 || space < slash || !aptNameRE.MatchString(line[:slash]) {
			return nil, fmt.Errorf("the line %q is not a package of apt list", line)
		}
		names = append(names, line[:slash])
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// parseAptFiles reads the package files of apt-cache policy without a package name: each
// line "<priority> <source>" and the fields of the "release" line under it.
func parseAptFiles(out string) map[string]map[string]string {
	files := map[string]map[string]string{}
	source := ""
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "Pinned packages:") {
			break
		}
		if release, ok := strings.CutPrefix(line, "     release "); ok && source != "" {
			fields := map[string]string{}
			for _, m := range aptReleaseFieldRE.FindAllStringSubmatch(release, -1) {
				fields[m[1]] = m[2]
			}
			files[source] = fields
			continue
		}
		if m := aptFileRE.FindStringSubmatch(line); m != nil {
			source = strings.TrimSpace(m[1])
		}
	}
	return files
}

// aptPolicy is what apt-cache policy reports of one package: whether a version is
// installed, and the sources of every version newer than the installed one.
type aptPolicy struct {
	installed bool
	newer     []string
}

// parseAptPolicy reads the version tables of apt-cache policy <names>. A table lists the
// versions from the newest: a version line has five spaces, the installed one " *** ", and
// each source of a version follows it with seven spaces or more.
func parseAptPolicy(out string) map[string]*aptPolicy {
	policies := map[string]*aptPolicy{}
	var p *aptPolicy
	for _, line := range strings.Split(out, "\n") {
		switch {
		case line == "":
		case line[0] != ' ' && strings.HasSuffix(line, ":"):
			p = &aptPolicy{}
			policies[strings.TrimSuffix(line, ":")] = p
		case p == nil:
		case strings.HasPrefix(line, " *** "):
			p.installed = true
		case strings.HasPrefix(line, "       ") && !p.installed:
			if _, source, ok := strings.Cut(strings.TrimLeft(line, " "), " "); ok {
				p.newer = append(p.newer, strings.TrimSpace(source))
			}
		}
	}
	return policies
}

// aptSecurity says whether a package source is a security one.
func aptSecurity(release map[string]string) bool {
	for _, o := range aptSecurityOrigins {
		if release["o"] == o.origin && (o.label == "" || release["l"] == o.label) &&
			(o.archiveSuffix == "" || (release["n"] != "" && release["a"] == release["n"]+o.archiveSuffix)) {
			return true
		}
	}
	return false
}

// classifyApt keeps the upgradable packages of the classifications. A package is a
// security update when any version newer than the installed one comes from a security
// source, whatever source its candidate comes from; otherwise a bugfix when a newer version
// comes from a distribution; otherwise a third-party update, kept only by all.
func classifyApt(names []string, files, versions string, classes []string) ([]string, error) {
	releases, policies := parseAptFiles(files), parseAptPolicy(versions)
	var keep []string
	for _, name := range names {
		p := policies[name]
		switch {
		case p == nil:
			return nil, fmt.Errorf("apt-cache policy did not report the package %s", name)
		case !p.installed:
			return nil, fmt.Errorf("apt-cache policy reports no installed version of %s", name)
		}
		class := ""
		for _, source := range p.newer {
			release, ok := releases[source]
			if !ok {
				return nil, fmt.Errorf("the source %q of %s is not a package file of apt-cache policy", source, name)
			}
			if aptSecurity(release) {
				class = ClassSecurity
				break
			}
			if slices.Contains(aptDistributions, release["o"]) {
				class = ClassBugfix
			}
		}
		if slices.Contains(classes, ClassAll) || (class != "" && slices.Contains(classes, class)) {
			keep = append(keep, name)
		}
	}
	return keep, nil
}

// parseRpmList reads the name.arch lines of dnf repoquery.
func parseRpmList(out string) ([]string, error) {
	var names []string
	for _, line := range strings.Fields(out) {
		if !rpmNameRE.MatchString(line) {
			return nil, fmt.Errorf("the line %q is not a package of dnf repoquery", line)
		}
		names = append(names, line)
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// parseInstalled reads the "name version" lines of dpkg-query or rpm. A package installed
// in several versions, as rpm keeps kernels, has each of them, sorted.
func parseInstalled(out string) map[string][]string {
	installed := map[string][]string{}
	for _, line := range strings.Split(out, "\n") {
		if name, version, _ := strings.Cut(strings.TrimSpace(line), " "); name != "" {
			installed[name] = append(installed[name], version)
		}
	}
	for _, versions := range installed {
		slices.Sort(versions)
	}
	return installed
}

// changedPackages names the packages that were added, removed or changed a version: a
// second version of a package, as a new kernel, is a change.
func changedPackages(before, after map[string][]string) []string {
	var names []string
	for name, v := range after {
		if w, ok := before[name]; !ok || !slices.Equal(w, v) {
			names = append(names, name)
		}
	}
	for name := range before {
		if _, ok := after[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// patchSSH applies the updates of the chosen classifications to a machine over SSH. It
// checks that no earlier run left the package database interrupted, refreshes the package
// index, lists what is upgradable, applies it, lists again, asks whether a reboot is
// required, makes the health checks and, when a reboot is required and allowed, reboots
// the machine and makes the checks again. A patch trusts only the pinned host keys: with
// none pinned it is refused before any certificate is signed. Nothing is written on the
// machine but what the package manager writes. A patch that failed after it changed the
// machine still stores patch.log and its counts. A Windows Server machine is patched
// through Windows Update instead (windows.go); its document also carries the operating
// system the machine reported, which may differ from the declared version.
func patchSSH(ctx context.Context, cfg Config, env Env) taskResult {
	if len(cfg.PinnedHostKeys) == 0 {
		return refused("no-pinned-host-key: a patch trusts only the pinned host keys of the machine")
	}
	return patchOver(ctx, cfg, env, nil)
}

// patchOver is the patch of patchSSH over the session connect opens; a nil connect is
// SSH with a signed certificate (winrm.go passes HTTPS remote management).
func patchOver(ctx context.Context, cfg Config, env Env, connect func(context.Context) (*scanSession, *taskResult)) taskResult {
	manager, _, ok := oscapPackage(cfg.OSFamily, cfg.OSVersion)
	if cfg.OSFamily == WindowsFamily {
		manager, ok = WindowsFamily, true
	}
	if !ok {
		return refused(messageNotSupported + "os family " + cfg.OSFamily)
	}
	budgets := patchBudgets{scan: scanBudgetSeconds, apply: applyBudgetSeconds, reboot: rebootCommandBudgetSeconds}
	r := &patchRun{cfg: cfg, env: env, manager: manager, cmd: patchCommandsFor(manager, budgets), clock: env.clock, connect: connect}
	if r.clock == nil {
		r.clock = wallClock{}
	}
	t := r.patch(ctx)
	r.close()
	if r.os != nil {
		t.facts = &runresult.Document{OS: r.os}
	}
	switch {
	case t.outcome == runresult.Succeeded || t.outcome == runresult.NoChange:
		if err := r.writeLog(); err != nil {
			t = failed("%s was not written: %v", FilePatchLog, err)
		} else if err := writeMarker(env, TaskPatch); err != nil {
			t = failed("the completion marker was not written: %v", err)
		}
	case r.result != nil && (r.result.PackagesChanged > 0 || r.result.Rebooted):
		if err := r.writeLog(); err != nil {
			t.message += "; " + FilePatchLog + " was not written: " + err.Error()
		} else {
			t.storeOnFailure = true
		}
	}
	t.patch = r.result
	t.files = []file{{kind: KindPatchLog, name: FilePatchLog}}
	return t
}

// patchRun is the state of one patch: its clock, its SSH session, its certificate, its log
// and, once the package manager answered, its result.
type patchRun struct {
	cfg     Config
	env     Env
	manager string
	cmd     patchCommands
	clock   clock
	signer  ssh.Signer
	until   time.Time
	s       *scanSession
	log     bytes.Buffer
	result  *runresult.Patch
	os      *runresult.OS // Windows: the operating system the machine reported
	winID   *winIdentity  // Windows: the identity read at the last login
	// connect opens the session instead of the signed certificate and SSH (winrm mode).
	connect func(context.Context) (*scanSession, *taskResult)
}

// logf appends to patch.log up to maxPatchLog.
func (r *patchRun) logf(format string, a ...any) {
	if r.log.Len() < maxPatchLog {
		fmt.Fprintf(&r.log, format, a...)
		if r.log.Len() >= maxPatchLog {
			r.log.WriteString("\n(patch.log is cut here)\n")
		}
	}
}

func (r *patchRun) writeLog() error {
	root, err := os.OpenRoot(r.env.WorkDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.WriteFile(FilePatchLog, r.log.Bytes(), 0o600)
}

func (r *patchRun) close() {
	if r.s != nil {
		_ = r.s.close()
		r.s = nil
	}
}

// open logs in to the machine and checks its identity. A machine that reports another
// fingerprint than the inventory gives IdentityMismatch, and its results are discarded.
// When strict is false, as after a reboot, a fingerprint that could not be read gives
// Unreachable, so that the caller tries again.
func (r *patchRun) open(ctx context.Context, strict bool) *taskResult {
	if r.connect != nil {
		s, t := r.connect(ctx)
		if t != nil {
			return t
		}
		r.s = s
		return r.identify(ctx, strict)
	}
	if r.signer == nil || time.Until(r.until) < certRenewBefore {
		signer, until, err := certificate(ctx, r.cfg, r.env)
		if err != nil {
			if ctx.Err() != nil {
				return &taskResult{outcome: runresult.Cancelled, message: "cancelled while the certificate was signed"}
			}
			return &taskResult{outcome: runresult.AuthFailed, message: "the certificate was not signed: " + err.Error()}
		}
		r.signer, r.until = signer, until
	}
	client, t := dial(ctx, r.cfg, r.env, r.signer, &hostKeyCheck{pins: r.cfg.PinnedHostKeys})
	if t != nil {
		return t
	}
	r.s = &scanSession{client: client}
	return r.identify(ctx, strict)
}

// identify checks the identity of the machine of the open session, as open says.
func (r *patchRun) identify(ctx context.Context, strict bool) *taskResult {
	var t *taskResult
	fp := r.fingerprint(ctx)
	compared, mismatch := CompareFingerprint(r.cfg.ExpectedFingerprint, fp)
	unread := r.cfg.ExpectedFingerprint != nil && !compared
	switch {
	case ctx.Err() != nil:
		t = &taskResult{outcome: runresult.Cancelled, message: "cancelled while the identity of the machine was read"}
	case mismatch || (strict && unread):
		t = &taskResult{outcome: runresult.IdentityMismatch, message: "the machine at " + r.cfg.Address +
			" does not report the fingerprint the inventory knows; its results are discarded"}
	case unread:
		t = &taskResult{outcome: runresult.Unreachable, message: "the identity of the machine at " + r.cfg.Address + " was not read"}
	}
	if t != nil {
		r.close()
		return t
	}
	return nil
}

// fingerprint reads the fingerprint of the machine of the open session: on Windows from
// its identity, which it keeps for the patch, otherwise from the files readFacts reads.
func (r *patchRun) fingerprint(ctx context.Context) runresult.Fingerprint {
	if r.manager != WindowsFamily {
		fp, _ := readFacts(ctx, sshCommander{r.s.client})
		return fp
	}
	id, err := readWinIdentity(ctx, r.clock, r.s)
	if err != nil {
		r.winID = nil
		return runresult.Fingerprint{}
	}
	r.winID = &id
	return id.fingerprint()
}

// doOpts says how a command of a patch runs: merge sends its error output into its
// output; quiet keeps its output out of patch.log; ok are the exit codes it may give;
// budget is the budget of its timeout(1), scanBudget when zero.
type doOpts struct {
	merge, quiet bool
	ok           []int
	budget       time.Duration
}

// do runs one command with sudo and logs it. A run whose context ended gives Cancelled; a
// command that did not finish gives Incomplete; one that ran out of its budget gives
// Timeout; an exit code that is not in ok gives Failed with the end of its output.
func (r *patchRun) do(ctx context.Context, what string, argv []string, o doOpts) (string, int, *taskResult) {
	command := "sudo -n " + shellLine(argv)
	if o.merge {
		command += " 2>&1"
	}
	return r.exec(ctx, what, command, command, o)
}

// exec runs one command line as it is and logs it as shown, under the rules of do.
func (r *patchRun) exec(ctx context.Context, what, command, shown string, o doOpts) (string, int, *taskResult) {
	if o.budget == 0 {
		o.budget = scanBudget
	}
	out := &limitBuffer{max: maxPatchOutput}
	code, stderr, err := r.s.run(ctx, command, nil, out)
	r.logf("$ %s\n", shown)
	if !o.quiet {
		r.logf("%s", out.b.String())
	}
	if stderr != "" {
		r.logf("%s\n", stderr)
	}
	r.logf("exit %d\n", code)
	last := lastLine(stderr)
	if o.merge {
		last = lastLine(out.b.String())
	}
	switch {
	case ctx.Err() != nil:
		return "", code, &taskResult{outcome: runresult.Cancelled, message: "cancelled during " + what}
	case err != nil:
		return "", code, &taskResult{outcome: runresult.Incomplete, message: what + " did not finish: " + err.Error()}
	case code == exitTimedOut && r.manager != WindowsFamily:
		return "", code, &taskResult{outcome: runresult.Timeout, message: what + " ran out of its budget of " + o.budget.String()}
	case out.over:
		return "", code, &taskResult{outcome: runresult.Failed, message: fmt.Sprintf("the output of %s is larger than %d MiB", what, maxPatchOutput>>20)}
	case !slices.Contains(o.ok, code):
		msg := fmt.Sprintf("%s exited %d", what, code)
		if last != "" {
			msg += ": " + last
		}
		return "", code, &taskResult{outcome: runresult.Failed, message: msg}
	}
	return out.b.String(), code, nil
}

// patch makes the steps of patchSSH up to the result; patchSSH stores it.
func (r *patchRun) patch(ctx context.Context) taskResult {
	if t := r.open(ctx, true); t != nil {
		return *t
	}
	if r.manager == WindowsFamily {
		return r.windows(ctx)
	}
	if t := r.audit(ctx); t != nil {
		return *t
	}
	out, _, t := r.do(ctx, "the refresh of the package index", r.cmd.refresh, doOpts{merge: true, ok: []int{0}})
	if t != nil {
		if t.outcome == runresult.Failed {
			t.message = "the package index could not be read: " + t.message
		}
		return *t
	}
	if line := indexError(out); line != "" {
		return failed("the package index could not be read: %s", line)
	}
	pending, t := r.upgradable(ctx)
	if t != nil {
		return *t
	}
	var held []string
	apply := pending
	if r.manager == "apt" {
		out, _, t := r.do(ctx, "the list of the held packages", r.cmd.holds, doOpts{ok: []int{0}})
		if t != nil {
			return *t
		}
		held = strings.Fields(out)
		apply = slices.DeleteFunc(slices.Clone(pending), func(p string) bool { return slices.Contains(held, p) })
	}
	p, t := r.applyAndCount(ctx, apply)
	if t != nil {
		return *t
	}
	still, t := r.upgradable(ctx)
	if t != nil {
		return *t
	}
	required, t := r.rebootRequired(ctx)
	if t != nil {
		return *t
	}
	p.PendingAfter, p.RebootRequired = len(still), required
	if len(still) > 0 {
		msg := fmt.Sprintf("%d packages are still upgradable after the patch: %s", len(still), strings.Join(still, " "))
		if h := slices.DeleteFunc(slices.Clone(still), func(s string) bool { return !slices.Contains(held, s) }); len(h) > 0 {
			msg += " (held: " + strings.Join(h, " ") + ")"
		}
		return failed("%s", msg)
	}
	if t := r.health(ctx, p, "after the patch"); t != nil {
		return *t
	}
	if required && r.cfg.Reboot != RebootNever {
		if t := r.reboot(ctx, p); t != nil {
			return *t
		}
		if t := r.health(ctx, p, "after the reboot"); t != nil {
			return *t
		}
	}
	summary := fmt.Sprintf("%d packages changed; %d were upgradable in %s", p.PackagesChanged, len(pending),
		strings.Join(r.cfg.Classifications, ","))
	switch {
	case p.Rebooted:
		summary += "; the machine rebooted"
	case required:
		summary += "; a reboot is required and the policy is " + RebootNever
	}
	if len(pending) == 0 && p.PackagesChanged == 0 && !p.Rebooted {
		return taskResult{outcome: runresult.NoChange, message: summary}
	}
	return taskResult{outcome: runresult.Succeeded, message: summary}
}

// audit stops a patch on a package database that an earlier run left interrupted, as an
// apply stopped in the middle does: dpkg --audit names the half-installed packages. The
// patch does not repair the database; it names the command that does.
func (r *patchRun) audit(ctx context.Context) *taskResult {
	if r.cmd.audit == nil {
		return nil
	}
	out, code, t := r.do(ctx, "the audit of the package database", r.cmd.audit, doOpts{ok: []int{0, 1}})
	if t != nil {
		return t
	}
	if out = strings.TrimSpace(out); out == "" && code == 0 {
		return nil
	}
	first, _, _ := strings.Cut(out, "\n")
	return &taskResult{outcome: runresult.Failed, message: "package-database-interrupted: the package database was left " +
		"interrupted by an earlier run: " + strings.TrimSpace(first) + "; repair it with " + r.cmd.repair +
		"; this run did not repair it"}
}

// applyAndCount applies the updates, then reads the installed packages again, whether the
// apply succeeded or not, and records what changed in the result before it returns the
// error of the apply. With apt it gives back the automatic mark that apt-get install takes
// from a package it names.
func (r *patchRun) applyAndCount(ctx context.Context, apply []string) (*runresult.Patch, *taskResult) {
	before, t := r.installed(ctx)
	if t != nil {
		return nil, t
	}
	var auto []string
	var applied *taskResult
	if len(apply) > 0 {
		if r.manager == "apt" {
			if auto, t = r.autoMarked(ctx); t != nil {
				return nil, t
			}
		}
		argv := slices.Concat(r.cmd.apply, apply)
		if r.manager != "apt" {
			argv = slices.Concat(r.cmd.apply, dnfClassFlags(r.cfg.Classifications))
		}
		applied = r.apply(ctx, argv)
	}
	cctx, cancel := within(context.WithoutCancel(ctx), r.clock, cleanupBudget)
	after, t := r.installed(cctx)
	cancel()
	if t != nil {
		if applied != nil {
			return nil, applied
		}
		return nil, t
	}
	changed := changedPackages(before, after)
	r.logf("# changed packages (%d): %s\n", len(changed), strings.Join(changed, " "))
	p := &runresult.Patch{PackagesChanged: len(changed)}
	r.setHealth(p, false)
	r.result = p
	if applied != nil {
		return nil, applied
	}
	if len(auto) > 0 {
		if t := r.restoreAuto(ctx, apply, auto); t != nil {
			return nil, t
		}
	}
	return p, nil
}

// apply runs the apply of the updates under its own budget and outside the deadline of the
// run, so that neither a cancelled run nor its deadline stops dpkg or rpm in the middle of
// a change. An apply that ran out of its budget or did not finish may have left the package
// database half changed: its message names the command that repairs it.
func (r *patchRun) apply(ctx context.Context, argv []string) *taskResult {
	actx, cancel := within(context.WithoutCancel(ctx), r.clock, applyWait)
	defer cancel()
	what := "the apply of the updates"
	_, _, t := r.do(actx, what, argv, doOpts{merge: true, ok: []int{0}, budget: applyBudget})
	if t == nil {
		return nil
	}
	if t.outcome == runresult.Cancelled {
		t = &taskResult{outcome: runresult.Timeout, message: what + " did not end within " + applyWait.String()}
	}
	if t.outcome == runresult.Timeout || t.outcome == runresult.Incomplete {
		t.message += "; the package database may need repair: run " + r.cmd.repair
	}
	return t
}

// autoMarked lists the packages that apt marks as installed automatically.
func (r *patchRun) autoMarked(ctx context.Context) ([]string, *taskResult) {
	out, _, t := r.do(ctx, "the list of the automatically installed packages", r.cmd.showAuto, doOpts{quiet: true, ok: []int{0}})
	if t != nil {
		return nil, t
	}
	return strings.Fields(out), nil
}

// restoreAuto marks again as automatic the packages the apply named that lost that mark:
// apt-get install marks a package it is asked for as installed by hand, and autoremove
// would then never remove it.
func (r *patchRun) restoreAuto(ctx context.Context, apply, before []string) *taskResult {
	after, t := r.autoMarked(ctx)
	if t != nil {
		return t
	}
	var lost []string
	for _, name := range apply {
		if slices.Contains(before, name) && !slices.Contains(after, name) {
			lost = append(lost, name)
		}
	}
	if len(lost) == 0 {
		return nil
	}
	if _, _, t := r.do(ctx, "the restore of the automatic marks", slices.Concat(r.cmd.markAuto, lost), doOpts{ok: []int{0}}); t != nil {
		return t
	}
	r.logf("# auto marks restored (%d): %s\n", len(lost), strings.Join(lost, " "))
	return nil
}

// installed reads the installed packages and their versions.
func (r *patchRun) installed(ctx context.Context) (map[string][]string, *taskResult) {
	out, _, t := r.do(ctx, "the list of the installed packages", r.cmd.installed, doOpts{quiet: true, ok: []int{0}})
	if t != nil {
		return nil, t
	}
	return parseInstalled(out), nil
}

// upgradable lists the packages that have an update in the classifications. With apt it
// reads the package files and the version tables of apt-cache policy to classify them.
func (r *patchRun) upgradable(ctx context.Context) ([]string, *taskResult) {
	what := "the list of the upgradable packages"
	if r.manager != "apt" {
		out, _, t := r.do(ctx, what, slices.Concat(r.cmd.list, dnfClassFlags(r.cfg.Classifications)), doOpts{ok: []int{0}})
		if t != nil {
			return nil, t
		}
		return failedOn(parseRpmList(out))
	}
	out, _, t := r.do(ctx, what, r.cmd.list, doOpts{ok: []int{0}})
	if t != nil {
		return nil, t
	}
	names, err := parseAptList(out)
	if err != nil || len(names) == 0 || slices.Contains(r.cfg.Classifications, ClassAll) {
		return failedOn(names, err)
	}
	files, _, t := r.do(ctx, "the read of the package files", r.cmd.policy, doOpts{ok: []int{0}})
	if t != nil {
		return nil, t
	}
	versions, _, t := r.do(ctx, "the read of the versions of the upgradable packages", slices.Concat(r.cmd.policy, names), doOpts{ok: []int{0}})
	if t != nil {
		return nil, t
	}
	return failedOn(classifyApt(names, files, versions, r.cfg.Classifications))
}

// failedOn turns the error of a parse into a Failed result.
func failedOn(names []string, err error) ([]string, *taskResult) {
	if err != nil {
		f := failed("%v", err)
		return nil, &f
	}
	return names, nil
}

// rebootRequired asks the machine whether the updates need a reboot: apt by the file
// /var/run/reboot-required, dnf by needs-restarting -r, which exits 1 when one is needed.
func (r *patchRun) rebootRequired(ctx context.Context) (bool, *taskResult) {
	what := "the check for a required reboot"
	out, code, t := r.do(ctx, what, r.cmd.rebootCheck, doOpts{merge: true, ok: []int{0, 1}})
	switch {
	case t != nil:
		return false, t
	case r.manager == "apt":
		return code == 0, nil
	case code == 0:
		return false, nil
	case strings.Contains(out, "Reboot is required"):
		return true, nil
	}
	f := failed("%s exited 1 without saying that a reboot is required: %s", what, lastLine(out))
	return false, &f
}

// setHealth records whether the health checks passed after the last step that could
// change the machine. Without a check in the policy the field stays absent: no check
// passed.
func (r *patchRun) setHealth(p *runresult.Patch, passed bool) {
	if len(r.cfg.HealthChecks) > 0 {
		p.HealthChecksPassed = &passed
	}
}

// health makes the health checks of the policy from the runner. HealthChecksPassed is
// true only once every check passed; until then, and when one fails, it is false.
func (r *patchRun) health(ctx context.Context, p *runresult.Patch, when string) *taskResult {
	if len(r.cfg.HealthChecks) == 0 {
		r.logf("# health checks %s: none is set\n", when)
		return nil
	}
	r.setHealth(p, false)
	passed, saw, err := runHealthChecks(ctx, r.clock, r.cfg.Address, r.cfg.HealthChecks)
	switch {
	case err != nil:
		return &taskResult{outcome: runresult.Cancelled, message: "cancelled during the health checks " + when}
	case !passed:
		r.logf("# health checks %s: %s\n", when, saw)
		f := failed("%s %s", saw, when)
		return &f
	}
	r.logf("# health checks %s: %d passed\n", when, len(r.cfg.HealthChecks))
	r.setHealth(p, true)
	return nil
}

// marker reads the boot marker of the machine: its boot id and the start time of process 1.
func (r *patchRun) marker(ctx context.Context) (string, *taskResult) {
	if r.manager == WindowsFamily {
		return r.winMarker(ctx)
	}
	id, _, t := r.do(ctx, "the read of the boot id", r.cmd.bootID, doOpts{ok: []int{0}})
	if t != nil {
		return "", t
	}
	if id = strings.TrimSpace(id); !bootIDRE.MatchString(id) {
		f := failed("the boot id of the machine has an unexpected shape: %q", id)
		return "", &f
	}
	start, _, t := r.do(ctx, "the read of the start time of process 1", r.cmd.pid1Start, doOpts{ok: []int{0}})
	if t != nil {
		return "", t
	}
	if start = strings.TrimSpace(start); start == "" {
		f := failed("the start time of process 1 is empty")
		return "", &f
	}
	return id + " " + start, nil
}

// reboot records the boot marker, reboots the machine and logs in again until the marker
// changed. The machine rebooted only when the marker changed. At the end of rebootBudget
// the last attempt decides: one that read the old marker gives did-not-reboot; one that
// could not log in or read the marker gives not-back, which says whether the machine had
// answered with its old marker before. A machine that comes back with another fingerprint
// gives IdentityMismatch, and the result is discarded.
func (r *patchRun) reboot(ctx context.Context, p *runresult.Patch) *taskResult {
	r.setHealth(p, false)
	before, t := r.marker(ctx)
	if t != nil {
		return t
	}
	if t := r.rebootCommand(ctx); t != nil {
		return t
	}
	r.close()
	rctx, cancel := within(ctx, r.clock, rebootBudget)
	defer cancel()
	last, unchanged, seen := "no attempt was made", false, false
	for {
		r.clock.Sleep(rctx, redialInterval)
		switch {
		case ctx.Err() != nil:
			return &taskResult{outcome: runresult.Cancelled, message: "cancelled while the machine rebooted"}
		case rctx.Err() != nil && unchanged:
			f := failed("did-not-reboot: the boot marker of the machine did not change within %s: it did not reboot", rebootBudget)
			return &f
		case rctx.Err() != nil && seen:
			f := failed("not-back: the machine went down after it answered with its old boot marker and did not come back within %s: %s",
				rebootBudget, last)
			return &f
		case rctx.Err() != nil:
			f := failed("not-back: the machine did not come back within %s: %s", rebootBudget, last)
			return &f
		}
		if t := r.open(rctx, false); t != nil {
			if t.outcome == runresult.IdentityMismatch {
				r.result = nil
				return t
			}
			last, unchanged = t.message, false
			continue
		}
		after, t := r.marker(rctx)
		switch {
		case t != nil:
			last, unchanged = t.message, false
		case after != before:
			r.logf("# boot marker before %q, after %q\n", before, after)
			p.Rebooted = true
			return nil
		default:
			r.logf("# boot marker before %q, after %q\n", before, after)
			unchanged, seen = true, true
		}
		r.close()
	}
}

// rebootCommand runs the reboot command under its own limit. A session that the reboot
// drops, or that is still open at the limit, is not an error: the boot marker decides.
func (r *patchRun) rebootCommand(ctx context.Context) *taskResult {
	cctx, cancel := within(ctx, r.clock, rebootCommandWait)
	defer cancel()
	command := "sudo -n " + shellLine(r.cmd.reboot)
	if r.manager == WindowsFamily {
		command = winReboot
	}
	code, stderr, err := r.s.run(cctx, command, nil, io.Discard)
	r.logf("$ %s\n", command)
	if stderr != "" {
		r.logf("%s\n", stderr)
	}
	if err != nil {
		r.logf("%v\n", err)
	}
	r.logf("exit %d\n", code)
	switch {
	case ctx.Err() != nil:
		return &taskResult{outcome: runresult.Cancelled, message: "cancelled during the reboot"}
	case err == nil && code == exitTimedOut && r.manager != WindowsFamily:
		// Only timeout(1) gives 124; shutdown.exe on Windows runs without it.
		f := failed("the reboot command ran out of its budget of %s", rebootCommandBudget)
		return &f
	case err == nil && code != 0:
		f := failed("the reboot exited %d: %s", code, stderr)
		return &f
	}
	return nil
}

// limitBuffer keeps up to max bytes and drops the rest, so that the command writing to
// it always finishes; over says that it dropped something.
type limitBuffer struct {
	b    bytes.Buffer
	max  int
	over bool
}

func (l *limitBuffer) Write(p []byte) (int, error) {
	if l.b.Len()+len(p) > l.max {
		l.over = true
		return len(p), nil
	}
	return l.b.Write(p)
}

// lastLine is the last line of s that is not empty.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

package runner

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// The command lines a patch sends, written out by hand. The fake machine
// answers only these lines, so a runner that sends any other line fails
// its run; the lines are never built with patchCommandsFor.
const (
	litAptAudit       = "timeout 1200 env LC_ALL=C dpkg --audit"
	litAptRefresh     = "timeout 1200 env DEBIAN_FRONTEND=noninteractive LC_ALL=C apt-get -o DPkg::Lock::Timeout=600 -q update"
	litAptList        = "timeout 1200 env LC_ALL=C apt list --upgradable"
	litAptPolicy      = "timeout 1200 env LC_ALL=C apt-cache policy"
	litAptHolds       = "timeout 1200 apt-mark showhold"
	litAptShowAuto    = "timeout 1200 apt-mark showauto"
	litAptApply       = "timeout 3600 env DEBIAN_FRONTEND=noninteractive LC_ALL=C apt-get -o DPkg::Lock::Timeout=600 -q -y -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold --no-remove install --only-upgrade"
	litAptMarkAuto    = "timeout 1200 apt-mark auto"
	litAptInstalled   = "timeout 1200 dpkg-query -W -f ${Package}:${Architecture} ${Version}\\n"
	litAptRebootCheck = "timeout 1200 test -e /var/run/reboot-required"
	litDnfRefresh     = "timeout 1200 env LC_ALL=C dnf -q makecache --refresh --setopt=skip_if_unavailable=False"
	litDnfList        = "timeout 1200 env LC_ALL=C dnf -q repoquery --upgrades --qf %{name}.%{arch} --disableexcludes=all --disableplugin=versionlock"
	litDnfApply       = "timeout 3600 env LC_ALL=C dnf -y --setopt=skip_if_unavailable=False upgrade"
	litDnfInstalled   = "timeout 1200 rpm -qa --qf %{NAME}.%{ARCH} %{EPOCHNUM}:%{VERSION}-%{RELEASE}\\n"
	litDnfRebootCheck = "timeout 1200 env LC_ALL=C dnf needs-restarting -r"
	litBootID         = "timeout 1200 cat /proc/sys/kernel/random/boot_id"
	litPid1Start      = "timeout 1200 env LC_ALL=C ps -o lstart= -p 1"
	litReboot         = "timeout 60 systemctl reboot"
)

// The package files of the fixtures, in the shape apt-cache policy prints.
const (
	srcSecurity  = "http://security.ubuntu.com/ubuntu noble-security/main amd64 Packages"
	srcUpdates   = "http://archive.ubuntu.com/ubuntu noble-updates/main amd64 Packages"
	srcThird     = "https://packages.fixture.test/apt stable/main amd64 Packages"
	srcLookAlike = "https://mirror.fixture.test/ubuntu noble-security/main amd64 Packages"

	bootBefore    = "9b1c2d3e-0000-4000-8000-00000000000a"
	bootAfter     = "9b1c2d3e-0000-4000-8000-00000000000b"
	startBefore   = "Mon Dec 14 09:00:00 2026"
	startAfter    = "Mon Dec 14 10:05:00 2026"
	patchUUIDRead = "sudo -n cat /sys/class/dmi/id/product_uuid"
	patchUUID     = "4c4c4544-0042-3510-8048-b4c04f4e4332"
)

var aptReleases = map[string]string{
	srcSecurity: "v=24.04,o=Ubuntu,a=noble-security,n=noble,l=Ubuntu,c=main,b=amd64",
	srcUpdates:  "v=24.04,o=Ubuntu,a=noble-updates,n=noble,l=Ubuntu,c=main,b=amd64",
	srcThird:    "o=Fixture,a=stable,n=stable,l=Fixture,c=main,b=amd64",
	// the suite looks like a security pocket, the origin is not one
	srcLookAlike: "o=Fixture,a=noble-security,n=noble,l=Fixture,c=main,b=amd64",
}

type aptVersion struct{ version, source string }

type aptPkg struct {
	installed string
	newer     []aptVersion // the newest first: newer[0] is the candidate
	auto      bool
}

type rpmPkg struct {
	versions    []string
	next        string
	class       string
	installOnly bool
}

// patchMachine is the package manager, the boot and the identity of a fake
// machine, answering the literal command lines above.
type patchMachine struct {
	m           *fakeMachine
	clock       *fakeClock
	mu          sync.Mutex
	apt         map[string]*aptPkg
	held        []string
	rpm         map[string]*rpmPkg
	ran         []string
	facts       map[string]string
	hideUUID    func(rebooted bool, loginsSinceReboot int) bool
	auditCode   uint32
	audit       string
	refreshCode uint32
	refreshOut  string
	applyCode   uint32
	required    bool
	brokenCheck bool
	boot, start string
	rebootCode  uint32
	stay        bool
	rebooted    bool
	rebootLogin int
	onReboot    func(p *patchMachine)
	onBootID    func(p *patchMachine) (string, bool)
}

// patchWords splits a command line the runner quoted for the shell.
func patchWords(s string) []string {
	var words []string
	var w strings.Builder
	in, quoted := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quoted:
			if c == '\'' {
				quoted = false
			} else {
				w.WriteByte(c)
			}
		case c == '\'':
			quoted, in = true, true
		case c == '\\' && i+1 < len(s):
			i++
			w.WriteByte(s[i])
			in = true
		case c == ' ':
			if in {
				words = append(words, w.String())
				w.Reset()
				in = false
			}
		default:
			w.WriteByte(c)
			in = true
		}
	}
	if in {
		words = append(words, w.String())
	}
	return words
}

func lines(xs []string) string {
	if len(xs) == 0 {
		return ""
	}
	return strings.Join(xs, "\n") + "\n"
}

func aptFilesText(releases map[string]string) string {
	var b strings.Builder
	b.WriteString("Package files:\n 100 /var/lib/dpkg/status\n     release a=now\n")
	sources := make([]string, 0, len(releases))
	for s := range releases {
		sources = append(sources, s)
	}
	sort.Strings(sources)
	for _, s := range sources {
		host := strings.SplitN(strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://"), "/", 2)[0]
		fmt.Fprintf(&b, " 500 %s\n     release %s\n     origin %s\n", s, releases[s], host)
	}
	b.WriteString("Pinned packages:\n")
	return b.String()
}

func aptVersionsText(pkgs map[string]*aptPkg, names []string) string {
	var b strings.Builder
	for _, n := range names {
		pk := pkgs[n]
		if pk == nil {
			continue
		}
		candidate := pk.installed
		if len(pk.newer) > 0 {
			candidate = pk.newer[0].version
		}
		fmt.Fprintf(&b, "%s:\n  Installed: %s\n  Candidate: %s\n  Version table:\n", n, pk.installed, candidate)
		for _, v := range pk.newer {
			fmt.Fprintf(&b, "     %s 500\n        500 %s\n", v.version, v.source)
		}
		fmt.Fprintf(&b, " *** %s 100\n        100 /var/lib/dpkg/status\n", pk.installed)
	}
	return b.String()
}

func (p *patchMachine) aptNames() []string {
	names := make([]string, 0, len(p.apt))
	for n := range p.apt {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (p *patchMachine) rpmMatching(flags string) []string {
	want := strings.Fields(flags)
	var names []string
	for n, pk := range p.rpm {
		if pk.next == "" {
			continue
		}
		ok := len(want) == 0
		for _, f := range want {
			ok = ok || f == "--"+pk.class
		}
		if ok {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

func (p *patchMachine) exec(command string, _ io.Reader, out io.Writer) uint32 {
	p.m.mu.Lock()
	logins := p.m.logins
	p.m.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	// both reads of the firmware uuid, with sudo and without, are hidden
	if strings.Contains(command, "product_uuid") && p.hideUUID != nil && p.hideUUID(p.rebooted, logins-p.rebootLogin) {
		return 1
	}
	if text, ok := p.facts[command]; ok {
		_, _ = io.WriteString(out, text)
		return 0
	}
	words := patchWords(strings.TrimSuffix(command, " 2>&1"))
	if len(words) < 3 || words[0] != "sudo" || words[1] != "-n" {
		return 1
	}
	key := strings.Join(words[2:], " ")
	code, text, known := p.answer(key, logins)
	if !known {
		return 1
	}
	p.ran = append(p.ran, key)
	_, _ = io.WriteString(out, text)
	return code
}

func (p *patchMachine) answer(key string, logins int) (uint32, string, bool) {
	if rest, ok := strings.CutPrefix(key, litAptPolicy+" "); ok {
		return 0, aptVersionsText(p.apt, strings.Fields(rest)), true
	}
	if rest, ok := strings.CutPrefix(key, litAptApply+" "); ok {
		for i, n := range strings.Fields(rest) {
			if p.applyCode != 0 && i > 0 {
				break
			}
			if pk := p.apt[n]; pk != nil && len(pk.newer) > 0 {
				// apt-get install marks the package manual, as apt does
				pk.installed, pk.newer, pk.auto = pk.newer[0].version, nil, false
			}
		}
		return p.applyCode, "Reading package lists...\n", true
	}
	if rest, ok := strings.CutPrefix(key, litAptMarkAuto+" "); ok {
		for _, n := range strings.Fields(rest) {
			if pk := p.apt[n]; pk != nil {
				pk.auto = true
			}
		}
		return 0, "", true
	}
	if key == litDnfList || strings.HasPrefix(key, litDnfList+" ") {
		return 0, lines(p.rpmMatching(strings.TrimPrefix(key, litDnfList))), true
	}
	if key == litDnfApply || strings.HasPrefix(key, litDnfApply+" ") {
		for _, n := range p.rpmMatching(strings.TrimPrefix(key, litDnfApply)) {
			pk := p.rpm[n]
			if pk.installOnly {
				pk.versions = append(pk.versions, pk.next)
			} else {
				pk.versions = []string{pk.next}
			}
			pk.next = ""
		}
		return p.applyCode, "Complete!\n", true
	}
	switch key {
	case litAptAudit:
		return p.auditCode, p.audit, true
	case litAptRefresh, litDnfRefresh:
		return p.refreshCode, p.refreshOut, true
	case litAptList:
		var b strings.Builder
		b.WriteString("Listing...\n")
		for _, n := range p.aptNames() {
			if pk := p.apt[n]; len(pk.newer) > 0 {
				fmt.Fprintf(&b, "%s/noble-updates %s amd64 [upgradable from: %s]\n", n, pk.newer[0].version, pk.installed)
			}
		}
		return 0, b.String(), true
	case litAptPolicy:
		releases := map[string]string{}
		for _, pk := range p.apt {
			for _, v := range pk.newer {
				releases[v.source] = aptReleases[v.source]
			}
		}
		return 0, aptFilesText(releases), true
	case litAptHolds:
		return 0, lines(p.held), true
	case litAptShowAuto:
		var autos []string
		for _, n := range p.aptNames() {
			if p.apt[n].auto {
				autos = append(autos, n)
			}
		}
		return 0, lines(autos), true
	case litAptInstalled:
		var b strings.Builder
		for _, n := range p.aptNames() {
			fmt.Fprintf(&b, "%s:amd64 %s\n", n, p.apt[n].installed)
		}
		return 0, b.String(), true
	case litAptRebootCheck:
		if p.required {
			return 0, "", true
		}
		return 1, "", true
	case litDnfInstalled:
		names := make([]string, 0, len(p.rpm))
		for n := range p.rpm {
			names = append(names, n)
		}
		sort.Strings(names)
		var b strings.Builder
		for _, n := range names {
			for _, v := range p.rpm[n].versions {
				fmt.Fprintf(&b, "%s %s\n", n, v)
			}
		}
		return 0, b.String(), true
	case litDnfRebootCheck:
		switch {
		case p.brokenCheck:
			return 1, "Error: the plugin needs-restarting could not run\n", true
		case p.required:
			return 1, "Core libraries or services have been updated since boot-up:\n  * openssl\n\nReboot is required to fully utilize these updates.\n", true
		}
		return 0, "No core libraries or services have been updated since boot-up.\nReboot should not be necessary.\n", true
	case litBootID:
		if p.onBootID != nil {
			if id, ok := p.onBootID(p); ok {
				return 0, id + "\n", true
			}
		}
		return 0, p.boot + "\n", true
	case litPid1Start:
		return 0, p.start + "\n", true
	case litReboot:
		p.rebooted, p.rebootLogin = true, logins
		if !p.stay {
			p.boot, p.start = bootAfter, startAfter
		}
		if p.onReboot != nil {
			p.onReboot(p)
		}
		return p.rebootCode, "", true
	}
	return 0, "", false
}

func (p *patchMachine) loginCount() int {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	return p.m.logins
}

func (p *patchMachine) commands() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.ran...)
}

func withPrefix(ran []string, prefix string) []string {
	var out []string
	for _, r := range ran {
		if strings.HasPrefix(r, prefix) {
			out = append(out, r)
		}
	}
	return out
}

// patchSetup gives a patch run against a fake machine that answers the
// literal command lines of apt, or of dnf.
func patchSetup(t *testing.T, dnf bool) (*patchMachine, Config, Env, *fakeS3, *fakeBao) {
	t.Helper()
	_, env, s3, bao, m := factsSetup(t)
	cfg := config(TaskPatch, s3)
	cfg.Mode, cfg.Address, cfg.OpenBaoAddress = ModeSSH, "127.0.0.1", bao.srv.URL
	cfg.PinnedHostKeys = []runresult.HostKey{m.pin()}
	cfg.Classifications, cfg.Reboot = []string{ClassSecurity}, RebootIfRequired
	if dnf {
		cfg.OSFamily, cfg.OSVersion = "rhel", "9.4"
	}
	// The waits run on a fake clock that moves only when a wait sleeps on it: a reboot
	// budget of one minute with a pause of 10 seconds gives six pauses and five logins,
	// however slow the machine that runs the test is.
	budget, interval := rebootBudget, redialInterval
	rebootBudget, redialInterval = time.Minute, 10*time.Second
	t.Cleanup(func() { rebootBudget, redialInterval = budget, interval })
	clk := &fakeClock{now: time.Date(2026, time.December, 14, 9, 0, 0, 0, time.UTC)}
	env.clock = clk
	p := &patchMachine{m: m, clock: clk, apt: map[string]*aptPkg{}, rpm: map[string]*rpmPkg{}, boot: bootBefore, start: startBefore, rebootCode: killed,
		refreshOut: "Hit:1 http://archive.ubuntu.com/ubuntu noble InRelease\nReading package lists...\n"}
	m.mu.Lock()
	p.facts, m.commands = m.commands, map[string]string{}
	m.mu.Unlock()
	m.handle(p.exec)
	return p, cfg, env, s3, bao
}

// fakeClock is the clock of a patch under test. Its time moves only when a wait sleeps
// on it, and a deadline it gave ends as soon as its time reaches that deadline, so no
// test waits on the wall clock.
type fakeClock struct {
	mu        sync.Mutex
	now       time.Time
	slept     time.Duration
	deadlines []fakeDeadline
}

type fakeDeadline struct {
	at     time.Time
	cancel context.CancelFunc
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) {
	if ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	c.now, c.slept = c.now.Add(d), c.slept+d
	var due []context.CancelFunc
	kept := c.deadlines[:0]
	for _, dl := range c.deadlines {
		if c.now.Before(dl.at) {
			kept = append(kept, dl)
		} else {
			due = append(due, dl.cancel)
		}
	}
	c.deadlines = kept
	c.mu.Unlock()
	for _, cancel := range due {
		cancel()
	}
}

func (c *fakeClock) WithDeadline(ctx context.Context, at time.Time) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.now.Before(at) {
		cancel()
	} else {
		c.deadlines = append(c.deadlines, fakeDeadline{at: at, cancel: cancel})
	}
	return ctx, cancel
}

// elapsed is the time the waits slept on c.
func (c *fakeClock) elapsed() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.slept
}

func patchLog(s3 *fakeS3) string {
	return string(s3.objects["/machine-evidence/acme/ledger-db-1/scan-1/"+FilePatchLog])
}

func securityFix() *aptPkg {
	return &aptPkg{installed: "1.0", newer: []aptVersion{{"1.2", srcUpdates}, {"1.1", srcSecurity}}, auto: true}
}

func aptFixture() map[string]*aptPkg {
	return map[string]*aptPkg{
		// installed 1.0, security offers 1.1, updates offers 1.2, the candidate
		"openssl": securityFix(),
		// installed 1.1, updates offers 1.2
		"curl": {installed: "1.1", newer: []aptVersion{{"1.2", srcUpdates}}},
		// a suite named like a security pocket from an origin that is not one
		"libtrap1": {installed: "1.0", newer: []aptVersion{{"1.1", srcLookAlike}}},
		// a third-party origin
		"fixture-agent": {installed: "2.0", newer: []aptVersion{{"2.1", srcThird}}},
	}
}

// The first case applies a security fix whose update asks for a reboot; the others apply
// only the classes asked and need no reboot.
func TestPatchAppliesTheSecurityUpdatesAndRebootsWhenTheMarkerChanges(t *testing.T) {
	const first = "a security fix whose candidate comes from updates"
	all := []string{"openssl", "curl", "libtrap1", "fixture-agent"}
	for _, tc := range []struct {
		name     string
		keep     []string
		classes  []string
		apply    string
		noChange bool
	}{
		{first, all, []string{ClassSecurity}, "openssl", false},
		{"a bugfix alone is not a security fix", []string{"curl"}, []string{ClassSecurity}, "", true},
		{"a suite named like security from another origin", []string{"libtrap1"}, []string{ClassSecurity}, "", true},
		{"bugfix alone", all, []string{ClassBugfix}, "curl", false},
		{"security and bugfix", all, []string{ClassSecurity, ClassBugfix}, "curl openssl", false},
		{"all takes every origin", all, []string{ClassAll}, "curl fixture-agent libtrap1 openssl", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, cfg, env, s3, _ := patchSetup(t, false)
			fixture := aptFixture()
			for _, n := range tc.keep {
				p.apt[n] = fixture[n]
			}
			p.required = tc.name == first
			cfg.Classifications = tc.classes
			doc := runFacts(t, cfg, env)
			want := runresult.Succeeded
			if tc.noChange {
				want = runresult.NoChange
			}
			if doc.Outcome != want {
				t.Fatalf("outcome %s %q, want %s; ran %q", doc.Outcome, doc.Message, want, p.commands())
			}
			applies := withPrefix(p.commands(), litAptApply)
			if tc.apply == "" && len(applies) != 0 || tc.apply != "" && !reflect.DeepEqual(applies, []string{litAptApply + " " + tc.apply}) {
				t.Fatalf("the applies %q, want the names %q", applies, tc.apply)
			}
			if tc.classes[0] == ClassAll && len(withPrefix(p.commands(), litAptPolicy)) != 0 {
				t.Errorf("all read the package files: %q", p.commands())
			}
			reboots := withPrefix(p.commands(), litReboot)
			if tc.name != first {
				if len(reboots) != 0 {
					t.Errorf("ran %q, want no reboot", p.commands())
				}
				return
			}
			if doc.Patch == nil || doc.Patch.PackagesChanged != 1 || doc.Patch.HealthChecksPassed != nil ||
				!doc.Patch.RebootRequired || !doc.Patch.Rebooted {
				t.Fatalf("patch %+v, want one package changed, the machine rebooted and no health result without a check", doc.Patch)
			}
			if want := "1 packages changed; 1 were upgradable in security; the machine rebooted"; doc.Message != want || len(reboots) != 1 {
				t.Errorf("message %q, %d reboots; want %q and one reboot", doc.Message, len(reboots), want)
			}
			marker := fmt.Sprintf("# boot marker before %q, after %q", bootBefore+" "+startBefore, bootAfter+" "+startAfter)
			if log := patchLog(s3); !strings.Contains(log, marker) {
				t.Errorf("patch.log lacks %s:\n%s", marker, log)
			}
			if pk := p.apt["openssl"]; pk.installed != "1.2" || !pk.auto {
				t.Errorf("openssl %+v, want the candidate 1.2 and its automatic mark restored", pk)
			}
			if len(withPrefix(p.commands(), litAptMarkAuto+" openssl")) != 1 {
				t.Errorf("ran %q, want the automatic mark of openssl restored", p.commands())
			}
			if log := patchLog(s3); !strings.Contains(log, "# changed packages (1): openssl:amd64") {
				t.Errorf("patch.log lacks the changed packages:\n%s", log)
			}
		})
	}
}

func TestClassifyAptReadsTheReleaseFieldsExactly(t *testing.T) {
	releases := map[string]string{
		"http://s.test/debian-security bookworm-security/main amd64 Packages": "o=Debian,a=stable-security,n=bookworm,l=Debian-Security,c=main,b=amd64",
		"http://s.test/debian bookworm/main amd64 Packages":                   "o=Debian,a=stable,n=bookworm,l=Debian,c=main,b=amd64",
		"http://s.test/debian-label bookworm-security/main amd64 Packages":    "o=Debian,a=bookworm-security,n=bookworm,l=Debian,c=main,b=amd64",
		"http://s.test/esm noble-infra-security/main amd64 Packages":          "o=UbuntuESM,a=noble-infra-security,n=noble,l=UbuntuESM,c=main,b=amd64",
		"http://s.test/esm-apps noble-apps-security/main amd64 Packages":      "o=UbuntuESMApps,a=noble-apps-security,n=noble,l=UbuntuESMApps,c=main,b=amd64",
		"http://s.test/ubuntu noble-securityx/main amd64 Packages":            "o=Ubuntu,a=noble-securityx,n=noble,l=Ubuntu,c=main,b=amd64",
		"http://s.test/no-origin noble-security/main amd64 Packages":          "a=noble-security,n=noble,c=main,b=amd64",
	}
	pkgs := map[string]*aptPkg{}
	var names []string
	for src := range releases {
		name := "p-" + strings.TrimPrefix(strings.Fields(src)[0], "http://s.test/")
		pkgs[name] = &aptPkg{installed: "1.0", newer: []aptVersion{{"1.1", src}}}
		names = append(names, name)
	}
	sort.Strings(names)
	files, versions := aptFilesText(releases), aptVersionsText(pkgs, names)
	for _, tc := range []struct {
		classes []string
		want    []string
	}{
		{[]string{ClassSecurity}, []string{"p-debian-security", "p-esm", "p-esm-apps"}},
		{[]string{ClassBugfix}, []string{"p-debian", "p-debian-label", "p-ubuntu"}},
	} {
		got, err := classifyApt(names, files, versions, tc.classes)
		must(t, err)
		sort.Strings(got)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%v: got %q, want %q", tc.classes, got, tc.want)
		}
	}
}

func TestPatchFailsWhenThePackageIndexCannotBeRead(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dnf   bool
		setup func(p *patchMachine)
		want  string
		ran   []string
	}{
		{"a refresh that exits non-zero without index text", false, func(p *patchMachine) {
			p.refreshCode, p.refreshOut = 100, "Reading package lists...\n"
		}, "the package index could not be read: the refresh of the package index exited 100", []string{litAptAudit, litAptRefresh}},
		{"a refresh that prints an index error", false, func(p *patchMachine) {
			p.refreshOut = "Err:1 http://archive.ubuntu.com/ubuntu noble InRelease\n  Temporary failure resolving 'archive.ubuntu.com'\nReading package lists...\n"
		}, "the package index could not be read: Err:1 http://archive.ubuntu.com/ubuntu noble InRelease", []string{litAptAudit, litAptRefresh}},
		{"a dnf refresh that cannot download metadata", true, func(p *patchMachine) {
			p.refreshCode, p.refreshOut = 1, "Errors during downloading metadata for repository 'baseos':\n  - Curl error (6)\n"
		}, "the package index could not be read: ", []string{litDnfRefresh}},
		{"a package database left interrupted", false, func(p *patchMachine) {
			p.auditCode, p.audit = 1, "The following packages are only half configured, probably due to problems\nconfiguring them the first time.\n openssl\n"
		}, "package-database-interrupted: the package database was left interrupted by an earlier run: The following packages are only half configured, probably due to problems; repair it with dpkg --configure -a; this run did not repair it", []string{litAptAudit}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, cfg, env, _, _ := patchSetup(t, tc.dnf)
			p.apt["openssl"] = securityFix()
			tc.setup(p)
			doc := runFacts(t, cfg, env)
			if doc.Outcome != runresult.Failed || !strings.Contains(doc.Message, tc.want) {
				t.Fatalf("outcome %s %q, want Failed with %q", doc.Outcome, doc.Message, tc.want)
			}
			if got := p.commands(); !reflect.DeepEqual(got, tc.ran) {
				t.Errorf("ran %q, want %q", got, tc.ran)
			}
		})
	}
}

func TestPatchApplyThatRunsOutOfTimeKeepsItsEvidence(t *testing.T) {
	p, cfg, env, s3, _ := patchSetup(t, false)
	p.apt["openssl"], p.apt["zlib1g"] = securityFix(), securityFix()
	p.applyCode = 124
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Timeout || !strings.Contains(doc.Message, "the package database may need repair: run dpkg --configure -a") {
		t.Fatalf("outcome %s %q, want Timeout naming the repair", doc.Outcome, doc.Message)
	}
	if doc.Patch == nil || doc.Patch.PackagesChanged != 1 {
		t.Fatalf("patch %+v, want the one package the apply changed", doc.Patch)
	}
	if log := patchLog(s3); !strings.Contains(log, "# changed packages (1): openssl:amd64") {
		t.Errorf("the failed run did not store its patch.log:\n%s", log)
	}
}

// The ends of a patch in rebootCase.
const (
	endFailed = iota
	endSucceeded
	endNoChange
)

// rebootCase is a patch on a machine whose updates ask for a reboot, unless its setup
// says otherwise, and how it ends.
type rebootCase struct {
	name     string
	setup    func(p *patchMachine, cfg *Config)
	end      int
	want     string
	rebooted bool
}

// rebootCases runs the cases. A patch that did not fail reports whether a reboot is
// required as the machine says, and one that did not reboot never sent the reboot.
func rebootCases(t *testing.T, cases []rebootCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, cfg, env, _, _ := patchSetup(t, false)
			p.required = true
			tc.setup(p, &cfg)
			doc := runFacts(t, cfg, env)
			switch {
			case tc.end == endSucceeded && doc.Outcome != runresult.Succeeded,
				tc.end == endNoChange && doc.Outcome != runresult.NoChange,
				tc.end == endFailed && (doc.Outcome == runresult.Succeeded || doc.Outcome == runresult.NoChange),
				!strings.Contains(doc.Message, tc.want):
				t.Fatalf("outcome %s %q, want %q", doc.Outcome, doc.Message, tc.want)
			}
			if doc.Patch == nil || doc.Patch.Rebooted != tc.rebooted || tc.end != endFailed && doc.Patch.RebootRequired != p.required {
				t.Fatalf("patch %+v, want rebooted %v and a reboot required %v", doc.Patch, tc.rebooted, p.required)
			}
			want := 0
			if tc.rebooted {
				want = 1
			}
			if reboots := len(withPrefix(p.commands(), litReboot)); tc.end != endFailed && reboots != want {
				t.Errorf("ran %q, want %d reboots", p.commands(), want)
			}
			// a wait that ran out did so on the clock of the run, after the whole budget
			if (strings.HasPrefix(tc.want, "did-not-reboot") || strings.HasPrefix(tc.want, "not-back")) && p.clock.elapsed() != rebootBudget {
				t.Errorf("the reboot wait slept %s on the clock of the run, want its budget of %s", p.clock.elapsed(), rebootBudget)
			}
		})
	}
}

func TestPatchWithNothingUpgradableIsNoChange(t *testing.T) {
	rebootCases(t, []rebootCase{
		{"nothing upgradable and no reboot required", func(p *patchMachine, _ *Config) { p.required = false }, endNoChange,
			"0 packages changed; 0 were upgradable in security", false},
		{"nothing upgradable and a reboot already required", func(*patchMachine, *Config) {}, endSucceeded,
			"0 packages changed; 0 were upgradable in security; the machine rebooted", true},
	})
}

func TestPatchNeverRebootsWhenThePolicyIsNever(t *testing.T) {
	rebootCases(t, []rebootCase{
		{"nothing upgradable", func(_ *patchMachine, cfg *Config) { cfg.Reboot = RebootNever }, endNoChange,
			"0 packages changed; 0 were upgradable in security; a reboot is required and the policy is Never", false},
		{"an update that asks for a reboot", func(p *patchMachine, cfg *Config) { p.apt["openssl"], cfg.Reboot = securityFix(), RebootNever }, endSucceeded,
			"1 packages changed; 1 were upgradable in security; a reboot is required and the policy is Never", false},
	})
}

func TestPatchRebootWithAnUnchangedMarkerFails(t *testing.T) {
	rebootCases(t, []rebootCase{
		{"the boot marker does not change", func(p *patchMachine, _ *Config) { p.stay = true }, endFailed,
			"did-not-reboot: the boot marker of the machine did not change within 1m0s: it did not reboot", false},
		{"seen with the old marker, then gone", func(p *patchMachine, _ *Config) {
			p.stay = true
			gone := false
			p.onBootID = func(p *patchMachine) (string, bool) {
				if p.rebooted && !gone {
					gone = true
					_ = p.m.ln.Close()
				}
				return "", false
			}
		}, endFailed, "not-back: the machine went down after it answered with its old boot marker and did not come back within 1m0s", false},
		{"never back", func(p *patchMachine, _ *Config) {
			p.onReboot = func(p *patchMachine) { _ = p.m.ln.Close() }
		}, endFailed, "not-back: the machine did not come back within 1m0s", false},
		{"the reboot command runs out of its budget", func(p *patchMachine, _ *Config) { p.stay, p.rebootCode = true, 124 }, endFailed,
			"the reboot command ran out of its budget of 1m0s", false},
		{"a boot id of an unexpected shape", func(p *patchMachine, _ *Config) {
			p.onBootID = func(*patchMachine) (string, bool) { return "not-a-boot-id", true }
		}, endFailed, `the boot id of the machine has an unexpected shape: "not-a-boot-id"`, false},
		{"an empty start time of process 1", func(p *patchMachine, _ *Config) { p.start = "" }, endFailed,
			"the start time of process 1 is empty", false},
	})
}

func TestPatchDiscardsTheResultsOfAnotherMachine(t *testing.T) {
	t.Run("an expected fingerprint the machine cannot report", func(t *testing.T) {
		p, cfg, env, _, _ := patchSetup(t, false)
		p.apt["openssl"] = securityFix()
		cfg.ExpectedFingerprint = &runresult.Fingerprint{FirmwareUUID: patchUUID}
		p.hideUUID = func(bool, int) bool { return true }
		doc := runFacts(t, cfg, env)
		if doc.Outcome != runresult.IdentityMismatch || doc.Patch != nil || len(p.commands()) != 0 {
			t.Fatalf("outcome %s %q, patch %+v, ran %q; want IdentityMismatch before any command", doc.Outcome, doc.Message, doc.Patch, p.commands())
		}
	})
	t.Run("an identity unread once after the reboot is read again", func(t *testing.T) {
		p, cfg, env, _, _ := patchSetup(t, false)
		p.required = true
		cfg.ExpectedFingerprint = &runresult.Fingerprint{FirmwareUUID: patchUUID}
		p.hideUUID = func(rebooted bool, since int) bool { return rebooted && since == 1 }
		doc := runFacts(t, cfg, env)
		if doc.Outcome != runresult.Succeeded || doc.Patch == nil || !doc.Patch.Rebooted || p.loginCount() < 3 {
			t.Fatalf("outcome %s %q, patch %+v, %d logins; want Succeeded after one more login", doc.Outcome, doc.Message, doc.Patch, p.loginCount())
		}
	})
	t.Run("another machine answers after the reboot", func(t *testing.T) {
		p, cfg, env, _, _ := patchSetup(t, false)
		p.required = true
		cfg.ExpectedFingerprint = &runresult.Fingerprint{FirmwareUUID: patchUUID}
		p.onReboot = func(p *patchMachine) { p.facts[patchUUIDRead] = "00000000-0000-0000-0000-000000000009\n" }
		doc := runFacts(t, cfg, env)
		if doc.Outcome != runresult.IdentityMismatch || doc.Patch != nil {
			t.Fatalf("outcome %s %q, patch %+v; want IdentityMismatch and no patch result", doc.Outcome, doc.Message, doc.Patch)
		}
	})
}

func healthServer(t *testing.T, bad *atomic.Bool) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" || bad.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	must(t, err)
	port, err := strconv.Atoi(u.Port())
	must(t, err)
	return port
}

func TestPatchHealthChecks(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    func(p *patchMachine, bad *atomic.Bool)
		ok       bool
		want     string
		rebooted bool
	}{
		{"the checks pass after the patch", func(p *patchMachine, _ *atomic.Bool) { p.required = false }, true,
			"# health checks after the patch: 2 passed", false},
		{"the checks pass after the reboot", func(*patchMachine, *atomic.Bool) {}, true,
			"# health checks after the reboot: 2 passed", true},
		{"a check fails after the patch", func(p *patchMachine, bad *atomic.Bool) { bad.Store(true) }, false,
			"did not pass", false},
		{"a check fails after the reboot", func(p *patchMachine, bad *atomic.Bool) {
			p.onReboot = func(*patchMachine) { bad.Store(true) }
		}, false, "after the reboot", true},
		{"a check passed before a reboot that failed", func(p *patchMachine, _ *atomic.Bool) { p.stay = true }, false,
			"did-not-reboot", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, cfg, env, s3, _ := patchSetup(t, false)
			p.apt["openssl"], p.required = securityFix(), true
			var bad atomic.Bool
			cfg.HealthChecks = []HealthCheck{
				{Type: HealthTCP, Port: p.m.port(), Timeout: "1s"},
				{Type: HealthHTTP, Port: healthServer(t, &bad), Path: "/healthz", ExpectStatus: 200, Timeout: "1s"},
			}
			tc.setup(p, &bad)
			doc := runFacts(t, cfg, env)
			if (doc.Outcome == runresult.Succeeded) != tc.ok {
				t.Fatalf("outcome %s %q, want success %v", doc.Outcome, doc.Message, tc.ok)
			}
			if p := doc.Patch; p == nil || p.HealthChecksPassed == nil || *p.HealthChecksPassed != tc.ok || p.Rebooted != tc.rebooted {
				t.Fatalf("patch %+v, want health passed %v and rebooted %v", doc.Patch, tc.ok, tc.rebooted)
			}
			if tc.ok && !strings.Contains(patchLog(s3), tc.want) || !tc.ok && !strings.Contains(doc.Message, tc.want) {
				t.Errorf("message %q, log:\n%s\nwant %q", doc.Message, patchLog(s3), tc.want)
			}
		})
	}
}

func TestPatchOfAHeldPackageFails(t *testing.T) {
	p, cfg, env, _, _ := patchSetup(t, false)
	p.apt["openssl"], p.apt["zlib1g"], p.held = securityFix(), securityFix(), []string{"openssl"}
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Failed || !strings.Contains(doc.Message, "1 packages are still upgradable after the patch: openssl") ||
		!strings.Contains(doc.Message, "held") {
		t.Fatalf("outcome %s %q, want Failed naming the held package", doc.Outcome, doc.Message)
	}
	if got := withPrefix(p.commands(), litAptApply); !reflect.DeepEqual(got, []string{litAptApply + " zlib1g"}) {
		t.Errorf("applies %q, want zlib1g alone", got)
	}
}

// A patch is refused before any certificate is signed when no host key is pinned or
// when the runner has no package manager for the os family.
func TestPatchIsRefusedWithoutAPinnedHostKey(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(cfg *Config)
		want  string
	}{
		{"no pinned host key", func(cfg *Config) { cfg.PinnedHostKeys = nil }, "no-pinned-host-key"},
		{"an os family without a package manager", func(cfg *Config) { cfg.OSFamily = "plan9" }, messageNotSupported + "os family plan9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, cfg, env, _, bao := patchSetup(t, false)
			tc.setup(&cfg)
			doc := runFacts(t, cfg, env)
			bao.mu.Lock()
			asked := len(bao.asked)
			bao.mu.Unlock()
			if doc.Outcome != runresult.Refused || !strings.Contains(doc.Message, tc.want) || p.loginCount() != 0 || asked != 0 {
				t.Fatalf("outcome %s %q, %d logins, %d certificate requests; want a refusal %q before any session", doc.Outcome, doc.Message, p.loginCount(), asked, tc.want)
			}
		})
	}
}

func TestPatchWithDnf(t *testing.T) {
	for _, tc := range []struct {
		classes []string
		flags   string
	}{
		{[]string{ClassSecurity}, " --security"},
		{[]string{ClassSecurity, ClassBugfix}, " --security --bugfix"},
		{[]string{ClassAll}, ""},
	} {
		t.Run(strings.Join(tc.classes, ","), func(t *testing.T) {
			p, cfg, env, _, _ := patchSetup(t, true)
			p.rpm = map[string]*rpmPkg{
				"openssl.x86_64": {versions: []string{"1:3.0.7-24.el9"}, next: "1:3.0.7-27.el9", class: "security"},
				// the kernel installs a second version beside the first
				"kernel.x86_64": {versions: []string{"0:5.14.0-427.13.1.el9_4"}, next: "0:5.14.0-427.42.1.el9_4", class: "security", installOnly: true},
				"bash.x86_64":   {versions: []string{"0:5.1.8-6.el9"}, next: "0:5.1.8-9.el9", class: "bugfix"},
			}
			cfg.Classifications = tc.classes
			doc := runFacts(t, cfg, env)
			if doc.Outcome != runresult.Succeeded {
				t.Fatalf("outcome %s %q, want Succeeded; ran %q", doc.Outcome, doc.Message, p.commands())
			}
			want := []string{litDnfRefresh, litDnfList + tc.flags, litDnfInstalled, litDnfApply + tc.flags, litDnfInstalled, litDnfList + tc.flags, litDnfRebootCheck}
			if got := p.commands(); !reflect.DeepEqual(got, want) {
				t.Fatalf("ran\n%q\nwant\n%q", got, want)
			}
			if tc.flags == " --security" && doc.Patch.PackagesChanged != 2 {
				t.Errorf("changed %d, want openssl and the second kernel", doc.Patch.PackagesChanged)
			}
		})
	}
	t.Run("a reboot check that fails without saying a reboot is required", func(t *testing.T) {
		p, cfg, env, _, _ := patchSetup(t, true)
		p.brokenCheck = true
		doc := runFacts(t, cfg, env)
		if doc.Outcome != runresult.Failed || !strings.Contains(doc.Message, "the check for a required reboot exited 1 without saying that a reboot is required") {
			t.Fatalf("outcome %s %q, want Failed naming the check", doc.Outcome, doc.Message)
		}
	})
}

func TestPatchArguments(t *testing.T) {
	base := []string{"--task=patch", "--mode=ssh", "--machine=acme/ledger-db-1", "--run=machine-ops/scan-1", "--os-family=ubuntu", "--os-version=24.04",
		"--evidence-endpoint=https://s3.example.test", "--evidence-region=us-east-1", "--evidence-bucket=machine-evidence",
		"--evidence-prefix=acme/ledger-db-1/scan-1/", "--address=10.0.0.5", "--openbao-address=https://bao.example.test",
		`--pinned-host-keys=[{"type":"ssh-ed25519","sha256":"SHA256:` + strings.Repeat("A", 43) + `"}]`}
	checks := []HealthCheck{
		{Type: HealthTCP, Port: 22, Timeout: DefaultHealthTimeout},
		{Type: HealthHTTP, Port: 443, Path: "/healthz", ExpectStatus: DefaultHealthStatus, Timeout: DefaultHealthTimeout},
	}
	for _, tc := range []struct {
		name    string
		extra   []string
		classes []string
		reboot  string
		checks  []HealthCheck
		err     string
	}{
		{"defaults", nil, []string{ClassSecurity}, RebootIfRequired, nil, ""},
		{"two classes", []string{"--classifications=security,bugfix"}, []string{ClassSecurity, ClassBugfix}, RebootIfRequired, nil, ""},
		{"all and Never", []string{"--classifications=all", "--reboot=Never"}, []string{ClassAll}, "Never", nil, ""},
		{"all and another", []string{"--classifications=all,security"}, nil, "", nil, "--classifications must name"},
		{"a class twice", []string{"--classifications=security,security"}, nil, "", nil, "--classifications must name"},
		{"an unknown class", []string{"--classifications=feature"}, nil, "", nil, "--classifications must name"},
		{"an unknown reboot", []string{"--reboot=Always"}, nil, "", nil, "--reboot must be one of IfRequired, Never"},
		{"health checks", []string{`--health-checks=[{"type":"tcp","port":22},{"type":"http","port":443,"path":"/healthz"}]`},
			[]string{ClassSecurity}, RebootIfRequired, checks, ""},
		{"health checks that are not a list", []string{`--health-checks={"type":"tcp","port":22}`}, nil, "", nil, "--health-checks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := ParseArgs(append(append([]string(nil), base...), tc.extra...))
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err %v, want %q", err, tc.err)
				}
				return
			}
			must(t, err)
			if !reflect.DeepEqual(c.Classifications, tc.classes) || c.Reboot != tc.reboot || !reflect.DeepEqual(c.HealthChecks, tc.checks) {
				t.Fatalf("classes %q reboot %q checks %+v, want %q %q %+v", c.Classifications, c.Reboot, c.HealthChecks, tc.classes, tc.reboot, tc.checks)
			}
		})
	}
	inventory := append([]string{"--task=inventory"}, base[1:]...)
	if _, err := ParseArgs(append(inventory, "--reboot=Never")); err == nil || !strings.Contains(err.Error(), "belong to the task patch") {
		t.Fatalf("err %v, want the patch arguments refused on another task", err)
	}
}

func TestParseHealthChecksRefusesWhatIsNotWellFormed(t *testing.T) {
	many := "[" + strings.TrimSuffix(strings.Repeat(`{"type":"tcp","port":22},`, MaxHealthChecks+1), ",") + "]"
	for in, want := range map[string]string{
		`[]`:                            "must hold 1 to",
		many:                            "must hold 1 to",
		`[{"type":"tcp","port":22}] []`: "must be one JSON list",
		`{"type":"tcp","port":22}`:      "must be a JSON list of",
		`[{"type":"http","port":80,"expectedStatus":200}]`:  "must be a JSON list of",
		`[{"type":"udp","port":22}]`:                        "type must be tcp or http",
		`[{"type":"tcp","port":0}]`:                         "port must be from 1 to 65535",
		`[{"type":"tcp","port":65536}]`:                     "port must be from 1 to 65535",
		`[{"type":"tcp","port":22,"path":"/x"}]`:            "path and expectStatus belong to an http check",
		`[{"type":"tcp","port":22,"expectStatus":200}]`:     "path and expectStatus belong to an http check",
		`[{"type":"http","port":80,"path":"@other.host/"}]`: "path must start with /",
		`[{"type":"http","port":80,"expectStatus":99}]`:     "expectStatus must be an HTTP status from 100 to 599",
		`[{"type":"http","port":80,"expectStatus":600}]`:    "expectStatus must be an HTTP status from 100 to 599",
		`[{"type":"tcp","port":22,"timeout":"31m"}]`:        "timeout must be a duration",
		`[{"type":"tcp","port":22,"timeout":"500ms"}]`:      "timeout must be a duration",
		`[{"type":"tcp","port":22,"timeout":"soon"}]`:       "timeout must be a duration",
		`[{"type":"tcp","port":22,"timeout":"0s"}]`:         "timeout must be a duration",
	} {
		if _, err := ParseHealthChecks(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err %v, want %q", in, err, want)
		}
	}
	for _, in := range []string{
		`[{"type":"http","port":80,"expectStatus":599}]`,
		`[{"type":"http","port":80,"path":"/healthz?full=1","timeout":"30m"}]`,
		`[{"type":"tcp","port":22,"timeout":"1s"}]`,
	} {
		if _, err := ParseHealthChecks(in); err != nil {
			t.Errorf("%s: %v, want it accepted", in, err)
		}
	}
}

// The playbooks run the commands of the runner: the command line of every command task
// is the one written out above by hand and runs with sudo, as the runner runs every step;
// the lists, patterns, rules and budgets are the runner's; and both playbooks share one
// validation, one set of health tasks, one reboot and one patch.log template.
func TestPatchPlaybooksRunTheCommandsOfTheRunner(t *testing.T) {
	lines := map[string]map[string]string{
		"patch-debian.yml": {
			"Audit the package database":                         litAptAudit,
			"Refresh the package index":                          litAptRefresh,
			"List the upgradable packages":                       litAptList,
			"List the upgradable packages again":                 litAptList,
			"Read the package files":                             litAptPolicy,
			"Read the package files again":                       litAptPolicy,
			"Read the versions of the upgradable packages":       litAptPolicy,
			"Read the versions of the upgradable packages again": litAptPolicy,
			"List the held packages":                             litAptHolds,
			"List the installed packages":                        litAptInstalled,
			"List the installed packages again":                  litAptInstalled,
			"List the automatically installed packages":          litAptShowAuto,
			"List the automatically installed packages again":    litAptShowAuto,
			"Apply the updates":                                  litAptApply,
			"Restore the automatic marks":                        litAptMarkAuto,
			"Check for a required reboot":                        litAptRebootCheck,
		},
		"patch-rhel.yml": {
			"Refresh the package index":          litDnfRefresh,
			"List the upgradable packages":       litDnfList,
			"List the upgradable packages again": litDnfList,
			"List the installed packages":        litDnfInstalled,
			"List the installed packages again":  litDnfInstalled,
			"Apply the updates":                  litDnfApply,
			"Check for a required reboot":        litDnfRebootCheck,
		},
	}
	shared := map[string]map[string]string{}
	for name, want := range lines {
		doc, data := playbook(t, name)
		for task, line := range map[string]string{
			"Read the boot id before the reboot":                 litBootID,
			"Read the boot id once the reboot failed":            litBootID,
			"Read the boot id after the reboot":                  litBootID,
			"Read the start time of process 1 before the reboot": litPid1Start,
			"Read the start time of process 1 after the reboot":  litPid1Start,
		} {
			want[task] = line
		}
		tasks := []string{"Reboot the machine"}
		for task, line := range want {
			tasks = append(tasks, task)
			if got := taskLine(t, &doc, task); got != line {
				t.Errorf("%s: %q runs %q, the runner %q", name, task, got, line)
			}
		}
		for _, task := range tasks {
			if b := find(&doc, task, "become"); b == nil || b.Value != "true" {
				t.Errorf("%s: %q does not run with sudo, as the runner runs every step", name, task)
			}
		}
		sort.Strings(tasks)
		got := commandTasks(&doc, nil)
		sort.Strings(got)
		if !reflect.DeepEqual(got, tasks) {
			t.Errorf("%s: the command tasks are %q, want %q", name, got, tasks)
		}
		checkPatchRules(t, name, &doc, data)
		shared[name] = map[string]string{}
		for _, task := range []string{
			"Verify the classifications, the reboot policy and the health checks",
			"Fail on an index that could not be read",
			"Count the changed packages",
			"Fail on an apply that failed",
			"Run the TCP health checks after the patch",
			"Run the HTTP health checks after the patch",
			"Write patch.log",
			"Write the completion marker",
		} {
			shared[name][task] = render(t, taskNode(&doc, task))
		}
		shared[name]["Reboot"] = render(t, find(&doc, "Reboot", "block"))
		checkScanPlaybook(t, &doc, data)
	}
	for task, debian := range shared["patch-debian.yml"] {
		if rhel := shared["patch-rhel.yml"][task]; rhel != debian {
			t.Errorf("%q differs between the playbooks:\n%s\n%s", task, debian, rhel)
		}
	}
}

// checkPatchRules holds a patch playbook to the runner's budgets, health rules, reboot,
// index errors, patterns, security origins and dnf flags, and to its patch.log lines.
func checkPatchRules(t *testing.T, name string, doc *yaml.Node, data []byte) {
	t.Helper()
	want := map[string]string{
		"apply_budget":               applyBudgetSeconds,
		"reboot_command_budget":      rebootCommandBudgetSeconds,
		"reboot_timeout":             strconv.Itoa(int(rebootTimeout / time.Second)),
		"health_max_checks":          strconv.Itoa(MaxHealthChecks),
		"health_max_timeout_seconds": strconv.Itoa(int(MaxHealthTimeout / time.Second)),
		"health_max_path":            strconv.Itoa(maxHealthPath),
		"health_path_pattern":        healthPathRE.String(),
		"health_timeout_pattern":     healthTimeoutRE.String(),
		"boot_id_pattern":            bootIDRE.String(),
	}
	if name == "patch-debian.yml" {
		want["apt_name_pattern"] = aptNameRE.String()
		want["apt_file_pattern"] = aptFileRE.String()
		want["apt_release_field_pattern"] = aptReleaseFieldRE.String()
	} else {
		want["rpm_name_pattern"] = rpmNameRE.String()
	}
	for key, value := range want {
		if got := scalar(doc, key); got != value {
			t.Errorf("%s: %s is %q, the runner's %q", name, key, got, value)
		}
	}
	for _, s := range []string{
		"difference(['" + ClassSecurity + "', '" + ClassBugfix + "', '" + ClassAll + "'])",
		"map(attribute='path', default='" + DefaultHealthPath + "')",
		"map(attribute='expectStatus', default=" + strconv.Itoa(DefaultHealthStatus) + ")",
		"map(attribute='timeout', default='" + DefaultHealthTimeout + "')",
	} {
		if !strings.Contains(string(data), s) {
			t.Errorf("%s: the validation lacks the runner's %s", name, s)
		}
	}
	reboot := find(doc, "Reboot the machine", "ansible.builtin.reboot")
	if reboot == nil {
		t.Fatalf("%s: no task reboots the machine", name)
	}
	if got := budgetsIn(t, doc, scalar(reboot, "reboot_command")); got != litReboot {
		t.Errorf("%s: the reboot runs %q, the runner %q", name, got, litReboot)
	}
	if got, marker := budgetsIn(t, doc, scalar(reboot, "boot_time_command")), litBootID+" && "+litPid1Start; got != marker {
		t.Errorf("%s: the boot marker is %q, the runner's %q", name, got, marker)
	}
	var errs []string
	must(t, find(doc, "", "index_errors").Decode(&errs))
	if !reflect.DeepEqual(errs, indexErrors) {
		t.Errorf("%s: the index errors are %q, the runner's %q", name, errs, indexErrors)
	}
	content := scalar(taskNode(doc, "Write patch.log"), "content")
	for _, s := range []string{`"$ sudo -n '"`, `"'\\''"`, `'exit '`, `'# changed packages ('`, `'# auto marks restored ('`,
		`'# boot marker before '`, `'# health checks '`, `': none is set\n'`, `' passed\n'`} {
		if !strings.Contains(content, s) {
			t.Errorf("%s: patch.log does not write the runner's %s", name, s)
		}
	}
	if name == "patch-debian.yml" {
		checkAptOrigins(t, doc)
		return
	}
	var flags map[string]string
	must(t, find(doc, "", "class_flag_of").Decode(&flags))
	if lit := map[string]string{ClassSecurity: "--security", ClassBugfix: "--bugfix"}; !reflect.DeepEqual(flags, lit) {
		t.Errorf("the dnf flags are %q, want %q", flags, lit)
	}
	for class, flag := range flags {
		if got := dnfClassFlags([]string{class}); !reflect.DeepEqual(got, []string{flag}) {
			t.Errorf("the runner gives %q to %s, the playbook %q", got, class, flag)
		}
	}
	if got := dnfClassFlags([]string{ClassSecurity, ClassBugfix}); !reflect.DeepEqual(got, []string{"--security", "--bugfix"}) {
		t.Errorf("the runner gives %q to security and bugfix", got)
	}
	if got := dnfClassFlags([]string{ClassAll}); got != nil {
		t.Errorf("the runner gives %q to all, want none", got)
	}
	if got, lit := scalar(doc, "class_flags"), "{{ [] if '"+ClassAll+"' in classifications else ['"+ClassSecurity+"', '"+
		ClassBugfix+"'] | select('in', classifications) | map('extract', class_flag_of) | list }}"; got != lit {
		t.Errorf("class_flags is %q, want %q", got, lit)
	}
	for _, task := range []string{"List the upgradable packages", "List the upgradable packages again", "Apply the updates"} {
		if got := scalar(find(doc, task, "ansible.builtin.command"), "argv"); got != "{{ prefix + class_flags }}" {
			t.Errorf("%q runs %q, without the flags of the classifications", task, got)
		}
	}
}

// checkAptOrigins holds the security origins and distributions of patch-debian.yml to
// the runner's.
func checkAptOrigins(t *testing.T, doc *yaml.Node) {
	t.Helper()
	var origins []struct {
		Origin        string `yaml:"origin"`
		Label         string `yaml:"label"`
		ArchiveSuffix string `yaml:"archive_suffix"`
	}
	must(t, find(doc, "", "apt_security_origins").Decode(&origins))
	var got, want []string
	for _, o := range origins {
		got = append(got, o.Origin+"|"+o.Label+"|"+o.ArchiveSuffix)
	}
	for _, o := range aptSecurityOrigins {
		want = append(want, o.origin+"|"+o.label+"|"+o.archiveSuffix)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the security origins are %q, the runner's %q", got, want)
	}
	var distributions []string
	must(t, find(doc, "", "apt_distributions").Decode(&distributions))
	if !reflect.DeepEqual(distributions, aptDistributions) {
		t.Errorf("the distributions are %q, the runner's %q", distributions, aptDistributions)
	}
}

// taskLine is the command line of the named task, from its argv or the prefix of a
// templated argv, with the playbook's budgets put in.
func taskLine(t *testing.T, doc *yaml.Node, task string) string {
	t.Helper()
	var words []string
	if vars := find(doc, task, "vars"); vars != nil {
		prefix := find(vars, "", "prefix")
		if prefix == nil {
			t.Fatalf("%q has vars without a prefix", task)
		}
		must(t, prefix.Decode(&words))
		if got := scalar(find(doc, task, "ansible.builtin.command"), "argv"); !strings.HasPrefix(got, "{{ prefix + ") {
			t.Errorf("%q runs %q, not its prefix", task, got)
		}
	} else {
		words = argv(t, doc, task)
	}
	return budgetsIn(t, doc, strings.Join(words, " "))
}

// budgetsIn puts the playbook's budgets in place of their names.
func budgetsIn(t *testing.T, doc *yaml.Node, line string) string {
	t.Helper()
	var pairs []string
	for _, budget := range []string{"scan_budget", "apply_budget", "reboot_command_budget"} {
		pairs = append(pairs, "{{ "+budget+" }}", scalar(doc, budget))
	}
	return strings.NewReplacer(pairs...).Replace(line)
}

// scalar is the value of the first key of that name under n, or "" when there is none.
func scalar(n *yaml.Node, key string) string {
	if n == nil {
		return ""
	}
	if v := find(n, "", key); v != nil {
		return v.Value
	}
	return ""
}

// taskNode is the first mapping, at any depth, whose member name equals name.
func taskNode(n *yaml.Node, name string) *yaml.Node {
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == "name" && n.Content[i+1].Value == name {
				return n
			}
		}
	}
	for _, c := range n.Content {
		if m := taskNode(c, name); m != nil {
			return m
		}
	}
	return nil
}

// commandTasks names every task, at any depth, that runs a command on the machine.
func commandTasks(n *yaml.Node, names []string) []string {
	if n.Kind == yaml.MappingNode {
		var name string
		var command bool
		for i := 0; i+1 < len(n.Content); i += 2 {
			switch n.Content[i].Value {
			case "name":
				name = n.Content[i+1].Value
			case "ansible.builtin.command", "ansible.builtin.shell", "ansible.builtin.raw", "ansible.builtin.reboot",
				"command", "shell", "raw", "reboot":
				command = true
			}
		}
		if command {
			names = append(names, name)
		}
	}
	for _, c := range n.Content {
		names = commandTasks(c, names)
	}
	return names
}

// render is the YAML of a node, to compare a task across the playbooks.
func render(t *testing.T, n *yaml.Node) string {
	t.Helper()
	if n == nil {
		t.Fatal("the playbook lacks a task both playbooks share")
	}
	out, err := yaml.Marshal(n)
	must(t, err)
	return string(out)
}

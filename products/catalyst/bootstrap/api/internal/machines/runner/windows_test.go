package runner

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

const (
	winUUID   = "4C4C4544-0042-3510-8048-B4C04F4E4332"
	winGUID   = "8D0C2A6E-4B1F-4C3A-9E2D-1F0A2B3C4D5E"
	winU1     = "11111111-1111-4111-8111-111111111111"
	winU2     = "22222222-2222-4222-8222-222222222222"
	winU3     = "33333333-3333-4333-8333-333333333333"
	winU4     = "44444444-4444-4444-8444-444444444444"
	winUpper  = "ABCDEF12-3456-4789-8ABC-DEF123456789" // an id the search gives in capitals; the history gives it in lower case
	winTitle1 = "2026-12 Cumulative Update for Microsoft server operating system version 21H2 for x64-based Systems"
	// hostile values the machine or the inventory could carry
	winHostileTitle = `x'; Remove-Item C:\ -Recurse; '`
	winHostileID    = `'; Remove-Item C:\; '`
)

// winDecode gives the script a command line runs, from the encoded command of
// winCommand; ok is false for a line that is not one.
func winDecode(command string) (string, bool) {
	enc, ok := strings.CutPrefix(command, winPowerShell)
	if !ok {
		return "", false
	}
	b, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || len(b)%2 != 0 {
		return "", false
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	return strings.CutPrefix(string(utf16.Decode(u)), winPrelude+"\n")
}

func winLine(v interface{}) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b) + "\r\n"
}

var winIDsRE = regexp.MustCompile(`(?m)^Set-ItemProperty -Path \$k -Name Ids -Value '([^']*)'$`)

// winMachine is a Windows Server behind the fake SSH server: it decodes each
// PowerShell command, answers the scripts of the runner and keeps its own update
// history, its pending updates and its boot id. A cut command moves the clock past
// the budget of its step and holds the session until the test ends.
type winMachine struct {
	t       *testing.T
	clk     *fakeClock
	release chan struct{}

	mu       sync.Mutex
	raw      []string
	scripts  []string
	installs [][]string

	id          winIdentity
	idCode      uint32
	idOut       string
	idCut       bool
	afterReboot func(*winMachine)

	pending []winUpdate
	history []winHistoryEntry
	next    map[string]winUpdate

	results     map[string]int
	undated     bool
	unrecorded  bool // the install writes no row into the history
	sticky      bool
	taskResult  string
	installCode uint32
	installOut  string
	installCut  bool

	searchCode   uint32
	searchOut    string
	searchResult int
	searchCut    bool

	historyCode uint32
	prepareCode uint32
	wu, cbs, au bool
	uninstall   bool
	stuck       bool
	keepBoot    bool
	rebootCode  uint32
	reboots     int
}

func winDefaultID() winIdentity {
	return winIdentity{Product: "Windows Server 2022 Datacenter", InstallationType: "Server", Build: "20348", UBR: "2700",
		Major: "10", Minor: "0", DisplayVersion: "21H2", UUID: winUUID, Serial: " SN-W ", MachineGUID: winGUID,
		Arch: "AMD64", BootID: "1", LastBoot: "2026-12-14T07:00:00Z"}
}

func newWinMachine(t *testing.T, clk *fakeClock) *winMachine {
	w := &winMachine{t: t, clk: clk, release: make(chan struct{}), id: winDefaultID(), next: map[string]winUpdate{},
		results: map[string]int{}, searchResult: 2, rebootCode: killed}
	t.Cleanup(func() { close(w.release) })
	return w
}

func winSec(id, title string) winUpdate {
	return winUpdate{ID: id, Title: title, Severity: "Important", KB: []string{"5040437"},
		Categories: []string{winCatSecurity}, Published: "2026-12-01T00:00:00Z"}
}

func winFix(id, title string) winUpdate {
	return winUpdate{ID: id, Title: title, Categories: []string{winCatUpdates}}
}

func (w *winMachine) exec(command string, _ io.Reader, stdout io.Writer) uint32 {
	w.mu.Lock()
	w.raw = append(w.raw, command)
	if command == winReboot {
		w.reboots++
		if n, err := strconv.Atoi(w.id.BootID); err == nil && !w.keepBoot {
			w.id.BootID = strconv.Itoa(n + 1)
		}
		if !w.stuck {
			w.wu, w.cbs, w.au = false, false, false
		}
		if w.afterReboot != nil {
			w.afterReboot(w)
		}
		code := w.rebootCode
		w.mu.Unlock()
		return code
	}
	script, ok := winDecode(command)
	if !ok {
		w.mu.Unlock()
		return 1
	}
	w.scripts = append(w.scripts, script)
	var out string
	var code uint32
	var cut time.Duration
	switch {
	case script == winIdentityScript:
		out, code = w.idOut, w.idCode
		if out == "" {
			out = winLine(w.id)
		}
		if w.idCut {
			cut = scanBudget + 2*time.Minute
		}
	case script == winSearchScript:
		out, code = w.searchOut, w.searchCode
		if out == "" {
			out = winLine(winSearch{Result: w.searchResult, Updates: w.pending})
		}
		if w.searchCut {
			cut = scanBudget + 2*time.Minute
		}
	case script == winHistoryScript:
		out, code = winLine(winHistory{Count: len(w.history), Entries: w.history}), w.historyCode
	case script == winPrepareScript:
		out, code = "prepared\r\n", w.prepareCode
	case script == winRebootScript:
		out = winLine(winRebootCheck{WU: w.wu, CBS: w.cbs, AU: w.au})
	case strings.HasPrefix(script, "$k='"+winKey+"';$t='"+winTask+"'"):
		out, code = w.install(script)
		if w.installCut {
			cut = applyWait + time.Minute
		}
	default:
		w.t.Errorf("a script the runner does not send: %q", script)
		code = 1
	}
	w.mu.Unlock()
	if cut > 0 {
		w.clk.Sleep(context.Background(), cut)
		<-w.release
		return killed
	}
	_, _ = io.WriteString(stdout, out)
	return code
}

// install runs the install of the ids of the script: each id gains a history row with
// its result unless unrecorded; a success leaves the pending list unless sticky, asks for
// a reboot and may bring the update next names.
func (w *winMachine) install(script string) (string, uint32) {
	m := winIDsRE.FindStringSubmatch(script)
	if m == nil {
		w.t.Errorf("the install names no ids: %q", script)
		return "", 1
	}
	ids := strings.Split(m[1], ",")
	w.installs = append(w.installs, ids)
	codes := map[int]bool{}
	for _, id := range ids {
		result, ok := w.results[id]
		if !ok {
			result = 2
		}
		codes[result] = true
		date := ""
		if !w.undated {
			date = time.Date(2026, time.December, 14, 8, len(w.history), 0, 0, time.UTC).Format(time.RFC3339Nano)
		}
		operation := 1
		if w.uninstall {
			operation = 2
		}
		if !w.unrecorded {
			w.history = append(w.history, winHistoryEntry{ID: id, Rev: 1, Operation: operation, Result: result, Date: date})
		}
		if result != 2 && result != 3 {
			continue
		}
		w.wu = true
		if !w.sticky {
			kept := w.pending[:0]
			for _, u := range w.pending {
				if strings.ToLower(u.ID) != id {
					kept = append(kept, u)
				}
			}
			w.pending = kept
		}
		if u, ok := w.next[id]; ok {
			w.pending = append(w.pending, u)
		}
	}
	if w.installOut != "" {
		return w.installOut, w.installCode
	}
	// The task answers taskResult when set, else the code Windows Update gives the batch:
	// the result of every update when they agree, succeeded with errors when they differ.
	result := w.taskResult
	if result == "" {
		overall := 3
		if len(codes) == 1 {
			for c := range codes {
				overall = c
			}
		}
		result = fmt.Sprintf("done %d %d", overall, len(ids))
	}
	return winLine(result), w.installCode
}

func (w *winMachine) installCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.installs)
}

// winFacts gives a facts run against a Windows Server whose clock moves only when a
// command of the fake sleeps on it.
func winFacts(t *testing.T) (*winMachine, Config, Env, *fakeS3) {
	t.Helper()
	cfg, env, s3, _, m := factsSetup(t)
	cfg.OSFamily = WindowsFamily
	clk := &fakeClock{now: time.Date(2026, time.December, 14, 9, 0, 0, 0, time.UTC)}
	env.clock = clk
	w := newWinMachine(t, clk)
	m.mu.Lock()
	m.commands = map[string]string{}
	m.mu.Unlock()
	m.handle(w.exec)
	return w, cfg, env, s3
}

// winPatch gives a patch run of the class security, the policy IfRequired, against a
// Windows Server 2022 with one security update and one bugfix pending.
func winPatch(t *testing.T) (*winMachine, Config, Env, *fakeS3) {
	t.Helper()
	p, cfg, env, s3, _ := patchSetup(t, false)
	cfg.OSFamily, cfg.OSVersion = WindowsFamily, "2022"
	w := newWinMachine(t, p.clock)
	w.pending = []winUpdate{winSec(winU1, winTitle1), winFix(winU2, "Update for the servicing of the shell")}
	p.m.handle(w.exec)
	return w, cfg, env, s3
}

func TestWindowsFactsReadTheServerAndItsPendingUpdates(t *testing.T) {
	w, cfg, env, s3 := winFacts(t)
	w.pending = []winUpdate{winSec(winU1, winTitle1), winFix(winU2, "Update for the servicing of the shell")}
	w.pending[1].Published = "0001-01-01T00:00:00Z" // no real date
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded || !strings.HasSuffix(doc.Message, "; 2 updates are pending") {
		t.Fatalf("outcome %s %q, want Succeeded with 2 updates pending", doc.Outcome, doc.Message)
	}
	want := runresult.OS{Family: WindowsFamily, Version: "2022", Arch: "x86_64", Kernel: "10.0.20348.2700"}
	if doc.OS == nil || *doc.OS != want {
		t.Fatalf("os %+v, want %+v", doc.OS, want)
	}
	fp := doc.Fingerprint
	if fp.FirmwareUUID != strings.ToLower(winUUID) || fp.Serial != "SN-W" || fp.MachineID != strings.ToLower(winGUID) {
		t.Errorf("fingerprint %+v", fp)
	}
	key := cfg.Evidence.Prefix + FileWindowsFindings
	kinds := map[string]string{}
	for _, e := range doc.Evidence {
		kinds[e.Key] = e.Kind
	}
	if len(doc.Evidence) != 2 || kinds[key] != KindFindings || kinds[cfg.Evidence.Prefix+FileFacts] != KindFacts {
		t.Fatalf("evidence %+v", doc.Evidence)
	}
	var f Findings
	stored(t, s3, key, &f)
	if f.DatabaseVersion != "2026-12-14T09:00:00Z" || len(f.Vulnerabilities) != 2 {
		t.Fatalf("findings %+v", f)
	}
	sec, fix := f.Vulnerabilities[0], f.Vulnerabilities[1]
	if sec.ID != "KB5040437" || sec.FixedVersion != "KB5040437" || sec.Severity != "high" || sec.Package != winTitle1 ||
		sec.InstalledVersion != want.Kernel || sec.PublishedAt != "2026-12-01T00:00:00Z" {
		t.Errorf("the security finding %+v", sec)
	}
	if fix.ID != winU2 || fix.FixedVersion != "" || fix.Severity != "unknown" || fix.PublishedAt != "" {
		t.Errorf("the finding without a KB %+v", fix)
	}
}

func TestWindowsFactsProbeAMachineOfNoDeclaredFamily(t *testing.T) {
	_, cfg, env, _ := winFacts(t)
	cfg.OSFamily = ""
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded || doc.OS.Family != WindowsFamily || doc.OS.Version != "2022" {
		t.Fatalf("outcome %s %q, os %+v; want the Windows facts", doc.Outcome, doc.Message, doc.OS)
	}
}

func TestWindowsFactsRefuseFailOrLeaveTheFindingsOut(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    func(*winMachine, *Config)
		outcome  runresult.Outcome
		message  string
		evidence int
	}{
		{"Windows Server 2019 is served by remote management", func(w *winMachine, _ *Config) { w.id.Build = "17763" },
			runresult.Refused, "served by the remote-management path, not SSH", 0},
		{"Windows Server 2016 is older than 2022", func(w *winMachine, _ *Config) { w.id.Build = "14393" },
			runresult.Refused, "older than 2022 (build 14393)", 0},
		{"a client edition", func(w *winMachine, _ *Config) { w.id.InstallationType = "Client" },
			runresult.Refused, `is not a Windows Server: installation type "Client"`, 0},
		{"a build that is not a number", func(w *winMachine, _ *Config) { w.id.Build = "abc" },
			runresult.Refused, `the build number "abc" of the machine is not a number`, 0},
		{"another machine", func(_ *winMachine, cfg *Config) {
			cfg.ExpectedFingerprint = &runresult.Fingerprint{FirmwareUUID: "00000000-0000-0000-0000-000000000009"}
		}, runresult.IdentityMismatch, "reports another fingerprint", 0},
		{"the read of the identity exits 1", func(w *winMachine, _ *Config) { w.idCode = 1 },
			runresult.Failed, "the identity of the machine was not read: the read of the identity exited 1", 0},
		{"an identity that is not JSON", func(w *winMachine, _ *Config) { w.idOut = "Access is denied.\r\n" },
			runresult.Failed, "the identity is not JSON", 0},
		{"an identity larger than 64 KiB", func(w *winMachine, _ *Config) { w.idOut = strings.Repeat("x", 70<<10) },
			runresult.Failed, "the identity is larger than 64 KiB", 0},
		{"a read of the identity cut at its budget", func(w *winMachine, _ *Config) { w.idCut = true },
			runresult.Failed, "the identity of the machine was not read", 0},
		// A search that failed fails the run and stores no findings file.
		{"a search that exits 1", func(w *winMachine, _ *Config) { w.searchCode = 1 },
			runresult.Failed, "the pending updates were not read: the search exited 1", 0},
		{"a search that is not JSON", func(w *winMachine, _ *Config) { w.searchOut = "0x8024402c\r\n" },
			runresult.Failed, "the pending updates were not read: the list is not JSON", 0},
		{"a search that ends with the result 4", func(w *winMachine, _ *Config) { w.searchResult = 4 },
			runresult.Failed, "the pending updates were not read: the search ended with the result 4", 0},
		{"a search that ends with the result 3", func(w *winMachine, _ *Config) { w.searchResult = 3 },
			runresult.Failed, "the pending updates were not read: the search ended with the result 3", 0},
		{"a list larger than 4 MiB", func(w *winMachine, _ *Config) { w.searchOut = strings.Repeat("x", 5<<20) },
			runresult.Failed, "the pending updates were not read: the list is larger than 4 MiB", 0},
		{"a search cut at its budget", func(w *winMachine, _ *Config) { w.searchCut = true },
			runresult.Failed, "the pending updates were not read: ", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, cfg, env, _ := winFacts(t)
			w.pending = []winUpdate{winSec(winU1, winTitle1)}
			tc.setup(w, &cfg)
			doc := runFacts(t, cfg, env)
			if doc.Outcome != tc.outcome || !strings.Contains(doc.Message, tc.message) || len(doc.Evidence) != tc.evidence {
				t.Fatalf("outcome %s %q with %d evidence files, want %s containing %q with %d", doc.Outcome, doc.Message,
					len(doc.Evidence), tc.outcome, tc.message, tc.evidence)
			}
		})
	}
}

func TestWindowsPatchInstallsTheSecurityUpdatesAndReboots(t *testing.T) {
	w, cfg, env, s3 := winPatch(t)
	w.pending[0].Title = winHostileTitle
	doc := runFacts(t, cfg, env)
	want := "1 updates installed; 1 were pending in security; the machine rebooted"
	if doc.Outcome != runresult.Succeeded || doc.Message != want {
		t.Fatalf("outcome %s %q, want Succeeded %q; scripts %q", doc.Outcome, doc.Message, want, w.scripts)
	}
	p := doc.Patch
	if p == nil || p.PackagesChanged != 1 || !p.RebootRequired || !p.Rebooted || p.PendingAfter != 0 {
		t.Fatalf("patch %+v", p)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.installs) != 1 || len(w.installs[0]) != 1 || w.installs[0][0] != winU1 || w.reboots != 1 {
		t.Fatalf("installs %q, %d reboots; want %s alone and one reboot", w.installs, w.reboots, winU1)
	}
	log := patchLog(s3)
	if !strings.Contains(log, "# install of 1 updates: "+winHostileTitle) || !strings.Contains(log, "$ powershell.exe -EncodedCommand <the install of the updates>") {
		t.Errorf("the patch log does not show the install:\n%s", log)
	}
	// A value the machine reports reaches no script and no command line.
	for _, s := range append(append([]string{}, w.scripts...), w.raw...) {
		if strings.Contains(s, "Remove-Item C:") {
			t.Errorf("a hostile title reached a command: %q", s)
		}
	}
	// No credential reaches a command line, a script, the log or the result.
	for _, s := range append(append(append([]string{}, w.scripts...), w.raw...), log, doc.Message) {
		for _, secret := range []string{"projected-token", "bao-token", "not-a-real-key", "PRIVATE KEY"} {
			if strings.Contains(s, secret) {
				t.Errorf("%q reached %q", secret, s)
			}
		}
	}
	for _, c := range w.raw {
		if len(c) > winMaxCommand {
			t.Errorf("a command line of %d characters", len(c))
		}
	}
}

func TestWindowsPatchEndsAsTheMachineReports(t *testing.T) {
	expected := func(cfg *Config) {
		cfg.ExpectedFingerprint = &runresult.Fingerprint{FirmwareUUID: strings.ToLower(winUUID)}
	}
	for _, tc := range []struct {
		name     string
		setup    func(*winMachine, *Config)
		outcome  runresult.Outcome
		message  string
		installs int
		noPatch  bool // the run ended before the patch could change the machine: no counts
	}{
		{"nothing pending", func(w *winMachine, _ *Config) { w.pending = w.pending[1:] },
			runresult.NoChange, "0 updates installed; 0 were pending in security", 0, false},
		{"a reboot asked by the servicing stack before any install", func(w *winMachine, _ *Config) { w.pending, w.cbs = w.pending[1:], true },
			runresult.Succeeded, "0 updates installed; 0 were pending in security; the machine rebooted", 0, false},
		{"a reboot asked by Automatic Updates before any install", func(w *winMachine, _ *Config) { w.pending, w.au = w.pending[1:], true },
			runresult.Succeeded, "0 updates installed; 0 were pending in security; the machine rebooted", 0, false},
		{"a row of an uninstall is not an install", func(w *winMachine, _ *Config) { w.uninstall = true },
			runresult.Succeeded, "0 updates installed; 1 were pending in security; the machine rebooted", 1, false},
		{"an earlier success of the same update is not counted again", func(w *winMachine, _ *Config) {
			w.history = []winHistoryEntry{{ID: winU1, Rev: 1, Operation: 1, Result: 2, Date: "2026-11-10T08:00:00Z"}}
			w.results[winU1] = 4
		}, runresult.Failed, "1 updates failed to install: " + winTitle1, 1, false},
		{"the policy Never holds the reboot", func(_ *winMachine, cfg *Config) { cfg.Reboot = RebootNever },
			runresult.Succeeded, "1 updates installed; 1 were pending in security; a reboot is required and the policy is Never", 1, false},
		{"bugfix takes the bugfix", func(_ *winMachine, cfg *Config) { cfg.Classifications = []string{ClassBugfix} },
			runresult.Succeeded, "1 updates installed; 1 were pending in bugfix", 1, false},
		{"an update that fails with the result 4", func(w *winMachine, _ *Config) { w.results[winU1] = 4 },
			runresult.Failed, "the install of 1 updates ended with the result 4 (failed); 1 updates failed to install: " + winTitle1, 1, false},
		{"an update aborted with the result 5", func(w *winMachine, _ *Config) { w.results[winU1] = 5 },
			runresult.Failed, "the install of 1 updates ended with the result 5 (aborted); 1 updates failed to install: " + winTitle1, 1, false},
		{"an update still in progress is not counted", func(w *winMachine, _ *Config) {
			w.results[winU1], w.taskResult = 1, "done 2 1"
		}, runresult.Failed, "1 updates are still pending after the patch: " + winTitle1, 1, false},
		// The task's own result line is read: its code, against the history of the batch.
		{"the task says done 4 though the history shows the install", func(w *winMachine, _ *Config) { w.taskResult = "done 4 1" },
			runresult.Failed, "the install of 1 updates ended with the result 4 (failed)", 1, false},
		{"the task says done 5 though the history shows the install", func(w *winMachine, _ *Config) { w.taskResult = "done 5 1" },
			runresult.Failed, "the install of 1 updates ended with the result 5 (aborted)", 1, false},
		{"done 3 with a successful history row for every update of the batch", func(w *winMachine, _ *Config) {
			w.pending[0].ID, w.taskResult = winUpper, "done 3 1"
		}, runresult.Succeeded, "1 updates installed; 1 were pending in security; the machine rebooted", 1, false},
		{"done 3 with no history row", func(w *winMachine, _ *Config) { w.taskResult, w.unrecorded = "done 3 1", true },
			runresult.Failed, "the install of 1 updates ended with the result 3 (succeeded with errors), and 1 updates of the batch have no successful install in the history: " + winTitle1, 1, false},
		{"done 3 with a history row of an update still in progress", func(w *winMachine, _ *Config) {
			w.results[winU1], w.taskResult = 1, "done 3 1"
		}, runresult.Failed, "and 1 updates of the batch have no successful install in the history: " + winTitle1, 1, false},
		{"done 0 0: the task found none of the updates", func(w *winMachine, _ *Config) { w.taskResult = "done 0 0" },
			runresult.Failed, "the install of 0 updates ended with the result 0 (not started)", 1, false},
		{"an unknown result code", func(w *winMachine, _ *Config) { w.taskResult = "done 7 1" },
			runresult.Failed, "the install of 1 updates ended with the unknown result 7", 1, false},
		{"a result line without a count", func(w *winMachine, _ *Config) { w.taskResult = "done 2" },
			runresult.Failed, `the install of the updates gave an unexpected result: "done 2"`, 1, false},
		{"a result code that is not a number of Go", func(w *winMachine, _ *Config) { w.taskResult = "done 99999999999999999999 1" },
			runresult.Failed, `the install of the updates gave an unexpected result: "done 99999999999999999999 1"`, 1, false},
		{"a negative result code", func(w *winMachine, _ *Config) { w.taskResult = "done -4 1" },
			runresult.Failed, `the install of the updates gave an unexpected result: "done -4 1"`, 1, false},
		{"a count that is not a number of Go", func(w *winMachine, _ *Config) { w.taskResult = "done 2 99999999999999999999" },
			runresult.Failed, `the install of the updates gave an unexpected result: "done 2 99999999999999999999"`, 1, false},
		{"a result line with more after the count", func(w *winMachine, _ *Config) { w.taskResult = "done 2 1 4" },
			runresult.Failed, `the install of the updates gave an unexpected result: "done 2 1 4"`, 1, false},
		// The policy Never excuses a pending update only when the history shows it installed.
		{"Never excuses an update installed in this run that waits for the reboot", func(w *winMachine, cfg *Config) {
			cfg.Reboot, w.sticky, w.pending[0].ID = RebootNever, true, winUpper
		}, runresult.Succeeded, "1 updates installed; 1 were pending in security; a reboot is required and the policy is Never", 1, false},
		{"Never with a reboot pending does not excuse an update that never installed", func(w *winMachine, cfg *Config) {
			cfg.Reboot, w.cbs = RebootNever, true
			w.results[winU1], w.taskResult = 1, "done 2 1"
		}, runresult.Failed, "1 updates are still pending and did not install, which the held reboot does not excuse: " + strings.ToLower(winU1), 1, false},
		{"Never does not excuse an install the history does not show", func(w *winMachine, cfg *Config) {
			cfg.Reboot, w.sticky, w.unrecorded = RebootNever, true, true
		}, runresult.Failed, "which the held reboot does not excuse: " + strings.ToLower(winU1) + "; 0 updates installed", 1, false},
		{"a success without an install date is not counted", func(w *winMachine, _ *Config) { w.undated = true },
			runresult.Succeeded, "0 updates installed; 1 were pending in security; the machine rebooted", 1, false},
		{"an update that stays pending after its install", func(w *winMachine, _ *Config) { w.sticky = true },
			runresult.Failed, "1 updates are still pending after the patch", 2, false},
		{"each install brings another update: three rounds", func(w *winMachine, _ *Config) {
			w.next[winU1], w.next[winU3] = winSec(winU3, "third"), winSec(winU4, "fourth")
			w.next[winU4] = winSec(winU2, "fifth")
			w.pending = w.pending[:1]
		}, runresult.Failed, "1 updates are still pending after the patch: fifth; 3 updates installed", 3, false},
		{"the task reports an error", func(w *winMachine, _ *Config) { w.taskResult = "error: 0x80240022" },
			runresult.Failed, "the install of the updates failed on the machine: 0x80240022", 1, false},
		{"the task timed out on the machine", func(w *winMachine, _ *Config) { w.taskResult = "timeout" },
			runresult.Timeout, "the install of the updates did not end within 1h0m0s", 1, false},
		{"the task gives an unknown result", func(w *winMachine, _ *Config) { w.taskResult = "done" },
			runresult.Failed, `the install of the updates gave an unexpected result: "done"`, 1, false},
		{"an install output that is not JSON", func(w *winMachine, _ *Config) { w.installOut = "Access is denied.\r\n" },
			runresult.Failed, "the output of the install of the updates is not JSON", 1, false},
		{"an install that exits 1", func(w *winMachine, _ *Config) { w.installCode = 1 },
			runresult.Failed, "the install of the updates exited 1", 1, false},
		{"an install cut at its budget is never a success", func(w *winMachine, _ *Config) { w.installCut = true },
			runresult.Timeout, "the install of the updates did not end within 1h1m0s, and the task " + winTask + " may still run", 1, false},
		{"a search cut at its budget", func(w *winMachine, _ *Config) { w.searchCut = true },
			runresult.Timeout, "the search for updates ran out of its budget of 20m0s", 0, true},
		{"a search that ends with the result 3", func(w *winMachine, _ *Config) { w.searchResult = 3 },
			runresult.Failed, "the search for updates ended with the result 3", 0, true},
		{"a search that exits 124 is no timeout on Windows", func(w *winMachine, _ *Config) { w.searchCode = 124 },
			runresult.Failed, "the search for updates exited 124", 0, true},
		{"a read of the history that exits 1", func(w *winMachine, _ *Config) { w.historyCode = 1 },
			runresult.Failed, "the read of the update history exited 1", 0, true},
		{"a preparation that exits 1", func(w *winMachine, _ *Config) { w.prepareCode = 1 },
			runresult.Failed, "the preparation of the install exited 1", 0, false},
		{"a machine that keeps asking for a reboot", func(w *winMachine, _ *Config) { w.stuck = true },
			runresult.Failed, "the machine still asks for a reboot after 3 reboots", 1, false},
		{"a machine that does not reboot", func(w *winMachine, _ *Config) { w.keepBoot = true },
			runresult.Failed, "the boot marker of the machine did not change", 1, false},
		{"shutdown.exe exits 124", func(w *winMachine, _ *Config) { w.rebootCode = 124 },
			runresult.Failed, "the reboot exited 124", 1, false},
		{"neither a boot id nor a boot time", func(w *winMachine, _ *Config) { w.id.BootID, w.id.LastBoot = "", "" },
			runresult.Failed, "the machine reports neither a boot id nor a boot time", 1, false},
		{"a boot time without a boot id", func(w *winMachine, _ *Config) {
			w.id.BootID = ""
			w.afterReboot = func(w *winMachine) { w.id.LastBoot = "2026-12-14T09:02:00Z" }
		}, runresult.Succeeded, "the machine rebooted", 1, false},
		{"an identity unread at the login", func(w *winMachine, _ *Config) { w.idCode = 1 },
			runresult.Failed, "the identity of the machine was not read", 0, true},
		{"an identity unread at the login of a known machine", func(w *winMachine, cfg *Config) { w.idCode = 1; expected(cfg) },
			runresult.IdentityMismatch, "does not report the fingerprint the inventory knows", 0, true},
		{"another machine at the login", func(w *winMachine, cfg *Config) {
			expected(cfg)
			w.id.UUID = "00000000-0000-0000-0000-000000000009"
		}, runresult.IdentityMismatch, "does not report the fingerprint the inventory knows", 0, true},
		{"another machine after the reboot", func(w *winMachine, cfg *Config) {
			expected(cfg)
			w.afterReboot = func(w *winMachine) { w.id.UUID = "00000000-0000-0000-0000-000000000009" }
		}, runresult.IdentityMismatch, "does not report the fingerprint the inventory knows", 1, true},
		{"Windows Server 2019 is served by remote management", func(w *winMachine, _ *Config) { w.id.Build = "17763" },
			runresult.Refused, "served by the remote-management path", 0, true},
		{"an update id that is not a GUID", func(w *winMachine, _ *Config) { w.pending[0].ID = winHostileID },
			runresult.Failed, "has an id that is not a GUID", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, cfg, env, _ := winPatch(t)
			tc.setup(w, &cfg)
			doc := runFacts(t, cfg, env)
			if doc.Outcome != tc.outcome || !strings.Contains(doc.Message, tc.message) {
				t.Fatalf("outcome %s %q, want %s containing %q", doc.Outcome, doc.Message, tc.outcome, tc.message)
			}
			if n := w.installCount(); n != tc.installs {
				t.Errorf("%d installs, want %d", n, tc.installs)
			}
			if tc.noPatch != (doc.Patch == nil) {
				t.Errorf("patch %+v, want none: %v", doc.Patch, tc.noPatch)
			}
		})
	}
}

func TestWindowsPatchInstallsTheServicingStackFirstAndSplitsLongBatches(t *testing.T) {
	w, cfg, env, _ := winPatch(t)
	cfg.Classifications = []string{ClassAll}
	ssu := winSec("aaaaaaaa-0000-4000-8000-00000000aaaa", "2026-12 Servicing Stack Update for Microsoft server operating system")
	upgrade := winUpdate{ID: "bbbbbbbb-0000-4000-8000-00000000bbbb", Title: "Feature update", Severity: "Critical",
		Categories: []string{winCatUpgrades}}
	w.pending = []winUpdate{upgrade}
	all := []string{ssu.ID}
	for i := 0; i < 100; i++ {
		u := winSec(fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i), fmt.Sprintf("update %d", i))
		w.pending = append(w.pending, u)
		all = append(all, u.ID)
	}
	w.pending = append(w.pending, ssu)
	doc := runFacts(t, cfg, env)
	// The upgrade stays pending, but it was never chosen: the patch succeeds.
	if want := "101 updates installed; 101 were pending in all; the machine rebooted"; doc.Outcome != runresult.Succeeded || doc.Message != want {
		t.Errorf("outcome %s %q, want Succeeded %q", doc.Outcome, doc.Message, want)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.installs) < 3 || len(w.installs[0]) != 1 || w.installs[0][0] != ssu.ID {
		t.Fatalf("installs %d, the first %q; want the servicing stack alone first, then more than one batch", len(w.installs), w.installs[0])
	}
	var got []string
	for _, b := range w.installs {
		got = append(got, b...)
	}
	sort.Strings(got)
	sort.Strings(all)
	if strings.Join(got, ",") != strings.Join(all, ",") {
		t.Errorf("the installs %d ids, want the %d chosen ones without the upgrade", len(got), len(all))
	}
	for _, c := range w.raw {
		if len(c) > winMaxCommand {
			t.Errorf("a command line of %d characters", len(c))
		}
	}
}

func TestWindowsSelectsTheClassesAndNeverAnUpgrade(t *testing.T) {
	sec := winSec(winU1, "security")
	sevOnly := winUpdate{ID: winU2, Title: "rated", Severity: "Moderate"}
	critical := winUpdate{ID: winU3, Title: "critical", Categories: []string{winCatCritical}}
	rollup := winUpdate{ID: winU4, Title: "rollup", Categories: []string{winCatRollups}}
	upgrade := winUpdate{ID: "55555555-5555-4555-8555-555555555555", Title: "upgrade", Severity: "Critical",
		Categories: []string{winCatUpgrades, winCatSecurity}}
	other := winUpdate{ID: "66666666-6666-4666-8666-666666666666", Title: "driver"}
	updates := []winUpdate{sec, sevOnly, critical, rollup, upgrade, other}
	for _, tc := range []struct {
		classes []string
		want    string
	}{
		{[]string{ClassSecurity}, "security; rated"},
		{[]string{ClassBugfix}, "critical; rollup"},
		{[]string{ClassSecurity, ClassBugfix}, "security; rated; critical; rollup"},
		{[]string{ClassAll}, "security; rated; critical; rollup; driver"},
	} {
		if got := winTitles(winSelect(tc.classes, updates)); got != tc.want {
			t.Errorf("%v chose %q, want %q", tc.classes, got, tc.want)
		}
	}
}

func TestWindowsBatchesRefuseAnIDThatIsNotAGUID(t *testing.T) {
	_, err := winBatches([]winUpdate{winSec(winU1, "a"), {ID: winHostileID, Title: "b"}})
	if err == nil || !strings.Contains(err.Error(), "has an id that is not a GUID") {
		t.Fatalf("err %v, want the id refused", err)
	}
	b, err := winBatches([]winUpdate{winSec(strings.ToUpper(winU1), "a"), winSec(winU2, "b")})
	if err != nil || len(b) != 1 || winIDs(b[0]) != winU1+","+winU2 {
		t.Fatalf("batches %+v, err %v; want one batch of lower-case ids", b, err)
	}
}

func TestWindowsScriptsTakeNoValueOfTheMachineOrThePolicyUnquoted(t *testing.T) {
	if got := psQuote(winHostileID); got != `'''; Remove-Item C:\; '''` {
		t.Errorf("psQuote gives %s", got)
	}
	// The scripts are constants: the only value an install carries is the list of the
	// GUIDs, which winBatches checks first.
	script := winInstallScript(winU1 + "," + winU2)
	if !strings.Contains(script, "-Name Ids -Value '"+winU1+","+winU2+"'") || strings.Contains(script, "@") && strings.Contains(script, "@IDS@") {
		t.Errorf("the install script does not carry the ids as one quoted value")
	}
	script, ok := winDecode(winCommand("'é'"))
	if !ok || script != "'é'" {
		t.Errorf("the encoded command decodes to %q", script)
	}
	for _, tc := range []struct {
		script string
		tags   []string
	}{
		{winIdentityScript, []string{"product=", "installationType=", "build=", "ubr=", "major=", "minor=", "displayVersion=",
			"uuid=", "serial=", "machineGuid=", "arch=", "bootId=", "lastBoot="}},
		{winSearchScript, []string{"id=", "title=", "severity=", "kb=", "categories=", "published=", "result=", "updates="}},
		{winHistoryScript, []string{"count=", "entries=", "rev=", "operation=", "date="}},
		{winRebootScript, []string{"wu=", "cbs=", "au="}},
	} {
		for _, tag := range tc.tags {
			if !strings.Contains(tc.script, tag) {
				t.Errorf("a script lacks the field %s", tag)
			}
		}
	}
}

func TestWindowsSeverityAndInstallDates(t *testing.T) {
	for in, want := range map[string]string{"Critical": "critical", "Important": "high", "Moderate": "medium", "Low": "low", "": "unknown", "Unspecified": "unknown"} {
		if got := winSeverity(in); got != want {
			t.Errorf("winSeverity(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]bool{"2026-12-14T08:00:00Z": true, "2026-12-14T08:00:00.1234567Z": true,
		"1601-01-01T00:00:00Z": false, "": false, "yesterday": false} {
		if got := winDated(in); got != want {
			t.Errorf("winDated(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestWindowsServerMapsTheReleaseAndTheArchitecture(t *testing.T) {
	id := winDefaultID()
	id.InstallationType, id.Build, id.UBR, id.Arch = "Server Core", "26100", "2605", "ARM64"
	os, err := id.server()
	want := runresult.OS{Family: WindowsFamily, Version: "2025", Arch: "aarch64", Kernel: "10.0.26100.2605"}
	if err != nil || os != want {
		t.Fatalf("os %+v, err %v; want %+v", os, err, want)
	}
}

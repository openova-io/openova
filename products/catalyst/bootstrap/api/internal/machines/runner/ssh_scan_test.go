package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// The work folder the fake machine makes for a scan.
const (
	scanHome = "/home/catalyst-ops"
	scanDir  = scanHome + "/machine-runner.Ab12Cd34"
)

// scanMachine answers the commands of a scan in SSH mode: the work folder, the
// copies into it, trivy, the scanner package, oscap, the fetch and the removal.
type scanMachine struct {
	mu         sync.Mutex
	dir        bool
	made       int
	files      map[string][]byte
	executable map[string]bool
	trivy      []string
	oscap      []string
	installs   []string
	trivyExit  uint32
	oscapExit  uint32
	hasOscap   bool
	rmFails    bool
	removed    bool
	writers    int           // the commands now running that write into the work folder
	overtaken  bool          // the removal ran while one of them still did
	removing   chan struct{} // closed at the first removal
}

func newScanMachine() *scanMachine {
	return &scanMachine{files: map[string][]byte{}, executable: map[string]bool{}, oscapExit: 2, removing: make(chan struct{})}
}

// inner is the command that stopScript or finishScript runs as root, or command itself.
func inner(command string) string {
	for _, wrapper := range []string{stoppable(""), unstopped(scanDir, "")} {
		if line, ok := strings.CutPrefix(command, wrapper); ok {
			return "sudo -n " + line
		}
	}
	return command
}

// runsUntilStopped is a command that writes into the work folder and is at work when the
// cancel comes. As on a real machine, the end of the session does not end it: under
// stopScript it ends after its standard input did, and without it only later. It holds on
// until the removal has started, or, under stopScript, for a moment in which a runner that
// does not wait would start it. It then gives write its turn.
func (s *scanMachine) runsUntilStopped(command string, cancel func(), stdin io.Reader, write func() uint32) uint32 {
	s.set(func(s *scanMachine) { s.writers++ })
	defer s.set(func(s *scanMachine) { s.writers-- })
	cancel()
	if inner(command) == command && !strings.HasPrefix(command, "umask ") {
		<-s.removing
		return write()
	}
	_, _ = io.Copy(io.Discard, stdin)
	select {
	case <-s.removing:
	case <-time.After(100 * time.Millisecond):
	}
	return write()
}

func (s *scanMachine) exec(command string, stdin io.Reader, stdout io.Writer) uint32 {
	command = inner(command)
	switch {
	case command == scanDirCommand:
		s.mu.Lock()
		s.dir, s.made = true, s.made+1
		s.mu.Unlock()
		_, _ = io.WriteString(stdout, scanDir+"\n")
		return 0
	case strings.HasPrefix(command, "umask 077 && cat > "):
		words := shellWords(strings.TrimPrefix(command, "umask 077 && cat > "))
		data, err := io.ReadAll(stdin)
		s.mu.Lock()
		defer s.mu.Unlock()
		if err != nil || !s.dir || len(words) == 0 || !strings.HasPrefix(words[0], scanDir+"/") {
			return 1
		}
		s.files[words[0]] = data
		s.executable[words[0]] = slices.Contains(words, "chmod")
		return 0
	case strings.HasPrefix(command, "sudo -n env "):
		words := shellWords(command)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.trivy = words
		if !s.executable[scanDir+"/trivy"] {
			return 126
		}
		if !s.dir {
			return 1
		}
		if s.trivyExit == 0 {
			s.files[after(words, "--output")] = []byte(`{"bomFormat":"CycloneDX","specVersion":"1.5"}`)
		}
		return s.trivyExit
	case command == "command -v oscap":
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.hasOscap {
			return 0
		}
		return 1
	case strings.Contains(command, "apt-get ") || strings.Contains(command, " dnf install "):
		s.mu.Lock()
		defer s.mu.Unlock()
		s.installs = append(s.installs, command)
		if strings.Contains(command, " install ") {
			s.hasOscap = true
		}
		return 0
	case strings.HasPrefix(command, "sudo -n 'timeout'"):
		words := shellWords(command)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.oscap = words
		if !s.hasOscap {
			return 127
		}
		if _, ok := s.files[words[len(words)-1]]; !ok {
			return 1
		}
		s.files[after(words, "--results-arf")] = []byte(arf)
		return s.oscapExit
	case strings.HasPrefix(command, "sudo -n cat -- "):
		words := shellWords(strings.TrimPrefix(command, "sudo -n cat -- "))
		s.mu.Lock()
		data, ok := s.files[words[0]]
		s.mu.Unlock()
		if !ok {
			return 1
		}
		_, _ = stdout.Write(data)
		return 0
	case strings.HasPrefix(command, "sudo -n rm -rf -- "):
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.removed {
			close(s.removing)
		}
		s.overtaken = s.overtaken || s.writers > 0
		if s.rmFails {
			return 1
		}
		for name := range s.files {
			if strings.HasPrefix(name, scanDir+"/") {
				delete(s.files, name)
			}
		}
		s.dir, s.removed = false, true
		return 0
	}
	return 127
}

// scanRecord is what the machine saw, read once the run is over.
type scanRecord struct {
	made                   int
	trivy, oscap, installs []string
	removed, overtaken     bool
}

func (s *scanMachine) record() scanRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return scanRecord{made: s.made, trivy: s.trivy, oscap: s.oscap, installs: s.installs, removed: s.removed, overtaken: s.overtaken}
}

// set changes the behaviour of the machine before a run.
func (s *scanMachine) set(f func(*scanMachine)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

// left is what is still in the work folder.
func (s *scanMachine) left() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for name := range s.files {
		if strings.HasPrefix(name, scanDir) {
			out = append(out, name)
		}
	}
	return out
}

// shellWords splits a command line of single-quoted and plain words.
func shellWords(line string) []string {
	var words []string
	var b strings.Builder
	started, quoted := false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quoted && c == '\'':
			quoted = false
		case quoted:
			b.WriteByte(c)
		case c == '\'':
			quoted, started = true, true
		case c == '\\' && i+1 < len(line):
			i++
			b.WriteByte(line[i])
			started = true
		case c == ' ':
			if started {
				words = append(words, b.String())
				b.Reset()
				started = false
			}
		default:
			b.WriteByte(c)
			started = true
		}
	}
	if started {
		words = append(words, b.String())
	}
	return words
}

func after(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func scanSetup(t *testing.T, task string) (Config, Env, *fakeS3, *fakeBao, *fakeMachine, *scanMachine) {
	t.Helper()
	_, env, s3, bao, m := factsSetup(t)
	cfg := config(task, s3)
	cfg.Mode, cfg.Address, cfg.OpenBaoAddress = ModeSSH, "127.0.0.1", bao.srv.URL
	cfg.PinnedHostKeys = []runresult.HostKey{m.pin()}
	sm := newScanMachine()
	m.handle(sm.exec)
	return cfg, env, s3, bao, m, sm
}

func kinds(doc runresult.Document) []string {
	var out []string
	for _, e := range doc.Evidence {
		out = append(out, e.Kind)
	}
	return out
}

func TestInventoryOverSSHRunsTrivyOnTheMachineAndLeavesNothing(t *testing.T) {
	cfg, env, s3, _, _, sm := scanSetup(t, TaskInventory)
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded || !doc.Completed {
		t.Fatalf("outcome %s %q completed %v, want Succeeded", doc.Outcome, doc.Message, doc.Completed)
	}
	rec := sm.record()
	want := append(append([]string{"sudo", "-n", "env"}, trivyEnv...), trivyArgs(scanDir, scanBudgetSeconds)...)
	if !reflect.DeepEqual(rec.trivy, want) {
		t.Errorf("trivy ran as %q, want %q", rec.trivy, want)
	}
	if left := sm.left(); len(left) != 0 || !rec.removed {
		t.Errorf("the machine keeps %q, removed %v", left, rec.removed)
	}
	if !reflect.DeepEqual(kinds(doc), []string{KindSBOM}) {
		t.Errorf("evidence %+v, want the bill of materials", doc.Evidence)
	}
	s3.mu.Lock()
	got := string(s3.objects["/machine-evidence/acme/ledger-db-1/scan-1/"+FileSBOM])
	s3.mu.Unlock()
	if !strings.Contains(got, "CycloneDX") {
		t.Errorf("stored bill of materials %q", got)
	}
}

func TestInventoryOverSSHCopiesTheRunnersOwnTrivy(t *testing.T) {
	cfg, env, _, _, m, sm := scanSetup(t, TaskInventory)
	var copied []byte
	m.handle(func(command string, stdin io.Reader, stdout io.Writer) uint32 {
		status := sm.exec(command, stdin, stdout)
		if strings.HasSuffix(command, "chmod 0700 '"+scanDir+"/trivy'") {
			sm.mu.Lock()
			copied = append([]byte(nil), sm.files[scanDir+"/trivy"]...)
			sm.mu.Unlock()
		}
		return status
	})
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded {
		t.Fatalf("outcome %s %q", doc.Outcome, doc.Message)
	}
	own, err := os.ReadFile(env.Trivy)
	must(t, err)
	if string(copied) != string(own) {
		t.Errorf("the machine received %q, want the runner's trivy %q", copied, own)
	}
}

func TestScanOverSSHWithoutPinsIsRefusedBeforeAnyLogin(t *testing.T) {
	for _, task := range []string{TaskInventory, TaskHardening} {
		cfg, env, s3, bao, m, _ := scanSetup(t, task)
		cfg.PinnedHostKeys = nil
		doc := runFacts(t, cfg, env)
		m.mu.Lock()
		logins := m.logins
		m.mu.Unlock()
		bao.mu.Lock()
		asked := bao.asked
		bao.mu.Unlock()
		if doc.Outcome != runresult.Refused || logins != 0 || asked != nil || s3.requests() != 0 {
			t.Errorf("%s: outcome %s %q, logins %d, signed %v, requests %d", task, doc.Outcome, doc.Message, logins, asked != nil, s3.requests())
		}
		if want := "no-pinned-host-key: a scan trusts only the pinned host keys of the machine"; doc.Message != want {
			t.Errorf("%s: the refusal says %q, want %q", task, doc.Message, want)
		}
	}
}

func TestScanOverSSHChecksTheIdentityBeforeCollecting(t *testing.T) {
	cases := []struct {
		name string
		fp   runresult.Fingerprint
		want runresult.Outcome
	}{
		{"another machine", runresult.Fingerprint{FirmwareUUID: "00000000-0000-0000-0000-000000000001"}, runresult.IdentityMismatch},
		{"nothing to compare", runresult.Fingerprint{InstanceUUID: "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"}, runresult.IdentityMismatch},
		{"the same machine", runresult.Fingerprint{FirmwareUUID: "4c4c4544-0042-3510-8048-b4c04f4e4332"}, runresult.Succeeded},
	}
	for _, c := range cases {
		cfg, env, s3, _, _, sm := scanSetup(t, TaskInventory)
		fp := c.fp
		cfg.ExpectedFingerprint = &fp
		doc := runFacts(t, cfg, env)
		if doc.Outcome != c.want {
			t.Errorf("%s: outcome %s %q, want %s", c.name, doc.Outcome, doc.Message, c.want)
		}
		if made := sm.record().made; c.want != runresult.Succeeded && (made != 0 || len(doc.Evidence) != 0 || len(s3.keys()) != 0) {
			t.Errorf("%s: a work folder was made (%d) or evidence kept %+v", c.name, made, doc.Evidence)
		}
	}
}

func TestInventoryOverSSHEndsAndCleansOnEveryFailure(t *testing.T) {
	cases := []struct {
		name      string
		exit      uint32
		rmFails   bool
		want      runresult.Outcome
		message   string
		cleanedUp bool
	}{
		{"budget", exitTimedOut, false, runresult.Timeout, "trivy ran out of its budget", true},
		{"trivy fails", 1, false, runresult.Failed, "trivy exited 1", true},
		{"removal fails", 0, true, runresult.Failed, "was not removed from the machine", false},
		{"budget and removal fail", exitTimedOut, true, runresult.Timeout, "; the work folder", false},
		{"trivy is killed", killed, false, runresult.Incomplete, "trivy did not finish: stopped by the signal KILL", true},
	}
	for _, c := range cases {
		cfg, env, _, _, _, sm := scanSetup(t, TaskInventory)
		sm.set(func(s *scanMachine) { s.trivyExit, s.rmFails = c.exit, c.rmFails })
		doc := runFacts(t, cfg, env)
		if doc.Outcome != c.want || !strings.Contains(doc.Message, c.message) || len(doc.Evidence) != 0 {
			t.Errorf("%s: outcome %s %q evidence %+v, want %s with %q", c.name, doc.Outcome, doc.Message, doc.Evidence, c.want, c.message)
		}
		if c.cleanedUp && (!sm.record().removed || len(sm.left()) != 0) {
			t.Errorf("%s: the work folder stayed: %q", c.name, sm.left())
		}
	}
}

// A run cancelled while a command writes into the work folder ends Cancelled, and the folder
// is still removed from the machine: the removal does not inherit the cancel, and it starts
// only when that command has ended, so that nothing is written after it.
func TestAScanOverSSHRemovesTheFolderAfterACancel(t *testing.T) {
	cases := []struct{ name, task, prefix, message string }{
		{"the copy of trivy", TaskInventory, "umask 077 && cat > ", "cancelled during the copy of trivy"},
		{"trivy", TaskInventory, "sudo -n env ", "cancelled during trivy"},
		{"oscap", TaskHardening, "sudo -n 'timeout'", "cancelled during oscap"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, env, _, _, m, sm := scanSetup(t, c.task)
			sm.set(func(s *scanMachine) { s.hasOscap = true })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m.handle(func(command string, stdin io.Reader, stdout io.Writer) uint32 {
				if !strings.HasPrefix(inner(command), c.prefix) {
					return sm.exec(command, stdin, stdout)
				}
				return sm.runsUntilStopped(command, cancel, stdin, func() uint32 { return sm.exec(command, stdin, stdout) })
			})
			doc := Run(ctx, cfg, env)
			if doc.Outcome != runresult.Cancelled || doc.Message != c.message {
				t.Errorf("outcome %s %q, want Cancelled %q", doc.Outcome, doc.Message, c.message)
			}
			rec := sm.record()
			if rec.overtaken {
				t.Errorf("the work folder was removed while %s could still write into it", c.name)
			}
			if !rec.removed || len(sm.left()) != 0 {
				t.Errorf("after the cancel the work folder stayed: %q, removed %v", sm.left(), rec.removed)
			}
		})
	}
}

// A run cancelled while the machine makes the work folder removes the folder it made.
func TestAScanOverSSHRemovesAFolderMadeDuringTheCancel(t *testing.T) {
	cfg, env, _, _, m, sm := scanSetup(t, TaskInventory)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.handle(func(command string, stdin io.Reader, stdout io.Writer) uint32 {
		if command == scanDirCommand {
			cancel()
		}
		return sm.exec(command, stdin, stdout)
	})
	doc := Run(ctx, cfg, env)
	if doc.Outcome != runresult.Cancelled || doc.Message != "cancelled while the work folder was made" {
		t.Errorf("outcome %s %q, want Cancelled while the work folder was made", doc.Outcome, doc.Message)
	}
	if rec := sm.record(); rec.made != 1 || !rec.removed {
		t.Errorf("made %d folders, removed %v", rec.made, rec.removed)
	}
}

// A command that does not end after the cancel does not hold the run for ever: the removal
// is still tried, and the message says that the folder may be left.
func TestAScanOverSSHNamesACommandThatDoesNotEndAfterACancel(t *testing.T) {
	old := stopBudget
	stopBudget = 50 * time.Millisecond
	t.Cleanup(func() { stopBudget = old })
	cfg, env, _, _, m, sm := scanSetup(t, TaskInventory)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.handle(func(command string, stdin io.Reader, stdout io.Writer) uint32 {
		if strings.HasPrefix(inner(command), "sudo -n env ") {
			cancel()
			<-sm.removing
		}
		return sm.exec(command, stdin, stdout)
	})
	doc := Run(ctx, cfg, env)
	want := "cancelled during trivy; it had not ended on the machine 50ms later and may still write into the work folder " + scanDir
	if doc.Outcome != runresult.Cancelled || doc.Message != want {
		t.Errorf("outcome %s %q, want Cancelled %q", doc.Outcome, doc.Message, want)
	}
	if !sm.record().removed {
		t.Error("the removal was not tried")
	}
}

// A fetch keeps at most maxFetch bytes, drops the rest without an error so that the
// command finishes, and says that it dropped something.
func TestFetchKeepsAtMostTheLimit(t *testing.T) {
	var buf bytes.Buffer
	w := &boundedWriter{w: &buf, n: maxFetch - 4}
	for _, p := range []string{"abcd", "e", "fgh"} {
		if n, err := w.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("write %q gave %d %v", p, n, err)
		}
	}
	if buf.String() != "abcd" || !w.over || w.n != maxFetch {
		t.Errorf("kept %q, over %v, counted %d, want abcd, true and the limit", buf.String(), w.over, w.n)
	}
}

func TestHardeningOverSSHInstallsTheScannerAndEvaluates(t *testing.T) {
	cfg, env, s3, _, _, sm := scanSetup(t, TaskHardening)
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded || !doc.Completed {
		t.Fatalf("outcome %s %q completed %v, want Succeeded", doc.Outcome, doc.Message, doc.Completed)
	}
	rec := sm.record()
	apt := "sudo -n timeout 1200 env DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=600 "
	if want := []string{apt + "update -q", apt + "install -y -q --no-install-recommends 'openscap-scanner'"}; !reflect.DeepEqual(rec.installs, want) {
		t.Errorf("installs %q, want %q", rec.installs, want)
	}
	want := append([]string{"sudo", "-n"}, oscapArgs(scanEval, scanDir, scanBudgetSeconds, "ssg-ubuntu2404-ds.xml", cfg.ProfileID, false)...)
	if !reflect.DeepEqual(rec.oscap, want) {
		t.Errorf("oscap ran as %q, want %q", rec.oscap, want)
	}
	h := doc.Hardening
	if h == nil || h.Pass != 3 || h.Fail != 1 || h.NotApplicable != 1 || h.Error != 2 || !strings.HasSuffix(h.ResultsKey, FileHardeningResults) {
		t.Errorf("hardening %+v, want 3/1/1/2 and the results key", h)
	}
	if !slices.Contains(kinds(doc), KindHardeningARF) || !slices.Contains(kinds(doc), KindHardeningResults) {
		t.Errorf("evidence %+v, want the result document and the results", doc.Evidence)
	}
	if len(sm.left()) != 0 || !rec.removed || len(s3.keys()) == 0 {
		t.Errorf("the machine keeps %q (removed %v), stored %q", sm.left(), rec.removed, s3.keys())
	}
}

// A machine of the RHEL family without the scanner gets it from dnf, as root under the
// budget, and is evaluated with the data stream of its family.
func TestHardeningOverSSHInstallsTheScannerWithDnf(t *testing.T) {
	cfg, env, _, _, _, sm := scanSetup(t, TaskHardening)
	cfg.OSFamily, cfg.OSVersion = "rhel", "9.4"
	if err := os.WriteFile(filepath.Join(env.ContentDir, "0.1.82", "ssg-rhel9-ds.xml"), []byte("<ds/>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded || !doc.Completed {
		t.Fatalf("outcome %s %q completed %v, want Succeeded", doc.Outcome, doc.Message, doc.Completed)
	}
	rec := sm.record()
	if want := []string{"sudo -n timeout 1200 dnf install -y -q 'openscap-scanner'"}; !reflect.DeepEqual(rec.installs, want) {
		t.Errorf("installs %q, want %q", rec.installs, want)
	}
	want := append([]string{"sudo", "-n"}, oscapArgs(scanEval, scanDir, scanBudgetSeconds, "ssg-rhel9-ds.xml", cfg.ProfileID, false)...)
	if !reflect.DeepEqual(rec.oscap, want) {
		t.Errorf("oscap ran as %q, want %q", rec.oscap, want)
	}
}

func TestHardeningOverSSHTailorsWithTheCopiedDataStream(t *testing.T) {
	cfg, env, _, _, m, sm := scanSetup(t, TaskHardening)
	cfg.DisabledRules = []string{"xccdf_org.ssgproject.content_rule_a"}
	sm.set(func(s *scanMachine) { s.hasOscap = true })
	var tailoring []byte
	m.handle(func(command string, stdin io.Reader, stdout io.Writer) uint32 {
		status := sm.exec(command, stdin, stdout)
		if strings.HasPrefix(inner(command), "sudo -n 'timeout'") {
			sm.mu.Lock()
			tailoring = sm.files[scanDir+"/"+fileTailoring]
			sm.mu.Unlock()
		}
		return status
	})
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded {
		t.Fatalf("outcome %s %q", doc.Outcome, doc.Message)
	}
	rec := sm.record()
	if len(rec.installs) != 0 {
		t.Errorf("the scanner was installed again: %q", rec.installs)
	}
	if !strings.Contains(string(tailoring), `href="`+scanDir+`/ssg-ubuntu2404-ds.xml"`) {
		t.Errorf("the tailoring file does not point at the copied data stream:\n%s", tailoring)
	}
	want := append([]string{"sudo", "-n"}, oscapArgs(scanEval, scanDir, scanBudgetSeconds, "ssg-ubuntu2404-ds.xml", TailoredProfileID(cfg.ProfileID), true)...)
	if !reflect.DeepEqual(rec.oscap, want) {
		t.Errorf("oscap ran as %q, want %q", rec.oscap, want)
	}
}

func TestHardeningOverSSHFailsOnAnOscapError(t *testing.T) {
	cfg, env, _, _, _, sm := scanSetup(t, TaskHardening)
	sm.set(func(s *scanMachine) { s.oscapExit = 1 })
	doc := runFacts(t, cfg, env)
	if removed := sm.record().removed; doc.Outcome != runresult.Failed || doc.Hardening != nil || len(doc.Evidence) != 0 || !removed {
		t.Errorf("outcome %s %q hardening %+v removed %v, want Failed without results", doc.Outcome, doc.Message, doc.Hardening, removed)
	}
}

// oscap exits 0 when every selected rule passed: the run ends passed with its results.
func TestHardeningOverSSHPassesWhenOscapExitsZero(t *testing.T) {
	cfg, env, _, _, _, sm := scanSetup(t, TaskHardening)
	sm.set(func(s *scanMachine) { s.oscapExit = 0 })
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded || !doc.Completed || doc.Hardening == nil {
		t.Errorf("outcome %s %q completed %v hardening %+v, want Succeeded with results", doc.Outcome, doc.Message, doc.Completed, doc.Hardening)
	}
}

// The installation of the scanner fails, or leaves the machine without oscap: the run
// ends Failed with the step that failed, without an evaluation, and the folder removed.
func TestHardeningOverSSHEndsWhenTheScannerIsNotInstalled(t *testing.T) {
	cases := []struct {
		name    string
		install uint32
		want    string
	}{
		{"the package manager fails", 100, "the installation of openscap-scanner exited 100"},
		{"oscap is missing after the installation", 0, "the search for oscap after the installation of openscap-scanner exited 1"},
	}
	for _, c := range cases {
		cfg, env, _, _, m, sm := scanSetup(t, TaskHardening)
		m.handle(func(command string, stdin io.Reader, stdout io.Writer) uint32 {
			if strings.Contains(command, " install ") {
				return c.install
			}
			return sm.exec(command, stdin, stdout)
		})
		doc := runFacts(t, cfg, env)
		rec := sm.record()
		if doc.Outcome != runresult.Failed || doc.Message != c.want || doc.Hardening != nil {
			t.Errorf("%s: outcome %s %q hardening %+v, want Failed %q", c.name, doc.Outcome, doc.Message, doc.Hardening, c.want)
		}
		if rec.oscap != nil || !rec.removed || len(sm.left()) != 0 {
			t.Errorf("%s: oscap ran as %q, removed %v, left %q", c.name, rec.oscap, rec.removed, sm.left())
		}
	}
}

func TestHardeningOverSSHWithoutContentDoesNotLogIn(t *testing.T) {
	cfg, env, _, _, m, _ := scanSetup(t, TaskHardening)
	cfg.OSFamily, cfg.OSVersion = "debian", "12"
	doc := runFacts(t, cfg, env)
	m.mu.Lock()
	logins := m.logins
	m.mu.Unlock()
	if doc.Outcome != runresult.Succeeded || doc.Message != MessageNoProfile || logins != 0 {
		t.Errorf("outcome %s %q logins %d, want Succeeded %s without a login", doc.Outcome, doc.Message, logins, MessageNoProfile)
	}
}

func TestEveryFamilyWithContentHasAScannerPackage(t *testing.T) {
	for family := range dataStreamProducts {
		if _, _, ok := oscapPackage(family, "9"); !ok {
			t.Errorf("the family %s has content but no scanner package", family)
		}
	}
	cases := []struct{ family, version, manager, pkg string }{
		{"ubuntu", "22.04", "apt", "libopenscap8"},
		{"ubuntu", "24.04", "apt", "openscap-scanner"},
		{"debian", "12", "apt", "libopenscap8"},
		{"debian", "13", "apt", "openscap-scanner"},
		{"rhel", "9", "dnf", "openscap-scanner"},
		{"almalinux", "9", "dnf", "openscap-scanner"},
	}
	for _, c := range cases {
		manager, pkg, ok := oscapPackage(c.family, c.version)
		if !ok || manager != c.manager || pkg != c.pkg {
			t.Errorf("%s %s: %s %s %v, want %s %s", c.family, c.version, manager, pkg, ok, c.manager, c.pkg)
		}
	}
	if _, _, ok := oscapPackage("windows", "2022"); ok {
		t.Error("windows has a scanner package")
	}
}

func TestScanArgumentsInSSHMode(t *testing.T) {
	base := []string{"--task=inventory", "--mode=ssh", "--machine=acme/ledger-db-1", "--run=machine-ops/scan-1",
		"--os-family=ubuntu", "--os-version=24.04", "--evidence-endpoint=https://s3.example.test", "--evidence-region=us-east-1",
		"--evidence-bucket=machine-evidence", "--evidence-prefix=acme/ledger-db-1/scan-1/"}
	pin := `--pinned-host-keys=[{"type":"ssh-ed25519","sha256":"SHA256:` + strings.Repeat("A", 43) + `"}]`
	cases := []struct {
		name  string
		extra []string
		ok    bool
	}{
		{"inventory", []string{"--address=10.0.0.5", "--openbao-address=https://bao.example.test", pin}, true},
		{"no address", []string{"--openbao-address=https://bao.example.test", pin}, false},
		{"no openbao", []string{"--address=10.0.0.5", pin}, false},
	}
	for _, c := range cases {
		_, err := ParseArgs(append(append([]string{}, base...), c.extra...))
		if (err == nil) != c.ok {
			t.Errorf("%s: error %v, want ok %v", c.name, err, c.ok)
		}
	}
	hardening := append(append([]string{}, base...), "--address=10.0.0.5", "--openbao-address=https://bao.example.test", pin,
		"--profile-id=xccdf_org.ssgproject.content_profile_cis_level1_server", "--content-release=0.1.82")
	hardening[0] = "--task=hardening"
	if _, err := ParseArgs(hardening); err != nil {
		t.Errorf("hardening: %v", err)
	}
}

// playbook reads the named playbook of the machine runner as plain YAML.
func playbook(t *testing.T, name string) (yaml.Node, []byte) {
	t.Helper()
	data, err := fs.ReadFile(os.DirFS("../../../../../../machine-runner/content/playbooks"), name)
	must(t, err)
	var doc yaml.Node
	must(t, yaml.Unmarshal(data, &doc))
	return doc, data
}

// find returns the mapping value of key in the first mapping, at any depth, whose
// member name equals name; with name empty, the first mapping that has key.
func find(n *yaml.Node, name, key string) *yaml.Node {
	if n.Kind == yaml.MappingNode {
		var named bool
		var value *yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i].Value, n.Content[i+1]
			if k == "name" && v.Value == name {
				named = true
			}
			if k == key {
				value = v
			}
		}
		if value != nil && (named || name == "") {
			return value
		}
	}
	for _, c := range n.Content {
		if v := find(c, name, key); v != nil {
			return v
		}
	}
	return nil
}

func argv(t *testing.T, doc *yaml.Node, task string) []string {
	t.Helper()
	cmd := find(doc, task, "ansible.builtin.command")
	if cmd == nil {
		t.Fatalf("the playbook has no command task %q", task)
	}
	var c struct {
		Argv []string `yaml:"argv"`
	}
	must(t, cmd.Decode(&c))
	return c.Argv
}

func TestInventoryPlaybookRunsTheTrivyOfTheRunner(t *testing.T) {
	doc, data := playbook(t, "inventory.yml")
	if got, want := argv(t, &doc, "Run trivy"), trivyArgs("{{ scan_dir.path }}", "{{ scan_budget }}"); !reflect.DeepEqual(got, want) {
		t.Errorf("the playbook runs %q, the runner %q", got, want)
	}
	environment := find(&doc, "", "trivy_environment")
	if environment == nil {
		t.Fatal("the playbook has no trivy_environment")
	}
	var pairs []string
	for i := 0; i+1 < len(environment.Content); i += 2 {
		pairs = append(pairs, environment.Content[i].Value+"="+environment.Content[i+1].Value)
	}
	if !reflect.DeepEqual(pairs, trivyEnv) {
		t.Errorf("the playbook sets %q, the runner %q", pairs, trivyEnv)
	}
	checkScanPlaybook(t, &doc, data)
}

// The playbook of each OpenSCAP task: hardening evaluates, harden applies the
// remediation of the data stream and evaluates again.
var oscapPlaybooks = map[string]evaluation{"hardening.yml": scanEval, "harden.yml": hardenEval}

func TestHardeningPlaybookRunsTheOscapOfTheRunner(t *testing.T) {
	for name, e := range oscapPlaybooks {
		t.Run(name, func(t *testing.T) { checkOscapPlaybook(t, name, e) })
	}
}

func checkOscapPlaybook(t *testing.T, name string, e evaluation) {
	doc, data := playbook(t, name)
	plain := oscapArgs(e, "{{ scan_dir.path }}", "{{ scan_budget }}", "{{ data_stream | basename }}", "{{ profile_id }}", false)
	if got := argv(t, &doc, "Run oscap"); !reflect.DeepEqual(got, plain) {
		t.Errorf("the playbook runs %q, the runner %q", got, plain)
	}
	tailored := oscapArgs(e, "{{ scan_dir.path }}", "{{ scan_budget }}", "{{ data_stream | basename }}", "{{ tailored_profile_id }}", true)
	if got := argv(t, &doc, "Run oscap with the tailoring"); !reflect.DeepEqual(got, tailored) {
		t.Errorf("the playbook runs %q, the runner %q", got, tailored)
	}
	for _, s := range []string{"/" + e.arf, "/" + e.results, "/" + e.task + ".completed", `"` + e.task + `\n"`} {
		if !strings.Contains(string(data), s) {
			t.Errorf("the playbook does not name %s of the task %s", s, e.task)
		}
	}
	pattern := find(&doc, "", "rule_result_pattern")
	if pattern == nil {
		t.Fatal("the playbook has no rule_result_pattern")
	}
	path := filepath.Join(t.TempDir(), FileHardeningARF)
	must(t, os.WriteFile(path, []byte(arf), 0o600))
	want, err := ReadARF(path)
	must(t, err)
	var got []RuleResult
	for _, m := range regexp.MustCompile(pattern.Value).FindAllStringSubmatch(arf, -1) {
		if m[2] != "notselected" {
			got = append(got, RuleResult{ID: m[1], Result: m[2]})
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the playbook reads %+v, the runner %+v", got, want)
	}
	if !strings.Contains(string(data), HardeningResultsSchema) {
		t.Errorf("the playbook does not write the schema %s", HardeningResultsSchema)
	}
	apt := find(&doc, "Install the scanner of the Debian family", "ansible.builtin.apt")
	if apt == nil {
		t.Fatal("the playbook has no apt task to install the scanner")
	}
	if lock := find(apt, "", "lock_timeout"); lock == nil || lock.Value != aptLockSeconds {
		t.Errorf("the apt task waits %v for the dpkg lock, the runner %s", lock, aptLockSeconds)
	}
	checkScanPlaybook(t, &doc, data)
}

// Both evaluations of the playbook accept exactly the exit codes the runner accepts.
func TestHardeningPlaybookAcceptsTheExitCodesOfTheRunner(t *testing.T) {
	var codes []string
	for _, c := range oscapResults {
		codes = append(codes, strconv.Itoa(c))
	}
	list := "[" + strings.Join(codes, ", ") + "]"
	for name := range oscapPlaybooks {
		doc, _ := playbook(t, name)
		for task, register := range map[string]string{"Run oscap": "oscap_plain", "Run oscap with the tailoring": "oscap_tailored"} {
			want := register + ".rc not in " + list
			if got := find(&doc, task, "failed_when"); got == nil || got.Value != want {
				t.Errorf("%s %s: failed_when %v, want %q", name, task, got, want)
			}
		}
	}
}

// The remediation runs oscap with --remediate under the same budget, stores its own
// result document and results, and counts a fixed rule as passed.
func TestHardenOverSSHRemediatesAndEvaluates(t *testing.T) {
	cfg, env, s3, _, _, sm := scanSetup(t, TaskHarden)
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded || !doc.Completed {
		t.Fatalf("outcome %s %q completed %v, want Succeeded", doc.Outcome, doc.Message, doc.Completed)
	}
	rec := sm.record()
	want := append([]string{"sudo", "-n"}, oscapArgs(hardenEval, scanDir, scanBudgetSeconds, "ssg-ubuntu2404-ds.xml", cfg.ProfileID, false)...)
	if !reflect.DeepEqual(rec.oscap, want) || !slices.Contains(rec.oscap, "--remediate") || !slices.Contains(rec.oscap, scanDir+"/"+FileHardenARF) {
		t.Errorf("oscap ran as %q, want %q", rec.oscap, want)
	}
	h := doc.Hardening
	if h == nil || h.Pass != 3 || h.Fail != 1 || !strings.HasSuffix(h.ResultsKey, FileHardenResults) {
		t.Errorf("hardening %+v, want 3 passed, 1 failed and the results of the remediation", h)
	}
	if k := kinds(doc); !slices.Contains(k, KindHardenARF) || !slices.Contains(k, KindHardenResults) || slices.Contains(k, KindHardeningResults) {
		t.Errorf("evidence %+v, want the result document and the results of the remediation", doc.Evidence)
	}
	if len(sm.left()) != 0 || !rec.removed || len(s3.keys()) == 0 || !markerExists(env, TaskHarden) {
		t.Errorf("the machine keeps %q (removed %v), stored %q, marker %v", sm.left(), rec.removed, s3.keys(), markerExists(env, TaskHarden))
	}
}

// The remediation with the tailoring runs oscap with --remediate and the tailoring file,
// of the tailored profile, as the evaluation of the scan does.
func TestHardenOverSSHRemediatesWithTheTailoring(t *testing.T) {
	cfg, env, _, _, _, sm := scanSetup(t, TaskHarden)
	cfg.DisabledRules = []string{"xccdf_org.ssgproject.content_rule_a"}
	sm.set(func(s *scanMachine) { s.hasOscap = true })
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded || !doc.Completed {
		t.Fatalf("outcome %s %q completed %v, want Succeeded", doc.Outcome, doc.Message, doc.Completed)
	}
	rec := sm.record()
	want := append([]string{"sudo", "-n"}, oscapArgs(hardenEval, scanDir, scanBudgetSeconds, "ssg-ubuntu2404-ds.xml", TailoredProfileID(cfg.ProfileID), true)...)
	if !reflect.DeepEqual(rec.oscap, want) || !slices.Contains(rec.oscap, "--remediate") || !slices.Contains(rec.oscap, scanDir+"/"+fileTailoring) {
		t.Errorf("oscap ran as %q, want %q", rec.oscap, want)
	}
}

// A remediation that is at work when the run is cancelled, or when the connection is lost,
// is not stopped, because a fix cut halfway can break the machine. Its work folder stays,
// because oscap still uses it, and the message says both.
func TestHardenOverSSHIsNotStopped(t *testing.T) {
	const goesOn = "; oscap changes the machine, so it was not stopped: it may go on there for up to 20m0s, " +
		"and its work folder " + scanDir + " is left on the machine"
	for _, tailored := range []bool{false, true} {
		for _, c := range []struct {
			name, message string
			outcome       runresult.Outcome
			lost, signal  bool
		}{
			{name: "cancel", outcome: runresult.Cancelled, message: "cancelled during oscap" + goesOn},
			{name: "lost connection", outcome: runresult.Incomplete, message: "oscap did not finish: ", lost: true},
			{name: "the shell around it killed", outcome: runresult.Incomplete, message: "oscap did not finish: stopped by the signal KILL", signal: true},
		} {
			t.Run(fmt.Sprintf("%s, tailored %v", c.name, tailored), func(t *testing.T) {
				cfg, env, _, _, m, sm := scanSetup(t, TaskHarden)
				if tailored {
					cfg.DisabledRules = []string{"xccdf_org.ssgproject.content_rule_a"}
				}
				sm.set(func(s *scanMachine) { s.hasOscap = true })
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				over, ended := make(chan struct{}), make(chan uint32, 1)
				var command string
				m.handle(func(line string, stdin io.Reader, stdout io.Writer) uint32 {
					if !strings.HasPrefix(inner(line), "sudo -n 'timeout'") {
						return sm.exec(line, stdin, stdout)
					}
					command = line
					sm.set(func(s *scanMachine) { s.writers++ })
					// The remediation is still at work when the run is over, and then ends.
					remediate := func() uint32 {
						select {
						case <-over:
						case <-sm.removing:
						}
						code := sm.exec(line, stdin, stdout)
						sm.set(func(s *scanMachine) { s.writers-- })
						ended <- code
						return code
					}
					switch {
					case c.signal:
						go remediate()
						return killed
					case c.lost:
						_ = stdout.(io.Closer).Close()
					default:
						cancel()
					}
					return remediate()
				})
				doc := Run(ctx, cfg, env)
				close(over)
				if code := <-ended; code != 2 {
					t.Errorf("the remediation ended with %d on the machine, want 2: it lost its work folder", code)
				}
				if strings.HasPrefix(command, stoppable("")) || !strings.HasPrefix(command, unstopped(scanDir, "")) {
					t.Errorf("the remediation ran as %q, want it under finishScript", command)
				}
				if doc.Outcome != c.outcome || !strings.HasPrefix(doc.Message, c.message) || !strings.HasSuffix(doc.Message, goesOn) {
					t.Errorf("outcome %s %q, want %s %q and that oscap goes on", doc.Outcome, doc.Message, c.outcome, c.message)
				}
				if rec := sm.record(); rec.removed || rec.overtaken || doc.Completed || markerExists(env, TaskHarden) {
					t.Errorf("folder removed %v under the running oscap %v, completed %v", rec.removed, rec.overtaken, doc.Completed)
				}
			})
		}
	}
}

// A harden run cancelled before oscap starts changes nothing and leaves nothing, and one
// whose oscap has ended, in whatever way, removes its folder.
func TestHardenOverSSHRemovesTheFolderWhenOscapDoesNotRun(t *testing.T) {
	for _, c := range []struct {
		name    string
		cancel  bool
		exit    uint32
		outcome runresult.Outcome
		message string
	}{
		{name: "cancelled during the copy", cancel: true, outcome: runresult.Cancelled,
			message: "cancelled during the copy of ssg-ubuntu2404-ds.xml"},
		{name: "oscap was killed", exit: 137, outcome: runresult.Failed, message: "oscap exited 137"},
		{name: "oscap failed", exit: 1, outcome: runresult.Failed, message: "oscap exited 1"},
		{name: "oscap ran out of its budget", exit: 124, outcome: runresult.Timeout, message: "oscap ran out of its budget of 20m0s"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, env, _, _, m, sm := scanSetup(t, TaskHarden)
			sm.set(func(s *scanMachine) { s.hasOscap, s.oscapExit = true, c.exit })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m.handle(func(command string, stdin io.Reader, stdout io.Writer) uint32 {
				if c.cancel && strings.HasPrefix(command, "umask 077 && cat > ") {
					return sm.runsUntilStopped(command, cancel, stdin, func() uint32 { return sm.exec(command, stdin, stdout) })
				}
				return sm.exec(command, stdin, stdout)
			})
			doc := Run(ctx, cfg, env)
			if doc.Outcome != c.outcome || doc.Message != c.message {
				t.Errorf("outcome %s %q, want %s %q", doc.Outcome, doc.Message, c.outcome, c.message)
			}
			rec := sm.record()
			if !rec.removed || len(sm.left()) != 0 || c.cancel && rec.oscap != nil {
				t.Errorf("removed %v, left %q, oscap ran as %q", rec.removed, sm.left(), rec.oscap)
			}
		})
	}
}

// The remediation runs only over SSH: the runner refuses it on a node, before any change.
func TestHardenIsRefusedOutsideSSH(t *testing.T) {
	cfg, env, _, _, m, sm := scanSetup(t, TaskHarden)
	cfg.Mode = ModeNode
	doc := runFacts(t, cfg, env)
	m.mu.Lock()
	logins := m.logins
	m.mu.Unlock()
	if want := messageNotSupported + "task " + TaskHarden; doc.Outcome != runresult.Refused || doc.Message != want || doc.Hardening != nil {
		t.Errorf("outcome %s %q hardening %+v, want Refused %q", doc.Outcome, doc.Message, doc.Hardening, want)
	}
	if chroot := args(t, env.OscapChroot); chroot != nil || len(sm.record().oscap) != 0 || logins != 0 {
		t.Errorf("oscap-chroot ran with %q, oscap over SSH %q, logins %d; want no run", chroot, sm.record().oscap, logins)
	}
}

// checkScanPlaybook holds the rules of every scan playbook: the budget of the runner,
// no step that hides its error and no certificate check switched off.
func checkScanPlaybook(t *testing.T, doc *yaml.Node, data []byte) {
	t.Helper()
	if budget := find(doc, "", "scan_budget"); budget == nil || budget.Value != scanBudgetSeconds {
		t.Errorf("scan_budget %v, want the runner's %s", budget, scanBudgetSeconds)
	}
	if find(doc, "", "ignore_"+"errors") != nil {
		t.Error("a step of the playbook hides its error")
	}
	if v := find(doc, "", "validate_"+"certs"); v != nil && v.Value != "true" {
		t.Error("a step of the playbook does not check certificates")
	}
	if strings.Contains(string(data), "0.0.0.0") {
		t.Error("the playbook names an address")
	}
}

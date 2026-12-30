package runner

import (
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// enrolPassword has a quote, a space and a dollar, so a password that reached a
// command line unquoted would break it.
const enrolPassword = "it's a $ecret"

// stepRun is one command the fake machine ran and what it read on its input.
type stepRun struct{ command, stdin string }

// enrolSetup gives an enrolment of acme/ledger-db-1 with the credential of user,
// a machine that accepts it, and the commands the machine runs; a command for
// which fail returns true exits 1 after writing the password to its output.
func enrolSetup(t *testing.T, user string, fail func(command string) bool) (Config, Env, *fakeS3, *fakeBao, *fakeMachine, func() []stepRun) {
	t.Helper()
	cfg, env, s3, bao, m := factsSetup(t)
	cfg.Task, cfg.EnrolVersion = TaskEnrol, 2
	bao.enrol, bao.enrolAt = map[string]string{"username": user, "password": enrolPassword}, "2"
	m.mu.Lock()
	m.accounts = map[string]string{user: enrolPassword}
	m.mu.Unlock()
	var mu sync.Mutex
	var runs []stepRun
	m.handle(func(command string, stdin io.Reader, stdout io.Writer) uint32 {
		if !strings.HasPrefix(command, "sudo -S ") && !strings.HasPrefix(command, "sh -c ") {
			return 1 // a read of the facts the machine does not answer
		}
		in, _ := io.ReadAll(stdin)
		mu.Lock()
		runs = append(runs, stepRun{command, string(in)})
		mu.Unlock()
		if fail != nil && fail(command) {
			_, _ = stdout.Write([]byte("sudo: " + enrolPassword + " was refused\n"))
			return 1
		}
		return 0
	})
	saved := enrolRedial
	enrolRedial = []time.Duration{0, 0, 0}
	t.Cleanup(func() { enrolRedial = saved })
	return cfg, env, s3, bao, m, func() []stepRun {
		mu.Lock()
		defer mu.Unlock()
		return append([]stepRun(nil), runs...)
	}
}

// unquote reads one word that shellWord quoted.
func unquote(t *testing.T, word string) string {
	t.Helper()
	if len(word) < 2 || word[0] != '\'' || word[len(word)-1] != '\'' {
		t.Fatalf("%q is not one quoted word", word)
	}
	parts := strings.Split(word[1:len(word)-1], `'\''`)
	for _, p := range parts {
		if strings.Contains(p, "'") {
			t.Fatalf("%q has a quote that ends the word", word)
		}
	}
	return strings.Join(parts, "'")
}

// wantSteps are the commands of the steps with the CA key of bao and the principal
// mr-acme in place of the placeholders.
func wantSteps(bao *fakeBao) []string {
	ca := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(bao.ca.PublicKey())))
	values := strings.NewReplacer("{{ ca_public_key | quote }}", "'"+ca+"'", "{{ principal | quote }}", "'mr-acme'")
	out := make([]string, len(enrolSteps))
	for i, s := range enrolSteps {
		out[i] = values.Replace(s.Command)
	}
	if !strings.Contains(strings.Join(out, "\n"), "'"+ca+"'") || !strings.Contains(strings.Join(out, "\n"), "'mr-acme'") {
		panic("the steps lost the CA key or the principal")
	}
	return out
}

func TestEnrolConfiguresCatalystOpsAndReadsTheFactsWithTheCertificate(t *testing.T) {
	cfg, env, s3, bao, m, runs := enrolSetup(t, "admin", nil)
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded || !doc.Completed {
		t.Fatalf("outcome %s %q completed %v, want Succeeded", doc.Outcome, doc.Message, doc.Completed)
	}
	if !strings.HasPrefix(doc.Message, "enrolled as catalyst-ops; certificate valid until ") {
		t.Errorf("message %q", doc.Message)
	}
	want := wantSteps(bao)
	got := runs()
	if len(got) != len(want) {
		t.Fatalf("the machine ran %d commands, want the %d steps: %+v", len(got), len(want), got)
	}
	for i, r := range got {
		word, ok := strings.CutPrefix(r.command, "sudo -S -p '' sh -c ")
		if !ok {
			t.Fatalf("step %d ran %q, not through sudo and sh", i, r.command)
		}
		if cmd := unquote(t, word); cmd != want[i] {
			t.Errorf("step %d ran\n%s\nwant\n%s", i, cmd, want[i])
		}
		if r.stdin != enrolPassword+"\n" {
			t.Errorf("step %d read %q, want the password for sudo", i, r.stdin)
		}
	}
	if len(doc.HostKeys) != 1 || doc.HostKeys[0] != m.pin() {
		t.Errorf("host keys %+v, want the key the machine offered %+v", doc.HostKeys, m.pin())
	}
	if doc.Fingerprint == nil || doc.Fingerprint.FirmwareUUID != "4c4c4544-0042-3510-8048-b4c04f4e4332" {
		t.Errorf("fingerprint %+v", doc.Fingerprint)
	}
	if len(doc.Evidence) != 1 || doc.Evidence[0].Kind != KindFacts || len(s3.keys()) != 1 {
		t.Errorf("evidence %+v stored %v, want the one facts file", doc.Evidence, s3.keys())
	}
	if m.logins != 1 || bao.reads != 1 || bao.asked["valid_principals"] != "mr-acme" || bao.query != "version=2" {
		t.Errorf("certificate logins %d, credential reads %d of %q, principal %q; want 1, 1 of version=2, mr-acme",
			m.logins, bao.reads, bao.query, bao.asked["valid_principals"])
	}
	// The credential is read with a token of the role workload (the subtree of the
	// run's own account), the certificate signed with one of the role machine-runner.
	if strings.Join(bao.roles, " ") != "workload machine-runner" {
		t.Errorf("OpenBao logins at roles %v, want workload then machine-runner", bao.roles)
	}
}

// TestEnrolReadsOnlyTheVersionOfItsRun: a run reads the one version of the
// credential it was made with; when OpenBao holds that version no more (it was
// destroyed) while another version holds a credential, the run is AuthFailed
// and no step runs.
func TestEnrolReadsOnlyTheVersionOfItsRun(t *testing.T) {
	for _, version := range []int64{1, 3} {
		cfg, env, s3, bao, m, runs := enrolSetup(t, "admin", nil)
		cfg.EnrolVersion = version
		doc := runFacts(t, cfg, env)
		if doc.Outcome != runresult.AuthFailed || !strings.HasPrefix(doc.Message, "the enrolment credential was not read: ") {
			t.Errorf("version %d: outcome %s %q, want AuthFailed", version, doc.Outcome, doc.Message)
		}
		if want := "version=" + strconv.FormatInt(version, 10); bao.query != want || bao.reads != 1 {
			t.Errorf("version %d: %d reads of %q, want 1 of %q", version, bao.reads, bao.query, want)
		}
		if len(runs()) != 0 || m.logins != 0 || len(s3.keys()) != 0 {
			t.Errorf("version %d: %d steps, %d logins, stored %v; want nothing", version, len(runs()), m.logins, s3.keys())
		}
	}
}

func TestEnrolAsRootRunsTheStepsWithoutSudo(t *testing.T) {
	cfg, env, _, bao, _, runs := enrolSetup(t, "root", nil)
	if doc := runFacts(t, cfg, env); doc.Outcome != runresult.Succeeded {
		t.Fatalf("outcome %s %q, want Succeeded", doc.Outcome, doc.Message)
	}
	want := wantSteps(bao)
	for i, r := range runs() {
		word, ok := strings.CutPrefix(r.command, "sh -c ")
		if !ok || unquote(t, word) != want[i] || r.stdin != "" {
			t.Errorf("step %d ran %q with input %q, want sh -c of the step and no input", i, r.command, r.stdin)
		}
	}
}

func TestEnrolStepThatFailsStopsTheRunAndHidesThePassword(t *testing.T) {
	cfg, env, s3, _, m, runs := enrolSetup(t, "admin", func(c string) bool { return strings.Contains(c, "visudo") })
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Failed || doc.Completed {
		t.Fatalf("outcome %s %q completed %v, want Failed", doc.Outcome, doc.Message, doc.Completed)
	}
	if !strings.Contains(doc.Message, `the step "Let catalyst-ops use sudo without a password" failed`) ||
		!strings.Contains(doc.Message, "[redacted]") || strings.Contains(doc.Message, enrolPassword) {
		t.Errorf("message %q, want the step named and the password hidden", doc.Message)
	}
	if n := len(runs()); n != 2 || m.logins != 0 || len(s3.keys()) != 0 {
		t.Errorf("ran %d steps, %d certificate logins, stored %v; want 2, 0, nothing", n, m.logins, s3.keys())
	}
}

func TestEnrolWithAWrongPasswordRunsNothing(t *testing.T) {
	cfg, env, s3, _, m, runs := enrolSetup(t, "admin", nil)
	m.mu.Lock()
	m.accounts = map[string]string{"admin": "another"}
	m.mu.Unlock()
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.AuthFailed || !strings.Contains(doc.Message, "refused the enrolment credential") ||
		strings.Contains(doc.Message, enrolPassword) {
		t.Fatalf("outcome %s %q, want AuthFailed naming the credential", doc.Outcome, doc.Message)
	}
	if n := len(runs()); n != 0 || m.logins != 0 || len(s3.keys()) != 0 {
		t.Errorf("ran %d steps, %d certificate logins, stored %v; want nothing", n, m.logins, s3.keys())
	}
}

func TestEnrolWithoutACredentialInOpenBaoIsAuthFailed(t *testing.T) {
	for _, data := range []map[string]string{nil, {"username": "admin"}, {"password": enrolPassword}} {
		cfg, env, _, bao, _, runs := enrolSetup(t, "admin", nil)
		bao.enrol = data
		doc := runFacts(t, cfg, env)
		if doc.Outcome != runresult.AuthFailed || !strings.HasPrefix(doc.Message, "the enrolment credential was not read: ") ||
			strings.Contains(doc.Message, enrolPassword) {
			t.Errorf("%v: outcome %s %q, want AuthFailed", data, doc.Outcome, doc.Message)
		}
		if bao.reads != 1 || len(runs()) != 0 {
			t.Errorf("%v: %d reads, %d steps; want 1, 0", data, bao.reads, len(runs()))
		}
	}
}

// TestEnrolCredentialThatFailedToReadIsNotAbsent: a login OpenBao refuses or a
// read it fails ends the run AuthFailed naming OpenBao's answer, never as an
// entry that is absent, and no step runs.
func TestEnrolCredentialThatFailedToReadIsNotAbsent(t *testing.T) {
	for _, c := range []struct {
		name   string
		edit   func(*fakeBao)
		reads  int
		answer string
	}{
		{"the login refused", func(b *fakeBao) { b.loginCode = 403 }, 0, "answered 403"},
		{"the read failed", func(b *fakeBao) { b.enrolCode = 503 }, 1, "answered 503: sealed"},
	} {
		cfg, env, s3, bao, m, runs := enrolSetup(t, "admin", nil)
		c.edit(bao)
		doc := runFacts(t, cfg, env)
		if doc.Outcome != runresult.AuthFailed || !strings.HasPrefix(doc.Message, "the enrolment credential was not read: ") ||
			!strings.Contains(doc.Message, c.answer) || strings.Contains(doc.Message, "absent") || strings.Contains(doc.Message, enrolPassword) {
			t.Errorf("%s: outcome %s %q, want AuthFailed naming %q", c.name, doc.Outcome, doc.Message, c.answer)
		}
		if bao.reads != c.reads || len(runs()) != 0 || m.logins != 0 || len(s3.keys()) != 0 {
			t.Errorf("%s: %d reads, %d steps, %d logins, stored %v; want %d reads and nothing else", c.name, bao.reads, len(runs()), m.logins, s3.keys(), c.reads)
		}
	}
}

func TestEnrolLogsInAgainWhileSshdReloads(t *testing.T) {
	for _, c := range []struct {
		refused int
		want    runresult.Outcome
	}{{2, runresult.Succeeded}, {3, runresult.AuthFailed}} {
		cfg, env, _, _, m, _ := enrolSetup(t, "admin", nil)
		m.mu.Lock()
		m.refuse = c.refused
		m.mu.Unlock()
		doc := runFacts(t, cfg, env)
		if doc.Outcome != c.want {
			t.Errorf("%d refusals: outcome %s %q, want %s", c.refused, doc.Outcome, doc.Message, c.want)
		}
	}
}

func TestEnrolPlaybookHasTheStepsOfTheRunner(t *testing.T) {
	data, err := os.ReadFile("../../../../../../machine-runner/content/playbooks/enrol.yml")
	must(t, err)
	var plays []struct {
		Hosts string `yaml:"hosts"`
		Tasks []struct {
			Name   string `yaml:"name"`
			Shell  string `yaml:"ansible.builtin.shell"`
			Become bool   `yaml:"become"`
		} `yaml:"tasks"`
	}
	must(t, yaml.Unmarshal(data, &plays))
	if len(plays) != 1 || plays[0].Hosts != "all" || len(plays[0].Tasks) != len(enrolSteps) {
		t.Fatalf("the playbook has %d plays, want one for all hosts with %d tasks", len(plays), len(enrolSteps))
	}
	for i, task := range plays[0].Tasks {
		s := enrolSteps[i]
		if task.Name != s.Name || task.Shell != s.Command || !task.Become {
			t.Errorf("task %d is %s %q become %v; the runner runs %s %q as root", i, task.Name, task.Shell, task.Become, s.Name, s.Command)
		}
	}
}

func TestEnrolArguments(t *testing.T) {
	base := []string{"--task=enrol", "--mode=ssh", "--machine=acme/ledger-db-1", "--run=machine-ops/enrol-1",
		"--address=10.0.0.5", "--evidence-endpoint=https://s3.example.test", "--evidence-region=us-east-1",
		"--evidence-bucket=machine-evidence", "--evidence-prefix=acme/ledger-db-1/enrol-1/"}
	got, err := ParseArgs(append(base, "--openbao-address=https://bao.example.test", "--enrol-version=7"))
	if err != nil || got.EnrolVersion != 7 {
		t.Errorf("enrol: version %d, %v; want 7", got.EnrolVersion, err)
	}
	if _, err := ParseArgs(append(base, "--enrol-version=7")); err == nil {
		t.Error("enrol was accepted without OpenBao")
	}
	for value, want := range map[string]string{
		"":       "--enrol-version must be a whole number of 1 or more",
		"0":      "--enrol-version must be a whole number of 1 or more",
		"-1":     "--enrol-version must be a whole number of 1 or more",
		"1.5":    "--enrol-version must be a whole number of 1 or more",
		"latest": "--enrol-version must be a whole number of 1 or more",
	} {
		args := append(append([]string(nil), base...), "--openbao-address=https://bao.example.test")
		if value != "" {
			args = append(args, "--enrol-version="+value)
		}
		if _, err := ParseArgs(args); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("--enrol-version %q: %v, want %q", value, err, want)
		}
	}
	if got, err := ParseArgs(append(append([]string(nil), base...), "--openbao-address=https://bao.example.test", "--enrol-version=1")); err != nil || got.EnrolVersion != 1 {
		t.Errorf("version 1: %d, %v", got.EnrolVersion, err)
	}
	facts := append([]string{"--task=facts"}, base[1:]...)
	if got, err := ParseArgs(append(append([]string(nil), facts...), "--openbao-address=https://bao.example.test")); err != nil || got.EnrolVersion != 0 {
		t.Errorf("facts: version %d, %v", got.EnrolVersion, err)
	}
	if _, err := ParseArgs(append(facts, "--openbao-address=https://bao.example.test", "--enrol-version=7")); err == nil ||
		!strings.Contains(err.Error(), "--enrol-version belongs to the task enrol") {
		t.Errorf("facts with a version: %v", err)
	}
}

// TestEnrolSecretIsThePathOfTheMachine: the credential is in the subtree of the
// runner account of the machine's namespace, one entry per machine.
func TestEnrolSecretIsThePathOfTheMachine(t *testing.T) {
	for ref, want := range map[Ref]string{
		{Namespace: "acme", Name: "ledger-db-1"}: "machine-ops/sa/mr-acme/enrol-ledger-db-1/e1",
		{Namespace: "shop", Name: "vm-a"}:        "machine-ops/sa/mr-shop/enrol-vm-a/e1",
	} {
		if got := EnrolSecret(ref); got != want {
			t.Errorf("%s/%s: path %q, want %q", ref.Namespace, ref.Name, got, want)
		}
	}
}

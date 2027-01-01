package runner

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// fakeBao is OpenBao for the task facts: the Kubernetes login of the roles
// machine-runner and workload and the SSH role machine-ops, signing with a real CA key.
type fakeBao struct {
	srv       *httptest.Server
	ca        ssh.Signer
	jwt       string
	principal string        // when set, the principals signed (comma separated) instead of the one asked
	loginCode int           // when set, the login answers this status
	hostCert  bool          // when set, a host certificate is signed instead of a user certificate
	forever   bool          // when set, the certificate never expires
	lifetime  time.Duration // when set, the certificate is valid this long instead of 30 minutes
	mu        sync.Mutex
	asked     map[string]string // the last body of the sign request
	enrol     map[string]string // the data of the enrolment entry of acme/ledger-db-1; none when nil
	enrolCode int               // when set, the read of the enrolment entry answers this status
	reads     int               // the reads of the enrolment entry
	// enrolAt is the version that holds enrol: a read of any other version answers 404,
	// as OpenBao does for a version destroyed or not yet written. query is the query of
	// the last read of the enrolment entry.
	enrolAt string
	query   string
	roles   []string // the roles logged in at, in order
	// join is the version joinAt of the join secret of acme/ledger-db-1.
	join      map[string]string
	joinAt    string
	joinReads int
}

func newFakeBao(t *testing.T) *fakeBao {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	ca, err := ssh.NewSignerFromKey(key)
	must(t, err)
	b := &fakeBao{ca: ca, jwt: "projected-token"}
	b.srv = httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *fakeBao) serve(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch r.URL.Path {
	case "/v1/auth/kubernetes/login":
		// Each role answers its own token: the sign takes only the token of the role
		// machine-runner, the read of the enrolment entry only that of the role workload.
		token := map[string]string{OpenBaoAuthRole: "bao-token", "workload": "read-token"}[body["role"]]
		if b.loginCode != 0 || token == "" || body["jwt"] != b.jwt {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
			return
		}
		b.mu.Lock()
		b.roles = append(b.roles, body["role"])
		b.mu.Unlock()
		_, _ = w.Write([]byte(`{"auth":{"client_token":"` + token + `"}}`))
	case "/v1/ssh/sign/" + OpenBaoSSHRole:
		b.mu.Lock()
		b.asked = body
		b.mu.Unlock()
		if r.Header.Get("X-Vault-Token") != "bao-token" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(body["public_key"]))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		principal := body["valid_principals"]
		if b.principal != "" {
			principal = b.principal
		}
		certType := uint32(ssh.UserCert)
		if b.hostCert {
			certType = ssh.HostCert
		}
		cert := &ssh.Certificate{Key: pub, CertType: certType, KeyId: "run", ValidPrincipals: strings.Split(principal, ","),
			ValidAfter: certSeconds(time.Now().Add(-time.Minute)), ValidBefore: certSeconds(time.Now().Add(30 * time.Minute))}
		if b.lifetime != 0 {
			cert.ValidBefore = certSeconds(time.Now().Add(b.lifetime))
		}
		if b.forever {
			cert.ValidBefore = ssh.CertTimeInfinity
		}
		if err := cert.SignCert(rand.Reader, b.ca); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		out, _ := json.Marshal(map[string]any{"data": map[string]string{"signed_key": string(ssh.MarshalAuthorizedKey(cert))}})
		_, _ = w.Write(out)
	case "/v1/mounted/data/machine-ops/sa/mr-acme/enrol-ledger-db-1/e1":
		b.mu.Lock()
		b.reads++
		b.query = r.URL.RawQuery
		data, code := b.enrol, b.enrolCode
		if r.URL.Query().Get("version") != b.enrolAt {
			data = nil
		}
		b.mu.Unlock()
		if r.Method != http.MethodGet || r.Header.Get("X-Vault-Token") != "read-token" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if code != 0 {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"errors":["sealed"]}`))
			return
		}
		if data == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		out, _ := json.Marshal(map[string]any{"data": map[string]any{"data": data}})
		_, _ = w.Write(out)
	case "/v1/mounted/data/machine-ops/sa/mr-acme/enrol-ledger-db-1/j1":
		b.mu.Lock()
		b.joinReads++
		b.mu.Unlock()
		if r.Header.Get("X-Vault-Token") != "read-token" || r.URL.Query().Get("version") != b.joinAt {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		out, _ := json.Marshal(map[string]any{"data": map[string]any{"data": b.join}})
		_, _ = w.Write(out)
	case "/v1/ssh/public_key":
		_, _ = w.Write(ssh.MarshalAuthorizedKey(b.ca.PublicKey()))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// fakeMachine is an SSH server that trusts one user CA for the account
// catalyst-ops and the principal mr-acme, and answers the commands of the
// task facts.
type fakeMachine struct {
	ln       net.Listener
	hostKey  ssh.Signer
	ca       ssh.PublicKey
	commands map[string]string // command -> output; any other command exits 1, or goes to exec
	mu       sync.Mutex
	logins   int
	exec     func(command string, stdin io.Reader, stdout io.Writer) uint32
	accounts map[string]string // user -> password of the password logins; none when nil
	refuse   int               // the certificate logins still to refuse, as a reloading sshd does
}

// killed is the status an exec returns for a command that the signal KILL stopped.
const killed = ^uint32(0)

// handle sends every command that is not in commands to exec, which reads the input of
// the command, writes its output and returns its exit status, or killed.
func (m *fakeMachine) handle(exec func(command string, stdin io.Reader, stdout io.Writer) uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.exec = exec
}

func newFakeMachine(t *testing.T, ca ssh.PublicKey) *fakeMachine {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	hostKey, err := ssh.NewSignerFromKey(key)
	must(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	m := &fakeMachine{ln: ln, hostKey: hostKey, ca: ca, commands: map[string]string{
		"sudo -n cat /sys/class/dmi/id/product_uuid": "4C4C4544-0042-3510-8048-B4C04F4E4332\n",
		"cat /var/lib/cloud/data/instance-id":        "i-0abc\n",
		"cat /sys/class/dmi/id/product_serial":       "SN-42\n",
		"cat /etc/machine-id":                        "0123456789abcdef0123456789abcdef\n",
		"uname -r":                                   "6.8.0-45-generic\n",
		"uname -m":                                   "x86_64\n",
		"cat /etc/os-release":                        "NAME=\"Ubuntu\"\nID=ubuntu\nVERSION_ID=\"24.04\"\n",
	}}
	t.Cleanup(func() { _ = ln.Close() })
	go m.accept()
	return m
}

func (m *fakeMachine) port() int { return m.ln.Addr().(*net.TCPAddr).Port }

func (m *fakeMachine) accept() {
	checker := &ssh.CertChecker{IsUserAuthority: func(k ssh.PublicKey) bool {
		return string(k.Marshal()) == string(m.ca.Marshal())
	}}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		cert, ok := key.(*ssh.Certificate)
		if !ok || c.User() != SSHUser || !checker.IsUserAuthority(cert.SignatureKey) {
			return nil, errors.New("refused")
		}
		if err := checker.CheckCert("mr-acme", cert); err != nil {
			return nil, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.refuse > 0 {
			m.refuse--
			return nil, errors.New("refused")
		}
		m.logins++
		return &ssh.Permissions{}, nil
	}, PasswordCallback: func(c ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if want, ok := m.accounts[c.User()]; !ok || want != string(password) {
			return nil, errors.New("refused")
		}
		return &ssh.Permissions{}, nil
	}}
	cfg.AddHostKey(m.hostKey)
	for {
		conn, err := m.ln.Accept()
		if err != nil {
			return
		}
		go m.serve(conn, cfg)
	}
}

func (m *fakeMachine) serve(conn net.Conn, cfg *ssh.ServerConfig) {
	_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		_ = conn.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, in, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer func() { _ = ch.Close() }()
			for req := range in {
				if req.Type != "exec" || len(req.Payload) < 4 {
					_ = req.Reply(false, nil)
					continue
				}
				_ = req.Reply(true, nil)
				command := string(req.Payload[4:])
				m.mu.Lock()
				out, ok := m.commands[command]
				exec := m.exec
				m.mu.Unlock()
				status := uint32(0)
				switch {
				case ok:
				case exec != nil:
					status = exec(command, ch, ch)
				default:
					status = 1
				}
				_, _ = ch.Write([]byte(out))
				if status == killed {
					_, _ = ch.SendRequest("exit-signal", false, ssh.Marshal(struct {
						Signal     string
						CoreDumped bool
						Error      string
						Lang       string
					}{Signal: "KILL"}))
					return
				}
				payload := make([]byte, 4)
				binary.BigEndian.PutUint32(payload, status)
				_, _ = ch.SendRequest("exit-status", false, payload)
				return
			}
		}()
	}
}

func (m *fakeMachine) pin() runresult.HostKey {
	return runresult.HostKey{Type: m.hostKey.PublicKey().Type(), SHA256: ssh.FingerprintSHA256(m.hostKey.PublicKey())}
}

// factsSetup gives a facts run against a fake machine and a fake OpenBao.
func factsSetup(t *testing.T) (Config, Env, *fakeS3, *fakeBao, *fakeMachine) {
	t.Helper()
	s3 := newFakeS3(t)
	bao := newFakeBao(t)
	m := newFakeMachine(t, bao.ca.PublicKey())
	env := testEnv(t, s3)
	env.SSHPort = m.port()
	env.TokenFile = filepath.Join(t.TempDir(), "token")
	must(t, os.WriteFile(env.TokenFile, []byte(bao.jwt+"\n"), 0o600))
	cfg := config(TaskFacts, s3)
	cfg.Mode, cfg.OSFamily, cfg.OSVersion = ModeSSH, "", ""
	cfg.Address, cfg.OpenBaoAddress = "127.0.0.1", bao.srv.URL
	return cfg, env, s3, bao, m
}

func runFacts(t *testing.T, cfg Config, env Env) runresult.Document {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return Run(ctx, cfg, env)
}

func TestFactsFirstRunTrustsTheOfferedKeyAndStoresTheFacts(t *testing.T) {
	cfg, env, s3, bao, m := factsSetup(t)
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded || !doc.Completed {
		t.Fatalf("outcome %s %q completed %v, want Succeeded", doc.Outcome, doc.Message, doc.Completed)
	}
	if !strings.HasPrefix(doc.Message, "certificate valid until ") {
		t.Errorf("message %q does not say until when the certificate is valid", doc.Message)
	}
	if len(doc.HostKeys) != 1 || doc.HostKeys[0] != m.pin() {
		t.Errorf("host keys %+v, want the machine's key %+v", doc.HostKeys, m.pin())
	}
	want := runresult.Fingerprint{FirmwareUUID: "4c4c4544-0042-3510-8048-b4c04f4e4332", Serial: "SN-42",
		MachineID: "0123456789abcdef0123456789abcdef"}
	if doc.Fingerprint == nil || *doc.Fingerprint != want {
		t.Errorf("fingerprint %+v, want %+v (an instance identifier that is not a UUID is dropped)", doc.Fingerprint, want)
	}
	if doc.OS == nil || *doc.OS != (runresult.OS{Family: "ubuntu", Version: "24.04", Arch: "x86_64", Kernel: "6.8.0-45-generic"}) {
		t.Errorf("os %+v", doc.OS)
	}
	if len(doc.Evidence) != 1 || doc.Evidence[0].Kind != KindFacts || doc.Evidence[0].Key != cfg.Evidence.Prefix+FileFacts {
		t.Errorf("evidence %+v, want the one facts file", doc.Evidence)
	}
	if bao.asked["valid_principals"] != "mr-acme" || bao.asked["ttl"] != "30m0s" || bao.asked["cert_type"] != "user" {
		t.Errorf("sign request %v, want the principal mr-acme, 30 minutes, a user certificate", bao.asked)
	}
	if got := s3.keys(); len(got) != 1 {
		t.Errorf("stored %v, want one file", got)
	}
}

func TestFactsPinnedKeyIsTrusted(t *testing.T) {
	cfg, env, _, _, m := factsSetup(t)
	cfg.PinnedHostKeys = []runresult.HostKey{m.pin()}
	if doc := runFacts(t, cfg, env); doc.Outcome != runresult.Succeeded {
		t.Fatalf("outcome %s %q, want Succeeded", doc.Outcome, doc.Message)
	}
}

func TestFactsChangedHostKeyIsIdentityMismatchAndStoresNothing(t *testing.T) {
	cfg, env, s3, _, m := factsSetup(t)
	cfg.PinnedHostKeys = []runresult.HostKey{{Type: ssh.KeyAlgoED25519, SHA256: "SHA256:" + strings.Repeat("A", 43)}}
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.IdentityMismatch || !strings.Contains(doc.Message, m.pin().SHA256) {
		t.Fatalf("outcome %s %q, want IdentityMismatch naming the offered key", doc.Outcome, doc.Message)
	}
	if s3.requests() != 0 || m.logins != 0 {
		t.Errorf("%d store requests and %d logins, want none", s3.requests(), m.logins)
	}
	if _, err := os.Stat(filepath.Join(env.WorkDir, FileFacts)); err == nil {
		t.Error("the facts file was written")
	}
}

func TestFactsPinOfAnotherKeyTypeIsIdentityMismatch(t *testing.T) {
	cfg, env, _, _, _ := factsSetup(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	pub, err := ssh.NewPublicKey(&key.PublicKey)
	must(t, err)
	cfg.PinnedHostKeys = []runresult.HostKey{{Type: pub.Type(), SHA256: ssh.FingerprintSHA256(pub)}}
	if doc := runFacts(t, cfg, env); doc.Outcome != runresult.IdentityMismatch {
		t.Fatalf("outcome %s %q, want IdentityMismatch", doc.Outcome, doc.Message)
	}
}

func TestFactsOtherFingerprintIsIdentityMismatch(t *testing.T) {
	cfg, env, s3, _, _ := factsSetup(t)
	cfg.ExpectedFingerprint = &runresult.Fingerprint{FirmwareUUID: "00000000-0000-0000-0000-000000000001", MachineID: "0123456789abcdef0123456789abcdef"}
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.IdentityMismatch || s3.requests() != 0 {
		t.Fatalf("outcome %s %q with %d store requests, want IdentityMismatch storing nothing", doc.Outcome, doc.Message, s3.requests())
	}
	cfg.ExpectedFingerprint.FirmwareUUID = "4C4C4544-0042-3510-8048-B4C04F4E4332"
	if doc := runFacts(t, cfg, env); doc.Outcome != runresult.Succeeded {
		t.Fatalf("the same firmware UUID in capitals: outcome %s %q, want Succeeded", doc.Outcome, doc.Message)
	}
}

func TestFactsCertificateFailuresAreAuthFailed(t *testing.T) {
	t.Run("login refused", func(t *testing.T) {
		cfg, env, _, bao, m := factsSetup(t)
		bao.loginCode = http.StatusForbidden
		doc := runFacts(t, cfg, env)
		if doc.Outcome != runresult.AuthFailed || m.logins != 0 {
			t.Fatalf("outcome %s %q, %d logins; want AuthFailed and no session", doc.Outcome, doc.Message, m.logins)
		}
	})
	for name, principals := range map[string]string{
		"certificate for another principal":          "mr-other",
		"certificate for the principal and one more": "mr-acme,mr-other", // the machine would accept it
	} {
		t.Run(name, func(t *testing.T) {
			cfg, env, _, bao, m := factsSetup(t)
			bao.principal = principals
			doc := runFacts(t, cfg, env)
			if doc.Outcome != runresult.AuthFailed || m.logins != 0 || !strings.Contains(doc.Message, "not for the principal mr-acme") {
				t.Fatalf("outcome %s %q, %d logins; want AuthFailed by the principal check and no session", doc.Outcome, doc.Message, m.logins)
			}
		})
	}
	t.Run("certificate that never expires", func(t *testing.T) {
		cfg, env, _, bao, m := factsSetup(t)
		bao.forever = true
		doc := runFacts(t, cfg, env)
		if doc.Outcome != runresult.AuthFailed || m.logins != 0 || !strings.Contains(doc.Message, "never expires") {
			t.Fatalf("outcome %s %q, %d logins; want AuthFailed and no session", doc.Outcome, doc.Message, m.logins)
		}
	})
	t.Run("certificate valid longer than asked", func(t *testing.T) {
		cfg, env, _, bao, m := factsSetup(t)
		bao.lifetime = 2 * time.Hour // the runner asks for 30 minutes
		doc := runFacts(t, cfg, env)
		if doc.Outcome != runresult.AuthFailed || m.logins != 0 || !strings.Contains(doc.Message, "longer than") {
			t.Fatalf("outcome %s %q, %d logins; want AuthFailed by the lifetime check and no session", doc.Outcome, doc.Message, m.logins)
		}
	})
	t.Run("host certificate", func(t *testing.T) {
		cfg, env, _, bao, m := factsSetup(t)
		bao.hostCert = true // the fake machine does not look at the type: only the runner's check refuses it
		doc := runFacts(t, cfg, env)
		if doc.Outcome != runresult.AuthFailed || m.logins != 0 || !strings.Contains(doc.Message, "not a user certificate") {
			t.Fatalf("outcome %s %q, %d logins; want AuthFailed by the type check and no session", doc.Outcome, doc.Message, m.logins)
		}
	})
	t.Run("machine trusts another authority", func(t *testing.T) {
		cfg, env, _, _, m := factsSetup(t)
		other := newFakeBao(t)
		m.ca = other.ca.PublicKey()
		doc := runFacts(t, cfg, env)
		if doc.Outcome != runresult.AuthFailed {
			t.Fatalf("outcome %s %q, want AuthFailed", doc.Outcome, doc.Message)
		}
	})
}

func TestFactsClosedPortIsUnreachable(t *testing.T) {
	cfg, env, _, _, m := factsSetup(t)
	_ = m.ln.Close()
	if doc := runFacts(t, cfg, env); doc.Outcome != runresult.Unreachable {
		t.Fatalf("outcome %s %q, want Unreachable", doc.Outcome, doc.Message)
	}
}

func TestHostKeyAlgorithms(t *testing.T) {
	if got := (&hostKeyCheck{}).algorithms(); len(got) != 0 {
		t.Fatalf("no pin offers %q, want nothing so that every algorithm is offered", got)
	}
	// An RSA key is shown only under its SHA-2 signature names; the old ssh-rsa name
	// is not offered, and a key type pinned twice is offered once.
	check := &hostKeyCheck{pins: []runresult.HostKey{{Type: ssh.KeyAlgoRSA}, {Type: ssh.KeyAlgoED25519}, {Type: ssh.KeyAlgoRSA}}}
	got := check.algorithms()
	want := []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoED25519}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("pins rsa, ed25519, rsa offer %q, want %q", got, want)
	}
}

func TestFingerprintEveryFieldSetOnBothSidesIsCompared(t *testing.T) {
	got := runresult.Fingerprint{FirmwareUUID: "a", InstanceUUID: "b", Serial: "c", MachineID: "d"}
	cases := []struct {
		name          string
		want          *runresult.Fingerprint
		compared, bad bool
	}{
		{"nothing known", nil, false, false},
		{"empty", &runresult.Fingerprint{}, false, false},
		{"all equal in capitals", &runresult.Fingerprint{FirmwareUUID: "A", InstanceUUID: "B", Serial: "C", MachineID: "D"}, true, false},
		{"firmware equal, machine id differs", &runresult.Fingerprint{FirmwareUUID: "A", MachineID: "x"}, true, true},
		{"firmware differs", &runresult.Fingerprint{FirmwareUUID: "z", MachineID: "d"}, true, true},
		{"instance differs", &runresult.Fingerprint{InstanceUUID: "z"}, true, true},
		{"serial differs", &runresult.Fingerprint{Serial: "z"}, true, true},
		{"machine id differs", &runresult.Fingerprint{MachineID: "z"}, true, true},
	}
	for _, c := range cases {
		compared, bad := CompareFingerprint(c.want, got)
		if compared != c.compared || bad != c.bad || FingerprintMismatch(c.want, got) != c.bad {
			t.Errorf("%s: compared %v mismatch %v, want %v %v", c.name, compared, bad, c.compared, c.bad)
		}
	}
	if compared, bad := CompareFingerprint(&runresult.Fingerprint{FirmwareUUID: "z"}, runresult.Fingerprint{MachineID: "d"}); compared || bad {
		t.Error("a field set on one side only was compared")
	}
}

type mapCommander map[string]string

func (m mapCommander) output(_ context.Context, command string) (string, error) {
	out, ok := m[command]
	if !ok {
		return "", errors.New("exit 1")
	}
	return out, nil
}

func TestReadFactsFallsBackFromSudoAndKeepsOnlyAUUIDAsInstance(t *testing.T) {
	fp, osInfo := readFacts(context.Background(), mapCommander{
		"cat /sys/class/dmi/id/product_uuid":  "ABCDEF01-0000-0000-0000-000000000000",
		"cat /var/lib/cloud/data/instance-id": "6F1C2E3D-0000-4000-8000-000000000001\n",
		"cat /etc/os-release":                 "ID='rhel'\nVERSION_ID=9.4",
	})
	if fp.FirmwareUUID != "abcdef01-0000-0000-0000-000000000000" || fp.InstanceUUID != "6f1c2e3d-0000-4000-8000-000000000001" {
		t.Errorf("fingerprint %+v", fp)
	}
	if osInfo.Family != "rhel" || osInfo.Version != "9.4" {
		t.Errorf("os %+v", osInfo)
	}
}

func TestFactsPlaybookMakesTheReadsOfTheRunner(t *testing.T) {
	data, err := os.ReadFile("../../../../../../machine-runner/content/playbooks/facts.yml")
	must(t, err)
	var plays []struct {
		Tasks []struct {
			Name    string `yaml:"name"`
			Command string `yaml:"ansible.builtin.command"`
			Become  bool   `yaml:"become"`
		} `yaml:"tasks"`
	}
	must(t, yaml.Unmarshal(data, &plays))
	if len(plays) != 1 || len(plays[0].Tasks) != len(factReads) {
		t.Fatalf("the playbook has %d plays, want one with %d tasks", len(plays), len(factReads))
	}
	for i, task := range plays[0].Tasks {
		r := factReads[i]
		if task.Name != r.name || task.Command != r.command || task.Become != r.root {
			t.Errorf("task %d is %s %q become %v; the runner reads %s %q root %v", i, task.Name, task.Command, task.Become, r.name, r.command, r.root)
		}
	}
}

func TestFactsArguments(t *testing.T) {
	base := []string{"--task=facts", "--mode=ssh", "--machine=acme/ledger-db-1", "--run=machine-ops/facts-1",
		"--address=10.0.0.5", "--evidence-endpoint=https://s3.example.test", "--evidence-region=us-east-1",
		"--evidence-bucket=machine-evidence", "--evidence-prefix=acme/ledger-db-1/facts-1/"}
	pin := `[{"type":"ssh-ed25519","sha256":"SHA256:` + strings.Repeat("A", 43) + `"}]`
	cases := []struct {
		name  string
		extra []string
		ok    bool
	}{
		{"first run", []string{"--openbao-address=http://openbao.openbao.svc.cluster.local:8200"}, true},
		{"pins and fingerprint", []string{"--openbao-address=https://bao.example.test", "--pinned-host-keys=" + pin,
			`--expected-fingerprint={"firmwareUUID":"x"}`}, true},
		{"no openbao", nil, false},
		{"plain http outside the cluster", []string{"--openbao-address=http://bao.example.test"}, false},
		{"bad pin", []string{"--openbao-address=https://bao.example.test", `--pinned-host-keys=[{"type":"ssh-ed25519","sha256":"x"}]`}, false},
		{"unknown fingerprint field", []string{"--openbao-address=https://bao.example.test", `--expected-fingerprint={"uuid":"x"}`}, false},
	}
	for _, c := range cases {
		_, err := ParseArgs(append(append([]string{}, base...), c.extra...))
		if (err == nil) != c.ok {
			t.Errorf("%s: error %v, want ok %v", c.name, err, c.ok)
		}
	}
	scan := []string{"--task=inventory", "--mode=node", "--machine=acme/ledger-db-1", "--run=machine-ops/scan-1",
		"--os-family=ubuntu", "--os-version=24.04", "--openbao-address=https://bao.example.test",
		"--evidence-endpoint=https://s3.example.test", "--evidence-region=us-east-1", "--evidence-bucket=machine-evidence",
		"--evidence-prefix=acme/ledger-db-1/scan-1/"}
	if _, err := ParseArgs(scan); err == nil {
		t.Error("--openbao-address was accepted on the task inventory")
	}
}

// certSeconds is t as the seconds of a certificate's validity; none is before 1970.
func certSeconds(t time.Time) uint64 {
	s := t.Unix()
	if s < 0 {
		return 0
	}
	return uint64(s)
}

package runner

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// fakeWinRM is a Windows Server 2019 behind HTTPS remote management: it checks the
// Basic login of catalyst-ops against its one current password on every request, runs
// each command line on the fake Windows Server of windows_test.go and answers the
// password script itself. As on the real machine, the script sets the password when its
// input arrives with the Send, so every later request of that command, which carries
// the replaced password, is refused with 401. A command the fake reports as killed
// drops the connection.
type fakeWinRM struct {
	w   *winMachine
	srv *httptest.Server

	mu        sync.Mutex
	password  string
	setCode   uint32 // when set, the password script exits this and changes nothing
	refuse    string // a password the script refuses at every run, as a password filter does
	cutBefore bool   // the connection drops after the script's input arrived, before the script ran
	cutAfter  bool   // the connection drops on the answer to the Send, after the script set the password
	sets      int
	hits      int // requests that reached the machine
	denied    int // requests refused with 401
	ids       int
	commands  map[string]string
	stdin     map[string][]byte
	scripted  map[string]winScriptRun // the password scripts, by command
	open      map[string]bool         // the shells not deleted
	seen      map[string]int          // requests by the password they carried
}

// winScriptRun is the result of one run of the password script.
type winScriptRun struct {
	code uint32
	out  string
}

// shells is the number of shells the machine holds open.
func (f *fakeWinRM) shells() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.open)
}

// carried is the number of requests that carried the password.
func (f *fakeWinRM) carried(password string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seen[password]
}

// script runs the password script on the input of the command id, as it arrives.
func (f *fakeWinRM) script(id string) {
	next := strings.TrimSpace(strings.SplitN(string(f.stdin[id]), "\n", 2)[0])
	run := winScriptRun{code: f.setCode}
	switch {
	case f.cutBefore:
		run.code = killed
	case run.code == 0 && f.refuse != "" && next == f.refuse:
		run.code = 1
	}
	if run.code == 0 {
		f.password, f.sets, run.out = next, f.sets+1, "set\r\n"
	}
	f.scripted[id] = run
}

func (f *fakeWinRM) current() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.password
}

func (f *fakeWinRM) requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits
}

func (f *fakeWinRM) serve(w http.ResponseWriter, r *http.Request) {
	user, pass, ok := r.BasicAuth()
	f.mu.Lock()
	f.hits++
	f.seen[pass]++
	denied := !ok || user != SSHUser || pass != f.password
	if denied {
		f.denied++
	}
	f.mu.Unlock()
	if denied {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	data, _ := readAll(r)
	m, err := parseWinMessage(data)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	reply := func(body string) {
		_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:rsp="` + wsmanShellNS + `"><s:Body>` + body + `</s:Body></s:Envelope>`))
	}
	switch m.text["Action"] {
	case wsmanCreate:
		f.mu.Lock()
		f.ids++
		shell := "shell-" + strconv.Itoa(f.ids)
		f.open[shell] = true
		f.mu.Unlock()
		reply(`<rsp:Shell><rsp:ShellId>` + shell + `</rsp:ShellId></rsp:Shell>`)
	case wsmanDelete:
		f.mu.Lock()
		delete(f.open, m.text["Selector:ShellId"])
		f.mu.Unlock()
		reply("")
	case wsmanCommand:
		f.mu.Lock()
		f.ids++
		id := "command-" + strconv.Itoa(f.ids)
		f.commands[id] = m.text["Command"] + " " + m.text["Arguments"]
		f.mu.Unlock()
		reply(`<rsp:CommandResponse><rsp:CommandId>` + id + `</rsp:CommandId></rsp:CommandResponse>`)
	case wsmanSend:
		id := m.attrs["Stream"]["CommandId"]
		f.mu.Lock()
		for _, s := range m.streams {
			f.stdin[id] = s.data
		}
		script, ok := winDecode(f.commands[id])
		rotate := ok && script == winRotateScript
		if rotate {
			f.script(id)
		}
		cut := rotate && f.cutAfter
		f.mu.Unlock()
		if cut {
			panic(http.ErrAbortHandler)
		}
		reply("")
	case wsmanReceive:
		id := m.attrs["DesiredStream"]["CommandId"]
		f.mu.Lock()
		command, in := f.commands[id], f.stdin[id]
		run, scripted := f.scripted[id]
		f.mu.Unlock()
		var out bytes.Buffer
		code := run.code
		if scripted {
			out.WriteString(run.out)
		} else {
			code = f.w.exec(command, bytes.NewReader(in), &out)
		}
		if code == killed {
			panic(http.ErrAbortHandler)
		}
		reply(`<rsp:ReceiveResponse><rsp:Stream Name="stdout" CommandId="` + id + `">` + base64.StdEncoding.EncodeToString(out.Bytes()) +
			`</rsp:Stream><rsp:CommandState CommandId="` + id + `" State="` + wsmanDone + `"><rsp:ExitCode>` +
			strconv.FormatUint(uint64(code), 10) + `</rsp:ExitCode></rsp:CommandState></rsp:ReceiveResponse>`)
	default:
		reply("")
	}
}

func readAll(r *http.Request) ([]byte, error) {
	var b bytes.Buffer
	_, err := b.ReadFrom(r.Body)
	return b.Bytes(), err
}

// The epochs of the machine acme/ledger-db-1 of config(), under the subtree of the
// runner ServiceAccount of its Namespace, the paths the policy of machine-runner grants.
const (
	winrmEpochList = "/v1/mounted/metadata/machine-ops/sa/mr-acme/winrm-acme.ledger-db-1"
	winrmEpochData = "/v1/mounted/data/machine-ops/sa/mr-acme/winrm-acme.ledger-db-1/e"
)

// fakeKV is OpenBao for HTTPS remote management: the Kubernetes login of the role
// machine-runner and the epochs of one machine in the key-value store, each stored
// only if absent (check-and-set 0).
type fakeKV struct {
	srv *httptest.Server

	mu        sync.Mutex
	entries   map[int]map[string]string
	hidden    map[int]bool // epochs the list does not show: stored by another run after this one listed
	loginCode int
	listCode  int
	posts     int
}

func (k *fakeKV) serve(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if r.URL.Path == "/v1/auth/kubernetes/login" {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if k.loginCode != 0 || body["role"] != OpenBaoAuthRole || body["jwt"] != "projected-token" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
			return
		}
		_, _ = w.Write([]byte(`{"auth":{"client_token":"kv-token"}}`))
		return
	}
	if r.Header.Get("X-Vault-Token") != "kv-token" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.Method == "LIST" && r.URL.Path == winrmEpochList {
		if k.listCode != 0 {
			w.WriteHeader(k.listCode)
			return
		}
		var keys []string
		for n := range k.entries {
			if !k.hidden[n] {
				keys = append(keys, "e"+strconv.Itoa(n))
			}
		}
		if len(keys) == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"keys": append(keys, "note", "e01")}})
		return
	}
	e, ok := strings.CutPrefix(r.URL.Path, winrmEpochData)
	n, err := strconv.Atoi(e)
	if !ok || err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodGet:
		entry, found := k.entries[n]
		if !found {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": entry}})
	case http.MethodPost:
		var body struct {
			Options map[string]int    `json:"options"`
			Data    map[string]string `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if cas, set := body.Options["cas"]; !set || cas != 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, found := k.entries[n]; found {
			// A create-only policy needs update on an existing key: OpenBao refuses it.
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":["1 error occurred:\n\t* permission denied\n\n"]}`))
			return
		}
		k.entries[n], k.posts = body.Data, k.posts+1
		_, _ = w.Write([]byte(`{"data":{"version":1}}`))
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (k *fakeKV) epoch(n int) map[string]string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.entries[n]
}

func (k *fakeKV) written() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.posts
}

func winPassword(t *testing.T) string {
	t.Helper()
	p, err := newWinPassword()
	must(t, err)
	return p
}

// winrmSetup gives a run of the task over HTTPS remote management against a Windows
// Server 2019 whose epoch 1 is stored and set.
func winrmSetup(t *testing.T, task string) (*fakeWinRM, *fakeKV, Config, Env) {
	t.Helper()
	s3 := newFakeS3(t)
	env := testEnv(t, s3)
	env.TokenFile = filepath.Join(t.TempDir(), "token")
	must(t, os.WriteFile(env.TokenFile, []byte("projected-token\n"), 0o600))
	clk := &fakeClock{now: time.Date(2026, time.December, 14, 9, 0, 0, 0, time.UTC)}
	env.clock = clk
	w := newWinMachine(t, clk)
	w.id.Product, w.id.Build, w.id.DisplayVersion = "Windows Server 2019 Datacenter", "17763", "1809"
	f := &fakeWinRM{w: w, commands: map[string]string{}, stdin: map[string][]byte{}, scripted: map[string]winScriptRun{},
		open: map[string]bool{}, seen: map[string]int{}, password: winPassword(t)}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	u, err := url.Parse(f.srv.URL)
	must(t, err)
	env.WinRMPort, err = strconv.Atoi(u.Port())
	must(t, err)
	cfg := config(task, s3)
	cfg.Mode, cfg.OSFamily, cfg.OSVersion, cfg.Address = ModeWinRM, WindowsFamily, "2019", "127.0.0.1"
	k := &fakeKV{entries: map[int]map[string]string{}, hidden: map[int]bool{}}
	k.srv = httptest.NewServer(http.HandlerFunc(k.serve))
	t.Cleanup(k.srv.Close)
	cfg.OpenBaoAddress = k.srv.URL
	k.entries[1] = map[string]string{"password": f.password, "certificate": winPEM(f.srv.Certificate().Raw)}
	if task == TaskPatch {
		cfg.PinnedHostKeys = []runresult.HostKey{winPin(f.srv.Certificate())}
		cfg.Classifications, cfg.Reboot = []string{ClassSecurity}, RebootIfRequired
		budget, interval := rebootBudget, redialInterval
		rebootBudget, redialInterval = time.Minute, 10*time.Second
		t.Cleanup(func() { rebootBudget, redialInterval = budget, interval })
	}
	return f, k, cfg, env
}

func winPEM(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// otherCert is a certificate for 127.0.0.1 that the fake machine does not serve.
func otherCert(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "another machine"},
		NotBefore: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2090, 1, 1, 0, 0, 0, 0, time.UTC),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	must(t, err)
	return winPEM(der)
}

// winServerCert is a self-signed certificate a Windows Server makes for remote
// management, valid until notAfter and naming the given addresses.
func winServerCert(t *testing.T, notAfter time.Time, ips []net.IP, dns []string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(9), Subject: pkix.Name{CommonName: "WIN-2019"},
		NotBefore: time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: notAfter, IPAddresses: ips, DNSNames: dns,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	must(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// serveCert moves the fake machine to a server that serves cert, stored as epoch 1.
func serveCert(t *testing.T, f *fakeWinRM, k *fakeKV, env *Env, cert tls.Certificate) {
	t.Helper()
	f.srv.Close()
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	f.srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	u, err := url.Parse(f.srv.URL)
	must(t, err)
	env.WinRMPort, err = strconv.Atoi(u.Port())
	must(t, err)
	k.entries[1]["certificate"] = winPEM(cert.Certificate[0])
}

// wantEpoch fails the test unless the store holds epoch n as its last, the machine
// takes its password and holds no open shell, and no message carries a password.
func wantEpoch(t *testing.T, f *fakeWinRM, k *fakeKV, n int, doc runresult.Document) {
	t.Helper()
	if open := f.shells(); open != 0 {
		t.Fatalf("the machine holds %d open shells, want every shell deleted", open)
	}
	if k.epoch(n+1) != nil {
		t.Fatalf("epoch %d is stored, want %d the last", n+1, n)
	}
	e := k.epoch(n)
	if e == nil || e["password"] != f.current() {
		t.Fatalf("the machine does not take the password of epoch %d", n)
	}
	if e["certificate"] != k.epoch(1)["certificate"] {
		t.Errorf("epoch %d does not carry the certificate of the machine", n)
	}
	for i := 1; i <= n; i++ {
		if p := k.epoch(i)["password"]; strings.Contains(doc.Message, p) {
			t.Fatalf("the message carries the password of epoch %d: %q", i, doc.Message)
		}
	}
}

func TestWinRMFactsReadEpochNAndLeaveNPlusOne(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	first := f.current()
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded || doc.OS == nil || doc.OS.Version != "2019" {
		t.Fatalf("outcome %s %q os %+v, want Succeeded on Windows Server 2019", doc.Outcome, doc.Message, doc.OS)
	}
	wantEpoch(t, f, k, 2, doc)
	if f.current() == first || f.sets != 1 {
		t.Fatalf("the password was set %d times, want once to a new one", f.sets)
	}
}

// The password script sets the password as its input arrives, so the machine refuses
// the requests that follow with the password it replaced: the run proves the new one,
// keeps its facts and stores the new epoch, and the next run connects with it.
func TestWinRMFactsRunThatRotatesKeepsItsFactsAndTheNextRunConnects(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded || doc.OS == nil || doc.OS.Version != "2019" {
		t.Fatalf("outcome %s %q os %+v, want Succeeded with the facts of Windows Server 2019", doc.Outcome, doc.Message, doc.OS)
	}
	wantEpoch(t, f, k, 2, doc)
	f.mu.Lock()
	denied := f.denied
	f.mu.Unlock()
	if denied == 0 {
		t.Fatal("no request with the replaced password was refused, want the machine to refuse the rest of the script")
	}
	doc = runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded || doc.OS == nil {
		t.Fatalf("next run: outcome %s %q, want Succeeded", doc.Outcome, doc.Message)
	}
	wantEpoch(t, f, k, 3, doc)
	if f.sets != 2 {
		t.Fatalf("the password was set %d times, want epoch 2 then epoch 3 with no repair", f.sets)
	}
}

// The connection drops after the input of the password script arrived, before the
// script ran: the machine refuses the new password, keeps epoch 1, and the next run
// sets epoch 2 first.
func TestWinRMSetCutBeforeTheScriptRanFailsAndTheNextRunRepairs(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	first := f.current()
	f.cutBefore = true
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Failed || !strings.Contains(doc.Message, "not set to epoch 2") || f.current() != first || k.epoch(2) == nil {
		t.Fatalf("outcome %s %q, want Failed with epoch 2 stored and the machine at epoch 1", doc.Outcome, doc.Message)
	}
	f.mu.Lock()
	f.cutBefore = false
	f.mu.Unlock()
	doc = runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded {
		t.Fatalf("next run: outcome %s %q, want Succeeded", doc.Outcome, doc.Message)
	}
	wantEpoch(t, f, k, 3, doc)
	if f.sets != 2 {
		t.Fatalf("the password was set %d times, want epoch 2 then epoch 3", f.sets)
	}
}

// The answer to the Send of the password script is lost after the script set the
// password: the probe with the new password proves the change.
func TestWinRMSetWhoseAnswerIsLostIsProvenByTheNewPassword(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	f.cutAfter = true
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded || doc.OS == nil {
		t.Fatalf("outcome %s %q, want Succeeded with its facts", doc.Outcome, doc.Message)
	}
	wantEpoch(t, f, k, 2, doc)
}

func TestWinRMNotEnrolledIsRefusedAndWritesNothing(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	k.hidden[1] = true
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Refused || !strings.Contains(doc.Message, "not-enrolled") || k.written() != 0 || f.sets != 0 {
		t.Fatalf("outcome %s %q, %d written, %d set: want Refused not-enrolled and nothing written", doc.Outcome, doc.Message, k.written(), f.sets)
	}
}

func TestWinRMUnknownStoreAnswerWritesNothing(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	k.listCode = http.StatusInternalServerError
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Failed || k.written() != 0 || f.sets != 0 {
		t.Fatalf("outcome %s %q, %d written, %d set: want Failed and nothing written", doc.Outcome, doc.Message, k.written(), f.sets)
	}
}

func TestWinRMOpenBaoLoginRefusedIsAuthFailed(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	k.loginCode = http.StatusForbidden
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.AuthFailed || k.written() != 0 || f.sets != 0 {
		t.Fatalf("outcome %s %q, want AuthFailed and nothing written", doc.Outcome, doc.Message)
	}
}

func TestWinRMAnotherCertificateIsAnIdentityMismatch(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	k.entries[1]["certificate"] = otherCert(t)
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.IdentityMismatch || k.written() != 0 || f.sets != 0 {
		t.Fatalf("outcome %s %q, want IdentityMismatch and nothing written", doc.Outcome, doc.Message)
	}
	if n := f.requests(); n != 0 {
		t.Fatalf("%d requests reached the machine, want none before its certificate is checked", n)
	}
}

// The stored certificate is pinned by its bytes, not checked as a chain: one that
// expired, or that names another address, is still the machine's own.
func TestWinRMExpiredStoredCertificateIsTheMachinesOwn(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	serveCert(t, f, k, &env, winServerCert(t, time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC), []net.IP{net.ParseIP("127.0.0.1")}, nil))
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded {
		t.Fatalf("outcome %s %q, want Succeeded with an expired stored certificate", doc.Outcome, doc.Message)
	}
	wantEpoch(t, f, k, 2, doc)
}

func TestWinRMCertificateNamingAnotherAddressIsTheMachinesOwn(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	serveCert(t, f, k, &env, winServerCert(t, time.Date(2090, 1, 1, 0, 0, 0, 0, time.UTC), nil, []string{"winsrv.example"}))
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded {
		t.Fatalf("outcome %s %q, want Succeeded with a certificate that names another address", doc.Outcome, doc.Message)
	}
	wantEpoch(t, f, k, 2, doc)
}

func TestWinRMStoredCertificateNotPinnedIsAnIdentityMismatch(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	cfg.PinnedHostKeys = []runresult.HostKey{{Type: winrmPinType, SHA256: "SHA256:another"}}
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.IdentityMismatch || k.written() != 0 || f.sets != 0 {
		t.Fatalf("outcome %s %q, want IdentityMismatch and nothing written", doc.Outcome, doc.Message)
	}
}

func TestWinRMRunCutBeforeTheMachineTookEpochNSetsItFirst(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	k.entries[2] = map[string]string{"password": winPassword(t), "certificate": k.entries[1]["certificate"]}
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded {
		t.Fatalf("outcome %s %q, want Succeeded", doc.Outcome, doc.Message)
	}
	wantEpoch(t, f, k, 3, doc)
	if f.sets != 2 {
		t.Fatalf("the password was set %d times, want epoch 2 then epoch 3", f.sets)
	}
}

func TestWinRMMachineRefusingBothEpochsIsAuthFailed(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	k.entries[2] = map[string]string{"password": winPassword(t), "certificate": k.entries[1]["certificate"]}
	f.password = winPassword(t)
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.AuthFailed || k.written() != 0 || f.sets != 0 {
		t.Fatalf("outcome %s %q, %d written: want AuthFailed and nothing written", doc.Outcome, doc.Message, k.written())
	}
}

func TestWinRMEpochStoredByAnotherRunLeavesTheMachineUnchanged(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	k.entries[2], k.hidden[2] = map[string]string{"password": winPassword(t), "certificate": k.entries[1]["certificate"]}, true
	first := f.current()
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Failed || !strings.Contains(doc.Message, "keeps epoch 1") || k.written() != 0 {
		t.Fatalf("outcome %s %q, %d written: want Failed keeping epoch 1", doc.Outcome, doc.Message, k.written())
	}
	if f.current() != first || f.sets != 0 {
		t.Fatal("the machine was changed although its next epoch was not stored by this run")
	}
}

func TestWinRMPasswordNotSetFailsAndTheNextRunRecovers(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	first := f.current()
	f.setCode = 1
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Failed || !strings.Contains(doc.Message, "not set to epoch 2") || f.current() != first || k.epoch(2) == nil {
		t.Fatalf("outcome %s %q, want Failed with epoch 2 stored and the machine at epoch 1", doc.Outcome, doc.Message)
	}
	if n := f.carried(k.epoch(2)["password"]); n != 0 {
		t.Fatalf("%d requests carried the password of epoch 2, want none after the script refused it", n)
	}
	f.mu.Lock()
	f.setCode = 0
	f.mu.Unlock()
	doc = runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded {
		t.Fatalf("next run: outcome %s %q, want Succeeded", doc.Outcome, doc.Message)
	}
	wantEpoch(t, f, k, 3, doc)
}

// A machine that refuses the password of epoch 2 at every run keeps epoch 1: the run
// carries on with it, stores it again as epoch 3 and rotates to epoch 4.
func TestWinRMEpochTheMachineAlwaysRefusesIsAbandoned(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	first, refused := f.current(), winPassword(t)
	k.entries[2] = map[string]string{"password": refused, "certificate": k.entries[1]["certificate"]}
	f.refuse = refused
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded {
		t.Fatalf("outcome %s %q, want Succeeded", doc.Outcome, doc.Message)
	}
	if k.epoch(3)["password"] != first {
		t.Fatal("epoch 3 does not hold the password the machine kept")
	}
	wantEpoch(t, f, k, 4, doc)
	if f.sets != 1 {
		t.Fatalf("the password was set %d times, want once to epoch 4", f.sets)
	}
	doc = runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded {
		t.Fatalf("next run: outcome %s %q, want Succeeded", doc.Outcome, doc.Message)
	}
	wantEpoch(t, f, k, 5, doc)
}

func TestWinRMPatchOfWindowsServer2019RotatesThePassword(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskPatch)
	f.w.pending = []winUpdate{winSec(winU1, winTitle1)}
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Succeeded {
		t.Fatalf("outcome %s %q, want Succeeded", doc.Outcome, doc.Message)
	}
	f.w.mu.Lock()
	installs := len(f.w.installs)
	f.w.mu.Unlock()
	if installs == 0 {
		t.Fatal("no update was installed")
	}
	wantEpoch(t, f, k, 2, doc)
}

func TestWinRMPatchWithoutAPinnedCertificateIsRefused(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskPatch)
	cfg.PinnedHostKeys = nil
	doc := runFacts(t, cfg, env)
	if doc.Outcome != runresult.Refused || k.written() != 0 || f.sets != 0 {
		t.Fatalf("outcome %s %q, want Refused and nothing written", doc.Outcome, doc.Message)
	}
}

func TestWinRMCancelledRunWritesNothing(t *testing.T) {
	f, k, cfg, env := winrmSetup(t, TaskFacts)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	doc := Run(ctx, cfg, env)
	if doc.Outcome != runresult.Cancelled || k.written() != 0 || f.sets != 0 {
		t.Fatalf("outcome %s %q, want Cancelled and nothing written", doc.Outcome, doc.Message)
	}
}

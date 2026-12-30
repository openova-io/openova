package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/profile"
	"github.com/openova-io/openova/products/fingate/internal/registrar"
	"github.com/openova-io/openova/products/fingate/internal/registrar/registrartest"
)

const (
	testNS   = "fingate"
	jwt      = "service-account-token"
	uri      = "urn:openova:fingate-partner:fingate:acme-pay.wallet"
	object   = "acme-pay.wallet"
	clientID = "acme-pay.wallet.fingate"
)

// pin is the pinned certificate of the partner's application.
var pin = strings.Repeat("A", 43)

func write(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// lines is the program's error output, split into lines that a test can wait for.
type lines struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	all  strings.Builder
	next chan string
}

func newLines() *lines { return &lines{next: make(chan string, 256)} }

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all.Write(p)
	l.buf.Write(p)
	for {
		line, err := l.buf.ReadString('\n')
		if err != nil {
			l.buf.WriteString(line)
			return len(p), nil
		}
		select {
		case l.next <- strings.TrimSuffix(line, "\n"):
		default:
		}
	}
}

func (l *lines) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.all.String()
}

// waitFor returns the first line that starts with prefix, and fails after ten seconds.
func (l *lines) waitFor(t *testing.T, prefix string) string {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case line := <-l.next:
			if strings.HasPrefix(line, prefix) {
				return line
			}
		case <-deadline:
			t.Fatalf("no line %q within ten seconds; output:\n%s", prefix, l.text())
			return ""
		}
	}
}

// until fails the test when cond is not true within ten seconds.
func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s within ten seconds", what)
		}
	}
}

func get(t *testing.T, address string) int {
	t.Helper()
	resp, err := http.DefaultClient.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// db is the registrar's tables in memory. Listen fails once when failListen is set, and wakes
// the registrar for every request add puts in.
type db struct {
	mu         sync.Mutex
	rows       map[string]registrar.ClientRow
	pending    []registrar.Request
	issued     map[int64]registrar.Issued
	refused    map[int64]string
	pingErr    error
	failListen error
	closed     bool
	added      chan struct{}
}

func newDB() *db {
	return &db{rows: map[string]registrar.ClientRow{}, issued: map[int64]registrar.Issued{}, refused: map[int64]string{}, added: make(chan struct{}, 16)}
}

func (d *db) Clients(context.Context) ([]registrar.ClientRow, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []registrar.ClientRow
	for _, r := range d.rows {
		r.RedirectURIs = append([]string(nil), r.RedirectURIs...)
		out = append(out, r)
	}
	return out, nil
}

func (d *db) Client(_ context.Context, clientID string, change func(registrar.ClientRow) registrar.ClientRow) error {
	d.mu.Lock()
	row, ok := d.rows[clientID]
	d.mu.Unlock()
	if !ok {
		row.ClientID = clientID
	}
	out := change(row)
	d.mu.Lock()
	d.rows[clientID] = out
	d.mu.Unlock()
	return nil
}

func (d *db) Claim(context.Context) (registrar.Request, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.pending) == 0 {
		return registrar.Request{}, false, nil
	}
	r := d.pending[0]
	d.pending = d.pending[1:]
	return r, true, nil
}

func (d *db) State(_ context.Context, clientID string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.rows[clientID].State, nil
}

func (d *db) Begin(_ context.Context, r registrar.Request) (int64, error) { return r.ID, nil }

func (d *db) Signed(context.Context, int64, string) error { return nil }

func (d *db) Issue(_ context.Context, r registrar.Request, _ int64, c registrar.Issued) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.issued[r.ID] = c
	return nil
}

func (d *db) Held(context.Context) (time.Duration, bool, error) { return 0, false, nil }

func (d *db) Refuse(_ context.Context, r registrar.Request, message string, _ bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refused[r.ID] = message
	return nil
}

func (d *db) Listen(ctx context.Context, wake chan<- struct{}) error {
	d.mu.Lock()
	failed := d.failListen
	d.failListen = nil
	d.mu.Unlock()
	if failed != nil {
		return failed
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-d.added:
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	}
}

func (d *db) Ping(context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pingErr
}

func (d *db) Close() {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
}

// add puts in a request as claimed for a minute, the lease Claim gives it.
func (d *db) add(r registrar.Request) {
	r.Holder, r.Until = "fake", time.Now().Add(time.Minute)
	d.mu.Lock()
	d.pending = append(d.pending, r)
	d.mu.Unlock()
	d.added <- struct{}{}
}

func (d *db) setPing(err error) { d.mu.Lock(); d.pingErr = err; d.mu.Unlock() }

func (d *db) client(id string) (registrar.ClientRow, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	r, ok := d.rows[id]
	return r, ok
}

func (d *db) outcome(id int64) (registrar.Issued, string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, issued := d.issued[id]
	msg, refused := d.refused[id]
	return c, msg, issued || refused
}

func (d *db) isClosed() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.closed }

func definitionsDoc(state string) string {
	return `profile: rw-4.0.0
host: api.bank.example
ledger: {target: "dns:///ledger.fingate.svc:9443"}
partners:
  - id: acme-pay
    legalName: Acme Pay Ltd
    state: ` + state + `
    applications:
      - id: wallet
        clientAuth: tls_client_auth
        redirectUris: ["https://wallet.acmepay.example/callback"]
        certificates: [{sha256: ` + pin + `, notAfter: "2027-06-30"}]
        products: [accounts]
`
}

func caFile(t *testing.T, dir, name string, cert *x509.Certificate) string {
	return write(t, dir, name, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
}

// newDynamic is a cluster in memory that serves the PartnerClient kind.
func newDynamic() *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{registrar.PartnerClientResource: "PartnerClientList"})
}

type started struct {
	health string
	client *fake.Clientset
	dyn    *dynamicfake.FakeDynamicClient
	db     *db
	bao    *registrartest.Bao
	out    *lines
	stop   func() int
}

// start runs the program against a cluster in memory and a fake OpenBao over TLS, trusted
// through its own authority file; doc is the definitions, none when empty.
func start(t *testing.T, doc string, d *db) *started {
	t.Helper()
	dir := t.TempDir()
	s := &started{client: fake.NewClientset(), dyn: newDynamic(), db: d, out: newLines(),
		bao: registrartest.NewBao(t, true, "fingate-registrar", jwt, testNS)}
	if doc != "" {
		s.putDefinitions(t, doc, true)
	}
	args := []string{"--health-listen", "127.0.0.1:0", "--namespace", testNS, "--profiles-dir", "../../profiles",
		"--database-url-file", write(t, dir, "database-url", []byte("postgres://unused.invalid/fingate\n")),
		"--openbao-url", s.bao.URL, "--openbao-ca-file", caFile(t, dir, "openbao-ca.crt", s.bao.Certificate()),
		"--openbao-token-file", write(t, dir, "token", []byte(jwt)), "--ttl", "24h"}
	addr := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	code := make(chan int, 1)
	go func() {
		code <- run(ctx, args, s.out, deps{
			kube:      func() (kubernetes.Interface, error) { return s.client, nil },
			dyn:       func() (dynamic.Interface, error) { return s.dyn, nil },
			openStore: func(context.Context, string) (database, error) { return d, nil },
			listening: func(h net.Addr) { addr <- h.String() },
		})
	}()
	select {
	case a := <-addr:
		s.health = "http://" + a
	case c := <-code:
		cancel()
		t.Fatalf("run returned %d before it listened:\n%s", c, s.out.text())
	}
	var once sync.Once
	result := 0
	s.stop = func() int {
		once.Do(func() { cancel(); result = <-code })
		return result
	}
	t.Cleanup(func() { s.stop() })
	return s
}

func (s *started) putDefinitions(t *testing.T, doc string, create bool) {
	t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: definitions.ConfigMapName, Namespace: testNS},
		Data: map[string]string{definitions.DataKey: doc}}
	var err error
	if create {
		_, err = s.client.CoreV1().ConfigMaps(testNS).Create(context.Background(), cm, metav1.CreateOptions{})
	} else {
		_, err = s.client.CoreV1().ConfigMaps(testNS).Update(context.Background(), cm, metav1.UpdateOptions{})
	}
	if err != nil {
		t.Fatal(err)
	}
}

func (s *started) objects() dynamic.ResourceInterface {
	return s.dyn.Resource(registrar.PartnerClientResource).Namespace(testNS)
}

// spec waits for the object of that name and returns its spec.
func (s *started) spec(t *testing.T, name string) map[string]any {
	t.Helper()
	var spec map[string]any
	until(t, "PartnerClient "+name, func() bool {
		u, err := s.objects().Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		spec, _, _ = unstructured.NestedMap(u.Object, "spec")
		return true
	})
	return spec
}

// answer acts as the organization controller: it writes the client ready to the status of the
// object for the generation the object holds.
func (s *started) answer(t *testing.T, name string) {
	t.Helper()
	u, err := s.objects().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	u.Object["status"] = map[string]any{"observedGeneration": u.GetGeneration(), "clientId": name + "." + testNS,
		"conditions": []any{map[string]any{"type": "Ready", "status": "True", "reason": "Ready", "message": "the client is ready"}}}
	if _, err := s.objects().Update(context.Background(), u, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (s *started) state(id string) string {
	row, _ := s.db.client(id)
	return row.State
}

// TestRunKeepsTheClientsAndSignsTheRequests: the program writes the request of an approved
// partner's application as a PartnerClient object, never calls the sign-in service, records the
// organization controller's answer, signs a request through the role in the partner's name once
// the client is ready, suspends the request when the partner is suspended, and is ready only
// while the database answers.
func TestRunKeepsTheClientsAndSignsTheRequests(t *testing.T) {
	s := start(t, definitionsDoc("approved"), newDB())
	s.out.waitFor(t, "fingate-registrar: requesting the partner clients as PartnerClient objects of namespace fingate; health on ")
	want := map[string]any{"partnerId": "acme-pay", "applicationId": "wallet", "redirectUris": []any{"https://wallet.acmepay.example/callback"},
		"certificateThumbprint": pin, "state": "active"}
	if spec := s.spec(t, object); !reflect.DeepEqual(spec, want) {
		t.Fatalf("spec %v, want %v", spec, want)
	}
	until(t, "requested client", func() bool { return s.state(clientID) == "requested" })
	s.db.add(registrar.Request{ID: 1, PartnerID: "acme-pay", ApplicationID: "wallet", Text: registrartest.CSR(t, registrartest.P256(t), nil)})
	until(t, "outcome of request 1", func() bool { _, _, done := s.db.outcome(1); return done })
	if _, msg, _ := s.db.outcome(1); !strings.Contains(msg, "is not ready at the sign-in service (requested)") || len(s.bao.Requests()) != 0 {
		t.Fatalf("a request before the client is ready: %q, %d sign calls", msg, len(s.bao.Requests()))
	}

	s.answer(t, object)
	until(t, "ready client", func() bool { return s.state(clientID) == "ready" })
	if c := get(t, s.health+"/readyz"); c != http.StatusOK {
		t.Fatalf("/readyz: %d", c)
	}
	s.db.setPing(errors.New("database is down"))
	if c := get(t, s.health+"/readyz"); c != http.StatusServiceUnavailable {
		t.Fatalf("/readyz while the database is down: %d", c)
	}
	s.db.setPing(nil)

	s.db.add(registrar.Request{ID: 2, PartnerID: "acme-pay", ApplicationID: "wallet", Text: registrartest.CSR(t, registrartest.P256(t), nil)})
	until(t, "outcome of request 2", func() bool { _, _, done := s.db.outcome(2); return done })
	c, msg, _ := s.db.outcome(2)
	if msg != "" || c.PEM == "" {
		t.Fatalf("request 2: refused %q", msg)
	}
	block, _ := pem.Decode([]byte(c.PEM))
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || len(cert.URIs) != 1 || cert.URIs[0].String() != uri || cert.Subject.CommonName != clientID {
		t.Fatalf("certificate names %v, %v", cert, err)
	}
	reqs, logins := s.bao.Requests(), s.bao.Logins()
	if len(reqs) != 1 || reqs[0]["ttl"] != "24h0m0s" || reqs[0]["uri_sans"] != uri {
		t.Fatalf("sign requests %v", reqs)
	}
	if len(logins) == 0 || logins[0]["role"] != "fingate-registrar" || logins[0]["jwt"] != jwt {
		t.Fatalf("sign-ins %v", logins)
	}

	s.putDefinitions(t, definitionsDoc("suspended"), false)
	until(t, "suspended request", func() bool { return s.spec(t, object)["state"] == "suspended" })
	if row, _ := s.db.client(clientID); row.Desired != "suspended" || row.Message != "the partner is suspended" {
		t.Fatalf("suspended row %+v", row)
	}
	if code := s.stop(); code != 0 || !strings.HasSuffix(s.out.text(), "fingate-registrar: stopped\n") || !s.db.isClosed() {
		t.Fatalf("stop: exit %d, closed %t\n%s", code, s.db.isClosed(), s.out.text())
	}
	if resp, err := http.DefaultClient.Get(s.health + "/healthz"); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("/healthz answers %d after the stop", resp.StatusCode)
	}
}

// TestRegistrarWaitsForTheDefinitions: without definitions the program is alive and not ready,
// and writes neither an object nor a row.
func TestRegistrarWaitsForTheDefinitions(t *testing.T) {
	d := newDB()
	s := start(t, "", d)
	s.out.waitFor(t, "fingate-registrar: waiting for the definitions in ConfigMap fingate/"+definitions.ConfigMapName)
	if c := get(t, s.health+"/readyz"); c != http.StatusServiceUnavailable {
		t.Fatalf("/readyz before the definitions: %d", c)
	}
	if c := get(t, s.health+"/healthz"); c != http.StatusOK {
		t.Fatalf("/healthz: %d", c)
	}
	if code := s.stop(); code != 0 || !strings.Contains(s.out.text(), "stopped before the definitions were loaded") {
		t.Fatalf("stop: exit %d\n%s", code, s.out.text())
	}
	list, err := s.objects().List(context.Background(), metav1.ListOptions{})
	if err != nil || len(list.Items) != 0 || !d.isClosed() {
		t.Fatalf("objects %v, %v, closed %t", list, err, d.isClosed())
	}
	if _, ok := d.client(clientID); ok {
		t.Fatal("clients were written before the definitions were loaded")
	}
}

// TestRunListensAgain: a failed listen is logged, and a request added meanwhile is signed once
// the listener connects again.
func TestRunListensAgain(t *testing.T) {
	d := newDB()
	d.failListen = errors.New("connection reset")
	s := start(t, definitionsDoc("approved"), d)
	s.out.waitFor(t, "fingate-registrar: new requests: connection reset; listening again in 5s")
	s.spec(t, object)
	s.answer(t, object)
	until(t, "ready client", func() bool { return s.state(clientID) == "ready" })
	d.add(registrar.Request{ID: 7, PartnerID: "acme-pay", ApplicationID: "wallet", Text: registrartest.CSR(t, registrartest.P256(t), nil)})
	until(t, "outcome of request 7", func() bool { _, _, done := d.outcome(7); return done })
	if _, msg, _ := d.outcome(7); msg != "" {
		t.Fatalf("request 7 refused: %s", msg)
	}
}

func TestProfilesSecurity(t *testing.T) {
	p := &profiles{dir: filepath.Clean("../../profiles"), read: map[string]profile.Security{}}
	sec, err := p.security("rw-4.0.0")
	if err != nil || len(sec.ClientAuth) == 0 || len(p.read) != 1 {
		t.Fatalf("rw-4.0.0: %+v, %v", sec, err)
	}
	p.read["kept"] = profile.Security{FAPI: "kept"}
	if sec, err := p.security("kept"); err != nil || sec.FAPI != "kept" {
		t.Fatalf("a profile read once is not read again: %+v, %v", sec, err)
	}
	for _, id := range []string{"", "..", "../profiles", "rw-4.0.0/..", "a/b"} {
		if _, err := p.security(id); err == nil || !strings.Contains(err.Error(), "is not a folder of") {
			t.Errorf("profile %q: %v", id, err)
		}
	}
	if _, err := p.security("absent"); err == nil {
		t.Error("an absent profile loads")
	}
}

// TestOpenBaoAddress: the registrar reaches OpenBao at the platform's in-cluster address, plain http
// to a Service of the cluster, or over https anywhere; plain http to any other host, an address
// with a path and an address without a host are refused with the reason.
func TestOpenBaoAddress(t *testing.T) {
	for _, ok := range []string{
		"http://openbao.openbao.svc.cluster.local:8200",
		"http://openbao.openbao.svc:8200/",
		"https://openbao.openbao.svc:8200",
		"https://bao.bank.example",
	} {
		if err := openbaoAddress("openbao-url", ok); err != nil {
			t.Errorf("%s is refused: %v", ok, err)
		}
	}
	for _, c := range []struct{ value, want string }{
		{"http://bao.bank.example:8200", `--openbao-url "http://bao.bank.example:8200" is plain http to bao.bank.example, which is not a Service of the cluster`},
		{"http://openbao.openbao.svc.example", "is plain http to openbao.openbao.svc.example, which is not a Service"},
		{"http://10.0.0.7:8200", "is plain http to 10.0.0.7, which is not a Service"},
		{"http://openbao.openbao.svc.cluster.local:8200/v1", `--openbao-url "http://openbao.openbao.svc.cluster.local:8200/v1" has a path`},
		{"https://bao.bank.example/v1/pki", "has a path"},
		{"https://bao.bank.example?x=1", "has a path"},
		{"http://", `--openbao-url "http://" has no host`},
		{"https://:8200", "has no host"},
		{"", `--openbao-url "" has no host`},
		{"ftp://openbao.openbao.svc", "is neither https nor http to a Service of the cluster"},
	} {
		err := openbaoAddress("openbao-url", c.value)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: error %v, want %q", c.value, err, c.want)
		}
	}
}

// TestRegistrarRefusesABadStart: a start with a missing or unreadable file stops with an error.
func TestRegistrarRefusesABadStart(t *testing.T) {
	dir := t.TempDir()
	ca := registrartest.NewBao(t, true, "r", "j", "u").Certificate()
	good := map[string]string{"--database-url-file": write(t, dir, "db", []byte("postgres://x.invalid/db")),
		"--namespace": testNS, "--profiles-dir": "../../profiles",
		"--openbao-url": "https://bao.bank.example:8200", "--openbao-token-file": write(t, dir, "token", []byte(jwt)),
		"--openbao-ca-file": caFile(t, dir, "bao.crt", ca), "--health-listen": "127.0.0.1:0"}
	empty, noPEM, absent := write(t, dir, "empty", []byte(" \n")), write(t, dir, "nopem", []byte("not a certificate\n")), filepath.Join(dir, "absent")
	cases := []struct {
		name   string
		change map[string]string
		extra  []string
		want   string
	}{
		{"missing flags", map[string]string{"--namespace": "", "--profiles-dir": ""}, nil, "required: --namespace, --profiles-dir\n"},
		{"unknown flag", nil, []string{"--nope"}, "flag provided but not defined: -nope"},
		{"argument", nil, []string{"extra"}, `unexpected argument "extra"`},
		{"empty ConfigMap name", map[string]string{"--definitions-configmap": ""}, nil, "--definitions-configmap is empty"},
		{"empty role", map[string]string{"--openbao-role": ""}, nil, "--openbao-role is empty"},
		{"a client secret", map[string]string{"--client-secret-file": absent}, nil, "flag provided but not defined: -client-secret-file"},
		{"a service account in the name", map[string]string{"--service-account": "fingate-registrar"}, nil, "flag provided but not defined: -service-account"},
		{"a sign-in service address", map[string]string{"--keycloak-url": "https://sso.bank.example"}, nil, "flag provided but not defined: -keycloak-url"},
		{"an initial access token", map[string]string{"--initial-access-token-file": absent}, nil, "flag provided but not defined: -initial-access-token-file"},
		{"recovered tokens", map[string]string{"--recovered-tokens-file": absent}, nil, "flag provided but not defined: -recovered-tokens-file"},
		{"a period of passes", map[string]string{"--sweep": "1m"}, nil, "flag provided but not defined: -sweep"},
		{"no validity", map[string]string{"--ttl": "0s"}, nil, "--ttl 0s is not a positive time"},
		{"validity above the role", map[string]string{"--ttl": "8761h"}, nil, "--ttl 8761h0m0s is above 8760h0m0s, the longest lifetime of a partner certificate"},
		{"plain OpenBao", map[string]string{"--openbao-url": "http://bao.bank.example"}, nil, `--openbao-url "http://bao.bank.example" is plain http to bao.bank.example, which is not a Service of the cluster`},
		{"OpenBao with a path", map[string]string{"--openbao-url": "https://bao.bank.example/v1"}, nil, `--openbao-url "https://bao.bank.example/v1" has a path`},
		{"OpenBao without a host", map[string]string{"--openbao-url": "https://"}, nil, `--openbao-url "https://" has no host`},
		{"no token file", map[string]string{"--openbao-token-file": absent}, nil, "no such file"},
		{"OpenBao authority without a certificate", map[string]string{"--openbao-ca-file": noPEM}, nil, "nopem holds no PEM certificate"},
		{"OpenBao authority absent", map[string]string{"--openbao-ca-file": absent}, nil, "no such file"},
		{"empty database address", map[string]string{"--database-url-file": empty}, nil, "--database-url-file " + empty + " is empty"},
		{"no database address", map[string]string{"--database-url-file": absent}, nil, "no such file"},
		{"two database sources", map[string]string{"--database-dir": dir}, nil, "exactly one of --database-url-file and --database-dir is required"},
		{"no database source", map[string]string{"--database-url-file": ""}, nil, "required: --database-url-file or --database-dir\n"},
		{"a binding without its keys", map[string]string{"--database-url-file": "", "--database-dir": absent}, nil, "no readable key type"},
		{"bad health address", map[string]string{"--health-listen": "127.0.0.1:99999"}, nil, "invalid port"},
	}
	for _, c := range cases {
		var args []string
		for k, v := range good {
			if nv, ok := c.change[k]; ok {
				v = nv
			}
			args = append(args, k, v)
		}
		for k, v := range c.change {
			if _, ok := good[k]; !ok {
				args = append(args, k, v)
			}
		}
		args = append(args, c.extra...)
		out := newLines()
		failStore := func(context.Context, string) (database, error) {
			t.Errorf("%s: the program opened the database", c.name)
			return newDB(), nil
		}
		if code := run(context.Background(), args, out, deps{openStore: failStore}); code != 2 || !strings.Contains(out.text(), c.want) {
			t.Errorf("%s: exit %d, want 2 and %q in:\n%s", c.name, code, c.want, out.text())
		}
	}

	var all []string
	for k, v := range good {
		all = append(all, k, v)
	}
	out := newLines()
	if code := run(context.Background(), nil, out, deps{}); code != 2 || !strings.Contains(out.text(),
		"required: --database-url-file or --database-dir, --namespace, --profiles-dir, --openbao-url, --openbao-token-file\n") {
		t.Errorf("no flags: exit %d\n%s", code, out.text())
	}
	out = newLines()
	if code := run(context.Background(), all, out, deps{openStore: func(context.Context, string) (database, error) {
		return nil, errors.New("password authentication failed")
	}}); code != 2 || !strings.Contains(out.text(), "fingate-registrar: the database: password authentication failed\n") {
		t.Errorf("database refused: exit %d\n%s", code, out.text())
	}
	for _, c := range []struct {
		name string
		kube func() (kubernetes.Interface, error)
		dyn  func() (dynamic.Interface, error)
	}{
		{"no cluster", func() (kubernetes.Interface, error) { return nil, errors.New("not in a cluster") }, nil},
		{"no dynamic client", func() (kubernetes.Interface, error) { return fake.NewClientset(), nil },
			func() (dynamic.Interface, error) { return nil, errors.New("not in a cluster") }},
	} {
		d := newDB()
		out = newLines()
		if code := run(context.Background(), all, out, deps{openStore: func(context.Context, string) (database, error) { return d, nil },
			kube: c.kube, dyn: c.dyn}); code != 2 ||
			!strings.Contains(out.text(), "fingate-registrar: the Kubernetes client: not in a cluster\n") || !d.isClosed() {
			t.Errorf("%s: exit %d, database closed %t\n%s", c.name, code, d.isClosed(), out.text())
		}
	}
}

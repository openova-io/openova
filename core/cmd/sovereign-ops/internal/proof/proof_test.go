package proof

import (
	"bufio"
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
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/mailsettings"
)

// fake is a Sovereign of two regions as kubectl, the console API and the
// mail server show it.
type fake struct {
	mu             sync.Mutex
	vars           map[string]string
	status         map[string]string
	certReady      bool
	cert           map[string]any
	certAlive      bool
	certDeleteFail bool // the apiserver refuses the delete of the proof Certificate
	orgAlive       bool
	orgReady       bool
	orgCreate      int
	orgHangUp      bool // the create arrives, then the connection drops unanswered
	busy           int  // DELETEs answered 503 before one is accepted; -1 is every one
	deletes        int
	parentIn       string
	parentHome     bool   // the region the step runs in keeps parent-bootstrap
	formerIn       string // the further region that keeps handover-peer
	secrets        map[string]string
	replaced       map[string]string
	smtp           map[string]string // catalyst-system/sovereign-smtp-credentials
	relay          map[string]string // catalyst-system/sovereign-mail-relay
	certName       string            // the name the mail server's certificate is for
	tlsCert        tls.Certificate
	noTLS          bool   // the mail server offers no STARTTLS
	greeted        string // the name of the last EHLO
	mailDown       bool
	dialed         []string
	mail           []string
	rcptReject     bool
	args           []string
	noHold         map[string]bool // kubeconfigs whose apiserver holds no deny-egress policy
	cut            string          // the kubectl call at which the step is cut
	cancel         context.CancelFunc
	clock          time.Time
}

func newFake() *fake {
	return &fake{
		vars: map[string]string{
			"WILDCARD_CERT_ISSUER": "sovereign-wildcard", "MAIL_MODE": "local",
			"ORIGIN_REGISTRY_HOST": "ghcr.io", "REGISTRY_PULL_SECRET": "ghcr-pull",
		},
		status:    map[string]string{"custodyHolder": "self"},
		certReady: true, orgReady: true, orgCreate: http.StatusCreated,
		secrets: map[string]string{}, replaced: map[string]string{},
		smtp:     map[string]string{"smtp-host": "mail.t1.example.invalid", "smtp-port": "587", "smtp-user": "u", "smtp-pass": "p"},
		relay:    map[string]string{"smtp-user": "u", "smtp-pass": "p"},
		certName: "mail.t1.example.invalid",
	}
}

// relayed makes the Sovereign send through a relay that offers STARTTLS with
// a certificate for its own name.
func relayed(f *fake) {
	f.vars["MAIL_MODE"], f.vars["MAIL_RELAY_SECRET"] = "relay", "sovereign-mail-relay"
	f.vars["MAIL_RELAY_HOST"], f.vars["MAIL_RELAY_PORT"] = "relay.t1.example.invalid", "2525"
	f.vars["MAIL_FROM"] = "noreply@t1.example.invalid"
	f.certName = "relay.t1.example.invalid"
}

func cmJSON(d map[string]string) []byte {
	b, _ := json.Marshal(map[string]any{"data": d})
	return b
}

func secretJSON(d map[string]string) []byte {
	if d == nil {
		return nil
	}
	data := map[string][]byte{}
	for k, v := range d {
		data[k] = []byte(v)
	}
	b, _ := json.Marshal(map[string]any{"data": data})
	return b
}

const readyJSON = `{"status":{"conditions":[{"type":"Ready","status":"True"}]}}`

// kubectl answers as the apiservers do; a call on a cut context fails, so a
// clean-up that succeeds after the cut ran on a context of its own.
func (f *fake) kubectl(ctx context.Context, kc string, stdin []byte, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	line := strings.Join(args, " ")
	f.args = append(f.args, line)
	if f.cut != "" && strings.HasPrefix(line, f.cut) {
		f.cancel()
		return nil, ctx.Err()
	}
	switch {
	case strings.HasPrefix(line, "-n flux-system get configmap sovereign-variables "):
		if f.vars == nil {
			return nil, nil
		}
		return cmJSON(f.vars), nil
	case strings.HasPrefix(line, "-n catalyst get configmap cutover-status "):
		if f.status == nil {
			return nil, nil
		}
		return cmJSON(f.status), nil
	case strings.HasPrefix(line, "-n catalyst patch configmap cutover-status --type=merge -p "):
		var p struct{ Data map[string]*string }
		if err := json.Unmarshal([]byte(args[len(args)-1]), &p); err != nil {
			return nil, err
		}
		for k, v := range p.Data {
			if v == nil {
				delete(f.status, k)
				continue
			}
			f.status[k] = *v
		}
		return nil, nil
	case line == "apply -f -":
		f.cert, f.certAlive = map[string]any{}, true
		return nil, json.Unmarshal(stdin, &f.cert)
	case strings.HasPrefix(line, "-n cert-manager get certificate proof-r1 "):
		if f.certAlive && f.certReady {
			return []byte(readyJSON), nil
		}
		return []byte(`{}`), nil
	case strings.HasPrefix(line, "-n cert-manager delete certificate proof-r1 "):
		if f.certDeleteFail {
			return nil, errors.New("the apiserver refused the delete")
		}
		f.certAlive = false
		return nil, nil
	case strings.HasPrefix(line, "-n cert-manager delete secret proof-r1-tls "):
		return nil, nil
	case strings.HasPrefix(line, "get organizations.orgs.openova.io proof-r1 "):
		switch {
		case !f.orgAlive:
			return nil, nil
		case f.orgReady:
			return []byte(readyJSON), nil
		}
		return []byte(`{}`), nil
	case strings.HasPrefix(line, "-n kube-system get serviceaccount parent-bootstrap "):
		if (f.parentHome && kc == "") || (f.parentIn != "" && f.parentIn == kc) {
			return []byte("serviceaccount/parent-bootstrap\n"), nil
		}
		return nil, nil
	case strings.HasPrefix(line, "-n kube-system get serviceaccount handover-peer "):
		if f.formerIn != "" && f.formerIn == kc {
			return []byte("serviceaccount/handover-peer\n"), nil
		}
		return nil, nil
	case strings.HasPrefix(line, "-n catalyst-system get secret sovereign-smtp-credentials "):
		return secretJSON(f.smtp), nil
	case strings.HasPrefix(line, "-n catalyst-system get secret sovereign-mail-relay "):
		return secretJSON(f.relay), nil
	case strings.HasPrefix(line, "-n flux-system get secret ghcr-pull "):
		return []byte(f.secrets[kc]), nil
	case line == "get ciliumclusterwidenetworkpolicy cutover-egress-block --ignore-not-found -o name":
		if f.noHold[kc] {
			return nil, nil
		}
		return []byte("ciliumclusterwidenetworkpolicy.cilium.io/cutover-egress-block\n"), nil
	case line == "replace -f -":
		f.replaced[kc] = string(stdin)
		return nil, nil
	}
	return nil, errors.New("unexpected kubectl " + line)
}

// api is the internal Organization route of the console API.
func (f *fake) api(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/internal/organizations":
			var body map[string]string
			dec := json.NewDecoder(r.Body)
			if err := dec.Decode(&body); err != nil || body["slug"] != "proof-r1" || body["planSlug"] != "s" || body["tenantID"] != "proof-r1" ||
				body["ownerEmail"] != "postmaster@t1.example.invalid" || body["billingMode"] != "showback" {
				t.Errorf("create body %v: %v", body, err)
			}
			if f.orgCreate < 300 || f.orgHangUp {
				f.orgAlive = true
			}
			if f.orgHangUp {
				if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
					_ = c.Close()
				}
				return
			}
			w.WriteHeader(f.orgCreate)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/internal/organizations/proof-r1":
			if id := r.URL.Query().Get("tenant"); id != "proof-r1" {
				t.Errorf("the deletion carries the id %q, want the tenant of the order", id)
			}
			f.deletes++
			if f.busy < 0 || f.deletes <= f.busy {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			f.orgAlive = false
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// mailPKI is an authority and the certificate it signs for name.
func mailPKI(t *testing.T, name string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	from, to := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "proof test authority"}, NotBefore: from, NotAfter: to,
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name}, NotBefore: from, NotAfter: to,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

// smtpServer is the mail server: it offers STARTTLS (unless noTLS), offers
// AUTH PLAIN after it (or at once without TLS) and takes the login u/p.
func (f *fake) smtpServer(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go f.session(c)
		}
	}()
	return l.Addr().String()
}

func (f *fake) session(c net.Conn) {
	defer func() { _ = c.Close() }()
	f.mu.Lock()
	cert, noTLS := f.tlsCert, f.noTLS
	f.mu.Unlock()
	rd, secured := bufio.NewReader(c), false
	say := func(s string) { _, _ = c.Write([]byte(s + "\r\n")) }
	note := func(s string) {
		f.mu.Lock()
		f.mail = append(f.mail, s)
		f.mu.Unlock()
	}
	say("220 mail ready")
	for {
		in, err := rd.ReadString('\n')
		if err != nil {
			return
		}
		line := strings.TrimSpace(in)
		cmd := strings.ToUpper(line)
		if name, ok := strings.CutPrefix(line, "EHLO "); ok {
			f.mu.Lock()
			f.greeted = name
			f.mu.Unlock()
		}
		switch {
		case strings.HasPrefix(cmd, "EHLO") && !secured && !noTLS:
			say("250-mail\r\n250 STARTTLS")
		case strings.HasPrefix(cmd, "EHLO"):
			say("250-mail\r\n250 AUTH PLAIN")
		case cmd == "STARTTLS":
			say("220 go ahead")
			tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
			if tc.Handshake() != nil {
				return
			}
			c, rd, secured = tc, bufio.NewReader(tc), true
		case strings.HasPrefix(cmd, "AUTH PLAIN "):
			if b, _ := base64.StdEncoding.DecodeString(line[len("AUTH PLAIN "):]); string(b) == "\x00u\x00p" {
				note("AUTH u")
				say("235 ok")
			} else {
				say("535 refused")
			}
		case strings.HasPrefix(cmd, "RCPT"):
			note(line)
			f.mu.Lock()
			reject := f.rcptReject
			f.mu.Unlock()
			if reject {
				say("550 no such user")
			} else {
				say("250 ok")
			}
		case cmd == "DATA":
			say("354 go")
			for {
				d, err := rd.ReadString('\n')
				if err != nil || d == ".\r\n" {
					break
				}
			}
			note("accepted")
			say("250 queued")
		case cmd == "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

// prober is the Prober of the fake: its clock moves only when it sleeps.
func (f *fake) prober(t *testing.T) *Prober {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "region-b.yaml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := f.api(t)
	t.Cleanup(srv.Close)
	cert, roots := mailPKI(t, f.certName)
	f.tlsCert = cert
	addr := f.smtpServer(t)
	f.clock = time.Unix(1_000_000, 0)
	return &Prober{
		Cfg: Config{
			FQDN: "t1.example.invalid", Run: "r1", VarsNamespace: "flux-system", VarsName: "sovereign-variables",
			StatusNamespace: "catalyst", StatusName: "cutover-status", SecondaryDir: dir, PullSecretNS: "flux-system",
			CertNamespace: "cert-manager", CertTimeout: 5 * time.Second, MailTimeout: 5 * time.Second, APIURL: srv.URL, TokenFile: tok,
			PlanSlug: "s", OrgTimeout: 5 * time.Second, Interval: time.Second, CleanupTimeout: 20 * time.Second,
		},
		Kubectl: f.kubectl, HTTP: srv.Client(),
		Dial: func(ctx context.Context, network, to string) (net.Conn, error) {
			f.mu.Lock()
			f.dialed = append(f.dialed, to)
			down := f.mailDown
			f.mu.Unlock()
			if down {
				return nil, errors.New("connection refused")
			}
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
		MailRoots: roots,
		Now:       func() time.Time { return f.clock },
		Sleep: func(ctx context.Context, d time.Duration) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			f.clock = f.clock.Add(d)
			return nil
		},
	}
}

// TestRunAllFourPass: every probe ran and passed and is recorded stamped with
// the run; the certificate was asked of the wildcard issuer for
// proof-<run>.<fqdn> and deleted; the message went over TLS, after the login,
// to postmaster@<fqdn> at the address the sign-in sender uses; the
// Organization was created, made Ready and deleted.
func TestRunAllFourPass(t *testing.T) {
	f := newFake()
	ev, err := f.prober(t).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v (%v)", err, ev)
	}
	for _, k := range Keys {
		if f.status[k] != "r1:pass" {
			t.Errorf("%s = %q, want r1:pass", k, f.status[k])
		}
	}
	if _, ok := f.status[LeftRecord]; ok || len(ev) != 4 {
		t.Errorf("left %q, evidence %v", f.status[LeftRecord], ev)
	}
	spec, _ := f.cert["spec"].(map[string]any)
	b, _ := json.Marshal(spec)
	if !strings.Contains(string(b), `"dnsNames":["proof-r1.t1.example.invalid"]`) || !strings.Contains(string(b), `"name":"sovereign-wildcard"`) || f.certAlive {
		t.Errorf("certificate %s, still alive %v", b, f.certAlive)
	}
	if strings.Join(f.dialed, "|") != "mail.t1.example.invalid:587" || strings.Join(f.mail, "|") != "AUTH u|RCPT TO:<postmaster@t1.example.invalid>|accepted" {
		t.Errorf("dialed %v, mail %v", f.dialed, f.mail)
	}
	if f.orgAlive || f.deletes != 1 {
		t.Errorf("Organization alive %v after %d DELETEs", f.orgAlive, f.deletes)
	}
}

// TestRunRelayWithLogin: a relay Sovereign sends to the relay of the
// variables document, over TLS checked against the relay's name, with the
// relay's login.
func TestRunRelayWithLogin(t *testing.T) {
	f := newFake()
	relayed(f)
	if ev, err := f.prober(t).Run(context.Background()); err != nil {
		t.Fatalf("Run: %v (%v)", err, ev)
	}
	if f.status["proof.mail"] != "r1:pass" || strings.Join(f.dialed, "|") != "relay.t1.example.invalid:2525" || len(f.mail) == 0 || f.mail[0] != "AUTH u" {
		t.Errorf("proof.mail %q, dialed %v, mail %v", f.status["proof.mail"], f.dialed, f.mail)
	}
	if f.greeted != "t1.example.invalid" {
		t.Errorf("greeted as %q, want the domain of the sender address", f.greeted)
	}
}

// TestRunRecordsEveryFailure: a probe that could not complete records its
// reason stamped with the run, never pass, and the command fails; the others
// are still recorded; what the clean-up could not remove is named on
// leftBehind; a refused or incomplete mail setting gives the reader's reason.
func TestRunRecordsEveryFailure(t *testing.T) {
	refused := mailsettings.RelayName("other-relay", mailsettings.RelayMount)
	if refused == nil {
		t.Fatal("RelayName accepts other-relay")
	}
	for _, c := range []struct {
		name, key, want string
		edit            func(f *fake)
		left, note      string
	}{
		{"dns upstream-managed", "proof.certificate", "fail:dns-upstream-managed", func(f *fake) { f.vars["DNS_MODE"] = "upstream-managed" }, "", ""},
		{"no wildcard issuer", "proof.certificate", "fail:no-wildcard-issuer", func(f *fake) { delete(f.vars, "WILDCARD_CERT_ISSUER") }, "", ""},
		{"certificate never Ready", "proof.certificate", "fail:certificate-not-ready", func(f *fake) { f.certReady = false }, "", ""},
		{"certificate not deleted", "proof.certificate", "fail:certificate-not-deleted", func(f *fake) { f.certDeleteFail = true }, "r1:certificate cert-manager/proof-r1", ""},
		{"mail refused", "proof.mail", "fail:mail-refused", func(f *fake) { f.rcptReject = true }, "", ""},
		{"mail unreachable", "proof.mail", "fail:mail-unreachable", func(f *fake) { f.mailDown = true }, "", ""},
		{"mail certificate for another name", "proof.mail", "fail:mail-tls", func(f *fake) { f.certName = "other.t1.example.invalid" }, "", ""},
		{"local mail without its credentials", "proof.mail", "fail:mail-settings-incomplete", func(f *fake) { f.smtp = nil }, "", "sovereign-smtp-credentials cannot be read"},
		{"mail through a parent without an address", "proof.mail", "fail:mail-settings-incomplete", func(f *fake) { f.vars["MAIL_MODE"] = "parent" }, "", "ORIGIN_PARENT_NOTIFY_URL is empty"},
		{"relay Secret the sender refuses", "proof.mail", "fail:mail-settings-refused", func(f *fake) {
			relayed(f)
			f.vars["MAIL_RELAY_SECRET"] = "other-relay"
		}, "", "proof.mail: " + refused.Error()},
		{"relay login incomplete", "proof.mail", "fail:mail-settings-incomplete", func(f *fake) {
			relayed(f)
			delete(f.relay, "smtp-pass")
		}, "", "smtp-pass"},
		{"relay without STARTTLS", "proof.mail", "fail:mail-login-refused", func(f *fake) {
			relayed(f)
			f.noTLS = true
		}, "", ""},
		{"relay login wrong", "proof.mail", "fail:mail-login-refused", func(f *fake) {
			relayed(f)
			f.relay["smtp-pass"] = "wrong"
		}, "", ""},
		{"organization refused", "proof.organization", "fail:organization-not-created-403", func(f *fake) { f.orgCreate = http.StatusForbidden }, "", ""},
		{"organization create unanswered", "proof.organization", "fail:organization-not-created-0", func(f *fake) { f.orgHangUp = true }, "", ""},
		{"organization never Ready", "proof.organization", "fail:organization-not-ready", func(f *fake) { f.orgReady = false }, "", ""},
		{"parent-bootstrap kept", "proof.inbound", "fail:parent-bootstrap-in-region-b", func(f *fake) { f.parentIn = "SECONDARY" }, "", ""},
		{"parent-bootstrap kept at home", "proof.inbound", "fail:parent-bootstrap-in-primary", func(f *fake) { f.parentHome = true }, "", ""},
		{"handover-peer kept", "proof.inbound", "fail:handover-peer-in-region-b", func(f *fake) { f.formerIn = "SECONDARY" }, "", ""},
		{"custody not self", "proof.inbound", "fail:custody-holder-unset", func(f *fake) { delete(f.status, "custodyHolder") }, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			c.edit(f)
			p := f.prober(t)
			if f.parentIn == "SECONDARY" {
				f.parentIn = filepath.Join(p.Cfg.SecondaryDir, "region-b.yaml")
			}
			if f.formerIn == "SECONDARY" {
				f.formerIn = filepath.Join(p.Cfg.SecondaryDir, "region-b.yaml")
			}
			ev, err := p.Run(context.Background())
			if !errors.Is(err, errProbeFailed) || !strings.Contains(err.Error(), c.key+"="+c.want) {
				t.Fatalf("err %v, want it to name %s=%s", err, c.key, c.want)
			}
			if f.status[c.key] != "r1:"+c.want {
				t.Errorf("%s = %q, want r1:%s", c.key, f.status[c.key], c.want)
			}
			for _, k := range Keys {
				if !strings.HasPrefix(f.status[k], "r1:") {
					t.Errorf("%s recorded as %q", k, f.status[k])
				}
			}
			if f.status[LeftRecord] != c.left || (c.left == "" && (f.certAlive || f.orgAlive)) {
				t.Errorf("leftBehind %q, want %q; certificate alive %v, Organization alive %v", f.status[LeftRecord], c.left, f.certAlive, f.orgAlive)
			}
			if c.note != "" && !strings.Contains(strings.Join(ev, "\n"), c.note) {
				t.Errorf("evidence %v, want the reason %q", ev, c.note)
			}
			if strings.HasPrefix(c.want, "fail:mail-settings") && len(f.dialed) != 0 {
				t.Errorf("dialed %v with settings the sender does not use", f.dialed)
			}
		})
	}
}

// TestRunOrganizationDeleteWhileBusy: the DELETE answered 503 is asked again
// until it is accepted; one that stays 503 stops at CleanupTimeout and names
// the Organization on leftBehind.
func TestRunOrganizationDeleteWhileBusy(t *testing.T) {
	f := newFake()
	f.busy = 2
	if ev, err := f.prober(t).Run(context.Background()); err != nil || f.deletes != 3 || f.orgAlive {
		t.Fatalf("Run: %v (%v); %d DELETEs, alive %v", err, ev, f.deletes, f.orgAlive)
	}
	f = newFake()
	f.busy = -1
	ev, err := f.prober(t).Run(context.Background())
	if !errors.Is(err, errProbeFailed) || f.status["proof.organization"] != "r1:fail:organization-not-deleted-503" {
		t.Fatalf("err %v, proof.organization %q", err, f.status["proof.organization"])
	}
	// One DELETE a second from 0 s through the bound of 20 s.
	if f.deletes != 21 || f.status[LeftRecord] != "r1:organization proof-r1" || ev[len(ev)-1] != "left behind: organization proof-r1" {
		t.Errorf("%d DELETEs, leftBehind %q, evidence %v", f.deletes, f.status[LeftRecord], ev)
	}
}

// TestRunCleanUpOutlivesTheCut: the step cut while the certificate waits for
// Ready still deletes it and records every probe; the probes the cut
// prevented record fail:cut.
func TestRunCleanUpOutlivesTheCut(t *testing.T) {
	f := newFake()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.cut, f.cancel = "-n cert-manager get certificate proof-r1 ", cancel
	_, err := f.prober(t).Run(ctx)
	if !errors.Is(err, errProbeFailed) || f.status["proof.certificate"] != "r1:fail:certificate-not-ready" || f.certAlive {
		t.Fatalf("err %v, proof.certificate %q, certificate alive %v", err, f.status["proof.certificate"], f.certAlive)
	}
	for _, k := range Keys[1:] {
		if f.status[k] != "r1:fail:cut" {
			t.Errorf("%s = %q, want r1:fail:cut", k, f.status[k])
		}
	}
	if len(f.dialed) != 0 || f.deletes != 0 {
		t.Errorf("after the cut: dialed %v, %d DELETEs", f.dialed, f.deletes)
	}
}

// TestRunWithoutVariables: an absent variables document fails the run before
// any probe; its values are never read as empty.
func TestRunWithoutVariables(t *testing.T) {
	f := newFake()
	f.vars = nil
	_, err := f.prober(t).Run(context.Background())
	if err == nil || errors.Is(err, errProbeFailed) || !strings.Contains(err.Error(), "flux-system/sovereign-variables: it does not exist") {
		t.Fatalf("err %v, want the absent variables document named", err)
	}
	for _, k := range Keys {
		if v, ok := f.status[k]; ok {
			t.Errorf("%s recorded as %q without variables", k, v)
		}
	}
}

func pullSecret(auths ...string) string {
	a := map[string]any{}
	for _, h := range auths {
		a[h] = map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte("u:" + h))}
	}
	cfg, _ := json.Marshal(map[string]any{"auths": a})
	b, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]string{"name": "ghcr-pull", "namespace": "flux-system"},
		"type": "kubernetes.io/dockerconfigjson", "data": map[string]string{".dockerconfigjson": base64.StdEncoding.EncodeToString(cfg)}})
	return string(b)
}

// TestDrop: the origin login leaves the pull Secret of every region that
// holds it, by stdin only; other logins stay; a region without the Secret is
// left. Each Secret looked at says when, in the write that leaves it clean.
func TestDrop(t *testing.T) {
	f := newFake()
	f.secrets[""] = pullSecret("https://GHCR.io/v2/", "harbor.t1.example.invalid")
	f.secrets["b.yaml"] = pullSecret("harbor.t1.example.invalid")
	regions := []Region{{Name: "primary"}, {Name: "b", Kubeconfig: "b.yaml"}, {Name: "c", Kubeconfig: "c.yaml"}}
	ev, err := Drop(context.Background(), f.kubectl, "flux-system", "sovereign-variables", "flux-system", regions)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.replaced) != 2 || len(ev) != 3 || !strings.HasPrefix(ev[0], "primary: removed the login of ghcr.io") {
		t.Fatalf("replaced %v, evidence %v", f.replaced, ev)
	}
	type secret struct {
		Metadata struct{ Annotations map[string]string }
		Data     map[string]string
	}
	var obj, other, was secret
	_ = json.Unmarshal([]byte(f.replaced[""]), &obj)
	_ = json.Unmarshal([]byte(f.replaced["b.yaml"]), &other)
	_ = json.Unmarshal([]byte(pullSecret("harbor.t1.example.invalid")), &was)
	if other.Data[".dockerconfigjson"] != was.Data[".dockerconfigjson"] {
		t.Error("the data of a Secret without the origin's login changed")
	}
	for _, s := range []secret{obj, other} {
		if at, err := time.Parse(time.RFC3339, s.Metadata.Annotations[DroppedAnnotation]); err != nil || time.Since(at) > time.Minute {
			t.Errorf("the time of the drop: %v", s.Metadata.Annotations)
		}
	}
	cfg, _ := base64.StdEncoding.DecodeString(obj.Data[".dockerconfigjson"])
	if strings.Contains(strings.ToLower(string(cfg)), "ghcr.io") || !strings.Contains(string(cfg), "harbor.t1.example.invalid") {
		t.Errorf("dockerconfigjson after the drop: %s", cfg)
	}
	for _, a := range f.args {
		if strings.Contains(a, "auth") {
			t.Errorf("a login reached an argument: %s", a)
		}
	}
}

// TestDropKeepsTheLocalLoginUnderThePublicName: the pull robot writes the login
// of the Sovereign's own registry also under the first-party images' public name,
// whose host may be the origin's. That entry stays; another login there goes.
func TestDropKeepsTheLocalLoginUnderThePublicName(t *testing.T) {
	const local, images = "harbor.t1.example.invalid", "ghcr.io/openova-io/openova"
	for _, c := range []struct {
		name, login string
		kept        bool
	}{{"the local login", local, true}, {"another login", "ghcr.io", false}} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			f.vars["LOCAL_REGISTRY_HOST"] = local
			same := pullSecret("ghcr.io", local, images)
			var obj struct{ Data map[string]string }
			_ = json.Unmarshal([]byte(same), &obj)
			cfg, _ := base64.StdEncoding.DecodeString(obj.Data[".dockerconfigjson"])
			own := base64.StdEncoding.EncodeToString([]byte("u:" + images))
			cfg = bytes.ReplaceAll(cfg, []byte(own), []byte(base64.StdEncoding.EncodeToString([]byte("u:"+c.login))))
			f.secrets[""] = strings.Replace(same, obj.Data[".dockerconfigjson"], base64.StdEncoding.EncodeToString(cfg), 1)
			if _, err := Drop(context.Background(), f.kubectl, "flux-system", "sovereign-variables", "flux-system", []Region{{Name: "primary"}}); err != nil {
				t.Fatal(err)
			}
			_ = json.Unmarshal([]byte(f.replaced[""]), &obj)
			after, _ := base64.StdEncoding.DecodeString(obj.Data[".dockerconfigjson"])
			var got struct {
				Auths map[string]any `json:"auths"`
			}
			if err := json.Unmarshal(after, &got); err != nil {
				t.Fatal(err)
			}
			if _, ok := got.Auths[images]; ok != c.kept || got.Auths["ghcr.io"] != nil || got.Auths[local] == nil {
				t.Errorf("logins left: %v entries, first-party entry %v, want %v", len(got.Auths), ok, c.kept)
			}
		})
	}
}

// TestDropWithoutAnOrigin: an empty ORIGIN_REGISTRY_HOST drops nothing and
// passes only when SOVEREIGN_CONSUME is local; an absent key or document fails.
func TestDropWithoutAnOrigin(t *testing.T) {
	regions := []Region{{Name: "primary"}, {Name: "b", Kubeconfig: "b.yaml"}}
	for _, c := range []struct {
		name string
		edit func(f *fake)
		ok   bool
	}{
		{"consumed locally", func(f *fake) { f.vars["ORIGIN_REGISTRY_HOST"], f.vars["SOVEREIGN_CONSUME"] = "", "local" }, true},
		{"consumed from the origin", func(f *fake) { f.vars["ORIGIN_REGISTRY_HOST"], f.vars["SOVEREIGN_CONSUME"] = "", "origin" }, false},
		{"consume unset", func(f *fake) { f.vars["ORIGIN_REGISTRY_HOST"] = "" }, false},
		{"no key", func(f *fake) {
			delete(f.vars, "ORIGIN_REGISTRY_HOST")
			f.vars["SOVEREIGN_CONSUME"] = "local"
		}, false},
		{"no document", func(f *fake) { f.vars = nil }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			f.secrets[""] = pullSecret("ghcr.io")
			c.edit(f)
			ev, err := Drop(context.Background(), f.kubectl, "flux-system", "sovereign-variables", "flux-system", regions)
			if (err == nil) != c.ok {
				t.Fatalf("err %v, evidence %v; want ok %v", err, ev, c.ok)
			}
			if len(f.replaced) != 0 {
				t.Errorf("replaced %v without an origin named", f.replaced)
			}
			if c.ok && (len(ev) != 1 || !strings.Contains(ev[0], "no origin login to drop")) {
				t.Errorf("evidence %v", ev)
			}
		})
	}
}

// ADR-0044: a Sovereign whose parent sends its notices has no server to dial;
// the proof passes and its evidence says which way the mail goes.
func TestRunMailThroughTheParent(t *testing.T) {
	f := newFake()
	f.smtp, f.mailDown = nil, true
	f.vars["MAIL_MODE"], f.vars["ORIGIN_PARENT_NOTIFY_URL"] = "parent", "https://notification.parent.example.net"
	ev, err := f.prober(t).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v (%v)", err, ev)
	}
	if f.status["proof.mail"] != "r1:pass" || len(f.dialed) != 0 {
		t.Errorf("proof.mail = %q, dialed %v; want a pass without a dial", f.status["proof.mail"], f.dialed)
	}
	if !strings.Contains(fmt.Sprint(ev), "mail: through the parent") {
		t.Errorf("the evidence does not name the way of the mail: %v", ev)
	}
}

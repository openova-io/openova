package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	netmail "net/mail"
	"net/smtp"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/catalogue"
	"github.com/openova-io/openova/core/services/notification/internal/channel/mail"
	"github.com/openova-io/openova/core/services/notification/internal/channel/parent"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

const (
	childID     = "0123456789abcdef"
	childIssuer = "https://kubernetes.default.svc"
	childUser   = "system:serviceaccount:notification:bp-notification"
	recipient   = "owner@example.org"
)

// pairCertificate is the certificate of the parent and of the mail server.
var pairCertificate tls.Certificate

// TestMain lets this process trust that certificate the way a cluster's own
// authority is trusted, before anything loads the system's roots. The adapters
// under test are then exactly the ones the command makes.
func TestMain(m *testing.M) {
	s := httptest.NewTLSServer(nil) // only for its self-signed certificate
	pairCertificate = s.TLS.Certificates[0]
	root := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
	s.Close()
	dir, err := os.MkdirTemp("", "notices")
	if err != nil {
		panic(err)
	}
	file := filepath.Join(dir, "roots.pem")
	if err := errors.Join(os.WriteFile(file, root, 0o600), os.Setenv("SSL_CERT_FILE", file)); err != nil {
		panic(err)
	}
	result := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(result)
}

// mailbox is a mail server that takes everything after STARTTLS and a login.
type mailbox struct {
	port string
	mu   sync.Mutex
	to   []string
	text []string
}

func newMailbox(t *testing.T) *mailbox {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	b := &mailbox{port: port}
	var open sync.WaitGroup
	open.Add(1)
	go func() {
		defer open.Done()
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			open.Add(1)
			go func() { defer open.Done(); b.serve(conn); _ = conn.Close() }()
		}
	}()
	t.Cleanup(func() { _ = l.Close(); open.Wait() })
	return b
}

func (b *mailbox) serve(conn net.Conn) {
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	in, features := bufio.NewReader(conn), "250-here\r\n250 STARTTLS"
	say := func(line string) { _, _ = io.WriteString(conn, line+"\r\n") }
	say("220 ready")
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSpace(line)
		switch verb, _, _ := strings.Cut(strings.ToUpper(line), " "); verb {
		case "EHLO":
			say(features)
		case "STARTTLS":
			say("220 go")
			secured := tls.Server(conn, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pairCertificate}})
			if secured.Handshake() != nil {
				return
			}
			conn, in, features = secured, bufio.NewReader(secured), "250-here\r\n250-8BITMIME\r\n250 AUTH PLAIN"
		case "AUTH":
			say("235 ok")
		case "RCPT":
			b.mu.Lock()
			b.to = append(b.to, line)
			b.mu.Unlock()
			say("250 ok")
		case "DATA":
			say("354 go")
			var text strings.Builder
			for {
				line, err := in.ReadString('\n')
				if err != nil {
					return
				}
				if line == ".\r\n" {
					break
				}
				text.WriteString(line)
			}
			b.mu.Lock()
			b.text = append(b.text, text.String())
			b.mu.Unlock()
			say("250 queued")
		case "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

// mails returns how many mails came in, and whether the last one is the code
// for the owner.
func (b *mailbox) mails() (count int, right bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	count = len(b.text)
	return count, count > 0 && strings.Contains(b.text[count-1], code) && strings.Contains(b.to[len(b.to)-1], recipient)
}

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func newVault(t *testing.T) credential.Vault {
	t.Helper()
	random := func() string {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	v := credential.NewFiles(writeFiles(t, map[string]string{"current": "k1\n", "k1": random(), "recipient": random()}))
	if err := v.Check(); err != nil {
		t.Fatal(err)
	}
	return v
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func publicJWK(t *testing.T, key *ecdsa.PrivateKey) json.RawMessage {
	t.Helper()
	part := func(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
	raw, err := json.Marshal(map[string]string{
		"kty": "EC", "crv": "P-256", "kid": "child-1", "use": "sig", "alg": "ES256",
		"x": part(key.X.FillBytes(make([]byte, 32))), "y": part(key.Y.FillBytes(make([]byte, 32))),
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// childToken is the token the child's cluster projects for the parent.
func childToken(t *testing.T, key *ecdsa.PrivateKey, base string) string {
	t.Helper()
	now := time.Now()
	token := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"iss": childIssuer, "sub": childUser, "aud": []string{base + "/callers/" + childID},
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(10 * time.Minute).Unix(),
	})
	token.Header["kid"] = "child-1"
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// noReview is a cluster that knows none of the tokens.
type noReview struct{}

func (noReview) Review(context.Context, string) (string, error) {
	return "", caller.ErrUnauthenticated
}

// start serves s until the returned function is called.
func start(t *testing.T, s *service, l net.Listener) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- s.serve(ctx, l) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-ended:
				if err != nil {
					t.Errorf("stop: %v", err)
				}
			case <-time.After(30 * time.Second):
				t.Error("the service does not stop")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func signInNotice(t *testing.T) (key, body string) {
	t.Helper()
	key, err := store.NewID(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"notice": "sign-in-code", "to": map[string]any{"mail": recipient}, "language": "en",
		"values":    map[string]any{"code": code, "validMinutes": 10},
		"expiresAt": time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	return key, string(raw)
}

// waitFor asks until the answer holds want.
func waitFor(t *testing.T, target, bearer, want string) {
	t.Helper()
	answer := ""
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if _, answer = call(t, http.MethodGet, target, bearer, "", ""); strings.Contains(answer, want) {
			return
		}
	}
	t.Fatalf("no %s in the answer: %s", want, answer)
}

// Two whole services: the child of a Sovereign whose cloud closes the mail port
// and its parent, each with its own database, joined by HTTPS and a key pair.
func TestChildSendsThroughItsParent(t *testing.T) {
	log := &logged{}
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(log, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	texts, err := catalogue.New()
	if err != nil {
		t.Fatal(err)
	}
	box, system := newMailbox(t), clock.System{}
	signalsOf := func(dsn string) store.Signals {
		signals, err := store.Listen(func() (string, error) { return dsn, nil })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = signals.Close() })
		return signals
	}

	// The parent.
	parentDB, parentDSN := testDatabase(t)
	inner := listen(t)
	parentURL := "https://" + inner.Addr().String()
	registry, key := caller.NewPostgres(parentDB, system), newKey(t)
	if err := registry.Put(context.Background(), childID, caller.Registration{
		DisplayName: "Example", Subject: childUser, Keys: []caller.Key{{Cluster: "primary", JWK: publicJWK(t, key)}},
	}); err != nil {
		t.Fatal(err)
	}
	login := writeFiles(t, map[string]string{"user": "no-reply@example.org", "password": secret})
	parentService := newService(parentDB, parts{
		Callers:  caller.NewTokens(caller.Config{PublicURL: parentURL, OfferOutside: true}, noReview{}, registry, system),
		Registry: registry, Quota: openQuota{}, Catalogue: texts, Vault: newVault(t),
		Channels: newChannels(config{Mode: modeOwn, Mail: mail.Config{
			Host: "127.0.0.1", Port: box.port, From: netmail.Address{Address: "no-reply@example.org"}, BounceDomain: "example.org",
			UserFile: filepath.Join(login, "user"), PasswordFile: filepath.Join(login, "password"),
		}}, texts, nil, system),
		Domains: testDomains(parentDB, noDNS{}),
		Events:  testEvents{}, Signals: signalsOf(parentDSN), Clock: system, Bounces: "example.org",
	})
	parentService.reportsFrom = listen(t)
	start(t, parentService, tls.NewListener(inner, &tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pairCertificate},
	}))

	// The child.
	childDB, childDSN := testDatabase(t)
	tokenFile := filepath.Join(writeFiles(t, map[string]string{"token": childToken(t, key, parentURL)}), "token")
	vault := newVault(t)
	newChild := func(database *sql.DB, dsn string) *service {
		return newService(database, parts{
			Callers: testCallers{}, Registry: caller.NewPostgres(database, system), Quota: openQuota{}, Catalogue: texts, Vault: vault,
			Channels: newChannels(config{Mode: modeParent, Parent: parent.Config{BaseURL: parentURL, TokenFile: tokenFile}}, texts, nil, system),
			Domains:  testDomains(database, noDNS{}),
			Events:   testEvents{}, Signals: signalsOf(dsn), Clock: system,
		})
	}

	// A child whose dispatcher dies with the notice in its hands: the notice is
	// accepted, a dispatcher claims it and is never heard of again.
	dead := httptest.NewServer(newChild(childDB, childDSN).handler)
	firstKey, firstBody := signInNotice(t)
	status, answer := call(t, http.MethodPost, dead.URL+"/v1/notices", "console", firstKey, firstBody)
	dead.Close()
	var accepted struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(answer), &accepted); err != nil || status != http.StatusAccepted || accepted.ID == "" {
		t.Fatalf("accept: %d %v", status, err)
	}
	work, err := store.NewPostgres(childDB, system).Claim(context.Background(), store.Delivery, 10, time.Second)
	if err != nil || len(work) != 1 {
		t.Fatalf("claim: %d notices, %v", len(work), err)
	}
	if count, _ := box.mails(); count != 0 {
		t.Fatalf("%d mails before a dispatcher ran", count)
	}

	outer := listen(t)
	childURL := "http://" + outer.Addr().String()
	start(t, newChild(childDB, childDSN), outer)
	waitFor(t, childURL+"/v1/notices/"+accepted.ID, "console", `"sent"`)
	if count, right := box.mails(); count != 1 || !right {
		t.Fatalf("after the killed dispatcher: %d mails, the right one: %t", count, right)
	}
	waitFor(t, childURL+"/readyz", "", `"path":"open"`)

	// One POST is one mail, also when the console asks twice.
	nextKey, nextBody := signInNotice(t)
	for range 2 {
		status, answer := call(t, http.MethodPost, childURL+"/v1/notices", "console", nextKey, nextBody)
		if status/100 != 2 || !strings.Contains(answer, `"sent"`) {
			t.Fatalf("the child answers %d: %s", status, answer)
		}
	}
	if count, right := box.mails(); count != 2 || !right {
		t.Fatalf("one more notice made %d mails in all, the right one: %t", count, right)
	}

	// The mail server took the mail and says later what became of it: the
	// console reads that at the child.
	notice := childURL + "/v1/notices/" + accepted.ID
	waitFor(t, notice, "console", `"delivery":"accepted"`)
	var atParent string
	if err := childDB.QueryRow(`SELECT provider_ref FROM notices WHERE id = $1`, accepted.ID).Scan(&atParent); err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct{ action, code, want string }{
		{"delayed", "4.4.1", `"delivery":"waiting"`},
		{"failed", "5.1.1", `"state":"failed"`},
	} {
		report := "Content-Type: multipart/report; report-type=delivery-status; boundary=b\r\n\r\n--b\r\n" +
			"Content-Type: message/delivery-status\r\n\r\nReporting-MTA: dns;mail.example.org\r\n\r\n" +
			"Final-Recipient: rfc822;" + recipient + "\r\nAction: " + r.action + "\r\nStatus: " + r.code + "\r\n\r\n--b--\r\n"
		if err := smtp.SendMail(parentService.reportsFrom.Addr().String(), nil, "", []string{atParent + "@example.org"}, []byte(report)); err != nil {
			t.Fatalf("the report %s is not taken: %v", r.action, err)
		}
		waitFor(t, notice, "console", r.want)
	}
	waitFor(t, notice, "console", `"reason":"recipient-refused"`)

	// A key the parent does not know.
	wrong := childToken(t, newKey(t), parentURL)
	wrongKey, wrongBody := signInNotice(t)
	if status, _ := call(t, http.MethodPost, parentURL+"/v1/notices", wrong, wrongKey, wrongBody); status != http.StatusUnauthorized {
		t.Errorf("the parent answers a wrong key with %d", status)
	}
	if err := os.WriteFile(tokenFile, []byte(wrong), 0o600); err != nil {
		t.Fatal(err)
	}
	_, answer = call(t, http.MethodPost, childURL+"/v1/notices", "console", wrongKey, wrongBody)
	if !strings.Contains(answer, `"failed"`) || !strings.Contains(answer, `"channel-unavailable"`) {
		t.Errorf("the child does not say that the channel is unavailable: %s", answer)
	}
	if count, _ := box.mails(); count != 2 {
		t.Errorf("a wrong key made a mail: %d in all", count)
	}

	for _, word := range []string{code, recipient, secret, wrong} {
		if strings.Contains(log.String(), word) {
			t.Error("the log repeats a code, a recipient or a credential")
		}
	}
}

func TestDatabaseLoginIsReadAtEachConnection(t *testing.T) {
	_, dsn := testDatabase(t)
	dir := writeFiles(t, map[string]string{"username": "someone\n"})
	d := databaseConfig{URL: "postgres://db.example.org/n", CredentialsDir: dir}
	if _, err := d.address(); err == nil || strings.Contains(err.Error(), "example.org") {
		t.Errorf("a missing password: %v", err)
	}
	set := func(password string) {
		if err := os.WriteFile(filepath.Join(dir, "password"), []byte(password), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	set("\n")
	if _, err := d.address(); err == nil {
		t.Error("an empty password is taken")
	}
	for _, password := range []string{"one", "two/@"} {
		set(password)
		want := "postgres://someone:" + strings.NewReplacer("/", "%2F", "@", "%40").Replace(password) + "@db.example.org/n"
		if got, err := d.address(); err != nil || got != want {
			t.Errorf("the address does not carry the password of now: %v", err)
		}
	}
	pool, err := openDatabase(context.Background(), databaseConfig{URL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	_ = pool.Close()
}

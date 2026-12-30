package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
)

// testCA is a certificate authority made for one test.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "capability-probe test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// serverTLS is a server configuration whose certificate the CA signed for 127.0.0.1 and localhost.
func (ca *testCA) serverTLS(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	}
}

// fakePostgres speaks enough of the PostgreSQL protocol for the probe: the SSL request, the
// SCRAM-SHA-256 exchange against password, and the one simple query of the round trip.
type fakePostgres struct {
	tls         *tls.Config // nil refuses TLS
	user        string
	password    string
	database    string
	owner       string // the owner of database; user when empty
	sessionUser string // what current_user reads; user when empty
	sessionDB   string // what current_database reads; database when empty
	readBack    string // the value read back; the one written when empty
	addr        string

	authenticated atomic.Int32
	queries       atomic.Int32
}

var (
	scramClientFirstBare = regexp.MustCompile(`^n=[^,]*,r=([^,]+)$`)
	probeInsert          = regexp.MustCompile(`INSERT INTO capability_probe VALUES \('([0-9a-f]+)'\)`)
)

func startFakePostgres(t *testing.T, f *fakePostgres) *fakePostgres {
	t.Helper()
	if f.user == "" {
		f.user, f.database, f.password = "app_owner", "app_db", testSecret
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.addr = ln.Addr().String()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				f.serve(c)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return f
}

func (f *fakePostgres) serve(raw net.Conn) {
	conn := raw
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	be := pgproto3.NewBackend(conn, conn)
	msg, err := be.ReceiveStartupMessage()
	if err != nil {
		return
	}
	if _, ok := msg.(*pgproto3.SSLRequest); ok {
		if f.tls == nil {
			_, _ = conn.Write([]byte{'N'})
			return
		}
		if _, err := conn.Write([]byte{'S'}); err != nil {
			return
		}
		tc := tls.Server(raw, f.tls)
		if err := tc.Handshake(); err != nil {
			return
		}
		conn = tc
		be = pgproto3.NewBackend(tc, tc)
		if msg, err = be.ReceiveStartupMessage(); err != nil {
			return
		}
	} else {
		// The probe never connects without TLS.
		return
	}
	sm, ok := msg.(*pgproto3.StartupMessage)
	if !ok || !f.scram(be, sm) {
		return
	}
	f.authenticated.Add(1)
	be.Send(&pgproto3.ParameterStatus{Name: "server_version", Value: "17.0"})
	be.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	be.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if be.Flush() != nil {
		return
	}
	for {
		m, err := be.Receive()
		if err != nil {
			return
		}
		q, ok := m.(*pgproto3.Query)
		if !ok {
			return
		}
		f.queries.Add(1)
		f.answer(be, q.String)
		if be.Flush() != nil {
			return
		}
	}
}

func (f *fakePostgres) fatal(be *pgproto3.Backend, code, message string) bool {
	be.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: code, Message: message})
	_ = be.Flush()
	return false
}

// scram runs the SCRAM-SHA-256 exchange of RFC 5802 as the server and says whether the client
// proved the password.
func (f *fakePostgres) scram(be *pgproto3.Backend, sm *pgproto3.StartupMessage) bool {
	b64 := base64.StdEncoding.EncodeToString
	be.Send(&pgproto3.AuthenticationSASL{AuthMechanisms: []string{"SCRAM-SHA-256"}})
	if be.Flush() != nil || be.SetAuthType(pgproto3.AuthTypeSASL) != nil {
		return false
	}
	m, err := be.Receive()
	if err != nil {
		return false
	}
	first, ok := m.(*pgproto3.SASLInitialResponse)
	if !ok || first.AuthMechanism != "SCRAM-SHA-256" {
		return f.fatal(be, "28000", "want SCRAM-SHA-256")
	}
	parts := strings.SplitN(string(first.Data), ",", 3)
	if len(parts) != 3 {
		return f.fatal(be, "08P01", "malformed client-first-message")
	}
	gs2, bare := parts[0]+","+parts[1]+",", parts[2]
	mm := scramClientFirstBare.FindStringSubmatch(bare)
	if mm == nil {
		return f.fatal(be, "08P01", "malformed client-first-message")
	}
	nonce := mm[1] + "fakeserver"
	salt := []byte("fake-postgres-salt")
	serverFirst := fmt.Sprintf("r=%s,s=%s,i=%d", nonce, b64(salt), scramIterations)
	be.Send(&pgproto3.AuthenticationSASLContinue{Data: []byte(serverFirst)})
	if be.Flush() != nil || be.SetAuthType(pgproto3.AuthTypeSASLContinue) != nil {
		return false
	}
	if m, err = be.Receive(); err != nil {
		return false
	}
	final, ok := m.(*pgproto3.SASLResponse)
	if !ok {
		return false
	}
	i := strings.LastIndex(string(final.Data), ",p=")
	if i < 0 {
		return f.fatal(be, "08P01", "malformed client-final-message")
	}
	withoutProof := string(final.Data[:i])
	if withoutProof != "c="+b64([]byte(gs2))+",r="+nonce {
		return f.fatal(be, "08P01", "client-final-message does not answer the server-first-message")
	}
	proof, err := base64.StdEncoding.DecodeString(string(final.Data[i+3:]))
	if err != nil {
		return f.fatal(be, "08P01", "malformed proof")
	}
	authMessage := bare + "," + serverFirst + "," + withoutProof
	keys, err := scramDerive(f.password, salt, scramIterations)
	if err != nil || sm.Parameters["user"] != f.user || !scramProofHolds(keys, authMessage, proof) {
		return f.fatal(be, "28P01", fmt.Sprintf("password authentication failed for user %q", sm.Parameters["user"]))
	}
	if sm.Parameters["database"] != f.database {
		return f.fatal(be, "3D000", fmt.Sprintf("database %q does not exist", sm.Parameters["database"]))
	}
	be.Send(&pgproto3.AuthenticationSASLFinal{Data: []byte("v=" + b64(scramHMAC(keys.server, authMessage)))})
	be.Send(&pgproto3.AuthenticationOk{})
	return true
}

func (f *fakePostgres) answer(be *pgproto3.Backend, query string) {
	m := probeInsert.FindStringSubmatch(query)
	if m == nil || !strings.HasPrefix(query, "CREATE TEMP TABLE capability_probe (v text); ") {
		be.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "42601", Message: "the fake server knows one query"})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		return
	}
	pick := func(v, fallback string) string {
		if v == "" {
			return fallback
		}
		return v
	}
	text := func(name string) pgproto3.FieldDescription {
		return pgproto3.FieldDescription{Name: []byte(name), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1}
	}
	be.Send(&pgproto3.CommandComplete{CommandTag: []byte("CREATE TABLE")})
	be.Send(&pgproto3.CommandComplete{CommandTag: []byte("INSERT 0 1")})
	be.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{text("v"), text("current_user"), text("current_database"), text("pg_get_userbyid")}})
	be.Send(&pgproto3.DataRow{Values: [][]byte{
		[]byte(pick(f.readBack, m[1])),
		[]byte(pick(f.sessionUser, f.user)),
		[]byte(pick(f.sessionDB, f.database)),
		[]byte(pick(f.owner, f.user)),
	}})
	be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
}

// postgresBindingFor is a binding of contract postgres v1 to the fake server. Without a CA the key
// ca.crt is empty, as the producer writes it.
func postgresBindingFor(t *testing.T, f *fakePostgres, sslmode string, ca []byte) map[string]string {
	t.Helper()
	host, port, err := net.SplitHostPort(f.addr)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{
		"type":     "postgresql",
		"provider": "cnpg",
		"host":     host,
		"port":     port,
		"database": f.database,
		"username": f.user,
		"password": testSecret,
		"sslmode":  sslmode,
		"ca.crt":   string(ca),
	}
	return m
}

func TestPostgresV1PassesOverTLSWithTheBoundRole(t *testing.T) {
	ca := newTestCA(t)
	cases := []struct {
		sslmode string
		ca      []byte
	}{
		{"verify-full", ca.pem},
		{"verify-ca", ca.pem},
		{"require", ca.pem},
		{"require", nil},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s ca=%t", tc.sslmode, tc.ca != nil), func(t *testing.T) {
			f := startFakePostgres(t, &fakePostgres{tls: ca.serverTLS(t)})
			code, out := runProbe(t, "--probe", "postgres-v1", "--binding-dir", writeBinding(t, postgresBindingFor(t, f, tc.sslmode, tc.ca)))
			want := fmt.Sprintf("PROBE pass postgres-v1 connected to %s/app_db as app_owner over TLS (sslmode %s), wrote and read back a row, the role owns the database\n", f.addr, tc.sslmode)
			if code != 0 || out != want {
				t.Fatalf("exit %d, output %q, want %q", code, out, want)
			}
			if f.authenticated.Load() != 1 || f.queries.Load() != 1 {
				t.Errorf("the server saw %d authentications and %d queries, want 1 and 1", f.authenticated.Load(), f.queries.Load())
			}
		})
	}
}

func TestPostgresV1FailsWhenTheServiceIsNotTheBoundOne(t *testing.T) {
	ca, other := newTestCA(t), newTestCA(t)
	cases := []struct {
		name    string
		server  *fakePostgres
		sslmode string
		ca      []byte
		want    string
	}{
		{"server certificate from another CA, verify-full", &fakePostgres{}, "verify-full", other.pem, "certificate signed by unknown authority"},
		{"server certificate from another CA, verify-ca", &fakePostgres{}, "verify-ca", other.pem, "certificate"},
		{"server certificate from another CA, require with ca.crt", &fakePostgres{}, "require", other.pem, "certificate"},
		{"server refuses TLS", &fakePostgres{}, "require", nil, "refused TLS"},
		{"wrong password", &fakePostgres{user: "app_owner", database: "app_db", password: "another-password"}, "verify-full", ca.pem, "28P01"},
		{"another value read back", &fakePostgres{readBack: "0000000000000000"}, "verify-full", ca.pem, `round trip: read back "0000000000000000"`},
		{"session runs as another role", &fakePostgres{sessionUser: "postgres"}, "verify-full", ca.pem, `the session runs as role "postgres", the binding names "app_owner"`},
		{"session in another database", &fakePostgres{sessionDB: "postgres"}, "verify-full", ca.pem, `the session is in database "postgres", the binding names "app_db"`},
		{"database owned by another role", &fakePostgres{owner: "postgres"}, "verify-full", ca.pem, `database app_db is owned by "postgres", not by the bound role "app_owner"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name != "server refuses TLS" {
				tc.server.tls = ca.serverTLS(t)
			}
			f := startFakePostgres(t, tc.server)
			code, out := runProbe(t, "--probe", "postgres-v1", "--binding-dir", writeBinding(t, postgresBindingFor(t, f, tc.sslmode, tc.ca)))
			if code != 1 || !strings.HasPrefix(out, "PROBE fail postgres-v1 ") || !strings.Contains(out, tc.want) {
				t.Fatalf("exit %d, output %q, want a failure naming %q", code, out, tc.want)
			}
			if strings.Contains(out, testSecret) || strings.Count(out, "\n") != 1 {
				t.Errorf("output %q names the password or is not one line", out)
			}
		})
	}
}

func TestPostgresV1FailsWhenNothingListens(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakePostgres{user: "app_owner", database: "app_db", addr: ln.Addr().String()}
	_ = ln.Close()
	code, out := runProbe(t, "--probe", "postgres-v1", "--binding-dir", writeBinding(t, postgresBindingFor(t, f, "require", nil)))
	if code != 1 || !strings.HasPrefix(out, "PROBE fail postgres-v1 connect: ") || strings.Contains(out, testSecret) {
		t.Fatalf("exit %d, output %q", code, out)
	}
}

func TestPostgresV1KeysOnlyCallsNoService(t *testing.T) {
	for _, host := range []string{"app-rw.org-a.svc.cluster.local", "10.0.0.7", "::1"} {
		keys := postgresBindingFor(t, &fakePostgres{user: "app_owner", database: "app_db", addr: net.JoinHostPort(host, "5432")}, "require", nil)
		code, out := runProbe(t, "--probe", "postgres-v1", "--binding-dir", writeBinding(t, keys), "--keys-only")
		want := fmt.Sprintf("PROBE pass postgres-v1 keys of %s:5432/app_db are well formed\n", host)
		if code != 0 || out != want {
			t.Errorf("host %s: exit %d, output %q, want %q", host, code, out, want)
		}
	}
}

func TestPostgresV1RefusesAMalformedBinding(t *testing.T) {
	ca := newTestCA(t)
	cases := []struct {
		name string
		edit func(map[string]string)
		want string
	}{
		{"type missing", func(m map[string]string) { delete(m, "type") }, "key type missing"},
		{"provider missing", func(m map[string]string) { delete(m, "provider") }, "key provider missing"},
		{"host missing", func(m map[string]string) { delete(m, "host") }, "key host missing"},
		{"password missing", func(m map[string]string) { delete(m, "password") }, "key password missing"},
		{"password empty", func(m map[string]string) { m["password"] = " \n" }, "key password empty"},
		{"sslmode missing", func(m map[string]string) { delete(m, "sslmode") }, "key sslmode missing"},
		{"type of another contract", func(m map[string]string) { m["type"] = "s3" }, `key type is "s3", want postgresql`},
		{"host with a space", func(m map[string]string) { m["host"] = "app rw" }, `key host "app rw" is not a host name or an IP address`},
		{"host with a scheme", func(m map[string]string) { m["host"] = "postgres://app-rw" }, `key host "postgres://app-rw" is not a host name`},
		{"port 0", func(m map[string]string) { m["port"] = "0" }, `key port "0" is not a TCP port`},
		{"port 65536", func(m map[string]string) { m["port"] = "65536" }, `key port "65536" is not a TCP port`},
		{"port with a leading zero", func(m map[string]string) { m["port"] = "05432" }, `key port "05432" is not a TCP port`},
		{"port not a number", func(m map[string]string) { m["port"] = "pg" }, `key port "pg" is not a TCP port`},
		{"database starting with a digit", func(m map[string]string) { m["database"] = "1db" }, `key database "1db" is not a database name`},
		{"database with a quote", func(m map[string]string) { m["database"] = `db";x` }, `is not a database name`},
		{"username with a space", func(m map[string]string) { m["username"] = "app owner" }, `key username "app owner" is not a role name`},
		{"sslmode disable", func(m map[string]string) { m["sslmode"] = "disable" }, `key sslmode is "disable", want require, verify-ca or verify-full`},
		{"sslmode prefer", func(m map[string]string) { m["sslmode"] = "prefer" }, `key sslmode is "prefer", want`},
		{"verify-full without ca.crt", func(m map[string]string) { m["sslmode"] = "verify-full"; delete(m, "ca.crt") }, "key ca.crt missing"},
		{"verify-ca with an empty ca.crt", func(m map[string]string) { m["sslmode"] = "verify-ca"; m["ca.crt"] = "" }, "key sslmode is verify-ca and key ca.crt is missing or empty"},
		{"ca.crt not PEM", func(m map[string]string) { m["ca.crt"] = "not a certificate" }, "key ca.crt holds no PEM certificate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keys := postgresBindingFor(t, &fakePostgres{user: "app_owner", database: "app_db", addr: "127.0.0.1:5432"}, "require", ca.pem)
			tc.edit(keys)
			code, out := runProbe(t, "--probe", "postgres-v1", "--binding-dir", writeBinding(t, keys))
			if code != 1 || !strings.HasPrefix(out, "PROBE fail postgres-v1 ") || !strings.Contains(out, tc.want) {
				t.Fatalf("exit %d, output %q, want a failure naming %q", code, out, tc.want)
			}
			if strings.Contains(out, testSecret) {
				t.Errorf("output %q names the password", out)
			}
		})
	}
}

func TestRedactRemovesThePasswordInEveryForm(t *testing.T) {
	const word = "p@ss w/rd:%"
	// The password plain, query-escaped, path-escaped and escaped as the password of a URL.
	msg := "a p@ss w/rd:% b p%40ss+w%2Frd%3A%25 c p@ss%20w%2Frd:%25 d p%40ss%20w%2Frd%3A%25 e"
	if got, want := redact(msg, word), "a <redacted> b <redacted> c <redacted> d <redacted> e"; got != want {
		t.Errorf("redact gave %q, want %q", got, want)
	}
	if redact("nothing", "") != "nothing" {
		t.Error("an empty secret changed the message")
	}
}

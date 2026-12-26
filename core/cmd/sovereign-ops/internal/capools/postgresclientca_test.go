package capools

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"maps"
	"math/big"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const clientCAPath = "secret/openova/apps/ate-system/substrate-postgres-client-ca"

func runClientCA(b *roleBao, bundleFile string, wait time.Duration) (string, error) {
	b.t.Helper()
	srv := httptest.NewServer(b)
	defer srv.Close()
	jwt := filepath.Join(b.t.TempDir(), "jwt")
	if err := os.WriteFile(jwt, []byte("the-jwt"), 0o600); err != nil {
		b.t.Fatal(err)
	}
	c := clientCAConfig{addr: srv.URL, role: "secrets-birth", jwtFile: jwt,
		namespace: "ate-system", name: "substrate-postgres-client-ca", bundleFile: bundleFile}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	var log bytes.Buffer
	ev, err := untilDone(ctx, time.Millisecond, &log, func() ([]string, error) { return clientCAAttempt(ctx, c, srv.Client()) })
	return log.String() + strings.Join(ev, "\n"), err
}

// poolRoot is an authority as the certificate controller keeps one: Ed25519.
func poolRoot(t *testing.T, isCA bool) (*x509.Certificate, ed25519.PrivateKey, []byte) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute),
		NotAfter: time.Now().Add(time.Hour), IsCA: isCA, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func writeBundle(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bundle.pem")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// clientLeaf is a client certificate for the user, signed by the authority.
func clientLeaf(t *testing.T, user string, ca *x509.Certificate, caKey any) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(2),
		Subject: pkix.Name{CommonName: user}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, ca, key.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

// The operator reads ca.crt and ca.key as one pair; the database accepts what
// either authority signed.
func TestPostgresClientCAHoldsItsOwnAuthorityAndTheRootsOfThePool(t *testing.T) {
	root, rootKey, bundle := poolRoot(t, true)
	b := &roleBao{t: t, docs: map[string]map[string]string{}}
	file := writeBundle(t, bundle)
	out, err := runClientCA(b, file, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	doc := b.docs[clientCAPath]
	if len(b.docs) != 1 || len(doc) != 2 {
		t.Fatalf("the documents are not the one entry with two keys: %d, %d", len(b.docs), len(doc))
	}
	if strings.Contains(out, "PRIVATE KEY") || strings.Contains(out, doc["ca.key"]) {
		t.Error("the key is in the output")
	}
	if !strings.HasPrefix(doc["ca.key"], "-----BEGIN EC PRIVATE KEY-----") {
		t.Error("ca.key is not in the form the database operator reads")
	}
	pair, err := tls.X509KeyPair([]byte(doc["ca.crt"]), []byte(doc["ca.key"]))
	if err != nil {
		t.Fatalf("not a pair: %v", err)
	}
	if len(pair.Certificate) != 2 || !bytes.Equal(pair.Certificate[1], root.Raw) {
		t.Fatalf("ca.crt holds %d certificates, want its own and then the root", len(pair.Certificate))
	}
	// The database operator reads its authority with this same parser, which
	// refuses a certificate that carries one extension twice.
	own, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatalf("the operator cannot read its authority: %v", err)
	}
	if !own.BasicConstraintsValid || !own.IsCA || own.KeyUsage&x509.KeyUsageCertSign == 0 {
		t.Errorf("not an authority that may sign: basic constraints %v, CA %v, key usage %b", own.BasicConstraintsValid, own.IsCA, own.KeyUsage)
	}
	trusted := x509.NewCertPool()
	trusted.AppendCertsFromPEM([]byte(doc["ca.crt"]))
	opts := x509.VerifyOptions{Roots: trusted, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	if _, err := clientLeaf(t, "substrate_readwrite_user", root, rootKey).Verify(opts); err != nil {
		t.Errorf("a client certificate of the pool: %v", err)
	}
	if _, err := clientLeaf(t, "streaming_replica", own, pair.PrivateKey).Verify(opts); err != nil {
		t.Errorf("a replication certificate of the operator: %v", err)
	}
	other, otherKey, _ := poolRoot(t, true)
	if _, err := clientLeaf(t, "substrate_readwrite_user", other, otherKey).Verify(opts); err == nil {
		t.Error("a client certificate of another authority is accepted")
	}

	before := maps.Clone(doc)
	if _, err := runClientCA(b, file, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(before, b.docs[clientCAPath]) {
		t.Error("the second run changed the entry")
	}
}

func TestPostgresClientCARefusesABundleItCannotUse(t *testing.T) {
	_, key, bundle := poolRoot(t, true)
	_, _, leaf := poolRoot(t, false)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	secret := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	for name, tc := range map[string]struct {
		data []byte
		want string
	}{
		"empty":        {nil, "holds no certificate yet"},
		"a key":        {append(bytes.Clone(bundle), secret...), "not a certificate"},
		"text":         {[]byte("hello"), "not a certificate"},
		"no authority": {leaf, "is not an authority"},
	} {
		b := &roleBao{t: t, docs: map[string]map[string]string{}}
		out, err := runClientCA(b, writeBundle(t, tc.data), 100*time.Millisecond)
		if err == nil || !strings.Contains(out+err.Error(), tc.want) || len(b.docs) != 0 {
			t.Errorf("%s: error %v, output %q, %d documents", name, err, out, len(b.docs))
		}
		saysWhatIsMissing(t, name, out)
	}
	b := &roleBao{t: t, docs: map[string]map[string]string{}}
	out, err := runClientCA(b, filepath.Join(t.TempDir(), "absent.pem"), 100*time.Millisecond)
	if err == nil || len(b.docs) != 0 {
		t.Errorf("no file: error %v, %d documents", err, len(b.docs))
	}
	saysWhatIsMissing(t, "no file", out)
}

// saysWhatIsMissing: the store answered, so the line that a person reads while
// the Job waits names the trust bundle and not the store.
func saysWhatIsMissing(t *testing.T, name, out string) {
	t.Helper()
	line, _, _ := strings.Cut(out, "\n")
	if !strings.Contains(line, "the trust bundle of the authority pool") || strings.Contains(line, "waiting for OpenBao") {
		t.Errorf("%s: the Job says %q while it waits for the trust bundle", name, line)
	}
}

func TestPostgresClientCAConfig(t *testing.T) {
	good := map[string]string{"BAO_ADDR": "https://bao.example:8200/", "BAO_ROLE": "secrets-birth", "JWT_FILE": "/t",
		"NAMESPACE": "ate-system", "ENTRY_NAME": "substrate-postgres-client-ca", "TRUST_BUNDLE_FILE": "/b"}
	c, err := clientCAConfigFrom(nil, func(k string) string { return good[k] })
	if err != nil || c.addr != "https://bao.example:8200" {
		t.Fatalf("%+v, %v", c, err)
	}
	if _, err := clientCAConfigFrom([]string{"x"}, func(k string) string { return good[k] }); err == nil {
		t.Error("an argument is accepted")
	}
	for k := range good {
		if _, err := clientCAConfigFrom(nil, func(q string) string {
			if q == k {
				return ""
			}
			return good[q]
		}); err == nil {
			t.Errorf("runs without %s", k)
		}
	}
	if _, err := clientCAConfigFrom(nil, func(q string) string {
		if q == "ENTRY_NAME" {
			return "../x"
		}
		return good[q]
	}); err == nil {
		t.Error("a path is accepted as a name")
	}
}

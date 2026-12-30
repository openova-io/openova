package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestMigrationDialsTheListenerOfTheStage runs the whole migration at each stage of the kit:
// the fake server serves one port only, plain or TLS, and the forward refuses any other port,
// so the run ends only when the migration dials what the kit's clients dial at that stage.
func TestMigrationDialsTheListenerOfTheStage(t *testing.T) {
	cases := []struct {
		stage  string
		served int
		tls    bool
	}{
		// The ports of the chart's listeners (platform/openbao/chart/values.yaml), written out
		// so a changed constant in listener.go fails here.
		{stage: "both-clients-plain", served: 8200},
		{stage: "both-clients-tls", served: 8202, tls: true},
		{stage: "tls", served: 8202, tls: true},
		{stage: "", served: 8202, tls: true},
	}
	for _, c := range cases {
		t.Run("stage="+c.stage, func(t *testing.T) {
			w := newWorld(t)
			w.stage = c.stage
			if !c.tls {
				w.srv.Close()
				w.srv = httptest.NewServer(http.HandlerFunc(w.serveBao))
				t.Cleanup(w.srv.Close)
				w.served = 8200
			}
			if code := w.runToEnd(fullRun...); code != 0 {
				t.Fatalf("stage %q: exit %d:\n%s", c.stage, code, w.logs.String())
			}
			if len(w.ports) == 0 {
				t.Fatalf("stage %q: the migration never reached the store", c.stage)
			}
			for _, p := range w.ports {
				if p != c.served {
					t.Fatalf("stage %q: forwarded port %d, the kit's clients dial %d", c.stage, p, c.served)
				}
			}
		})
	}
}

// TestMigrationChecksTheListenerCA proves the TLS client trusts the listener CA and nothing
// else: a CA that did not sign the server, or none, stops the run before any request.
func TestMigrationChecksTheListenerCA(t *testing.T) {
	cases := []struct{ name, ca, want string }{
		{name: "another CA", ca: otherCA(t), want: "x509"},
		{name: "no CA", ca: "", want: "holds no listener CA certificate"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			w.ca = c.ca
			if code := w.runToEnd(fullRun...); code == 0 || !strings.Contains(w.logs.String(), c.want) {
				t.Fatalf("%s: exit %d, want a stop naming %q:\n%s", c.name, code, c.want, w.logs.String())
			}
		})
	}
}

// otherCA is a self-signed certificate for 127.0.0.1 that did not sign the test server.
func otherCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "other"},
		NotBefore: time.Unix(0, 0), NotAfter: time.Unix(4102444800, 0), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

package store

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testCA is one self-signed certificate in PEM.
func testCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// bindingDir writes a binding folder of the keys of base, changed by change; a value of "-" drops
// the key.
func bindingDir(t *testing.T, change map[string]string) string {
	t.Helper()
	keys := map[string]string{"type": "postgresql\n", "provider": "cnpg", "host": "pg-rw.acme.svc", "port": "5432",
		"database": "fingate", "username": "fingate", "password": "p@ss w/rd:1", "sslmode": "require"}
	for k, v := range change {
		keys[k] = v
	}
	dir := t.TempDir()
	for k, v := range keys {
		if v == "-" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestConnString(t *testing.T) {
	ca := testCA(t)
	for name, tc := range map[string]struct {
		change map[string]string
		want   string // the address; {dir} is the folder
	}{
		"the six keys and sslmode require": {nil,
			"postgres://fingate:p%40ss%20w%2Frd%3A1@pg-rw.acme.svc:5432/fingate?application_name=fingate-api&sslmode=require"},
		"verify-full with a ca.crt names the file": {map[string]string{"sslmode": "verify-full", "ca.crt": ca},
			"postgres://fingate:p%40ss%20w%2Frd%3A1@pg-rw.acme.svc:5432/fingate?application_name=fingate-api&sslmode=verify-full&sslrootcert={dir}%2Fca.crt"},
		"require with a ca.crt verifies the chain too": {map[string]string{"ca.crt": ca},
			"postgres://fingate:p%40ss%20w%2Frd%3A1@pg-rw.acme.svc:5432/fingate?application_name=fingate-api&sslmode=require&sslrootcert={dir}%2Fca.crt"},
		"an IPv6 host is bracketed": {map[string]string{"host": "fd00::5"},
			"postgres://fingate:p%40ss%20w%2Frd%3A1@[fd00::5]:5432/fingate?application_name=fingate-api&sslmode=require"},
		"an empty ca.crt is no ca": {map[string]string{"ca.crt": "\n"},
			"postgres://fingate:p%40ss%20w%2Frd%3A1@pg-rw.acme.svc:5432/fingate?application_name=fingate-api&sslmode=require"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := bindingDir(t, tc.change)
			got, err := ConnString(dir, "fingate-api")
			if err != nil {
				t.Fatalf("ConnString: %v", err)
			}
			want := strings.ReplaceAll(tc.want, "{dir}", strings.ReplaceAll(dir, "/", "%2F"))
			if got != want {
				t.Fatalf("address\n got %s\nwant %s", got, want)
			}
		})
	}
}

func TestConnStringRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change map[string]string
		want   string
	}{
		"no type":                  {map[string]string{"type": "-"}, "no readable key type"},
		"no provider":              {map[string]string{"provider": "-"}, "no readable key provider"},
		"no host":                  {map[string]string{"host": "-"}, "no readable key host"},
		"no port":                  {map[string]string{"port": "-"}, "no readable key port"},
		"no database":              {map[string]string{"database": "-"}, "no readable key database"},
		"no username":              {map[string]string{"username": "-"}, "no readable key username"},
		"no password":              {map[string]string{"password": "-"}, "no readable key password"},
		"no sslmode":               {map[string]string{"sslmode": "-"}, "no readable key sslmode"},
		"an empty password":        {map[string]string{"password": " \n"}, "key password of the database binding is empty"},
		"an empty host":            {map[string]string{"host": ""}, "key host of the database binding is empty"},
		"another type":             {map[string]string{"type": "mysql"}, `key type is "mysql", want postgresql`},
		"a host with a path":       {map[string]string{"host": "pg/rw"}, `key host "pg/rw" is not a host name`},
		"port zero":                {map[string]string{"port": "0"}, `key port "0" is not a TCP port`},
		"port above 65535":         {map[string]string{"port": "65536"}, `key port "65536" is not a TCP port`},
		"a port with a zero ahead": {map[string]string{"port": "05432"}, `key port "05432" is not a TCP port`},
		"a database with a quote":  {map[string]string{"database": `co"rtex`}, `key database "co\"rtex" is not a database name`},
		"a role with a space":      {map[string]string{"username": "cor tex"}, `key username "cor tex" is not a role name`},
		"sslmode disable":          {map[string]string{"sslmode": "disable"}, `key sslmode is "disable", want require`},
		"verify-ca without ca.crt": {map[string]string{"sslmode": "verify-ca"}, "key sslmode is verify-ca and key ca.crt is missing or empty"},
		"a ca.crt that is no PEM":  {map[string]string{"ca.crt": "not a certificate"}, "key ca.crt holds no PEM certificate"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ConnString(bindingDir(t, tc.change), "fingate-api")
			if err == nil {
				t.Fatalf("ConnString gave %q, want an error with %q", got, tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q, want it to hold %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "p@ss") {
				t.Fatalf("error %q names the password", err)
			}
		})
	}
	if _, err := ConnString(filepath.Join(t.TempDir(), "absent"), "fingate-api"); err == nil ||
		!strings.Contains(err.Error(), "no readable key type") {
		t.Fatalf("a missing folder gave %v, want no readable key type", err)
	}
}

// TestAddress: the address comes from exactly one source; the file's address is trimmed, the
// binding's is ConnString's, and an empty or absent file is an error.
func TestAddress(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "db")
	if err := os.WriteFile(file, []byte(" postgres://x.invalid/db\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binding := bindingDir(t, nil)
	want, err := ConnString(binding, "fingate-api")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Address(file, "", "fingate-api"); err != nil || got != "postgres://x.invalid/db" {
		t.Fatalf("the file gave %q, %v", got, err)
	}
	if got, err := Address("", binding, "fingate-api"); err != nil || got != want {
		t.Fatalf("the binding gave %q, %v; want %q", got, err, want)
	}
	for _, tc := range []struct{ name, file, dir, want string }{
		{"neither", "", "", "exactly one of"},
		{"both", file, binding, "exactly one of"},
		{"empty file", empty, "", "--database-url-file " + empty + " is empty"},
		{"absent file", filepath.Join(dir, "absent"), "", "no such file"},
		{"bad binding", "", filepath.Join(dir, "absent"), "no readable key type"},
	} {
		if _, err := Address(tc.file, tc.dir, "fingate-api"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s gave %v, want %q", tc.name, err, tc.want)
		}
	}
}

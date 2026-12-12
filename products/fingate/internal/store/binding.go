package store

import (
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// bindingKeys are the keys of contract v1 of platform/_capabilities/postgres.yaml; ca.crt is the
// only optional one.
var bindingKeys = []struct {
	name     string
	required bool
}{
	{"type", true}, {"provider", true}, {"host", true}, {"port", true}, {"database", true},
	{"username", true}, {"password", true}, {"sslmode", true}, {"ca.crt", false},
}

var (
	// pgName is a database or role name usable without quoting rules of its own.
	pgName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_$-]{0,62}$`)
	// hostName is a DNS name; an IP address is checked apart.
	hostName = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([-A-Za-z0-9]{0,61}[A-Za-z0-9])?)*$`)
)

// ConnString reads the folder of a binding of contract postgres v1, one file per key as a secrets
// agent mounts it, and returns the connection address of the bound role, which owns the database
// Migrate and Open expect. The checks are those of the capability probe: the address is never
// built from a key that is not well formed. With a ca.crt file the address names it as
// sslrootcert, so the server's chain is verified. No error names the password's value.
func ConnString(dir, application string) (string, error) {
	v := map[string]string{}
	fsys := os.DirFS(dir)
	for _, k := range bindingKeys {
		raw, err := fs.ReadFile(fsys, k.name)
		switch {
		case errors.Is(err, fs.ErrNotExist) && !k.required:
			continue
		case err != nil:
			return "", fmt.Errorf("store: the database binding has no readable key %s", k.name)
		}
		v[k.name] = strings.TrimSpace(string(raw))
		if v[k.name] == "" && k.required {
			return "", fmt.Errorf("store: key %s of the database binding is empty", k.name)
		}
	}
	host, port := v["host"], v["port"]
	if v["type"] != "postgresql" {
		return "", fmt.Errorf("store: key type is %q, want postgresql", v["type"])
	}
	if net.ParseIP(host) == nil && (len(host) > 253 || !hostName.MatchString(host)) {
		return "", fmt.Errorf("store: key host %q is not a host name or an IP address", host)
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != port {
		return "", fmt.Errorf("store: key port %q is not a TCP port", port)
	}
	if !pgName.MatchString(v["database"]) {
		return "", fmt.Errorf("store: key database %q is not a database name", v["database"])
	}
	if !pgName.MatchString(v["username"]) {
		return "", fmt.Errorf("store: key username %q is not a role name", v["username"])
	}
	switch v["sslmode"] {
	case "require":
	case "verify-ca", "verify-full":
		if v["ca.crt"] == "" {
			return "", fmt.Errorf("store: key sslmode is %s and key ca.crt is missing or empty", v["sslmode"])
		}
	default:
		return "", fmt.Errorf("store: key sslmode is %q, want require, verify-ca or verify-full", v["sslmode"])
	}
	q := url.Values{}
	q.Set("sslmode", v["sslmode"])
	q.Set("application_name", application)
	if pem := v["ca.crt"]; pem != "" {
		if !x509.NewCertPool().AppendCertsFromPEM([]byte(pem)) {
			return "", errors.New("store: key ca.crt holds no PEM certificate")
		}
		q.Set("sslrootcert", filepath.Join(dir, "ca.crt"))
	}
	u := url.URL{Scheme: "postgres", User: url.UserPassword(v["username"], v["password"]),
		Host: net.JoinHostPort(host, port), Path: "/" + v["database"], RawQuery: q.Encode()}
	return u.String(), nil
}

// Address returns the connection address from exactly one of two sources, as the commands name
// them: urlFile (--database-url-file), a file that holds the address, or bindingDir
// (--database-dir), the folder of a binding of contract postgres v1 that ConnString reads with
// application as the connection's name. Both or neither is an error.
func Address(urlFile, bindingDir, application string) (string, error) {
	if (urlFile == "") == (bindingDir == "") {
		return "", errors.New("exactly one of --database-url-file and --database-dir is required")
	}
	if bindingDir != "" {
		return ConnString(bindingDir, application)
	}
	raw, err := os.ReadFile(filepath.Clean(urlFile))
	if err != nil {
		return "", err
	}
	addr := strings.TrimSpace(string(raw))
	if addr == "" {
		return "", fmt.Errorf("--database-url-file %s is empty", urlFile)
	}
	return addr, nil
}

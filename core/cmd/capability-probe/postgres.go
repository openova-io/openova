package main

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// postgresV1Keys are the keys of contract v1 of platform/_capabilities/postgres.yaml.
var postgresV1Keys = []bindingKey{
	{"type", true},
	{"provider", true},
	{"host", true},
	{"port", true},
	{"database", true},
	{"username", true},
	{"password", true},
	{"sslmode", true},
	{"ca.crt", false},
}

var (
	// pgName is a database or role name a consumer can use without quoting rules of its own.
	pgName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_$-]{0,62}$`)
	// hostName is a DNS name; an IP address is checked apart.
	hostName = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([-A-Za-z0-9]{0,61}[A-Za-z0-9])?)*$`)
)

// postgresConnectTimeout bounds the connection and the round trip of one probe.
const postgresConnectTimeout = 30 * time.Second

// postgresBinding is a checked binding of contract postgres v1.
type postgresBinding struct {
	host     string
	port     string
	database string
	username string
	password string
	sslmode  string
	hasCA    bool
}

// checkPostgres checks that every key is well formed. It never names the password's value.
func checkPostgres(v map[string]string) (postgresBinding, error) {
	b := postgresBinding{host: v["host"], port: v["port"], database: v["database"], username: v["username"], password: v["password"], sslmode: v["sslmode"]}
	if v["type"] != "postgresql" {
		return b, fmt.Errorf("key type is %q, want postgresql", v["type"])
	}
	if net.ParseIP(b.host) == nil && (len(b.host) > 253 || !hostName.MatchString(b.host)) {
		return b, fmt.Errorf("key host %q is not a host name or an IP address", b.host)
	}
	if p, err := strconv.Atoi(b.port); err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != b.port {
		return b, fmt.Errorf("key port %q is not a TCP port", b.port)
	}
	if !pgName.MatchString(b.database) {
		return b, fmt.Errorf("key database %q is not a database name", b.database)
	}
	if !pgName.MatchString(b.username) {
		return b, fmt.Errorf("key username %q is not a role name", b.username)
	}
	switch b.sslmode {
	case "require":
	case "verify-ca", "verify-full":
		if v["ca.crt"] == "" {
			return b, fmt.Errorf("key sslmode is %s and key ca.crt is missing or empty", b.sslmode)
		}
	default:
		return b, fmt.Errorf("key sslmode is %q, want require, verify-ca or verify-full", b.sslmode)
	}
	if pem := v["ca.crt"]; pem != "" {
		if !x509.NewCertPool().AppendCertsFromPEM([]byte(pem)) {
			return b, fmt.Errorf("key ca.crt holds no PEM certificate")
		}
		b.hasCA = true
	}
	return b, nil
}

// postgresV1 is the probe of contract postgres v1: connect over TLS as the bound role to the
// bound database, write a row to a temporary table and read it back, and check the session's role,
// its database and that the role owns that database.
func postgresV1(ctx context.Context, dir string, keysOnly bool) (string, error) {
	v, err := readBinding(dir, postgresV1Keys)
	if err != nil {
		return "", err
	}
	b, err := checkPostgres(v)
	if err != nil {
		return "", err
	}
	if keysOnly {
		return fmt.Sprintf("keys of %s:%s/%s are well formed", b.host, b.port, b.database), nil
	}
	if err := postgresRoundTrip(ctx, b, filepath.Join(dir, "ca.crt")); err != nil {
		return "", fmt.Errorf("%s", redact(err.Error(), b.password))
	}
	return fmt.Sprintf("connected to %s:%s/%s as %s over TLS (sslmode %s), wrote and read back a row, the role owns the database",
		b.host, b.port, b.database, b.username, b.sslmode), nil
}

// postgresConnString is the connection string of a binding. sslrootcert names the binding's
// ca.crt file when the binding has one; with it, sslmode require verifies the server's chain as
// verify-ca does (libpq and pgx alike).
func postgresConnString(b postgresBinding, caFile string) string {
	q := url.Values{}
	q.Set("sslmode", b.sslmode)
	q.Set("application_name", "capability-probe")
	if b.hasCA {
		q.Set("sslrootcert", caFile)
	}
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(b.username, b.password),
		Host:     net.JoinHostPort(b.host, b.port),
		Path:     "/" + b.database,
		RawQuery: q.Encode(),
	}
	return u.String()
}

func postgresRoundTrip(ctx context.Context, b postgresBinding, caFile string) error {
	cfg, err := pgconn.ParseConfig(postgresConnString(b, caFile))
	if err != nil {
		return fmt.Errorf("binding does not make a connection: %v", err)
	}
	cctx, cancel := context.WithTimeout(ctx, postgresConnectTimeout)
	defer cancel()
	conn, err := pgconn.ConnectConfig(cctx, cfg)
	if err != nil {
		return fmt.Errorf("connect: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if conn.Conn() == nil {
		return fmt.Errorf("connect: no connection")
	}
	marker := make([]byte, 8)
	if _, err := rand.Read(marker); err != nil {
		return err
	}
	want := hex.EncodeToString(marker)
	results, err := conn.Exec(cctx, "CREATE TEMP TABLE capability_probe (v text); "+
		"INSERT INTO capability_probe VALUES ('"+want+"'); "+
		"SELECT v, current_user, current_database(), "+
		"(SELECT pg_catalog.pg_get_userbyid(d.datdba) FROM pg_catalog.pg_database d WHERE d.datname = current_database()) "+
		"FROM capability_probe").ReadAll()
	if err != nil {
		return fmt.Errorf("round trip: %v", err)
	}
	if len(results) == 0 {
		return fmt.Errorf("round trip: no result")
	}
	rows := results[len(results)-1].Rows
	if len(rows) != 1 || len(rows[0]) != 4 {
		return fmt.Errorf("round trip: read %d rows back, want 1 row of 4 columns", len(rows))
	}
	got := rows[0]
	switch {
	case string(got[0]) != want:
		return fmt.Errorf("round trip: read back %q, wrote %q", got[0], want)
	case string(got[1]) != b.username:
		return fmt.Errorf("the session runs as role %q, the binding names %q", got[1], b.username)
	case string(got[2]) != b.database:
		return fmt.Errorf("the session is in database %q, the binding names %q", got[2], b.database)
	case string(got[3]) != b.username:
		return fmt.Errorf("database %s is owned by %q, not by the bound role %q", b.database, got[3], b.username)
	}
	return nil
}

// redact removes a secret, plain and URL-escaped, from a message.
func redact(msg, secret string) string {
	if secret == "" {
		return msg
	}
	for _, s := range []string{secret, url.QueryEscape(secret), url.PathEscape(secret), url.UserPassword("x", secret).String()[2:]} {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "<redacted>")
		}
	}
	return msg
}

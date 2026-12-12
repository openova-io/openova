// Package dbproxy is the proxy of a session of kind database (ADR-0033,
// ACC-132). The container db-proxy, beside the tool container that runs psql,
// holds the session's dynamic PostgreSQL user, which the CSI driver mounts
// from OpenBao's database engine (core/controllers/access/internal/kinds/
// database.go, the objects db-username and db-password), and serves it to psql
// on the loopback address through PgBouncer. psql connects as the fixed user
// session without a password; the dynamic user and its password reach neither
// the tool container, nor an environment variable, nor a file with a name:
// PgBouncer reads its configuration from two files that are removed before it
// starts and that it opens through the descriptors it inherits.
package dbproxy

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// The contract with core/controllers/access/internal/kinds/database.go: the
// tool container's PGHOST, PGPORT and PGUSER, and the files of the mount.
const (
	// ListenAddr is the loopback address PgBouncer listens on.
	ListenAddr = "127.0.0.1"
	// ListenPort is PgBouncer's port (proxyPort of kinds/database.go).
	ListenPort = "6432"
	// ClientUser is the one user psql connects as (proxyUser).
	ClientUser = "session"
	// ServerPort is the port of the cluster's PostgreSQL service.
	ServerPort = "5432"
	// UsernameFile and PasswordFile are the files of the mount.
	UsernameFile = "db-username"
	PasswordFile = "db-password"
	// ToolPort is the loopback port the tool container's process (cmd/hold)
	// accepts on for as long as it runs. The agent holds one connection to it
	// and one to ListenPort: it reports ready once both accept, and it learns
	// that db-proxy or the tool ended when its connection closes.
	ToolPort = "6433"
)

// The descriptors PgBouncer inherits: the configuration and the users file.
const (
	configFD = 3
	usersFD  = 4
)

var (
	labelRE    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	databaseRE = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,49}$`)
	userRE     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,63}$`)
	passwordRE = regexp.MustCompile(`^[A-Za-z0-9._~+/=:@-]{1,128}$`)
)

// Target is the cluster's service and the database of the session.
type Target struct {
	Host     string
	Database string
}

// Credentials is the dynamic user the mount holds.
type Credentials struct {
	User     string
	Password string
}

// Validate refuses a host that is not a DNS name and a database name that is
// not the AccessTarget's (spec.database.database).
func (t Target) Validate() error {
	if !validHost(t.Host) {
		return errors.New("-host is not a DNS name of lower-case labels")
	}
	if !databaseRE.MatchString(t.Database) {
		return errors.New("-database is not a name of 1 to 50 lower-case letters, digits or '_' that opens on a letter or '_'")
	}
	return nil
}

func validHost(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !labelRE.MatchString(label) {
			return false
		}
	}
	return true
}

// Load reads the dynamic user from the mount dir. A value may end in one line
// feed. An error never carries a value.
func Load(dir string) (Credentials, error) {
	user, err := readValue(dir, UsernameFile)
	if err != nil {
		return Credentials{}, err
	}
	password, err := readValue(dir, PasswordFile)
	if err != nil {
		return Credentials{}, err
	}
	c := Credentials{User: user, Password: password}
	if err := c.Validate(); err != nil {
		return Credentials{}, err
	}
	return c, nil
}

// Validate refuses a user or a password that the configuration could not
// carry as one quoted value.
func (c Credentials) Validate() error {
	if !userRE.MatchString(c.User) {
		return fmt.Errorf("%s is not a user name of 1 to 63 letters, digits, '.', '_' or '-'", UsernameFile)
	}
	if !passwordRE.MatchString(c.Password) {
		return fmt.Errorf("%s is not a password of 1 to 128 letters, digits or characters of ._~+/=:@-", PasswordFile)
	}
	return nil
}

func readValue(dir, name string) (string, error) {
	b, err := os.ReadFile(filepath.Clean(filepath.Join(dir, name)))
	if err != nil {
		return "", fmt.Errorf("read %s of the mount: %w", name, err)
	}
	return strings.TrimSuffix(string(b), "\n"), nil
}

// Render writes PgBouncer's configuration and users file: one database, the
// target's, reached as the dynamic user over TLS; a listener on the loopback
// address alone, no Unix socket, and the one client user, admitted without a
// password (only the pod's own containers reach the loopback address). A
// client that has not logged in is never dropped (client_login_timeout 0): the
// agent holds such a connection for the session's life to learn that
// PgBouncer ended.
func Render(t Target, c Credentials) (config, users []byte, err error) {
	if err := t.Validate(); err != nil {
		return nil, nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, nil, err
	}
	var b strings.Builder
	b.WriteString("[databases]\n")
	fmt.Fprintf(&b, "%s = host=%s port=%s dbname=%s user='%s' password='%s'\n",
		t.Database, t.Host, ServerPort, t.Database, c.User, c.Password)
	b.WriteString("\n[pgbouncer]\n")
	for _, kv := range [][2]string{
		{"listen_addr", ListenAddr},
		{"listen_port", ListenPort},
		{"unix_socket_dir", ""},
		{"auth_type", "trust"},
		{"auth_file", fmt.Sprintf("/proc/self/fd/%d", usersFD)},
		{"pool_mode", "session"},
		{"max_client_conn", "8"},
		{"default_pool_size", "4"},
		{"server_tls_sslmode", "require"},
		{"client_login_timeout", "0"},
		{"admin_users", ""},
		{"stats_users", ""},
		{"logfile", ""},
		{"pidfile", ""},
	} {
		b.WriteString(strings.TrimSuffix(kv[0]+" = "+kv[1], " ") + "\n")
	}
	return []byte(b.String()), []byte(fmt.Sprintf("%q \"\"\n", ClientUser)), nil
}

// Run writes config and users into two files of dir, removes them, and runs
// binary with the configuration's descriptor as its one argument, the two
// files as its descriptors 3 and 4 and an empty environment. It passes every
// signal of signals to the process and returns its exit code once it ends
// (-1 when a signal ended it).
func Run(binary, dir string, config, users []byte, stdout, stderr io.Writer, signals <-chan os.Signal) (int, error) {
	cfg, err := unlinked(dir, "pgbouncer-*.ini", config)
	if err != nil {
		return 0, err
	}
	defer func() { _ = cfg.Close() }()
	usr, err := unlinked(dir, "users-*.txt", users)
	if err != nil {
		return 0, err
	}
	defer func() { _ = usr.Close() }()

	cmd := exec.Command(binary, fmt.Sprintf("/proc/self/fd/%d", configFD)) // #nosec G204 -- binary is the PgBouncer path db-proxy's main passes (a stand-in in tests), its one argument the configuration's descriptor

	cmd.ExtraFiles = []*os.File{cfg, usr}
	cmd.Env = []string{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start %s: %w", binary, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case s := <-signals:
			_ = cmd.Process.Signal(s)
		case err := <-done:
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return exit.ExitCode(), nil
			}
			if err != nil {
				return 0, fmt.Errorf("wait for %s: %w", binary, err)
			}
			return 0, nil
		}
	}
}

// unlinked creates a file in dir, removes its name before it writes content,
// and returns it open at its start.
func unlinked(dir, pattern string, content []byte) (*os.File, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, fmt.Errorf("create a file in %s: %w", dir, err)
	}
	if err := os.Remove(f.Name()); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("remove the name of a file of %s: %w", dir, err)
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("write a file of %s: %w", dir, err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("rewind a file of %s: %w", dir, err)
	}
	return f, nil
}

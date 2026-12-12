package dbproxy

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain runs the test binary as the stand-in for PgBouncer when Run starts
// it: Run gives it one argument, the configuration's descriptor.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "/proc/self/fd/3" {
		os.Exit(fakePgbouncer())
	}
	os.Exit(m.Run())
}

// fakePgbouncer reads the configuration by the path it was given and the users
// file by the path the configuration's auth_file names, and prints them,
// whether each file has lost its name, and the size of its environment. A
// configuration that holds mode=wait makes it wait for SIGTERM and exit 3; any
// other makes it exit 7.
func fakePgbouncer() int {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM)
	config, err := os.ReadFile(os.Args[1])
	if err != nil {
		fmt.Println("read config:", err)
		return 1
	}
	users, err := os.ReadFile("/proc/self/fd/4")
	if err != nil {
		fmt.Println("read users:", err)
		return 1
	}
	link3, _ := os.Readlink("/proc/self/fd/3")
	link4, _ := os.Readlink("/proc/self/fd/4")
	fmt.Printf("config=%q\nusers=%q\nconfig-deleted=%t\nusers-deleted=%t\nenv=%d\n",
		config, users, strings.HasSuffix(link3, " (deleted)"), strings.HasSuffix(link4, " (deleted)"), len(os.Environ()))
	if strings.Contains(string(config), "mode=wait") {
		fmt.Println("ready")
		<-stop
		return 3
	}
	return 7
}

func writeMount(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLoad(t *testing.T) {
	user := "v-token-access-s-AbC.1_2"
	phrase := "A1a-Zz9~+/=:@._x"
	cases := []struct {
		name    string
		files   map[string]string
		want    Credentials
		wantErr string
	}{
		{"each value with its line feed", map[string]string{UsernameFile: user + "\n", PasswordFile: phrase + "\n"}, Credentials{user, phrase}, ""},
		{"values without a line feed", map[string]string{UsernameFile: user, PasswordFile: phrase}, Credentials{user, phrase}, ""},
		{"a user of 63 characters", map[string]string{UsernameFile: strings.Repeat("u", 63), PasswordFile: phrase}, Credentials{strings.Repeat("u", 63), phrase}, ""},
		{"no user file", map[string]string{PasswordFile: phrase}, Credentials{}, "read db-username of the mount: "},
		{"no password file", map[string]string{UsernameFile: user}, Credentials{}, "read db-password of the mount: "},
		{"an empty user", map[string]string{UsernameFile: "\n", PasswordFile: phrase}, Credentials{}, "db-username is not a user name of 1 to 63 letters, digits, '.', '_' or '-'"},
		{"a user with a space", map[string]string{UsernameFile: "ann b", PasswordFile: phrase}, Credentials{}, "db-username is not a user name of 1 to 63 letters, digits, '.', '_' or '-'"},
		{"a user with two line feeds", map[string]string{UsernameFile: "ann\n\n", PasswordFile: phrase}, Credentials{}, "db-username is not a user name of 1 to 63 letters, digits, '.', '_' or '-'"},
		{"a user of 64 characters", map[string]string{UsernameFile: strings.Repeat("u", 64), PasswordFile: phrase}, Credentials{}, "db-username is not a user name of 1 to 63 letters, digits, '.', '_' or '-'"},
		{"an empty password", map[string]string{UsernameFile: user, PasswordFile: ""}, Credentials{}, "db-password is not a password of 1 to 128 letters, digits or characters of ._~+/=:@-"},
		{"a password with a quote", map[string]string{UsernameFile: user, PasswordFile: "pa'ss"}, Credentials{}, "db-password is not a password of 1 to 128 letters, digits or characters of ._~+/=:@-"},
		{"a password with a space", map[string]string{UsernameFile: user, PasswordFile: "pa ss"}, Credentials{}, "db-password is not a password of 1 to 128 letters, digits or characters of ._~+/=:@-"},
		{"a password of 129 characters", map[string]string{UsernameFile: user, PasswordFile: strings.Repeat("p", 129)}, Credentials{}, "db-password is not a password of 1 to 128 letters, digits or characters of ._~+/=:@-"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Load(writeMount(t, tc.files))
			if tc.wantErr == "" {
				if err != nil || got != tc.want {
					t.Fatalf("Load = %+v, %v; want %+v", got, err, tc.want)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), tc.wantErr) {
				t.Fatalf("Load error = %v; want it to open with %q", err, tc.wantErr)
			}
			if got != (Credentials{}) {
				t.Errorf("Load returned %+v beside its error", got)
			}
			for _, v := range tc.files {
				if v = strings.TrimSpace(v); v != "" && strings.Contains(err.Error(), v) {
					t.Errorf("the error %q carries a value of the mount", err)
				}
			}
		})
	}
}

func TestRender(t *testing.T) {
	config, users, err := Render(Target{Host: "orders-pg-rw.acme.svc", Database: "orders"}, Credentials{User: "v-token-ro-1", Password: "p4ss=W0rd"})
	if err != nil {
		t.Fatal(err)
	}
	wantConfig := `[databases]
orders = host=orders-pg-rw.acme.svc port=5432 dbname=orders user='v-token-ro-1' password='p4ss=W0rd'

[pgbouncer]
listen_addr = 127.0.0.1
listen_port = 6432
unix_socket_dir =
auth_type = trust
auth_file = /proc/self/fd/4
pool_mode = session
max_client_conn = 8
default_pool_size = 4
server_tls_sslmode = require
client_login_timeout = 0
admin_users =
stats_users =
logfile =
pidfile =
`
	if string(config) != wantConfig {
		t.Errorf("config =\n%s\nwant\n%s", config, wantConfig)
	}
	if want := "\"session\" \"\"\n"; string(users) != want {
		t.Errorf("users = %q; want %q", users, want)
	}
}

func TestRenderRefuses(t *testing.T) {
	good := Credentials{User: "v-token-ro-1", Password: "p4ss"}
	hostErr := "-host is not a DNS name of lower-case labels"
	databaseErr := "-database is not a name of 1 to 50 lower-case letters, digits or '_' that opens on a letter or '_'"
	cases := []struct {
		name   string
		target Target
		creds  Credentials
		want   string
	}{
		{"no host", Target{"", "orders"}, good, hostErr},
		{"an upper-case host", Target{"Orders-pg-rw.acme.svc", "orders"}, good, hostErr},
		{"an empty label", Target{"orders-pg-rw..svc", "orders"}, good, hostErr},
		{"a label opening on a hyphen", Target{"-pg-rw.acme.svc", "orders"}, good, hostErr},
		{"a host with a line feed", Target{"orders-pg-rw.acme.svc\nlisten_addr = 0.0.0.0", "orders"}, good, hostErr},
		{"a host with a space", Target{"orders-pg-rw.acme.svc user=postgres", "orders"}, good, hostErr},
		{"a label of 64 characters", Target{strings.Repeat("a", 64) + ".svc", "orders"}, good, hostErr},
		{"a host of 254 characters", Target{strings.Repeat(strings.Repeat("a", 62)+".", 4) + "sv", "orders"}, good, hostErr},
		{"no database", Target{"orders-pg-rw.acme.svc", ""}, good, databaseErr},
		{"a database with a hyphen", Target{"orders-pg-rw.acme.svc", "orders-db"}, good, databaseErr},
		{"a database opening on a digit", Target{"orders-pg-rw.acme.svc", "1orders"}, good, databaseErr},
		{"an upper-case database", Target{"orders-pg-rw.acme.svc", "Orders"}, good, databaseErr},
		{"a database of 51 characters", Target{"orders-pg-rw.acme.svc", strings.Repeat("d", 51)}, good, databaseErr},
		{"a database with a line feed", Target{"orders-pg-rw.acme.svc", "orders\n[pgbouncer]"}, good, databaseErr},
		{"a user with a quote", Target{"orders-pg-rw.acme.svc", "orders"}, Credentials{"ro' password='x", "p4ss"}, "db-username is not a user name of 1 to 63 letters, digits, '.', '_' or '-'"},
		{"a password with a line feed", Target{"orders-pg-rw.acme.svc", "orders"}, Credentials{"ro", "p4ss\nauth_type = any"}, "db-password is not a password of 1 to 128 letters, digits or characters of ._~+/=:@-"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config, users, err := Render(tc.target, tc.creds)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("Render error = %v; want %q", err, tc.want)
			}
			if config != nil || users != nil {
				t.Errorf("Render returned files beside its error")
			}
		})
	}
	long := Target{Host: strings.Repeat(strings.Repeat("a", 62)+".", 4) + "s", Database: strings.Repeat("d", 50)}
	if len(long.Host) != 253 {
		t.Fatalf("the longest host has %d characters", len(long.Host))
	}
	if err := long.Validate(); err != nil {
		t.Errorf("a host of 253 characters and a database of 50: %v", err)
	}
}

func TestRunGivesTheTwoFilesWithoutANameAndNoEnvironment(t *testing.T) {
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code, err := Run(os.Args[0], dir, []byte("the configuration"), []byte("the users"), &stdout, &stderr, nil)
	if err != nil {
		t.Fatal(err)
	}
	if code != 7 {
		t.Errorf("exit code = %d; want 7 (stderr %q)", code, stderr.String())
	}
	want := "config=\"the configuration\"\nusers=\"the users\"\nconfig-deleted=true\nusers-deleted=true\nenv=0\n"
	if stdout.String() != want {
		t.Errorf("the stand-in printed\n%s\nwant\n%s", stdout.String(), want)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Errorf("the directory holds %d entries (%v); want none", len(entries), err)
	}
}

func TestRunPassesASignal(t *testing.T) {
	dir := t.TempDir()
	r, w := io.Pipe()
	signals := make(chan os.Signal, 1)
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		code, err := Run(os.Args[0], dir, []byte("mode=wait"), []byte("u"), w, io.Discard, signals)
		_ = w.Close()
		done <- result{code, err}
	}()
	lines := bufio.NewScanner(r)
	ready := false
	for !ready && lines.Scan() {
		ready = lines.Text() == "ready"
	}
	if !ready {
		t.Fatal("the stand-in never printed ready")
	}
	go func() { _, _ = io.Copy(io.Discard, r) }()
	signals <- syscall.SIGTERM
	select {
	case got := <-done:
		if got.err != nil || got.code != 3 {
			t.Errorf("Run = %d, %v; want 3, the code of the stand-in that received SIGTERM", got.code, got.err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not return within 20s of SIGTERM")
	}
}

func TestRunErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := Run(filepath.Join(dir, "no-such-binary"), dir, nil, nil, io.Discard, io.Discard, nil); err == nil || !strings.HasPrefix(err.Error(), "start "+filepath.Join(dir, "no-such-binary")+": ") {
		t.Errorf("a missing binary: %v", err)
	}
	missing := filepath.Join(dir, "no-such-dir")
	if _, err := Run(os.Args[0], missing, nil, nil, io.Discard, io.Discard, nil); err == nil || !strings.HasPrefix(err.Error(), "create a file in "+missing+": ") {
		t.Errorf("a missing directory: %v", err)
	}
}

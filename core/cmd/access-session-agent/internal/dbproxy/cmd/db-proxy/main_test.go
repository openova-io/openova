package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain runs the test binary as the stand-in for PgBouncer when run starts
// it with the configuration's descriptor: it prints the configuration and
// exits 5.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "/proc/self/fd/3" {
		config, err := os.ReadFile(os.Args[1])
		if err != nil {
			fmt.Println("read config:", err)
			os.Exit(1)
		}
		fmt.Print(string(config))
		os.Exit(5)
	}
	os.Exit(m.Run())
}

func mount(t *testing.T, user, password string) string {
	t.Helper()
	dir := t.TempDir()
	for name, value := range map[string]string{"db-username": user, "db-password": password} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestRun(t *testing.T) {
	good := mount(t, "v-token-rw-1\n", "s3cret-Pw\n")
	empty := t.TempDir()
	required := "db-proxy: the flags -host, -database and -creds are required and no argument is allowed\n"
	cases := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{"the flags of kinds/database.go",
			[]string{"-host", "orders-pg-rw.acme.svc", "-database", "orders", "-creds", good}, 5,
			"orders = host=orders-pg-rw.acme.svc port=5432 dbname=orders user='v-token-rw-1' password='s3cret-Pw'\n", ""},
		{"no flag", nil, 78, "", required},
		{"no -creds", []string{"-host", "orders-pg-rw.acme.svc", "-database", "orders"}, 78, "", required},
		{"no -host", []string{"-database", "orders", "-creds", good}, 78, "", required},
		{"no -database", []string{"-host", "orders-pg-rw.acme.svc", "-creds", good}, 78, "", required},
		{"an argument", []string{"-host", "orders-pg-rw.acme.svc", "-database", "orders", "-creds", good, "extra"}, 78, "", required},
		{"an unknown flag", []string{"-port", "5432"}, 78, "", "flag provided but not defined: -port\n"},
		{"an empty mount", []string{"-host", "orders-pg-rw.acme.svc", "-database", "orders", "-creds", empty}, 78, "", "db-proxy: read db-username of the mount: "},
		{"a host that is no DNS name", []string{"-host", "orders pg", "-database", "orders", "-creds", good}, 78, "", "db-proxy: -host is not a DNS name of lower-case labels\n"},
		{"a database that is no name", []string{"-host", "orders-pg-rw.acme.svc", "-database", "Orders", "-creds", good}, 78, "", "db-proxy: -database is not a name of 1 to 50 lower-case letters, digits or '_' that opens on a letter or '_'\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tc.args, os.Args[0], t.TempDir(), &stdout, &stderr, nil)
			if code != tc.wantCode {
				t.Errorf("exit code = %d; want %d (stderr %q)", code, tc.wantCode, stderr.String())
			}
			if tc.wantStdout != "" {
				if first, _, _ := strings.Cut(strings.TrimPrefix(stdout.String(), "[databases]\n"), "\n"); first+"\n" != tc.wantStdout {
					t.Errorf("the database line = %q; want %q", first, tc.wantStdout)
				}
			} else if stdout.Len() != 0 {
				t.Errorf("stdout = %q; want nothing", stdout.String())
			}
			if !strings.HasPrefix(stderr.String(), tc.wantStderr) || (tc.wantStderr == "") != (stderr.Len() == 0) {
				t.Errorf("stderr = %q; want it to open with %q", stderr.String(), tc.wantStderr)
			}
			if strings.Contains(stderr.String(), "s3cret") {
				t.Errorf("stderr carries the password: %q", stderr.String())
			}
		})
	}
}

func TestRunMissingBinary(t *testing.T) {
	var stderr bytes.Buffer
	dir := t.TempDir()
	code := run([]string{"-host", "orders-pg-rw.acme.svc", "-database", "orders", "-creds", mount(t, "ro", "pw")}, filepath.Join(dir, "pgbouncer"), dir, io.Discard, &stderr, nil)
	if want := "db-proxy: start " + filepath.Join(dir, "pgbouncer") + ": "; code != 1 || !strings.HasPrefix(stderr.String(), want) {
		t.Errorf("run = %d, stderr %q; want 1 and a sentence opening with %q", code, stderr.String(), want)
	}
}

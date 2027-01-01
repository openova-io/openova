package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/billing/store"
)

type endedStore struct {
	runs int
	err  error
}

func (s *endedStore) DeleteEndedRecords(context.Context) ([]store.EndedRecords, error) {
	s.runs++
	return []store.EndedRecords{{ErasureID: "e1", What: "paid orders", Count: 2}, {ErasureID: "e1", What: "redeemed vouchers", Count: 1}}, s.err
}

func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &out
}

// One call is one run; the log says how many records went, also of a run that
// failed in part, and only a failed run ends with an error.
func TestEraseEnded_OneRunAndItsExitCode(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
		line string
	}{
		{nil, 0, `msg="daily run over the records past their keeping time" deleted=3`},
		{errors.New("one customer failed"), 1, `could not be deleted; the next run tries again" deleted=3 error="one customer failed"`},
	} {
		out, st := logged(t), &endedStore{err: tc.err}
		if code := eraseEnded(context.Background(), st); code != tc.code || st.runs != 1 {
			t.Errorf("error %v: exit code %d after %d runs, want %d after 1", tc.err, code, st.runs, tc.code)
		}
		for _, line := range []string{tc.line, `erasure_id=e1 what="paid orders" count=2`, `erasure_id=e1 what="redeemed vouchers" count=1`} {
			if !strings.Contains(out.String(), line) {
				t.Errorf("error %v: the log lacks %s:\n%s", tc.err, line, out)
			}
		}
	}
}

// An argument the program does not know must not start a second service.
func TestRunCommand_RefusesWhatItDoesNotKnow(t *testing.T) {
	logged(t)
	for _, args := range [][]string{{"serve"}, {"erase-ended", "now"}, {""}} {
		if code := runCommand(args, "postgres://nobody@127.0.0.1:1/none?sslmode=disable"); code != 2 {
			t.Errorf("%q: exit code %d, want 2", args, code)
		}
	}
}

// loginDir writes the two files the job mounts.
func loginDir(t *testing.T, username, password string) string {
	t.Helper()
	dir := t.TempDir()
	for key, value := range map[string]string{"username": username, "password": password} {
		if err := os.WriteFile(filepath.Join(dir, key), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// The login comes from the mounted files, whatever characters it holds; a
// missing or empty file, or a second login in the address, is refused.
func TestWithLogin(t *testing.T) {
	const address, odd = "postgres://db:5432/org_billing?sslmode=disable", "p@ss/w:rd?#%"
	got, err := withLogin(address, loginDir(t, "somebody", odd))
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if pw, _ := u.User.Password(); u.User.Username() != "somebody" || pw != odd || u.Host != "db:5432" || u.Path != "/org_billing" || u.RawQuery != "sslmode=disable" {
		t.Errorf("the address is %q", got)
	}
	for name, tc := range map[string]struct{ address, dir string }{
		"no files":                  {address, t.TempDir()},
		"an empty password":         {address, loginDir(t, "somebody", "")},
		"an empty user":             {address, loginDir(t, "", odd)},
		"a login in the address":    {"postgres://other@db/org_billing", loginDir(t, "somebody", odd)},
		"an address that is no URL": {"postgres://db:port", loginDir(t, "somebody", odd)},
	} {
		if got, err := withLogin(tc.address, tc.dir); err == nil || got != "" || strings.Contains(err.Error(), odd) {
			t.Errorf("%s: %q, %v; want an error without the password", name, got, err)
		}
	}
}

// The command against a real PostgreSQL: an order whose Organization is gone
// and whose keeping time ended goes at the first run, and a run without the
// service's tables or without a database fails.
func TestRunCommand_EraseEnded(t *testing.T) {
	base := os.Getenv("BILLING_TEST_PG_URL")
	if base == "" {
		t.Skip("BILLING_TEST_PG_URL not set")
	}
	ctx := context.Background()
	open := func(url string) *sql.DB {
		pg, err := sql.Open("postgres", url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pg.Close() })
		return pg
	}
	ctrl, schema := open(base), fmt.Sprintf("erase_ended_%d", time.Now().UnixNano())
	exec := func(pg *sql.DB, query string, args ...any) {
		t.Helper()
		if _, err := pg.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(ctrl, "CREATE SCHEMA "+schema)
	defer exec(ctrl, "DROP SCHEMA "+schema+" CASCADE")
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	url := base + sep + "options=-c%20search_path=" + schema

	out := logged(t)
	if code := runCommand([]string{eraseEndedCommand}, "postgres://nobody@127.0.0.1:1/none?sslmode=disable&connect_timeout=2"); code != 1 {
		t.Errorf("without a database: exit code %d, want 1", code)
	}
	if code := runCommand([]string{eraseEndedCommand}, url); code != 1 {
		t.Errorf("without the tables: exit code %d, want 1", code)
	}

	pg := open(url)
	st := store.New(pg)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	c := &store.Customer{UserID: "user-1", TenantID: "org-1", Email: "one@example.com"}
	if err := st.CreateCustomer(ctx, c); err != nil {
		t.Fatal(err)
	}
	exec(pg, `INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, status, created_at) VALUES ($1, 'org-1', 'm', 7, 'completed', now() - interval '3 years')`, c.ID)
	exec(pg, `INSERT INTO deleted_organizations (tenant_id) VALUES ('org-1')`)
	if err := st.SetPurchaseRecordsKeepMonths(ctx, 12); err != nil {
		t.Fatal(err)
	}
	rep, err := st.RequestErasure(ctx, "user-1", "admin", store.ErasureDetails{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.EraseCustomer(ctx, rep.ID); err != nil {
		t.Fatal(err)
	}
	// The job's way in: an address without a login, and the login in files.
	address := *mustParse(t, url)
	password, _ := address.User.Password()
	if password == "" {
		password = "unused" // a server that trusts the connection asks for none
	}
	t.Setenv("DATABASE_LOGIN_DIR", t.TempDir())
	address.User = nil
	if code := runCommand([]string{eraseEndedCommand}, address.String()); code != 1 {
		t.Errorf("without the login's files: exit code %d, want 1", code)
	}
	t.Setenv("DATABASE_LOGIN_DIR", loginDir(t, mustParse(t, url).User.Username(), password))
	url = address.String()
	for i, want := range []string{"deleted=1", "deleted=0"} {
		out.Reset()
		if code := runCommand([]string{eraseEndedCommand}, url); code != 0 || !strings.Contains(out.String(), want) {
			t.Fatalf("run %d: exit code %d, want 0 and %s:\n%s", i+1, code, want, out)
		}
	}
	var left int
	if err := pg.QueryRow(`SELECT count(*) FROM orders`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d orders left (%v), want 0", left, err)
	}
}

func mustParse(t *testing.T, address string) *url.URL {
	t.Helper()
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal("the test database's address is no URL")
	}
	return u
}

// TestMain_ReadsItsArguments starts main itself in a process of its own: it
// takes the arguments before anything of the service starts.
func TestMain_ReadsItsArguments(t *testing.T) {
	if os.Getenv("RUN_MAIN") == "1" {
		os.Args = []string{os.Args[0], "no-such-command"}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMain_ReadsItsArguments$") //nolint:gosec // G204: the test binary itself
	cmd.Env = append(os.Environ(), "RUN_MAIN=1", "DATABASE_URL=postgres://nobody@127.0.0.1:1/none?sslmode=disable&connect_timeout=2")
	out, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != 2 || !strings.Contains(string(out), "unknown arguments") {
		t.Errorf("main with an unknown argument: exit code %d, want 2:\n%s", code, out)
	}
}

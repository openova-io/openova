package dbproxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// noShell is what runc, the runtime under k3s and under the runners' docker,
// answers when /bin/sh is asked of an image that has none, by run and by exec
// alike (read from runc 1.3 on the tool image). Any other failure of the same
// command (an image not found, a container gone, a daemon refusing) is not the
// proof that the image has no shell.
const noShell = `exec: "/bin/sh": stat /bin/sh: no such file or directory`

// shellRefused passes only when the command failed with the runtime's refusal
// of a missing /bin/sh.
func shellRefused(out []byte, err error) error {
	if err == nil {
		return fmt.Errorf("/bin/sh ran: %q", out)
	}
	if !bytes.Contains(out, []byte(noShell)) {
		return fmt.Errorf("/bin/sh failed with something other than the runtime's refusal of a missing shell (%v): %q", err, out)
	}
	return nil
}

// TestShellRefused checks shellRefused itself, without the images, so it runs
// in every test run, the images job's or not.
func TestShellRefused(t *testing.T) {
	exit := errors.New("exit status 127")
	for _, tc := range []struct {
		name string
		out  string
		err  error
		ok   bool
	}{
		{"runc by exec", `OCI runtime exec failed: exec failed: unable to start container process: ` + noShell + `: unknown`, exit, true},
		{"runc by run", `runc create failed: unable to start container process: error during container init: ` + noShell + `: unknown`, exit, true},
		{"a shell that ran", "", nil, false},
		{"the refusal's text printed by a command that succeeded", noShell, nil, false},
		{"an image not found", `Error: unable to find image "access-tool-psql:check"`, exit, false},
		{"a container gone", `Error: no container with name or ID "tool" found: no such container`, errors.New("exit status 125"), false},
		{"another runtime's words", "Error: executable file `/bin/sh` not found in $PATH: No such file or directory", exit, false},
	} {
		if got := shellRefused([]byte(tc.out), tc.err); (got == nil) != tc.ok {
			t.Errorf("%s: shellRefused = %v, want ok=%v", tc.name, got, tc.ok)
		}
	}
}

// The images job of .github/workflows/build-access-session-agent.yaml starts,
// in ONE network namespace (the PostgreSQL container's), as in a session pod:
// a PostgreSQL with TLS on, db-proxy of the image access-db-proxy with the
// directory ACCESS_IMAGES_CREDS copied to /creds, and the tool container of
// the image access-tool-psql (cmd/hold). It then runs this test, which checks
// them; with no ACCESS_IMAGES_PG the test is skipped.
//
//	ACCESS_IMAGES_CLI       the container command and its global flags ("docker")
//	ACCESS_IMAGES_PG        the PostgreSQL container, holder of the namespace
//	ACCESS_IMAGES_PROXY     the db-proxy container
//	ACCESS_IMAGES_TOOL      the tool container
//	ACCESS_IMAGES_DB_PROXY  the image of db-proxy
//	ACCESS_IMAGES_DATABASE  the database db-proxy serves (its flag -database)
//	ACCESS_IMAGES_CREDS     the directory copied to the db-proxy container's /creds
func TestImagesTogether(t *testing.T) {
	pg := os.Getenv("ACCESS_IMAGES_PG")
	if pg == "" {
		t.Skip("ACCESS_IMAGES_PG is not set: the images job of build-access-session-agent.yaml starts the containers")
	}
	cli := strings.Fields(os.Getenv("ACCESS_IMAGES_CLI"))
	proxy, tool := need(t, "ACCESS_IMAGES_PROXY"), need(t, "ACCESS_IMAGES_TOOL")
	image, database := need(t, "ACCESS_IMAGES_DB_PROXY"), need(t, "ACCESS_IMAGES_DATABASE")
	dir := need(t, "ACCESS_IMAGES_CREDS")
	if len(cli) == 0 {
		t.Fatal("ACCESS_IMAGES_CLI is empty")
	}
	creds := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- the directory the workflow wrote and copied to db-proxy
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	user, pass := creds(UsernameFile), creds(PasswordFile)

	// The binaries of the two images.
	if out := must(t, cli, "run", "--rm", "--entrypoint", "/usr/bin/pgbouncer", image, "--version"); !strings.HasPrefix(out, "PgBouncer ") {
		t.Fatalf("pgbouncer --version printed %q", out)
	}
	if out := must(t, cli, "exec", tool, "/usr/bin/psql", "--version"); !strings.HasPrefix(out, "psql (PostgreSQL) ") {
		t.Fatalf("psql --version in the tool container printed %q", out)
	}
	out, err := run(cli, "run", "--rm", image)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 78 || !strings.Contains(out, "the flags -host, -database and -creds are required") {
		t.Fatalf("db-proxy with no flag: %v, %q; want exit 78 and the flags it requires", err, out)
	}

	// Bounded waits on what each server logs, never a fixed sleep: the
	// entrypoint's first PostgreSQL listens on no TCP address, the one that
	// stays logs its IPv4 address and then that it accepts connections.
	follow(t, cli, pg, time.Minute, `listening on IPv4 address`, `database system is ready to accept connections`)
	follow(t, cli, proxy, 30*time.Second, "listening on "+ListenAddr+":"+ListenPort)

	// The dynamic user of the mount, created as OpenBao's database engine
	// would; the server asks a password on every TCP connection
	// (scram-sha-256), so the login proves the user and password db-proxy read.
	must(t, cli, "exec", pg, "psql", "-q", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", database,
		"-c", fmt.Sprintf(`CREATE ROLE %q LOGIN PASSWORD '%s'`, user, pass))

	// psql in the tool container with the environment of
	// core/controllers/access/internal/kinds/database.go: the fixed user, no
	// password, the loopback; current_user is the dynamic user and pg_stat_ssl
	// says PgBouncer's link to the server is encrypted.
	got := must(t, cli, "exec",
		"-e", "PGHOST="+ListenAddr, "-e", "PGPORT="+ListenPort, "-e", "PGUSER="+ClientUser, "-e", "PGDATABASE="+database,
		"-e", "PGSSLMODE=disable", "-e", "PGCONNECT_TIMEOUT=10", "-e", "PSQL_HISTORY=/dev/null", "-e", "PSQLRC=/dev/null",
		tool, "/usr/bin/psql", "-X", "-A", "-t", "-v", "ON_ERROR_STOP=1",
		"-c", "SELECT current_user, ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()")
	if want := user + "|t"; got != want {
		t.Fatalf("psql through db-proxy printed %q, want %q (the dynamic user over TLS)", got, want)
	}
	t.Logf("psql through db-proxy: current_user|ssl = %s", got)

	if log := must(t, cli, "logs", proxy); strings.Contains(log, pass) {
		t.Fatal("the log of db-proxy carries the password")
	}
	if running := must(t, cli, "inspect", "-f", "{{.State.Running}}", proxy); running != "true" {
		t.Fatalf("db-proxy is not running: %q", running)
	}

	// No shell in either image: the runtime's refusal, as kubectl exec gets it.
	for _, c := range []string{tool, proxy} {
		out, err := run(cli, "exec", c, "/bin/sh", "-c", "true")
		if err := shellRefused([]byte(out), err); err != nil {
			t.Errorf("%s: %v", c, err)
		}
	}

	// The session's database user ends with the session (ACC-132). Inside the
	// session the person can set the user's password: SET ROLE NONE undoes the
	// binder's ALTER ROLE ... SET role, and a role may change its own password.
	// For each close this job can produce, a connection from elsewhere with
	// THAT password is refused afterwards, because the role is gone.
	//
	// The job has no OpenBao. What stands in for the revoke here is what
	// OpenBao's database engine runs when the user's lease ends: the binder's
	// revocation statements (revokeStatements, held to the template by
	// TestRevokeStatementsAreTheBinders), run as postgres. That the lease ends
	// with the session is the store's part: the controller looks the accessor
	// of the session's login up and revokes it at every ending
	// (TestSessionClosed_EveryEnding and TestSessionClose_RevokesOnlyItsOwnLogin
	// of core/controllers/access), and OpenBao then ends the token and its
	// leases (platform/openbao/chart/tests/access-revoke-live.sh, against a
	// real OpenBao dev server).
	psql := func(sql string) []string {
		return []string{"exec", "-e", "PGHOST=" + ListenAddr, "-e", "PGPORT=" + ListenPort, "-e", "PGUSER=" + ClientUser,
			"-e", "PGDATABASE=" + database, "-e", "PGSSLMODE=disable", "-e", "PGCONNECT_TIMEOUT=10",
			"-e", "PSQL_HISTORY=/dev/null", "-e", "PSQLRC=/dev/null",
			tool, "/usr/bin/psql", "-X", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c", sql}
	}
	asPostgres := func(sql string) string {
		t.Helper()
		return must(t, cli, "exec", pg, "psql", "-X", "-A", "-t", "-q", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", database, "-c", sql)
	}
	// elsewhere connects to the server as the user with a password, not
	// through db-proxy: the PostgreSQL container's own psql over TCP.
	elsewhere := func(password, sql string, detach bool) (string, error) {
		args := []string{"exec"}
		if detach {
			args = append(args, "-d")
		}
		args = append(args, "-e", "PGPASSWORD="+password, "-e", "PGAPPNAME=elsewhere", "-e", "PGCONNECT_TIMEOUT=10", pg,
			"psql", "-X", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-h", "127.0.0.1", "-U", user, "-d", database, "-c", sql)
		return run(cli, args...)
	}
	eventually := func(what string, within time.Duration, ok func() (bool, string)) {
		t.Helper()
		deadline := time.Now().Add(within)
		for {
			done, last := ok()
			if done {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: not within %s; last %q", what, within, last)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	quoted := strings.ReplaceAll(user, `'`, `''`)
	for i, kind := range []string{"a normal close", "the pooler killed", "the pod deleted"} {
		if i > 0 { // the next session's user, as the binder creates it
			asPostgres(fmt.Sprintf(`CREATE ROLE %q LOGIN PASSWORD '%s'`, user, pass))
		}
		if i == 2 { // the pooler was killed in the round before
			must(t, cli, "start", proxy)
		}
		eventually(kind+": psql through db-proxy", time.Minute, func() (bool, string) {
			out, err := run(cli, psql("SELECT current_user")...)
			return err == nil && out == user, out
		})
		set := fmt.Sprintf("set-inside-%d", i)
		if out, err := run(cli, psql("SET ROLE NONE; ALTER ROLE CURRENT_USER PASSWORD '"+set+"'")...); err != nil {
			t.Fatalf("%s: the password set inside the session: %v: %s", kind, err, out)
		}
		if out, err := elsewhere(set, "SELECT current_user", false); err != nil || out != user {
			t.Fatalf("%s: a connection from elsewhere with the password set inside: %v: %q", kind, err, out)
		}
		if out, err := elsewhere(set, "SELECT pg_catalog.pg_sleep(3600)", true); err != nil {
			t.Fatalf("%s: a lasting connection from elsewhere: %v: %s", kind, err, out)
		}
		eventually(kind+": the lasting connection", 30*time.Second, func() (bool, string) {
			out := asPostgres("SELECT count(*) FROM pg_catalog.pg_stat_activity WHERE usename = '" + quoted + "' AND application_name = 'elsewhere'")
			return out == "1", out
		})
		oid := asPostgres("SELECT oid FROM pg_catalog.pg_roles WHERE rolname = '" + quoted + "'")
		switch i {
		case 1:
			must(t, cli, "kill", proxy)
		case 2:
			must(t, cli, "rm", "-f", tool, proxy)
		default: // psql has ended; PgBouncer keeps its server connection, as when the lease ends on its own
		}
		for _, s := range revokeStatements {
			asPostgres(strings.ReplaceAll(s, "$N", user))
		}
		eventually(kind+": no connection of the user", 30*time.Second, func() (bool, string) {
			out := asPostgres("SELECT count(*) FROM pg_catalog.pg_stat_activity WHERE usesysid = " + oid)
			return out == "0", out
		})
		if n := asPostgres("SELECT count(*) FROM pg_catalog.pg_roles WHERE rolname = '" + quoted + "'"); n != "0" {
			t.Fatalf("%s: the role remains (%s)", kind, n)
		}
		out, err := elsewhere(set, "SELECT 1", false)
		if err == nil || !strings.Contains(out, fmt.Sprintf("password authentication failed for user %q", user)) {
			t.Fatalf("%s: the password set inside, after the close: %v: %q; want the login refused", kind, err, out)
		}
		t.Logf("%s: the user %s and its connections are gone; the password set inside is refused", kind, user)
	}
}

// revokeStatements are the binder's revocation statements of a dynamic
// database user (r1 and r2 of platform/secrets-lib/chart/templates/_db-binder.tpl),
// $N standing for the user: what OpenBao's database engine runs when the
// user's lease ends, and what stands for the revoke in TestImagesTogether.
var revokeStatements = []string{
	`SELECT pg_catalog.pg_terminate_backend(pid) FROM pg_catalog.pg_stat_activity WHERE usename = '$N';`,
	`DROP ROLE IF EXISTS "$N";`,
}

// TestRevokeStatementsAreTheBinders holds revokeStatements to the binder's
// template, so the images job's stand-in is the revoke OpenBao runs.
func TestRevokeStatementsAreTheBinders(t *testing.T) {
	tpl, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "platform", "secrets-lib", "chart", "templates", "_db-binder.tpl")) // #nosec G304 -- a fixed path in this repository
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range revokeStatements {
		want := fmt.Sprintf(`--arg r%d "%s"`, i+1, strings.ReplaceAll(s, `"`, `\"`))
		if !bytes.Contains(tpl, []byte(want)) {
			t.Errorf("the binder's template has no %s", want)
		}
	}
	if !bytes.Contains(tpl, []byte("revocation_statements: [$r1, $r2]")) {
		t.Error("the binder's revocation statements are not r1 and r2")
	}
}

func need(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("%s is not set", name)
	}
	return v
}

// run runs the container command with its global flags and returns its
// output, stdout and stderr together.
func run(cli []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, cli[0], append(cli[1:], args...)...) // #nosec G204 -- the container command the workflow names, with the test's own arguments
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func must(t *testing.T, cli []string, args ...string) string {
	t.Helper()
	out, err := run(cli, args...)
	if err != nil {
		t.Fatalf("%s %s: %v: %s", strings.Join(cli, " "), strings.Join(args, " "), err, out)
	}
	return out
}

// follow reads the container's log as it is written until the lines appear,
// in order, and fails when the log ends (the container ended) or the time is
// up first.
func follow(t *testing.T, cli []string, name string, within time.Duration, lines ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	cmd := exec.CommandContext(ctx, cli[0], append(cli[1:], "logs", "-f", name)...) // #nosec G204 -- the container command the workflow names, with the test's own arguments
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var seen []string
	next := 0
	for sc := bufio.NewScanner(pipe); next < len(lines) && sc.Scan(); {
		seen = append(seen, sc.Text())
		if strings.Contains(sc.Text(), lines[next]) {
			next++
		}
	}
	cancel()
	_ = cmd.Wait()
	if next < len(lines) {
		t.Fatalf("%s did not log %q within %s (or ended); its log:\n%s", name, lines[next], within, strings.Join(seen, "\n"))
	}
}

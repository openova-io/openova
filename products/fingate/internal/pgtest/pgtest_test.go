package pgtest

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// fakeM records whether the tests ran and what server they saw.
type fakeM struct {
	ran  bool
	seen string
	code int
}

func (f *fakeM) Run() int {
	f.ran = true
	f.seen = os.Getenv(DatabaseEnv)
	return f.code
}

// fakeServer is a start function that records whether it started and stopped.
type fakeServer struct {
	started, stopped bool
	startErr         error
	stopErr          error
}

func (f *fakeServer) start() (string, func() error, error) {
	f.started = true
	if f.startErr != nil {
		return "", nil, f.startErr
	}
	return "postgres://fingate@/postgres?host=%2Ftmp%2Fx", func() error {
		f.stopped = true
		return f.stopErr
	}, nil
}

func TestRunLeavesTheTestsAloneUnlessAsked(t *testing.T) {
	for _, tc := range []struct{ name, database, mode string }{
		{"no mode", "", ""},
		{"another mode", "", "remote"},
		{"a named server wins", "postgres://elsewhere/db", Local},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(DatabaseEnv, tc.database)
			t.Setenv(ModeEnv, tc.mode)
			m, s := &fakeM{code: 3}, &fakeServer{}
			if code := run(m, s.start); code != 3 {
				t.Fatalf("code %d, want the tests' 3", code)
			}
			if !m.ran || s.started || m.seen != tc.database {
				t.Fatalf("ran %v, started %v, saw %q; want the tests run on %q and no server", m.ran, s.started, m.seen, tc.database)
			}
		})
	}
}

func TestRunStartsAServerAndStopsIt(t *testing.T) {
	t.Setenv(DatabaseEnv, "")
	t.Setenv(ModeEnv, Local)
	m, s := &fakeM{}, &fakeServer{}
	if code := run(m, s.start); code != 0 {
		t.Fatalf("code %d, want 0", code)
	}
	if !s.started || !s.stopped || m.seen != "postgres://fingate@/postgres?host=%2Ftmp%2Fx" {
		t.Fatalf("started %v, stopped %v, tests saw %q", s.started, s.stopped, m.seen)
	}
	m, s = &fakeM{code: 2}, &fakeServer{}
	t.Setenv(DatabaseEnv, "")
	if code := run(m, s.start); code != 2 || !s.stopped {
		t.Fatalf("code %d, stopped %v; want the tests' 2 and the server stopped", code, s.stopped)
	}
}

func TestRunFailsWhenTheServerFails(t *testing.T) {
	t.Setenv(DatabaseEnv, "")
	t.Setenv(ModeEnv, Local)
	m, s := &fakeM{}, &fakeServer{startErr: errors.New("no initdb")}
	if code := run(m, s.start); code != 1 || m.ran {
		t.Fatalf("code %d, ran %v; want 1 and no tests on a server that did not start", code, m.ran)
	}
	m, s = &fakeM{}, &fakeServer{stopErr: errors.New("still running")}
	if code := run(m, s.start); code != 1 || !m.ran {
		t.Fatalf("code %d, ran %v; want 1 when the server does not stop", code, m.ran)
	}
}

func TestBinDirPrefersThePath(t *testing.T) {
	look := func(string) (string, error) { return "/opt/pg/bin/pg_ctl", nil }
	got, err := binDir(look, t.TempDir())
	if err != nil || got != "/opt/pg/bin" {
		t.Fatalf("got %q, %v; want /opt/pg/bin", got, err)
	}
}

func TestBinDirTakesTheNewestVersion(t *testing.T) {
	root := t.TempDir()
	for _, v := range []string{"9", "16", "14", "latest", "17"} {
		bin := filepath.Join(root, v, "bin")
		if err := os.MkdirAll(bin, 0o750); err != nil {
			t.Fatal(err)
		}
		if v == "17" {
			continue // a version folder without pg_ctl does not count
		}
		if err := os.WriteFile(filepath.Join(bin, "pg_ctl"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	absent := func(string) (string, error) { return "", errors.New("not on PATH") }
	got, err := binDir(absent, root)
	if err != nil || got != filepath.Join(root, "16", "bin") {
		t.Fatalf("got %q, %v; want version 16", got, err)
	}
	if _, err := binDir(absent, t.TempDir()); err == nil || !strings.Contains(err.Error(), "no PostgreSQL programs") {
		t.Fatalf("got %v; want no PostgreSQL programs", err)
	}
}

func TestSocketDirRefusesWhatTheServerCannotUse(t *testing.T) {
	long := "/" + strings.Repeat("a", maxSocket-len(socketName)-2) // with "/" and the socket name: 107 bytes
	for _, tc := range []struct {
		dir  string
		want string
	}{
		{"/tmp/fingate-pg-1", ""},
		{long, ""},
		{long + "a", "more than 107"},
		{"/tmp/with space", "holds a space"},
	} {
		err := socketDir(tc.dir)
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Fatalf("%q: got %v, want %q", tc.dir, err, tc.want)
		}
	}
}

func TestUnprivilegedOnlyForRoot(t *testing.T) {
	var asked []string
	lookup := func(name string) (*user.User, error) {
		asked = append(asked, name)
		return &user.User{Uid: "65534", Gid: "65533"}, nil
	}
	if cred, err := unprivileged(1000, lookup); cred != nil || err != nil || len(asked) != 0 {
		t.Fatalf("not root: got %v, %v, asked %v; want no user and no lookup", cred, err, asked)
	}
	cred, err := unprivileged(0, lookup)
	if err != nil || cred == nil || cred.Uid != 65534 || cred.Gid != 65533 || len(asked) != 1 || asked[0] != Unprivileged {
		t.Fatalf("root: got %+v, %v, asked %v; want uid 65534 gid 65533 of %s", cred, err, asked, Unprivileged)
	}
	for _, tc := range []struct {
		name string
		u    *user.User
		err  error
		want string
	}{
		{"no such user", nil, errors.New("unknown user nobody"), "PostgreSQL refuses"},
		{"a uid that is no number", &user.User{Uid: "x", Gid: "1"}, nil, `uid "x"`},
		{"a gid that is no number", &user.User{Uid: "1", Gid: "y"}, nil, `gid "y"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cred, err := unprivileged(0, func(string) (*user.User, error) { return tc.u, tc.err })
			if cred != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, %v; want an error with %q", cred, err, tc.want)
			}
		})
	}
}

// shortDir is a new folder short enough for a socket path, removed after the test.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "pgt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

func TestStartRunsTheServerAsTheGivenUser(t *testing.T) {
	for _, cred := range []*syscall.Credential{nil, {Uid: 65534, Gid: 65533}} {
		dir := shortDir(t)
		var ran []string
		cmd := func(c *syscall.Credential, name string, args ...string) ([]byte, error) {
			if c != cred || filepath.Dir(name) != "/pg/bin" {
				t.Errorf("%s ran as %+v; want %+v from /pg/bin", name, c, cred)
			}
			ran = append(ran, filepath.Base(name)+" "+args[len(args)-1])
			return nil, nil
		}
		var owner []int
		chown := func(p string, uid, gid int) error {
			if p != dir {
				t.Errorf("chown %s; want %s", p, dir)
			}
			owner = append(owner, uid, gid)
			return nil
		}
		addr, stop, err := start(cmd, "/pg/bin", dir, cred, chown)
		if err != nil || addr != address(dir) {
			t.Fatalf("got %q, %v; want %q", addr, err, address(dir))
		}
		if err := stop(); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(ran, ", "); got != "initdb --locale=C, pg_ctl start, pg_ctl stop" {
			t.Fatalf("ran %s", got)
		}
		want := "[]"
		if cred != nil {
			want = "[65534 65533]"
		}
		if got := fmt.Sprint(owner); got != want {
			t.Fatalf("user %+v: folder given to %s, want %s", cred, got, want)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("folder after stop: %v; want it removed", err)
		}
	}
}

func TestStartFailsWhenTheFolderOrInitdbFails(t *testing.T) {
	dir := shortDir(t)
	ran := 0
	refuse := func(*syscall.Credential, string, ...string) ([]byte, error) {
		ran++
		return []byte("initdb: cannot be run as root"), errors.New("exit status 1")
	}
	denied := func(string, int, int) error { return errors.New("operation not permitted") }
	_, _, err := start(refuse, "/pg/bin", dir, &syscall.Credential{Uid: 1, Gid: 1}, denied)
	if err == nil || ran != 0 || !strings.Contains(err.Error(), "give the temporary folder to nobody") {
		t.Fatalf("got %v after %d programs; want the folder refused before any program", err, ran)
	}
	_, _, err = start(refuse, "/pg/bin", dir, nil, denied)
	if err == nil || ran != 1 || !strings.Contains(err.Error(), "cannot be run as root") {
		t.Fatalf("got %v after %d programs; want initdb's own refusal", err, ran)
	}
}

func TestAddressNamesTheSocketFolder(t *testing.T) {
	u, err := url.Parse(address("/tmp/fingate-pg-1"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Scheme != "postgres" || u.User.Username() != "fingate" || u.Path != "/postgres" ||
		q.Get("host") != "/tmp/fingate-pg-1" || q.Get("sslmode") != "disable" {
		t.Fatalf("address %s", u)
	}
}

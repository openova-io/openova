// Package pgtest gives the tests of a package a PostgreSQL server of their own when no server is
// named: with FINGATE_TEST_POSTGRES=local and FINGATE_TEST_DATABASE_URL empty, Main starts a
// throwaway server from the PostgreSQL programs installed on the machine (nothing is downloaded),
// points FINGATE_TEST_DATABASE_URL at it, runs the tests and removes the server again. The server
// listens on a Unix socket in a new temporary folder only, never on a network port.
//
// PostgreSQL refuses to run as root. When the tests run as root, as in the container of a CI job,
// the temporary folder is given to the user nobody and initdb and pg_ctl run as that user; the
// tests, still root, reach the socket in that folder because root may open any file.
package pgtest

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

const (
	// DatabaseEnv names the server the tests use; when it is set, Main changes nothing.
	DatabaseEnv = "FINGATE_TEST_DATABASE_URL"
	// ModeEnv asks Main for a throwaway server when it holds Local.
	ModeEnv = "FINGATE_TEST_POSTGRES"
	// Local is the value of ModeEnv that starts a throwaway server.
	Local = "local"
	// VersionsRoot holds one folder per installed PostgreSQL version, each with a bin folder, as
	// Debian and Ubuntu install them.
	VersionsRoot = "/usr/lib/postgresql"
	// maxSocket is the longest Unix socket path the kernel accepts, less its final zero byte.
	maxSocket = 107
	// socketName is the name PostgreSQL gives its socket on its default port.
	socketName = ".s.PGSQL.5432"
	// Unprivileged is the user the server's programs run as when the tests run as root.
	Unprivileged = "nobody"
)

// Command runs a program as the user cred names, or as the calling user when cred is nil, and
// returns its combined output. The package starts no program itself: the calling package's test
// file passes exec.Command's CombinedOutput with SysProcAttr.Credential set to cred, so no file
// built outside tests starts a process.
type Command func(cred *syscall.Credential, name string, args ...string) ([]byte, error)

// Main runs the tests of a package, with a throwaway server started through cmd when ModeEnv asks
// for one; call it from the package's TestMain.
func Main(m *testing.M, cmd Command) {
	os.Exit(run(m, func() (string, func() error, error) { return Start(cmd) }))
}

// runner is the part of testing.M that run uses.
type runner interface{ Run() int }

// run runs the tests, first starting a server with start when ModeEnv asks for one and no server
// is named, and stops that server after them. A server that fails to start or to stop fails the run.
func run(m runner, start func() (string, func() error, error)) int {
	if os.Getenv(DatabaseEnv) != "" || os.Getenv(ModeEnv) != Local {
		return m.Run()
	}
	address, stop, err := start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "pgtest: %v\n", err)
		return 1
	}
	if err := os.Setenv(DatabaseEnv, address); err != nil {
		fmt.Fprintf(os.Stderr, "pgtest: %v\n", err)
		return 1
	}
	code := m.Run()
	if err := stop(); err != nil {
		fmt.Fprintf(os.Stderr, "pgtest: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	return code
}

// Start starts a throwaway server through cmd in a new temporary folder and returns its address
// and the function that stops it and removes the folder.
func Start(cmd Command) (string, func() error, error) {
	bin, err := binDir(exec.LookPath, VersionsRoot)
	if err != nil {
		return "", nil, err
	}
	cred, err := unprivileged(os.Geteuid(), user.Lookup)
	if err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp("", "fingate-pg-")
	if err != nil {
		return "", nil, err
	}
	addr, stop, err := start(cmd, bin, dir, cred, os.Chown)
	if err != nil {
		return "", nil, errors.Join(err, os.RemoveAll(dir))
	}
	return addr, stop, nil
}

// start starts a server through cmd from the programs in bin, in the folder dir, as the user cred
// names when it is not nil: dir is first given to that user, who writes the data, the log and the
// socket there. It returns the server's address and the function that stops it and removes dir.
func start(cmd Command, bin, dir string, cred *syscall.Credential, chown func(string, int, int) error) (string, func() error, error) {
	command := func(name string, args ...string) error {
		if out, err := cmd(cred, filepath.Join(bin, name), args...); err != nil {
			return fmt.Errorf("%s: %w: %s", name, err, out)
		}
		return nil
	}
	if err := socketDir(dir); err != nil {
		return "", nil, err
	}
	if cred != nil {
		if err := chown(dir, int(cred.Uid), int(cred.Gid)); err != nil {
			return "", nil, fmt.Errorf("give the temporary folder to %s: %w", Unprivileged, err)
		}
	}
	data := filepath.Join(dir, "data")
	logFile := filepath.Join(dir, "server.log")
	if err := command("initdb", "-D", data, "-U", "fingate", "--auth=trust",
		"--no-sync", "-E", "UTF8", "--locale=C"); err != nil {
		return "", nil, err
	}
	options := "-k " + dir + " -c listen_addresses= -c fsync=off"
	if err := command("pg_ctl", "-D", data, "-w", "-l", logFile, "-o", options, "start"); err != nil {
		log, _ := os.ReadFile(filepath.Clean(logFile))
		return "", nil, fmt.Errorf("%w; server log:\n%s", err, log)
	}
	stop := func() error {
		err := command("pg_ctl", "-D", data, "-m", "fast", "-w", "stop")
		return errors.Join(err, os.RemoveAll(dir))
	}
	return address(dir), stop, nil
}

// unprivileged is the credential the server's programs run under: none when the process is not
// root (euid is not 0), else that of the user Unprivileged, since initdb and the server refuse root.
func unprivileged(euid int, lookup func(string) (*user.User, error)) (*syscall.Credential, error) {
	if euid != 0 {
		return nil, nil
	}
	u, err := lookup(Unprivileged)
	if err != nil {
		return nil, fmt.Errorf("the tests run as root, which PostgreSQL refuses, and no user to run it as: %w", err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("user %s: uid %q: %w", Unprivileged, u.Uid, err)
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("user %s: gid %q: %w", Unprivileged, u.Gid, err)
	}
	return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}, nil
}

// address is the connection address of the server whose socket is in dir.
func address(dir string) string {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.User("fingate"),
		Path:     "/postgres",
		RawQuery: url.Values{"host": {dir}, "sslmode": {"disable"}}.Encode(),
	}
	return u.String()
}

// socketDir refuses a folder the server cannot put its socket in: one whose path holds a space
// (the server's options are split on spaces) or makes the socket path too long for the kernel.
func socketDir(dir string) error {
	if strings.ContainsAny(dir, " \t\n") {
		return fmt.Errorf("temporary folder %q holds a space; set TMPDIR to a folder without one", dir)
	}
	if n := len(filepath.Join(dir, socketName)); n > maxSocket {
		return fmt.Errorf("socket path in %q is %d bytes, more than %d; set TMPDIR to a shorter folder", dir, n, maxSocket)
	}
	return nil
}

// binDir is the folder of the PostgreSQL programs: the folder of pg_ctl when it is on PATH, else
// the bin folder of the newest version under root.
func binDir(look func(string) (string, error), root string) (string, error) {
	if p, err := look("pg_ctl"); err == nil {
		return filepath.Dir(p), nil
	}
	found, err := filepath.Glob(filepath.Join(root, "*", "bin", "pg_ctl"))
	if err != nil {
		return "", err
	}
	best, newest := "", -1
	for _, p := range found {
		bin := filepath.Dir(p)
		v, err := strconv.Atoi(filepath.Base(filepath.Dir(bin)))
		if err != nil || v <= newest {
			continue
		}
		best, newest = bin, v
	}
	if best == "" {
		return "", fmt.Errorf("no PostgreSQL programs: pg_ctl is not on PATH and not in %s/<version>/bin", root)
	}
	return best, nil
}

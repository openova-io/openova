// Command db-proxy is the container db-proxy of a session of kind database
// (ADR-0033, ACC-132): it reads the session's dynamic PostgreSQL user from the
// CSI mount, renders PgBouncer's configuration into two files of /tmp (a
// memory volume) that it removes before PgBouncer starts, runs PgBouncer on
// 127.0.0.1:6432, passes it SIGTERM, SIGINT and SIGHUP, and exits with its
// code. It never logs a value of the mount.
//
//	db-proxy -host <cluster>-rw.<namespace>.svc -database <database> -creds <mount>
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/dbproxy"
)

// exitConfig is the exit code of a flag or a mount that is missing or not
// valid (EX_CONFIG).
const exitConfig = 78

const (
	pgbouncer = "/usr/bin/pgbouncer"
	tmpDir    = "/tmp"
)

func main() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	os.Exit(run(os.Args[1:], pgbouncer, tmpDir, os.Stdout, os.Stderr, signals))
}

// run parses args, loads the mount and runs binary; it returns the exit code.
func run(args []string, binary, dir string, stdout, stderr io.Writer, signals <-chan os.Signal) int {
	flags := flag.NewFlagSet("db-proxy", flag.ContinueOnError)
	flags.SetOutput(stderr)
	host := flags.String("host", "", "the service of the cluster's primary, <cluster>-rw.<namespace>.svc")
	database := flags.String("database", "", "the database of the session")
	creds := flags.String("creds", "", "the directory of the CSI mount that holds db-username and db-password")
	if err := flags.Parse(args); err != nil {
		return exitConfig
	}
	if flags.NArg() != 0 || *host == "" || *database == "" || *creds == "" {
		_, _ = fmt.Fprintln(stderr, "db-proxy: the flags -host, -database and -creds are required and no argument is allowed")
		return exitConfig
	}
	user, err := dbproxy.Load(*creds)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "db-proxy: "+err.Error())
		return exitConfig
	}
	config, users, err := dbproxy.Render(dbproxy.Target{Host: *host, Database: *database}, user)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "db-proxy: "+err.Error())
		return exitConfig
	}
	code, err := dbproxy.Run(binary, dir, config, users, stdout, stderr, signals)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "db-proxy: "+err.Error())
		return 1
	}
	if code < 0 {
		return 1
	}
	return code
}

// Command conformance runs the FAPI 1.0 Advanced conformance plan recorded by PRD-040 against
// Keycloak, fingate-api and the sandbox ledger, as the workflow fingate-conformance does.
//
// It has four steps, each a sub-command:
//
//	setup     writes everything the run needs into one folder: the certificates of the servers
//	          and of the suite's clients, the Keycloak realm (built from the chart's realm
//	          profile), the fingate definitions, the client rows of the registrar and the four
//	          plans of the suite with their configuration.
//	register  writes the client rows into the registrar's table, active and ready, as the
//	          registrar does once Keycloak holds the clients.
//	wait      waits until each address answers.
//	run       creates each plan on the conformance suite, runs its modules one after another,
//	          keeps the log of each and the plan's HTML export, and judges the results against
//	          the expectations of PRD-040 (expectations.yaml).
//
// The exit code is 0 when every step succeeded and every plan is as expected, 1 when not and 2
// when the command line is wrong.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

const usage = `usage: conformance setup|register|wait|run [flags]
  setup    --out DIR --realm-profile FILE
  register --out DIR --database-url-file FILE
  wait     [--ca-file FILE] [--timeout D] URL...
  run      --out DIR --suite URL --expectations FILE --evidence DIR [--plans a,b] [--module-timeout D]`

// errUsage marks an error in the command line.
var errUsage = errors.New("usage")

// errRed marks a run that finished with a plan not as expected.
var errRed = errors.New("conformance is not as expected")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "setup":
		err = setupCommand(args[1:], stdout)
	case "register":
		err = registerCommand(ctx, args[1:], stdout)
	case "wait":
		err = waitCommand(ctx, args[1:], stdout)
	case "run":
		err = runCommand(ctx, args[1:], stdout)
	default:
		err = fmt.Errorf("%w: unknown step %q", errUsage, args[0])
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errUsage):
		_, _ = fmt.Fprintf(stderr, "conformance: %v\n%s\n", err, usage)
		return 2
	default:
		_, _ = fmt.Fprintf(stderr, "conformance: %v\n", err)
		return 1
	}
}

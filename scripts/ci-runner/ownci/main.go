// Command ownci is the program of the repository's own CI runner (scripts/ci-runner).
//
//	ownci select  which pull-request workflows and jobs apply to a change, and how each runs
//	ownci queue   posts pending for every selected job before it runs
//	ownci watch   runs act, reads its JSON log, writes one log per job, posts a commit status per job
//	ownci status  posts one commit status
//	ownci gate    posts ci-gate: success only when every other status of the head is success
//	ownci keep    replaces the jobs that succeeded in an earlier try of a workflow by stubs that hand their outputs on
//	ownci earlier  prints the head's earlier results of the workflows a run does not run (restate, watch)
//	ownci supersede  marks the statuses of an old head that have not ended as error "superseded"
//	ownci match   tells whether a path matches a filter pattern of GitHub (for the self-test)
//
// It uses only the standard library; it reads YAML through yq (yq -o=json).
package main

import (
	"errors"
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: ownci select|queue|watch|keep|earlier|status|gate|supersede|match [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "select":
		err = runSelect(os.Args[2:])
	case "watch":
		err = runWatch(os.Args[2:])
	case "queue":
		err = runQueue(os.Args[2:])
	case "status":
		err = runStatus(os.Args[2:])
	case "gate":
		err = runGate(os.Args[2:])
	case "keep":
		err = runKeep(os.Args[2:])
	case "restate":
		err = runRestate(os.Args[2:])
	case "earlier":
		err = runEarlier(os.Args[2:])
	case "results":
		err = runResults(os.Args[2:])
	case "supersede":
		err = runSupersede(os.Args[2:])
	case "match":
		err = runMatch(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if errors.Is(err, errRunAgain) {
		os.Exit(exitRunAgain)
	}
	if errors.Is(err, errRunnerError) {
		os.Exit(exitRunnerError)
	}
	if errors.Is(err, errDiskFull) {
		os.Exit(exitDiskFull)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ownci:", err)
		os.Exit(1)
	}
}

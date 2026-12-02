// Command ownci is the program of the repository's own CI runner (scripts/ci-runner).
//
//	ownci select  which pull-request workflows and jobs apply to a change, and how each runs
//	ownci queue   posts pending for every selected job before it runs
//	ownci watch   runs act, reads its JSON log, writes one log per job, posts a commit status per job
//	ownci status  posts one commit status
//	ownci match   tells whether a path matches a filter pattern of GitHub (for the self-test)
//
// It uses only the standard library; it reads YAML through yq (yq -o=json).
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: ownci select|queue|watch|status|match [flags]")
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
	case "match":
		err = runMatch(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ownci:", err)
		os.Exit(1)
	}
}

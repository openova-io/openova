// Command ownci is the program of the repository's own CI runner (scripts/ci-runner).
//
//	ownci select  which pull-request workflows and jobs apply to a change, and how each runs
//	ownci queue   posts pending for every selected job before it runs
//	ownci watch   runs act, reads its JSON log, writes one log per job, posts a commit status per job
//	ownci unrun   gives every job an ended workflow has not judged the final state error, with the reason (run-pr.sh; unrun.go)
//	ownci ledger  the newest result of each job of a commit, kept on the home machine (ledger.go)
//	ownci settle  ends the wait of a try that died before it had a result (poll.sh; settle.go)
//	ownci skip    takes a selected workflow out of a run and records it: the only jobs ci-gate does not wait for (skip.go)
//	ownci status  posts one commit status
//	ownci gate    posts ci-gate: success only when every job selected for the head has ended green
//	ownci tested  records which workflows of a round were green, on which main, and starts the queue (run-pr.sh; tested.go)
//	ownci merge   the queue: merges what is green on the main it lands on, asks for the second round of the rest (merge.go)
//	ownci supersede  marks an old head as superseded: its ci-gate becomes error
//	ownci match   tells whether a path matches a filter pattern of GitHub (for the self-test)
//	ownci claim   one run of a head at a time across the machines (exit 3: another run holds it)
//	ownci turn    which machine takes the next waiting light workflow, across the machines (light-run.sh; turn.go)
//	ownci fetch-logs  copies logs of another machine here, never over a newer file
//	ownci push-judge  which release workflows of a push of main run, are withheld or wait (run-push.sh);
//	                  -accept marks a refused commit that starts no image build as judged (pushaccept.go)
//	ownci publishes  which workflows publish what a Sovereign pulls; fails when push-run.txt or
//	                 push-secrets.txt does not cover one (publish.go)
//	ownci secrets  which secrets a workflow receives and from which file (run-workflow.sh; exit 2: a file is missing)
//	ownci vars     the variables a workflow receives on a push or dispatch run, and their values (run-workflow.sh; vars.go)
//	ownci timeout  how long one run of a workflow may take: push-run.txt's timeout=, else the machine's (timeout.go)
//	ownci flight   the local flight store in /dev/shm: put, get, end, expire (sovereign-lifecycle.sh, run-workflow.sh, poll.sh; flight.go)
//	ownci chain-judge  may a release go on after this chain of run-push.sh (exit 0: yes; chainjudge.go)
//	ownci standing  one standing installation follows the releases of main in place (poll.sh, run-push.sh, a person; standing.go)
//	ownci night     one installation from zero every night: made, judged, counted, removed (night.go)
//	ownci installs  the install checks of host-jobs.txt, or those a pull request changes the own inputs of (installs.go)
//	ownci main-judge  the long tests on main: which run starts next, which change broke main, is a release held (poll.sh, run-push.sh; mainjudge.go)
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
		fmt.Fprintln(os.Stderr, "usage: ownci select|queue|watch|unrun|ledger|settle|skip|status|gate|tested|merge|supersede|match|claim|turn|fetch-logs|push-judge|publishes|secrets|vars|timeout|flight|night|chain-judge|standing|installs|main-judge|jobs [flags]")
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
	case "unrun":
		err = runUnrun(os.Args[2:])
	case "ledger":
		err = runLedger(os.Args[2:])
	case "settle":
		err = runSettle(os.Args[2:])
	case "skip":
		err = runSkip(os.Args[2:], os.Stdout)
	case "status":
		err = runStatus(os.Args[2:])
	case "gate":
		err = runGate(os.Args[2:])
	case "restate":
		err = runRestate(os.Args[2:])
	case "results":
		err = runResults(os.Args[2:])
	case "tested":
		err = runTested(os.Args[2:])
	case "merge":
		err = runMerge(os.Args[2:])
	case "supersede":
		err = runSupersede(os.Args[2:])
	case "match":
		err = runMatch(os.Args[2:])
	case "claim":
		err = runClaim(os.Args[2:])
	case "turn":
		err = runTurn(os.Args[2:])
	case "fetch-logs":
		err = runFetchLogs(os.Args[2:])
	case "push-judge":
		err = runPushJudge(os.Args[2:])
	case "publishes":
		err = runPublishes(os.Args[2:])
	case "logins":
		os.Exit(runLogins(os.Args[2:], os.Stdout, os.Stderr))
	case "secrets":
		os.Exit(runSecrets(os.Args[2:], os.Stdout, os.Stderr))
	case "vars":
		os.Exit(runVars(os.Args[2:], os.Stdout, os.Stderr))
	case "timeout":
		os.Exit(runTimeout(os.Args[2:], os.Stdout, os.Stderr))
	case "night":
		os.Exit(runNight(os.Args[2:], os.Stdout, os.Stderr))
	case "flight":
		os.Exit(runFlight(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	case "jobs":
		err = runJobs(os.Args[2:])
	case "chain-judge":
		os.Exit(runChainJudge(os.Args[2:], os.Stdout, os.Stderr))
	case "standing":
		os.Exit(runStanding(os.Args[2:], os.Stdout, os.Stderr))
	case "installs":
		os.Exit(runInstalls(os.Args[2:], os.Stdout, os.Stderr))
	case "main-judge":
		os.Exit(runMainJudge(os.Args[2:], os.Stdout, os.Stderr))
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if errors.Is(err, errRunAgain) {
		os.Exit(exitRunAgain)
	}
	if errors.Is(err, errDiskFull) {
		os.Exit(exitDiskFull)
	}
	if errors.Is(err, errClaimHeld) {
		os.Exit(exitClaimHeld)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ownci:", err)
		os.Exit(1)
	}
}

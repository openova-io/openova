package main

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// The verdicts of a release chain; each is the exit code of ownci chain-judge. Only chainGreen
// lets a release go on.
const (
	chainGreen    = 0 // the chain is done and every job of the workflow passed in its latest try
	chainRed      = 1 // the chain stopped, held a cut, or did not run the workflow, or a job did not pass
	chainNoAnswer = 2 // wrong usage, or a file that cannot be read
	chainRunning  = 3 // the chain has not ended: ask again later
	chainUnjudged = 4 // the chain is done, but a job has no result: neither red nor green
)

// judgeChain judges one workflow a chain of run-push.sh was asked to dispatch, from the chain's
// log (one chain per log) and the results.tsv of each run of it. The rows come from the one
// reader of that file (readResults), so a second attempt replaces the first here as it does for
// run-push.sh. It returns the verdict and the lines that say why.
func judgeChain(logPath, wf string) (int, []string, error) {
	lines, err := readLines(logPath)
	if err != nil {
		return chainNoAnswer, nil, err
	}
	var runs, stops []string
	ended, done := false, false
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "not run here: "+wf+" ") {
			stops = append(stops, l)
			continue
		}
		_, said, ok := strings.Cut(l, " run-push: ")
		if !ok {
			continue
		}
		if done { // "chain done" is the last word of a chain
			return chainNoAnswer, nil, fmt.Errorf("%s: more than one chain in the log: %s", logPath, said)
		}
		switch {
		case strings.HasPrefix(said, "dispatch of "+wf+" "):
			i := strings.LastIndex(said, ", run ")
			if i < 0 {
				return chainNoAnswer, nil, fmt.Errorf("%s: a dispatch line without its run folder: %s", logPath, said)
			}
			runs = append(runs, said[i+len(", run "):])
		// The line "HELD, ..." of the moment of the hold is no end: the chain goes on after it.
		case strings.HasPrefix(said, "STOPPED "), strings.HasPrefix(said, "REFUSED "), strings.HasPrefix(said, "JUDGED AGAIN "),
			strings.HasPrefix(said, "ENDED WITH A HELD CUT "):
			stops = append(stops, said)
			ended = true
		case strings.HasPrefix(said, "chain done: "):
			ended, done = true, true
			if strings.HasPrefix(said, "chain done: 0 ") {
				stops = append(stops, said)
			}
		}
	}
	if !ended {
		return chainRunning, []string{"the chain has not ended"}, nil
	}
	if len(runs) == 0 {
		stops = append(stops, "the chain ended without a dispatch of "+wf)
	}

	var bad, open []string
	for _, run := range runs {
		rows, unexpanded, err := readResults(filepath.Join(run, "results.tsv"))
		if err != nil {
			return chainNoAnswer, nil, err
		}
		good := 0
		for _, r := range rows {
			switch {
			case r.Workflow != wf:
			case passed(r.State):
				good++
			default:
				bad = append(bad, r.Context+": "+r.State)
			}
		}
		if len(stops) > 0 { // red already; a run that was stopped early may have no selection
			bad = append(bad, withoutVerdict(rows, unexpanded, nil, wf)...)
			continue
		}
		selected, err := readSelection(filepath.Join(run, "selection.tsv"))
		if err != nil {
			return chainNoAnswer, nil, err
		}
		open = append(open, withoutVerdict(rows, unexpanded, selected, wf)...)
		if good == 0 {
			open = append(open, "no job of "+wf+" passed in the run "+filepath.Base(run))
		}
	}
	switch {
	case len(bad)+len(stops) > 0:
		return chainRed, append(append(bad, open...), stops...), nil
	case len(open) > 0:
		return chainUnjudged, open, nil
	}
	return chainGreen, []string{fmt.Sprintf("every job of %s passed (%d run(s))", wf, len(runs))}, nil
}

// runChainJudge: ownci chain-judge -log <the chain's log> -workflow <file.yaml>. It runs on the
// machine that ran the chain, prints the verdict and its reasons, and ends with the verdict's code.
func runChainJudge(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("chain-judge", flag.ContinueOnError)
	fl.SetOutput(stderr)
	logPath := fl.String("log", "", "the log of one chain (the output of run-push.sh)")
	wf := fl.String("workflow", "", "the workflow file the chain was asked to dispatch")
	if err := fl.Parse(args); err != nil {
		return chainNoAnswer
	}
	if *logPath == "" || *wf == "" || fl.NArg() > 0 {
		_, _ = fmt.Fprintln(stderr, "usage: ownci chain-judge -log F -workflow W")
		return chainNoAnswer
	}
	code, why, err := judgeChain(*logPath, *wf)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "ownci chain-judge:", err)
		return chainNoAnswer
	}
	word := map[int]string{chainGreen: "green", chainRed: "red", chainRunning: "running", chainUnjudged: "unjudged"}[code]
	_, _ = fmt.Fprintf(stdout, "%s: %s\n", word, *wf)
	for _, l := range why {
		_, _ = fmt.Fprintf(stdout, "  %s\n", l)
	}
	return code
}

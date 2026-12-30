package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strconv"
	"strings"
)

// result is one line of a run's results.tsv: the fields below, in their order. The
// watcher of each try of a workflow writes a line "start" (no context, no job) when it begins,
// one line for every terminal state of every job, before it posts the status (a matrix job that
// was never expanded: no context, its job's id), and a line "end" (no context, no job) when the
// try ended green.
type result struct {
	Workflow, Context, State string
	Seconds                  int
	Log                      string
	Try                      int
	Job                      string // the job's id; "" in a line written before ids were written
	Start                    int64  // when the try started (Unix milliseconds); 0 in a line written before that was kept
}

// latestResults is the one reader of results.tsv (run-pr.sh, run-push.sh, run-main.sh and ownci
// restate read through it): for each workflow its latest try (the highest try of its lines), and
// for each context of the workflow the state of its line of that try. A context with no line of
// the latest try is pending: that try has not judged it (it runs, or its watcher ended without a
// word). Once the latest try ended green (its line "end"), a combination that only an earlier try
// had is no row: the matrix is smaller now, for example because the first attempt did that part.
// That holds for a combination that passed or waited for the run again. One that failed was not
// done: its failure stays the row until a later try has a result of that same combination.
// An earlier try's line is history; a line written before tries were numbered is try 0.
// A missing file is no line. A matrix job that was never expanded is no row (readResults).
func latestResults(path string) ([]result, error) {
	rows, _, err := readResults(path)
	return rows, err
}

// readResults is latestResults with, apart from the rows, the matrix jobs whose latest outcome
// came before their matrix was expanded (act skipped the whole job, or never reached it): they
// have an outcome and no name of their own, only the template of one ("report ${{ matrix.p }}").
// The watcher writes such a line without a context, with the job's id; a table written before
// that has the template in it. An outcome of an earlier try counts no more once the latest try
// has any line of the job, and is pending until then.
func readResults(path string) (rows, unexpanded []result, err error) {
	lines, err := readLines(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	latest := map[string]int{}
	start := map[string]int64{}
	contexts := map[string]map[string]bool{}
	cur := map[string]result{}
	var all []result
	for _, l := range lines {
		f := strings.Split(l, "\t")
		if len(f) < 3 {
			continue
		}
		r := result{Workflow: f[0], Context: f[1], State: f[2]}
		if len(f) > 3 {
			r.Seconds, _ = strconv.Atoi(f[3])
		}
		if len(f) > 4 {
			r.Log = f[4]
		}
		if len(f) > 5 {
			r.Try, _ = strconv.Atoi(f[5])
		}
		if len(f) > 6 {
			r.Job = f[6]
		}
		if len(f) > 7 {
			r.Start, _ = strconv.ParseInt(f[7], 10, 64)
		}
		if r.Job != "" && matrixExpr.MatchString(r.Context) {
			r.Context = ""
		}
		if t, ok := latest[r.Workflow]; !ok || r.Try > t {
			latest[r.Workflow], start[r.Workflow] = r.Try, r.Start
		}
		all = append(all, r)
	}
	ended := map[string]bool{} // by workflow: the latest try ended green
	for _, r := range all {
		if r.State == "end" && r.Context == "" && r.Job == "" && r.Try == latest[r.Workflow] {
			ended[r.Workflow] = true
		}
	}
	judged := map[string]result{}   // by workflow and context: the result of the latest try that has one
	unnamed := map[string]result{}  // by workflow and job id, the last line wins
	ranNow := map[string][]string{} // by workflow and job id: the contexts of the latest try
	for _, r := range all {
		id := r.Workflow + "\t" + r.Job
		if r.Job != "" && r.Try == latest[r.Workflow] {
			ranNow[id] = append(ranNow[id], r.Context)
		}
		if r.Context == "" {
			if r.Job != "" {
				unnamed[id] = r
			}
			continue
		}
		if contexts[r.Workflow] == nil {
			contexts[r.Workflow] = map[string]bool{}
		}
		contexts[r.Workflow][r.Context] = true
		if j, ok := judged[r.Workflow+"\t"+r.Context]; r.State != "pending" && (!ok || r.Try >= j.Try) {
			judged[r.Workflow+"\t"+r.Context] = r
		}
		if r.Try == latest[r.Workflow] {
			cur[r.Workflow+"\t"+r.Context] = r
		}
	}
	// A row under the bare name of a job whose combinations ("<name> (<values>)") the latest try
	// judged is the same job before it was expanded.
	bare := map[string]bool{}
	// owed: a context whose job the latest try has no line of (or whose line names no job). The
	// end of that try says nothing about it.
	owed := map[string]bool{}
	for _, r := range all {
		if r.Context == "" {
			continue
		}
		now := ranNow[r.Workflow+"\t"+r.Job]
		if r.Job == "" || len(now) == 0 {
			owed[r.Workflow+"\t"+r.Context] = true
		}
		for _, c := range now {
			if strings.HasPrefix(c, r.Context+" (") {
				bare[r.Workflow+"\t"+r.Context] = true
			}
		}
	}
	for wf, cs := range contexts {
		for c := range cs {
			id := wf + "\t" + c
			j, was := judged[id]
			if r, ok := cur[id]; ok {
				rows = append(rows, r)
			} else if bare[id] {
				continue
			} else if ended[wf] && was && !passed(j.State) {
				rows = append(rows, j)
			} else if owed[id] || !ended[wf] {
				rows = append(rows, result{Workflow: wf, Context: c, State: "pending", Try: latest[wf], Start: start[wf]})
			}
		}
	}
	for id, r := range unnamed {
		if r.Try != latest[r.Workflow] {
			if len(ranNow[id]) > 0 {
				continue
			}
			r.State, r.Try, r.Start = "pending", latest[r.Workflow], start[r.Workflow]
		}
		unexpanded = append(unexpanded, r)
	}
	for _, rs := range [][]result{rows, unexpanded} {
		sort.Slice(rs, func(i, j int) bool {
			a, b := rs[i], rs[j]
			if a.Workflow != b.Workflow {
				return a.Workflow < b.Workflow
			}
			if a.Context != b.Context {
				return a.Context < b.Context
			}
			return a.Job < b.Job
		})
	}
	return rows, unexpanded, nil
}

// withoutVerdict names the jobs of workflow wf (or of all) that no row judges: a matrix job that
// was never expanded and did not pass (act skipped it as a whole: that is a pass), and a selected
// job with no line of the latest try at all. Neither is a pass, so a caller must not go on.
func withoutVerdict(rows, unexpanded []result, selected []selJob, wf string) []string {
	var out []string
	for _, r := range unexpanded {
		if (wf == "" || r.Workflow == wf) && !passed(r.State) {
			out = append(out, fmt.Sprintf("%s: the matrix job %s was not expanded (%s)", r.Workflow, r.Job, r.State))
		}
	}
	judged := append(append([]result{}, rows...), unexpanded...)
	for _, j := range unjudged(selected, judged, wf) {
		out = append(out, fmt.Sprintf("%s: the job %s has no result", j.File, j.ID))
	}
	return out
}

// passed is true for a state that is no failure: success (a skip is written success).
func passed(state string) bool { return state == "success" || state == "skipped" }

// runResults prints the latest results of a run (latestResults), of one workflow with -workflow,
// and on standard error the jobs that have no row to be red (withoutVerdict);
// with -check it ends with exit 1 when one of them did not pass (failure, error or pending).
func runResults(args []string) error {
	fl := flag.NewFlagSet("results", flag.ContinueOnError)
	file := fl.String("file", "", "results.tsv of the run")
	wf := fl.String("workflow", "", "only the jobs of this workflow file")
	check := fl.Bool("check", false, "exit 1 when a job of the latest try did not pass")
	selPath := fl.String("select", "", "with -check: the run's selection; a selected job with no line of its workflow's latest try did not pass")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if *file == "" {
		return fmt.Errorf("usage: ownci results -file results.tsv [-workflow W] [-check]")
	}
	rs, unexpanded, err := readResults(*file)
	if err != nil {
		return err
	}
	bad := 0
	for _, r := range rs {
		if *wf != "" && r.Workflow != *wf {
			continue
		}
		fmt.Printf("%s\t%s\t%s\t%d\t%s\t%d\t%s\n", r.Workflow, r.Context, r.State, r.Seconds, r.Log, r.Try, r.Job)
		if !passed(r.State) {
			bad++
		}
	}
	var selected []selJob
	if *check && *selPath != "" {
		if selected, err = readSelection(*selPath); err != nil {
			return err
		}
	}
	for _, l := range withoutVerdict(rs, unexpanded, selected, *wf) {
		fmt.Fprintln(os.Stderr, "ownci:", l)
		bad++
	}
	if *check && bad > 0 {
		return fmt.Errorf("%d job(s) of the latest try did not pass", bad)
	}
	return nil
}

// unjudged lists the selected jobs (of workflow wf, or of all) that have no line among the
// latest results: a workflow whose only try died before it judged them has no line of them at
// all, and results alone cannot know them. A job's lines are those that name its id (every
// combination of a matrix, whatever gives the matrix: keys or an expression); a line written
// before ids were written counts for the job whose name it is, or begins with "<name> (" (a
// combination) or with the name's text before its first expression.
func unjudged(all []selJob, rs []result, wf string) []selJob {
	var out []selJob
	for _, j := range all {
		if wf != "" && j.File != wf {
			continue
		}
		prefix := j.Name
		if i := strings.Index(prefix, "${{"); i >= 0 {
			prefix = prefix[:i]
		}
		found := false
		for _, r := range rs {
			if r.Workflow != j.File {
				continue
			}
			if r.Job != "" {
				if r.Job == j.ID {
					found = true
					break
				}
				continue
			}
			if r.Context == j.Name || strings.HasPrefix(r.Context, j.Name+" (") ||
				(prefix != j.Name && prefix != "" && strings.HasPrefix(r.Context, prefix)) {
				found = true
				break
			}
		}
		if !found {
			out = append(out, j)
		}
	}
	return out
}

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// handLine is one job that runs only on a start by hand (host-jobs.txt, third word "hand"), as
// ownci hand prints it for a change: a tab-separated line of these fields, none empty.
type handLine struct {
	Workflow string // the workflow file
	JobID    string // the job's id
	Context  string // its status context: the job's name, its id when it has none
	Need     string // required (ci-gate waits for a start by hand of it) or optional
	Command  string // the command that starts it by hand on the pull request's head
	Why      string // the reason for Need
}

func (h handLine) String() string {
	return strings.Join([]string{h.Workflow, h.JobID, h.Context, h.Need, h.Command, h.Why}, "\t")
}

func parseHandLine(l string) (handLine, bool) {
	f := strings.Split(l, "\t")
	if len(f) != 6 {
		return handLine{}, false
	}
	return handLine{Workflow: f[0], JobID: f[1], Context: f[2], Need: f[3], Command: f[4], Why: f[5]}, true
}

// handCommand is the command that starts one job by hand on the head of a pull request, as root
// on a machine of the runner (dispatch.sh): what the status of a required job names.
func handCommand(wf, job, pr string) string {
	return fmt.Sprintf("OWNCI_DISPATCH=%s OWNCI_DISPATCH_JOB=%s sh /opt/ownci/src/run-pr.sh %s", wf, job, pr)
}

// pathsLine is the line of a job's step decide that names the paths the job is for:
// paths='<extended regular expression>', which the step itself matches the changed paths
// against with grep -E (handover-hermetic of conformance-local.yaml).
var pathsLine = regexp.MustCompile(`(?m)^[ \t]*paths='([^']+)'[ \t]*$`)

// handPaths reads, from a workflow in JSON (yq -o=json), the name of the job and the paths it is
// for: the line paths='...' of the run of its step with the id decide. The workflow is the one
// place the list is written; the job's own step and the runner read the same line.
func handPaths(raw []byte, id string) (string, *regexp.Regexp, error) {
	var wf struct {
		Jobs map[string]struct {
			Name  string `json:"name"`
			Steps []struct {
				ID  string `json:"id"`
				Run string `json:"run"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(raw, &wf); err != nil {
		return id, nil, err
	}
	j, ok := wf.Jobs[id]
	if !ok {
		return id, nil, errNoHandJob
	}
	name := j.Name
	if name == "" || strings.Contains(name, "${{") {
		name = id
	}
	for _, s := range j.Steps {
		if s.ID != "decide" {
			continue
		}
		m := pathsLine.FindStringSubmatch(s.Run)
		if m == nil {
			return name, nil, fmt.Errorf("its step decide has no line paths='...'")
		}
		re, err := regexp.Compile(m[1])
		if err != nil {
			return name, nil, fmt.Errorf("its paths: %w", err)
		}
		return name, re, nil
	}
	return name, nil, fmt.Errorf("the job %s has no step with the id decide", id)
}

var errNoHandJob = errors.New("no such job")

// handJob judges one job of a start by hand for a change. Required when a changed path matches
// its paths, and when its paths cannot be read (a change that hides them must not end the
// requirement); optional when none matches, or when the checkout has no such workflow or job
// (nothing to start).
func handJob(repo, wf, id string, changed []string, pr string) handLine {
	h := handLine{Workflow: wf, JobID: id, Context: id, Need: "required", Command: handCommand(wf, id, pr)}
	path := filepath.Join(repo, ".github", "workflows", wf)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		h.Need, h.Why = "optional", "the checkout has no workflow "+wf
		return h
	}
	raw, err := yqJSON(path)
	if err != nil {
		h.Why = "its paths could not be read: " + oneLine(err.Error())
		return h
	}
	name, re, err := handPaths(raw, id)
	h.Context = name
	if errors.Is(err, errNoHandJob) {
		h.Need, h.Why = "optional", wf+" has no job "+id
		return h
	}
	if err != nil {
		h.Why = "its paths could not be read: " + oneLine(err.Error())
		return h
	}
	for _, c := range changed {
		if re.MatchString(c) {
			h.Why = "the change touches " + c
			return h
		}
	}
	h.Need, h.Why = "optional", "the change touches none of its paths"
	return h
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// runHand prints, for the changed paths of a pull request, one line per job that runs only on a
// start by hand (host-jobs.txt "<workflow file> <job id> hand"): whether ci-gate requires a start
// by hand of it, and the command that starts it (handLine). run-pr.sh writes such a job's status
// from it (dispatch.sh hand_timer) and ci-gate reads it (gate -hand).
func runHand(args []string) error {
	fs := flag.NewFlagSet("hand", flag.ContinueOnError)
	repo := fs.String("repo", ".", "checkout of the repository: the workflows are read from it")
	changedFile := fs.String("changed", "", "file with the changed paths of the pull request, one per line")
	hostFile := fs.String("host-jobs", "", "host-jobs.txt: its lines whose third word is hand")
	pr := fs.String("pr", "", "the pull request, named in the command that starts a job by hand")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *hostFile == "" || *pr == "" {
		return fmt.Errorf("usage: ownci hand -repo D -changed F -host-jobs F -pr N")
	}
	changed, err := readLines(*changedFile)
	if err != nil {
		return err
	}
	lines, err := readLines(*hostFile)
	if err != nil {
		return err
	}
	for _, l := range lines {
		if f := strings.Fields(l); len(f) >= 3 && f[2] == "hand" {
			fmt.Println(handJob(*repo, f[0], f[1], changed, *pr).String())
		}
	}
	return nil
}

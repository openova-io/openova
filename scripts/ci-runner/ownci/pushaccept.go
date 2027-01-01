package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// ownci push-judge -accept <commit> -by <name> -reason <text> (FND-715) marks a commit the check of
// release-owned lines refused as judged by a person. A refused commit that starts an image build is
// closed by to-rerun, which builds what was withheld. One that starts none has nothing to run again,
// so without a mark it would hold every later cut.
//
// The mark says that a person has judged the commit, never that an image is built. So a commit whose
// own paths select a workflow of push-run.txt cannot be marked, and every judgment of a push reads
// the paths again: a mark on such a commit, however it came there, changes nothing. What a commit
// selects is read from its own paths and not from what this push runs, because a [skip ci] push runs
// no build at all.
//
// <ci>/push/refused/<commit>.json is the refusal, written by push-judge; <commit>.judged.json beside
// it is the mark. Two files, so a chain that judges the commit again never writes over a mark.

type refusedCommit struct {
	Why    string   // the check's own words
	Builds []string // the workflows of push-run.txt the commit's own paths select
}

type personsJudgment struct {
	By, Reason string
	At         time.Time
}

func refusalPath(ci, commit string) string {
	return filepath.Join(ci, "push", "refused", commit+".json")
}

func judgmentPath(ci, commit string) string {
	return filepath.Join(ci, "push", "refused", commit+".judged.json")
}

// buildsOf is the workflows push mode runs that the commit's own paths select, but for the check.
// An error means that nobody knows.
func buildsOf(a judgeArgs, commit string, rng pushRange) ([]string, error) {
	paths, in := rng.paths[commit]
	if !in {
		return nil, fmt.Errorf("%s is not in the commits of the push", commit)
	}
	list := filepath.Join(a.here, "push-run.txt")
	f, err := os.Open(filepath.Clean(list))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	run, err := parseRunList(f, list)
	if err != nil {
		return nil, err
	}
	selected, err := pushJudgeSelect(filepath.Join(a.run, "src"), paths, a.here)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range run.runs {
		if r.workflow != pushCheckWorkflow && slices.Contains(selected, r.workflow) {
			out = append(out, r.workflow)
		}
	}
	return out, nil
}

// noteRefusals records each refused commit and says how a person closes one that starts no build.
func noteRefusals(a judgeArgs, refused []string, why map[string]string, rng pushRange) error {
	for _, c := range refused {
		builds, err := buildsOf(a, c, rng)
		if err != nil {
			logPush("what the refused commit %s starts could not be read, so it cannot be marked as judged yet: %v", c, err)
			continue
		}
		if err := writeJSON(refusalPath(a.ci, c), refusedCommit{Why: why[c], Builds: builds}); err != nil {
			return err
		}
		if len(builds) == 0 {
			logPush("the refused commit %s starts no image build and holds the next release until a person has judged it: ownci push-judge -accept %s -by '<name>' -reason '<why>'", c, c)
		}
	}
	return nil
}

// notAccepted is the commits without those a person has judged and that start no image build.
func notAccepted(a judgeArgs, commits []string, rng pushRange, rangeErr error) []string {
	var out []string
	for _, c := range commits {
		j, err := readJudgment(a.ci, c)
		if errors.Is(err, fs.ErrNotExist) {
			out = append(out, c)
			continue
		}
		var builds []string
		if err = errors.Join(err, rangeErr); err == nil {
			builds, err = buildsOf(a, c, rng)
		}
		switch {
		case err != nil:
			logPush("the mark of %s does not count: %v", c, err)
			out = append(out, c)
		case len(builds) > 0:
			logPush("the mark of %s does not count: the commit starts %s", c, strings.Join(builds, " "))
			out = append(out, c)
		default:
			logPush("ACCEPTED %s: judged by %s at %s: %s", c, j.By, j.At.UTC().Format(time.RFC3339), j.Reason)
		}
	}
	return out
}

func readJudgment(ci, commit string) (personsJudgment, error) {
	var j personsJudgment
	if err := readJSON(judgmentPath(ci, commit), &j); err != nil {
		return j, err
	}
	if j.By == "" || j.Reason == "" {
		return j, fmt.Errorf("%s names nobody or no reason", judgmentPath(ci, commit))
	}
	return j, nil
}

// acceptCommit writes the mark of a refused commit that starts no image build.
func acceptCommit(ci, commit, by, reason string) (string, error) {
	by, reason = strings.TrimSpace(by), strings.TrimSpace(reason)
	if !isCommitID(commit) || by == "" || reason == "" || strings.ContainsAny(by+reason, "\r\n") {
		return "", fmt.Errorf("usage: ownci push-judge -accept <full commit id> -by <name> -reason <one line> [-ci <dir>]")
	}
	var r refusedCommit
	if err := readJSON(refusalPath(ci, commit), &r); errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("no push check has refused %s on this runner: there is nothing to judge", commit)
	} else if err != nil {
		return "", err
	}
	if len(r.Builds) > 0 {
		return "", fmt.Errorf("%s starts %s: it holds the release until they have run, so no mark is written; once the commit is judged, the to-rerun of the newest chain runs them", commit, strings.Join(r.Builds, " "))
	}
	if j, err := readJudgment(ci, commit); err == nil {
		return "", fmt.Errorf("%s was judged already, by %s at %s: %s", commit, j.By, j.At.UTC().Format(time.RFC3339), j.Reason)
	}
	if err := writeJSON(judgmentPath(ci, commit), personsJudgment{By: by, Reason: reason, At: pushJudgeNow().UTC()}); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s is marked as judged by %s: %s\nthe check had refused it: %s\nit starts no image build, so it no longer holds a release: the next batch is cut once its own builds are green", commit, by, reason, r.Why), nil
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// writeJSON puts the file in place whole: a chain may read it at any moment.
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := writeLine(path+".new", string(b)); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

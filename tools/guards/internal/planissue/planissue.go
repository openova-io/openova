// Package planissue makes the row of a new task from its issue (docs/PROTOCOL.md 12.2, step 1).
//
// An issue that uses the form .github/ISSUE_TEMPLATE/task.md says the title, the size, what
// the task waits for and what it delivers. One run reads the open issues, gives each one the
// next free identifier of its area, commits one file docs/ledger/plan/issues/<ID>.yaml per
// issue to main and writes the identifier in front of the title of the issue. scripts/plan.py
// reads these files beside docs/ledger/plan.yaml.
//
// Identifiers are given in one place, the head of main, by optimistic concurrency: the rows are
// worked out from the main that was just fetched, and the push is a compare-and-swap, because
// the remote refuses it when main has moved. Then everything is worked out again from the new
// main. So two runs at the same time never give one identifier twice, and never make two rows
// of one issue: a row records the number of its issue.
//
// A row goes to main without a check round, and what is on main stays public for good. So the
// program judges the file of a row itself, before it commits it, by the checks of the round
// that hold confidential words out of the tree (words.go, and ownliteral in form.go).
//
// Every step can be repeated. A run that was cut after its push leaves an issue without its
// identifier, and the next run writes it.
package planissue

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// Issue is an open issue of the repository.
type Issue struct {
	Number int
	Title  string
	Body   string
	Author string
}

// Host is the code host as far as the program needs it.
type Host interface {
	OpenIssues() ([]Issue, error)
	// MayWrite says whether this person or program has write access to the repository.
	MayWrite(login string) (bool, error)
	// Comments returns the comments of an issue, oldest first.
	Comments(issue int) ([]string, error)
	Comment(issue int, text string) error
	SetTitle(issue int, title string) error
}

const (
	mainRef  = "refs/remotes/origin/main"
	attempts = 10
	// mark begins every answer, so that the program finds its own.
	mark = "<!-- plan-issue -->"
	// refusal is the one answer, whatever is wrong. The issue and its earlier texts are public,
	// so an answer that gives a reason would tell a stranger that a confidential word stands
	// there, and so would one that gives the reason for every other fault.
	refusal = mark + "\nNo row of the plan could be made from the text of this issue as it stands.\n\n" +
		"The hints in the form \"New task\" say what belongs below each heading. If the text follows them, ask the maintainers of this repository. " +
		"The next run reads the issue again."
)

// Program makes the rows. Dir is a checkout with the whole history of main; its work tree and
// its branches are not touched. The committer is the one Git is told by its configuration or
// its environment.
type Program struct {
	Dir  string
	Host Host
	Log  io.Writer

	beforePush func() // a test moves main here
}

// Run handles every open issue once. What fails for one issue does not hold back another; the
// failures are returned together. Without the names it must hold out of main it does nothing.
func (p Program) Run() error {
	if _, err := partnerLines(""); err != nil {
		return err
	}
	open, failed := p.fromForm()
	if len(open) == 0 {
		return failed
	}
	rows, _, err := p.makeRows(open) // the reasons stay in here: the log of a run can be public too
	if err != nil {
		return errors.Join(failed, err)
	}
	for _, i := range open {
		if id := rows[i.Number]; id != "" {
			err = p.name(i, id)
		} else {
			err = p.answer(i)
		}
		failed = errors.Join(failed, err)
	}
	return failed
}

// fromForm returns the open issues that use the form and whose author has write access, in the
// order in which they were opened.
func (p Program) fromForm() ([]Issue, error) {
	all, err := p.Host.OpenIssues()
	if err != nil {
		return nil, err
	}
	var out []Issue
	may := map[string]bool{}
	for _, i := range all {
		if !usesForm(i.Body) {
			continue
		}
		if _, asked := may[i.Author]; !asked {
			ok, e := p.Host.MayWrite(i.Author)
			if e != nil {
				err = errors.Join(err, fmt.Errorf("issue #%d: %w", i.Number, e))
				continue
			}
			may[i.Author] = ok
		}
		if !may[i.Author] {
			p.say("issue #%d: its author has no write access, no row is made", i.Number)
			continue
		}
		out = append(out, i)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Number < out[b].Number })
	return out, err
}

// makeRows brings the missing rows to main. It returns the identifier of each issue that has a
// row, and what is wrong with each other one.
func (p Program) makeRows(open []Issue) (map[int]string, map[int][]string, error) {
	for n := 0; n < attempts; n++ {
		if _, err := p.git(nil, "", "fetch", "--quiet", "origin", "+refs/heads/main:"+mainRef); err != nil {
			return nil, nil, err
		}
		base, err := p.git(nil, "", "rev-parse", mainRef)
		if err != nil {
			return nil, nil, err
		}
		pl, err := p.planAt(base)
		if err != nil {
			return nil, nil, err
		}
		files, made, faults := map[string]string{}, []string(nil), map[int][]string{}
		for _, i := range open {
			if pl.rows[i.Number] != "" {
				continue
			}
			t, wrong := parse(i.Number, i.Body)
			if wrong == nil {
				var id, row string
				if id, row, wrong = pl.add(t); wrong == nil {
					if wrong, err = refuse(row); err != nil {
						return nil, nil, err
					}
					if wrong != nil {
						pl.forget(id, i.Number)
						faults[i.Number] = wrong
						continue
					}
					files[rowsDir+"/"+id+".yaml"] = row
					made = append(made, fmt.Sprintf("%s from issue #%d", id, i.Number))
				}
			}
			if wrong != nil {
				faults[i.Number] = wrong
			}
		}
		if len(made) == 0 {
			return pl.rows, faults, nil
		}
		commit, err := p.commit(base, files, "docs(plan): "+strings.Join(made, ", "))
		if err != nil {
			return nil, nil, err
		}
		if p.beforePush != nil {
			p.beforePush()
		}
		_, refused := p.git(nil, "", "push", "--quiet", "origin", commit+":refs/heads/main")
		if refused == nil {
			p.say("%s", strings.Join(made, "\n"))
			return pl.rows, faults, nil
		}
		// main has moved: work everything out again. Any other refusal would only come back.
		now, err := p.git(nil, "", "ls-remote", "origin", "refs/heads/main")
		if err != nil || strings.HasPrefix(now, base) {
			return nil, nil, errors.Join(refused, err)
		}
	}
	return nil, nil, fmt.Errorf("main moved before each of %d pushes; no row was made", attempts)
}

func (p Program) planAt(base string) (*plan, error) {
	if shallow, err := p.git(nil, "", "rev-parse", "--is-shallow-repository"); err != nil || shallow != "false" {
		return nil, errors.Join(errors.New("the whole history of main must be here, it says which identifiers were given: git fetch --unshallow"), err)
	}
	file, err := p.git(nil, "", "show", base+":"+planFile)
	if err != nil {
		return nil, err
	}
	rows, err := p.git(nil, "", "grep", "-E", "^(issue|dropped): ", base, "--", rowsDir)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 { // no line matches: there is no row yet
		rows, err = "", nil
	}
	if err != nil {
		return nil, err
	}
	log, err := p.git(nil, "", "log", "--format=%B", base)
	if err != nil {
		return nil, err
	}
	return readPlan(file, rows, log)
}

// commit makes a commit on base that adds the files, with an index of its own.
func (p Program) commit(base string, files map[string]string, message string) (string, error) {
	dir, err := os.MkdirTemp("", "plan-issue-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	if _, err := p.git(env, "", "read-tree", base); err != nil {
		return "", err
	}
	for path, text := range files {
		blob, err := p.git(env, text, "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		if _, err := p.git(env, "", "update-index", "--add", "--cacheinfo", "100644,"+blob+","+path); err != nil {
			return "", err
		}
	}
	tree, err := p.git(env, "", "write-tree")
	if err != nil {
		return "", err
	}
	return p.git(env, message+"\n", "commit-tree", "-p", base, "-F", "-", tree)
}

// name writes the identifier in front of the title of the issue.
func (p Program) name(i Issue, id string) error {
	if i.Title == id || strings.HasPrefix(i.Title, id+" ") {
		return nil
	}
	title := i.Title
	if t, wrong := parse(i.Number, i.Body); wrong == nil {
		title = t.title
	}
	return p.Host.SetTitle(i.Number, id+" "+title)
}

// answer says on the issue that it has no row, once.
func (p Program) answer(i Issue) error {
	comments, err := p.Host.Comments(i.Number)
	if err != nil {
		return err
	}
	for n := len(comments) - 1; n >= 0; n-- {
		if last := strings.TrimSpace(strings.ReplaceAll(comments[n], "\r\n", "\n")); strings.HasPrefix(last, mark) {
			if last == refusal {
				return nil
			}
			break
		}
	}
	p.say("issue #%d: no row could be made from its text", i.Number)
	return p.Host.Comment(i.Number, refusal)
}

func (p Program) say(format string, args ...any) { _, _ = fmt.Fprintf(p.Log, format+"\n", args...) }

// git runs Git in the checkout and returns what it printed, without the last line break.
func (p Program) git(env []string, stdin string, args ...string) (string, error) {
	cmd := exec.Command("git", args...) // #nosec G204 -- no argument holds a text of an issue
	cmd.Dir, cmd.Env, cmd.Stdin = p.Dir, append(os.Environ(), env...), strings.NewReader(stdin)
	var out, log bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &log
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(log.String()))
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

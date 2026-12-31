package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The build of an image whose chart holds an empty quoted tag (products/fingate/chart/values.yaml:
// tag: "") writes its commit into the tag; hold takes that move as a pin, in double and in single
// quotes and with a trailing comment.
func TestHoldPinsAnEmptyQuotedTag(t *testing.T) {
	const site = "services/a/values.yaml"
	for _, c := range []struct{ name, from, to string }{
		{"double quotes", `tag: ""`, `tag: "abc1234"`},
		{"single quotes", `tag: ''`, `tag: 'abc1234'`},
		{"a trailing comment", `tag: "" # the build writes the commit`, `tag: "abc1234" # the build writes the commit`},
	} {
		t.Run(c.name, func(t *testing.T) {
			setGitEnv(t)
			origin, work := scratchRemote(t)
			writeFile(t, work, site, "image:\n  "+c.from+"\nname: a\n")
			commitAll(t, work, "a service")
			mustGit(t, work, "push", "--quiet", "origin", "main")
			writeFile(t, work, site, "image:\n  "+c.to+"\nname: a\n")
			var out, log bytes.Buffer
			if code := run([]string{"hold", "-workflow", testWorkflow, "-source", "HEAD", "-repo", work, "-message", "deploy: a", "-time", "2026-12-18T00:00:00Z", "--", site}, &out, &log); code != 0 {
				t.Fatalf("hold = %d, want 0\n%s", code, log.String())
			}
			_, held, err := fetchPending(gitRepo{dir: work}, "origin")
			if err != nil || len(held.pins) != 1 || held.pins[0].From != "  "+c.from || held.pins[0].Value != "  "+c.to {
				t.Fatalf("release/pending holds %+v (%v), want the one move %q -> %q", held.pins, err, c.from, c.to)
			}
			if got := mustGit(t, work, "ls-remote", origin, pendingRef); got == "" {
				t.Error("hold wrote no release/pending")
			}
		})
	}
}

// An empty quoted value is a slot for a version value and nothing else: a bare empty value (YAML
// null) holds no slot, a name is not a version value, and a moved key is more than a value. Each is
// refused (exit 1) and release/pending is not written.
func TestHoldRefusesMoreThanAnEmptyValueMoved(t *testing.T) {
	const site = "services/a/values.yaml"
	for _, c := range []struct{ name, from, to string }{
		{"a bare empty value", "tag:", `tag: "abc1234"`},
		{"a name into the slot", `tag: ""`, `tag: "latest"`},
		{"a moved key", `tag: ""`, `image: "abc1234"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			setGitEnv(t)
			origin, work := scratchRemote(t)
			writeFile(t, work, site, c.from+"\nname: a\n")
			commitAll(t, work, "a service")
			mustGit(t, work, "push", "--quiet", "origin", "main")
			writeFile(t, work, site, c.to+"\nname: a\n")
			var out, log bytes.Buffer
			if code := run([]string{"hold", "-workflow", testWorkflow, "-source", "HEAD", "-repo", work, "-message", "deploy: a", "-time", "2026-12-18T00:00:00Z", "--", site}, &out, &log); code != 1 {
				t.Errorf("hold = %d, want the refusal 1\n%s", code, log.String())
			}
			if !strings.Contains(log.String(), "more than a version value moved") {
				t.Errorf("the refusal does not say why:\n%s", log.String())
			}
			if got := mustGit(t, work, "ls-remote", origin, pendingRef); got != "" {
				t.Errorf("a refused hold wrote release/pending: %s", got)
			}
		})
	}
}

// valueRow is a row of testdata/value-lines.txt.
type valueRow struct{ verdict, before, after string }

func valueRows(t *testing.T) []valueRow {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "value-lines.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var rows []valueRow
	s := bufio.NewScanner(bytes.NewReader(b))
	for s.Scan() {
		line := s.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) != 3 {
			t.Fatalf("testdata/value-lines.txt: %q is not <verdict> TAB <before> TAB <after>", line)
		}
		rows = append(rows, valueRow{parts[0], parts[1], parts[2]})
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

// lineVerdict is what hold reads in the move before -> after of one line: refused (movedPins:
// "more than a version value moved"), moved (a pin), or same.
func lineVerdict(before, after string) string {
	if masked(before) != masked(after) {
		return "refused"
	}
	bb, ab := body(before), body(after)
	bt, at := tokens(bb), tokens(ab)
	for i := range bt {
		if bb[bt[i].start:bt[i].end] != ab[at[i].start:at[i].end] {
			return "moved"
		}
	}
	return "same"
}

// asChartVersion writes the line of a row as the top-level version: line of a chart, the value the
// Python tool judges (its rule R1): the row's key becomes version: and the indent goes; the value
// and the comment stay as they are.
func asChartVersion(line, key string) string {
	line = strings.TrimLeft(line, " ")
	if strings.HasPrefix(line, key) {
		return "version:" + strings.TrimPrefix(line, key)
	}
	return line
}

// The two tools that judge a release-owned line read every row of testdata/value-lines.txt the
// same way: release-cut's same is the Python tool's same, its moved and refused the Python tool's
// changed. Each empty or quoted form is a row: empty double quotes, empty single quotes, a bare
// empty value, a trailing comment. The Python tool reads each row through its own pr command: the
// row's lines are the version: of a chart before and after a commit.
func TestValueLinesBothTools(t *testing.T) {
	rows := valueRows(t)
	for _, r := range rows {
		if got := lineVerdict(r.before, r.after); got != r.verdict {
			t.Errorf("release-cut reads %q -> %q as %s, want %s", r.before, r.after, got, r.verdict)
		}
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Fatal("python3 is not on PATH: the Python tool cannot be compared")
	}
	setGitEnv(t)
	_, work := scratchRemote(t)
	chart := func(i int) string { return fmt.Sprintf("platform/row%02d/chart/Chart.yaml", i) }
	keys := make([]string, len(rows))
	for i, r := range rows {
		b := strings.TrimLeft(r.before, " ")
		keys[i] = b[:strings.Index(b, ":")+1]
		before, after := asChartVersion(r.before, keys[i]), asChartVersion(r.after, keys[i])
		if got := lineVerdict(before, after); got != r.verdict {
			t.Fatalf("release-cut reads the chart lines %q -> %q of row %q -> %q as %s, want %s", before, after, r.before, r.after, got, r.verdict)
		}
		writeFile(t, work, chart(i), "apiVersion: v2\nname: row\n"+before+"\n")
	}
	base := commitAll(t, work, "before")
	for i, r := range rows {
		writeFile(t, work, chart(i), "apiVersion: v2\nname: row\n"+asChartVersion(r.after, keys[i])+"\n")
	}
	commitAll(t, work, "after")
	cmd := exec.Command("python3", filepath.Join(repoRoot(t), "scripts", "check-release-owned-lines.py"), "pr", "--base", base) // #nosec G204 -- the repository's own tool on the test's own scratch repository
	cmd.Dir = work
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		t.Fatalf("check-release-owned-lines.py pr: %v\n%s", err, out)
	}
	for i, r := range rows {
		py, want := "same", "same"
		if strings.Contains(string(out), "REFUSED R1 "+chart(i)+": ") {
			py = "changed"
		}
		if r.verdict != "same" {
			want = "changed"
		}
		if py != want {
			t.Errorf("%q -> %q: release-cut reads %s, the Python tool %s\n%s", r.before, r.after, r.verdict, py, out)
		}
	}
}

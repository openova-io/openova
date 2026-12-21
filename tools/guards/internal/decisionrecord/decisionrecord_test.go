package decisionrecord

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// gitIn runs git in dir with no user or system configuration and no hooks.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_CONFIG_COUNT=4",
		"GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=t",
		"GIT_CONFIG_KEY_1=user.email", "GIT_CONFIG_VALUE_1=t@example.invalid",
		"GIT_CONFIG_KEY_2=commit.gpgsign", "GIT_CONFIG_VALUE_2=false",
		"GIT_CONFIG_KEY_3=core.hooksPath", "GIT_CONFIG_VALUE_3=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, p, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAtReadsTheRecordsOfARevision(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	write(t, filepath.Join(dir, "README.md"), "no records yet\n")
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "no records")
	empty := gitIn(t, dir, "rev-parse", "HEAD")

	write(t, filepath.Join(dir, Dir, "0001-first.md"), "# ADR-0001 — first\n\nStatus: Accepted  \r\nUnfreezes: a\nUnfreezes: b\n")
	write(t, filepath.Join(dir, Dir, "0002-second.md"), "# ADR-0002 — second\n\nStatus: Proposed\n")
	write(t, filepath.Join(dir, Dir, "README.md"), "Status: Accepted\n")
	write(t, filepath.Join(dir, Dir, "0003-notes.txt"), "Status: Accepted\n")
	write(t, filepath.Join(dir, Dir, "0004-nested", "0004-x.md"), "Status: Accepted\n")
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "records")

	got, err := At(dir, empty, "")
	if err != nil || len(got) != 0 {
		t.Fatalf("a revision without %s: got %v, %v; want no record and no error", Dir, got, err)
	}

	all, err := At(dir, "HEAD", "")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, r := range all {
		paths = append(paths, r.Path+"="+r.Num)
	}
	want := []string{Dir + "/0001-first.md=0001", Dir + "/0002-second.md=0002"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("every record: got %v, want %v (no README, no .txt, nothing in a subfolder)", paths, want)
	}

	one, err := At(dir, "HEAD", "0002")
	if err != nil || len(one) != 1 || one[0].Path != Dir+"/0002-second.md" {
		t.Fatalf("number 0002: got %v, %v", one, err)
	}
	none, err := At(dir, "HEAD", "0009")
	if err != nil || len(none) != 0 {
		t.Fatalf("number 0009: got %v, %v; want none", none, err)
	}

	first := all[0]
	if !Holds(first.Lines, "Status: Accepted") {
		t.Errorf("the trailing space and carriage return of a line are removed: %q", first.Lines)
	}
	if !first.Accepted() || all[1].Accepted() {
		t.Errorf("Accepted: 0001 %v (want true), 0002 %v (want false)", first.Accepted(), all[1].Accepted())
	}
	if got := first.Values("Unfreezes"); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("Values(Unfreezes) = %v, want [a b]", got)
	}
	if got := first.Values("Status"); !reflect.DeepEqual(got, []string{"Accepted"}) {
		t.Errorf("Values(Status) = %v, want [Accepted]", got)
	}
	if got := first.Values("Retires-Check"); got != nil {
		t.Errorf("Values of a field the record does not hold = %v, want none", got)
	}

	if _, err := At(dir, "no-such-revision", ""); err == nil {
		t.Error("a revision git does not know must be an error")
	}
}

func TestHoldsMatchesAWholeLineOnly(t *testing.T) {
	lines := []string{"Status: Accepted", " Unfreezes: x", "Unfreezes: xy"}
	for _, c := range []struct {
		want string
		ok   bool
	}{
		{"Status: Accepted", true},
		{"Unfreezes: x", false}, // indented
		{"Unfreezes: xy", true},
		{"Status: Accept", false},
	} {
		if got := Holds(lines, c.want); got != c.ok {
			t.Errorf("Holds(%q) = %v, want %v", c.want, got, c.ok)
		}
	}
	r := Record{Lines: []string{" Status: Accepted", "Status:Accepted"}}
	if r.Accepted() {
		t.Error("a Status line that is indented or lacks the space is not accepted")
	}
	if got := r.Values("Status"); got != nil {
		t.Errorf("Values reads a field only at the start of a line with its space: got %v", got)
	}
}

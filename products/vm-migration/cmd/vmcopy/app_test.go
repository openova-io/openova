package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// vmcopy runs the command line args on a and returns its exit code, stdout
// and stderr.
func vmcopy(t *testing.T, a *app, args ...string) (int, string, string) {
	t.Helper()
	return vmcopyCtx(context.Background(), t, a, args...)
}

func vmcopyCtx(ctx context.Context, t *testing.T, a *app, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := a.run(ctx, args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// TestRunNeedsItsWriters: a run without its standard output or its standard
// error stops at once with a usage exit, so an answer line never goes to a
// writer that discards it.
func TestRunNeedsItsWriters(t *testing.T) {
	var stderr bytes.Buffer
	if code := newApp().run(context.Background(), []string{"bogus"}, nil, &stderr); code != exitUsage {
		t.Fatalf("no standard output: exit %d, want %d", code, exitUsage)
	}
	if want := "vmcopy: the run has no standard output for its answer line\n"; stderr.String() != want {
		t.Fatalf("no standard output: stderr %q, want %q", stderr.String(), want)
	}
	var stdout bytes.Buffer
	if code := newApp().run(context.Background(), []string{"help"}, &stdout, nil); code != exitUsage {
		t.Fatalf("no standard error: exit %d, want %d", code, exitUsage)
	}
	if stdout.Len() != 0 {
		t.Fatalf("no standard error: stdout %q, want none", stdout.String())
	}
}

// readResult reads the result a command wrote, refusing any field the result
// format does not have.
func readResult(t *testing.T, path string) result.Result {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read the result: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var r result.Result
	if err := dec.Decode(&r); err != nil {
		t.Fatalf("decode the result %s: %v", raw, err)
	}
	if r.Schema != result.Schema {
		t.Fatalf("schema %q, want %q", r.Schema, result.Schema)
	}
	if r.Seconds < 0 {
		t.Fatalf("seconds %v, want 0 or more", r.Seconds)
	}
	return r
}

func wantError(t *testing.T, r result.Result, reason result.Reason, parts ...string) {
	t.Helper()
	if r.OK {
		t.Fatalf("ok is true, want a %s failure", reason)
	}
	if r.Error == nil {
		t.Fatalf("no error in %+v, want %s", r, reason)
	}
	if r.Error.Reason != reason {
		t.Fatalf("reason %s (%s), want %s", r.Error.Reason, r.Error.Message, reason)
	}
	for _, p := range parts {
		if !strings.Contains(r.Error.Message, p) {
			t.Fatalf("message %q lacks %q", r.Error.Message, p)
		}
	}
}

func TestHelpListsTheThreeCommands(t *testing.T) {
	for _, arg := range []string{"--help", "-h", "help"} {
		code, stdout, stderr := vmcopy(t, newApp(), arg)
		if code != exitOK {
			t.Fatalf("%s: exit %d, want 0", arg, code)
		}
		if stderr != "" {
			t.Fatalf("%s: stderr %q, want none", arg, stderr)
		}
		got := regexp.MustCompile(`(?m)^  (sync|fetch|convert) `).FindAllStringSubmatch(stdout, -1)
		if len(got) != 3 || got[0][1] != "sync" || got[1][1] != "fetch" || got[2][1] != "convert" {
			t.Fatalf("%s: command lines %q in\n%s", arg, got, stdout)
		}
	}
}

func TestTheHelpOfACommand(t *testing.T) {
	res := filepath.Join(t.TempDir(), "result")
	code, _, stderr := vmcopy(t, newApp(), "sync", "-h", "--result-file", res)
	if code != exitOK {
		t.Fatalf("exit %d, want 0", code)
	}
	for _, flag := range []string{"-vm", "-cycle", "-disk", "fresh=true", "-connections", "-reader", "-tracker-file", "-result-file", "(default 4)", `(default "/dev/termination-log")`} {
		if !strings.Contains(stderr, flag) {
			t.Fatalf("the help lacks %s:\n%s", flag, stderr)
		}
	}
	noFile(t, res)
}

func TestNoCommandOrAnUnknownOne(t *testing.T) {
	code, _, stderr := vmcopy(t, newApp())
	if code != exitUsage || !strings.Contains(stderr, "usage: vmcopy") {
		t.Fatalf("no command: exit %d, stderr %q", code, stderr)
	}
	code, _, stderr = vmcopy(t, newApp(), "copy")
	if code != exitUsage || !strings.Contains(stderr, `unknown command "copy"`) {
		t.Fatalf("unknown command: exit %d, stderr %q", code, stderr)
	}
}

func noFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s exists or cannot be read (%v), want no result written", path, err)
	}
}

func TestUsageErrorsWriteNoResult(t *testing.T) {
	dir := t.TempDir()
	inv := filepath.Join(dir, "inventory.json")
	good := []string{"sync", "--vm", "vm-1", "--cycle", "0", "--reader", "file", "--tracker-file", inv}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no vm", []string{"sync", "--cycle", "0", "--disk", "1=/dev/x"}, "--vm is required"},
		{"no cycle", []string{"sync", "--vm", "v", "--disk", "1=/dev/x"}, "--cycle is required"},
		{"negative cycle", []string{"sync", "--vm", "v", "--cycle", "-2", "--disk", "1=/dev/x"}, "--cycle is required"},
		{"no disk", good, "at least one --disk"},
		{"no connection", append(good, "--disk", "1=/dev/x", "--connections", "0"), "--connections is 0"},
		{"too many connections", append(good, "--disk", "1=/dev/x", "--connections", "17"), "--connections is 17"},
		{"unknown reader", []string{"sync", "--vm", "v", "--cycle", "0", "--disk", "1=/dev/x", "--reader", "ssh"}, `--reader is "ssh"`},
		{"file reader without tracker", []string{"sync", "--vm", "v", "--cycle", "0", "--disk", "1=/dev/x", "--reader", "file"}, "--tracker-file is required"},
		{"key not a number", append(good, "--disk", "a=/dev/x"), `disk key "a"`},
		{"negative key", append(good, "--disk", "-1=/dev/x"), `disk key "-1"`},
		{"key too large", append(good, "--disk", "2147483648=/dev/x"), `disk key "2147483648"`},
		{"no device", append(good, "--disk", "1"), "want key=device"},
		{"empty device", append(good, "--disk", "1="), "want key=device"},
		{"unknown field", append(good, "--disk", "1=/dev/x,bogus=1"), `unknown field "bogus"`},
		{"field twice", append(good, "--disk", "1=/dev/x,since=a,since=b"), "since is given twice"},
		{"field without value", append(good, "--disk", "1=/dev/x,since="), "since has no value"},
		{"fresh with since", append(good, "--disk", "2=/dev/y", "--disk", "1=/dev/x,since=SECRET,fresh=true"), "--disk: disk 1: fresh=true and since cannot be given together"},
		{"fresh not true", append(good, "--disk", "1=/dev/x,fresh=SECRET"), "--disk: disk 1: fresh must be true"},
		{"disk twice", append(good, "--disk", "1=/dev/x", "--disk", "1=/dev/y"), "disk 1 is given twice"},
		{"device twice", append(good, "--disk", "1=/dev/x", "--disk", "2=/dev/x"), "disks 1 and 2 name the same device"},
		{"argument", append(good, "--disk", "1=/dev/x", "extra"), `unexpected argument "extra"`},
		{"unknown flag", append(good, "--disk", "1=/dev/x", "--snapshot", "s"), "-snapshot"},
		{"nameless value keeps it quiet", append(good, "--disk", "1=/dev/x,SECRET"), "--disk: want name=value after the device"},
		{"bad key keeps the field quiet", append(good, "--disk", "x=/dev/x,since=SECRET"), `--disk: the disk key "x"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := filepath.Join(dir, "result-"+strings.ReplaceAll(c.name, " ", "-"))
			code, stdout, stderr := vmcopy(t, newApp(), append(c.args, "--result-file", res)...)
			if code != exitUsage || stdout != "" {
				t.Fatalf("exit %d, want %d; stdout %q, want none; stderr %q", code, exitUsage, stdout, stderr)
			}
			if !strings.Contains(stderr, c.want) {
				t.Fatalf("stderr %q lacks %q", stderr, c.want)
			}
			if strings.Contains(stderr, "SECRET") {
				t.Fatalf("stderr %q shows a field value", stderr)
			}
			noFile(t, res)
		})
	}
}

func TestParseDiskKeepsCommasInAField(t *testing.T) {
	d, err := parseDisk("2000=/dev/vdb,url=https://h/d.img?a=1,b=2,sha256=AB", []string{"url", "sha256"})
	if err != nil {
		t.Fatal(err)
	}
	if d.key != 2000 || d.device != "/dev/vdb" || d.fields["url"] != "https://h/d.img?a=1,b=2" || d.fields["sha256"] != "AB" || len(d.fields) != 2 {
		t.Fatalf("got %+v", d)
	}
}

func TestFetchIsNotBuiltIn(t *testing.T) {
	for name, reason := range map[string]result.Reason{"fetch": result.ReadFailed} {
		res := filepath.Join(t.TempDir(), "result")
		code, _, stderr := vmcopy(t, newApp(), name, "--result-file", res)
		if code != exitFail {
			t.Fatalf("%s: exit %d, want %d", name, code, exitFail)
		}
		r := readResult(t, res)
		wantError(t, r, reason, "the "+name+" command is not built into")
		if r.Command != name || r.Disks == nil || len(r.Disks) != 0 {
			t.Fatalf("%s: got %+v", name, r)
		}
		if !strings.Contains(stderr, string(reason)+": the "+name+" command is not built into this vmcopy") {
			t.Fatalf("%s: stderr %q", name, stderr)
		}
	}
}

func TestAResultThatCannotBeWritten(t *testing.T) {
	res := filepath.Join(t.TempDir(), "missing", "result")
	code, _, stderr := vmcopy(t, newApp(), "fetch", "--result-file", res)
	if code != exitFail || !strings.Contains(stderr, "result:") {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
}

func TestFailureIsTimeoutWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	if got := failure(ctx, result.ReadFailed, errors.New("eof")); got.Reason != result.ReadFailed || got.Message != "eof" {
		t.Fatalf("live context: %+v", got)
	}
	if got := failure(ctx, result.WriteFailed, context.DeadlineExceeded); got.Reason != result.Timeout {
		t.Fatalf("deadline error: %+v", got)
	}
	cancel()
	if got := failure(ctx, result.ReadFailed, errors.New("eof")); got.Reason != result.Timeout || got.Message != "eof" {
		t.Fatalf("ended context: %+v", got)
	}
}

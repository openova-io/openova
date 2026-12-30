package main

// ownci vars: the variables (vars.NAME in a workflow) one workflow receives in push mode, and
// their values (run-workflow.sh). Two files:
//
//   - push-vars.txt of this folder names them, one per line, per workflow:
//     <workflow file> <NAME>
//     There is no "*" line: a variable goes to the workflows that name it, never to every one.
//   - the machine's variables file (/etc/ownci/vars) holds the values, one per line: NAME=value.
//     It is owned by root and nobody else may write it. The values are not secrets (a public
//     key, the name of a resource); a secret goes through push-secrets.txt.
//
// A pull request receives no variable: for its event nothing is read and nothing is printed, and
// act gets --var-file /dev/null, so the checkout cannot hand act a file of its own. A workflow
// that names no variable needs no variables file. One that names any refuses to start (exit 2)
// when the file is missing, is not root's, can be written by others, or lacks a value it names.

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// varPair is one variable a workflow receives: act gets it as --var NAME=value.
type varPair struct{ name, value string }

// varLine is one line of push-vars.txt.
type varLine struct {
	workflow, name string
	line           int
}

// parseVarsList reads push-vars.txt; src names it in errors.
func parseVarsList(r io.Reader, src string) ([]varLine, error) {
	var out []varLine
	sc := bufio.NewScanner(r)
	n := 0
	for sc.Scan() {
		n++
		f := strings.Fields(sc.Text())
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if len(f) != 2 {
			return nil, fmt.Errorf("%s line %d: want \"<workflow file> <NAME>\", got %q", src, n, sc.Text())
		}
		if f[0] == "*" {
			return nil, fmt.Errorf("%s line %d: %s is named for every workflow (*): a variable is named per workflow", src, n, f[1])
		}
		if !strings.HasSuffix(f[0], ".yaml") && !strings.HasSuffix(f[0], ".yml") {
			return nil, fmt.Errorf("%s line %d: %q is not a workflow file", src, n, f[0])
		}
		if !secretNameRE.MatchString(f[1]) {
			return nil, fmt.Errorf("%s line %d: %q is not a variable name (A-Z, 0-9, _)", src, n, f[1])
		}
		out = append(out, varLine{workflow: f[0], name: f[1], line: n})
	}
	return out, sc.Err()
}

// readVarsFile reads the machine's variables file, refusing one that root (owner) does not own
// or that others may write. Values never appear in an error.
func readVarsFile(path string, owner uint32) (map[string]string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("the variables file %s is missing", path)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != owner {
		return nil, fmt.Errorf("the variables file %s is not owned by uid %d", path, owner)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("the variables file %s can be written by others than its owner (mode %04o)", path, fi.Mode().Perm())
	}
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("the variables file %s cannot be read: %v", path, err)
	}
	vals := map[string]string{}
	for i, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		if strings.TrimSpace(l) == "" || strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		name, value, found := strings.Cut(l, "=")
		if !found || !secretNameRE.MatchString(name) {
			return nil, fmt.Errorf("the variables file %s line %d is not NAME=value", path, i+1)
		}
		if _, twice := vals[name]; twice {
			return nil, fmt.Errorf("the variables file %s names %s twice", path, name)
		}
		vals[name] = value
	}
	return vals, nil
}

// pushEvent tells whether the event is one of push mode's: only those receive variables.
func pushEvent(event string) bool { return event == "push" || event == "workflow_dispatch" }

// planVars returns the variables workflow wf receives for event, in the list's order.
func planVars(lines []varLine, filePath, wf, event string, owner uint32) ([]varPair, error) {
	if !pushEvent(event) {
		return nil, nil
	}
	var names []string
	for _, l := range lines {
		if l.workflow == wf {
			names = append(names, l.name)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	vals, err := readVarsFile(filePath, owner)
	if err != nil {
		return nil, fmt.Errorf("run-workflow: %s names %s: %v", wf, strings.Join(names, " "), err)
	}
	var plan []varPair
	for _, n := range names {
		if vals[n] == "" {
			return nil, fmt.Errorf("run-workflow: the variable %s of %s is missing from %s", n, wf, filePath)
		}
		if strings.ContainsAny(vals[n], "\r\x00") {
			return nil, fmt.Errorf("run-workflow: the variable %s in %s holds a carriage return or a NUL", n, filePath)
		}
		plan = append(plan, varPair{name: n, value: vals[n]})
	}
	return plan, nil
}

// runVars prints one "NAME=value" line per variable the workflow receives. Exit 2 refuses the
// run; the message is on stderr.
func runVars(args []string, stdout, stderr io.Writer) int {
	return runVarsAs(args, stdout, stderr, 0)
}

// runVarsAs is runVars with the uid that must own the variables file (root on a machine).
func runVarsAs(args []string, stdout, stderr io.Writer, owner uint32) int {
	fl := flag.NewFlagSet("vars", flag.ContinueOnError)
	fl.SetOutput(stderr)
	list := fl.String("list", "", "push-vars.txt: which workflow receives which variable")
	file := fl.String("file", "", "the machine's variables file (NAME=value lines)")
	wf := fl.String("workflow", "", "the workflow's file name")
	event := fl.String("event-name", "", "the event act plays (pull_request, push or workflow_dispatch)")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	refuse := func(msg string) int {
		_, _ = fmt.Fprintln(stderr, msg)
		return 2
	}
	if *list == "" || *file == "" || *wf == "" || *event == "" {
		return refuse("usage: ownci vars -list <push-vars.txt> -file <variables file> -workflow <file> -event-name <event>")
	}
	if !pushEvent(*event) {
		return 0
	}
	f, err := os.Open(filepath.Clean(*list))
	if err != nil {
		return refuse("run-workflow: " + err.Error())
	}
	defer func() { _ = f.Close() }()
	lines, err := parseVarsList(f, filepath.Base(*list))
	if err != nil {
		return refuse("run-workflow: " + err.Error())
	}
	plan, err := planVars(lines, *file, *wf, *event, owner)
	if err != nil {
		return refuse(err.Error())
	}
	for _, p := range plan {
		if _, err := fmt.Fprintf(stdout, "%s=%s\n", p.name, p.value); err != nil {
			return refuse("run-workflow: " + err.Error())
		}
	}
	return 0
}

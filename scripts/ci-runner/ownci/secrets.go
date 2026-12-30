package main

// ownci secrets: which secrets a workflow receives on this runner, and from which file
// (run-workflow.sh). The list is job-secrets.txt (pull requests) or push-secrets.txt (pushes
// and dispatches of main); each line is
//
//	<workflow file or *> <secret name> <root-only file on the runner> [unless-dry-run | unless-part-two | unless-whole | address-only]
//
// A line marked unless-dry-run is left out when the workflow is dispatched with the input
// dry_run set to true: such a run needs neither the secret nor its file. Only a line of the cut
// (cutWorkflow, the one workflow with a dry_run input) may carry the mark: on a build's line or
// a "*" line, an event with dry_run true would start that workflow without the secret (a build
// without its signing key) and the check of the secret's file would be skipped, so the list is
// refused. A workflow's own line for a name stands in for the "*" line of that name: the cut's
// marked GITHUB_TOKEN line keeps the API token from a dry cut while every other workflow is
// given it by "*"; a dry cut is handed the registry credential only.
//
// A line marked unless-part-two is left out in the same way when the gate of an installation
// (gateOfAnInstallation, the one workflow with an input part) is dispatched with part set to two:
// that part runs after the parent has let go and needs no login of the parent, so its file is
// shredded in part one and nothing keeps it through the pause between the parts.
//
// A line marked unless-whole is left out when that gate is dispatched with part empty or not given:
// a whole run, which signs nobody in with the mailed code and needs no mailbox file. An event that
// cannot be read is no whole run.
//
// A line marked address-only (flightOfAnInstallation only) hands the workflow the address in the
// gate's mailbox file and nothing else of it: the plan ends that line with the word address, and
// run-workflow.sh reads the value with `ownci secrets -address-of <file>`.
//
// Every other line selected must have its file, or the workflow does not start ("is missing").
// A file that holds white space alone, so a line end alone, is missing too: the runner reads the
// value without its line end and would pass on an empty one. The value itself is never printed.
// The gate's mailbox file is read and judged too (mailboxAddress).

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

// unlessDryRun is the one word a line may carry after its file, and only a line of cutWorkflow.
const unlessDryRun = "unless-dry-run"

// cutWorkflow is the cut of a release candidate, the one workflow with a dry_run input.
const cutWorkflow = "cut-release-candidate.yaml"

// unlessPartTwo is the other word, and only a line of gateOfAnInstallation may carry it.
const unlessPartTwo = "unless-part-two"

// unlessWhole is the one other word a line of gateOfAnInstallation may carry.
const unlessWhole = "unless-whole"

// gateOfAnInstallation judges an installation, whole or in two parts (its input part).
const gateOfAnInstallation = "release-gate.yaml"

// addressOnly hands over an address alone, and only a line of flightOfAnInstallation may carry it.
const addressOnly = "address-only"

// ownerMailbox is the secret that is the gate's whole mailbox file.
const ownerMailbox = "ACCEPTANCE_OWNER_MAILBOX"

// flightOfAnInstallation makes an installation, owned by the address of the gate's mailbox.
const flightOfAnInstallation = "release-flight.yaml"

// markOf is what a mark is tied to: the one workflow whose lines may carry it, and the input
// with its value that leaves a marked line out (addressOnly leaves none out).
var markOf = map[string]struct{ workflow, input, value string }{
	unlessDryRun:  {cutWorkflow, "dry_run", "true"},
	unlessPartTwo: {gateOfAnInstallation, "part", "two"},
	unlessWhole:   {gateOfAnInstallation, "part", ""},
	addressOnly:   {workflow: flightOfAnInstallation},
}

var secretNameRE = regexp.MustCompile(`^[A-Z0-9_]+$`)

// secretLine is one line of a secrets list: `ownci secrets` and `ownci publishes` (publish.go)
// both read the list through parseSecrets.
type secretLine struct {
	workflow, name, file string
	line                 int
	mark                 string // a key of markOf, or empty
}

// plannedSecret is one secret a workflow receives: its name, the file it is read from, and
// whether it is the address in that file alone.
type plannedSecret struct {
	name, file string
	address    bool
}

// parseSecrets reads a secrets list; base names the list in its messages.
func parseSecrets(r io.Reader, base string) ([]secretLine, error) {
	var lines []secretLine
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		f := strings.Fields(sc.Text())
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if len(f) < 3 || len(f) > 4 || (len(f) == 4 && markOf[f[3]].workflow == "") {
			return nil, fmt.Errorf("bad line %d of %s: %q (<workflow file or *> <secret name> <file> [%s | %s | %s | %s])", n, base, sc.Text(), unlessDryRun, unlessPartTwo, unlessWhole, addressOnly)
		}
		if !secretNameRE.MatchString(f[1]) {
			return nil, fmt.Errorf("bad secret name '%s' in %s", f[1], base)
		}
		l := secretLine{workflow: f[0], name: f[1], file: f[2], line: n}
		if len(f) == 4 {
			l.mark = f[3]
			m := markOf[l.mark]
			if f[0] != m.workflow && m.input == "" {
				return nil, fmt.Errorf("line %d of %s marks %s of %s %s: only a line of %s may", n, base, f[1], f[0], l.mark, m.workflow)
			}
			if f[0] != m.workflow {
				value := m.value
				if value == "" {
					value = "left empty"
				}
				return nil, fmt.Errorf("line %d of %s marks %s of %s %s: only a line of %s (the one workflow with a %s input) may; on this line an event with %s %s would start %s without %s and never check %s",
					n, base, f[1], f[0], l.mark, m.workflow, m.input, m.input, value, f[0], f[1], f[2])
			}
		}
		lines = append(lines, l)
	}
	return lines, sc.Err()
}

// planSecrets is what the workflow wf receives: every line for wf, and every line for every
// workflow ("*") whose name wf has no line of its own for, less the lines whose mark the inputs
// of the dispatch meet. A secret whose file is missing or empty refuses the run with the message
// run-workflow.sh has always given, except GITHUB_TOKEN, whose file run-workflow.sh reads
// itself. left is what the dispatch is not handed.
func planSecrets(lines []secretLine, wf string, in inputs, present func(string) bool) (plan []plannedSecret, left []string, err error) {
	own := map[string]bool{}
	for _, l := range lines {
		if l.workflow == wf {
			own[l.name] = true
		}
	}
	for _, l := range lines {
		if l.workflow != wf && (l.workflow != "*" || own[l.name]) {
			continue
		}
		// in is nil when the event could not be read: then no mark is met, unlessWhole's empty value neither.
		if m := markOf[l.mark]; m.input != "" && in != nil && in[m.input] == m.value {
			left = append(left, l.name)
			continue
		}
		if l.name != "GITHUB_TOKEN" && !present(l.file) {
			return nil, nil, fmt.Errorf("run-workflow: the secret %s of %s: %s is missing", l.name, wf, l.file)
		}
		plan = append(plan, plannedSecret{name: l.name, file: l.file, address: l.mark == addressOnly})
	}
	return plan, left, nil
}

// mailboxAddress is the address the gate's mailbox file names: the base64 of one JSON object with
// the keys address, imap (host:port) and password, and, when wanted, user and folder. It refuses
// what part two of the gate would refuse, a day later, when the installation could not be judged any
// more. Its errors never carry what the file holds.
func mailboxAddress(file string) (string, error) {
	b, err := os.ReadFile(file) //nolint:gosec // G304: the file the list names
	if err != nil {
		return "", err
	}
	doc, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		return "", fmt.Errorf("%s is not base64", file)
	}
	var m struct {
		Address  string `json:"address"`
		IMAP     string `json:"imap"`
		User     string `json:"user"`
		Password string `json:"password"`
		Folder   string `json:"folder"`
	}
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.DisallowUnknownFields()
	if dec.Decode(&m) != nil || dec.More() {
		return "", fmt.Errorf("%s is not the base64 of one JSON object of address, imap, user, password and folder", file)
	}
	host, _, err := net.SplitHostPort(m.IMAP)
	switch {
	case !strings.Contains(m.Address, "@") || len(strings.Fields(m.Address)) != 1 || strings.TrimSpace(m.Address) != m.Address:
		return "", fmt.Errorf("%s names no address (its key address is one e-mail address)", file)
	case m.Password == "" || strings.ContainsFunc(m.Password, unicode.IsControl):
		return "", fmt.Errorf("%s names no password of one line", file)
	case err != nil || host == "":
		return "", fmt.Errorf("%s names no mail server (its key imap is host:port)", file)
	case strings.ContainsFunc(m.IMAP+m.User+m.Folder, unicode.IsControl):
		return "", fmt.Errorf("%s has a value that is not one line", file)
	}
	return m.Address, nil
}

// inputs are the inputs of a dispatch that are strings, by name. act gives a boolean input the
// value (input == "true"), so only the string "true" is a dry run.
type inputs map[string]string

// dispatchInputs reads them from the event. An event that cannot be read has none, and then every
// secret is needed.
func dispatchInputs(eventFile string) inputs {
	b, err := os.ReadFile(eventFile) //nolint:gosec // G304: the event file the caller names on the command line
	if err != nil {
		return nil
	}
	var ev struct {
		Inputs map[string]any `json:"inputs"`
	}
	if json.Unmarshal(b, &ev) != nil {
		return nil
	}
	in := inputs{}
	for k, v := range ev.Inputs {
		if s, ok := v.(string); ok {
			in[k] = s
		}
	}
	return in
}

// fileHasContent tells whether a secret's file holds a value: more than white space, because
// run-workflow.sh reads it without its line end.
func fileHasContent(path string) bool {
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file the secrets list names
	return err == nil && len(bytes.TrimSpace(b)) > 0
}

// runSecrets prints one "<name> <file>" line per secret the workflow receives, with the word
// address behind it when the value is the address in the file alone; or, with -address-of, that
// address. Exit 2 refuses the run; the message is on stderr.
func runSecrets(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("secrets", flag.ContinueOnError)
	fl.SetOutput(stderr)
	file := fl.String("file", "", "the secrets list (job-secrets.txt or push-secrets.txt)")
	wf := fl.String("workflow", "", "the workflow's file name")
	event := fl.String("event", "", "the event act runs the workflow with (its inputs dry_run and part)")
	addressOf := fl.String("address-of", "", "print the address this mailbox file names, and nothing else")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	// refuse says why the run does not start; a message that cannot be written changes nothing.
	refuse := func(msg string) int {
		_, _ = fmt.Fprintln(stderr, msg)
		return 2
	}
	if *addressOf != "" {
		a, err := mailboxAddress(*addressOf)
		if err == nil {
			_, err = fmt.Fprintln(stdout, a)
		}
		if err != nil {
			return refuse("run-workflow: the gate's mailbox: " + err.Error())
		}
		return 0
	}
	if *file == "" || *wf == "" {
		return refuse("usage: ownci secrets -file <list> -workflow <file> [-event <event.json>] | -address-of <mailbox file>")
	}
	b, err := os.ReadFile(*file) //nolint:gosec // G304: the list the caller names on the command line
	if err != nil {
		return refuse("run-workflow: " + err.Error())
	}
	lines, err := parseSecrets(bytes.NewReader(b), filepath.Base(*file))
	if err != nil {
		return refuse("run-workflow: " + err.Error())
	}
	in := dispatchInputs(*event) // no event: no inputs
	plan, left, err := planSecrets(lines, *wf, in, fileHasContent)
	if err != nil {
		return refuse(err.Error())
	}
	for _, p := range plan {
		if p.name != ownerMailbox {
			continue
		}
		if _, err := mailboxAddress(p.file); err != nil {
			return refuse("run-workflow: the gate's mailbox: " + err.Error())
		}
	}
	if len(left) > 0 {
		how := "dry"
		if *wf == gateOfAnInstallation {
			how = "whole"
			if in["part"] != "" {
				how = "as part " + in["part"]
			}
		}
		_, _ = fmt.Fprintf(stderr, "run-workflow: %s runs %s and is not handed %s\n", *wf, how, strings.Join(left, " "))
	}
	// A plan that is not written whole is no plan: the run does not start.
	for _, p := range plan {
		how := ""
		if p.address {
			how = " address"
		}
		if _, err := fmt.Fprintf(stdout, "%s %s%s\n", p.name, p.file, how); err != nil {
			return refuse("run-workflow: " + err.Error())
		}
	}
	return 0
}

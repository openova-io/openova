// Command openbao-plain-address counts the plain addresses of OpenBao that
// are left in the product (SEC-330, TLS on the OpenBao listener).
//
// OpenBao serves its clients on a TLS listener on port 8202. Its plain
// listener on 8200 lives only while a Sovereign walks from the plain listener
// to TLS (docs/RUNBOOKS.md, the walk to the OpenBao TLS listener), and one
// helper per chart family builds a client's address from the walk's stage:
// a define whose name ends in "listenerAddress". That helper is the only place
// a plain address may be written, as printf "http://%s:8200".
//
// It reads the files Git lists (tracked, and new files Git does not ignore),
// other than documents (*.md and every file under docs/) and its own folder,
// and fails on
//
//	plain   a plain address of OpenBao (http://<host>:8200) outside the
//	        printf of a listenerAddress helper;
//	copy    a listenerAddress helper whose body differs from the first one
//	        read: every family builds the address the same way;
//	register an entry of the register of plain values the pinned charts
//	        need (register.go) that is stale, counts other than the file, or
//	        whose kit slot pins a later chart version than the entry names;
//	stage   more than one default stage in the kit, or a default past
//	        both-clients-plain while the register holds entries.
//
// Usage, from tools/guards:
//
//	go run ./cmd/openbao-plain-address                 exit 1 on a finding, 2 when it cannot read
//	go run ./cmd/openbao-plain-address -render <dir>   the same for a render of the kit, plus every
//	                                                   insecure or skip-verify setting of a store client
//	                                                   (render.go)
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

// The plain scheme and the plain port, split so that this file holds no
// address itself.
const (
	scheme = "http" + "://"
	port   = ":" + "8200"
)

var (
	plain = regexp.MustCompile(regexp.QuoteMeta(scheme) + `[^\s"'` + "`" + `<>|]*?` + regexp.QuoteMeta(port) + `(?:[^0-9]|$)`)
	// The one form a helper writes.
	helperLine = `printf "` + scheme + `%s` + port + `"`
	define     = regexp.MustCompile(`\{\{-?\s*define\s+"([^"]+)"`)
	failText   = regexp.MustCompile(`fail \(printf "[^"]*"`)
	opener     = regexp.MustCompile(`\{\{-?\s*(if|range|with|define|block)\b`)
	ender      = regexp.MustCompile(`\{\{-?\s*end\b`)
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("openbao-plain-address", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	render := flags.String("render", "", "a render of the kit (<n>.<chart>.<namespace>.jsonl files): judge it instead of the source (render.go)")
	stage := flags.String("stage", "", "with -render: the stage of the walk to TLS the render was made at (default: the kit's default stage, slot 08)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		top, err := git(".", "rev-parse", "--show-toplevel")
		if err != nil {
			say(errw, "openbao-plain-address: cannot find the repository root: %v\n", err)
			return 2
		}
		*root = strings.TrimSpace(top)
	}
	if *render != "" {
		if *stage == "" {
			s, err := kitStage(*root)
			if err != nil {
				say(errw, "openbao-plain-address: cannot read the kit's default stage: %v\n", err)
				return 2
			}
			*stage = s
		}
		return runRender(*render, *stage, out, errw)
	}
	listed, err := git(*root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		say(errw, "openbao-plain-address: cannot list the files: %v\n", err)
		return 2
	}
	tree := os.DirFS(*root)
	read, bad, helpers := 0, 0, 0
	first, firstAt := "", ""
	used := make([]int, len(register))
	stages := map[string]string{} // default stage -> the first file that names it
	for _, p := range strings.Split(listed, "\x00") {
		if !inScope(p) {
			continue
		}
		b, err := fs.ReadFile(tree, p)
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the working tree
		}
		if err != nil {
			say(errw, "openbao-plain-address: %v\n", err)
			return 2
		}
		read++
		for _, m := range stageDefault.FindAllStringSubmatch(string(b), -1) {
			if _, ok := stages[m[1]]; !ok {
				stages[m[1]] = p
			}
		}
		r := scan(string(b))
		for _, f := range r.findings {
			if i := allowed(register, p, f.Text); i >= 0 {
				used[i]++
				continue
			}
			bad++
			say(out, "FAIL plain %s:%d: %s\n", p, f.Line, f.Text)
		}
		for _, h := range r.helpers {
			helpers++
			switch {
			case first == "":
				first, firstAt = h.Body, fmt.Sprintf("%s:%d", p, h.Line)
			case h.Body != first:
				bad++
				say(out, "FAIL copy %s:%d: the helper %s differs from the one at %s\n", p, h.Line, h.Name, firstAt)
			}
		}
	}
	if read == 0 {
		say(errw, "openbao-plain-address: no file was read: nothing was measured\n")
		return 2
	}
	for _, f := range checkRegister(tree, register, used) {
		bad++
		say(out, "FAIL %s\n", f)
	}
	kit := ""
	if len(stages) > 1 {
		bad++
		say(out, "FAIL stage: the kit names %d default stages (%v): one default for every chart\n", len(stages), stages)
	}
	for s := range stages {
		kit = s
	}
	allowedLines := 0
	for _, n := range used {
		allowedLines += n
	}
	if err := stageGate(kit, len(register)); err != nil {
		bad++
		say(out, "FAIL stage: %v\n", err)
	}
	if bad > 0 {
		say(out, "openbao-plain-address: %d findings in %d files read. A client of OpenBao takes its address from its family's listenerAddress helper, which follows the stage of the walk to TLS (SEC-330); a plain address is written nowhere else.\n", bad, read)
		return 1
	}
	say(out, "openbao-plain-address: OK, %d files read, %d listenerAddress helpers alike, 0 plain addresses of OpenBao outside them and the register; %d plain lines allowed by %d register entries for the pinned charts (register.go), default stage %q\n", read, helpers, allowedLines, len(register), kit)
	return 0
}

// notProduct names the files that hold an address no client dials, each with
// the reason.
var notProduct = map[string]string{
	"scripts/values-image-pins.sh": "its self-test copies the shape of a values file to read image references; nothing dials the address",
}

// inScope keeps the files of the product: every file but the documents, this
// command's own folder, the tests (a test may hold a plain address to prove a
// client refuses it, or the render of the plain stage of the walk; a chart's
// test hook under templates/tests/ probes that the plain listener is served in
// the stage both-clients-plain and gone in the stage tls; a live harness under
// tests/e2e/ starts its own server in dev mode), the CI workflows and the files
// of notProduct.
func inScope(p string) bool {
	switch {
	case p == "", strings.HasSuffix(p, ".md"), strings.HasPrefix(p, "docs/"),
		strings.HasPrefix(p, "tools/guards/cmd/openbao-plain-address/"),
		strings.HasPrefix(p, ".github/"), strings.HasPrefix(p, "tests/e2e/"),
		strings.HasSuffix(p, "_test.go"), strings.HasSuffix(p, ".test.ts"), strings.HasSuffix(p, ".spec.ts"),
		strings.Contains(p, "/testdata/"), strings.Contains(p, "/chart/tests/"),
		strings.Contains(p, "/chart/templates/tests/"):
		return false
	}
	_, skip := notProduct[p]
	return !skip
}

type finding struct {
	Line int
	Text string
}

type helper struct {
	Name string
	Line int
	Body string
}

type result struct {
	findings []finding
	helpers  []helper
}

// scan finds the plain addresses of one file and its listenerAddress helpers.
// A helper runs from its define line to the end that closes it; its body is compared with the text of its fail
// message left out, the one part a family words for its own value name.
func scan(text string) result {
	var r result
	lines := strings.Split(text, "\n")
	in := -1 // the index of r.helpers being read, -1 outside a helper
	depth := 0
	var body []string
	closeHelper := func() {
		if in >= 0 {
			r.helpers[in].Body = strings.TrimSpace(strings.Join(body, "\n"))
		}
		in, body = -1, nil
	}
	for i, line := range lines {
		if m := define.FindStringSubmatch(line); m != nil {
			closeHelper()
			if strings.HasSuffix(m[1], "listenerAddress") {
				r.helpers = append(r.helpers, helper{Name: m[1], Line: i + 1})
				in = len(r.helpers) - 1
				depth = 1
				continue
			}
		}
		if in >= 0 {
			body = append(body, failText.ReplaceAllString(line, `fail (printf ""`))
			depth += len(opener.FindAllString(line, -1)) - len(ender.FindAllString(line, -1))
		}
		for _, m := range plain.FindAllString(line, -1) {
			if in >= 0 && strings.Contains(line, helperLine) && strings.HasPrefix(m, scheme+"%s"+port) {
				continue
			}
			r.findings = append(r.findings, finding{Line: i + 1, Text: strings.TrimSpace(line)})
			break
		}
		if in >= 0 && depth <= 0 {
			closeHelper()
		}
	}
	closeHelper()
	return r
}

func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(b), nil
}

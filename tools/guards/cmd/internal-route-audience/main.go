// Command internal-route-audience: every internal route of the control plane
// names the audience its callers' tokens must carry, and every caller asks for
// a token of that audience.
//
// A service that calls an internal route shows its name with a projected
// ServiceAccount token. A token made for one route's service must be worth
// nothing at every other one: otherwise the service that receives it can go on
// and speak in the caller's name elsewhere.
//
// The guard reads the Go files Git lists under core/, products/ and platform/
// (tracked, and new files Git does not ignore; no tests) and compares every
// internal path in them with the register in routes.go. A new internal route
// needs a row there, and a row needs an audience: a constant the server reads,
// and the callers that ask for it. A route that takes no ServiceAccount token
// at all says in its row what judges the caller instead; such a row is refused
// when it names nothing. There is no exception list.
//
// It fails (exit 1) on
//
//	unregistered   an internal route or a call of one without a row;
//	stale          a row whose path is in no file any more;
//	unjudged       a row with neither an audience nor another judge;
//	shared         two rows with one audience;
//	server         the server's constant is gone or has another value;
//	caller         a caller that does not ask for the audience of the row;
//	no-audience    a TokenReview that names no audience, or a call of
//	               sacaller.Validate that gives none.
//
// An internal path is a string that starts with one of the known prefixes, with
// or without a method or a host before it, or any path with a segment
// "internal" that is given to a router (Handle, HandleFunc, Get, Post, ...).
//
// Not seen: a path put together from pieces none of which holds a prefix, a
// route served by a program that is not written in Go, and whether the server
// really hands its constant to the review: the test of each route proves that
// with a token made for another service. Also not seen: the second review of
// sacaller.validateOrdinary, which names no audience on purpose. It takes the
// ordinary ServiceAccount token for one release, counts each one, and goes away
// with the last caller that still sends it.
//
// Usage, from tools/guards:
//
//	go run ./cmd/internal-route-audience    exit 1 on a finding, 2 when it cannot read or finds no route
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const name = "internal-route-audience"

const remedy = "Give the route an audience of its own: a constant the server hands to its TokenReview, a projected serviceAccountToken with that audience in the caller's Pod, a test that refuses a token made for another service, and a row in tools/guards/cmd/internal-route-audience/routes.go."

var (
	goFile = regexp.MustCompile(`^(?:core|products|platform)/.*\.go$`)
	// address splits a string into method, host and path.
	address = regexp.MustCompile(`^(?:[A-Z]+ )?(?:(?:https?://|%s)[^/]*)?(/[^\s?]*)`)
	known   = regexp.MustCompile(`^(?:/api/v1/internal/|/internal/v1/|/internal/events/|/tenant/internal/)`)
	segment = regexp.MustCompile(`/internal(?:/|$)`)
	wild    = regexp.MustCompile(`\{[^}]*\}|%[a-z]`)
	routers = []string{"Handle", "HandleFunc", "Get", "Post", "Put", "Patch", "Delete", "Method", "MethodFunc", "Mount", "Route"}
)

// use is one place that names an internal path.
type use struct {
	at   string // file:line
	path string
}

func main() { os.Exit(run(os.Args[1:], register, os.Stdout, os.Stderr)) }

func run(args []string, rows []row, out, errw io.Writer) int {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		top, err := git(".", "rev-parse", "--show-toplevel")
		if err != nil {
			say(errw, "%s: cannot find the repository root: %v\n", name, err)
			return 2
		}
		*root = strings.TrimSpace(top)
	}
	listed, err := git(*root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		say(errw, "%s: cannot list the files: %v\n", name, err)
		return 2
	}
	tree := os.DirFS(*root)
	var uses []use
	var findings []string
	for _, p := range strings.Split(listed, "\x00") {
		if !goFile.MatchString(p) || strings.HasSuffix(p, "_test.go") {
			continue
		}
		b, err := fs.ReadFile(tree, p)
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the working tree
		}
		if err != nil {
			say(errw, "%s: %v\n", name, err)
			return 2
		}
		found, bad, err := scan(p, b)
		if err != nil {
			say(errw, "%s: %v\n", name, err)
			return 2
		}
		uses = append(uses, found...)
		findings = append(findings, bad...)
	}
	if len(uses) == 0 {
		say(errw, "%s: no internal route was found: nothing was measured\n", name)
		return 2
	}
	findings = append(findings, compare(tree, rows, uses)...)
	for _, f := range findings {
		say(out, "FAIL %s\n", f)
	}
	if len(findings) > 0 {
		say(out, "\n%s: %d finding(s). %s\n", name, len(findings), remedy)
		return 1
	}
	say(out, "%s: %d uses of internal routes, %d rows, every audience agrees\n", name, len(uses), len(rows))
	return 0
}

// scan returns the internal paths of one Go file, and the token reviews in it
// that name no audience.
func scan(file string, src []byte) (uses []use, findings []string, err error) {
	if !bytes.Contains(src, []byte("internal")) && !bytes.Contains(src, []byte("sacaller.Validate")) && !bytes.Contains(bytes.ToLower(src), []byte("tokenreviewspec")) {
		return nil, nil, nil
	}
	set := token.NewFileSet()
	parsed, err := parser.ParseFile(set, file, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, nil, err
	}
	at := func(n ast.Node) string { return fmt.Sprintf("%s:%d", file, set.Position(n.Pos()).Line) }
	routed := map[ast.Expr]bool{} // the strings given to a router
	ast.Inspect(parsed, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.CallExpr:
			sel, ok := n.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if slices.Contains(routers, sel.Sel.Name) {
				for _, a := range n.Args {
					routed[a] = true
				}
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "sacaller" && sel.Sel.Name == "Validate" {
				if len(n.Args) < 3 || isLiteral(n.Args[2]) {
					findings = append(findings, "no-audience "+at(n)+": sacaller.Validate must get the audience constant of the route")
				}
			}
		case *ast.CompositeLit:
			if strings.EqualFold(typeName(n.Type), "TokenReviewSpec") && !setsAudiences(n) {
				findings = append(findings, "no-audience "+at(n)+": this TokenReview names no audience, so it accepts a token made for the API server")
			}
		case *ast.BasicLit:
			if n.Kind != token.STRING {
				return true
			}
			text, err := strconv.Unquote(n.Value)
			if err != nil {
				return true
			}
			if m := address.FindStringSubmatch(text); m != nil && (known.MatchString(m[1]) || routed[n] && segment.MatchString(m[1])) {
				uses = append(uses, use{at(n), m[1]})
			}
		}
		return true
	})
	return uses, findings, nil
}

// compare holds the uses against the register, and the register against the
// files it names.
func compare(tree fs.FS, rows []row, uses []use) (findings []string) {
	seen := make([]bool, len(rows))
	for _, u := range uses {
		best, length := -1, 0
		for i, r := range rows {
			for _, p := range r.paths {
				if n := covers(p, u.path); n > length {
					best, length = i, n
				}
			}
		}
		if best < 0 {
			findings = append(findings, fmt.Sprintf("unregistered %s: %s has no row in the register", u.at, u.path))
			continue
		}
		seen[best] = true
	}
	owner := map[string]string{}
	for i, r := range rows {
		title := strings.Join(r.paths, ", ")
		if !seen[i] {
			findings = append(findings, "stale "+title+": no file names this path any more")
		}
		if r.audience == "" {
			if strings.TrimSpace(r.judgedBy) == "" {
				findings = append(findings, "unjudged "+title+": the row names neither an audience nor what judges the caller")
			}
			continue
		}
		if other, ok := owner[r.audience]; ok {
			findings = append(findings, fmt.Sprintf("shared %s: the audience %s is already the one of %s", title, r.audience, other))
		}
		owner[r.audience] = title
		value := regexp.MustCompile(`(?m)^(?:const|public static final String)?\s*` + regexp.QuoteMeta(r.server.constant) + `\s*=\s*"` + regexp.QuoteMeta(r.audience) + `"`)
		if b, err := fs.ReadFile(tree, r.server.file); err != nil || !value.Match(b) {
			findings = append(findings, fmt.Sprintf("server %s: %s does not set %s = %q", title, r.server.file, r.server.constant, r.audience))
		}
		if len(r.callers) == 0 {
			findings = append(findings, "caller "+title+": the row names no caller")
		}
		for _, c := range r.callers {
			want := `"?` + regexp.QuoteMeta(r.audience) + `"?`
			if c.constant != "" {
				want = regexp.QuoteMeta(c.constant)
			}
			asks := regexp.MustCompile(`(?im)^[^#\n]*audience\s*[:=]\s*` + want + `(?:[\s",;)]|$)`)
			if b, err := fs.ReadFile(tree, c.file); err != nil || !asks.Match(b) {
				findings = append(findings, fmt.Sprintf("caller %s: %s does not ask for a token of the audience %s", title, c.file, r.audience))
			}
		}
	}
	return findings
}

// covers is the number of leading segments prefix has in common with path when
// it covers it, else 0. A parameter ({id}, %s) is any one segment, written * in
// the register.
func covers(prefix, path string) int {
	want := strings.Split(strings.Trim(prefix, "/"), "/")
	have := strings.Split(strings.Trim(wild.ReplaceAllString(path, "*"), "/"), "/")
	if len(have) < len(want) {
		return 0
	}
	for i, w := range want {
		if w != "*" && w != have[i] {
			return 0
		}
	}
	return len(want)
}

func isLiteral(e ast.Expr) bool {
	_, ok := e.(*ast.BasicLit)
	return ok
}

func typeName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

// setsAudiences reports whether the literal sets the field Audiences to
// something other than nil or an empty list.
func setsAudiences(lit *ast.CompositeLit) bool {
	for _, e := range lit.Elts {
		kv, ok := e.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := kv.Key.(*ast.Ident); !ok || key.Name != "Audiences" {
			continue
		}
		switch v := kv.Value.(type) {
		case *ast.Ident:
			return v.Name != "nil"
		case *ast.CompositeLit:
			return len(v.Elts) > 0
		}
		return true
	}
	return false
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

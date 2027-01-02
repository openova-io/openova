package main

// Who opens the message bus, and whether it signs in.
//
// The server serves accounts alone, so a client without one is refused, and a
// program that only logs the refusal is silent. A new client is found by what it
// does, in every folder of the tree, and not by a list:
//
//	a Go file that opens a connection with the library, in any form
//	a program of another language that loads a library of the bus
//	a file that runs the bus's own tool, or names the toolbox Pod that holds it
//	a file that forwards a port to the bus
//	a Pod, in a manifest or a chart's template, that speaks of the bus
//
// A file that only looks like one is named in noClients, with the kind it looks
// like and the reason. An entry that no longer looks like one is a finding, so
// the list cannot grow old.

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// noClients are the files that look like a client of the platform's bus and do not
// sign in, each as "path: kind".
var noClients = map[string]string{
	"core/cmd/projector/internal/nats/consumer.go: Go":                                        "no installation runs the projector; it reads streams that the platform's bus does not hold",
	"core/services/shared/events/bridge.go: tool":                                             "the words of an error",
	"platform/nats-jetstream/chart/templates/product-server.yaml: Pod":                        "the server of a product's own bus, not a client",
	"platform/nats-jetstream/chart/tests/function-test-render.sh: tool":                       "a stand-in of the tool, without a server",
	"platform/nats-jetstream/chart/values.yaml: tool":                                         "the image of the toolbox, which holds no command",
	"platform/secrets-lib/chart/templates/_bus-accounts.tpl: tool":                            "the list of the accounts, with the toolbox's service account",
	"products/catalyst/bootstrap/api/internal/handler/testdata/hw173_3986/nodes-a.json: tool": "the images of a recorded node",
	"products/catalyst/bootstrap/api/internal/handler/testdata/hw173_3986/nodes-b.json: tool": "the images of a recorded node",
	"products/catalyst/bootstrap/api/internal/natstest/stream.go: Go":                         "a server that the tests start themselves",
	"products/catalyst/chart/templates/api-deployment-kustomize.yaml: Pod":                    "the parent's own API, which has no account: a bus with accounts refuses it, and it then runs without its audit events",
	"products/catalyst/chart/templates/services/projector/deployment.yaml: Pod":               "no installation runs the projector",
	"products/iogrid/README.md: forward":                                                      "the product's own event server, with the login of that server",
	"products/iogrid/README.md: tool":                                                         "the product's own event server, with the login of that server",
	"tests/acceptance/sovereign/internal/suite/check_observability_test.go: tool":             "the answers of a toolbox that the test plays itself",
}

const (
	busLibrary  = "github.com/nats-io/nats.go"
	signInFile  = "NATS_SIGNIN_FILE"
	signInOwner = "github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

var (
	// The forms in which the library opens a connection: the call, the call taken
	// as a value, and the options that have a Connect of their own.
	busOpens = map[string]bool{"Connect": true, "Options": true, "GetDefaultOptions": true, "DefaultOptions": true}

	busToolbox = regexp.MustCompile(`(?i)nats[a-z0-9-]*-box`)
	// The tool as a shell writes it, and as a list of words: in quotes, or one to a line.
	busTool = regexp.MustCompile("(?m)(?:^|[\\s;|&(\"'`/=])nats(?:[\"']?[ \\t]+[\"']?|[\"'],\\s*[\"']|[\"']?[ \\t]*\\n\\s*- [\"']?)(?:-[-a-z]|" +
		"(?:account|bench|consumer|context|events|kv|latency|object|pub|publish|reply|req|request|rtt|schedule|server|stream|str|sub|subscribe)(?:[\\s\"'`]|$))")
	busForward = regexp.MustCompile(`(?i)port-?forward`)
	busNamed   = regexp.MustCompile(`nats-jetstream|nats-system|nats://|\b4222\b`)
	busForeign = regexp.MustCompile(`(?m)(?:from|require\(|import\()\s*["'](?:nats|nats\.ws|@nats-io/[^"']+)["']|\basync[-_]nats\b|^\s*(?:import|from)\s+nats\b`)
	busWord    = regexp.MustCompile(`nats|NATS|Nats`)
	busAddress = regexp.MustCompile(`nats-jetstream[a-z-]*(?:\.nats-system|:4222)|Getenv\("NATS`)
	podSpec    = regexp.MustCompile(`(?m)^\s*-?\s*(?:initC|c)ontainers:`)

	ownInbox    = regexp.MustCompile(`_INBOX_\$\{?NATS_USER`)
	mountsLogin = regexp.MustCompile(`openova\.bus\.(?:env|volume)\b|` + signInFile)
	blockNote   = regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`)
	slashNote   = regexp.MustCompile(`(?s)/\*.*?\*/`)
	longLine    = regexp.MustCompile(`\\\r?\n\s*`)
)

// said is a text without its comments, with the lines that a backslash breaks
// made whole. A page of Markdown says what its blocks of commands say.
func said(name, text string) string {
	marks := []string{"#"}
	switch path.Ext(name) {
	case ".go", ".ts", ".tsx", ".js", ".mjs", ".cjs", ".rs", ".svelte", ".astro":
		marks = []string{"//"}
		text = slashNote.ReplaceAllString(text, "")
	case ".md":
		marks = nil
	default:
		text = blockNote.ReplaceAllString(text, "")
	}
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	page := path.Ext(name) == ".md"
	commands := false
	for _, l := range lines {
		if page && strings.HasPrefix(strings.TrimSpace(l), "```") {
			commands = !commands
			continue
		}
		note := page && !commands
		for _, m := range marks {
			note = note || strings.HasPrefix(strings.TrimSpace(l), m)
		}
		if !note {
			kept = append(kept, l)
		}
	}
	return longLine.ReplaceAllString(strings.Join(kept, "\n"), " ")
}

// record says whether a file under docs/ is a text or a table for people: nothing runs it.
func record(p string) bool {
	if !strings.HasPrefix(p, "docs/") {
		return false
	}
	switch path.Ext(p) {
	case ".md", ".json", ".yaml", ".yml", ".txt", ".html", ".csv", ".tsv", ".svg", ".log":
		return true
	}
	return false
}

// clients walks the whole tree. It returns what is wrong, and how often it found
// a client of each kind: a count that falls to nothing would say that the search
// has gone blind.
func clients(tree fs.FS, apart map[string]string) (wrong []string, found map[string]int, err error) {
	found = map[string]int{}
	used := map[string]bool{}
	signs := map[string]bool{} // the folders whose own signIn reads the mounted password
	type opening struct{ file, in string }
	var local []opening
	say := func(p, kind, text string) {
		if key := p + ": " + kind; apart[key] != "" {
			used[key] = true
			return
		}
		wrong = append(wrong, p+" "+text)
	}
	err = fs.WalkDir(tree, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "node_modules" || d.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		raw, err := fs.ReadFile(tree, p)
		if err != nil {
			return err
		}
		if !busWord.Match(raw) || bytes.IndexByte(raw, 0) >= 0 {
			return nil
		}
		if path.Ext(p) == ".go" {
			opens, own, err := connections(p, raw)
			if err != nil {
				return err
			}
			for _, o := range opens {
				found["Go"]++
				if o.ownSignIn {
					local = append(local, opening{p, o.in})
				} else if !o.signsIn {
					say(p, "Go", "opens the bus in "+o.in+" and does not sign in")
				}
			}
			if own && bytes.Contains(raw, []byte(signInFile)) {
				signs[path.Dir(p)] = true
			}
		}
		if record(p) {
			return nil
		}
		text := said(p, string(raw))
		tool := ""
		switch {
		case busToolbox.MatchString(text):
			tool = "names the toolbox of the bus (" + busToolbox.FindString(text) + ")"
		case busTool.MatchString(text):
			tool = "runs the tool of the bus"
		}
		if tool != "" {
			found["tool"]++
			if !strings.Contains(text, signInFile) || !ownInbox.MatchString(text) {
				say(p, "tool", tool+" without the account of the toolbox: read "+signInFile+" and listen on _INBOX_$NATS_USER")
			}
		}
		if busForward.MatchString(text) && busNamed.MatchString(text) {
			found["forward"]++
			if !strings.Contains(text, signInFile) {
				say(p, "forward", "forwards a port to the bus and has no account")
			}
		}
		if busForeign.MatchString(text) {
			found["foreign"]++
			if !strings.Contains(text, signInFile) {
				say(p, "foreign", "loads a library of the bus and does not sign in")
			}
		}
		switch path.Ext(p) {
		case ".yaml", ".yml", ".tpl", ".tftpl":
			// The values of a chart are no Pod: tests/e2e/bootstrap-kit holds what they become.
			if podSpec.MatchString(text) && busWord.MatchString(text) && !strings.HasPrefix(path.Base(p), "values") {
				found["Pod"]++
				if !mountsLogin.MatchString(text) {
					say(p, "Pod", "holds a Pod that speaks of the bus and mounts no password of an account")
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	for _, o := range local {
		if !signs[path.Dir(o.file)] {
			say(o.file, "Go", "opens the bus in "+o.in+" with a signIn that does not read "+signInFile)
		}
	}
	for p := range apart { // each "path: kind"
		if !used[p] {
			wrong = append(wrong, p+" is named as no client of the bus and does not look like one: take the entry out")
		}
	}
	sort.Strings(wrong)
	return wrong, found, nil
}

// connection is one place of a Go file that opens the bus.
type connection struct {
	in                 string // the declaration that holds it
	signsIn, ownSignIn bool   // ownSignIn: by the signIn of its own package
}

// connections reads a Go file: where it opens the bus, and whether it declares a
// signIn of its own. A test opens servers of its own and needs no account; one
// that holds the address of the platform's bus is a client like every other.
func connections(name string, src []byte) (opens []connection, own bool, err error) {
	f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", name, err)
	}
	library, shared := "", ""
	for _, i := range f.Imports {
		from, err := strconv.Unquote(i.Path.Value)
		if err != nil {
			return nil, false, err
		}
		as := ""
		if i.Name != nil {
			as = i.Name.Name
		}
		switch {
		case from == busLibrary && as == ".":
			return nil, false, errors.New(name + ": import the library of the bus under a name, so that its use can be read")
		case from == busLibrary && as == "":
			library = "nats"
		case from == busLibrary:
			library = as
		case from == signInOwner && as == "":
			shared = "natsbus"
		case from == signInOwner:
			shared = as
		case strings.Contains(from, "nats") && !strings.HasPrefix(from, busLibrary+"/") && !strings.HasPrefix(from, "github.com/nats-io/nats-server/") &&
			!strings.HasPrefix(from, "github.com/openova-io/") && strings.Contains(strings.SplitN(from, "/", 2)[0], "."):
			// A library around the bus opens it by calls that this reader does not know.
			opens = append(opens, connection{in: "its import of " + from})
		}
	}
	for _, decl := range f.Decls {
		in := "a declaration"
		if fn, ok := decl.(*ast.FuncDecl); ok {
			in = fn.Name.Name
			own = own || (fn.Recv == nil && in == "signIn")
		}
		times, mine, theirs := 0, 0, 0
		ast.Inspect(decl, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.StarExpr:
				// A pointer to the options is handed over, as to an option's function; it makes none.
				if s, ok := x.X.(*ast.SelectorExpr); ok && s.Sel.Name == "Options" {
					return false
				}
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok {
					if library != "" && id.Name == library && busOpens[x.Sel.Name] {
						times++
					}
					if shared != "" && id.Name == shared && x.Sel.Name == "SignIn" {
						theirs++
					}
				}
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); ok && len(x.Args) == 0 {
					if id.Name == "signIn" {
						mine++
					}
					// The package that owns the shared sign-in calls it by its bare name.
					if id.Name == "SignIn" && f.Name.Name == "natsbus" {
						theirs++
					}
				}
			}
			return true
		})
		if times > 0 {
			// A declaration that opens the bus twice signs in twice.
			opens = append(opens, connection{in: in, signsIn: mine+theirs >= times, ownSignIn: mine > 0 && mine+theirs >= times})
		}
	}
	if strings.HasSuffix(name, "_test.go") && !busAddress.Match(src) {
		opens = nil
	}
	return opens, own, nil
}

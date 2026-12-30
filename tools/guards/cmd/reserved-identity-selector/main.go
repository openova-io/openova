// Command reserved-identity-selector refuses a network policy that names one
// of Cilium's reserved identities (ingress, host, world, ...) by a label.
//
// Until Cilium 1.19 the agent read the label key "reserved.ingress" as the
// reserved identity ingress. Cilium 1.20 (its change "policy: cleanup label
// selector parsing and validation") no longer does: the key is an ordinary
// label, the agent adds the namespace of the policy to it, and the selector
// matches no identity. The policy stays valid, nothing is logged, and the
// traffic it was written to admit is dropped. A gateway rule written so made
// every public route of a namespace answer 503.
//
// A peer is named by its entity: fromEntities or toEntities. The one place an
// entity cannot be written is the endpointSelector, and there the supported
// form is a CiliumClusterwideNetworkPolicy with
//
//	endpointSelector:
//	  matchExpressions:
//	    - key: reserved:ingress
//	      operator: Exists
//
// The guard reads the files Git lists (tracked, and new files Git does not
// ignore), other than documents, tests and its own folder, leaves the comments
// out, and fails (exit 1) on
//
//	dot         a dotted reserved label (reserved.<identity>, also behind any:
//	            or k8s:) anywhere: it selects nothing;
//	peer        the colon form as the label of a peer (fromEndpoints,
//	            toEndpoints, fromRequires, toRequires, or a selector of a
//	            Kubernetes NetworkPolicy): one form, the entity;
//	namespaced  the colon form as the endpointSelector of a namespaced policy:
//	            the agent adds the namespace, and no reserved identity has one;
//	endpoint    the colon form as the endpointSelector of a cluster-wide policy
//	            for an identity that is no selectable endpoint (host, world,
//	            remote-node, kube-apiserver, unmanaged), or behind a prefix.
//
// Usage, from tools/guards:
//
//	go run ./cmd/reserved-identity-selector                exit 1 on a finding, 2 when it cannot read
//	go run ./cmd/reserved-identity-selector -render <dir>  the same for a render of the kit (render.go)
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

const name = "reserved-identity-selector"

const identities = `ingress|host|world|world-ipv4|world-ipv6|remote-node|kube-apiserver|health|init|unmanaged`

var (
	// reserved finds a reserved label in a line: 1 the prefix, 2 the
	// delimiter, 3 the identity.
	reserved = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.:/-])((?:any:|k8s:)?)reserved([.:])(` + identities + `)(?:[^A-Za-z0-9_.-]|$)`)
	// section is a key that holds a selector; kindLine the kind of a policy.
	section  = regexp.MustCompile(`["']?\b(endpointSelector|fromEndpoints|toEndpoints|fromRequires|toRequires|podSelector|namespaceSelector)["']?\s*:`)
	kindLine = regexp.MustCompile(`["']?\bkind["']?\s*:\s*["'` + "`" + `]?(CiliumClusterwideNetworkPolicy|CiliumNetworkPolicy|NetworkPolicy)\b`)
	// selectable are the reserved identities that an endpoint of a node has
	// and that an endpointSelector of a cluster-wide policy reaches.
	selectable = map[string]bool{"ingress": true, "health": true, "init": true}

	templateComment = regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`)
	codeComment     = regexp.MustCompile(`(?ms)^\s*/\*.*?\*/`)
	hashComment     = regexp.MustCompile(`(^|\s)#.*$`)
	hashLine        = regexp.MustCompile(`^\s*#.*$`)
	slashComment    = regexp.MustCompile(`(^|\s)//.*$`)
	codeFile        = regexp.MustCompile(`\.(go|rs|ts|tsx|js|mjs|svelte|astro)$`)
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	render := flags.String("render", "", "a render of the kit (*.jsonl files): judge it instead of the source (render.go)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *render != "" {
		return runRender(*render, out, errw)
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
	read, policies, bad := 0, 0, 0
	for _, p := range strings.Split(listed, "\x00") {
		if !inScope(p) {
			continue
		}
		info, err := fs.Stat(tree, p)
		if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
			continue // deleted in the working tree, a link to a folder or a submodule
		}
		if err != nil {
			say(errw, "%s: %v\n", name, err)
			return 2
		}
		b, err := fs.ReadFile(tree, p)
		if err != nil {
			say(errw, "%s: %v\n", name, err)
			return 2
		}
		read++
		findings, n := scan(string(b), codeFile.MatchString(p))
		policies += n
		for _, f := range findings {
			bad++
			say(out, "FAIL %s %s:%d: %s\n", f.Rule, p, f.Line, f.Text)
		}
	}
	if policies == 0 {
		say(errw, "%s: no network policy was found in %d files read: nothing was measured\n", name, read)
		return 2
	}
	if bad > 0 {
		say(out, "%s: %d findings in %d files read. %s\n", name, bad, read, remedy)
		return 1
	}
	say(out, "%s: OK, %d files read, %d network policies, none names a reserved identity by a label\n", name, read, policies)
	return 0
}

const remedy = "Name a reserved identity by its entity (fromEntities, toEntities); select the gateway's own endpoint with a CiliumClusterwideNetworkPolicy whose endpointSelector has the matchExpressions key reserved:ingress, operator Exists. The dotted label matches nothing since Cilium 1.20."

// inScope keeps every file but the documents, the tests (they may hold the
// refused form to prove that it is refused) and this command's own folder.
func inScope(p string) bool {
	switch {
	case p == "", strings.HasSuffix(p, ".md"), strings.HasPrefix(p, "docs/"),
		strings.HasPrefix(p, "tools/guards/cmd/"+name+"/"),
		strings.HasSuffix(p, "_test.go"), strings.HasSuffix(p, ".test.ts"), strings.HasSuffix(p, ".spec.ts"),
		strings.Contains(p, "/testdata/"), strings.Contains(p, "/chart/tests/"):
		return false
	}
	return true
}

type finding struct {
	Rule string
	Line int
	Text string
}

// judge gives the rule a reserved label breaks, or "". where is the key of the
// selector that holds it ("" outside a selector), clusterwide whether the
// policy is a CiliumClusterwideNetworkPolicy.
func judge(prefix, delim, identity, where string, clusterwide bool) string {
	switch {
	case delim == ".":
		return "dot"
	case where == "":
		return "" // a text or a flow record, not a selector
	case where != "endpointSelector":
		return "peer"
	case !clusterwide:
		return "namespaced"
	case prefix != "" || !selectable[identity]:
		return "endpoint"
	}
	return ""
}

// scan judges one text line by line and counts its network policies. It reads
// templates and program code as well as plain YAML, so it follows the
// indentation: the selector that holds a line is the nearest selector key
// above it that is indented less, or one on the line itself.
func scan(text string, code bool) ([]finding, int) {
	lines := strip(text, code)
	policies := 0
	for _, l := range lines {
		if kindLine.MatchString(l) {
			policies++
		}
	}
	var found []finding
	for i, l := range lines {
		for _, m := range reserved.FindAllStringSubmatchIndex(l, -1) {
			prefix, delim, identity := l[m[2]:m[3]], l[m[4]:m[5]], l[m[6]:m[7]]
			rule := judge(prefix, delim, identity, holder(lines, i, m[0]), kindAt(lines, i) == "CiliumClusterwideNetworkPolicy")
			if rule != "" {
				found = append(found, finding{Rule: rule, Line: i + 1, Text: strings.TrimSpace(l)})
			}
		}
	}
	return found, policies
}

// strip blanks the comments and keeps the line numbers.
func strip(text string, code bool) []string {
	blank := func(s string) string { return strings.Repeat("\n", strings.Count(s, "\n")) }
	text = templateComment.ReplaceAllStringFunc(text, blank)
	if code {
		text = codeComment.ReplaceAllStringFunc(text, blank)
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if code {
			lines[i] = slashComment.ReplaceAllString(hashLine.ReplaceAllString(l, ""), "")
		} else {
			lines[i] = hashComment.ReplaceAllString(l, "")
		}
	}
	return lines
}

// holder names the selector key that holds column col of line i.
func holder(lines []string, i, col int) string {
	if all := section.FindAllStringSubmatch(lines[i][:col+1], -1); all != nil {
		return all[len(all)-1][1]
	}
	depth := indent(lines[i])
	for j := i - 1; j >= 0 && depth > 0; j-- {
		if strings.TrimSpace(lines[j]) == "" || strings.HasPrefix(strings.TrimSpace(lines[j]), "{{") {
			continue
		}
		// A list may stand at the indentation of its key, so a key at the
		// same depth holds an item that begins with a dash.
		d := indent(lines[j])
		m := section.FindStringSubmatch(lines[j])
		if m != nil && (d < depth || d == depth && strings.HasPrefix(strings.TrimSpace(lines[i]), "-")) {
			return m[1]
		}
		if d < depth {
			depth = d
			i = j
		}
	}
	return ""
}

func indent(l string) int { return len(l) - len(strings.TrimLeft(l, " \t")) }

// kindAt gives the kind of the policy that holds line i: the nearest kind
// above it in the same YAML document, else the first below it. "" when the
// document names none, which judge treats as a namespaced policy.
func kindAt(lines []string, i int) string {
	for j := i; j >= 0 && !strings.HasPrefix(lines[j], "---"); j-- {
		if m := kindLine.FindStringSubmatch(lines[j]); m != nil {
			return m[1]
		}
	}
	for j := i + 1; j < len(lines) && !strings.HasPrefix(lines[j], "---"); j++ {
		if m := kindLine.FindStringSubmatch(lines[j]); m != nil {
			return m[1]
		}
	}
	return ""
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

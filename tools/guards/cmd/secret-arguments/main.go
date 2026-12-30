// Command secret-arguments holds one rule: a script of a chart never gives a
// program a secret value as an argument.
//
// The arguments of a process are not private to its container: the process list
// of the machine shows them and a run-time detector records them. A secret
// reaches a program by its standard input, a file or a descriptor instead:
//
//	printf 'header = "Authorization: Bearer %s"\n' "$(cat "${token_file}")" | curl -K - "${url}"
//	curl -K <(printf 'header = "Authorization: Bearer %s"\n' "${token}") "${url}"   # bash
//	kubectl config set users.sa.tokenFile "${SA_DIR}/token"
//
// It reads every .yaml, .yml, .tpl and .sh file of each chart under platform/
// and products/ (not chart/tests, not the vendored charts/), line by line,
// comment lines left out. A finding is a line that has:
//
//	header  -H or --header with a credential header (Authorization, X-Vault-Token,
//	        PRIVATE-TOKEN, X-API-Key) whose value is a variable or a command's output
//	basic   -u or --user with <name>:<variable>
//	flag    --token or --password with a variable or a command's output
//	field   -d or --data* with a form field client_secret, password, client_assertion
//	        or refresh_token whose value is a variable
//
// It reads the text of a line, so a secret in a variable of another name (a JSON
// body built first, an option of another program) is not seen.
//
// The places that stood when the rule came are counted per file and rule in
// scripts/baselines/secret-arguments.json. A count is a ceiling that only
// falls: one more line is refused; a count above what the tree has passes with
// one line that says by how much, and cmd/ratchet-slack keeps that room short.
//
// Exit codes: 0 the rule holds; 1 findings; 2 the guard could not read its input.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const baselinePath = "scripts/baselines/secret-arguments.json"

// value is the start of an expansion: $name, ${name} or $(command).
const value = `\\?["']?\$[A-Za-z_{(]`

var rules = []struct {
	name string
	re   *regexp.Regexp
}{
	{"header", regexp.MustCompile(`(?i)(^|\s)(-H|--header)[= ]*\\?["']?(Authorization|X-Vault-Token|PRIVATE-TOKEN|X-API-Key): *((Bearer|Basic|token) +)?` + value)},
	{"basic", regexp.MustCompile(`(^|\s)(-u|--user)[= ]*\\?["']?[^\s"']+:` + value)},
	{"flag", regexp.MustCompile(`(^|\s)["']?--(token|password)[= ]+` + value)},
	{"field", regexp.MustCompile(`(^|\s)(-d|--data[a-z-]*)[= ]*\\?["']?([^\s"']*&)?(client_secret|password|client_assertion|refresh_token)=` + value)},
}

type key struct{ Path, Rule string }

type allowance struct {
	Path   string `json:"path"`
	Rule   string `json:"rule"`
	Count  int    `json:"count"`
	Owner  string `json:"owner"`
	Reason string `json:"reason"`
}

func main() {
	root := flag.String("root", "../..", "root of the repository")
	flag.Parse()
	found, files, err := scan(*root)
	if err == nil && files == 0 {
		err = fmt.Errorf("no chart file under %s: wrong --root", *root)
	}
	var allowed []allowance
	if err == nil {
		allowed, err = readBaseline(filepath.Join(*root, baselinePath))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "secret-arguments:", err)
		os.Exit(2)
	}
	problems, slack := judge(found, allowed)
	for _, s := range slack {
		fmt.Println(s)
	}
	for _, p := range problems {
		fmt.Println("FAIL", p)
	}
	if len(problems) > 0 {
		fmt.Println("secret-arguments: give the value by standard input or a file; the forms are in tools/guards/cmd/secret-arguments/main.go")
		os.Exit(1)
	}
	n := 0
	for _, lines := range found {
		n += len(lines)
	}
	fmt.Printf("secret-arguments: OK, %d chart files read, %d known places left in %s\n", files, n, baselinePath)
}

// scan gives the line numbers of the findings of every chart file, per file and rule.
func scan(root string) (map[key][]int, int, error) {
	found, files := map[key][]int{}, 0
	for _, top := range []string{"platform", "products"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if n := d.Name(); n == "node_modules" || strings.HasSuffix(rel, "/chart/tests") || strings.HasSuffix(rel, "/chart/charts") {
					return filepath.SkipDir
				}
				return nil
			}
			switch filepath.Ext(rel) {
			case ".yaml", ".yml", ".tpl", ".sh":
			default:
				return nil
			}
			if !d.Type().IsRegular() || !strings.Contains(rel, "/chart/") {
				return nil
			}
			b, err := os.ReadFile(p) //nolint:gosec // G304: a file of the scanned repository
			if err != nil {
				return err
			}
			files++
			for rule, lines := range findings(string(b)) {
				found[key{rel, rule}] = lines
			}
			return nil
		})
		if err != nil {
			return nil, 0, err
		}
	}
	return found, files, nil
}

// findings gives the numbers of the lines of one file that break each rule.
func findings(text string) map[string][]int {
	out := map[string][]int{}
	for i, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for _, r := range rules {
			if r.re.MatchString(line) {
				out[r.name] = append(out[r.name], i+1)
			}
		}
	}
	return out
}

func readBaseline(path string) ([]allowance, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the baseline the caller names
	if err != nil {
		return nil, err
	}
	var doc struct {
		Allow []allowance `json:"allow"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	seen := map[key]bool{}
	for _, a := range doc.Allow {
		k := key{a.Path, a.Rule}
		if a.Count < 1 || a.Owner == "" || a.Reason == "" || seen[k] {
			return nil, fmt.Errorf("%s: the entry %s %s needs a count above 0, an owner and a reason, once", path, a.Path, a.Rule)
		}
		seen[k] = true
	}
	return doc.Allow, nil
}

// judge compares the tree with the baseline: the places above it, and one line
// for each entry that is above the tree.
func judge(found map[key][]int, allowed []allowance) (out, slack []string) {
	limit := map[key]int{}
	for _, a := range allowed {
		limit[key{a.Path, a.Rule}] = a.Count
	}
	for k, lines := range found {
		if len(lines) > limit[k] {
			out = append(out, fmt.Sprintf("%s: a secret value is an argument of a program (rule %s) on lines %v, the baseline allows %d", k.Path, k.Rule, lines, limit[k]))
		}
	}
	for k, n := range limit {
		if have := len(found[k]); have < n {
			slack = append(slack, fmt.Sprintf("secret-arguments: slack %s: %s %s: at %d, baseline %d, room %d", baselinePath, k.Path, k.Rule, have, n, n-have))
		}
	}
	sort.Strings(out)
	sort.Strings(slack)
	return out, slack
}

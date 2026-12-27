// Command blueprint-modes holds the two placement statements of a Blueprint
// against each other.
//
// A blueprint.yaml says twice how an Application may be placed:
//
//	spec.placementSchema.modes  the modes an installation of it may have; the
//	                            control-plane API refuses any other mode. A
//	                            Blueprint without the block may only be
//	                            installed as singleton.
//	spec.topology               the modes its chart has a form for (supported)
//	                            and the one taken when nobody chose (defaults,
//	                            one for a Sovereign of one region, one for a
//	                            Sovereign of several).
//
// When the second names a mode the first does not allow, the platform chooses
// the default itself and then refuses its own choice: the Blueprint cannot be
// installed on such a Sovereign, and an order that carries it never completes.
//
// For every tracked blueprint.yaml under platform/ and products/ it fails on
//
//	default-not-allowed    a value of topology.defaults that is no allowed mode;
//	default-not-supported  a value of topology.defaults that is not in
//	                       topology.supported;
//	supported-not-allowed  a mode of topology.supported that is no allowed mode;
//	preset-not-allowed     placementSchema.default that is no allowed mode.
//
// Both names of one mode are one mode: single-region is singleton, and
// active-hotstandby is active-hot-standby.
//
// The files are read as text, by indentation, because the module has no YAML
// library: a list stands on one line in brackets or one item per line, the
// defaults on one line in braces or one key per line. Any other form of the lines it reads stops it with exit 2, never with a pass.
//
// Usage, from tools/guards:
//
//	go run ./cmd/blueprint-modes          exit 1 on a finding, 2 when it cannot read
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("blueprint-modes", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	files, top, err := blueprintFiles(*root)
	if err != nil {
		_, _ = fmt.Fprintln(errw, "blueprint-modes:", err)
		return 2
	}
	if len(files) == 0 {
		_, _ = fmt.Fprintln(errw, "blueprint-modes: no blueprint.yaml found, so nothing was checked")
		return 2
	}
	findings := 0
	for _, name := range files {
		raw, err := os.ReadFile(filepath.Join(top, name)) // #nosec G304 -- a blueprint.yaml that git ls-files names in the tree the caller names
		if err != nil {
			_, _ = fmt.Fprintln(errw, "blueprint-modes:", err)
			return 2
		}
		d, err := parse(string(raw))
		if err != nil {
			_, _ = fmt.Fprintf(errw, "blueprint-modes: %s: %v\n", name, err)
			return 2
		}
		for _, f := range d.check() {
			_, _ = fmt.Fprintf(out, "%s: %s\n", name, f)
			findings++
		}
	}
	if findings > 0 {
		_, _ = fmt.Fprintf(out, "blueprint-modes: %d finding(s). Read the chart: without a second-region form the default is singleton; with one, placementSchema.modes names the mode.\n", findings)
		return 1
	}
	_, _ = fmt.Fprintf(out, "blueprint-modes: %d Blueprints, each default is an allowed mode\n", len(files))
	return 0
}

// blueprintFiles lists the tracked and the new blueprint.yaml files.
func blueprintFiles(root string) ([]string, string, error) {
	if root == "" {
		top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			return nil, "", fmt.Errorf("no Git tree here: %w", err)
		}
		root = strings.TrimSpace(string(top))
	}
	list, err := exec.Command("git", "-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--deduplicate", "--", "platform", "products").Output() // #nosec G204 -- git with fixed arguments on the root the caller names
	if err != nil {
		return nil, "", fmt.Errorf("git ls-files: %w", err)
	}
	var files []string
	for _, f := range strings.Split(string(list), "\x00") {
		if path.Base(f) != "blueprint.yaml" {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, f)); os.IsNotExist(err) {
			continue // removed in the working tree, still in the index
		}
		files = append(files, f)
	}
	return files, root, nil
}

// declaration is what one Blueprint says about its placement.
type declaration struct {
	modes     []string // placementSchema.modes
	preset    string   // placementSchema.default
	topology  bool     // spec.topology stands
	supported []string // topology.supported
	defaults  [][2]string
}

func canonical(mode string) string {
	switch mode {
	case "single-region":
		return "singleton"
	case "active-hotstandby":
		return "active-hot-standby"
	}
	return mode
}

func (d declaration) check() []string {
	allowed := d.modes
	if len(allowed) == 0 {
		allowed = []string{"singleton"}
	}
	var out []string
	say := func(rule, format string, args ...any) {
		out = append(out, rule+": "+fmt.Sprintf(format, args...)+" (allowed: "+strings.Join(allowed, ", ")+")")
	}
	if d.preset != "" && !slices.Contains(allowed, d.preset) {
		say("preset-not-allowed", "placementSchema.default is %s", d.preset)
	}
	for _, def := range d.defaults {
		if !slices.Contains(allowed, def[1]) {
			say("default-not-allowed", "topology.defaults.%s is %s", def[0], def[1])
		}
		if !slices.Contains(d.supported, def[1]) {
			say("default-not-supported", "topology.defaults.%s is %s, topology.supported has [%s]", def[0], def[1], strings.Join(d.supported, ", "))
		}
	}
	for _, m := range d.supported {
		if !slices.Contains(allowed, m) {
			say("supported-not-allowed", "topology.supported has %s", m)
		}
	}
	return out
}

var (
	keyLine = regexp.MustCompile(`^( *)([A-Za-z][A-Za-z0-9_-]*):(?:\s+(.*))?$`)
	item    = regexp.MustCompile(`^ *- +(.+)$`)
	comment = regexp.MustCompile(`(^|\s)#.*$`)
)

// parse reads the four fields out of the text of one blueprint.yaml.
func parse(text string) (declaration, error) {
	var d declaration
	type level struct {
		indent int
		key    string
	}
	var stack []level
	at := func() string {
		keys := make([]string, len(stack))
		for i, l := range stack {
			keys[i] = l.key
		}
		return strings.Join(keys, ".")
	}
	add := func(where, value string) {
		if where == "spec.placementSchema.modes" {
			d.modes = append(d.modes, value)
		} else {
			d.supported = append(d.supported, value)
		}
	}
	for n, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(comment.ReplaceAllString(line, ""), " \t\r")
		if line == "" || line == "---" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if m := item.FindStringSubmatch(line); m != nil {
			for len(stack) > 0 && stack[len(stack)-1].indent > indent {
				stack = stack[:len(stack)-1]
			}
			if where := at(); isList(where) {
				v, err := scalar(m[1])
				if err != nil {
					return d, fmt.Errorf("line %d: %w", n+1, err)
				}
				add(where, v)
			}
			continue
		}
		for len(stack) > 0 && stack[len(stack)-1].indent >= indent {
			stack = stack[:len(stack)-1]
		}
		m := keyLine.FindStringSubmatch(line)
		if m == nil {
			if w := at(); isList(w) || w == "spec.topology.defaults" || w == "spec.placementSchema" || w == "spec.topology" {
				return d, fmt.Errorf("line %d: a form this guard does not read under %s: %q", n+1, w, strings.TrimSpace(line))
			}
			continue // the rest of a text block
		}
		stack = append(stack, level{indent, m[2]})
		where, value := at(), m[3]
		if where == "spec.topology" {
			d.topology = true
		}
		switch {
		case value == "":
		case isList(where):
			inner, ok := strings.CutPrefix(value, "[")
			inner, closed := strings.CutSuffix(inner, "]")
			if !ok || !closed {
				return d, fmt.Errorf("line %d: %s is no list on one line: %q", n+1, where, value)
			}
			for _, one := range strings.Split(inner, ",") {
				v, err := scalar(one)
				if err != nil {
					return d, fmt.Errorf("line %d: %w", n+1, err)
				}
				add(where, v)
			}
		case where == "spec.placementSchema" || where == "spec.topology":
			return d, fmt.Errorf("line %d: %s stands on one line, a form this guard does not read", n+1, where)
		case where == "spec.topology.defaults":
			inner, ok := strings.CutPrefix(value, "{")
			inner, closed := strings.CutSuffix(inner, "}")
			if !ok || !closed {
				return d, fmt.Errorf("line %d: %s is no map on one line: %q", n+1, where, value)
			}
			for _, one := range strings.Split(inner, ",") {
				key, mode, _ := strings.Cut(one, ":")
				v, err := scalar(mode)
				if err != nil {
					return d, fmt.Errorf("line %d: %w", n+1, err)
				}
				d.defaults = append(d.defaults, [2]string{strings.TrimSpace(key), v})
			}
		case where == "spec.placementSchema.default", strings.HasPrefix(where, "spec.topology.defaults."):
			v, err := scalar(value)
			if err != nil {
				return d, fmt.Errorf("line %d: %w", n+1, err)
			}
			if where == "spec.placementSchema.default" {
				d.preset = v
			} else {
				d.defaults = append(d.defaults, [2]string{m[2], v})
			}
		}
	}
	if d.topology && (len(d.supported) == 0 || len(d.defaults) == 0) {
		return d, fmt.Errorf("spec.topology has no supported mode or no default that this guard can read")
	}
	return d, nil
}

func isList(where string) bool {
	return where == "spec.placementSchema.modes" || where == "spec.topology.supported"
}

var modeName = regexp.MustCompile(`^[a-z][a-z-]*$`)

func scalar(s string) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) > 1 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		s = s[1 : len(s)-1]
	}
	if !modeName.MatchString(s) {
		return "", fmt.Errorf("%q is no name of a mode", s)
	}
	return canonical(s), nil
}

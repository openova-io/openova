// Package review matches what an access session typed and what its terminal
// printed against a rule file, and turns each match into a finding (ACC-202).
// The matcher takes no action: every finding it makes carries the action
// "none", and Decide (ACC-204) is the one place that gives a finding another.
package review

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"sigs.k8s.io/yaml"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// Schema is the version a rule file declares.
const Schema = "openova.io/access-review-rules/v1"

// The streams a rule reads and where in a line its pattern may start.
const (
	// StreamTyped is a line rebuilt from the keys a session typed; a rule on
	// it also reads the terminal's lines, which carry the echo of what was
	// typed when the keys are not recorded.
	StreamTyped = "keys"
	// StreamTerminal is a line the terminal printed.
	StreamTerminal = "terminal"
	// AnchorCommand lets a pattern start only where a command starts: at the
	// start of the line, after a separator or a shell prompt.
	AnchorCommand = "command"
	// AnchorAnywhere lets a pattern start anywhere in the line.
	AnchorAnywhere = "anywhere"
)

// The values a rule's finding records.
const (
	EvidenceTyped    = "keys"
	EvidenceTerminal = "terminal"
	SourceRule       = "rule"
	ActionNone       = "none"
)

// Where a command starts in a typed line, and in a printed line (where a shell
// or database prompt may stand before it).
const (
	commandStart = `(?:^|[;&|({\x60]|\b(?:sudo|doas|nohup|exec|env|xargs|time)\s)\s*`
	promptStart  = `(?:^|[;&|({\x60]|\b(?:sudo|doas|nohup|exec|env|xargs|time)\s|[$#>%]\s)\s*`
)

var ruleID = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)

// File is a rule file as written.
type File struct {
	Schema     string      `json:"schema"`
	Prompts    []Prompt    `json:"prompts"`
	Redactions []Redaction `json:"redactions"`
	Rules      []Rule      `json:"rules"`
}

// Prompt is a terminal prompt that asks for a secret; the next line the
// session types answers it and is neither matched nor kept.
type Prompt struct {
	ID      string `json:"id"`
	Pattern string `json:"pattern"`
}

// Redaction replaces what its pattern matches in an excerpt; replace may
// refer to the pattern's groups as ${1}.
type Redaction struct {
	ID      string `json:"id"`
	Pattern string `json:"pattern"`
	Replace string `json:"replace"`
}

// Rule is one behaviour the review looks for.
type Rule struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Severity string   `json:"severity"`
	Kinds    []string `json:"kinds"`
	Match    Match    `json:"match"`
}

// Match is what a rule looks for and in which stream.
type Match struct {
	Stream  string `json:"stream"`
	Pattern string `json:"pattern"`
	Anchor  string `json:"anchor"`
}

// Rules is a checked and compiled rule file.
type Rules struct {
	prompts    []*regexp.Regexp
	redactions []redaction
	rules      []rule
}

type redaction struct {
	re      *regexp.Regexp
	replace string
}

type rule struct {
	id, severity string
	keys         bool // the rule also reads typed lines
	kinds        []string
	typed        *regexp.Regexp // against a typed line
	printed      *regexp.Regexp // against a printed line
}

// Has reports whether the file holds a rule of the id given.
func (r *Rules) Has(id string) bool {
	return slices.ContainsFunc(r.rules, func(u rule) bool { return u.id == id })
}

// Load reads and checks the rule file at path; an empty path names no file.
func Load(path string) (*Rules, error) {
	if path == "" {
		return nil, errors.New("review rules: no file named")
	}
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("review rules: %w", err)
	}
	return Parse(b)
}

// Parse checks and compiles a rule file; an unknown field, a bad pattern or a
// pattern that matches an empty line is an error.
func Parse(b []byte) (*Rules, error) {
	var f File
	if err := yaml.UnmarshalStrict(b, &f); err != nil {
		return nil, fmt.Errorf("review rules: %w", err)
	}
	if f.Schema != Schema {
		return nil, fmt.Errorf("review rules: schema %q, want %q", f.Schema, Schema)
	}
	if len(f.Rules) == 0 {
		return nil, errors.New("review rules: no rules")
	}
	var r Rules
	seen := map[string]bool{}
	for _, p := range f.Prompts {
		re, err := compile("prompt", p.ID, p.Pattern, seen)
		if err != nil {
			return nil, err
		}
		r.prompts = append(r.prompts, re)
	}
	for _, d := range f.Redactions {
		re, err := compile("redaction", d.ID, d.Pattern, seen)
		if err != nil {
			return nil, err
		}
		r.redactions = append(r.redactions, redaction{re: re, replace: d.Replace})
	}
	for _, u := range f.Rules {
		c, err := check(u, seen)
		if err != nil {
			return nil, err
		}
		r.rules = append(r.rules, c)
	}
	return &r, nil
}

func compile(what, id, pattern string, seen map[string]bool) (*regexp.Regexp, error) {
	if !ruleID.MatchString(id) {
		return nil, fmt.Errorf("review rules: %s id %q is not 1-63 of a-z, 0-9 and -", what, id)
	}
	if seen[id] {
		return nil, fmt.Errorf("review rules: id %q is used twice", id)
	}
	seen[id] = true
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("review rules: %s %s: %w", what, id, err)
	}
	if re.MatchString("") {
		return nil, fmt.Errorf("review rules: %s %s matches an empty line", what, id)
	}
	return re, nil
}

func check(u Rule, seen map[string]bool) (rule, error) {
	if _, err := compile("rule", u.ID, u.Match.Pattern, seen); err != nil {
		return rule{}, err
	}
	if u.Title == "" || len(u.Title) > 200 {
		return rule{}, fmt.Errorf("review rules: rule %s: a title of 1-200 bytes is required", u.ID)
	}
	if !slices.Contains(accessv1.Severities, u.Severity) {
		return rule{}, fmt.Errorf("review rules: rule %s: severity %q is not one of %v", u.ID, u.Severity, accessv1.Severities)
	}
	for i, k := range u.Kinds {
		if k != accessv1.KindPod && k != accessv1.KindSSH && k != accessv1.KindDatabase {
			return rule{}, fmt.Errorf("review rules: rule %s: unknown kind %q", u.ID, k)
		}
		if slices.Contains(u.Kinds[:i], k) {
			return rule{}, fmt.Errorf("review rules: rule %s: kind %q twice", u.ID, k)
		}
	}
	c := rule{id: u.ID, severity: u.Severity, kinds: u.Kinds}
	switch u.Match.Stream {
	case StreamTyped:
		c.keys = true
	case StreamTerminal:
	default:
		return rule{}, fmt.Errorf("review rules: rule %s: stream %q is not keys or terminal", u.ID, u.Match.Stream)
	}
	typed, printed := "", ""
	switch u.Match.Anchor {
	case AnchorCommand:
		typed, printed = commandStart, promptStart
	case AnchorAnywhere:
	default:
		return rule{}, fmt.Errorf("review rules: rule %s: anchor %q is not command or anywhere", u.ID, u.Match.Anchor)
	}
	var err error
	if c.typed, err = regexp.Compile(typed + "(?:" + u.Match.Pattern + ")"); err != nil {
		return rule{}, fmt.Errorf("review rules: rule %s: %w", u.ID, err)
	}
	if c.printed, err = regexp.Compile(printed + "(?:" + u.Match.Pattern + ")"); err != nil {
		return rule{}, fmt.Errorf("review rules: rule %s: %w", u.ID, err)
	}
	return c, nil
}

// applies reports whether the rule applies to a session of the kind; a rule
// that names no kinds applies to all.
func (u rule) applies(kind string) bool {
	return len(u.kinds) == 0 || slices.Contains(u.kinds, kind)
}

// prompted reports whether a printed line asks for a secret.
func (r *Rules) prompted(line string) bool {
	for _, re := range r.prompts {
		if re.MatchString(line) {
			return true
		}
	}
	return false
}

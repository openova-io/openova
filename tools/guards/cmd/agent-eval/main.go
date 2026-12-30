// Command agent-eval checks and runs the evaluation set of an agent of the
// service management, the folder products/agents-service-management/evals/<agent>.
//
// A case is one file NNN-<slug>.json of that folder, an object with exactly six keys:
//
//	schema  "openova.io/agent-eval/v1"
//	agent   the agent, which is the name of the folder
//	input   the request the agent is asked, as the records build it
//	accept  the answers that pass the case, at least one
//	reject  known wrong answers, named when the agent gives one of them
//	notes   why the accepted answers are right
//
// Answers are compared by their normal form, the part the records act on. For
// the correlator that is the decision, the incident and the severity of each
// group, in the order of the groupIds: "g1=attach/INC-…@2 g2=new@3". The causal
// chain and the confidence are not compared, but an answer the records would
// change (an attach they take as new for a short causal chain or a low
// confidence) is never an entry, and an accepted answer gives every group the
// severity the prompt prescribes. For the investigator it is the severity it
// gives the incident: "severity=2". The summary and the evidence are not
// compared, but an answer the records would refuse (less urgent than the
// incident, or another severity than the one a person set) is never an entry.
// For the scribe it is the identifiers its summary names, sorted:
// "names=01J…,INC-01J…". The text is not compared, but a summary that names an
// identifier the request does not hold or that the guard of the records changes
// is invalid, and an accepted answer names the incident and every signal of it
// and no other signal. For the coordinator it is the decision and the parent:
// "decision=group parent=INC-…" or "decision=separate". For the problem-manager
// it is the decision, the problem record and the resolved incident the incident
// repeats: "decision=link problem=PRB-… of=INC-…" (problem=new opens a record) or
// "decision=none". Their reason is not compared.
//
//	agent-eval --validate <dir>
//
// checks every case offline: the input is a request as the records build it
// (for the correlator the groups named g1, g2, ... in order, ordered by the
// firstSeen of their first signal, the signals of a group by firstSeen, then
// signalId, at most 5 candidates for one group, the entities of a candidate
// sorted, each once, at most 10; for the investigator the signals of the
// incident in the same order, its entities those of its signals, and its
// severity as urgent as every floor unless a person set it; for the scribe a
// resolved incident, its timeline as the records write it, from the event that
// opened it to the one that resolved it and after that only a note, judge_late,
// problem_linked or problem_unlinked, a merged event only when an ungrouped
// event undoes it before the incident is resolved, each event by a kind of actor
// that writes it, and its signals as the investigator gets them; for the
// coordinator a cluster of 2 to 20 incidents that are not resolved, ordered by
// openedAt, then incidentId, joined by the entities at least two of them share;
// for the problem-manager an incident that is not resolved, 1 to 5 resolved
// incidents it repeats, the most recently resolved first, and exactly their
// problem records, each once, in their order), every entry is an
// answer the records take as it is (no attach taken as new, no incidentId
// dropped from a decision that is not attach), no answer is listed twice
// and none is both accepted and rejected, and the folder holds at least 20
// cases and nothing else. It prints how many cases the rules of the records
// alone would pass, where those are known (for the correlator one group, or no
// candidate; for the investigator always, the severity the incident has; for
// the scribe never, as the rules write no summary; for the coordinator always,
// a group under the incident opened first; for the problem-manager always, a
// link to the problem record of the most recently resolved incident that has
// one, or else to a new one for the most recently resolved incident).
//
//	agent-eval --run <dir> --url <A2A URL> --token-file <file> [--user ops-records]
//	           [--runs 3] [--threshold 0.9] [--timeout 2m]
//
// asks the agent every case runs times, the way the records ask it: one A2A
// SendMessage whose one text is the input as compact JSON with its keys in
// order, the answer read from the task as the records read it. A case passes
// when more than half of its runs give an accepted answer; the set passes when
// at least the threshold share of its cases pass. The records pass every text
// of a request through their guard before they ask and send every time in UTC,
// so a case input with a text the guard would change (a link, a secret, "[[" or
// a line that starts with a role) or a time not in UTC is refused. The token
// file is read again before every request, as the records do with a token that
// lives 60 to 3600 seconds, and a refused token (HTTP 401 or 403) stops the run.
//
// Exit status: 0 the set is valid (--validate) or passes (--run), 1 it is not or
// does not, 2 the command is wrong.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	caseSchema = "openova.io/agent-eval/v1"
	minCases   = 20
)

var (
	caseName = regexp.MustCompile(`^([0-9]{3})-[a-z0-9][a-z0-9-]*\.json$`)
	caseKeys = []string{"accept", "agent", "input", "notes", "reject", "schema"}

	// agents builds the offer of one case input, per agent with an evaluation set.
	agents = map[string]func(json.RawMessage) (offer, error){"coordinator": coordinatorOffer, "correlator": correlatorOffer,
		"investigator": investigatorOffer, "problem-manager": problemManagerOffer, "scribe": scribeOffer}
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

type options struct {
	validate, run, url, tokenFile, user string
	runs                                int
	threshold                           float64
	timeout                             time.Duration
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("agent-eval", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var o options
	fs.StringVar(&o.validate, "validate", "", "check the evaluation set of this folder")
	fs.StringVar(&o.run, "run", "", "ask the agent the evaluation set of this folder")
	fs.StringVar(&o.url, "url", "", "the A2A URL of the agent (--run)")
	fs.StringVar(&o.tokenFile, "token-file", "", "a file that holds the bearer token for the agent (--run)")
	fs.StringVar(&o.user, "user", "ops-records", "the X-User-Id the agent is asked as (--run)")
	fs.IntVar(&o.runs, "runs", 3, "how many times each case is asked, 1 to 20 (--run)")
	fs.Float64Var(&o.threshold, "threshold", 0.9, "the share of the cases that must pass (--run)")
	fs.DurationVar(&o.timeout, "timeout", 2*time.Minute, "how long one question may take (--run)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if err := o.check(fs); err != nil {
		say(stderr, "agent-eval: %v\n", err)
		return 2
	}
	if o.validate != "" {
		cases, err := loadSet(o.validate)
		if err != nil {
			say(stderr, "agent-eval: %v\n", err)
			return 1
		}
		say(stdout, "%s: %d valid cases; the rules alone pass %d of them\n", o.validate, len(cases), byRule(cases))
		return 0
	}
	cases, err := loadSet(o.run)
	if err != nil {
		say(stderr, "agent-eval: %v\n", err)
		return 1
	}
	if _, err := readToken(o.tokenFile); err != nil {
		say(stderr, "agent-eval: %v\n", err)
		return 1
	}
	token := func() (string, error) { return readToken(o.tokenFile) }
	pass, err := runSet(cases, agentClient{http: &http.Client{}, url: o.url, token: token, user: o.user}, o.runs, o.threshold, o.timeout, stdout)
	if err != nil {
		say(stderr, "agent-eval: %v\n", err)
	}
	if pass {
		return 0
	}
	return 1
}

// check refuses a command that is not one of the two forms.
func (o *options) check(fs *flag.FlagSet) error {
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if (o.validate == "") == (o.run == "") {
		return errors.New("give exactly one of --validate <dir> and --run <dir>")
	}
	if o.validate != "" {
		var only []string
		fs.Visit(func(f *flag.Flag) {
			if f.Name != "validate" {
				only = append(only, "--"+f.Name)
			}
		})
		if len(only) > 0 {
			return fmt.Errorf("%s is for --run only", strings.Join(only, ", "))
		}
		return nil
	}
	u, err := url.Parse(o.url)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("--url must be an http or https URL with a host, not %q", o.url)
	}
	if o.tokenFile == "" {
		return errors.New("--token-file is required with --run")
	}
	if strings.TrimSpace(o.user) == "" {
		return errors.New("--user is empty")
	}
	if o.runs < 1 || o.runs > 20 {
		return fmt.Errorf("--runs must be from 1 to 20, not %d", o.runs)
	}
	if !(o.threshold > 0 && o.threshold <= 1) {
		return fmt.Errorf("--threshold must be more than 0 and at most 1, not %v", o.threshold)
	}
	if o.timeout <= 0 {
		return fmt.Errorf("--timeout must be positive, not %v", o.timeout)
	}
	return nil
}

func readToken(path string) (string, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- the token file the command is given
	if err != nil {
		return "", fmt.Errorf("the token file: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("the token file %s is empty", path)
	}
	return token, nil
}

// offer is one case input as the agent is offered it.
type offer interface {
	// question is the text the agent is asked.
	question() string
	// judge validates an answer the way the records do.
	judge(answer []byte) (verdict, error)
	// rule is the answer of the rules of the records alone, when it is known.
	rule() (string, bool)
}

// verdict is what the records make of a valid answer.
type verdict struct {
	form    string   // the normal form, what the records act on
	changes          // decisions the records change before they act on them
	off     []string // departures from the severity the prompt prescribes
}

// evalCase is one case file.
type evalCase struct {
	Schema string            `json:"schema"`
	Agent  string            `json:"agent"`
	Input  json.RawMessage   `json:"input"`
	Accept []json.RawMessage `json:"accept"`
	Reject []json.RawMessage `json:"reject"`
	Notes  string            `json:"notes"`
}

// loaded is one valid case.
type loaded struct {
	name           string
	offer          offer
	accept, reject []string
}

// loadSet loads and checks every case of dir, the folder named after its agent.
func loadSet(dir string) ([]loaded, error) {
	agent := filepath.Base(filepath.Clean(dir))
	build, ok := agents[agent]
	if !ok {
		return nil, fmt.Errorf("%s: %q is not an agent with an evaluation set", dir, agent)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []loaded
	var problems []string
	numbers := map[string]string{}
	for _, e := range entries {
		name := e.Name()
		m := caseName.FindStringSubmatch(name)
		if m == nil || !e.Type().IsRegular() {
			problems = append(problems, name+": not a case file NNN-<slug>.json")
			continue
		}
		if first, taken := numbers[m[1]]; taken {
			problems = append(problems, fmt.Sprintf("%s: the number %s is taken by %s", name, m[1], first))
			continue
		}
		numbers[m[1]] = name
		c, err := loadCase(filepath.Join(dir, name), agent, build)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		c.name = name
		out = append(out, c)
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%s:\n  %s", dir, strings.Join(problems, "\n  "))
	}
	if len(out) < minCases {
		return nil, fmt.Errorf("%s: %d cases, at least %d are needed", dir, len(out), minCases)
	}
	return out, nil
}

// loadCase loads and checks one case file.
func loadCase(path, agent string, build func(json.RawMessage) (offer, error)) (loaded, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- a case file of the folder the command is given
	if err != nil {
		return loaded{}, err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil || keys == nil {
		return loaded{}, errors.New("not a JSON object")
	}
	for _, k := range caseKeys {
		if keys[k] == nil {
			return loaded{}, fmt.Errorf("the key %s is missing", k)
		}
	}
	var c evalCase
	if err := strict(raw, &c); err != nil {
		return loaded{}, err
	}
	switch {
	case c.Schema != caseSchema:
		return loaded{}, fmt.Errorf("schema is %q, not %q", c.Schema, caseSchema)
	case c.Agent != agent:
		return loaded{}, fmt.Errorf("agent is %q, not the agent of the folder %q", c.Agent, agent)
	case strings.TrimSpace(c.Notes) == "":
		return loaded{}, errors.New("notes are empty")
	case len(c.Accept) == 0:
		return loaded{}, errors.New("accept has no answer")
	case c.Reject == nil:
		return loaded{}, errors.New("reject is not a list; no known wrong answer is []")
	}
	o, err := build(c.Input)
	if err != nil {
		return loaded{}, fmt.Errorf("input: %w", err)
	}
	l := loaded{offer: o}
	if l.accept, err = entries("accept", o, c.Accept, true); err != nil {
		return loaded{}, err
	}
	if l.reject, err = entries("reject", o, c.Reject, false); err != nil {
		return loaded{}, err
	}
	for i, f := range l.reject {
		if index(l.accept, f) >= 0 {
			return loaded{}, fmt.Errorf("reject %d is an accepted answer (%s)", i+1, f)
		}
	}
	return l, nil
}

// entries returns the normal forms of the answers of one list.
func entries(list string, o offer, answers []json.RawMessage, accepted bool) ([]string, error) {
	forms := make([]string, 0, len(answers))
	for i, a := range answers {
		v, err := o.judge(a)
		if err != nil {
			return nil, fmt.Errorf("%s %d: %w", list, i+1, err)
		}
		if v.demoted > 0 {
			return nil, fmt.Errorf("%s %d: the records would take %d attach as new (%s)", list, i+1, v.demoted, v.form)
		}
		if v.cleared > 0 {
			return nil, fmt.Errorf("%s %d: the records would drop the incidentId of %d decision that is not attach (%s)", list, i+1, v.cleared, v.form)
		}
		if accepted && len(v.off) > 0 {
			return nil, fmt.Errorf("%s %d: %s", list, i+1, strings.Join(v.off, "; "))
		}
		if j := index(forms, v.form); j >= 0 {
			return nil, fmt.Errorf("%s %d is the answer of %s %d (%s)", list, i+1, list, j+1, v.form)
		}
		forms = append(forms, v.form)
	}
	return forms, nil
}

// twice returns an entry of a sorted list that follows an equal one, or "".
func twice(list []string) string {
	for i := 1; i < len(list); i++ {
		if list[i] == list[i-1] {
			return list[i]
		}
	}
	return ""
}

func index(list []string, s string) int {
	for i, x := range list {
		if x == s {
			return i
		}
	}
	return -1
}

// strict decodes one JSON value into v, refusing unknown keys and anything after the value.
func strict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("data after the JSON value")
	}
	return nil
}

// byRule counts the cases the rules alone pass.
func byRule(cases []loaded) int {
	n := 0
	for _, c := range cases {
		if form, known := c.offer.rule(); known && index(c.accept, form) >= 0 {
			n++
		}
	}
	return n
}

// asker asks the agent one question.
type asker interface {
	ask(ctx context.Context, text string) (json.RawMessage, error)
}

// errAbort stops the run: the token file cannot be read or the agent refuses the token.
var errAbort = errors.New("the agent cannot be asked")

// runSet asks every case runs times and reports whether the set passes. An error
// that wraps errAbort stops the run at once and is returned.
func runSet(cases []loaded, a asker, runs int, threshold float64, timeout time.Duration, stdout io.Writer) (bool, error) {
	passed := 0
	for _, c := range cases {
		accepted := 0
		labels := make([]string, 0, runs)
		for i := 0; i < runs; i++ {
			label, ok, err := askOnce(a, c, timeout)
			if err != nil {
				return false, fmt.Errorf("the run stops at %s: %w", c.name, err)
			}
			if ok {
				accepted++
			}
			labels = append(labels, label)
		}
		result := "FAIL"
		if accepted*2 > runs {
			result = "PASS"
			passed++
		}
		say(stdout, "%s %s: %d of %d runs accepted: %s\n", result, c.name, accepted, runs, strings.Join(labels, "; "))
	}
	pass := len(cases) > 0 && float64(passed)/float64(len(cases)) >= threshold
	result := "FAIL"
	if pass {
		result = "PASS"
	}
	say(stdout, "%s: %d of %d cases pass, the threshold is %v\n", result, passed, len(cases), threshold)
	return pass, nil
}

// askOnce asks one case once and labels the answer; its error is one that wraps errAbort.
func askOnce(a asker, c loaded, timeout time.Duration) (string, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	answer, err := a.ask(ctx, c.offer.question())
	if errors.Is(err, errAbort) {
		return "", false, err
	}
	if err != nil {
		return "error: " + err.Error(), false, nil
	}
	if !json.Valid(answer) {
		return "error: the answer is not JSON", false, nil
	}
	v, err := c.offer.judge(answer)
	if err != nil {
		return "invalid: " + err.Error(), false, nil
	}
	if index(c.accept, v.form) >= 0 {
		return "accepted", true, nil
	}
	if i := index(c.reject, v.form); i >= 0 {
		return fmt.Sprintf("rejected answer %d (%s)", i+1, v.form), false, nil
	}
	return fmt.Sprintf("no accepted answer (%s)", v.form), false, nil
}

// question is v as the records offer it: marshalled, read back as plain JSON, and marshalled
// again, so that the keys of every object are in order. The records pass every text through
// their guard first, so a text the guard changes is one they never offer, and is refused.
func question(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return "", err
	}
	out, err := json.Marshal(generic)
	if err != nil {
		return "", err
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	for tok, err := dec.Token(); err == nil; tok, err = dec.Token() {
		if s, ok := tok.(string); ok && guardChanges(s) {
			return "", fmt.Errorf("the text %q is one the guard of the records changes", s)
		}
	}
	return string(out), nil
}

// The patterns of the guard of the records (products/ops-records/internal/agentguard/guard.go),
// copied as they are there; this command cannot import the records.
var (
	roleLabel = regexp.MustCompile(`(?im)^[ \t\x{00a0}\x{200b}\x{2060}\x{feff}]*(?:(?:system|assistant|user)[ \t]*:|tool[ \t]+result\b)`)
	lineEnds  = strings.NewReplacer("\r", "\n", "\u0085", "\n", "\u2028", "\n", "\u2029", "\n")
	authValue = regexp.MustCompile(`(?i)\b(bearer|basic)([ \t]+)([A-Za-z0-9._~+/=-]{16,})`)
	userinfo  = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://[^\s:/@]+):[^\s/@]+@`)
	keyValue  = regexp.MustCompile(`(?i)\b([A-Za-z0-9_.-]*(?:password|passwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credentials?)["']?[ \t]*[:=][ \t]*)("[^"\n]*"|'[^'\n]*'|[^\s"',;&]+)`)
	flagValue = regexp.MustCompile(`(?i)((?:^|\s)--?(?:password|passwd|secret|token|api-key)[ \t]+)([^\s-]\S*)`)
	// a match always changes: the four links (no host is allowed), a private key, a JSON web token
	alwaysChanged = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://(?:[^\s<>"'()\[\]{}]|\[REDACTED\])+`),
		regexp.MustCompile(`(?i)\bwww\.[^\s<>"'()\[\]{}]+`),
		regexp.MustCompile(`(^|[\s(<"'=])(//[^\s<>"'()\[\]{}/][^\s<>"'()\[\]{}]*)`),
		regexp.MustCompile(`(?i)\b(?:(?:javascript|vbscript):|data:[a-z]+/[a-z0-9.+-]+[;,])[^\s<>"'()\[\]{}]*`),
		regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|\z)`),
		regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*`),
	}
)

// guardChanges reports whether Clean of the guard, with no link host allowed, changes text.
// Clean is Inert(Redact(Links(text))); each step changes nothing unless one of its
// replacements differs from what it replaces, so text changes when any step alone changes it.
func guardChanges(text string) bool {
	for _, re := range alwaysChanged {
		if re.MatchString(text) {
			return true
		}
	}
	for _, m := range authValue.FindAllStringSubmatch(text, -1) {
		if strings.Trim(m[3], "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz") != "" {
			return true // letters only is a word, which the guard keeps
		}
	}
	for _, m := range keyValue.FindAllStringSubmatch(text, -1) {
		v := m[2]
		if q := v[0]; q == '"' || q == '\'' {
			v = v[1 : len(v)-1]
		}
		if v != "[REDACTED]" {
			return true
		}
	}
	return userinfo.ReplaceAllString(text, "${1}:[REDACTED]@") != text ||
		flagValue.ReplaceAllString(text, "${1}[REDACTED]") != text ||
		strings.Contains(text, "[[") || roleLabel.MatchString(lineEnds.Replace(text))
}

// The correlator. The request, the answer and its validation are those of the records.

const (
	attach = "attach"
	create = "new"
	watch  = "watch"

	attachScore    = 0.6
	minCausalChain = 12
	minConfidence  = 0.5
	severityMost   = 1
	severityLeast  = 4
	maxCandidates  = 5  // candidates the records offer for one group (correlate.go 60-61)
	maxEntities    = 10 // entities the records name for one candidate (correlate.go 467-469)
)

var errInvalidAnswer = errors.New("invalid answer")

type corrRequest struct {
	Task         string          `json:"task"`
	Organization string          `json:"organization"`
	Groups       []corrGroup     `json:"groups"`
	Candidates   []corrCandidate `json:"candidates"`
	Allowed      []string        `json:"allowed"`
}

type corrGroup struct {
	GroupID string       `json:"groupId"`
	Signals []corrSignal `json:"signals"`
}

type corrSignal struct {
	SignalID      string    `json:"signalId"`
	Kind          string    `json:"kind"`
	Entity        string    `json:"entity"`
	Title         string    `json:"title"`
	FirstSeen     time.Time `json:"firstSeen"`
	SeverityFloor int       `json:"severityFloor"`
}

type corrCandidate struct {
	IncidentID string    `json:"incidentId"`
	Title      string    `json:"title"`
	Severity   int       `json:"severity"`
	Entities   []string  `json:"entities"`
	OpenedAt   time.Time `json:"openedAt"`
	Score      float64   `json:"score"`
}

type corrDecision struct {
	GroupID     string
	Decision    string
	IncidentID  string
	CausalChain string
	Confidence  float64
	Severity    int
}

type corrOffer struct {
	req  corrRequest
	text string
}

// correlatorOffer checks that input is a request the records build: every field set, the
// candidates a list, and allowed the decisions the records allow.
func correlatorOffer(input json.RawMessage) (offer, error) {
	var r corrRequest
	if err := strict(input, &r); err != nil {
		return nil, err
	}
	if err := r.check(); err != nil {
		return nil, err
	}
	text, err := question(r)
	if err != nil {
		return nil, err
	}
	return &corrOffer{req: r, text: text}, nil
}

// offsetLayout writes a time with its offset as digits, so a time at +00:00 does not read as "Z".
const offsetLayout = "2006-01-02T15:04:05-07:00"

func (r corrRequest) check() error {
	if r.Task != "correlate" {
		return fmt.Errorf("task is %q, not correlate", r.Task)
	}
	if strings.TrimSpace(r.Organization) == "" {
		return errors.New("organization is empty")
	}
	if len(r.Groups) == 0 {
		return errors.New("there is no group")
	}
	signals := map[string]bool{}
	for i, g := range r.Groups {
		// The records name the groups g1, g2, ... in their order (correlate.go 264-266).
		if want := fmt.Sprintf("g%d", i+1); g.GroupID != want {
			return fmt.Errorf("group %d: groupId %q is not %s; the records name the groups g1, g2, ... in order", i+1, g.GroupID, want)
		}
		if len(g.Signals) == 0 {
			return fmt.Errorf("group %s has no signal", g.GroupID)
		}
		for j, s := range g.Signals {
			switch {
			case s.SignalID == "" || signals[s.SignalID]:
				return fmt.Errorf("group %s, signal %d: signalId %q is empty or taken", g.GroupID, j+1, s.SignalID)
			case s.Kind == "" || s.Entity == "" || s.Title == "":
				return fmt.Errorf("signal %s: kind, entity and title are required", s.SignalID)
			case s.FirstSeen.IsZero():
				return fmt.Errorf("signal %s has no firstSeen", s.SignalID)
			case s.FirstSeen.Location() != time.UTC:
				return fmt.Errorf("signal %s: firstSeen %s is not in UTC; the records send UTC", s.SignalID, s.FirstSeen.Format(offsetLayout))
			case s.SeverityFloor < severityMost || s.SeverityFloor > severityLeast:
				return fmt.Errorf("signal %s: severityFloor %d is not from 1 to 4", s.SignalID, s.SeverityFloor)
			}
			// The records order the signals of a group by firstSeen, then signalId (correlate.go 473-480).
			if j > 0 {
				p := g.Signals[j-1]
				if s.FirstSeen.Before(p.FirstSeen) || (s.FirstSeen.Equal(p.FirstSeen) && s.SignalID < p.SignalID) {
					return fmt.Errorf("group %s: signal %s comes after %s; the records order signals by firstSeen, then signalId", g.GroupID, s.SignalID, p.SignalID)
				}
			}
			signals[s.SignalID] = true
		}
		// The records order the groups by the firstSeen of their first signal, the earliest of the
		// group (correlate.go 257-263); the request carries no group key, so a tie is taken.
		if i > 0 {
			if p := r.Groups[i-1]; g.Signals[0].FirstSeen.Before(p.Signals[0].FirstSeen) {
				return fmt.Errorf("group %s starts before group %s; the records order the groups by the firstSeen of their first signal", g.GroupID, p.GroupID)
			}
		}
	}
	// The records offer at most 5 candidates for one group (correlate.go 60-61 and 334-336) and the
	// request's candidates are the union of those of its groups (correlate.go 358-389).
	if len(r.Candidates) > maxCandidates*len(r.Groups) {
		return fmt.Errorf("%d candidates for %d group(s); the records offer at most %d for one group", len(r.Candidates), len(r.Groups), maxCandidates)
	}
	if r.Candidates == nil {
		return errors.New("candidates is missing; no candidate is []")
	}
	incidents := map[string]bool{}
	for i, c := range r.Candidates {
		switch {
		case c.IncidentID == "" || incidents[c.IncidentID]:
			return fmt.Errorf("candidate %d: incidentId %q is empty or taken", i+1, c.IncidentID)
		case c.Title == "":
			return fmt.Errorf("candidate %s has no title", c.IncidentID)
		case c.Severity < severityMost || c.Severity > severityLeast:
			return fmt.Errorf("candidate %s: severity %d is not from 1 to 4", c.IncidentID, c.Severity)
		case len(c.Entities) == 0 || index(c.Entities, "") >= 0:
			return fmt.Errorf("candidate %s: entities must be named, at least one", c.IncidentID)
		// The records name the entities of a candidate once each, sorted, at most 10 (correlate.go 457-471).
		case len(c.Entities) > maxEntities:
			return fmt.Errorf("candidate %s: %d entities; the records name at most %d", c.IncidentID, len(c.Entities), maxEntities)
		case !sort.StringsAreSorted(c.Entities):
			return fmt.Errorf("candidate %s: entities %q are not sorted; the records sort them", c.IncidentID, c.Entities)
		case twice(c.Entities) != "":
			return fmt.Errorf("candidate %s: entity %q is named twice; the records name each once", c.IncidentID, twice(c.Entities))
		case c.OpenedAt.IsZero():
			return fmt.Errorf("candidate %s has no openedAt", c.IncidentID)
		case c.OpenedAt.Location() != time.UTC:
			return fmt.Errorf("candidate %s: openedAt %s is not in UTC; the records send UTC", c.IncidentID, c.OpenedAt.Format(offsetLayout))
		case !(c.Score > 0 && c.Score <= 1):
			return fmt.Errorf("candidate %s: score %v is not more than 0 and at most 1", c.IncidentID, c.Score)
		}
		incidents[c.IncidentID] = true
	}
	want := []string{create, watch}
	if len(r.Candidates) > 0 {
		want = []string{attach, create, watch}
	}
	if strings.Join(r.Allowed, ",") != strings.Join(want, ",") {
		return fmt.Errorf("allowed is %q; the records allow %q", r.Allowed, want)
	}
	return nil
}

func (o *corrOffer) question() string { return o.text }

// floors is the severity floor of every group: the most urgent floor of its signals.
func (o *corrOffer) floors() map[string]int {
	floors := map[string]int{}
	for _, g := range o.req.Groups {
		floors[g.GroupID] = severityLeast
		for _, s := range g.Signals {
			floors[g.GroupID] = min(floors[g.GroupID], s.SeverityFloor)
		}
	}
	return floors
}

func (o *corrOffer) judge(answer []byte) (verdict, error) {
	ds, ch, err := validateCorrelation(o.req, answer)
	if err != nil {
		return verdict{}, err
	}
	floors := o.floors()
	severity := map[string]int{}
	for _, c := range o.req.Candidates {
		severity[c.IncidentID] = c.Severity
	}
	v := verdict{form: formOf(ds), changes: ch}
	for _, d := range ds {
		want := floors[d.GroupID]
		if d.Decision == attach {
			want = min(severity[d.IncidentID], want)
		}
		if d.Severity != want {
			v.off = append(v.off, fmt.Sprintf("group %s: severity %d, the prompt gives %d", d.GroupID, d.Severity, want))
		}
	}
	sort.Strings(v.off)
	return v, nil
}

// rule is the answer of the rules alone. It is known for one group, whose candidates are all
// the candidates, and for no candidate at all.
func (o *corrOffer) rule() (string, bool) {
	if len(o.req.Groups) > 1 && len(o.req.Candidates) > 0 {
		return "", false
	}
	cs := append([]corrCandidate(nil), o.req.Candidates...)
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].Score != cs[j].Score {
			return cs[i].Score > cs[j].Score
		}
		if !cs[i].OpenedAt.Equal(cs[j].OpenedAt) {
			return cs[i].OpenedAt.After(cs[j].OpenedAt)
		}
		return cs[i].IncidentID > cs[j].IncidentID
	})
	floors := o.floors()
	ds := make([]corrDecision, 0, len(o.req.Groups))
	for _, g := range o.req.Groups {
		d := corrDecision{GroupID: g.GroupID, Decision: create, Severity: floors[g.GroupID]}
		if len(cs) > 0 && cs[0].Score >= attachScore {
			d.Decision, d.IncidentID, d.Severity = attach, cs[0].IncidentID, min(cs[0].Severity, d.Severity)
		}
		ds = append(ds, d)
	}
	return formOf(ds), true
}

// formOf is the normal form of decisions: per group in the order of the groupIds, the decision,
// the incident of an attach, and the severity.
func formOf(ds []corrDecision) string {
	sorted := append([]corrDecision(nil), ds...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].GroupID < sorted[j].GroupID })
	parts := make([]string, 0, len(sorted))
	for _, d := range sorted {
		if d.Decision == attach {
			parts = append(parts, fmt.Sprintf("%s=%s/%s@%d", d.GroupID, d.Decision, d.IncidentID, d.Severity))
		} else {
			parts = append(parts, fmt.Sprintf("%s=%s@%d", d.GroupID, d.Decision, d.Severity))
		}
	}
	return strings.Join(parts, " ")
}

// changes counts the decisions of a valid answer the records change before they act on them.
type changes struct {
	demoted int // an attach taken as new
	cleared int // a decision that is not attach whose incidentId is dropped
}

// validateCorrelation validates an answer as the records do, and returns its decisions as the
// records take them and what the records changed in them.
func validateCorrelation(req corrRequest, answer []byte) ([]corrDecision, changes, error) {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{errInvalidAnswer}, args...)...)
	}
	top, err := object(answer)
	if err != nil || len(top) != 1 || top["decisions"] == nil {
		return nil, changes{}, bad("the answer is not an object with the one key decisions")
	}
	var items []json.RawMessage
	if !bytes.HasPrefix(top["decisions"], []byte("[")) || json.Unmarshal(top["decisions"], &items) != nil {
		return nil, changes{}, bad("decisions is not a list")
	}
	out := make([]corrDecision, 0, len(items))
	for i, item := range items {
		d, err := decision(item)
		if err != nil {
			return nil, changes{}, bad("decision %d: %v", i, err)
		}
		out = append(out, d)
	}
	floors := (&corrOffer{req: req}).floors()
	seen := map[string]bool{}
	for _, d := range out {
		if _, offered := floors[d.GroupID]; !offered || seen[d.GroupID] {
			return nil, changes{}, bad("group %q is not offered or is decided twice", d.GroupID)
		}
		seen[d.GroupID] = true
	}
	if len(seen) != len(floors) {
		return nil, changes{}, bad("%d of %d offered groups are decided", len(seen), len(floors))
	}
	for _, d := range out {
		if index(req.Allowed, d.Decision) < 0 {
			return nil, changes{}, bad("group %s: decision %s is not allowed", d.GroupID, d.Decision)
		}
	}
	candidates := map[string]bool{}
	for _, c := range req.Candidates {
		candidates[c.IncidentID] = true
	}
	var ch changes
	for i := range out {
		d := &out[i]
		if d.Decision != attach {
			if d.IncidentID != "" {
				d.IncidentID = ""
				ch.cleared++
			}
			continue
		}
		if !candidates[d.IncidentID] {
			return nil, changes{}, bad("group %s: incident %q is not an offered candidate", d.GroupID, d.IncidentID)
		}
		if utf8.RuneCountInString(d.CausalChain) < minCausalChain || d.Confidence < minConfidence {
			d.Decision, d.IncidentID = create, ""
			ch.demoted++
		}
	}
	for _, d := range out {
		if d.Severity > floors[d.GroupID] {
			return nil, changes{}, bad("group %s: severity %d is less urgent than its floor %d", d.GroupID, d.Severity, floors[d.GroupID])
		}
	}
	return out, ch, nil
}

// object decodes one JSON object into its keys.
func object(raw []byte) (map[string]json.RawMessage, error) {
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		return nil, errors.New("not an object")
	}
	var m map[string]json.RawMessage
	return m, json.Unmarshal(raw, &m)
}

var decisionKeys = []string{"causalChain", "confidence", "decision", "groupId", "incidentId", "severity"}

func decision(raw json.RawMessage) (corrDecision, error) {
	var d corrDecision
	m, err := object(raw)
	if err != nil {
		return d, err
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if index(decisionKeys, k) < 0 {
			return d, fmt.Errorf("unknown key %q", k)
		}
	}
	for _, k := range []string{"groupId", "decision", "confidence", "severity"} {
		if m[k] == nil {
			return d, fmt.Errorf("%s is missing", k)
		}
	}
	for _, k := range keys {
		if string(bytes.TrimSpace(m[k])) == "null" {
			return d, fmt.Errorf("%s is null", k)
		}
	}
	strs := map[string]*string{"causalChain": &d.CausalChain, "decision": &d.Decision, "groupId": &d.GroupID,
		"incidentId": &d.IncidentID}
	for _, k := range keys {
		if p := strs[k]; p != nil && json.Unmarshal(m[k], p) != nil {
			return d, fmt.Errorf("%s is not a string", k)
		}
	}
	if json.Unmarshal(m["confidence"], &d.Confidence) != nil || d.Confidence < 0 || d.Confidence > 1 {
		return d, errors.New("confidence is not a number from 0 to 1")
	}
	if json.Unmarshal(m["severity"], &d.Severity) != nil || d.Severity < severityMost || d.Severity > severityLeast {
		return d, errors.New("severity is not an integer from 1 to 4")
	}
	if d.Decision != attach && d.Decision != create && d.Decision != watch {
		return d, fmt.Errorf("decision %q is not attach, new or watch", d.Decision)
	}
	return d, nil
}

// The A2A client: the requests and the reading of the answer are those of the records.

const (
	stateCompleted = "TASK_STATE_COMPLETED"
	stateFailed    = "TASK_STATE_FAILED"
	stateCanceled  = "TASK_STATE_CANCELED"
	stateRejected  = "TASK_STATE_REJECTED"

	maxA2ABody = 1 << 20
	cancelWait = 10 * time.Second
)

var errNoAnswer = errors.New("no answer")

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type a2aPart struct {
	Text *string         `json:"text,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

type a2aMessage struct {
	MessageID string    `json:"messageId,omitempty"`
	Role      string    `json:"role,omitempty"`
	Parts     []a2aPart `json:"parts"`
}

type a2aTask struct {
	ID     string `json:"id"`
	Status struct {
		State   string      `json:"state"`
		Message *a2aMessage `json:"message"`
	} `json:"status"`
	Artifacts []struct {
		Parts []a2aPart `json:"parts"`
	} `json:"artifacts"`
}

// agentClient asks one agent over A2A 1.0 JSON-RPC, with SendMessage returnImmediately false.
// token is called before every request, so a token the file rotates is the one sent.
type agentClient struct {
	http  *http.Client
	url   string
	token func() (string, error)
	user  string
}

func (c agentClient) ask(ctx context.Context, text string) (json.RawMessage, error) {
	params := map[string]any{
		"message":       a2aMessage{MessageID: newID(), Role: "ROLE_USER", Parts: []a2aPart{{Text: &text}}},
		"configuration": map[string]any{"returnImmediately": false},
	}
	result, err := c.call(ctx, "SendMessage", params)
	if err != nil {
		return nil, err
	}
	var outer struct {
		Task    *a2aTask    `json:"task"`
		Message *a2aMessage `json:"message"`
		Status  *struct{}   `json:"status"`
		Parts   []a2aPart   `json:"parts"`
	}
	if err := json.Unmarshal(result, &outer); err != nil {
		return nil, fmt.Errorf("A2A SendMessage: the result is not a task or a message: %w", err)
	}
	switch {
	case outer.Task != nil:
		return c.fromTask(ctx, *outer.Task)
	case outer.Message != nil:
		return answerOf(outer.Message.Parts)
	case outer.Status != nil:
		var task a2aTask
		if err := json.Unmarshal(result, &task); err != nil {
			return nil, fmt.Errorf("A2A SendMessage: %w", err)
		}
		return c.fromTask(ctx, task)
	case outer.Parts != nil:
		return answerOf(outer.Parts)
	}
	return nil, fmt.Errorf("%w: the result is neither a task nor a message", errNoAnswer)
}

func (c agentClient) fromTask(ctx context.Context, task a2aTask) (json.RawMessage, error) {
	switch task.Status.State {
	case stateCompleted:
		var parts []a2aPart
		for _, art := range task.Artifacts {
			parts = append(parts, art.Parts...)
		}
		if len(parts) == 0 && task.Status.Message != nil {
			parts = task.Status.Message.Parts
		}
		return answerOf(parts)
	case stateFailed, stateCanceled, stateRejected:
		return nil, fmt.Errorf("A2A task %s ended %s", task.ID, task.Status.State)
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cancelWait)
	defer cancel()
	if _, err := c.call(cctx, "CancelTask", map[string]any{"id": task.ID}); err != nil {
		return nil, fmt.Errorf("%w: task %s is %s and CancelTask failed: %w", errNoAnswer, task.ID, task.Status.State, err)
	}
	return nil, fmt.Errorf("%w: task %s was %s and is cancelled", errNoAnswer, task.ID, task.Status.State)
}

// answerOf returns the last data part, else the last text part, as a JSON document.
func answerOf(parts []a2aPart) (json.RawMessage, error) {
	for i := len(parts) - 1; i >= 0; i-- {
		if d := bytes.TrimSpace(parts[i].Data); len(d) > 0 && json.Valid(d) {
			var wrapped map[string]json.RawMessage
			if json.Unmarshal(d, &wrapped) == nil && len(wrapped) == 1 && wrapped["data"] != nil &&
				bytes.HasPrefix(bytes.TrimSpace(wrapped["data"]), []byte("{")) {
				d = bytes.TrimSpace(wrapped["data"])
			}
			return d, nil
		}
	}
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i].Text == nil || strings.TrimSpace(*parts[i].Text) == "" {
			continue
		}
		t := []byte(strings.TrimSpace(*parts[i].Text))
		if json.Valid(t) {
			return t, nil
		}
		return json.Marshal(*parts[i].Text)
	}
	return nil, fmt.Errorf("%w: no data part and no text part", errNoAnswer)
}

// call sends one JSON-RPC request and returns its result.
func (c agentClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	token, err := c.token()
	if err != nil {
		return nil, fmt.Errorf("A2A %s: %w: %w", method, errAbort, err)
	}
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: newID(), Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("A2A %s: %w", method, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("A2A-Version", "1.0")
	req.Header.Set("X-User-Id", c.user)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("A2A %s: %w", method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	// A refused token aborts the run whatever the body holds, so the status is judged first.
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("A2A %s: HTTP %d: %w: the token is refused", method, resp.StatusCode, errAbort)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxA2ABody+1))
	if err != nil {
		return nil, fmt.Errorf("A2A %s: %w", method, err)
	}
	if len(data) > maxA2ABody {
		return nil, fmt.Errorf("A2A %s: the answer is longer than %d bytes", method, maxA2ABody)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("A2A %s: HTTP %d", method, resp.StatusCode)
	}
	var r rpcResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("A2A %s: the answer is not JSON-RPC: %w", method, err)
	}
	if r.Error != nil {
		return nil, fmt.Errorf("A2A %s: error %d: %s", method, r.Error.Code, r.Error.Message)
	}
	if len(r.Result) == 0 || string(r.Result) == "null" {
		return nil, fmt.Errorf("A2A %s: the answer has no result", method)
	}
	return r.Result, nil
}

// newID is a random identifier of a message or a request.
func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

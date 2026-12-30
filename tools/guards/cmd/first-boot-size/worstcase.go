package main

// The worst case of a pack written as data: a pack whose worst case is
// infra/providers/<pack>/user_data_worst_case.json (the repository takes no
// new Python) instead of infra/providers/<pack>/user_data_worst_case.py. The
// data belongs to the
// pack: its inputs at their longest, its regions, the stand-ins of the
// resources its render reads and the surfaces it measures; this guard names no
// cloud. The engine is the one of scripts/cloudinit-size-check.py: it reads the
// locals of the pack's main.tf, keeps the ones the render reads, puts the
// resources and the data sources the render reads in a file of stand-ins, and
// lets OpenTofu evaluate the real expressions, so the render is the module's
// own and not a copy of it. The fillers and the values every cloud shares are
// the ones of scripts/cloudinit-size-check.py, so a render here and a render
// there of the same input are the same bytes.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// surface is one worst-case render of a pack. A surface with a reason in
// refused is measured and stated, and never enters the table.
type surface struct {
	label, text, refused string
}

// tofuRunner runs OpenTofu in a folder and returns what it printed.
type tofuRunner func(dir string, args ...string) ([]byte, error)

// execTofu runs the tofu of the PATH in the folder, its data in the folder.
func execTofu(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("tofu", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TF_IN_AUTOMATION=1", "TF_DATA_DIR="+filepath.Join(dir, ".data"))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("tofu %s failed: %w\n%s%s", args[0], err, out, stderr.Bytes())
	}
	return out, nil
}

var (
	reHeredoc    = regexp.MustCompile(`^<<(-?)([A-Za-z_][A-Za-z0-9_]*)\n`)
	reLocals     = regexp.MustCompile(`(?m)^locals \{\n`)
	reLocalLine  = regexp.MustCompile(`^(?:[ \t]*(?:#[^\n]*)?\n|[ \t]*([A-Za-z_][A-Za-z0-9_]*)[ \t]*=[ \t]*|\}\n?)`)
	reLocalRef   = regexp.MustCompile(`(?:^|[^\w.])local\.([A-Za-z_][A-Za-z0-9_]*)`)
	reDataRef    = regexp.MustCompile(`(?:^|[^\w.])data\.`)
	rePathModule = regexp.MustCompile(`(^|[^\w.])path\.module\b`)
	reStrip      = regexp.MustCompile(`(?m)^[ ]*#( |$).*\n`)
	reLimit      = regexp.MustCompile(`(?m)^[^#\n]*\buserDataLimitBytes:[ ]*([0-9]+)\b`)
)

// chunk is a span of an expression: code, or the literal text of a string or
// a heredoc.
type chunk struct {
	a, b int
	code bool
}

// frame is one level of the scanner: code, str, interp or heredoc.
type frame struct {
	kind   string
	depth  int
	marker string
}

// scanExpr reads the expression of main.tf that starts at i up to the end of
// its line at bracket depth 0, and returns that end and its chunks.
func scanExpr(src string, i int) (int, []chunk, error) {
	n := len(src)
	stack := []frame{{kind: "code"}}
	start, isCode := i, true
	var chunks []chunk
	sw := func(pos int, code bool) {
		if pos > start {
			chunks = append(chunks, chunk{start, pos, isCode})
		}
		start, isCode = pos, code
	}
	escapes := func() bool {
		switch {
		case strings.HasPrefix(src[i:], "$${"), strings.HasPrefix(src[i:], "%%{"):
			i += 3
		case strings.HasPrefix(src[i:], "${"), strings.HasPrefix(src[i:], "%{"):
			i += 2
			sw(i, true)
			stack = append(stack, frame{kind: "interp"})
		default:
			return false
		}
		return true
	}
	for i < n {
		top := &stack[len(stack)-1]
		c := src[i]
		switch top.kind {
		case "code", "interp":
			if c == '#' || strings.HasPrefix(src[i:], "//") {
				if j := strings.IndexByte(src[i:], '\n'); j < 0 {
					i = n
				} else {
					i += j
				}
				continue
			}
			if strings.HasPrefix(src[i:], "/*") {
				j := strings.Index(src[i:], "*/")
				if j < 0 {
					return 0, nil, errors.New("a comment of main.tf does not end")
				}
				i += j + 2
				continue
			}
			if c == '"' {
				sw(i+1, false)
				stack = append(stack, frame{kind: "str"})
				i++
				continue
			}
			if c == '<' {
				if m := reHeredoc.FindStringSubmatch(src[i:]); m != nil {
					i += len(m[0])
					sw(i, false)
					stack = append(stack, frame{kind: "heredoc", marker: m[2]})
					continue
				}
			}
			switch c {
			case '(', '[', '{':
				top.depth++
			case ')', ']', '}':
				if top.kind == "interp" && top.depth == 0 && c == '}' {
					stack = stack[:len(stack)-1]
					sw(i, false)
					i++
					continue
				}
				top.depth--
			case '\n':
				if len(stack) == 1 && top.depth == 0 {
					sw(i, true)
					return i, chunks, nil
				}
			}
			i++
		case "str":
			switch {
			case c == '\\':
				i += 2
			case escapes():
			case c == '"':
				sw(i, true)
				stack = stack[:len(stack)-1]
				i++
			default:
				i++
			}
		default: // heredoc
			if i == 0 || src[i-1] == '\n' {
				line := src[i:]
				if j := strings.IndexByte(line, '\n'); j >= 0 {
					line = line[:j]
				}
				if strings.TrimSpace(line) == top.marker {
					stack = stack[:len(stack)-1]
					sw(i, true)
					i += len(line)
					continue
				}
			}
			if !escapes() {
				i++
			}
		}
	}
	return 0, nil, errors.New("an expression of main.tf does not end")
}

// local is the expression of one local and its chunks (offsets in expr).
type local struct {
	expr   string
	chunks []chunk
}

// moduleLocals reads every local of every locals block of main.tf.
func moduleLocals(src string) (map[string]local, error) {
	out := map[string]local{}
	for _, block := range reLocals.FindAllStringIndex(src, -1) {
		i := block[1]
		for {
			m := reLocalLine.FindStringSubmatchIndex(src[i:])
			if m == nil {
				return nil, fmt.Errorf("cannot read the locals block at offset %d", i)
			}
			if src[i+m[0]] == '}' {
				break
			}
			if m[2] < 0 {
				i += m[1]
				continue
			}
			name, at := src[i+m[2]:i+m[3]], i+m[1]
			end, chunks, err := scanExpr(src, at)
			if err != nil {
				return nil, err
			}
			if _, dup := out[name]; dup {
				return nil, fmt.Errorf("local %s is defined twice", name)
			}
			for k := range chunks {
				chunks[k].a -= at
				chunks[k].b -= at
			}
			out[name] = local{expr: src[at:end], chunks: chunks}
			i = end + 1
		}
	}
	return out, nil
}

// codeOf is the code of a local, its strings and heredocs left out.
func codeOf(l local) string {
	var parts []string
	for _, c := range l.chunks {
		if c.code {
			parts = append(parts, l.expr[c.a:c.b])
		}
	}
	return strings.Join(parts, " ")
}

// rewrite reads every resource type of types (and path.module) from the
// stand-ins, in the code of the expression only.
func rewrite(l local, types []string) string {
	var reType *regexp.Regexp
	if len(types) > 0 {
		quoted := make([]string, len(types))
		for k, t := range types {
			quoted[k] = regexp.QuoteMeta(t)
		}
		reType = regexp.MustCompile(`(^|[^\w.])(` + strings.Join(quoted, "|") + `)\.`)
	}
	var b strings.Builder
	for _, c := range l.chunks {
		text := l.expr[c.a:c.b]
		if c.code {
			if reType != nil {
				text = reType.ReplaceAllString(text, "${1}local.res.${2}.")
			}
			text = rePathModule.ReplaceAllString(text, "${1}local.module_dir")
		}
		b.WriteString(text)
	}
	return b.String()
}

// renderJob is one evaluation of locals of a provider's main.tf by OpenTofu.
type renderJob struct {
	provider string
	// variablesTF is the variables.tf of the evaluation; nil is the
	// provider's own.
	variablesTF []byte
	variables   map[string]any
	res         map[string]any
	standins    map[string]any
	roots       []string
}

// needed is every local the roots read, a stand-in ending the walk.
func (j renderJob) needed(src string) ([]string, map[string]local, error) {
	locals, err := moduleLocals(src)
	if err != nil {
		return nil, nil, err
	}
	need := map[string]bool{}
	todo := append([]string(nil), j.roots...)
	for len(todo) > 0 {
		name := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if _, standin := j.standins[name]; need[name] || standin {
			continue
		}
		l, ok := locals[name]
		if !ok {
			return nil, nil, fmt.Errorf("main.tf of %s has no local %s", j.provider, name)
		}
		code := codeOf(l)
		if reDataRef.MatchString(code) {
			return nil, nil, fmt.Errorf("local %s reads a data source; give it a stand-in", name)
		}
		need[name] = true
		for _, m := range reLocalRef.FindAllStringSubmatch(code, -1) {
			todo = append(todo, m[1])
		}
	}
	return sortedKeys(need), locals, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// jsonText is v as compact JSON, <, > and & written as they are.
func jsonText(v any) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// mainTF is the module OpenTofu evaluates: the needed locals, rewritten.
func (j renderJob) mainTF(moduleDir string, names []string, locals map[string]local) (string, error) {
	dir, err := jsonText(moduleDir)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Generated by tools/guards/cmd/first-boot-size from %s/%s/main.tf.\nlocals {\n", providersDir, j.provider)
	b.WriteString("  res        = jsondecode(file(\"${path.module}/res.json\")).res\n")
	fmt.Fprintf(&b, "  module_dir = %s\n", dir)
	for _, name := range sortedKeys(j.standins) {
		fmt.Fprintf(&b, "  %s = jsondecode(file(\"${path.module}/res.json\")).standins.%s\n", name, name)
	}
	types := sortedKeys(j.res)
	for _, name := range names {
		fmt.Fprintf(&b, "  %s = %s\n", name, rewrite(locals[name], types))
	}
	b.WriteString("}\n")
	for _, root := range j.roots {
		fmt.Fprintf(&b, "output %q {\n  value     = local.%s\n  sensitive = true\n}\n", root, root)
	}
	return b.String(), nil
}

// run evaluates the roots and returns each as JSON.
func (j renderJob) run(root string, tofu tofuRunner) (map[string]json.RawMessage, error) {
	pdir, err := filepath.Abs(filepath.Join(root, providersDir, j.provider))
	if err != nil {
		return nil, err
	}
	src, err := os.ReadFile(filepath.Clean(filepath.Join(pdir, "main.tf")))
	if err != nil {
		return nil, err
	}
	names, locals, err := j.needed(string(src))
	if err != nil {
		return nil, err
	}
	main, err := j.mainTF(pdir, names, locals)
	if err != nil {
		return nil, err
	}
	vars := j.variablesTF
	if vars == nil {
		if vars, err = os.ReadFile(filepath.Clean(filepath.Join(pdir, "variables.tf"))); err != nil {
			return nil, err
		}
	}
	tfvars, err := jsonText(j.variables)
	if err != nil {
		return nil, err
	}
	res, err := jsonText(map[string]any{"res": j.res, "standins": j.standins})
	if err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp("", "first-boot-size-"+j.provider+".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	for name, body := range map[string][]byte{"main.tf": []byte(main), "variables.tf": vars, "terraform.tfvars.json": []byte(tfvars), "res.json": []byte(res)} {
		if err := os.WriteFile(filepath.Join(work, name), body, 0o600); err != nil {
			return nil, err
		}
	}
	for _, args := range [][]string{{"init", "-input=false", "-no-color"}, {"apply", "-auto-approve", "-input=false", "-no-color"}} {
		if _, err := tofu(work, args...); err != nil {
			return nil, fmt.Errorf("the %s worst-case render: %w", j.provider, err)
		}
	}
	out, err := tofu(work, "output", "-json")
	if err != nil {
		return nil, fmt.Errorf("the %s worst-case render: %w", j.provider, err)
	}
	var outputs map[string]struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(out, &outputs); err != nil {
		return nil, fmt.Errorf("the outputs of the %s worst-case render: %w", j.provider, err)
	}
	values := map[string]json.RawMessage{}
	for _, r := range j.roots {
		o, ok := outputs[r]
		if !ok {
			return nil, fmt.Errorf("the %s worst-case render has no output %s", j.provider, r)
		}
		values[r] = o.Value
	}
	return values, nil
}

// profileLimit is the user-data limit infra/providers/<p>/profile.yaml states.
func profileLimit(root, provider string) (int, error) {
	text, err := os.ReadFile(filepath.Clean(filepath.Join(root, providersDir, provider, "profile.yaml")))
	if err != nil {
		return 0, err
	}
	m := reLimit.FindSubmatch(text)
	if m == nil {
		return 0, fmt.Errorf("%s/%s/profile.yaml states no userDataLimitBytes", providersDir, provider)
	}
	var n int
	_, err = fmt.Sscanf(string(m[1]), "%d", &n)
	return n, err
}

func runWorstCase(args []string, out, errw io.Writer) int {
	return worstCaseWith(args, out, errw, execTofu)
}

// worstCaseWith renders the worst case of a pack written as data, writes each
// admitted surface to the folder and prints "<label> TAB <bytes> TAB <limit>"
// for it, as the size check does; a refused surface is measured and stated on
// the error output, and neither written nor printed.
func worstCaseWith(args []string, out, errw io.Writer, tofu tofuRunner) int {
	flags := flag.NewFlagSet("first-boot-size worst-case", flag.ContinueOnError)
	flags.SetOutput(errw)
	rootFlag := flags.String("root", "", "the repository root (default: the top of the Git tree of the working folder)")
	provider := flags.String("provider", "", "the pack whose worst case is "+providersDir+"/<pack>/"+worstCaseJSON)
	dir := flags.String("dir", "", "the folder the renders are written to")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	root, ok := repoRoot(*rootFlag, errw)
	if !ok {
		return 2
	}
	packs, err := dataPacks(root)
	if err != nil {
		say(errw, "first-boot-size: %v\n", err)
		return 2
	}
	if !slices.Contains(packs, *provider) || *dir == "" {
		say(errw, "first-boot-size: worst-case needs -dir and -provider, one of %s\n", strings.Join(packs, ", "))
		return 2
	}
	limit, err := profileLimit(root, *provider)
	if err != nil {
		say(errw, "first-boot-size: %v\n", err)
		return 2
	}
	text, err := os.ReadFile(filepath.Clean(filepath.Join(root, providersDir, *provider, worstCaseJSON)))
	if err != nil {
		say(errw, "first-boot-size: %v\n", err)
		return 2
	}
	wc, err := decodePack(text)
	if err != nil {
		say(errw, "first-boot-size: %s/%s/%s: %v\n", providersDir, *provider, worstCaseJSON, err)
		return 2
	}
	surfaces, err := renderPack(root, *provider, wc, tofu)
	if err != nil {
		say(errw, "first-boot-size: %v\n", err)
		return 2
	}
	if err := os.MkdirAll(*dir, 0o750); err != nil {
		say(errw, "first-boot-size: %v\n", err)
		return 2
	}
	for _, s := range surfaces {
		text := reStrip.ReplaceAllString(s.text, "")
		if s.refused != "" {
			say(errw, "first-boot-size: not admitted: %s %s measures %d bytes, limit %d: %s\n", *provider, s.label, len(text), limit, s.refused)
			continue
		}
		if err := os.WriteFile(filepath.Join(*dir, renderName(*provider, s.label)), []byte(text), 0o600); err != nil {
			say(errw, "first-boot-size: %v\n", err)
			return 2
		}
		say(out, "%s\t%d\t%d\n", s.label, len(text), limit)
	}
	return 0
}

// dataPacks is every pack of infra/providers whose worst case is the data
// file user_data_worst_case.json, by name.
func dataPacks(root string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, providersDir))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, providersDir, e.Name(), worstCaseJSON)); err == nil {
			out = append(out, e.Name())
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return out, nil
}

// packWorstCase is the file user_data_worst_case.json of a pack.
type packWorstCase struct {
	// About says what the file is, for its reader.
	About string `json:"about"`
	// FQDNLength is the longest Sovereign FQDN of the pack, and RegionCounts
	// the region counts rendered: today's and the most the product accepts.
	FQDNLength   int              `json:"fqdnLength"`
	RegionCounts []int            `json:"regionCounts"`
	Regions      []map[string]any `json:"regions"`
	// Prerenders are renders of other packs' locals the inputs read, each
	// bound to the name Var.
	Prerenders []prerender `json:"prerenders"`
	// Variables, Res and Standins are the inputs, the resources and the
	// stand-ins of the render, computed per region count.
	Variables map[string]any `json:"variables"`
	Res       map[string]any `json:"res"`
	Standins  map[string]any `json:"standins"`
	Surfaces  []packSurface  `json:"surfaces"`
	// Documents is the first-boot documents the pack keeps as objects
	// (documents.go); nil for a pack that keeps none.
	Documents *packDocuments `json:"documents"`
}

// prerender is a render of one local of a pack, with its own variables.tf
// (empty: the pack's own) and inputs.
type prerender struct {
	Var         string         `json:"var"`
	Pack        string         `json:"pack"`
	Local       string         `json:"local"`
	VariablesTF string         `json:"variablesTF"`
	Variables   map[string]any `json:"variables"`
}

// packSurface is a local of the pack's main.tf that is a map of user data:
// the first and the last region are measured, each at the key Key computes.
type packSurface struct {
	Local   string `json:"local"`
	Key     any    `json:"key"`
	Label   string `json:"label"`
	Refused string `json:"refused"`
	// With is inputs the surface is rendered with over the pack's own: the
	// surfaces with the same inputs share one render of their own.
	With map[string]any `json:"with"`
}

func decodePack(text []byte) (packWorstCase, error) {
	var wc packWorstCase
	dec := json.NewDecoder(bytes.NewReader(text))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	err := dec.Decode(&wc)
	return wc, err
}

// refusals is the reason each refused surface of a pack is refused, by its
// label.
type refusals map[string]string

// of is the reason a row of the label is refused, if it is: the label is the
// surface's, or starts with it and a comma.
func (r refusals) of(label string) (string, bool) {
	for _, l := range sortedKeys(r) {
		if label == l || strings.HasPrefix(label, l+", ") {
			return r[l], true
		}
	}
	return "", false
}

// packRefusals is the refusals the worst-case data of a pack states.
func packRefusals(text []byte) (refusals, error) {
	wc, err := decodePack(text)
	if err != nil {
		return nil, err
	}
	r := refusals{}
	for _, s := range wc.Surfaces {
		if s.Refused != "" {
			r[s.Label] = s.Refused
		}
	}
	return r, nil
}

const (
	alnum       = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	upperAlnum  = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	hexDigits   = "0123456789abcdef"
	lower       = "abcdefghijklmnopqrstuvwxyz"
	b64url      = alnum + "-_"
	orgNameFull = "Omani National Sovereign Cloud Services & Data Platforms Company (Closed Joint Stock) & Partners LLC"
)

// alphabets is the alphabets a $filler of the data names.
var alphabets = map[string]string{"alnum": alnum, "upperAlnum": upperAlnum, "hexDigits": hexDigits, "lower": lower, "b64url": b64url}

// filler is n characters of the alphabet drawn from SHA-256 of the name, with
// no bias: a byte at or above the largest multiple of the alphabet is skipped.
func filler(name string, n int, alphabet string) string {
	out := make([]byte, 0, n+32)
	for i := 0; len(out) < n; i++ {
		sum := sha256.Sum256([]byte(name + "/" + strconv.Itoa(i)))
		for _, b := range sum {
			if int(b) < 256-256%len(alphabet) {
				out = append(out, alphabet[int(b)%len(alphabet)])
			}
		}
	}
	return string(out[:n])
}

// label is a DNS label of n characters that starts with a letter.
func label(name string, n int) string {
	return filler(name, 1, lower) + filler(name+"+", n-1, lower+"0123456789")
}

func ipv4(name string) string {
	sum := sha256.Sum256([]byte(name))
	return fmt.Sprintf("%d.%d.%d.%d", 100+int(sum[0])%100, 100+int(sum[1])%100, 100+int(sum[2])%100, 100+int(sum[3])%100)
}

func fqdnOf(length int) string {
	return label("sovereign", length-len(".omani.works")) + ".omani.works"
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

var (
	parentFQDN     = label("parent", 45-len(".omantel.biz")) + ".omantel.biz"
	deploymentID   = filler("deployment-id", 16, hexDigits)
	catalystAPIURL = "https://console." + parentFQDN + "/sovereign"
	orgPools       = []string{"omani.homes", "omani.rest", "omani.trade"}
)

func orgName() string {
	s := orgNameFull
	if len(s) > 100 {
		s = s[:100]
	}
	return s + strings.Repeat("x", 100-len(s))
}

func orgEmail() string {
	return filler("email-local", 64, lower) + "@" + label("email-a", 63) + "." + label("email-b", 63) + "." +
		label("email-c", 254-64-1-63-1-63-1-3) + ".om"
}

func handoverJWK() string {
	jwk, _ := jsonText(map[string]string{"alg": "RS256", "e": "AQAB", "kty": "RSA", "n": filler("jwk-n", 342, b64url), "use": "sig"})
	return jwk
}

func providerAPICIDRs() []string {
	var out []string
	for i := 0; i < 4; i++ {
		ip := ipv4("cidr" + strconv.Itoa(i))
		out = append(out, ip[:strings.LastIndexByte(ip, '.')]+".0/24")
	}
	return out
}

// parentDomainsYAML is the parent domains of a Sovereign of the FQDN: the
// FQDN and every Organization pool.
func parentDomainsYAML(fqdn string) string {
	domains := []string{fmt.Sprintf(`{name: "%s", role: "primary"}`, fqdn)}
	for _, d := range orgPools {
		domains = append(domains, fmt.Sprintf(`{name: "%s", role: "org-pool"}`, d))
	}
	return "[" + strings.Join(domains, ", ") + "]"
}

// variablesDoc is the upstream variables of contract C5: every default of the
// schema, each value the worst case sets put at its longest.
func variablesDoc(root, fqdn string) (map[string]any, error) {
	text, err := os.ReadFile(filepath.Clean(filepath.Join(root, "docs", "contracts", "c5-upstream-variables.schema.json")))
	if err != nil {
		return nil, err
	}
	var schema struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	dec := json.NewDecoder(bytes.NewReader(text))
	dec.UseNumber()
	if err := dec.Decode(&schema); err != nil {
		return nil, fmt.Errorf("the schema of contract C5: %w", err)
	}
	doc := map[string]any{}
	for k, p := range schema.Properties {
		if v, ok := p["default"]; ok {
			doc[k] = v
		}
	}
	projects, err := jsonText(map[string]string{
		"docker.io": "proxy-dockerhub", "gcr.io": "proxy-gcr", "ghcr.io": "proxy-ghcr", "public.ecr.aws": "proxy-ecr",
		"quay.io": "proxy-quay", "registry-1.docker.io": "proxy-dockerhub", "registry.k8s.io": "proxy-k8s", "xpkg.upbound.io": "proxy-xpkg",
	})
	if err != nil {
		return nil, err
	}
	for k, v := range map[string]string{
		"REGISTRY_HOST":                "registry." + parentFQDN,
		"REGISTRY_SCHEME":              "https",
		"LOCAL_REGISTRY_HOST":          "registry." + fqdn,
		"ORIGIN_REGISTRY_HOST":         "registry." + parentFQDN,
		"REGISTRY_PATH_VULN_DB":        "proxy-vulndb/proxy-vulndb/aquasecurity/trivy-db",
		"REGISTRY_PROXY_PROJECTS_JSON": projects,
		"RELEASE_PUBLIC_KEY_B64": b64("-----BEGIN PUBLIC KEY-----\n" + filler("cosign", 64, alnum) + "\n" +
			filler("cosign2", 60, alnum) + "==\n-----END PUBLIC KEY-----\n"),
		"RELEASE_CHANNEL":              "candidate",
		"ORIGIN_PARENT_FQDN":           parentFQDN,
		"ORIGIN_PARENT_API_URL":        catalystAPIURL,
		"ORIGIN_PARENT_MODEL_URL":      "https://models." + parentFQDN,
		"ORIGIN_PARENT_MODEL_UPSTREAM": "true",
		"ORIGIN_PARENT_NOTIFY_URL":     "https://notification." + parentFQDN,
		"DNS_MODE":                     "delegated",
		"MAIL_MODE":                    "local",
		"K3S_VERSION":                  "v1.35.10+k3s1",
		"CLOUD_CREDENTIAL_MODE":        "supplied",
		"CLOUD_CREDENTIAL_SHARED":      "false",
		"CLOUD_CREDENTIAL_FINGERPRINT": filler("cloud-key-fingerprint", 64, hexDigits),
		"RINGS_DISABLED_JSON":          `["access","ai","commerce","observability","operations","security-scanning"]`,
		"SOVEREIGN_TIME_ZONE":          "America/Argentina/ComodRivadavia",
	} {
		doc[k] = v
	}
	return doc, nil
}

// sealHook stands in for the outputs of the pack's seal hook (contract C8):
// kind and volume_device as its seal/main.tf states them.
func sealHook(root, provider string, keys []string) (map[string]any, error) {
	src, err := os.ReadFile(filepath.Clean(filepath.Join(root, providersDir, provider, "seal", "main.tf")))
	if err != nil {
		return nil, err
	}
	hook := map[string]any{}
	for _, name := range []string{"kind", "volume_device"} {
		m := regexp.MustCompile(`output "` + name + `" \{ value = "([^"]*)" \}`).FindSubmatch(src)
		if m == nil {
			return nil, fmt.Errorf("%s/%s/seal/main.tf states no output %s", providersDir, provider, name)
		}
		hook[name] = string(m[1])
	}
	stanzas, files := map[string]any{}, map[string]any{}
	for _, k := range keys {
		id := filler("seal-id-"+k, 16, hexDigits)
		stanzas[k] = fmt.Sprintf("seal \"static\" {\n  current_key_id = %q\n  current_key    = \"file:///openbao/seal/openbao-seal-%s.key\"\n}\n", id, id)
		files[k] = []any{map[string]any{
			"path": "/var/lib/catalyst/seal/openbao-seal-" + id + ".key", "owner": "100:1000", "permissions": "0400",
			"content_b64": b64(filler("seal-"+k, 32, alnum)),
		}}
	}
	hook["stanza_by_region"] = stanzas
	hook["node_files_by_region"] = files
	return hook, nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// evalEnv is the values the worst-case data reads by $var.
type evalEnv map[string]any

// eval computes a value of the worst-case data: an object with one key that
// starts with $ is an operation, any other object or list is computed member
// by member, and any other value is itself.
func (env evalEnv) eval(v any) (any, error) {
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 1 {
			for k, arg := range t {
				if strings.HasPrefix(k, "$") {
					return env.op(k, arg)
				}
			}
		}
		return env.evalMap(t)
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			y, err := env.eval(x)
			if err != nil {
				return nil, err
			}
			out[i] = y
		}
		return out, nil
	}
	return v, nil
}

func (env evalEnv) evalMap(m map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(m))
	for k, x := range m {
		y, err := env.eval(x)
		if err != nil {
			return nil, err
		}
		out[k] = y
	}
	return out, nil
}

// text computes a value that is text or a number, as text.
func (env evalEnv) text(v any) (string, error) {
	y, err := env.eval(v)
	if err != nil {
		return "", err
	}
	switch t := y.(type) {
	case string:
		return t, nil
	case json.Number:
		return t.String(), nil
	}
	return "", fmt.Errorf("%v is not text", y)
}

// op is one operation of the worst-case data.
func (env evalEnv) op(name string, arg any) (any, error) {
	switch name {
	case "$var":
		key, _ := arg.(string)
		v, ok := env[key]
		if !ok {
			return nil, fmt.Errorf("$var %v names no value", arg)
		}
		return v, nil
	case "$perRegion":
		codes, ok := env["codes"].([]string)
		if !ok {
			return nil, errors.New("$perRegion is computed only for a region count")
		}
		out := map[string]any{}
		for _, code := range codes {
			sub := maps.Clone(env)
			sub["code"] = code
			v, err := sub.eval(arg)
			if err != nil {
				return nil, err
			}
			out[code] = v
		}
		return out, nil
	}
	list, ok := arg.([]any)
	if !ok {
		list = []any{arg}
	}
	args := make([]string, len(list))
	for i, a := range list {
		s, err := env.text(a)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		args[i] = s
	}
	switch {
	case name == "$cat":
		return strings.Join(args, ""), nil
	case name == "$ipv4" && len(args) == 1:
		return ipv4(args[0]), nil
	case name == "$replace" && len(args) == 3:
		return strings.ReplaceAll(args[0], args[1], args[2]), nil
	case name == "$trim" && len(args) == 2:
		return strings.Trim(args[0], args[1]), nil
	case name == "$filler" && len(args) == 3, name == "$truncate" && len(args) == 2:
		n, err := strconv.Atoi(args[1])
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%s: the length %q is not a count", name, args[1])
		}
		if name == "$truncate" {
			return truncate(args[0], n), nil
		}
		alphabet, ok := alphabets[args[2]]
		if !ok {
			return nil, fmt.Errorf("$filler: no alphabet %q (want one of %s)", args[2], strings.Join(sortedKeys(alphabets), ", "))
		}
		return filler(args[0], n, alphabet), nil
	}
	return nil, fmt.Errorf("%s with %d arguments is no operation of the worst-case data", name, len(args))
}

// renderPack is every surface of the pack's worst case: each surface of the
// first and the last region, at each region count.
func renderPack(root, pack string, wc packWorstCase, tofu tofuRunner) ([]surface, error) {
	fqdn := fqdnOf(wc.FQDNLength)
	doc, err := variablesDoc(root, fqdn)
	if err != nil {
		return nil, err
	}
	env := evalEnv{
		"fqdn": fqdn, "parentFQDN": parentFQDN, "deploymentID": deploymentID, "catalystAPIURL": catalystAPIURL,
		"orgName": orgName(), "orgEmail": orgEmail(), "handoverJWK": handoverJWK(), "providerAPICIDRs": providerAPICIDRs(),
		"parentDomainsYAML": parentDomainsYAML(fqdn), "variables": doc, "gitopsRepoURL": fmt.Sprint(doc["GITOPS_REPO_URL"]),
	}
	for _, p := range wc.Prerenders {
		job := renderJob{provider: p.Pack, roots: []string{p.Local}}
		if p.VariablesTF != "" {
			job.variablesTF = []byte(p.VariablesTF)
		}
		if job.variables, err = env.evalMap(p.Variables); err != nil {
			return nil, fmt.Errorf("the %s worst case: %w", pack, err)
		}
		values, err := job.run(root, tofu)
		if err != nil {
			return nil, err
		}
		var v any
		if err := json.Unmarshal(values[p.Local], &v); err != nil {
			return nil, fmt.Errorf("the %s render of %s: %w", p.Pack, p.Local, err)
		}
		env[p.Var] = v
	}
	// The surfaces with the same added inputs are one render: sets[i] is the
	// added inputs of render i, roots[i] its locals and of[j] the render of
	// surface j.
	var sets []string
	var roots [][]string
	of := make([]int, len(wc.Surfaces))
	for j, s := range wc.Surfaces {
		set, err := jsonText(s.With)
		if err != nil {
			return nil, fmt.Errorf("the %s worst case: %w", pack, err)
		}
		i := slices.Index(sets, set)
		if i < 0 {
			sets, roots, i = append(sets, set), append(roots, nil), len(sets)
		}
		if !slices.Contains(roots[i], s.Local) {
			roots[i] = append(roots[i], s.Local)
		}
		of[j] = i
	}
	var out []surface
	for k, n := range wc.RegionCounts {
		if n < 1 || n > len(wc.Regions) {
			return nil, fmt.Errorf("the %s worst case renders %d regions and states %d", pack, n, len(wc.Regions))
		}
		regions, codes := make([]any, n), make([]string, n)
		for i, r := range wc.Regions[:n] {
			code, ok := r["code"].(string)
			if !ok || code == "" {
				return nil, fmt.Errorf("region %d of the %s worst case has no code", i+1, pack)
			}
			regions[i], codes[i] = r, code
		}
		hook, err := sealHook(root, pack, codes)
		if err != nil {
			return nil, err
		}
		sub := maps.Clone(env)
		sub["regions"], sub["codes"], sub["seal"] = regions, codes, hook
		base := renderJob{provider: pack}
		if base.variables, err = sub.evalMap(wc.Variables); err == nil {
			if base.res, err = sub.evalMap(wc.Res); err == nil {
				base.standins, err = sub.evalMap(wc.Standins)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("the %s worst case: %w", pack, err)
		}
		rendered := make([]map[string]json.RawMessage, len(sets))
		for i := range sets {
			job := base
			job.roots = roots[i]
			job.variables = maps.Clone(base.variables)
			with, err := sub.evalMap(wc.Surfaces[slices.Index(of, i)].With)
			if err != nil {
				return nil, fmt.Errorf("the %s worst case: %w", pack, err)
			}
			maps.Copy(job.variables, with)
			if rendered[i], err = job.run(root, tofu); err != nil {
				return nil, err
			}
		}
		at := ""
		if k > 0 {
			at = fmt.Sprintf(", %d regions", n)
		}
		ends := []struct{ role, code string }{{"primary", codes[0]}, {"secondary", codes[n-1]}}
		for j, s := range wc.Surfaces {
			values := rendered[of[j]]
			var texts map[string]string
			if err := json.Unmarshal(values[s.Local], &texts); err != nil {
				return nil, fmt.Errorf("the %s render of %s: %w", pack, s.Local, err)
			}
			for _, e := range ends {
				at1 := maps.Clone(sub)
				at1["code"] = e.code
				key, err := at1.text(s.Key)
				if err != nil {
					return nil, fmt.Errorf("the %s worst case: %w", pack, err)
				}
				text, ok := texts[key]
				if !ok {
					return nil, fmt.Errorf("the %s render of %s has no key %s", pack, s.Local, key)
				}
				out = append(out, surface{label: fmt.Sprintf("%s, %s region%s (worst case)", s.Label, e.role, at), text: text, refused: s.Refused})
			}
		}
	}
	return out, nil
}

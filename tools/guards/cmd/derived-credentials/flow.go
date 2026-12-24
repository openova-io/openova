package main

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/template/parse"
)

// source is one template file of a chart.
type source struct {
	path, chart, body string
	root              *value // the root context of the chart: $
	main              *parse.ListNode
	defs              []*define
	bad               bool // it does not parse
}

// define is one named template, or one file (a file can be included by its path).
type define struct {
	name    string
	src     *source
	list    *parse.ListNode
	file    bool
	hasSum  bool // it holds a sum, or includes a template that does
	called  bool
	running []*frame
}

// site is one sum of a template expression.
type site struct {
	src  *source
	line int // from 1
}

type memoKey struct {
	d   *define
	dot *value
}

// engine follows every sum of the templates to the places it is printed at.
type engine struct {
	sources []*source
	defs    map[string][]*define
	uses    func(chart string) map[string]bool // the charts it depends on
	sites   []site
	index   map[site]int
	memo    map[memoKey]*value
}

var sumNames = map[string]bool{"sha256sum": true, "sha1sum": true, "sha512sum": true}

func hasSum(s string) bool { return strings.Contains(s, "sha256sum") }

// load parses the files (path to text) of the charts; chartOf gives the chart
// of a path, uses the charts a chart depends on.
func load(files map[string]string, chartOf func(string) string, uses func(string) map[string]bool) *engine {
	e := &engine{uses: uses, defs: map[string][]*define{}, index: map[site]int{}, memo: map[memoKey]*value{}}
	roots := map[string]*value{}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		s := &source{path: p, chart: chartOf(p), body: strings.ReplaceAll(files[p], string(mark), " ")}
		if roots[s.chart] == nil {
			roots[s.chart] = newValue()
		}
		s.root = roots[s.chart]
		e.sources = append(e.sources, s)
		t := parse.New(p)
		t.Mode = parse.SkipFuncCheck
		set := map[string]*parse.Tree{}
		if _, err := t.Parse(s.body, "", "", set); err != nil {
			s.bad = true
			continue
		}
		s.main = t.Root
		s.defs = append(s.defs, &define{name: p, src: s, list: t.Root, file: true, hasSum: hasSum(t.Root.String())})
		names := make([]string, 0, len(set))
		for n := range set {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			if n == p || set[n].Root == nil {
				continue
			}
			d := &define{name: n, src: s, list: set[n].Root, hasSum: hasSum(set[n].Root.String())}
			s.defs = append(s.defs, d)
			e.defs[n] = append(e.defs[n], d)
		}
	}
	e.spread()
	return e
}

var includeName = regexp.MustCompile(`\b(?:include|template)\s+(?:"([^"]+)")?`)

// spread marks every template that includes a template with a sum; one with a
// name built at run time counts as such.
func (e *engine) spread() {
	calls := map[*define][]string{}
	for _, s := range e.sources {
		for _, d := range s.defs {
			for _, m := range includeName.FindAllStringSubmatch(d.list.String(), -1) {
				calls[d] = append(calls[d], m[1])
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for d, names := range calls {
			for _, n := range names {
				reaches := n == ""
				for _, t := range e.defs[n] {
					reaches = reaches || t.hasSum
				}
				if reaches && !d.hasSum {
					d.hasSum, changed = true, true
				}
			}
		}
	}
}

// output is one printed value and the path it is printed at.
type output struct {
	loose bool // printed by a named template no file includes
	src   *source
	path  string
	v     *value
}

// outputs runs every file, then every named template no file reaches: what
// such a template prints goes to a place the tree does not show.
func (e *engine) outputs() []output {
	var out []output
	for _, s := range e.sources {
		if s.main == nil {
			continue
		}
		f := e.frame(s, s.root)
		f.list(s.main, s.root)
		out = append(out, f.outputs()...)
	}
	for _, s := range e.sources {
		for _, d := range s.defs {
			if !d.called && !d.file {
				out = append(out, output{true, s, "", e.run(d, s.root)})
			}
		}
	}
	return out
}

func (e *engine) sum(src *source, pos parse.Pos) *value {
	at := site{src, 1 + strings.Count(src.body[:pos], "\n")}
	n, ok := e.index[at]
	if !ok {
		n = len(e.sites)
		e.index[at] = n
		e.sites = append(e.sites, at)
	}
	v := newValue()
	v.add(item{n, ""})
	return v
}

// lookup returns the named templates an include of src can mean: those of its
// own chart, or of any other chart (a library).
func (e *engine) lookup(src *source, name *value, kind nameKind) []*define {
	var own, other []*define
	pick := func(d *define) {
		if d.src.chart == src.chart {
			own = append(own, d)
		} else {
			other = append(other, d)
		}
	}
	if name.isLit {
		for _, d := range e.defs[name.lit] {
			pick(d)
		}
	} else { // a name built at run time: any template of the chart and of its libraries
		var all []*define
		libraries := e.uses(src.chart)
		for _, s := range e.sources {
			for _, d := range s.defs {
				if d.hasSum && kind.fits(d) && (s.chart == src.chart || libraries[s.chart] && !d.file) {
					all = append(all, d)
				}
			}
		}
		return all
	}
	if len(own) > 0 {
		return own
	}
	return other
}

// nameKind says what a name built at run time can be: a named template, a file
// of the chart, or (zero) either.
type nameKind int

const (
	aTemplate nameKind = iota + 1
	aFile
)

func (k nameKind) fits(d *define) bool { return k == 0 || (k == aFile) == d.file }

var builtTemplateName = regexp.MustCompile(`^\(?printf "[A-Za-z][^"%/]*%`)

// kindOf reads the expression of a name: .Template.BasePath starts the path of
// a file, a format that starts with a word and has no slash is a template name.
func kindOf(n parse.Node) nameKind {
	switch s := n.String(); {
	case strings.Contains(s, ".Template.BasePath"):
		return aFile
	case builtTemplateName.MatchString(s):
		return aTemplate
	}
	return 0
}

func (e *engine) include(src *source, name, dot *value, kind nameKind) *value {
	defs := e.lookup(src, name, kind)
	if len(defs) == 0 || !name.isLit {
		defs = defs[:len(defs):len(defs)]
		out := []*value{scalar(dot)} // a template the tree does not hold
		for _, d := range defs {
			out = append(out, e.run(d, dot))
		}
		return alias(out...)
	}
	out := make([]*value, 0, len(defs))
	for _, d := range defs {
		out = append(out, e.run(d, dot))
	}
	return alias(out...)
}

func (e *engine) run(d *define, dot *value) *value {
	d.called = true
	key := memoKey{d, dot}
	if r := e.memo[key]; r != nil {
		return r
	}
	if n := len(d.running); n >= 2 { // recursion: what this call gets, the outer one gets too
		dot.into(d.running[n-1].dot, "")
		return d.running[n-1].result
	}
	f := e.frame(d.src, dot)
	e.memo[key] = f.result
	d.running = append(d.running, f)
	f.list(d.list, dot)
	d.running = d.running[:len(d.running)-1]
	for _, o := range f.outputs() {
		o.v.into(f.result, o.path)
	}
	return f.result
}

// frame is one run of a file or of a named template.
type frame struct {
	e      *engine
	src    *source
	dot    *value
	result *value
	vars   []variable
	out    strings.Builder // the text, with a mark for each printed value
	vals   []*value
}

type variable struct {
	name string
	v    *value
}

func (e *engine) frame(src *source, dot *value) *frame {
	return &frame{e: e, src: src, dot: dot, result: newValue(), vars: []variable{{"$", dot}}}
}

func (f *frame) outputs() []output {
	at := places(f.out.String())
	out := make([]output, len(f.vals))
	for i, v := range f.vals {
		p := ""
		if i < len(at) {
			p = at[i]
		}
		out[i] = output{false, f.src, p, v}
	}
	return out
}

func (f *frame) list(l *parse.ListNode, dot *value) {
	if l == nil {
		return
	}
	depth := len(f.vars)
	defer func() { f.vars = f.vars[:depth] }()
	for _, n := range l.Nodes {
		f.node(n, dot)
	}
}

func (f *frame) node(n parse.Node, dot *value) {
	depth := len(f.vars)
	switch n := n.(type) {
	case *parse.TextNode:
		f.out.Write(n.Text)
	case *parse.ActionNode:
		if v := f.pipe(n.Pipe, dot); len(n.Pipe.Decl) == 0 {
			f.lead(n.Pipe)
			f.print(v, n.Pipe)
		}
		return // its variables stay
	case *parse.TemplateNode:
		arg := newValue()
		if n.Pipe != nil {
			arg = f.pipe(n.Pipe, dot)
		}
		f.print(f.e.include(f.src, literal(n.Name), arg, aTemplate), nil)
	case *parse.IfNode:
		f.pipe(n.Pipe, dot)
		f.list(n.List, dot)
		f.list(n.ElseList, dot)
	case *parse.WithNode:
		f.list(n.List, f.pipe(n.Pipe, dot))
		f.list(n.ElseList, dot)
	case *parse.RangeNode:
		over := f.commands(n.Pipe, dot)
		each := over.element()
		for i, d := range n.Pipe.Decl {
			v := each
			if i == 0 && len(n.Pipe.Decl) == 2 {
				v = over.keys()
			}
			f.declare(d.Ident[0], v, n.Pipe.IsAssign)
		}
		f.list(n.List, each)
		f.list(n.ElseList, dot)
	}
	f.vars = f.vars[:depth]
}

// print writes the mark of v where the action stands, moved by nindent or indent.
func (f *frame) print(v *value, p *parse.PipeNode) {
	if p != nil {
		args := p.Cmds[len(p.Cmds)-1].Args
		if id, ok := args[0].(*parse.IdentifierNode); ok && len(args) > 1 && (id.Ident == "nindent" || id.Ident == "indent") {
			if id.Ident == "nindent" {
				f.out.WriteByte('\n')
			}
			if n, ok := args[1].(*parse.NumberNode); ok && n.IsInt && n.Int64 >= 0 && n.Int64 < 200 {
				f.out.WriteString(strings.Repeat(" ", int(n.Int64)))
			}
		}
	}
	f.out.WriteByte(mark)
	f.vals = append(f.vals, v)
}

// lead starts a new line before an include whose text starts with one: the
// objects it prints do not belong to the key the include is glued to.
func (f *frame) lead(p *parse.PipeNode) {
	if len(p.Cmds) != 1 || len(p.Cmds[0].Args) != 3 || p.Cmds[0].Args[0].String() != "include" {
		return
	}
	if name, ok := p.Cmds[0].Args[1].(*parse.StringNode); ok {
		for _, d := range f.e.lookup(f.src, literal(name.Text), aTemplate) {
			if newline, _ := startsLine(d.list); newline {
				f.out.WriteByte('\n')
				return
			}
		}
	}
}

// startsLine says whether the first output of l is a new line; known is false
// when l prints nothing.
func startsLine(l *parse.ListNode) (newline, known bool) {
	if l == nil {
		return false, false
	}
	for _, n := range l.Nodes {
		switch n := n.(type) {
		case *parse.TextNode:
			return strings.HasPrefix(string(n.Text), "\n"), true
		case *parse.ActionNode:
			if len(n.Pipe.Decl) > 0 {
				continue
			}
			return false, true
		case *parse.IfNode:
			newline, known = startsLine(n.List)
		case *parse.WithNode:
			newline, known = startsLine(n.List)
		case *parse.RangeNode:
			newline, known = startsLine(n.List)
		default:
			continue
		}
		if known {
			return newline, true
		}
	}
	return false, false
}

func (f *frame) declare(name string, v *value, assign bool) {
	if assign {
		cur := f.variable(name)
		cur.hold(v, "")
		cur.lit, cur.isLit = "", false
		return
	}
	f.vars = append(f.vars, variable{name, alias(v)})
}

func (f *frame) variable(name string) *value {
	for i := len(f.vars) - 1; i >= 0; i-- {
		if f.vars[i].name == name {
			return f.vars[i].v
		}
	}
	return newValue()
}

func (f *frame) pipe(p *parse.PipeNode, dot *value) *value {
	v := f.commands(p, dot)
	for _, d := range p.Decl {
		f.declare(d.Ident[0], v, p.IsAssign)
	}
	return v
}

func (f *frame) commands(p *parse.PipeNode, dot *value) *value {
	var v *value
	for _, c := range p.Cmds {
		v = f.command(c, dot, v)
	}
	if v == nil {
		return newValue()
	}
	return v
}

func (f *frame) command(c *parse.CommandNode, dot, piped *value) *value {
	args := make([]*value, 0, len(c.Args))
	for _, a := range c.Args[1:] {
		args = append(args, f.operand(a, dot))
	}
	if piped != nil {
		args = append(args, piped)
	}
	if id, ok := c.Args[0].(*parse.IdentifierNode); ok {
		kind := nameKind(0)
		if len(c.Args) > 1 {
			kind = kindOf(c.Args[1])
		}
		return f.call(id, args, kind)
	}
	v := f.operand(c.Args[0], dot)
	if len(args) > 0 { // a method, for example .Files.Get
		return alias(append(args, v)...)
	}
	return v
}

func (f *frame) operand(n parse.Node, dot *value) *value {
	switch n := n.(type) {
	case *parse.DotNode:
		return dot
	case *parse.FieldNode:
		return fieldsOf(dot, n.Ident)
	case *parse.VariableNode:
		return fieldsOf(f.variable(n.Ident[0]), n.Ident[1:])
	case *parse.ChainNode:
		return fieldsOf(f.operand(n.Node, dot), n.Field)
	case *parse.PipeNode:
		return f.pipe(n, dot)
	case *parse.StringNode:
		return literal(n.Text)
	case *parse.NumberNode:
		return literal(n.Text)
	case *parse.IdentifierNode:
		return f.call(n, nil, 0)
	}
	return newValue()
}

func fieldsOf(v *value, names []string) *value {
	for _, n := range names {
		v = v.field(n)
	}
	return v
}

// at is v[key] for a key given as a value.
func at(v, key *value) *value {
	if !key.isLit {
		return alias(v.field(anyKey), v.element())
	}
	if _, err := strconv.Atoi(key.lit); err == nil {
		return v.element()
	}
	return v.field(key.lit)
}

func keyOf(k *value) string {
	if k.isLit {
		return k.lit
	}
	return anyKey
}

// What a function does with a sum in its arguments. A function in none of the
// lists hands every argument on, which is the side that reports.
var (
	noResult = set("eq ne lt le gt ge not hasKey has contains hasPrefix hasSuffix kindIs kindOf typeOf typeIs len regexMatch empty semverCompare fail lookup")
	oneText  = set("printf print println quote squote join cat b64enc b64dec b32enc toString html js urlquery regexReplaceAll regexReplaceAllLiteral regexFind htpasswd bcrypt derivePassword")
	readText = set("fromJson fromYaml fromJsonArray fromYamlArray mustFromJson")
)

func set(words string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(words) {
		m[w] = true
	}
	return m
}

// call runs a function; kind is what the name given to an include can be.
func (f *frame) call(id *parse.IdentifierNode, args []*value, kind nameKind) *value {
	name, n := id.Ident, len(args)
	switch {
	case sumNames[name]:
		return f.e.sum(f.src, id.Pos)
	case noResult[name]:
		return newValue()
	case oneText[name]:
		return scalar(args...)
	case readText[name] && n > 0:
		return parsed(args[n-1])
	}
	switch name {
	case "include":
		if n == 2 {
			return f.e.include(f.src, args[0], args[1], kind)
		}
	case "tpl":
		if n == 2 {
			return alias(args[0], scalar(args[1]))
		}
	case "dict":
		d := newValue()
		for i := 0; i < n; i += 2 {
			scalar(args[i]).into(d, keyPart)
			if i+1 < n {
				d.hold(args[i+1], keyOf(args[i]))
			}
		}
		return d
	case "set":
		if n == 3 {
			args[0].put(args[2], keyOf(args[1]))
			args[0].put(scalar(args[1]), keyPart)
			return args[0]
		}
	case "unset", "pick", "omit":
		if n > 0 {
			return args[0]
		}
	case "list", "tuple":
		return listOf(args...)
	case "append", "prepend", "mustAppend", "mustPrepend":
		if n == 2 {
			r := alias(args[0])
			r.hold(args[1], eachKey)
			return r
		}
	case "merge", "mergeOverwrite", "mustMerge", "mustMergeOverwrite":
		if n > 0 {
			for _, a := range args[1:] {
				args[0].put(a, "")
			}
			return args[0]
		}
	case "ternary":
		if n == 3 {
			return alias(args[:2]...)
		}
	case "first", "last", "mustFirst", "mustLast":
		if n == 1 {
			return args[0].element()
		}
	case "index":
		if n > 0 {
			v := args[0]
			for _, k := range args[1:] {
				v = at(v, k)
			}
			return v
		}
	case "get":
		if n == 2 {
			return at(args[0], args[1])
		}
	case "dig":
		if n > 2 {
			v := args[n-1]
			for _, k := range args[:n-2] {
				v = at(v, k)
			}
			return alias(v, args[n-2])
		}
	case "pluck":
		if n > 1 {
			r := newValue()
			for _, d := range args[1:] {
				r.hold(at(d, args[0]), eachKey)
			}
			return r
		}
	case "values":
		if n > 0 {
			return listOf(alias(args...).element())
		}
	case "keys":
		if n > 0 {
			return listOf(alias(args...).keys())
		}
	case "split", "splitList", "splitn":
		if n == 2 && args[0].isLit && strings.TrimSpace(args[0].lit) == "---" { // the documents of a text keep their keys
			return listOf(args[1])
		}
		return listOf(scalar(args...))
	}
	return alias(args...)
}

// verdict is what a destination says about the sum that reaches it.
type verdict int

const (
	harmless  verdict = iota // a name, a label, an annotation
	undecided                // a place that does not say what it is
	secret                   // a place a credential is read from
)

var (
	nameKeys = set("name generatename claimname secretname existingsecret secretproviderclass classname storageclassname volumename serviceaccountname namespace")
	runKeys  = set("args command " + text)
	dataKeys = set("data stringdata binarydata")

	credentialWord = regexp.MustCompile(`(?i)secret|password|token|seed|salt`)
	credentialEnd  = regexp.MustCompile(`(?i)(secret|password|token|seed|salt)$`)
	objectText     = regexp.MustCompile(`(?m)^\s*(-\s+)?(kind|apiVersion):|\{\{-?\s*(include|template)\b`)
)

// judgePath says what a value printed under path is.
func judgePath(path string) verdict {
	var keys []string
	for _, k := range strings.Split(strings.ToLower(path), sep) {
		if k != "" && k != anyKey && k != eachKey {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return undecided
	}
	last := keys[len(keys)-1]
	for _, k := range keys {
		if dataKeys[k] {
			return secret
		}
	}
	if last == remark || strings.HasPrefix(last, "checksum/") {
		return harmless
	}
	for _, k := range keys {
		// A controller reads such an annotation as a credential or as configuration.
		if strings.HasSuffix(k, "annotations") && (last == text || credentialEnd.MatchString(last)) {
			return secret
		}
		// A printed key may end in a credential word.
		if strings.HasSuffix(k, "annotations") && strings.HasSuffix(path, anyKey) {
			return undecided
		}
		if strings.HasSuffix(k, "annotations") || strings.HasSuffix(k, "labels") || k == "selector" {
			return harmless
		}
	}
	for i, k := range keys {
		if runKeys[k] || i > 0 && k == "values" && keys[i-1] == "spec" {
			return secret
		}
	}
	if nameKeys[last] {
		// A printed key above the name may be stringData.
		if strings.Contains(path, anyKey) {
			return undecided
		}
		return harmless
	}
	if credentialWord.MatchString(last) {
		return secret
	}
	return undecided
}

// shown writes a path for a person.
func shown(path string) string {
	if path == "" {
		return "a place without a key"
	}
	return strings.ReplaceAll(path, sep, "/")
}

// finding is one line with a sum that is, or may be, a credential.
type finding struct {
	line int
	text string
	why  string
}

var templateComment = regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`)

// scan returns the findings of each file.
func scan(files map[string]string, chartOf func(string) string, uses func(string) map[string]bool) map[string][]finding {
	e := load(files, chartOf, uses)
	why := map[site]string{}
	add := func(at site, reason string) {
		if old, ok := why[at]; !ok || reason < old {
			why[at] = reason
		}
	}
	lines := map[*source][]string{}
	for _, s := range e.sources {
		if hasSum(s.body) {
			lines[s] = strings.Split(templateComment.ReplaceAllStringFunc(s.body, func(c string) string {
				return strings.Repeat("\n", strings.Count(c, "\n"))
			}), "\n")
		}
	}
	near := func(at site) bool {
		if l := lines[at.src]; l != nil {
			return credentialWord.MatchString(strings.Join(l[max(0, at.line-5):at.line], "\n"))
		}
		return true
	}
	outs := e.outputs()
	inExpression := map[site]int{}
	for _, at := range e.sites {
		inExpression[at]++
	}
	for _, o := range outs {
		object := objectText.MatchString(o.src.body)
		for it := range o.v.items {
			at := e.sites[it.site]
			path := join(o.path, it.path)
			switch judgePath(path) {
			case secret:
				add(at, "reaches "+shown(path)+" in "+o.src.path)
			case undecided:
				if object || o.loose || o.src != at.src || near(at) {
					add(at, "may reach a credential: "+shown(path)+" in "+o.src.path)
				}
			}
		}
	}
	for _, s := range e.sources {
		for i, l := range lines[s] {
			at := site{s, i + 1}
			switch {
			case !hasSum(l):
			case s.bad:
				add(at, "the template does not parse, so its sums cannot be followed")
			case inExpression[at] == 0 && !strings.Contains(l, "checksum/") && near(at):
				add(at, "a sum in a script near a credential word; a script cannot be followed")
			}
		}
	}
	found := map[string][]finding{}
	for at, w := range why {
		l := strings.Split(at.src.body, "\n")[at.line-1]
		found[at.src.path] = append(found[at.src.path], finding{at.line, strings.TrimSpace(l), w})
	}
	for _, f := range found {
		sort.Slice(f, func(i, j int) bool { return f[i].line < f[j].line })
	}
	return found
}

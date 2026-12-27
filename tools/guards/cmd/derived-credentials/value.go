package main

import "strings"

// sep joins the parts of a path; it is in no key of a template.
const sep = "\x1f"

const (
	anyKey  = "<any>"     // somewhere inside, at a key the text does not show
	eachKey = "<each>"    // an element of a list, or a value of a map set through range
	keyPart = "<key>"     // the sum is the key itself, not its value
	text    = "<text>"    // the content of a block scalar: a file or a script
	remark  = "<comment>" // a YAML comment
	maxPath = 24          // the parts of the longest path followed
)

// item says that the sum of one site lies in a value, under path.
type item struct {
	site int
	path string
}

func join(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + sep + b
}

func cut(p string) (string, string) {
	head, rest, _ := strings.Cut(p, sep)
	return head, rest
}

type part struct {
	v    *value
	path string
}

// value is what a template expression can hold. Values form a graph: an item
// added to one flows on to every value made from it, whatever the order of the
// lines, so a variable or a field that is set later is followed too.
type value struct {
	items  map[item]bool
	next   []func(item)
	of     []part // the maps and lists this value is a part of: a set on it is a set there
	parts  []part // the values this map or list was made from
	fields map[string]*value
	lit    string
	isLit  bool
}

func newValue() *value { return &value{items: map[item]bool{}} }

func literal(s string) *value {
	v := newValue()
	v.lit, v.isLit = s, true
	return v
}

func (v *value) add(it item) {
	if strings.Count(it.path, sep) >= maxPath {
		it.path = anyKey
	}
	if v.items[it] {
		return
	}
	v.items[it] = true
	for i := 0; i < len(v.next); i++ {
		v.next[i](it)
	}
}

// each calls f for every item v has and will get.
func (v *value) each(f func(item)) {
	have := make([]item, 0, len(v.items))
	for it := range v.items {
		have = append(have, it)
	}
	v.next = append(v.next, f)
	for _, it := range have {
		f(it)
	}
}

// into lets every item of v flow into dst, under prefix.
func (v *value) into(dst *value, prefix string) {
	v.each(func(it item) { dst.add(item{it.site, join(prefix, it.path)}) })
}

// hold makes src a part of v, under key.
func (v *value) hold(src *value, key string) {
	src.into(v, key)
	v.parts = append(v.parts, part{src, key})
}

// put stores src under prefix in v, in every map v is a part of, and in the
// value that lies in v at that place.
func (v *value) put(src *value, prefix string) { v.putOnce(src, prefix, map[*value]bool{}) }

func (v *value) putOnce(src *value, prefix string, seen map[*value]bool) {
	if seen[v] {
		return
	}
	seen[v] = true
	src.into(v, prefix)
	for _, o := range v.of {
		o.v.putOnce(src, join(o.path, prefix), seen)
	}
	head, rest := cut(prefix)
	for _, p := range v.parts {
		switch {
		case p.path == "":
			p.v.putOnce(src, prefix, seen)
		case rest != "" && (p.path == head || head == eachKey || head == anyKey || p.path == anyKey):
			p.v.putOnce(src, rest, seen)
		}
	}
}

// field is v.<key>; anyKey selects every field.
func (v *value) field(key string) *value {
	if f := v.fields[key]; f != nil {
		return f
	}
	f := newValue()
	f.of = []part{{v, key}}
	if v.fields == nil {
		v.fields = map[string]*value{}
	}
	v.fields[key] = f
	v.each(func(it item) {
		head, rest := cut(it.path)
		switch {
		case head == anyKey:
			f.add(it)
			f.add(item{it.site, rest})
		case it.path == "" || head == keyPart:
		case head == key || head == eachKey || key == anyKey:
			f.add(item{it.site, rest})
		}
	})
	return f
}

// element is one element of the list, or one value of the map, v.
func (v *value) element() *value {
	e := newValue()
	e.of = []part{{v, eachKey}}
	v.field(anyKey).into(e, "")
	v.each(func(it item) {
		if it.path == "" {
			e.add(it)
		}
	})
	return e
}

// keys holds the keys of the map v.
func (v *value) keys() *value {
	k := newValue()
	v.each(func(it item) {
		if head, _ := cut(it.path); head == keyPart || head == anyKey {
			k.add(item{it.site, ""})
		}
	})
	return k
}

// scalar is one string made of all of args: what lay in a field lies in the string.
func scalar(args ...*value) *value {
	r := newValue()
	for _, a := range args {
		a.each(func(it item) { r.add(item{it.site, ""}) })
	}
	return r
}

// alias is one of args, or a map merged from them.
func alias(args ...*value) *value {
	r := newValue()
	for _, a := range args {
		r.hold(a, "")
	}
	if len(args) == 1 {
		r.lit, r.isLit = args[0].lit, args[0].isLit
	}
	return r
}

// listOf is a list with the elements args.
func listOf(args ...*value) *value {
	r := newValue()
	for _, a := range args {
		r.hold(a, eachKey)
	}
	return r
}

// parsed is the value read from a JSON or YAML string: a sum that lay in the
// string at no known key lies at a key the text does not show.
func parsed(v *value) *value {
	r := newValue()
	v.each(func(it item) {
		if it.path == "" {
			it.path = anyKey
		}
		r.add(it)
	})
	return r
}

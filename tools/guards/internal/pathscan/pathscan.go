// Package pathscan finds the repository paths that a script, a run: line or
// a Go source file names. It is the parser of cmd/trigger-reads (what a
// pull-request check reads) and of rule 3 of cmd/chart-suites (the files of
// another chart that a chart test reads), one parser so that the guard and the
// selection see the same reads.
//
// A path counts when it names a file or folder of the tree: as written from
// the repository root (two segments at least, or one written after a variable
// or as a folder to enter), or from a base folder (the folder of the file that
// holds it, a folder a run: line enters). The part after the last shell
// variable counts ("$REPO/core/x.go" names core/x.go); a word with a glob
// character (* ? [ ]) names nothing. Comment lines and echo/printf lines name
// paths, they do not read them.
package pathscan

import (
	"io/fs"
	"path"
	"regexp"
	"strings"
)

// Tree is the repository as files and folders.
type Tree struct {
	FS   fs.FS
	dirs map[string][]string
}

// NewTree is the tree of a file system whose root is the repository root.
func NewTree(fsys fs.FS) *Tree { return &Tree{FS: fsys, dirs: map[string][]string{}} }

// Stat says whether p is a file or folder of the tree, and whether a folder.
// The root itself and .git are not.
func (t *Tree) Stat(p string) (exists, dir bool) {
	if p == "" || p == "." || p == ".git" || strings.HasPrefix(p, ".git/") {
		return false, false
	}
	st, err := fs.Stat(t.FS, p)
	if err != nil {
		return false, false
	}
	return true, st.IsDir()
}

// Files lists the files under a folder (no .git, node_modules).
func (t *Tree) Files(dir string) []string {
	if got, ok := t.dirs[dir]; ok {
		return got
	}
	var out []string
	_ = fs.WalkDir(t.FS, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return fs.SkipDir
		}
		if !d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	t.dirs[dir] = out
	return out
}

// Resolve turns a written path into a path of the tree: from the root when
// it has two segments at least, else (or failing that) from each base folder.
// A path written with ./ or ../ is tried from the bases first.
func (t *Tree) Resolve(cand string, bases []string, wantDir bool) (string, bool) {
	try := func(p string) (string, bool) {
		p = path.Clean(p)
		if p == "." || p == ".." || strings.HasPrefix(p, "../") || p == "/" {
			return "", false
		}
		exists, dir := t.Stat(p)
		if !exists || (wantDir && !dir) {
			return "", false
		}
		return p, true
	}
	rel := strings.HasPrefix(cand, "./") || strings.HasPrefix(cand, "../")
	// One segment from the root ("platform") only when written after a
	// variable ("$REPO/platform") or as a folder to enter or run.
	fromRoot := func() (string, bool) {
		r := strings.TrimPrefix(cand, "./")
		lead := strings.HasPrefix(r, "/")
		r = strings.TrimLeft(r, "/")
		if !strings.Contains(path.Clean(r), "/") && !wantDir && !lead {
			return "", false
		}
		return try(r)
	}
	if !rel {
		if p, ok := fromRoot(); ok {
			return p, true
		}
	}
	for _, b := range bases {
		if b == "" || b == "." {
			continue
		}
		if p, ok := try(b + "/" + strings.TrimLeft(cand, "/")); ok {
			return p, true
		}
	}
	if rel {
		return fromRoot()
	}
	return "", false
}

// Read is one path a file names: the path of the tree, whether it is a
// folder, and the line (from 1) that names it.
type Read struct {
	Path string
	Dir  bool
	Line int
}

// Scan returns the paths one file names, resolved from the repository root or
// from the file's own folder, in the order of its lines: a path named twice is
// there twice, the file itself never. comment is the line comment of the
// file's language: "#" for a script, "//" for Go.
//
// A word that walks up from a variable ("$CHART_DIR/../blueprint.yaml") is
// resolved from the file's folder and, failing that, from the folder above
// it: the variable of a chart test holds its own folder (tests) or the chart
// folder, and a read written from the chart folder was not seen before.
func (t *Tree) Scan(file, src, comment string) []Read {
	bases := []string{path.Dir(file)}
	up := []string{path.Dir(file), path.Dir(path.Dir(file))}
	var out []Read
	for i, raw := range strings.Split(src, "\n") {
		text := strings.TrimSpace(raw)
		if SkipLine(text, comment) {
			continue
		}
		if comment == "#" {
			text = StripComment(text)
		} else {
			text = StripGoComment(text)
		}
		for _, cand := range Candidates(text) {
			from := bases
			if strings.HasPrefix(cand, "/../") {
				from = up
			}
			p, ok := t.Resolve(cand, from, false)
			if !ok || p == file {
				continue
			}
			_, dir := t.Stat(p)
			out = append(out, Read{Path: p, Dir: dir, Line: i + 1})
		}
	}
	return out
}

// SkipLine says whether a line names no read: blank, a comment, or an echo or
// printf line.
func SkipLine(text, comment string) bool {
	if text == "" || strings.HasPrefix(text, comment) {
		return true
	}
	for _, w := range []string{"echo", "printf"} {
		if text == w || strings.HasPrefix(text, w+" ") {
			return true
		}
	}
	return false
}

var wordSep = regexp.MustCompile("[\\s'\"`=(),;|&<>:]+")
var varRef = regexp.MustCompile(`\$\{?[A-Za-z_][A-Za-z0-9_]*\}?|\$\{\{[^}]*\}\}|[{}]`)

// Candidates are the words of a line that may be paths: a word with a glob
// character is skipped; of a word with variables only what follows the last
// one counts.
func Candidates(text string) []string {
	var out []string
	for _, w := range wordSep.Split(text, -1) {
		if w == "" || strings.ContainsAny(w, "*?[]") {
			continue
		}
		if loc := varRef.FindAllStringIndex(w, -1); len(loc) > 0 {
			w = w[loc[len(loc)-1][1]:]
			if !strings.HasPrefix(w, "/") {
				continue
			}
		}
		w = strings.TrimSuffix(strings.TrimRight(w, ","), "/...")
		w = strings.TrimRight(trimPunct(w), "/")
		if !strings.Contains(w, "/") || strings.Contains(w, "//") || walksUp(w) {
			continue
		}
		out = append(out, w)
	}
	return out
}

// trimPunct removes the sentence's commas and dots after a word, never the
// dots of a last segment . or .. ("$CHART_DIR/../../.." stays whole: trimmed,
// it lost a level and read the chart's own Blueprint folder).
func trimPunct(w string) string {
	for {
		t := strings.TrimRight(w, ",")
		if seg := t[strings.LastIndex(t, "/")+1:]; seg != "" && strings.Trim(seg, ".") == "" && len(seg) <= 2 {
			return t
		}
		if t = strings.TrimSuffix(t, "."); t == w {
			return t
		}
		w = t
	}
}

// walksUp reports whether every segment is . or ..: a walk up from the folder
// a variable holds ("$CHART_DIR/../../.."), which names no path of its own;
// the path the line reads follows it ("$(cd ... && pwd)/scripts/x.py").
func walksUp(w string) bool {
	for _, s := range strings.Split(strings.Trim(w, "/"), "/") {
		if s != "." && s != ".." {
			return false
		}
	}
	return true
}

// StripGoComment removes a // comment outside a Go string or rune.
func StripGoComment(s string) string {
	var quote byte
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case quote != 0:
			if c == '\\' && quote != '`' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '`' || c == '\'':
			quote = c
		case c == '/' && i+1 < len(s) && s[i+1] == '/':
			return s[:i]
		}
	}
	return s
}

// StripComment removes a YAML or shell comment: a # after a space, outside quotes.
func StripComment(s string) string {
	var quote byte
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '#' && i > 0 && s[i-1] == ' ':
			return strings.TrimRight(s[:i], " ")
		}
	}
	return s
}

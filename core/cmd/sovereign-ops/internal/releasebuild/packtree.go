package releasebuild

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// sharedDir is the folder of infra/providers whose files several packs read,
// and the folder of a packed module that holds its own copy of what it reads
// from outside itself.
const sharedDir = "_shared"

var (
	// moduleRead is a path below path.module in a string: its literal text, up
	// to the first further interpolation.
	moduleRead = regexp.MustCompile(`\$\{\s*path\.module\s*\}/((?:[^"$]|\$[^{"])*)(\$\{)?`)
	pathValue  = regexp.MustCompile(`\bpath\.(module|root|cwd)\b`)
	// bareRead is a file function on a literal path that names no folder of
	// the configuration.
	bareRead    = regexp.MustCompile(`\b(file\w*|templatefile)\(\s*"([^"$][^"]*)"`)
	childModule = regexp.MustCompile(`^\s*source\s*=\s*"(\.\.?(?:/[^"]*)?)"`)
)

// PackTree writes the provider pack in the folder src (infra/providers/<name>)
// to the new folder dst as a release carries it. OpenTofu fetches a module of a
// pack by its folder alone, so each such folder, the pack itself and each
// day2/<unit>, gets below its own _shared/ a copy of every file its
// configuration reads from outside it (infra/providers/_shared or, for a unit,
// its pack), and the copy of the configuration reads it there. A read that this
// cannot give the module, or cannot follow, is refused with its place.
func PackTree(src, dst string) error {
	if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
		return err
	}
	t := &packTree{src: src, dst: dst}
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch name := d.Name(); {
		case d.IsDir() && name == sharedDir:
			t.refuse(rel, "the source of a pack holds no %s, the release writes it", sharedDir)
			return filepath.SkipDir
		case d.IsDir() && (name == "tests" || name == ".terraform"):
			return filepath.SkipDir
		case d.IsDir():
		case strings.HasSuffix(name, ".tf.json"), strings.HasSuffix(name, ".tofu"), strings.HasSuffix(name, ".tofu.json"):
			t.refuse(rel, "a configuration of a pack is a .tf file, the reads of this one are not followed")
		case strings.HasSuffix(name, ".tf"):
			return t.configuration(rel)
		}
		return nil
	})
	return errors.Join(append([]error{err}, t.problems...)...)
}

// packTree is one run of PackTree.
type packTree struct {
	src, dst string
	problems []error
}

func (t *packTree) refuse(where, format string, args ...interface{}) {
	t.problems = append(t.problems, fmt.Errorf("infra/providers/%s/%s: %s", filepath.Base(t.src), where, fmt.Sprintf(format, args...)))
}

// unitOf is the folder of the pack that OpenTofu fetches for the module in the
// folder dir of the pack: day2/<unit>, else the pack.
func unitOf(dir string) string {
	if parts := strings.Split(dir, "/"); len(parts) > 1 && parts[0] == "day2" {
		return path.Join(parts[:2]...)
	}
	return "."
}

// within says whether the clean relative path p is dir or lies below it.
func within(p, dir string) bool {
	if dir == "." {
		return p != ".." && !strings.HasPrefix(p, "../")
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// configuration follows the reads of the file rel of the pack and writes the
// file with the reads of the packed module, if any differs.
func (t *packTree) configuration(rel string) error {
	raw, err := os.ReadFile(filepath.Join(t.src, rel)) // #nosec G304 -- a file of the extracted source tree
	if err != nil {
		return err
	}
	dir := path.Dir(rel)
	lines := strings.Split(string(raw), "\n")
	for i, line := range lines {
		if s := strings.TrimSpace(line); strings.HasPrefix(s, "#") || strings.HasPrefix(s, "//") {
			continue
		}
		where := fmt.Sprintf("%s:%d", rel, i+1)
		reads := moduleRead.FindAllStringSubmatchIndex(line, -1)
		if len(reads) != len(pathValue.FindAllString(line, -1)) {
			t.refuse(where, "a path that is not \"${path.module}/<file>\" cannot be followed")
			continue
		}
		if m := bareRead.FindStringSubmatch(line); m != nil {
			t.refuse(where, "reads %s, which is not below ${path.module}: the pack does not carry it", m[2])
		}
		if m := childModule.FindStringSubmatch(line); m != nil && !within(path.Join(dir, m[1]), unitOf(dir)) {
			t.refuse(where, "the module %s lies outside the folder OpenTofu fetches", m[1])
		}
		for n := len(reads) - 1; n >= 0; n-- { // from the end, so that the places before stay
			m := reads[n]
			to, err := t.read(dir, line[m[2]:m[3]], m[4] >= 0)
			if err != nil {
				t.refuse(where, "%v", err)
				continue
			}
			line = line[:m[2]] + to + line[m[3]:]
		}
		lines[i] = line
	}
	out := []byte(strings.Join(lines, "\n"))
	if bytes.Equal(out, raw) {
		return nil
	}
	return os.WriteFile(filepath.Join(t.dst, rel), out, 0o600) // #nosec G703 -- a file of the build's own copy
}

// read returns the path at which the packed module in the folder dir reads
// what its source reads at p; more says that an interpolation follows p.
func (t *packTree) read(dir, p string, more bool) (string, error) {
	fixed := p
	if more { // the folder the interpolated name lies in
		fixed = p[:strings.LastIndex(p, "/")+1]
	}
	unit, target := unitOf(dir), path.Join(dir, fixed)
	info, err := os.Stat(filepath.Join(t.src, target))
	if err != nil {
		return "", fmt.Errorf("reads %s, which the source tree does not hold", p)
	}
	if within(target, unit) {
		return p, nil
	}
	if more || !info.Mode().IsRegular() {
		return "", fmt.Errorf("reads %s outside the folder OpenTofu fetches, and only a file with a fixed name is copied into it", p)
	}
	name := path.Base(target)
	if s := "../" + sharedDir + "/"; strings.HasPrefix(target, s) {
		name = strings.TrimPrefix(target, s)
	} else if !within(target, ".") {
		return "", fmt.Errorf("reads %s, outside the pack and infra/providers/%s: the pack does not carry it", p, sharedDir)
	}
	body, err := os.ReadFile(filepath.Join(t.src, target)) // #nosec G304 -- a file of the extracted source tree
	if err != nil {
		return "", err
	}
	own := path.Join(unit, sharedDir, name)
	file := filepath.Join(t.dst, own)
	there, err := os.ReadFile(file) // #nosec G304 -- the build's own copy
	if err == nil && !bytes.Equal(there, body) {
		return "", fmt.Errorf("reads %s, and the module already reads another file of the name %s", p, name)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		return "", err
	}
	if err := os.WriteFile(file, body, 0o600); err != nil {
		return "", err
	}
	to, err := filepath.Rel(filepath.FromSlash(dir), filepath.FromSlash(own))
	return filepath.ToSlash(to), err
}

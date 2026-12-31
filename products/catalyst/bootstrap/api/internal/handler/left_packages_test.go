package handler

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	leftPackagesFile = "left-packages.txt"
	internalImport   = "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/"
)

// leftPackages reads the list of the packages that hold code which left this
// folder, from the folder internal.
func leftPackages(internal string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(internal, "handler", leftPackagesFile))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s names no package", leftPackagesFile)
	}
	return out, nil
}

// sourceFiles returns the Go files under dir that are not tests, sub-folders
// included.
func sourceFiles(dir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			out = append(out, path)
		}
		return err
	})
	return out, err
}

// requestHandlingFiles returns the files a check of the request handling code
// reads: this folder's and those of every package that left it. A package
// without a file is an error: a check never passes on nothing.
func requestHandlingFiles(internal string) ([]string, error) {
	left, err := leftPackages(internal)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, pkg := range append([]string{"handler"}, left...) {
		files, err := sourceFiles(filepath.Join(internal, pkg))
		if err != nil {
			return nil, err
		}
		if len(files) == 0 {
			return nil, fmt.Errorf("%s: no Go file to read", pkg)
		}
		out = append(out, files...)
	}
	return out, nil
}

// importsOf returns the packages under internal/ that a file imports.
func importsOf(t *testing.T, file string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			t.Fatal(err)
		}
		if pkg, ok := strings.CutPrefix(path, internalImport); ok {
			out = append(out, pkg)
		}
	}
	return out
}

// Code that leaves this folder takes its answers from httpanswer and the
// clusters it may read from clusterscope. So the two, and each package that
// imports one of them, hold code that left and have to be on the list. A package
// on the list that this folder does not import serves no route and has to leave
// it. A package that left and imports neither of the two (preflight) is held by
// its line alone.
func TestTheListOfThePackagesThatLeftMatchesTheTree(t *testing.T) {
	left, err := leftPackages("..")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.IsSorted(left) || len(slices.Compact(slices.Clone(left))) != len(left) {
		t.Errorf("%s: the names are not sorted, or one stands twice: %v", leftPackagesFile, left)
	}
	files, err := sourceFiles("..")
	if err != nil {
		t.Fatal(err)
	}
	seams := []string{"clusterscope", "httpanswer"}
	for _, pkg := range seams {
		if !slices.Contains(left, pkg) {
			t.Errorf("%s is not in %s", pkg, leftPackagesFile)
		}
	}
	used, imports := map[string]bool{}, 0
	for _, file := range files {
		rel, err := filepath.Rel("..", file)
		if err != nil {
			t.Fatal(err)
		}
		top, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
		for _, pkg := range importsOf(t, file) {
			if top == "handler" {
				used[pkg] = true
				continue
			}
			if !slices.Contains(seams, pkg) {
				continue
			}
			imports++
			if !slices.Contains(left, top) {
				t.Errorf("%s imports %s and its package is not in %s: the checks of the request handling code do not read it", rel, pkg, leftPackagesFile)
			}
		}
	}
	if imports == 0 {
		t.Error("no package imports httpanswer or clusterscope: the list is held against nothing")
	}
	for _, pkg := range left {
		if !used[pkg] {
			t.Errorf("%s names %s, which this folder does not import", leftPackagesFile, pkg)
		}
	}
}

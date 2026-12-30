package suite

import (
	"bytes"
	"go/format"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// unformatted returns the Go files of tree that are not in the form gofmt
// writes: the files `gofmt -l .` lists. How many files it read comes with
// them, so that a walk of the wrong folder is no pass.
func unformatted(tree fs.FS) (files []string, read int, err error) {
	err = fs.WalkDir(tree, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || path.Ext(p) != ".go" || strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		src, err := fs.ReadFile(tree, p)
		if err != nil {
			return err
		}
		read++
		// A file that does not parse is not formatted either.
		if want, err := format.Source(src); err != nil || !bytes.Equal(src, want) {
			files = append(files, p)
		}
		return nil
	})
	return files, read, err
}

// TestSuiteIsFormatted: every Go file of this module is in the form gofmt
// writes, so nobody who changes one file meets a formatting fault of another.
func TestSuiteIsFormatted(t *testing.T) {
	module := os.DirFS("../..")
	if _, err := fs.Stat(module, "go.mod"); err != nil {
		t.Fatalf("the folder read is not the root of the suite's module: %v", err)
	}
	files, read, err := unformatted(module)
	if err != nil {
		t.Fatal(err)
	}
	if read == 0 {
		t.Fatal("no Go file was read")
	}
	for _, f := range files {
		t.Errorf("tests/acceptance/sovereign/%s is not formatted: run gofmt -w on it", f)
	}
}

// TestUnformattedNamesTheFile proves that the check above can fail.
func TestUnformattedNamesTheFile(t *testing.T) {
	files, read, err := unformatted(fstest.MapFS{
		"good.go":       {Data: []byte("package p\n\nvar m = map[string]int{\n\t\"a\":   1,\n\t\"bcd\": 2,\n}\n")},
		"sub/keys.go":   {Data: []byte("package p\n\nvar m = map[string]int{\n\t\"a\":     1,\n\t\"bcd\":   2,\n}\n")},
		"sub/broken.go": {Data: []byte("package p\n\nfunc {\n")},
		"sub/.hid.go":   {Data: []byte("package  p\n")},
		"sub/text.md":   {Data: []byte("package  p\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"sub/broken.go", "sub/keys.go"}; read != 3 || !slices.Equal(files, want) {
		t.Fatalf("read %d files and named %v, want 3 and %v", read, files, want)
	}
}

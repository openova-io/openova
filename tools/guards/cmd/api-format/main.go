// Command api-format keeps the code of the control-plane API, products/catalyst/bootstrap/api,
// in the form of gofmt (FND-637), so that a change shows only what was really changed.
//
//	cd tools/guards && go run ./cmd/api-format --base <commit>
//	cd tools/guards && go run ./cmd/api-format --write
//
// The check judges every Go file of the module that the change adds, edits or renames: from the
// merge base of <commit> and HEAD to the working tree. A file the change does not touch is
// counted, never refused. So the number of files that are not in the form can only fall, and
// each change that touches one lowers it. The start is the tree itself, not a number in a file
// that every open change would have to edit: 97 files on the day the check was written.
//
// --write is the one-time format of the rest: it formats every Go file of the module and
// changes nothing else. It needs no base. After it, `gofmt -l` over the module names no file.
//
// The form is that of go/format, the package behind gofmt. A file that does not parse has no
// form and is refused like one that is not in it. A file whose name begins with a dot is
// skipped, as gofmt skips it.
//
// Exit 1, with one line per file, when a changed file is not in the form. Exit 2 when it
// cannot judge: no base, a base that is not a commit, no Go file in the module, a file it
// cannot read or write, or, with --write, one that does not parse. The tests in main_test.go
// show that each rule can fail.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

const module = "products/catalyst/bootstrap/api"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("api-format", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the repository to judge (default: the one of the current folder)")
	base := flags.String("base", "", "the commit the change starts from (CI: HEAD^1)")
	write := flags.Bool("write", false, "format every Go file of the module instead of judging the change")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *root == "" {
		top, err := git(".", "rev-parse", "--show-toplevel")
		if err != nil {
			say(errw, "api-format: cannot find the repository root: %v\n", err)
			return 2
		}
		*root = strings.TrimSpace(top)
	}
	var err error
	code := 0
	if *write {
		err = writeAll(*root, out)
	} else {
		code, err = check(*root, *base, out)
	}
	if err != nil {
		say(errw, "api-format: cannot judge: %v\n", err)
		return 2
	}
	return code
}

// git runs git in dir and returns what it prints.
func git(dir string, args ...string) (string, error) {
	var stderr bytes.Buffer
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- git with the guard's own arguments
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(b), nil
}

// goFiles returns the Go files gofmt would read of a list that git printed with -z.
func goFiles(list string) []string {
	var files []string
	for _, f := range strings.Split(list, "\x00") {
		if strings.HasSuffix(f, ".go") && !strings.HasPrefix(path.Base(f), ".") {
			files = append(files, f)
		}
	}
	return files
}

// moduleFiles returns the module's Go files in the working tree: tracked, and new ones git
// does not ignore.
func moduleFiles(root string) ([]string, error) {
	list, err := git(root, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--deduplicate", "--", module)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range goFiles(list) {
		if _, err := os.Lstat(filepath.Join(root, f)); errors.Is(err, os.ErrNotExist) {
			continue // deleted in the working tree, still in the index
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no Go file under %s", module)
	}
	return files, nil
}

// changedFiles returns which files the change adds, edits or renames. A renamed file is one
// that is gone and one that is new.
func changedFiles(root, base string) (map[string]bool, error) {
	if base == "" {
		return nil, errors.New("a base commit is required (--base HEAD^1 in CI)")
	}
	from, err := git(root, "merge-base", base, "HEAD")
	if err != nil {
		return nil, err
	}
	edited, err := git(root, "diff", "--name-only", "-z", "--no-renames", "--diff-filter=d", strings.TrimSpace(from), "--", module)
	if err != nil {
		return nil, err
	}
	added, err := git(root, "ls-files", "-z", "--others", "--exclude-standard", "--", module)
	if err != nil {
		return nil, err
	}
	changed := map[string]bool{}
	for _, f := range goFiles(edited + added) {
		changed[f] = true
	}
	return changed, nil
}

// formatted returns a file's text and the text gofmt gives it.
func formatted(root, file string) (is, want []byte, readErr, parseErr error) {
	is, readErr = os.ReadFile(filepath.Join(root, file)) // #nosec G304 -- a file git lists in the module
	if readErr != nil {
		return nil, nil, readErr, nil
	}
	want, parseErr = format.Source(is)
	return is, want, nil, parseErr
}

func check(root, base string, out io.Writer) (int, error) {
	changed, err := changedFiles(root, base)
	if err != nil {
		return 0, err
	}
	files, err := moduleFiles(root)
	if err != nil {
		return 0, err
	}
	refused, rest := 0, 0
	for _, f := range files {
		is, want, readErr, parseErr := formatted(root, f)
		switch {
		case readErr != nil:
			return 0, readErr
		case parseErr == nil && bytes.Equal(is, want):
		case !changed[f]:
			rest++
		case parseErr != nil:
			refused++
			say(out, "FAIL %s does not parse: %v\n", f, parseErr)
		default:
			refused++
			say(out, "FAIL %s is changed here and is not in the form of gofmt: run gofmt -w %s\n", f, f)
		}
	}
	say(out, "api-format: %d Go file(s) of %s changed, %d refused; %d of the module's %d files, not touched here, are not in the form yet\n",
		len(changed), module, refused, rest, len(files))
	if refused > 0 {
		return 1, nil
	}
	return 0, nil
}

// writeAll formats the module. It writes nothing when one file does not parse.
func writeAll(root string, out io.Writer) error {
	files, err := moduleFiles(root)
	if err != nil {
		return err
	}
	todo := map[string][]byte{}
	for _, f := range files {
		is, want, readErr, parseErr := formatted(root, f)
		if err := errors.Join(readErr, parseErr); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		if !bytes.Equal(is, want) {
			todo[f] = want
		}
	}
	for _, f := range files {
		want, ok := todo[f]
		if !ok {
			continue
		}
		// The file exists, so its mode stays as it is.
		if err := os.WriteFile(filepath.Join(root, f), want, 0o600); err != nil {
			return err
		}
		say(out, "formatted %s\n", f)
	}
	say(out, "api-format: %d of %d Go files of %s formatted\n", len(todo), len(files), module)
	return nil
}

// Command no-decision-numbers holds the tree free of the internal numbers of the
// architect's decisions. This repository is public; a text cites a decision by the rule it
// made and the place where that rule is written ("the generated-files rule of
// scripts/generator_registry.py"), never by its number in the architect's own record.
//
// It reads every file Git tracks under the root (git ls-files) and skips a file that is not
// a regular file or that holds a NUL byte (a binary file). A mention is the word "ruling" or
// "rulings", in any case, then optional white space (a line break included) and an optional
// "#", then a digit: "ruling <number>", "Ruling #<number>", "rulings <number> and <number>",
// "Ruling <number>:", "founder ruling <date>" (main_test.go writes each). The word inside
// another word ("overruling") and the ordinary word with no number after it ("#5038's
// ruling", "A29 ruling (2026-05-19)") are no mention.
//
// A file of the list excluded is not judged: each is a file that an ordinary pull request
// may not change, named with its reason. A listed file that is gone, or that holds no
// mention any more, is named after the summary line so its entry is removed; it fails
// nothing, since the change that cleans the file does not edit this list.
//
// Exit 0: no mention (the summary line counts the files read). Exit 1: a mention, each named
// "<file>:<line>: ...". Exit 2: the root or the list of files cannot be read, or no text file
// was read.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const name = "no-decision-numbers"

// mention is the word ruling with the number of a decision after it.
var mention = regexp.MustCompile(`(?i)\brulings?\s*(?:#\s*)?[0-9][0-9-]*`)

// excluded names each file this guard does not judge, with its reason.
var excluded = map[string]string{
	"docs/ledger/plan/tickets/SOV-242.md": "a ticket, written by the ticket tooling from a private source; " +
		"its mention is removed at that source",
	"docs/ledger/plan/found/ACC-123.md": foundFile,
	"docs/ledger/plan/found/CTL-162.md": foundFile,
	"docs/ledger/plan/found/MIG-102.md": foundFile,
	"docs/ledger/plan/spikes/CLD-166.md": "a spike of the plan: rule 1 of scripts/plan.py lets no plan change " +
		"change it, only a work package whose ticket lists it",
}

// foundFile is the reason a found file of the plan is not judged.
const foundFile = "a found file of the plan: rule 1 of scripts/plan.py lets no plan change change it, " +
	"only the pull request of its own work package"

// listFiles returns the files Git tracks under root, as paths relative to it.
func listFiles(root string) ([]string, error) {
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range strings.Split(string(out), "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}

// judge reads the files (paths relative to root) and returns the lines to print and the
// exit code.
func judge(root string, files []string) ([]string, int) {
	var findings []string
	read := 0
	seen := map[string]bool{}
	clean := map[string]bool{}
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f))
		info, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return []string{"cannot read " + f + ": " + err.Error()}, 2
		}
		if !info.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(p) // #nosec G304 -- a file Git tracks in the tree is the input of the guard
		if err != nil {
			return []string{"cannot read " + f + ": " + err.Error()}, 2
		}
		if bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		read++
		locs := mention.FindAllIndex(data, -1)
		if _, ok := excluded[f]; ok {
			seen[f] = true
			clean[f] = len(locs) == 0
			continue
		}
		for _, l := range locs {
			line := 1 + bytes.Count(data[:l[0]], []byte("\n"))
			words := strings.Join(strings.Fields(string(data[l[0]:l[1]])), " ")
			findings = append(findings, fmt.Sprintf("%s:%d: %q: cite the rule and the place where it is written, "+
				"not the number of the architect's decision", f, line, words))
		}
	}
	if read == 0 {
		return []string{"no text file was read under " + root}, 2
	}
	if len(findings) > 0 {
		return append(findings, fmt.Sprintf("%d mention(s) of the number of a decision in %d file(s) read",
			len(findings), read)), 1
	}
	lines := []string{fmt.Sprintf("no number of a decision in %d file(s) read", read)}
	keys := make([]string, 0, len(excluded))
	for f := range excluded {
		keys = append(keys, f)
	}
	sort.Strings(keys)
	for _, f := range keys {
		switch {
		case !seen[f]:
			lines = append(lines, "excluded "+f+" is not in the tree any more: remove its entry from main.go")
		case clean[f]:
			lines = append(lines, "excluded "+f+" holds no mention any more: remove its entry from main.go")
		default:
			lines = append(lines, "not judged: "+f+": "+excluded[f])
		}
	}
	return lines, 0
}

func main() {
	root := flag.String("root", "", "the repository root (default: the top of the Git work tree of the current folder)")
	flag.Parse()
	if *root == "" {
		out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			fmt.Println(name + ": cannot find the repository root: " + err.Error())
			os.Exit(2)
		}
		*root = strings.TrimSpace(string(out))
	}
	files, err := listFiles(*root)
	if err != nil {
		fmt.Println(name + ": cannot list the files of the tree: " + err.Error())
		os.Exit(2)
	}
	lines, code := judge(*root, files)
	for _, l := range lines {
		fmt.Println(name + ": " + l)
	}
	os.Exit(code)
}

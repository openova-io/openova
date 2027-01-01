package planissue

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	rowName = regexp.MustCompile(`^([A-Z]{3}-[0-9]{3})\.yaml$`)
	// The lines of a row that this program reads again at its next run, each exactly so.
	rowLines = map[string]*regexp.Regexp{
		"id":      regexp.MustCompile(`(?m)^id: ([A-Z]{3}-[0-9]{3})$`),
		"issue":   regexp.MustCompile(`(?m)^issue: ([1-9][0-9]*)$`),
		"dropped": regexp.MustCompile(`(?m)^dropped: (true|false)$`),
	}
)

// Check judges the files under docs/ledger/plan/issues in the tree at root by the rules that
// only such a file has: its name is its identifier, no entry of the plan file has that
// identifier, no other file has its issue, and the next run can read it. The fields of the
// row are judged by scripts/plan.py validate. It returns the number of files and one line per
// fault.
func Check(root string) (int, []string, error) {
	text, err := os.ReadFile(filepath.Join(root, planFile)) // #nosec G304 -- the plan file of the tree is the input of the check
	if err != nil {
		return 0, nil, err
	}
	pl, err := readPlan(string(text), "", "")
	if err != nil {
		return 0, nil, err
	}
	files, err := os.ReadDir(filepath.Join(root, rowsDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) { // no folder: no row was made yet
		return 0, nil, err
	}
	var faults []string
	of := map[string]string{} // issue -> file
	for _, f := range files {
		path := rowsDir + "/" + f.Name()
		fault := func(format string, args ...any) { faults = append(faults, path+": "+fmt.Sprintf(format, args...)) }
		name := rowName.FindStringSubmatch(f.Name())
		if name == nil || !f.Type().IsRegular() {
			fault("only files <ID>.yaml stand here")
			continue
		}
		text, err := os.ReadFile(filepath.Join(root, path)) // #nosec G304 -- a file of the tree is the input of the check
		if err != nil {
			return 0, nil, err
		}
		value := map[string]string{}
		for _, field := range []string{"id", "issue", "dropped"} {
			if m := rowLines[field].FindAllStringSubmatch(string(text), -1); len(m) == 1 && strings.Count("\n"+string(text), "\n"+field+":") == 1 {
				value[field] = m[0][1]
			} else {
				fault("must hold one line %s: with its value and nothing else on it", field)
			}
		}
		if id := value["id"]; id != "" && id != name[1] {
			fault("the name of the file must be the id of its row, %s", id)
		}
		if _, both := pl.dropped[name[1]]; both {
			fault("%s is also in %s", name[1], planFile)
		}
		if issue := value["issue"]; issue != "" {
			if of[issue] != "" {
				fault("issue %s has a row already, %s", issue, of[issue])
			}
			of[issue] = path
		}
	}
	return len(files), faults, nil
}

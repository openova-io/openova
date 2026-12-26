// Package publishedcharts lists the charts a release publishes: the one list the
// release cut (cmd/release-cut) and the checks of the published charts share, so
// a check cannot miss a chart that is published.
package publishedcharts

import (
	"os"
	"path/filepath"
	"regexp"
)

var (
	// NameLine is the name of a chart in its Chart.yaml.
	NameLine = regexp.MustCompile(`(?m)^name:[ \t]*["']?([^"'\s#]+)`)
	library  = regexp.MustCompile(`(?m)^type:[ \t]*["']?library\b`)
)

// Folders are the charts a cut can publish, name to folder: every platform/<x>/chart and
// products/<x>/chart (the folders the release set is formed of) that is no library.
func Folders(worktree string) (map[string]string, error) {
	folders := map[string]string{}
	for _, tree := range []string{"platform", "products"} {
		files, err := filepath.Glob(filepath.Join(worktree, tree, "*", "chart", "Chart.yaml"))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			text, err := os.ReadFile(filepath.Clean(f))
			if err != nil {
				return nil, err
			}
			m := NameLine.FindSubmatch(text)
			if m == nil || library.Match(text) {
				continue
			}
			rel, err := filepath.Rel(worktree, filepath.Dir(f))
			if err != nil {
				return nil, err
			}
			folders[string(m[1])] = filepath.ToSlash(rel)
		}
	}
	return folders, nil
}

// Package huaweitestjobs holds how .github/workflows/infra-huawei-tofu.yaml spreads the
// OpenTofu tests of infra/providers/huawei over its jobs (FND-616).
//
// The time limit of a workflow is the limit of a job. With seven folders tested one after
// another in one job, the job took 20 minutes on a loaded machine and was cut at its limit
// of 20 with every test up to there passed. So a job tests one folder, every job has a
// limit, and no folder that was tested may drop out of the list.
//
// It reads lines, not YAML: a job is a key at two spaces under jobs:, a matrix entry a line
// `- <word>` of the list `unit:`.
package huaweitestjobs

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	workflow = "../../../../.github/workflows/infra-huawei-tofu.yaml"
	module   = "infra/providers/huawei"
	unitExpr = "${{ matrix.unit }}"
)

// tested is every folder the workflow tests: the module itself and its day2 units.
var tested = []string{
	module,
	module + "/day2/nodepool",
	module + "/day2/objectbucket",
	module + "/day2/postgresinstance",
	module + "/day2/virtualmachine",
	module + "/day2/virtualmachinesnapshot",
	module + "/day2/waf",
}

var (
	jobRE   = regexp.MustCompile(`^ {2}([a-z0-9_-]+):$`)
	limitRE = regexp.MustCompile(`^ {4}timeout-minutes: [0-9]+$`)
	dirRE   = regexp.MustCompile(`^ +working-directory: (.+)$`)
	unitRE  = regexp.MustCompile(`^ +- ([a-z0-9-]+)$`)
	testRE  = regexp.MustCompile(`^ +(?:run: )?tofu test\b`)
)

// read returns the folders the jobs test, sorted, and what is wrong with the jobs.
func read(text string) (folders, wrong []string) {
	_, jobs, _ := strings.Cut(text, "\njobs:\n")
	var name, dir string
	var units []string
	var tests int
	var limit, inUnits bool
	end := func() {
		if tests == 0 {
			return
		}
		if tests > 1 {
			wrong = append(wrong, fmt.Sprintf("job %s runs tofu test %d times, want one folder per job", name, tests))
		}
		if !limit {
			wrong = append(wrong, fmt.Sprintf("job %s has no timeout-minutes of its own", name))
		}
		if !strings.Contains(dir, unitExpr) {
			folders = append(folders, dir)
			return
		}
		for _, u := range units {
			folders = append(folders, strings.Replace(dir, unitExpr, u, 1))
		}
	}
	for _, l := range strings.Split(jobs, "\n") {
		if t := strings.TrimSpace(l); t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if m := jobRE.FindStringSubmatch(l); m != nil {
			end()
			name, dir, units, tests, limit = m[1], "", nil, 0, false
		}
		if m := unitRE.FindStringSubmatch(l); m != nil && inUnits {
			units = append(units, m[1])
			continue
		}
		inUnits = strings.TrimSpace(l) == "unit:"
		if m := dirRE.FindStringSubmatch(l); m != nil && dir == "" {
			dir = m[1] // the job's default: it stands before the steps
		}
		limit = limit || limitRE.MatchString(l)
		if testRE.MatchString(l) {
			tests++
		}
	}
	end()
	slices.Sort(folders)
	return folders, wrong
}

func TestEveryTestedFolderHasAJobOfItsOwn(t *testing.T) {
	b, err := os.ReadFile(workflow)
	if err != nil {
		t.Fatal(err)
	}
	folders, wrong := read(string(b))
	for _, w := range wrong {
		t.Error(w)
	}
	if !slices.Equal(folders, tested) {
		t.Errorf("the workflow tests\n  %s\nwant\n  %s", strings.Join(folders, "\n  "), strings.Join(tested, "\n  "))
	}
}

// Each rule can fail: a second folder in a job, a job without a limit, a unit left out.
func TestEachRuleFails(t *testing.T) {
	b, err := os.ReadFile(workflow)
	if err != nil {
		t.Fatal(err)
	}
	good := string(b)
	for _, c := range []struct {
		name, from, to, wrong string
		folders               int
	}{
		{"two folders in one job", "        run: tofu test\n", "        run: tofu test\n      - name: another\n        run: tofu test\n",
			"job validate-and-test runs tofu test 2 times, want one folder per job", len(tested)},
		{"a job without a limit", "\n    timeout-minutes: 20\n    strategy:", "\n    strategy:",
			"job day2 has no timeout-minutes of its own", len(tested)},
		{"a unit left out", "          - waf\n", "", "", len(tested) - 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			bad := strings.Replace(good, c.from, c.to, 1)
			if bad == good {
				t.Fatal("the edit changed nothing")
			}
			folders, wrong := read(bad)
			if got := strings.Join(wrong, "; "); got != c.wrong {
				t.Errorf("got %q, want %q", got, c.wrong)
			}
			if len(folders) != c.folders {
				t.Errorf("%d folders read, want %d", len(folders), c.folders)
			}
		})
	}
}

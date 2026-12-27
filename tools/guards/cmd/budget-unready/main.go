// Command budget-unready holds that no PodDisruptionBudget of the kit keeps a
// Pod on its node that runs and is not Ready.
//
// The eviction API refuses the eviction of a running Pod that is not Ready
// while the budget counts fewer healthy Pods than it desires, unless the
// budget states spec.unhealthyPodEvictionPolicy: AlwaysAllow (absent means
// IfHealthyBudget). A workload that crash-loops then holds the drain of its
// node for ever, at every size and with every maxUnavailable. With
// AlwaysAllow a Pod that is not Ready always goes and a Ready one is still
// counted. scripts/check-budgets-allow-drain.py judges the size of a budget
// with every Pod healthy; this guard judges the field.
//
// Input: a render of the kit, written by
//
//	KIT_RENDER_DIR=<dir> bash scripts/check-freshprov-image-registry.sh --list-images
//
// one file <n>.<chart>.<namespace>.jsonl a release, one JSON object a line.
//
// A budget without the field is a finding (exit 1), unless noValue names it:
// its upstream chart offers no value for the field. An entry of noValue that
// excuses no budget of the render is a finding too, so the list only shrinks.
// It stops (exit 2) when the render cannot be read or holds no budget.
//
// Not covered, by design: a chart that no release of the kit installs; a
// budget that a controller creates at run time; the patches a slot applies
// after the render (kagent_slot86_aip204_test.go holds those of slot 86).
//
// Usage, from tools/guards:
//
//	go run ./cmd/budget-unready -render <dir>
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func main() { os.Exit(run(os.Args[1:], noValue, os.Stdout, os.Stderr)) }

const want = "AlwaysAllow"

// noValue: "<chart> <end of the budget's name>" (the front of the name is the
// release's) of each budget whose upstream chart offers no value for the
// field, and why.
var noValue = map[string]string{
	"bp-dragonfly mysql":          "dragonfly 1.7.0, its bundled mysql offers no value",
	"bp-dragonfly redis-master":   "dragonfly 1.7.0, its bundled redis offers no value",
	"bp-dragonfly redis-replicas": "dragonfly 1.7.0, its bundled redis offers no value",
	"bp-kagent ate-api-server":    "substrate 1.0.0 offers no value; slot 86 states the field by a patch after the render",
	"bp-kagent ate-idp-server":    "substrate 1.0.0 offers no value; slot 86 states the field by a patch after the render",
	"bp-keycloak keycloak":        "keycloak 25.2.0 offers no value",
	"bp-valkey valkey-primary":    "valkey 5.5.1 offers no value",
	"bp-valkey valkey-replicas":   "valkey 5.5.1 offers no value",
}

type object struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec struct {
		Policy string `json:"unhealthyPodEvictionPolicy"`
	} `json:"spec"`
}

type budget struct{ chart, namespace, name, policy string }

// readRender returns every budget of the *.jsonl files of dir.
func readRender(dir string) ([]budget, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s holds no release render (*.jsonl)", dir)
	}
	var all []budget
	for _, f := range files {
		parts := strings.Split(strings.TrimSuffix(filepath.Base(f), ".jsonl"), ".")
		if len(parts) < 3 {
			return nil, fmt.Errorf("%s: the name is not <n>.<chart>.<namespace>.jsonl", f)
		}
		got, err := readFile(f, strings.Join(parts[1:len(parts)-1], "."), parts[len(parts)-1])
		if err != nil {
			return nil, err
		}
		all = append(all, got...)
	}
	return all, nil
}

func readFile(f, chart, releaseNS string) ([]budget, error) {
	fh, err := os.Open(f) // #nosec G304 -- the path is the guard's own input
	if err != nil {
		return nil, err
	}
	defer func() { _ = fh.Close() }()
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	var out []budget
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line == "null" {
			continue
		}
		var head struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
		}
		if err := json.Unmarshal([]byte(line), &head); err != nil {
			return nil, fmt.Errorf("%s:%d: not a JSON object: %v", f, n, err)
		}
		if head.Kind != "PodDisruptionBudget" || !strings.HasPrefix(head.APIVersion, "policy/") {
			continue
		}
		var o object
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			return nil, fmt.Errorf("%s:%d: not a PodDisruptionBudget: %v", f, n, err)
		}
		ns := o.Metadata.Namespace
		if ns == "" {
			ns = releaseNS
		}
		out = append(out, budget{chart, ns, o.Metadata.Name, o.Spec.Policy})
	}
	return out, sc.Err()
}

// judge returns the findings, once each though every value set of the kit
// renders the budget, and how many renders of a budget the list excused.
func judge(all []budget, excuses map[string]string) (findings []string, excused int) {
	seen, used := map[string]bool{}, map[string]bool{}
	for _, b := range all {
		if b.policy == want {
			continue
		}
		if e := excuse(b, excuses); e != "" {
			used[e] = true
			excused++
			continue
		}
		policy := b.policy
		if policy == "" {
			policy = "absent"
		}
		seen[fmt.Sprintf("%s PodDisruptionBudget %s/%s: unhealthyPodEvictionPolicy is %s, not %s: a Pod that runs and is not Ready would hold the drain of its node",
			b.chart, b.namespace, b.name, policy, want)] = true
	}
	for e := range excuses {
		if !used[e] {
			seen[fmt.Sprintf("noValue names %q, which excuses no budget of the render: remove the entry", e)] = true
		}
	}
	for f := range seen {
		findings = append(findings, f)
	}
	sort.Strings(findings)
	return findings, excused
}

// excuse returns the entry that names the budget, or "".
func excuse(b budget, excuses map[string]string) string {
	for e := range excuses {
		chart, end, _ := strings.Cut(e, " ")
		if chart == b.chart && (b.name == end || strings.HasSuffix(b.name, "-"+end)) {
			return e
		}
	}
	return ""
}

func run(args []string, excuses map[string]string, out, errw io.Writer) int {
	fl := flag.NewFlagSet("budget-unready", flag.ContinueOnError)
	fl.SetOutput(errw)
	dir := fl.String("render", "", "render of the kit (KIT_RENDER_DIR of scripts/check-freshprov-image-registry.sh --list-images)")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *dir == "" || fl.NArg() != 0 {
		say(errw, "usage: budget-unready -render <dir>\n")
		return 2
	}
	all, err := readRender(*dir)
	if err != nil {
		say(errw, "budget-unready: cannot read the render: %v\n", err)
		return 2
	}
	if len(all) == 0 {
		say(errw, "budget-unready: the render %s holds no PodDisruptionBudget: nothing to judge\n", *dir)
		return 2
	}
	findings, excused := judge(all, excuses)
	for _, f := range findings {
		say(out, "FAIL %s\n", f)
	}
	say(out, "budget-unready: %d finding(s); %d budgets judged over every value set, %d of them excused because their chart offers no value\n", len(findings), len(all), excused)
	if len(findings) > 0 {
		return 1
	}
	return 0
}

func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

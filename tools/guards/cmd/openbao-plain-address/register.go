package main

// The register of the plain kit values that exist only for a pinned chart,
// and the stage gate (SEC-330, the architect's decision of 20 December).
//
// The bootstrap-kit installs the chart versions it pins. A published chart
// that predates the TLS listener dials plain, and a few values of the kit
// (and the raw manifests Flux applies beside the charts) exist only so that
// it keeps reaching the store. Each such value is an entry here: the file,
// the text of the value, how many times it occurs, the kit slot that pins
// the chart, the chart and the version that needs the value, the reason and
// the release step that removes it. The guard
//
//	allows a plain address only where an entry names it, as many times as
//	the entry says;
//	fails an entry whose slot no longer pins that version (the pin moved:
//	the value and the entry leave together);
//	fails an entry that matches nothing (stale: remove it);
//	fails while an entry lives and the kit's default stage is not
//	both-clients-plain: a later stage tells every client to dial https,
//	which the values of the register do not.
//
// The register is empty since slot 08 moved past bp-openbao 1.2.126, the last
// chart without the listener: the values it held follow the stage
// (platform/openbao/chart/templates/client-vars.yaml), and an entry is never
// the answer to a finding. docs/RUNBOOKS.md 2.29, the walk to the OpenBao TLS
// listener.

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"
)

// The stages of the walk to TLS (platform/openbao/chart values listenerStage).
const (
	stagePlain = "both-clients-plain" // the server serves both ports; clients dial plain
	stageBoth  = "both-clients-tls"   // the server serves both ports; clients dial https
	stageTLS   = "tls"                // the server serves https only
)

type entry struct {
	Path    string // the file from the repository root, a path.Match pattern (no provider is named here)
	Text    string // the text of the line that holds the value
	Count   int    // how many lines of the matching files hold it
	Slot    string // the kit slot that pins the chart
	Chart   string
	Version string // the pinned version that needs the value
	Reason  string
	Until   string // the release step that removes it
}

// slot08 is the kit slot of bp-openbao.
const slot08 = "clusters/_template/bootstrap-kit/08-openbao.yaml"

// register lists the plain values a pinned chart still needs: none.
var register []entry

// allowed returns the index of the entry that names the finding, -1 if none:
// a file the entry's pattern matches and the same line, spaces aside. A
// malformed pattern matches nothing, so checkRegister fails its entry.
func allowed(reg []entry, file, line string) int {
	words := strings.Join(strings.Fields(line), " ")
	for i, e := range reg {
		if ok, _ := path.Match(e.Path, file); ok && words == strings.Join(strings.Fields(e.Text), " ") {
			return i
		}
	}
	return -1
}

var versionLine = regexp.MustCompile(`^\s*version:\s*"?([^"\s#]+)"?`)

// pinOf reads the version a kit slot pins for chart: the first version line
// after the line that names the chart.
func pinOf(tree fs.FS, slot, chart string) (string, error) {
	b, err := fs.ReadFile(tree, slot)
	if err != nil {
		return "", err
	}
	seen := false
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "chart: "+chart {
			seen = true
			continue
		}
		if m := versionLine.FindStringSubmatch(line); seen && m != nil {
			return m[1], nil
		}
	}
	return "", fmt.Errorf("%s pins no version of %s", slot, chart)
}

// checkRegister judges the entries after the scan: used holds how many
// findings each entry allowed. It returns the failures.
func checkRegister(tree fs.FS, reg []entry, used []int) []string {
	var fails []string
	for i, e := range reg {
		pin, err := pinOf(tree, e.Slot, e.Chart)
		switch {
		case err != nil:
			fails = append(fails, fmt.Sprintf("register %s: %v", e.Path, err))
		case pin != e.Version:
			fails = append(fails, fmt.Sprintf("register %s: %s now pins %s %s, past %s: the value %q and its entry leave together", e.Path, e.Slot, e.Chart, pin, e.Version, e.Text))
		}
		if used[i] != e.Count {
			fails = append(fails, fmt.Sprintf("register %s: the entry allows %d lines of %q and the file holds %d: a stale entry leaves, a new plain value is not registered", e.Path, e.Count, e.Text, used[i]))
		}
	}
	return fails
}

// stageDefault reads the kit's default stage, ${OPENBAO_LISTENER_STAGE:=<stage>}.
var stageDefault = regexp.MustCompile(`\$\{OPENBAO_LISTENER_STAGE:=([a-z-]*)\}`)

// stageGate fails a default stage of the kit that tells clients to dial
// https while entries of the register still dial plain.
func stageGate(stage string, live int) error {
	switch stage {
	case stagePlain:
		return nil
	case stageBoth, stageTLS, "":
		if live > 0 {
			return fmt.Errorf("the kit's default stage %q tells every client to dial https, and %d register entries still dial plain for the pinned charts: the default stays %s until the register is empty (docs/RUNBOOKS.md 2.29)", stage, live, stagePlain)
		}
		return nil
	}
	return fmt.Errorf("%q is not a stage (%s, %s, %s)", stage, stagePlain, stageBoth, stageTLS)
}

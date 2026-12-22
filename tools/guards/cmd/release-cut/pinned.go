package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// The release set of a cut (release) is the charts whose files changed after their version was
// set. A chart that is ADDED with its first version is not in it, and no other run publishes one,
// so a cut must also hold the other half: every chart version the release installs is in the
// registry. readPins reads what is, before the cut publishes anything; release publishes the
// charts it keeps at their present version; checkPins refuses a pin that is still without one.

// unpublishedRegister lists the catalogue pins no chart stands behind yet
// (scripts/check-catalog-seed-lockstep.sh holds its rows). A row whose chart is published fails
// that check, so the cut that publishes the chart drops it.
const unpublishedRegister = "scripts/expected-unpublished-catalog-seed-pins.yaml"

// chartPin is one chart version the tree tells a Sovereign to install, and the file that pins it.
type chartPin struct{ name, version, file string }

func (p chartPin) String() string { return p.name + " " + p.version + " (" + p.file + ")" }

var (
	slotChart    = regexp.MustCompile(`(?m)^      chart:[ \t]*(\S.*)$`)
	slotVersion  = regexp.MustCompile(`(?m)^      version:[ \t]*(\S.*)$`)
	seedSource   = regexp.MustCompile(`(?m)^  source:[ \t]*\n((?:(?:    .*|[ \t]*)\n)*)`)
	seedChart    = regexp.MustCompile(`(?m)^    chart:[ \t]*(\S.*)$`)
	seedVersion  = regexp.MustCompile(`(?m)^    version:[ \t]*(\S.*)$`)
	registerRow  = regexp.MustCompile(`^  - chart:[ \t]*(\S.*)$`)
	registerHead = regexp.MustCompile(`(?m)^unpublished:[ \t]*$`)
	libraryChart = regexp.MustCompile(`(?m)^type:[ \t]*["']?library\b`)
	yamlDocument = regexp.MustCompile(`(?m)^---.*$`)
)

// pinnedCharts are the chart versions the tree pins: the chart of each bootstrap-kit slot and the
// source of each Blueprint of the catalogue seed, except the seed's own chart, whose version is a
// Helm expression (its slot pins it).
func pinnedCharts(worktree string) ([]chartPin, error) {
	files, err := filepath.Glob(filepath.Join(worktree, kitDir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	var pins []chartPin
	seen := map[chartPin]bool{}
	add := func(name, version, file string) {
		p := chartPin{scalar(name), scalar(version), file}
		if !seen[p] {
			seen[p] = true
			pins = append(pins, p)
		}
	}
	for _, f := range files {
		text, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			return nil, err
		}
		rel := kitDir + "/" + filepath.Base(f)
		for _, doc := range yamlDocument.Split(string(text), -1) {
			name := slotChart.FindStringSubmatch(doc)
			if name == nil {
				continue
			}
			version := slotVersion.FindStringSubmatch(doc)
			if version == nil {
				return nil, refuse("%s installs the chart %s and pins no version", rel, scalar(name[1]))
			}
			add(name[1], version[1], rel)
		}
	}
	seed, err := readIfThere(filepath.Join(worktree, site("seed")))
	if err != nil {
		return nil, err
	}
	for _, doc := range yamlDocument.Split(seed, -1) {
		source := seedSource.FindStringSubmatch(doc)
		if source == nil {
			continue
		}
		name, version := seedChart.FindStringSubmatch(source[1]), seedVersion.FindStringSubmatch(source[1])
		if name == nil || version == nil || strings.Contains(version[1], "{{") {
			continue
		}
		add(name[1], version[1], site("seed"))
	}
	return pins, nil
}

// readIfThere is the text of the file, "" when there is none.
func readIfThere(file string) (string, error) {
	text, err := os.ReadFile(filepath.Clean(file))
	if os.IsNotExist(err) {
		return "", nil
	}
	return string(text), err
}

// chartFolders are the charts a cut can publish, name to folder: every platform/<x>/chart and
// products/<x>/chart (the folders the release set is formed of) that is no library.
func chartFolders(worktree string) (map[string]string, error) {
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
			m := chartNameLine.FindSubmatch(text)
			if m == nil || libraryChart.Match(text) {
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

// registered is whether the register declares the chart a known gap of the catalogue.
func registered(register, name string) bool {
	for _, l := range strings.Split(register, "\n") {
		if m := registerRow.FindStringSubmatch(l); m != nil && scalar(m[1]) == name {
			return true
		}
	}
	return false
}

// emptyByDesign are the images of ours whose tag and digest are empty in the values of a pinned
// chart on purpose: the chart, the block of its values.yaml that names the image, and what names
// the version instead. An image a build pins (tag: "" until its first pin) has no row here.
var emptyByDesign = []struct{ chart, image, why string }{
	{"bp-agenity", "image", "an empty tag is the chart's appVersion"},
	{"bp-chargeback", "image", "an empty tag is the chart's appVersion"},
	{"bp-conformance", "image", "bootstrap-kit slot 99 sets the tag and the digest; at its defaults the chart renders nothing"},
	{"bp-openova-mcp", "image", "an empty tag is the chart's appVersion"},
	{"bp-ops-records", "image", "an empty tag is the chart's appVersion"},
}

var (
	// a key that names an image of ours without its version, from our registry or a proxy of it.
	ownImageName = regexp.MustCompile(`^\s*(?:-\s+)?(?:image|repository):\s*["']?(?:[\w.:-]+/)*openova-io/[^\s"'@:]+["']?\s*$`)
	versionKey   = regexp.MustCompile(`^\s*(?:-\s+)?(?:tag|digest):(.*)$`)
)

// emptyImage is an image of ours that values name without a version: the block that holds it
// (capabilityBinding.image) and the number of its first empty line.
type emptyImage struct {
	block string
	line  int
}

// emptyImages are the images of ours in the values whose tag and digest, as many of the two as the
// block has, are all empty.
func emptyImages(values string) []emptyImage {
	lines := splitLines(values)
	var found []emptyImage
	for i := range lines {
		if blankOrComment(lines[i]) || !ownImageName.MatchString(body(lines[i])) {
			continue
		}
		first := 0
		for _, j := range mappingLines(lines, i) {
			m := versionKey.FindStringSubmatch(strings.TrimRight(lines[j], "\r\n"))
			if m == nil {
				continue
			}
			if v := scalar(m[1]); v != "" && v != "null" && v != "~" {
				first = 0
				break
			}
			if first == 0 {
				first = j + 1
			}
		}
		if first > 0 {
			parents := strings.Split(lineKey(lines, i), " > ")
			parents = parents[:len(parents)-1]
			for k, p := range parents {
				parents[k] = strings.TrimSuffix(p, ":")
			}
			found = append(found, emptyImage{strings.Join(parents, "."), first})
		}
	}
	return found
}

// mappingLines are the lines that hold a key of the mapping line i is a key of, in file order.
func mappingLines(lines []string, i int) []int {
	col := keyColumn(lines[i])
	opens := func(j int) bool { return indent(lines[j]) < col } // the list item that opens the mapping
	from := i
	for j := i - 1; j >= 0 && !opens(from); j-- {
		if blankOrComment(lines[j]) || (indent(lines[j]) >= col && keyColumn(lines[j]) != col) {
			continue // a value of a key above
		}
		if keyColumn(lines[j]) != col {
			break // the parent
		}
		from = j
	}
	var keys []int
	for j := from; j < len(lines); j++ {
		if blankOrComment(lines[j]) {
			continue
		}
		if j > from && opens(j) {
			break // left of the mapping, or the next list item
		}
		if keyColumn(lines[j]) == col {
			keys = append(keys, j)
		}
	}
	return keys
}

// refuseEmptyImages refuses the pinned charts whose values name an image of ours without a
// version, but for the images emptyByDesign declares. Such a chart renders nothing, or fails its
// render, on every Sovereign that installs it, and the registry holds it as any other version.
func refuseEmptyImages(worktree string, pins []chartPin, folders map[string]string) error {
	declared := map[[2]string]bool{}
	for _, d := range emptyByDesign {
		declared[[2]string{d.chart, d.image}] = true
	}
	seen := map[string]bool{}
	var empty []string
	for _, p := range pins {
		dir := folders[p.name]
		if dir == "" || seen[p.name] {
			continue
		}
		seen[p.name] = true
		values, err := readIfThere(filepath.Join(worktree, dir, "values.yaml"))
		if err != nil {
			return err
		}
		for _, e := range emptyImages(values) {
			if !declared[[2]string{p.name, e.block}] {
				empty = append(empty, fmt.Sprintf("%s %s/values.yaml:%d (%s)", p.name, dir, e.line, e.block))
			}
		}
	}
	if len(empty) == 0 {
		return nil
	}
	return refuse("the release pins %d image(s) of ours with an empty tag or digest, and no held pin fills them; run the build that pins each image, then cut again: %s", len(empty), strings.Join(empty, "; "))
}

// pinState is what the registry holds of the charts the tree pins.
type pinState struct {
	have     map[string]bool // "<name> <version>": in the registry, or published by this cut
	kept     map[string]bool // chart folders to release at the version their Chart.yaml has
	unsigned map[string]bool // "<name> <version>": published by a cut that stopped before its signature
}

func newPinState() pinState {
	return pinState{map[string]bool{}, map[string]bool{}, map[string]bool{}}
}

func (s pinState) key(name, version string) string { return name + " " + version }

// readPins asks the registry for every pinned version, and for the version of every pinned chart,
// before the cut publishes anything. A chart is kept when the registry lacks its version, or when
// a pin of it is behind that version: a new chart, or one whose version line a held pin moved,
// neither of which is in the release set. A pin that no chart folder stands behind is refused
// here: nothing can publish it. The one exception is a catalogue pin the register declares.
// Before it asks anything it refuses a pinned chart with an empty image, on a cut without a
// registry too: the held pins are in the tree, and no later step fills an image.
func (s pinState) readPins(o cutOptions, w gitRepo) error {
	pins, err := pinnedCharts(w.dir)
	if err != nil {
		return err
	}
	folders, err := chartFolders(w.dir)
	if err != nil {
		return err
	}
	if err := refuseEmptyImages(w.dir, pins, folders); err != nil || o.reg == nil {
		return err
	}
	for _, p := range pins {
		if err := s.ask(o, p); err != nil {
			return err
		}
		dir := folders[p.name]
		if dir == "" {
			continue
		}
		text, err := readIfThere(filepath.Join(w.dir, dir, "Chart.yaml"))
		if err != nil {
			return err
		}
		m := topVersion.FindStringSubmatch(text)
		if m == nil {
			return refuse("%s/Chart.yaml has no top-level version: line", dir)
		}
		if err := s.ask(o, chartPin{p.name, m[1], dir + "/Chart.yaml"}); err != nil {
			return err
		}
		if !s.have[s.key(p.name, m[1])] || compareSemver(p.version, m[1]) < 0 {
			s.kept[dir] = true
		}
	}
	return s.refuseHoles(o, w, pins, func(p chartPin) bool { return folders[p.name] != "" })
}

func (s pinState) ask(o cutOptions, p chartPin) error {
	key := s.key(p.name, p.version)
	if _, known := s.have[key]; known {
		return nil
	}
	h, err := o.reg.Holds(p.name, p.version)
	if err != nil {
		return fmt.Errorf("whether the registry holds %s could not be measured: %w", p, err)
	}
	s.have[key], s.unsigned[key] = h.there, h.unsigned
	return nil
}

// checkPins judges the tree of the cut once its release set is empty: every pinned version is in
// the registry or published by this cut. A pinned version that a cut published and did not sign is
// planned in p to be signed, and returned: main pins what an earlier run pushed before it stopped.
func (s pinState) checkPins(o cutOptions, w gitRepo, p *plan) (signed []string, err error) {
	if o.reg == nil {
		return nil, nil
	}
	pins, err := pinnedCharts(w.dir)
	if err != nil {
		return nil, err
	}
	for _, c := range pins {
		if err := s.ask(o, c); err != nil {
			return nil, err
		}
	}
	if err := s.refuseHoles(o, w, pins, func(chartPin) bool { return false }); err != nil {
		return nil, err
	}
	for _, c := range pins {
		if key := s.key(c.name, c.version); s.unsigned[key] && !p.has(key) {
			say(o.stderr, "batch: %s is published and not signed; it is signed now\n", c)
			p.jobs = append(p.jobs, job{name: c.name, version: c.version, signOnly: true})
			signed = append(signed, key)
		}
	}
	return signed, nil
}

// refuseHoles refuses the pins whose version the registry lacks, but for those passed over by
// later and the catalogue pins the register declares.
func (s pinState) refuseHoles(o cutOptions, w gitRepo, pins []chartPin, later func(chartPin) bool) error {
	register, err := readIfThere(filepath.Join(w.dir, unpublishedRegister))
	if err != nil {
		return err
	}
	var holes []string
	for _, p := range pins {
		switch {
		case s.have[s.key(p.name, p.version)] || later(p):
		case p.file == site("seed") && registered(register, p.name):
			say(o.stderr, "batch: %s has no chart yet; %s declares it\n", p, unpublishedRegister)
		default:
			holes = append(holes, p.String())
		}
	}
	if len(holes) == 0 {
		return nil
	}
	return refuse("the release pins %d chart version(s) the registry does not hold and this cut does not publish, so an installation could not install them: %s", len(holes), strings.Join(holes, "; "))
}

// dropRegistered takes the rows of the register away whose charts have a folder: every pin of such
// a chart is published once the cut is. The comment above a row goes with it.
func dropRegistered(worktree string) error {
	folders, err := chartFolders(worktree)
	if err != nil {
		return err
	}
	file := filepath.Join(worktree, unpublishedRegister)
	text, err := readIfThere(file)
	if err != nil || text == "" {
		return err
	}
	var kept, comment []string
	rows, dropped, dropping := 0, 0, false
	for _, l := range strings.SplitAfter(text, "\n") {
		if strings.HasPrefix(l, "  #") {
			comment, dropping = append(comment, l), false
			continue
		}
		if m := registerRow.FindStringSubmatch(strings.TrimRight(l, "\n")); m != nil {
			if dropping = folders[scalar(m[1])] != ""; dropping {
				dropped, comment = dropped+1, nil
				continue
			}
			rows++
		} else if dropping && strings.HasPrefix(l, "    ") {
			continue
		}
		kept, comment, dropping = append(append(kept, comment...), l), nil, false
	}
	if dropped == 0 {
		return nil
	}
	out := strings.Join(append(kept, comment...), "")
	if rows == 0 {
		out = registerHead.ReplaceAllString(out, "unpublished: []") // still a list, as its reader wants
	}
	return os.WriteFile(file, []byte(out), 0o600)
}

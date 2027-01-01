package main

// pins.go: release/pending is ONE data file, pins.jsonl, never a copy of main's files: one JSON
// object per line, and a writer appends its pins as whole lines. An image workflow appends the pin
// lines it moved (hold); the cut applies the newest entry of each line to main's current tree and
// drops what it applied (batch); a pull request is tested against the same entries (pending-pins).
// A line that does not read as a pin is reported by its number and its text by every reader: the
// pull-request reader and the writer go on with the lines that read, the cut refuses and names the
// repair, release-cut pending drop-line <n> <hash> (run by the release writer). The kit's own manifests that name an image of ours
// directly are the one class of pin that is not held: their writer pushes them to main at once,
// signed by the release writer, and push-check lets exactly that class through.

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	pinsFile   = "pins.jsonl"
	pendingRef = "refs/heads/release/pending"
	kitRoot    = "clusters/_template/"
)

// pin is one moved line: in the file Site, the line Key names (masked, with its parents) moved
// from From to Value; Source is the commit the image was built from, Workflow the build workflow that
// wrote the pin (empty on a line held before the writer named it), Time when it was held.
type pin struct {
	Site     string `json:"site"`
	Key      string `json:"key"`
	From     string `json:"from"`
	Value    string `json:"value"`
	Source   string `json:"source"`
	Workflow string `json:"workflow,omitempty"`
	Time     string `json:"time"`
}

func indent(l string) int { return len(l) - len(strings.TrimLeft(l, " \t")) }

func blankOrComment(l string) bool {
	t := strings.TrimSpace(l)
	return t == "" || strings.HasPrefix(t, "#")
}

// lineKey names line i without its values: the masked line and its masked parents (the lines
// above it with a smaller indent), outermost first.
func lineKey(lines []string, i int) string {
	parts := []string{strings.TrimSpace(masked(lines[i]))}
	in := indent(strings.TrimRight(lines[i], "\r\n"))
	for j := i - 1; j >= 0 && in > 0; j-- {
		l := strings.TrimRight(lines[j], "\r\n")
		if blankOrComment(l) || indent(l) >= in {
			continue
		}
		parts = append(parts, strings.TrimSpace(masked(l)))
		in = indent(l)
	}
	for a, b := 0, len(parts)-1; a < b; a, b = a+1, b-1 {
		parts[a], parts[b] = parts[b], parts[a]
	}
	return strings.Join(parts, " > ")
}

// lineKeys is the key of each line; a key that several lines share is numbered in file order.
func lineKeys(lines []string) []string {
	keys := make([]string, len(lines))
	seen := map[string]int{}
	for i := range lines {
		keys[i] = lineKey(lines, i)
		seen[keys[i]]++
	}
	n := map[string]int{}
	for i, k := range keys {
		if seen[k] > 1 {
			n[k]++
			keys[i] = fmt.Sprintf("%s #%d", k, n[k])
		}
	}
	return keys
}

// newestPins is the newest entry of each line: the ones that are applied.
func newestPins(pins []pin) []pin {
	sorted := append([]pin(nil), pins...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Time < sorted[j].Time })
	newest := map[[2]string]int{}
	var keep []pin
	for _, p := range sorted {
		k := [2]string{p.Site, p.Key}
		if i, ok := newest[k]; ok {
			keep[i] = p
			continue
		}
		newest[k] = len(keep)
		keep = append(keep, p)
	}
	return keep
}

// applyPins applies the newest entry of each line to the checkout dir (main's current tree). A
// site main no longer has, a line it no longer has or holds twice, or a line main changed beyond a
// value is skipped and reported, never a refusal: the rest of the cut goes on.
func applyPins(dir string, pins []pin) (changed, skipped []string, err error) {
	bySite := map[string][]pin{}
	var sites []string
	for _, p := range newestPins(pins) {
		if bySite[p.Site] == nil {
			sites = append(sites, p.Site)
		}
		bySite[p.Site] = append(bySite[p.Site], p)
	}
	sort.Strings(sites)
	for _, site := range sites {
		if !filepath.IsLocal(filepath.FromSlash(site)) {
			skipped = append(skipped, site+": not a path in the repository")
			continue
		}
		file := filepath.Join(dir, filepath.FromSlash(site))
		data, err := os.ReadFile(filepath.Clean(file))
		if errors.Is(err, fs.ErrNotExist) {
			skipped = append(skipped, site+": the file is no longer on main")
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		lines := splitLines(string(data))
		keys := lineKeys(lines)
		moved := false
		for _, p := range bySite[site] {
			at, n := -1, 0
			for i, k := range keys {
				if k == p.Key {
					at, n = i, n+1
				}
			}
			if n != 1 {
				skipped = append(skipped, fmt.Sprintf("%s: %s: the line is on main %d times", site, p.Key, n))
				continue
			}
			line := strings.TrimRight(lines[at], "\r\n")
			merged, err := mergeLine(line, p.From, p.Value)
			var r refusal
			if errors.As(err, &r) {
				skipped = append(skipped, fmt.Sprintf("%s: %s: %s", site, p.Key, r.msg))
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			if merged != line {
				lines[at] = merged + lines[at][len(line):]
				moved = true
			}
		}
		if moved {
			info, err := os.Stat(file)
			if err != nil {
				return nil, nil, err
			}
			if err := os.WriteFile(file, []byte(strings.Join(lines, "")), info.Mode().Perm()); err != nil {
				return nil, nil, err
			}
			changed = append(changed, site)
		}
	}
	return changed, skipped, nil
}

// badLine is a line of pins.jsonl that does not read as a pin: its number (from 1), its text and
// why it does not read.
type badLine struct {
	n    int
	text string
	why  string
}

// pendingFile is pins.jsonl as read: every line in its order, the pins that read, and the lines
// that do not. A writer keeps every line it does not drop, a bad one too, so a number names the
// same line until that line is dropped.
type pendingFile struct {
	lines []string
	pins  []pin
	bad   []badLine
}

// repairHow says how the repair runs: it pushes to release/pending, which only the release writer
// may do.
const repairHow = "run as the release writer: the workflow cut-release-candidate with the input drop_line set to that number and that hash"

// readLine reads one line as a pin; why is what is wrong when it does not read.
func readLine(l string) (pin, string) {
	var p pin
	if err := json.Unmarshal([]byte(l), &p); err != nil {
		return pin{}, err.Error()
	}
	switch {
	case p.Site == "", p.Key == "", p.From == "", p.Value == "":
		return pin{}, "a pin names its site, key, from and value"
	case p.Time == "":
		return pin{}, "a pin names its time"
	}
	if _, err := time.Parse(time.RFC3339, p.Time); err != nil {
		return pin{}, "its time is not RFC 3339: " + err.Error()
	}
	return p, ""
}

// parsePending reads the text of pins.jsonl; a last line without its newline (a half-written
// line) is read like any other line.
func parsePending(text string) pendingFile {
	var f pendingFile
	if text == "" {
		return f
	}
	f.lines = strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, l := range f.lines {
		p, why := readLine(l)
		if why != "" {
			f.bad = append(f.bad, badLine{n: i + 1, text: l, why: why})
			continue
		}
		f.pins = append(f.pins, p)
	}
	return f
}

// joinLines is the text of the lines, each ended by a newline.
func joinLines(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// report is one line per bad line: its number, why and its text, and the repair.
func (f pendingFile) report() string {
	var b strings.Builder
	for _, l := range f.bad {
		fmt.Fprintf(&b, "release/pending %s line %d does not read as a pin (%s): %q; the repair is `release-cut pending drop-line %d %s`, %s\n", pinsFile, l.n, l.why, l.text, l.n, lineHash(l.text), repairHow)
	}
	return b.String()
}

// without is the text of the file less one line of each pin of drop, in the file's order; every
// other line, a bad one too, stays as it is. n is the number of lines dropped.
func (f pendingFile) without(drop []pin) (string, int) {
	count := map[pin]int{}
	for _, p := range drop {
		count[p]++
	}
	var rest []string
	n := 0
	for _, l := range f.lines {
		if p, why := readLine(l); why == "" && count[p] > 0 {
			count[p]--
			n++
			continue
		}
		rest = append(rest, l)
	}
	return joinLines(rest), n
}

// readPending is pins.jsonl of the commit ref; empty when it holds no such file.
func readPending(g gitRepo, ref string) (pendingFile, error) {
	if _, err := g.run("cat-file", "-e", ref+":"+pinsFile); err != nil {
		return pendingFile{}, nil
	}
	text, err := g.run("cat-file", "blob", ref+":"+pinsFile)
	if err != nil {
		return pendingFile{}, fmt.Errorf("%s:%s: %v", ref, pinsFile, err)
	}
	return parsePending(text), nil
}

// input runs git with stdin.
func (g gitRepo) input(in string, args ...string) (string, error) {
	cmd := g.git(args...)
	cmd.Stdin = strings.NewReader(in)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// fetchPending reads release/pending of the remote: its commit ("" when absent) and its file.
func fetchPending(g gitRepo, remote string) (string, pendingFile, error) {
	refs, err := remoteRefs(g, remote, pendingRef)
	if err != nil {
		return "", pendingFile{}, err
	}
	at := refs[pendingRef]
	if at == "" {
		return "", pendingFile{}, nil
	}
	if _, err := g.run("fetch", "--quiet", "--no-tags", remote, "+"+pendingRef+":refs/release-cut/pending"); err != nil {
		return "", pendingFile{}, err
	}
	f, err := readPending(g, at)
	return at, f, err
}

// pushError judges a refused push of ref that expected the remote's ref at parent: nil when
// another writer moved the ref first (the caller reads again), else the real error, with the
// remote and the whole ref.
func pushError(g gitRepo, remote, ref, parent string, perr error) error {
	refs, err := remoteRefs(g, remote, ref)
	if err != nil {
		return fmt.Errorf("push to %s %s: %v; reading %s again: %v", remote, ref, perr, ref, err)
	}
	if refs[ref] != parent {
		return nil
	}
	return fmt.Errorf("push to %s %s refused while %s still points at %q: %v", remote, ref, ref, parent, perr)
}

// writePending pushes a child of parent whose pins.jsonl is text, without force: a push refused
// because another writer moved release/pending first returns false; any other refusal is an error.
// sign signs the commit with the checkout's key and makes it as releaseWriter (the release
// writer's writes); without it the commit is the caller's, as its workflow configures it.
func writePending(g gitRepo, remote, parent, text, message string, sign bool) (string, bool, error) {
	blob, err := g.input(text, "hash-object", "-w", "--stdin")
	if err != nil {
		return "", false, err
	}
	tree, err := g.input("100644 blob "+blob+"\t"+pinsFile+"\n", "mktree")
	if err != nil {
		return "", false, err
	}
	args := []string{tree, "-m", message}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	var commit string
	if sign {
		commit, err = g.commitTree(append(args, "-S")...)
	} else {
		commit, err = g.line(append([]string{"commit-tree"}, args...)...)
	}
	if err != nil {
		return "", false, err
	}
	if _, perr := g.run("push", "--quiet", remote, commit+":"+pendingRef); perr != nil {
		return commit, false, pushError(g, remote, pendingRef, parent, perr)
	}
	return commit, true, nil
}

// appendPins is the compare-and-swap of the image writers: read release/pending, append one line
// per pin, push without force; a push refused because another writer moved first reads and
// appends again. No merge and no cherry-pick of main. A line that does not read is kept as it is
// and reported on stderr: the writer's own pins land regardless.
func appendPins(g gitRepo, remote string, entries []pin, message string, attempts int, stderr io.Writer) (string, error) {
	for attempt := 1; attempt <= attempts; attempt++ {
		at, f, err := fetchPending(g, remote)
		if err != nil {
			return "", err
		}
		say(stderr, "%s", f.report())
		add := unheld(f.pins, entries)
		if len(add) == 0 && at != "" {
			return at, nil // a re-run: every value is held already
		}
		lines := append([]string(nil), f.lines...)
		for _, p := range add {
			data, err := json.Marshal(p)
			if err != nil {
				return "", err
			}
			lines = append(lines, string(data))
		}
		commit, ok, err := writePending(g, remote, at, joinLines(lines), message, false)
		if err != nil {
			return "", err
		}
		if ok {
			return commit, nil
		}
	}
	return "", fmt.Errorf("another writer moved %s during each of %d attempt(s)", pendingRef, attempts)
}

// unheld is the entries that are not already the newest held entry of their line from the same
// source commit: a re-run of the same image workflow holds nothing twice.
func unheld(list, entries []pin) []pin {
	sorted := append([]pin(nil), list...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Time < sorted[j].Time })
	newest := map[[2]string]pin{}
	for _, p := range sorted {
		newest[[2]string{p.Site, p.Key}] = p
	}
	var add []pin
	for _, p := range entries {
		if n, ok := newest[[2]string{p.Site, p.Key}]; ok && n.Value == p.Value && n.Source == p.Source {
			continue
		}
		add = append(add, p)
	}
	return add
}

// due splits the held pins into those written by the time of the cut and those written after
// it: the cut applies the first and leaves the second to the next cut, so a re-run of the same
// cut never makes a second commit. An entry whose time does not read is due.
func due(list []pin, cutTime string) (now, later []pin) {
	at, err := time.Parse(timeLayout, cutTime)
	for _, p := range list {
		t, perr := time.Parse(time.RFC3339, p.Time)
		if err == nil && perr == nil && t.After(at) {
			later = append(later, p)
			continue
		}
		now = append(now, p)
	}
	return now, later
}

// dropPins removes from release/pending the entries the cut read (applied, or skipped and
// reported in the cut's message), keeping every other line in its order. A failure is reported,
// not an error: the apply is idempotent, so the next cut applies the same entries again and moves
// nothing.
func dropPins(o cutOptions, g gitRepo, read []pin) {
	if o.dry || len(read) == 0 {
		return
	}
	err := o.step("reset")
	for attempt := 1; err == nil && attempt <= o.attempts; attempt++ {
		var at string
		var f pendingFile
		if at, f, err = fetchPending(g, o.remote); err != nil {
			break
		}
		text, n := f.without(read)
		if at == "" || n == 0 {
			return // nothing of what the cut read is held any more
		}
		var ok bool
		if _, ok, err = writePending(g, o.remote, at, text, fmt.Sprintf("chore(release): %d pin(s) applied by the cut %s [skip ci]", n, o.time), o.sign); err != nil {
			break
		}
		if ok {
			return
		}
	}
	if err == nil {
		err = fmt.Errorf("another writer moved %s during each attempt", pendingRef)
	}
	say(o.stderr, "batch: release/pending keeps the %d entries the cut applied (%v); the next cut applies them again and moves nothing\n", len(read), err)
}

var (
	// an image of ours by tag or by digest; a chart repository (oci://) is no image.
	imageRef = regexp.MustCompile(`(?:^|[^/\w.-])ghcr\.io/openova-io/[^\s"'@:]+(:[\w][\w.-]*)?(@sha256:[0-9a-f]{64})?`)
	// the image fields of a Kustomization.
	kustomizePin = regexp.MustCompile(`^\s*-?\s*(newTag|digest):\s*\S`)
)

// pinLine: the line names an image of ours by tag or digest.
func pinLine(line string) bool {
	if blankOrComment(line) {
		return false
	}
	if kustomizePin.MatchString(line) {
		return true
	}
	for _, m := range imageRef.FindAllStringSubmatch(body(line), -1) {
		if m[1] != "" || m[2] != "" {
			return true
		}
	}
	return false
}

var (
	// the tag of an image whose name is a key beside it (Helm values: repository + tag).
	tagKey = regexp.MustCompile(`^\s*(?:-\s+)?tag:\s*\S`)
	// a key beside the tag that names an image of ours without its tag.
	ourImageKey = regexp.MustCompile(`^\s*(?:-\s+)?(?:image|repository):\s*["']?ghcr\.io/openova-io/[^\s"'@:]+["']?\s*$`)
)

// keyColumn is where the key of a line starts: a list item's dash is not part of it.
func keyColumn(l string) int {
	t := strings.TrimLeft(l, " \t")
	if rest, ok := strings.CutPrefix(t, "- "); ok {
		return len(l) - len(strings.TrimLeft(rest, " "))
	}
	return indent(l)
}

// pinLines says for each line whether it is a pin: a line that names an image of ours by tag or
// digest (pinLine), or a `tag:` key whose block holds, at the same column, an `image:` or
// `repository:` key naming an image of ours (the image is named on one line, its tag on the next).
func pinLines(lines []string) []bool {
	out := make([]bool, len(lines))
	for i, raw := range lines {
		l := strings.TrimRight(raw, "\r\n")
		out[i] = pinLine(l) || (tagKey.MatchString(l) && besideOurImage(lines, i))
	}
	return out
}

// besideOurImage: the mapping that holds line i holds, as another key of it, one naming an image
// of ours. The mapping is the lines whose key starts at line i's column, from the list item or
// parent that opens it to the first line left of that column; a deeper line is a key's value.
func besideOurImage(lines []string, i int) bool {
	at := func(j int) string { return strings.TrimRight(lines[j], "\r\n") }
	col := keyColumn(at(i))
	// up to the line that opens the mapping: line i itself when it is a list item.
	for j := i - 1; j >= 0 && indent(at(i)) == col; j-- {
		l := at(j)
		if blankOrComment(l) || (indent(l) >= col && keyColumn(l) != col) {
			continue // a value of a key above
		}
		if keyColumn(l) != col {
			break // the parent
		}
		if ourImageKey.MatchString(l) {
			return true
		}
		if indent(l) < col {
			break // the list item that opens the mapping
		}
	}
	for j := i + 1; j < len(lines); j++ {
		l := at(j)
		if blankOrComment(l) || (indent(l) >= col && keyColumn(l) != col) {
			continue
		}
		if keyColumn(l) != col || indent(l) < col {
			break // left of the mapping, or the next list item
		}
		if ourImageKey.MatchString(l) {
			return true
		}
	}
	return false
}

// directPin: a manifest of the kit (clusters/_template) that names an image of ours directly,
// with no chart version between it and a Sovereign that follows main.
func directPin(site, content string) bool {
	if !strings.HasPrefix(site, kitRoot) || (path.Ext(site) != ".yaml" && path.Ext(site) != ".yml") {
		return false
	}
	for _, pin := range pinLines(splitLines(content)) {
		if pin {
			return true
		}
	}
	return false
}

// directPinClass is the class on a checkout: every direct-pin manifest under clusters/_template.
func directPinClass(root string) ([]string, error) {
	var class []string
	err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(kitRoot)), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(filepath.Clean(p))
		if err != nil {
			return err
		}
		if site := filepath.ToSlash(rel); directPin(site, string(data)) {
			class = append(class, site)
		}
		return nil
	})
	return class, err
}

func runDirectPins(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("direct-pins", flag.ContinueOnError)
	fl.SetOutput(stderr)
	repo := fl.String("repo", ".", "the checkout")
	if err := fl.Parse(args); err != nil || fl.NArg() != 0 {
		return 2
	}
	class, err := directPinClass(*repo)
	if err != nil {
		say(stderr, "direct-pins: %v\n", err)
		return 2
	}
	for _, site := range class {
		say(stdout, "%s\n", site)
	}
	return 0
}

// movedPins is the entries of the moved lines of the paths: HEAD against the index. Only a version
// value of a line may move; a new, removed or re-shaped file is refused.
func movedPins(g gitRepo, paths []string, source, at string) (held, direct []pin, err error) {
	if _, err := g.run(append([]string{"add", "--"}, paths...)...); err != nil {
		return nil, nil, err
	}
	out, err := g.run(append([]string{"diff", "--cached", "--name-status", "--no-renames", "HEAD", "--"}, paths...)...)
	if err != nil {
		return nil, nil, err
	}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.SplitN(l, "\t", 2)
		if len(f) != 2 {
			continue
		}
		if f[0] != "M" {
			return nil, nil, refuse("%s: the writer may only move a value of a line (status %s)", f[1], f[0])
		}
		site := f[1]
		old, err := g.run("cat-file", "blob", "HEAD:"+site)
		if err != nil {
			return nil, nil, err
		}
		now, err := g.run("cat-file", "blob", ":"+site)
		if err != nil {
			return nil, nil, err
		}
		ol, nl := splitLines(old), splitLines(now)
		if len(ol) != len(nl) {
			return nil, nil, refuse("%s: the writer changed the number of lines; only a value of a line may move", site)
		}
		keys := lineKeys(nl)
		kit, pins := directPin(site, old), pinLines(ol)
		for i := range nl {
			from, value := strings.TrimRight(ol[i], "\r\n"), strings.TrimRight(nl[i], "\r\n")
			if from == value {
				continue
			}
			if masked(from) != masked(value) {
				return nil, nil, refuse("%s:%d: more than a version value moved: %q -> %q", site, i+1, from, value)
			}
			p := pin{Site: site, Key: keys[i], From: from, Value: value, Source: source, Time: at}
			if kit && pins[i] {
				direct = append(direct, p)
			} else {
				held = append(held, p)
			}
		}
	}
	return held, direct, nil
}

// builtAgain is the entry of a build that ended in the digest its line pins already: from and value
// are the same line, so a cut moves nothing, and the source says that the image holds the code of
// this commit (images.go reads it). The writer's message names the digest; without one there is no
// entry.
func builtAgain(g gitRepo, paths []string, message, source, at string) ([]pin, error) {
	digest := digestForm.FindString(message)
	if digest == "" {
		return nil, nil
	}
	files, err := g.run(append([]string{"ls-files", "--"}, paths...)...)
	if err != nil {
		return nil, err
	}
	var out []pin
	for _, site := range strings.Fields(files) {
		text, err := g.run("cat-file", "blob", "HEAD:"+site)
		if err != nil {
			return nil, err
		}
		lines := splitLines(text)
		keys := lineKeys(lines)
		for i, l := range lines {
			if l = strings.TrimRight(l, "\r\n"); !blankOrComment(l) && strings.Contains(body(l), digest) && !directPin(site, text) {
				out = append(out, pin{Site: site, Key: keys[i], From: l, Value: l, Source: source, Time: at})
			}
		}
	}
	return out, nil
}

// signing reads the checkout's SSH signing key; a commit that reaches main is signed with it.
func signing(g gitRepo) error {
	key, _ := g.line("config", "user.signingkey")
	format, _ := g.line("config", "gpg.format")
	if key == "" || format != "ssh" {
		return refuse("a commit to main is signed by the release writer: the checkout has no SSH signing key (git config gpg.format ssh, user.signingkey)")
	}
	return nil
}

// writeDirect pushes the direct pins of the kit to main at once, signed, on main's current head.
func writeDirect(g gitRepo, remote string, entries []pin, message string, attempts int, stderr io.Writer) (string, error) {
	if err := signing(g); err != nil {
		return "", err
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		if _, err := g.run("fetch", "--quiet", "--no-tags", remote, "+refs/heads/main:refs/release-cut/main"); err != nil {
			return "", err
		}
		head, err := g.line("rev-parse", "refs/release-cut/main")
		if err != nil {
			return "", err
		}
		commit, err := directCommit(g, head, entries, message, stderr)
		if err != nil || commit == head {
			return commit, err
		}
		_, perr := g.run("push", "--quiet", remote, commit+":refs/heads/main")
		if perr == nil {
			return commit, nil
		}
		if err := pushError(g, remote, "refs/heads/main", head, perr); err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("another writer moved refs/heads/main during each of %d attempt(s)", attempts)
}

func directCommit(g gitRepo, head string, entries []pin, message string, stderr io.Writer) (string, error) {
	tmp, err := os.MkdirTemp("", "release-cut-direct-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	wt := filepath.Join(tmp, "tree")
	if _, err := g.run("worktree", "add", "--detach", "--quiet", wt, head); err != nil {
		return "", err
	}
	defer func() { _, _ = g.run("worktree", "remove", "--force", wt) }()
	w := gitRepo{dir: wt}
	_, skipped, err := applyPins(wt, entries)
	if err != nil {
		return "", err
	}
	for _, s := range skipped {
		say(stderr, "hold: skipped on main: %s\n", s)
	}
	tree, changed, err := snapshot(w, head)
	if err != nil || !changed {
		return head, err
	}
	return w.line("commit-tree", "-S", tree, "-p", head, "-m", message)
}

// workflowRef is a workflow of this repository, alone or in the form of GITHUB_WORKFLOW_REF:
// <owner>/<repository>/.github/workflows/<file>@<ref>.
var workflowRef = regexp.MustCompile(`^(?:[^/@\s]+/[^/@\s]+/)?(\.github/workflows/[\w.-]+\.ya?ml)(?:@\S*)?$`)

func runHold(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("hold", flag.ContinueOnError)
	fl.SetOutput(stderr)
	repo := fl.String("repo", ".", "the checkout the image workflow wrote its pins in")
	remote := fl.String("remote", "origin", "the remote that holds main and release/pending")
	message := fl.String("message", "", "the message of the commits")
	source := fl.String("source", "", "the commit the image was built from; a full SHA need not be in the checkout")
	workflow := fl.String("workflow", "", "the workflow that writes the pin, as GITHUB_WORKFLOW_REF names it")
	at := fl.String("time", time.Now().UTC().Format(time.RFC3339), "the time the pins are held, RFC 3339")
	attempts := fl.Int("attempts", 5, "how often a refused push reads and writes again")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *message == "" || fl.NArg() == 0 || *attempts < 1 {
		say(stderr, "hold: -message and at least one path are needed, -attempts at least 1\n")
		return 2
	}
	if *source == "" {
		say(stderr, "hold: -source is needed: a pin that does not say which commit its image was built from cannot be judged at the cut\n")
		return 2
	}
	writer := workflowRef.FindStringSubmatch(*workflow)
	if writer == nil {
		say(stderr, "hold: -workflow is needed, the workflow that writes the pin (.github/workflows/<file>), not %q: a pin that is refused at the cut is written again by it\n", *workflow)
		return 2
	}
	g := gitRepo{dir: *repo}
	src, err := g.line("rev-parse", *source)
	if err != nil {
		say(stderr, "hold: %v\n", err)
		return 2
	}
	held, direct, err := movedPins(g, fl.Args(), src, *at)
	if err == nil && len(held)+len(direct) == 0 {
		held, err = builtAgain(g, fl.Args(), *message, src, *at)
	}
	if err == nil && len(held)+len(direct) == 0 {
		say(stderr, "hold: nothing to hold\n")
		return 0
	}
	for i := range held {
		held[i].Workflow = writer[1]
	}
	var sha string
	if err == nil && len(held) > 0 {
		if sha, err = appendPins(g, *remote, held, *message, *attempts, stderr); err == nil {
			say(stdout, "%s %s\n", sha, pendingRef)
		}
	}
	if err == nil && len(direct) > 0 {
		text := strings.TrimRight(*message, "\n") + "\n\n" + sourceTrailer + ": " + src + "\n" + workflowTrailer + ": " + writer[1] + "\n"
		if sha, err = writeDirect(g, *remote, direct, text, *attempts, stderr); err == nil {
			say(stdout, "%s refs/heads/main\n", sha)
		}
	}
	if err != nil {
		say(stderr, "hold: %v\n", err)
		var r refusal
		if errors.As(err, &r) {
			return 1
		}
		return 2
	}
	return 0
}

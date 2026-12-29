package firstboot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The boot menu decides whether the machine comes back after its restart, and
// its owner may have no console. So a new menu is taken only when the entry
// that starts by default starts the running kernel with every word it runs
// with now, and nothing but kernelWord beside them; the old menu is kept
// beside it. Everything this file does not understand is a refusal.

// menuItem is one entry of the menu, or a menu inside it.
type menuItem struct {
	title, id string
	sub       bool
	items     []*menuItem // of a menu
	lines     []string    // of an entry
}

var (
	menuHead     = regexp.MustCompile(`^(menuentry|submenu)\s+(?:'([^']*)'|"([^"]*)"|(\S+))`)
	menuID       = regexp.MustCompile(`(?:--id[ =]|\$menuentry_id_option\s)\s*['"]?([^'"\s{]+)`)
	menuDefault  = regexp.MustCompile(`^\s*set\s+default=["']?([^"']*?)["']?\s*$`)
	grubDevice   = regexp.MustCompile(`^\([^)]*\)`)
	hierarchyKey = "systemd.unified_cgroup_hierarchy="
)

// parseMenu reads the entries in their order.
func parseMenu(text string) []*menuItem {
	top := &menuItem{sub: true}
	open := []*menuItem{top}
	for _, l := range strings.Split(text, "\n") {
		s, now := strings.TrimSpace(l), open[len(open)-1]
		switch {
		case s == "}":
			if len(open) > 1 {
				open = open[:len(open)-1]
			}
		case strings.HasSuffix(s, "{") && !strings.HasPrefix(s, "#"):
			next := &menuItem{}
			if x := menuHead.FindStringSubmatch(s); x != nil && now.sub {
				next.title, next.sub = x[2]+x[3]+x[4], x[1] == "submenu"
				if id := menuID.FindStringSubmatch(s); id != nil {
					next.id = id[1]
				}
				now.items = append(now.items, next)
			}
			open = append(open, next)
		default:
			now.lines = append(now.lines, s)
		}
	}
	return top.items
}

// grubEnv is a value the boot program keeps between two starts.
func (m *machine) grubEnv(menu, key string) string {
	for _, p := range []string{path.Join(path.Dir(menu), "grubenv"), "/boot/grub2/grubenv", "/boot/grub/grubenv"} {
		if !m.exists(p) {
			continue
		}
		for _, l := range strings.Split(m.text(p), "\n") {
			if v, ok := strings.CutPrefix(l, key+"="); ok {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	return ""
}

// defaultEntry is the entry the machine starts when nobody is at its console.
func (m *machine) defaultEntry(menu, text string) (*menuItem, error) {
	if m.grubEnv(menu, "next_entry") != "" {
		return nil, errors.New("an entry is set for the next start only")
	}
	want := ""
	for _, l := range strings.Split(text, "\n") {
		x := menuDefault.FindStringSubmatch(l)
		if x == nil || strings.Contains(x[1], "next_entry") {
			continue
		}
		v := x[1]
		if v == "${saved_entry}" || v == "$saved_entry" {
			if v = m.grubEnv(menu, "saved_entry"); v == "" {
				v = "0"
			}
		}
		if strings.Contains(v, "$") || (want != "" && want != v) {
			return nil, errors.New("the entry that starts by default is not clear")
		}
		want = v
	}
	if want == "" {
		want = "0"
	}
	items := parseMenu(text)
	var found *menuItem
	for _, step := range strings.Split(want, ">") {
		found = nil
		n, err := strconv.Atoi(step)
		for i, x := range items {
			if (err == nil && i == n) || (err != nil && (x.title == step || x.id == step)) {
				found = x
				break
			}
		}
		if found == nil {
			return nil, fmt.Errorf("it has no entry %q, which starts by default", want)
		}
		items = found.items
	}
	if found.sub {
		return nil, fmt.Errorf("what starts by default (%q) is a menu, not an entry", want)
	}
	return found, nil
}

// hierarchyWord is the word of a kernel line that chooses the version of the
// control groups; "" leaves it to the system's default. The last one counts.
//
// The rule for the word: the menu decides the next start, and the running
// state decides only whether a restart is needed. So a machine is ready when
// it runs version 2 and its next start brings version 2 as well.
func hierarchyWord(words []string) string {
	last := ""
	for _, w := range words {
		if strings.HasPrefix(w, hierarchyKey) {
			last = w
		}
	}
	return last
}

// startsVersionTwo reads the word's value as systemd does.
func startsVersionTwo(word string) bool {
	v := strings.ToLower(strings.TrimPrefix(word, hierarchyKey))
	return slices.Contains([]string{"1", "yes", "y", "true", "t", "on"}, v)
}

// nextHierarchyWord is the hierarchyWord of the entry that starts by default.
func (m *machine) nextHierarchyWord() (string, error) {
	menu, err := m.menuFile()
	if err != nil {
		return "", err
	}
	entry, err := m.defaultEntry(menu, m.text(menu))
	if err != nil {
		return "", err
	}
	var words []string
	for _, l := range entry.lines {
		if w := strings.Fields(l); len(w) > 1 && strings.HasPrefix(w[0], "linux") {
			words = append(words, w[1:]...)
		}
	}
	return hierarchyWord(words), nil
}

// losesVersionTwo tells whether the machine runs version 2 only by a word that
// its menu lacks: after a removal without the restart it asks for, or when
// somebody typed the word for one start. Without a word on the running line
// version 2 is the system's default and stays.
func (m *machine) losesVersionTwo() bool {
	next, err := m.nextHierarchyWord()
	return err == nil && next == "" && hierarchyWord(strings.Fields(m.text("/proc/cmdline"))) != ""
}

// bootFile tells whether a file an entry names is there: the names begin at
// the file system of /boot, which may be the system's own.
func (m *machine) bootFile(p string) bool {
	p = grubDevice.ReplaceAllString(p, "")
	return strings.HasPrefix(p, "/") && (m.exists("/boot"+p) || (strings.HasPrefix(p, "/boot/") && m.exists(p)))
}

// lineWords are the words of a kernel line that must not change: all but the
// two the boot program adds itself and the one of this program.
func lineWords(words []string) []string {
	return slices.DeleteFunc(slices.Clone(words), func(w string) bool {
		return w == kernelWord || strings.HasPrefix(w, "BOOT_IMAGE=") || strings.HasPrefix(w, "initrd=")
	})
}

// missingFrom are the words of a that b lacks, each as often as it stands.
func missingFrom(a, b []string) []string {
	b = slices.Clone(b)
	var out []string
	for _, w := range a {
		if i := slices.Index(b, w); i >= 0 {
			b = slices.Delete(b, i, i+1)
		} else {
			out = append(out, w)
		}
	}
	return out
}

func consoles(words []string) []string {
	return slices.DeleteFunc(slices.Clone(words), func(w string) bool { return !strings.HasPrefix(w, "console=") })
}

// menuFault says why the text, as the menu file menu, would not start this
// system as it runs now, with kernelWord or without it; "" says that it would.
// Words that are new are a fault too, unless exact is false and the owner
// wrote them into /etc/default/grub himself.
func (m *machine) menuFault(menu, text string, word, exact bool) string {
	entry, err := m.defaultEntry(menu, text)
	if err != nil {
		return err.Error()
	}
	var kernel, initrd []string
	for _, l := range entry.lines {
		w := strings.Fields(l)
		switch {
		case len(w) > 1 && strings.HasPrefix(w[0], "linux"):
			if kernel != nil {
				return "the entry that starts by default names two kernels"
			}
			kernel = w[1:]
		case len(w) > 1 && strings.HasPrefix(w[0], "initrd"):
			initrd = append(initrd, w[1:]...)
		}
	}
	if kernel == nil {
		return "the entry that starts by default names no kernel"
	}
	now := strings.Fields(m.text("/proc/cmdline"))
	release := strings.TrimSpace(m.text("/proc/sys/kernel/osrelease"))
	image := path.Base(grubDevice.ReplaceAllString(kernel[0], ""))
	for _, w := range now {
		if v, ok := strings.CutPrefix(w, "BOOT_IMAGE="); ok && path.Base(v) != image {
			return "the entry that starts by default starts " + image + ", and the machine runs " + path.Base(v)
		}
		if v, ok := strings.CutPrefix(w, hierarchyKey); ok && w != kernelWord {
			return "the running kernel line sets " + hierarchyKey + v
		}
	}
	if release == "" || !strings.HasSuffix(image, "-"+release) {
		return "the entry that starts by default starts " + image + ", and the machine runs the kernel " + release
	}
	if initrd == nil {
		return "the entry that starts by default has no initrd"
	}
	for _, p := range append([]string{kernel[0]}, initrd...) {
		if !m.bootFile(p) {
			return "the entry that starts by default names " + p + ", which is not there"
		}
	}
	if slices.Contains(kernel, kernelWord) != word {
		return "its kernel line does not hold " + kernelWord + " as it should"
	}
	have, want := lineWords(kernel[1:]), lineWords(now)
	if lost := missingFrom(want, have); lost != nil {
		return "its kernel line lacks words the machine runs with (" + strings.Join(lost, " ") + "); write them into GRUB_CMDLINE_LINUX in /etc/default/grub"
	}
	extra := missingFrom(have, want)
	if !exact {
		extra = missingFrom(extra, strings.Fields(strings.NewReplacer(`"`, " ", `'`, " ").Replace(m.text("/etc/default/grub"))))
	}
	if extra != nil {
		return "its kernel line has words the machine does not run with (" + strings.Join(extra, " ") + "); restart the machine with them first, or take them out of /etc/default/grub"
	}
	if exact && !slices.Equal(consoles(have), consoles(want)) {
		return "its consoles stand in another order"
	}
	return ""
}

// errMenu marks a new boot menu that is not taken. The old one was not touched.
var errMenu = errors.New("the new boot menu would not start this system as it runs now, so the old menu stays")

// writeMenu lets the machine's own program write a new menu beside the old one
// and puts it in place only when nothing is wrong with it.
func (m *machine) writeMenu(ctx context.Context, rec *record, menu string, word bool) error {
	next := menu + ".kube-menu"
	defer func() { _ = os.Remove(m.path(next)) }()
	if err := m.run(ctx, m.menuProgram(), "-o", m.path(next)); err != nil {
		return fmt.Errorf("%w: %v", errMenu, err)
	}
	text, err := m.read(next)
	if err != nil {
		return err
	}
	if fault := m.menuFault(menu, text, word, word); fault != "" {
		return fmt.Errorf("%w: %s", errMenu, fault)
	}
	if word {
		if err := m.keepCopy(rec, menu); err != nil {
			return err
		}
	}
	return m.rewrite(menu, text)
}

func (m *machine) prepareKernelLine(ctx context.Context, _ machinePlan, rec *record) error {
	if m.exists("/sys/fs/cgroup/cgroup.controllers") && !m.losesVersionTwo() {
		return nil
	}
	menu, err := m.bootMenu()
	if err != nil {
		return err
	}
	if m.menuFault(menu, m.text(menu), true, true) == "" {
		return nil
	}
	if !slices.Contains(m.sourceWords(), kernelWord) {
		rec.KernelLine = true
	}
	rec.MenuBoot = m.bootID()
	if err := m.save(rec); err != nil {
		return err
	}
	if rec.KernelLine {
		if _, err := m.edit("/etc/default/grub", func(l string) string {
			if x := grubLine.FindStringSubmatch(l); x != nil {
				return `GRUB_CMDLINE_LINUX="` + x[1] + " " + kernelWord + `"`
			}
			return l
		}); err != nil {
			return err
		}
	}
	err = m.writeMenu(ctx, rec, menu, true)
	if !errors.Is(err, errMenu) {
		return err
	}
	// The menu is the old one: its source goes back as well.
	if rec.KernelLine {
		if uerr := m.dropKernelWord(); uerr != nil {
			return errors.Join(err, uerr)
		}
	}
	rec.KernelLine, rec.MenuBoot = false, ""
	return errors.Join(err, m.save(rec))
}

// sourceValue finds the value of the line key=value of the menu's source, the
// way a shell reads it: a remark behind it is none of it. Without such a value,
// or with a quote that is not closed on the line, it is not ok.
func sourceValue(l, key string) (from, to int, ok bool) {
	from = len(l) - len(strings.TrimLeft(l, " \t"))
	if !strings.HasPrefix(l[from:], key+"=") {
		return 0, 0, false
	}
	from += len(key) + 1
	var quote byte
	for i := from; i < len(l); i++ {
		switch c := l[i]; {
		case c == '\\' && quote != '\'':
			i++
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == ' ' || c == '\t' || c == ';':
			return from, i, true
		}
	}
	return from, len(l), quote == 0
}

// sourceWords are the words the menu's source gives to the kernel lines.
func (m *machine) sourceWords() []string {
	var out []string
	for _, l := range strings.Split(m.text("/etc/default/grub"), "\n") {
		for _, key := range []string{"GRUB_CMDLINE_LINUX", "GRUB_CMDLINE_LINUX_DEFAULT"} {
			if from, to, ok := sourceValue(l, key); ok {
				out = append(out, strings.Fields(strings.NewReplacer(`"`, " ", `'`, " ").Replace(l[from:to]))...)
			}
		}
	}
	return out
}

var kernelWordIn = regexp.MustCompile(`(?:^|[ \t"'])(` + regexp.QuoteMeta(kernelWord) + `)(?:$|[ \t"'])`)

// dropWord takes the word out of a value, with the one blank it came with.
func dropWord(v string) string {
	blank := func(i int) bool { return i >= 0 && i < len(v) && (v[i] == ' ' || v[i] == '\t') }
	for {
		x := kernelWordIn.FindStringSubmatchIndex(v)
		if x == nil {
			return v
		}
		from, to := x[2], x[3]
		if blank(from - 1) {
			from--
		} else if blank(to) {
			to++
		}
		v = v[:from] + v[to:]
	}
}

// dropKernelWord takes the word out of the menu's source, wherever the owner
// moved it, and leaves the rest of the line alone.
func (m *machine) dropKernelWord() error {
	_, err := m.edit("/etc/default/grub", func(l string) string {
		from, to, ok := sourceValue(l, "GRUB_CMDLINE_LINUX")
		if !ok {
			return l
		}
		return l[:from] + dropWord(l[from:to]) + l[to:]
	})
	return err
}

// undoKernelLine takes the word out again and tells whether the next start
// goes without it. A menu that cannot be written is a finding, not a stop: with
// the word the machine starts as it runs.
func (m *machine) undoKernelLine(ctx context.Context, f *findings, rec *record) (bool, error) {
	if !rec.KernelLine {
		return false, nil
	}
	if err := m.dropKernelWord(); err != nil {
		return false, err
	}
	menu, err := m.menuFile()
	switch {
	case err != nil:
		menu = "/etc/default/grub"
	case !slices.Contains(strings.Fields(m.text(menu)), kernelWord):
		return true, nil
	case m.menuProgram() == "":
		err = errors.New("the program grub2-mkconfig is missing")
	default:
		if err = m.writeMenu(ctx, rec, menu, false); err == nil {
			return true, nil
		}
		if !errors.Is(err, errMenu) {
			return false, err
		}
	}
	f.add(foundLeft, findingStated, menu, "the boot menu may still hold the word "+kernelWord+", which this program had added, and it was not written: "+err.Error()+". With it the machine starts as it runs now",
		"when you want the word out: take it out of /etc/default/grub and write the menu anew with the machine's own program (grub2-mkconfig)")
	return false, nil
}

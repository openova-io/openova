package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// machine is what the start-up image can see of the server, read from the kernel's own files.
type machine struct {
	Kernel, Root string
	RootSeen     bool
	Disks        []string
	Cards        []string // storage and network cards on the PCI bus, with their driver
}

func look(root string) machine {
	read := func(parts ...string) string {
		raw, _ := os.ReadFile(filepath.Join(append([]string{root}, parts...)...))
		return strings.TrimSpace(string(raw))
	}
	m := machine{Kernel: read("proc/sys/kernel/osrelease")}
	for _, word := range strings.Fields(read("proc/cmdline")) {
		if v, ok := strings.CutPrefix(word, "root="); ok {
			m.Root = v
		}
	}
	_, err := os.Stat(filepath.Join(root, rootDevice(m.Root)))
	m.RootSeen = m.Root != "" && err == nil

	blocks, _ := filepath.Glob(filepath.Join(root, "sys/block/*"))
	for _, b := range blocks {
		name := filepath.Base(b)
		if strings.HasPrefix(name, "loop") || strings.HasPrefix(name, "ram") || strings.HasPrefix(name, "zram") {
			continue
		}
		sectors, _ := strconv.ParseInt(read("sys/block", name, "size"), 10, 64)
		m.Disks = append(m.Disks, strings.TrimSpace(fmt.Sprintf("%s %.1f GB %s", name, float64(sectors)*512/1e9, read("sys/block", name, "device/model"))))
	}
	cards, _ := filepath.Glob(filepath.Join(root, "sys/bus/pci/devices/*"))
	for _, c := range cards {
		slot := filepath.Base(c)
		file := func(name string) string { return read("sys/bus/pci/devices", slot, name) }
		kind := map[string]string{"0x01": "storage", "0x02": "network"}[head(file("class"), 4)]
		if kind == "" {
			continue
		}
		driver := "NO DRIVER"
		if to, err := os.Readlink(filepath.Join(c, "driver")); err == nil {
			driver = "driver " + filepath.Base(to)
		}
		m.Cards = append(m.Cards, fmt.Sprintf("%s card %s [%s:%s] %s", kind, slot,
			strings.TrimPrefix(file("vendor"), "0x"), strings.TrimPrefix(file("device"), "0x"), driver))
	}
	return m
}

// text is the report. again is the time until the machine starts itself again, 0 when it does not.
func (m machine) text(again time.Duration) string {
	found := "was NOT FOUND"
	if m.RootSeen {
		found = "is there, but the system on it did not start"
	}
	lines := []string{
		"", "==== THIS MACHINE DID NOT START ====",
		fmt.Sprintf("The root disk %s %s.", or(m.Root, "(the start line names none)"), found),
		"Disks: " + or(strings.Join(m.Disks, "; "), "none"),
	}
	lines = append(lines, m.Cards...)
	if len(m.Cards) == 0 {
		lines = append(lines, "No storage or network card is seen on the PCI bus.")
	}
	lines = append(lines, "Kernel "+m.Kernel+". A card without a driver, or no disk behind a card with one, is where to look.")
	if again > 0 {
		lines = append(lines, fmt.Sprintf("It starts itself again in %s.", again))
	}
	lines = append(lines, "==== END OF REPORT ====", "")
	// A console in raw mode needs both characters at the end of a line.
	return strings.Join(lines, "\r\n")
}

// rootDevice is the file of a root= word: UUID=x is /dev/disk/by-uuid/x.
func rootDevice(word string) string {
	kind, value, ok := strings.Cut(word, "=")
	if !ok {
		return word
	}
	return "/dev/disk/by-" + strings.ToLower(kind) + "/" + value
}

// consoles returns the consoles that take output, from /proc/consoles.
func consoles(list string) (out []string) {
	for line := range strings.Lines(list) {
		// ttyAMA0              -W- (EC  a)  204:64
		f := strings.Fields(line)
		if len(f) >= 2 && strings.Contains(f[1], "W") && !slices.Contains(out, f[0]) {
			out = append(out, f[0])
		}
	}
	return out
}

func head(s string, n int) string { return s[:min(n, len(s))] }

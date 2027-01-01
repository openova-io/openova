package suite

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The inner ports of a Gateway behind a firewall (ADR-0050, point 12): 8444 and
// 8081 of the shared one, 8445 and 8082 of the console's.
var innerPorts = []string{"8444", "8081", "8445", "8082"}

// TestWAF4FindsAnOpenInnerPort: a console Gateway behind its firewall listens on
// 8445 and 8082. WAF-4 dials both from outside, passes when they are refused, and
// fails when one connects: at an entry address, and at a node's own.
func TestWAF4FindsAnOpenInnerPort(t *testing.T) {
	repo := filepath.Join("..", "..", "..", "..", "..")
	for connects, want := range map[string]string{
		"": "", "198.51.100.7:8445": "WAF-4", "198.51.100.7:8082": "WAF-4", "192.0.2.10:8445": "WAF-4", "192.0.2.10:8082": "WAF-4",
	} {
		failed, reason := wafRun(t, &wafFake{impl: "coraza", ports: []any{8445, 8082}, connects: connects}, repo)
		if strings.Join(failed, ",") != want || want != "" && !strings.Contains(reason, connects+" connected") {
			t.Errorf("open %q: failed steps %v, errors %q; want %q", connects, failed, reason, want)
		}
	}
}

// TestNoPackOpensAnInnerPort: no file of a cloud pack's infrastructure names an
// inner port, so no firewall rule, load balancer or first-boot file of a pack
// opens one: a client that reached it would go past the firewall.
func TestNoPackOpensAnInnerPort(t *testing.T) {
	infra := os.DirFS("../../../../../infra")
	number := regexp.MustCompile(`\b\d{4,5}\b`)
	files, outer := 0, false
	err := fs.WalkDir(infra, "providers", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !slices.Contains([]string{".tf", ".tftpl", ".tpl", ".yaml", ".json"}, filepath.Ext(path)) {
			return err
		}
		text, err := fs.ReadFile(infra, path)
		if err != nil {
			return err
		}
		files++
		for i, line := range strings.Split(string(text), "\n") {
			for _, n := range number.FindAllString(line, -1) {
				outer = outer || n == "8443"
				if slices.Contains(innerPorts, n) {
					t.Errorf("infra/%s line %d names %s, an inner port of a Gateway: %s", path, i+1, n, strings.TrimSpace(line))
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !outer {
		t.Errorf("%d files read and none names 8443, which the packs open: the test reads the wrong files", files)
	}
}

package main

import (
	"go/build"
	"path/filepath"
	"strings"
	"testing"
)

// TestBinary_DoesNotLinkTheFrameRenderer walks the imports of this binary,
// as go/build reads them from the source with this platform's build
// constraints, through every package of the module it reaches: none is the
// frame renderer's package or the DevTools library it drives Chromium with
// (ACC-205). The renderer is its own Deployment with its own image; the
// controller calls it over HTTP and links neither.
func TestBinary_DoesNotLinkTheFrameRenderer(t *testing.T) {
	const module = "github.com/openova-io/openova/core/controllers/"
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	forbidden := func(path string) bool {
		return path == module+"access/internal/frame" || strings.HasPrefix(path, module+"access/internal/frame/") ||
			path == "github.com/chromedp/chromedp" || strings.HasPrefix(path, "github.com/chromedp/")
	}
	seen, walked := map[string]string{}, 0
	var walk func(path, from string)
	walk = func(path, from string) {
		if _, ok := seen[path]; ok {
			return
		}
		seen[path] = from
		if forbidden(path) {
			chain := []string{path}
			for p := from; p != ""; p = seen[p] {
				chain = append(chain, p)
			}
			t.Errorf("the controller binary links %s: %s", path, strings.Join(chain, " <- "))
			return
		}
		if !strings.HasPrefix(path, module) {
			return
		}
		p, err := build.Default.ImportDir(filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(path, module))), 0)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		walked++
		for _, imp := range p.Imports {
			walk(imp, path)
		}
	}
	walk(module+"access/cmd", "")
	// The walk reaches the packages the binary is made of: the broker, which
	// calls the renderer, among them.
	if _, ok := seen[module+"access/internal/broker"]; !ok || walked < 5 {
		t.Fatalf("the walk read %d packages of the module and did not reach the broker: %v", walked, seen)
	}
}

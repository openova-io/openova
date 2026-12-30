// cloudinit_embedded_registry_test.go - SOV-136: the nodes of a region share
// the images they hold.
//
// When one worker is drained, its Pods are created again on other nodes, and
// every image those nodes do not hold is pulled. After the cutover a node may
// pull only from the Sovereign's own registry, so a Pod of the registry's own
// pull path (its front, say) that lands on a node without its image waits
// forever, and every Pod behind it waits too, while the drained node, back
// within minutes, still holds every image they need.
//
// k3s carries a distributed registry mirror (Spegel): with --embedded-registry
// on the server, every node of the cluster serves the images of its containerd
// store to the other nodes (a client certificate of the cluster CA, a
// preshared key of the server), and containerd asks those peers first for
// every name that has an entry in registries.yaml, and the configured
// endpoints after them. An image that no node holds still comes from the
// region's registry.
//
// These tests hold the four facts that make it work:
//  1. the one k3s server line of first boot passes --embedded-registry, once,
//     and keeps --disable-default-registry-endpoint (the mirror adds a source,
//     it never brings the public fallback back);
//  2. no worker template passes it (an agent refuses the flag; agents take the
//     setting from the server);
//  3. the k3s release every provider pins has the flag (it arrived in
//     v1.29.1);
//  4. the registries.yaml a pack builds has the wildcard entry "*", so every
//     name is shared, not only the listed ones; and a pack that builds none is
//     named in packsWithoutRegistryMap with its reason, never skipped.
package provisioner

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const embeddedRegistryFlag = "--embedded-registry"

// readProviderFile reads one file of infra/providers.
func readProviderFile(t *testing.T, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(filepath.Dir(modulePath(t)), rel)))
	if err != nil {
		t.Fatalf("read infra/providers/%s: %v", rel, err)
	}
	return string(raw)
}

// providerGlob lists the files of infra/providers that match pattern,
// relative to infra/providers.
func providerGlob(t *testing.T, pattern string) []string {
	t.Helper()
	dir := filepath.Dir(modulePath(t))
	found, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		t.Fatalf("glob %s: %v", pattern, err)
	}
	var rel []string
	for _, f := range found {
		r, err := filepath.Rel(dir, f)
		if err != nil {
			t.Fatalf("rel %s: %v", f, err)
		}
		rel = append(rel, r)
	}
	return rel
}

// codeLines drops the comment lines, as the provider modules do before the
// render goes to the cloud (the pattern ^[ ]*#( |$)).
func codeLines(text string) []string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		s := strings.TrimLeft(l, " ")
		if s == "#" || strings.HasPrefix(s, "# ") {
			continue
		}
		out = append(out, l)
	}
	return out
}

// serverFlags returns the words of INSTALL_K3S_EXEC="server ..." of every
// code line of text that starts k3s as a server.
func serverFlags(text string) [][]string {
	var lines [][]string
	for _, l := range codeLines(text) {
		_, rest, ok := strings.Cut(l, `INSTALL_K3S_EXEC="server `)
		if !ok {
			continue
		}
		value, _, _ := strings.Cut(rest, `"`)
		lines = append(lines, strings.Fields(value))
	}
	return lines
}

func count(words []string, w string) int {
	n := 0
	for _, x := range words {
		if x == w {
			n++
		}
	}
	return n
}

// TestEmbeddedRegistry_ServerLineEnablesIt: fact 1.
func TestEmbeddedRegistry_ServerLineEnablesIt(t *testing.T) {
	tpl := readProviderFile(t, filepath.Join("_shared", "cloudinit-control-plane.tftpl"))
	lines := serverFlags(tpl)
	if len(lines) != 1 {
		t.Fatalf("SOV-136: the shared control-plane template must start k3s as a server on exactly one line, found %d", len(lines))
	}
	words := lines[0]
	if n := count(words, embeddedRegistryFlag); n != 1 {
		t.Errorf("SOV-136: the k3s server line must pass %s exactly once (found %d): without it no node serves its images to the others, and a Pod a drain moves waits on the registry", embeddedRegistryFlag, n)
	}
	if n := count(words, "--disable-default-registry-endpoint"); n != 1 {
		t.Errorf("SOV-136: the k3s server line must keep --disable-default-registry-endpoint exactly once (found %d): the shared mirror adds the peers, it never brings back the public fallback (SOV-132)", n)
	}
	n := 0
	for _, l := range codeLines(tpl) {
		n += strings.Count(l, "embedded-registry")
	}
	if n != 1 {
		t.Errorf("SOV-136: embedded-registry must occur on the server line only, once, in the code of the template (found %d): no k3s config file may set it a second time", n)
	}
}

// TestEmbeddedRegistry_NoAgentLineCarriesIt: fact 2.
func TestEmbeddedRegistry_NoAgentLineCarriesIt(t *testing.T) {
	workers := providerGlob(t, filepath.Join("*", "cloudinit-worker.tftpl"))
	if len(workers) < 2 {
		t.Fatalf("SOV-136: expected a worker template for every provider under infra/providers, found %v", workers)
	}
	for _, w := range workers {
		text := readProviderFile(t, w)
		if !regexp.MustCompile(`(?m)\bagent\b`).MatchString(strings.Join(codeLines(text), "\n")) {
			t.Errorf("SOV-136: %s does not start a k3s agent", w)
		}
		for _, l := range codeLines(text) {
			if strings.Contains(l, "embedded-registry") {
				t.Errorf("SOV-136: %s passes embedded-registry to a k3s agent, which refuses it; agents take the setting from the server", w)
			}
		}
	}
}

// TestEmbeddedRegistry_PinnedK3sHasTheFlag: fact 3.
func TestEmbeddedRegistry_PinnedK3sHasTheFlag(t *testing.T) {
	block := regexp.MustCompile(`(?s)variable "k3s_version" \{.*?\n  default *= *"v(\d+)\.(\d+)\.(\d+)\+k3s\d+"`)
	files := providerGlob(t, filepath.Join("*", "variables.tf"))
	pinned := 0
	for _, f := range files {
		text := readProviderFile(t, f)
		if !strings.Contains(text, `variable "k3s_version"`) {
			continue
		}
		m := block.FindStringSubmatch(text)
		if m == nil {
			t.Errorf("SOV-136: %s declares k3s_version without a default of the form vX.Y.Z+k3sN", f)
			continue
		}
		pinned++
		major, _ := strconv.Atoi(m[1])
		minor, _ := strconv.Atoi(m[2])
		patch, _ := strconv.Atoi(m[3])
		if major*1000000+minor*1000+patch < 1029001 {
			t.Errorf("SOV-136: %s pins k3s v%s.%s.%s, older than v1.29.1, the first release with %s", f, m[1], m[2], m[3], embeddedRegistryFlag)
		}
	}
	if pinned < 2 {
		t.Errorf("SOV-136: expected the k3s pin of every provider under infra/providers, found %d", pinned)
	}
}

// packsWithoutRegistryMap names every pack whose module builds no
// registries.yaml, with the reason. The workers of such a pack have no mirror
// and no login: they share no image with their peers, and a Pod there pulls a
// private image only with its own Secret (raw_manifest_pull_secret_test.go
// and tools/guards/cmd/pull-credentials hold that every first-party Pod names
// one).
var packsWithoutRegistryMap = map[string]string{
	"local": "the machines are containers of the test host, and the harness gives the body in registry_mirror_yaml",
}

var registryMapLocal = regexp.MustCompile(`(?m)^  registry_mirror_yaml_[a-z0-9]+ = jsonencode\(\{`)

// registryMirrorsTemplate builds the mirrors of every cloud's registries.yaml.
const registryMirrorsTemplate = "_shared/node-registry-mirrors.tftpl"

// registryMapProblem judges the main.tf of one pack: mirrors is the text of
// registryMirrorsTemplate, which a map may read; without is the pack's reason
// in packsWithoutRegistryMap, or "".
func registryMapProblem(mainTF, mirrors, without string) string {
	const wildcard = `{ "*" = { endpoint = [`
	loc := registryMapLocal.FindStringIndex(mainTF)
	switch {
	case loc == nil && without == "":
		return "builds no registries.yaml, so its nodes have no mirror and no login, and packsWithoutRegistryMap does not name it with a reason"
	case loc == nil:
		return ""
	case without != "":
		return "builds a registries.yaml: remove it from packsWithoutRegistryMap"
	}
	body, _, _ := strings.Cut(mainTF[loc[1]:], "\n  })\n")
	if strings.Contains(body, `/../`+registryMirrorsTemplate+`"`) {
		body = mirrors
	}
	if !strings.Contains(body, wildcard) {
		return "has no wildcard entry " + strconv.Quote(wildcard) + " in its registries.yaml: the peers share only the names that have an entry"
	}
	return ""
}

// TestEmbeddedRegistry_EveryNameIsMirrored: fact 4.
func TestEmbeddedRegistry_EveryNameIsMirrored(t *testing.T) {
	packs := map[string]bool{}
	mirrors := readProviderFile(t, registryMirrorsTemplate)
	for _, f := range providerGlob(t, filepath.Join("*", "main.tf")) {
		pack := filepath.Dir(f)
		packs[pack] = true
		without := packsWithoutRegistryMap[pack]
		if p := registryMapProblem(readProviderFile(t, f), mirrors, without); p != "" {
			t.Errorf("SOV-136: %s %s", f, p)
		} else if without != "" {
			t.Logf("SOV-136: %s builds no registries.yaml: %s", f, without)
		}
	}
	for pack := range packsWithoutRegistryMap {
		if !packs[pack] {
			t.Errorf("SOV-136: packsWithoutRegistryMap names %s, which is no pack of infra/providers", pack)
		}
	}
	if n := len(packs) - len(packsWithoutRegistryMap); n < 2 {
		t.Errorf("SOV-136: expected at least two packs that build a registries.yaml under infra/providers, found %d", n)
	}
}

// TestEmbeddedRegistry_APackWithoutAMapIsReported: fact 4 can fail.
func TestEmbeddedRegistry_APackWithoutAMapIsReported(t *testing.T) {
	const (
		none = "locals {\n  other = 1\n}\n"
		full = "locals {\n  registry_mirror_yaml_x = jsonencode({\n    mirrors = merge(\n      { \"*\" = { endpoint = [local.r] } },\n    )\n  })\n}\n"
		read = "locals {\n  registry_mirror_yaml_x = jsonencode({\n    mirrors = jsondecode(templatefile(\"${path.module}/../_shared/node-registry-mirrors.tftpl\", {}))\n  })\n}\n"
		tmpl = "${jsonencode(merge(\n  { \"*\" = { endpoint = [own] } },\n))}\n"
		bare = "locals {\n  registry_mirror_yaml_x = jsonencode({\n    mirrors = {}\n  })\n}\n"
	)
	for _, c := range []struct{ name, mainTF, mirrors, without, want string }{
		{"a pack without a map that nobody named", none, tmpl, "", "builds no registries.yaml"},
		{"a pack without a map, named", none, tmpl, "a reason", ""},
		{"a map with the wildcard", full, "", "", ""},
		{"a map that reads the template with the wildcard", read, tmpl, "", ""},
		{"a map that reads a template without it", read, "${jsonencode({})}\n", "", "has no wildcard entry"},
		{"a map without the wildcard", bare, tmpl, "", "has no wildcard entry"},
		{"a named pack that gained a map", full, tmpl, "a reason", "remove it from packsWithoutRegistryMap"},
	} {
		got := registryMapProblem(c.mainTF, c.mirrors, c.without)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

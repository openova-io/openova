package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The zips of the three stand-in packages and the digests of their indexes.
var (
	zWidget, dWidget = standIn("1", "2")
	zGadget, dGadget = standIn("3", "4")
	zRandom, dRandom = standIn("5", "6")
)

func standIn(amd, arm string) ([]zipFact, string) {
	zips := []zipFact{{platform: "linux/amd64", size: 11, sum: "sha256:" + strings.Repeat(amd, 64)}, {platform: "linux/arm64", size: 12, sum: "sha256:" + strings.Repeat(arm, 64)}}
	d, err := indexDigest(zips)
	if err != nil {
		panic(err)
	}
	return zips, d
}

// listed is the entry of a package in a pack's list, with the lines of its zips.
func listed(line string, zips []zipFact) string {
	line += "\n"
	for _, z := range zips {
		line += fmt.Sprintf("  %s %d %s\n", z.platform, z.size, z.sum)
	}
	return line
}

// tree is a repository the tests build: two packs (alpha, beta), their modules,
// lock files and lists, and the shared list as write-list.sh writes it.
type tree struct {
	t    *testing.T
	root string
}

func (tr tree) write(rel, text string) {
	tr.t.Helper()
	p := filepath.Join(tr.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		tr.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		tr.t.Fatal(err)
	}
}

func (tr tree) regenerate() {
	tr.t.Helper()
	if _, problems, err := writeList(tr.root, false); err != nil || len(problems) > 0 {
		tr.t.Fatalf("writeList: %v %v", err, problems)
	}
}

func lock(pins ...string) string {
	var b strings.Builder
	b.WriteString("# This file is maintained automatically by \"tofu init\".\n")
	for i := 0; i < len(pins); i += 2 {
		b.WriteString("\nprovider \"registry.opentofu.org/" + pins[i] + "\" {\n  version     = \"" + pins[i+1] + "\"\n  constraints = \"~> 1.0\"\n  hashes = [\n    \"zh:00\",\n")
		for _, z := range map[string][]zipFact{"acme/widget": zWidget, "acme/gadget": zGadget, "hashicorp/random": zRandom}[pins[i]] {
			b.WriteString("    \"zh:" + strings.TrimPrefix(z.sum, "sha256:") + "\",\n")
		}
		b.WriteString("  ]\n}\n")
	}
	return b.String()
}

func newTree(t *testing.T) tree {
	tr := tree{t: t, root: t.TempDir()}
	tr.write("infra/providers/alpha/pack.yaml", `apiVersion: catalyst.openova.io/v1alpha1
kind: ProviderPack
spec:
  tofuProviders:
    - source: registry.opentofu.org/acme/widget
    - source: registry.opentofu.org/hashicorp/random
  leakTokens: [alpha]
`)
	tr.write("infra/providers/alpha/versions.tf", `terraform {
  required_version = ">= 1.6.0"
  required_providers {
    # the widget API; "~> 9.0" in this comment is not read
    widget = {
      source  = "acme/widget"
      version = "~> 1.2"
    }
    random = {
      source  = "hashicorp/random"
      version = ">= 3.6, < 4.0"
    }
  }
}
`)
	tr.write("infra/providers/alpha/seal/main.tf", `terraform {
  required_providers {
    random = { source = "hashicorp/random", version = "~> 3.6" }
  }
}
`)
	// A test folder is not a module of the pack: what it requires is not judged.
	tr.write("infra/providers/alpha/tests/fixture.tf", `terraform {
  required_providers {
    other = { source = "acme/other", version = "= 0.0.1" }
  }
}
`)
	tr.write("infra/providers/alpha/.terraform.lock.hcl", lock("acme/widget", "1.4.0", "hashicorp/random", "3.9.1"))
	tr.write("infra/providers/alpha/"+packListName, "# alpha's packages\n\n"+listed("registry.opentofu.org/acme/widget 1.4.0 "+dWidget, zWidget)+listed("registry.opentofu.org/hashicorp/random 3.9.1 "+dRandom, zRandom))
	tr.write("infra/providers/beta/pack.yaml", "spec:\n  tofuProviders: [{source: registry.opentofu.org/acme/gadget}]\n")
	tr.write("infra/providers/beta/versions.tf", "terraform {\n  required_providers {\n    gadget = { source = \"acme/gadget\", version = \"!= 2.0.0, <= 2.1.0\" }\n  }\n}\n")
	tr.write("infra/providers/beta/.terraform.lock.hcl", lock("acme/gadget", "2.1.0"))
	tr.write("infra/providers/beta/"+packListName, listed("registry.opentofu.org/acme/gadget 2.1.0 "+dGadget, zGadget))
	tr.regenerate()
	return tr
}

func findings(t *testing.T, root string) []string {
	t.Helper()
	res, err := check(root)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	return res.findings
}

// wantFinding holds when exactly one finding holds every part.
func wantFinding(t *testing.T, got []string, parts ...string) {
	t.Helper()
	n := 0
	for _, f := range got {
		all := true
		for _, p := range parts {
			all = all && strings.Contains(f, p)
		}
		if all {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("want one finding with %q, got %d in %q", parts, n, got)
	}
}

func TestTofuProvidersTreePasses(t *testing.T) {
	tr := newTree(t)
	res, err := check(tr.root)
	if err != nil || len(res.findings) > 0 {
		t.Fatalf("check: %v %q", err, res.findings)
	}
	// alpha's module 2 and seal 1, beta 1; the test folder is left out.
	if res.listed != 3 || res.requirements != 4 || res.pins != 3 {
		t.Fatalf("listed %d, requirements %d, pins %d; want 3, 4, 3", res.listed, res.requirements, res.pins)
	}
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"check", "-root", tr.root}, &out, &errOut); code != 0 {
		t.Fatalf("check exit %d: %s %s", code, out.String(), errOut.String())
	}
	if code := run(context.Background(), []string{"list", "-check", "-root", tr.root}, &out, &errOut); code != 0 {
		t.Fatalf("list -check exit %d: %s", code, out.String())
	}
	have, _ := os.ReadFile(filepath.Join(tr.root, listPath))
	if !strings.HasPrefix(string(have), "# generated by bash "+writerScript) ||
		!strings.Contains(string(have), "  providers: |\n    registry.opentofu.org/acme/gadget 2.1.0 "+dGadget+"\n    registry.opentofu.org/acme/widget 1.4.0 "+dWidget+"\n    registry.opentofu.org/hashicorp/random 3.9.1 "+dRandom+"\n") {
		t.Fatalf("the list is not the sorted union of the packs' lists:\n%s", have)
	}
	if code := run(context.Background(), []string{"check", "-root", filepath.Join(tr.root, "absent")}, &out, &errOut); code != 2 {
		t.Fatalf("check of a tree that cannot be read: exit %d, want 2", code)
	}
}

func TestTofuProvidersConstraintUnmet(t *testing.T) {
	ops := []struct {
		c, v string
		ok   bool
	}{
		{"= 1.2.3", "1.2.3", true}, {"1.2.3", "1.2.4", false}, {"!= 1.2.3", "1.2.3", false}, {"!= 1.2.3", "1.2.4", true},
		{"> 1.2", "1.2.0", false}, {"> 1.2", "1.2.1", true}, {">= 1.2", "1.2.0", true}, {">= 1.2", "1.1.9", false},
		{"< 2", "1.9.9", true}, {"< 2", "2.0.0", false}, {"<= 2.0", "2.0.0", true}, {"<= 2.0", "2.0.1", false},
		{"~> 1.65", "1.91.0", true}, {"~> 1.65", "2.0.0", false}, {"~> 1.65", "1.64.9", false},
		{"~> 1.2.3", "1.2.9", true}, {"~> 1.2.3", "1.3.0", false}, {"~> 1", "1.9.0", true}, {"~> 1", "2.0.0", false},
		{">= 3.6, < 4.0", "3.9.1", true}, {">= 3.6, < 4.0", "4.0.0", false},
	}
	for _, o := range ops {
		terms, err := parseConstraint(o.c)
		v, _, verr := parseVersion(o.v)
		if err != nil || verr != nil || meets(v, terms) != o.ok {
			t.Errorf("%s meets %q: want %v (%v %v)", o.v, o.c, o.ok, err, verr)
		}
	}
	if _, err := parseConstraint(">= x.1"); err == nil {
		t.Errorf("a constraint with a version that is not a number was read")
	}

	tr := newTree(t)
	alpha := "infra/providers/alpha/versions.tf"
	tr.write(alpha, strings.Replace(readFile(t, tr.root, alpha), `version = "~> 1.2"`, `version = "~> 2.0"`, 1))
	wantFinding(t, findings(t, tr.root), alpha, "registry.opentofu.org/acme/widget", `"~> 2.0"`, "lists 1.4.0, which does not meet it")

	tr = newTree(t)
	tr.write("infra/providers/beta/versions.tf", "terraform {\n  required_providers {\n    gadget = { source = \"acme/gadget\", version = \"< 2.1\" }\n    extra  = \"~> 1.0\"\n  }\n}\n")
	got := findings(t, tr.root)
	wantFinding(t, got, "infra/providers/beta/versions.tf", "registry.opentofu.org/acme/gadget", `"< 2.1"`)
	wantFinding(t, got, "infra/providers/beta/versions.tf", "registry.opentofu.org/hashicorp/extra", "does not list it")
}

func TestTofuProvidersLockedVersionMissing(t *testing.T) {
	tr := newTree(t)
	tr.write("infra/providers/alpha/seal/.terraform.lock.hcl", lock("hashicorp/random", "3.9.2"))
	wantFinding(t, findings(t, tr.root), "infra/providers/alpha/seal/.terraform.lock.hcl pins registry.opentofu.org/hashicorp/random 3.9.2", "does not list that version")

	tr = newTree(t)
	tr.write("infra/providers/beta/.terraform.lock.hcl", lock("acme/gadget", "2.1.0", "acme/spare", "0.1.0"))
	wantFinding(t, findings(t, tr.root), "pins registry.opentofu.org/acme/spare 0.1.0")
}

func TestTofuProvidersPackSourceMissing(t *testing.T) {
	tr := newTree(t)
	tr.write("infra/providers/beta/pack.yaml", "spec:\n  tofuProviders:\n  - source: registry.opentofu.org/acme/gadget\n  - source: \"registry.opentofu.org/acme/sprocket\"\n  charts: []\n")
	wantFinding(t, findings(t, tr.root), "infra/providers/beta/pack.yaml names registry.opentofu.org/acme/sprocket", "does not list it")
}

func TestTofuProvidersDigestMalformed(t *testing.T) {
	for _, bad := range []string{
		"registry.opentofu.org/acme/gadget 2.1.0 sha256:2222",                 // a short digest
		"registry.opentofu.org/acme/gadget 2.1.0 " + strings.ToUpper(dGadget), // not lower-case hex
		"registry.opentofu.org/acme/gadget 2.1.0",                             // no digest
		"registry.opentofu.org/acme/gadget 2.1 " + dGadget,                    // a version of two parts
	} {
		tr := newTree(t)
		tr.write("infra/providers/beta/"+packListName, bad+"\n")
		wantFinding(t, findings(t, tr.root), "infra/providers/beta/"+packListName+":1:", "is not <registry.opentofu.org/namespace/type>")
	}
	tr := newTree(t)
	tr.write("infra/providers/beta/"+packListName, "registry.opentofu.org/acme/gadget 2.1.0 "+dGadget+"\nregistry.opentofu.org/acme/gadget 2.0.0 "+dGadget+"\n")
	wantFinding(t, findings(t, tr.root), "infra/providers/beta/"+packListName+":2:", "listed twice (first at line 1)")

	tr = newTree(t)
	text := readFile(t, tr.root, listPath)
	tr.write(listPath, strings.Replace(text, dGadget, "sha256:22", 1))
	got := findings(t, tr.root)
	wantFinding(t, got, listPath+":", "acme/gadget 2.1.0 sha256:22")
	wantFinding(t, got, "is not what "+writerScript+" writes")
}

// TestTofuProvidersListIsGenerated: rule L5, the shared list is the packs' union.
func TestTofuProvidersListIsGenerated(t *testing.T) {
	tr := newTree(t)
	tr.write(listPath, strings.Replace(readFile(t, tr.root, listPath), "random 3.9.1", "random 3.9.0", 1))
	wantFinding(t, findings(t, tr.root), "is not what "+writerScript+" writes")
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"list", "-check", "-root", tr.root}, &out, &errOut); code != 1 {
		t.Fatalf("list -check of a hand-edited list: exit %d, want 1", code)
	}
	if code := run(context.Background(), []string{"list", "-root", tr.root}, &out, &errOut); code != 0 || len(findings(t, tr.root)) != 0 {
		t.Fatalf("list did not write the list back: exit %d %q", code, findings(t, tr.root))
	}

	tr = newTree(t)
	tr.write("infra/providers/beta/"+packListName, "registry.opentofu.org/acme/gadget 2.1.0 "+dGadget+"\nregistry.opentofu.org/hashicorp/random 3.9.1 "+dGadget+"\n")
	wantFinding(t, findings(t, tr.root), "infra/providers/alpha/"+packListName+" lists registry.opentofu.org/hashicorp/random 3.9.1", "one source has one version and one digest")
	if _, problems, _ := writeList(tr.root, false); len(problems) != 1 {
		t.Fatalf("writeList wrote a list from packs that disagree: %q", problems)
	}
}

func readFile(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(filepath.Join(root, rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func blobOf(t *testing.T, dir, d string) []byte {
	t.Helper()
	return []byte(readFile(t, dir, filepath.Join("blobs", "sha256", strings.TrimPrefix(d, "sha256:"))))
}

func TestTofuProvidersPackIsDeterministic(t *testing.T) {
	zips := t.TempDir()
	z, err := writeStub(zips, "registry.opentofu.org/acme/widget", "1.4.0", "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(z) != "terraform-provider-widget_1.4.0_linux_amd64.zip" {
		t.Fatalf("stub name %s", z)
	}
	zr, err := zip.OpenReader(z)
	if err != nil || len(zr.File) != 1 || zr.File[0].Name != "terraform-provider-widget_v1.4.0" || zr.File[0].Mode()&0o111 == 0 {
		t.Fatalf("the stub is not one executable terraform-provider-widget_v1.4.0: %v", err)
	}
	_ = zr.Close()
	z2, _ := writeStub(t.TempDir(), "registry.opentofu.org/acme/widget", "1.4.0", "linux/amd64")
	if readFile(t, "/", z) != readFile(t, "/", z2) {
		t.Fatalf("two stubs of one version differ")
	}

	a, b := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	da, err := packLayout(a, "1.4.0", []string{z})
	if err != nil {
		t.Fatal(err)
	}
	db, err := packLayout(b, "1.4.0", []string{z})
	if err != nil || da != db || !digestRE.MatchString(da) {
		t.Fatalf("two runs: %s and %s (%v)", da, db, err)
	}
	tags, err := readLayout(a)
	if err != nil || len(tags) != 1 || tags["1.4.0"].Digest != da || tags["1.4.0"].ArtifactType != atProvider {
		t.Fatalf("the layout does not tag the index 1.4.0: %v %v", tags, err)
	}
	raw := blobOf(t, a, da)
	for _, banned := range []string{"annotations", "created", "org.opencontainers.image"} {
		if bytes.Contains(raw, []byte(banned)) {
			t.Fatalf("the index holds %q: %s", banned, raw)
		}
	}
	var idx manifest
	if err := json.Unmarshal(raw, &idx); err != nil || idx.MediaType != mtIndex || idx.ArtifactType != atProvider || len(idx.Manifests) != 1 {
		t.Fatalf("index: %s (%v)", raw, err)
	}
	md := idx.Manifests[0]
	if md.MediaType != mtManifest || md.ArtifactType != atProviderTarget || md.Platform == nil || md.Platform.OS != "linux" || md.Platform.Architecture != "amd64" {
		t.Fatalf("manifest descriptor: %+v", md)
	}
	raw = blobOf(t, a, md.Digest)
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil || m.ArtifactType != atProviderTarget || m.Config == nil || m.Config.MediaType != mtEmpty || len(m.Layers) != 1 || bytes.Contains(raw, []byte("annotations")) {
		t.Fatalf("manifest: %s (%v)", raw, err)
	}
	if m.Layers[0].MediaType != mtZip || m.Layers[0].Digest != digestOf([]byte(readFile(t, "/", z))) {
		t.Fatalf("the layer is not the zip as archive/zip: %+v", m.Layers[0])
	}

	if _, err := packLayout(filepath.Join(t.TempDir(), "c"), "1.5.0", []string{z}); err == nil {
		t.Fatalf("pack took a zip whose name gives another version")
	}
	if _, err := packLayout(a, "1.4.0", []string{z}); err == nil {
		t.Fatalf("pack wrote into a folder that is not empty")
	}
}

func TestTofuProvidersServeAnswersTheMirror(t *testing.T) {
	z, err := writeStub(t.TempDir(), "registry.opentofu.org/acme/widget", "1.4.0", "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "layout")
	index, err := packLayout(dir, "1.4.0", []string{z})
	if err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	ln, srv, err := startServe(map[string]string{"mirror/acme/widget": dir}, caFile)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	if !strings.HasPrefix(ln.Addr().String(), "127.0.0.1:") {
		t.Fatalf("serve listens on %s", ln.Addr())
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(readFile(t, "/", caFile))) {
		t.Fatalf("the CA file holds no certificate")
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	get := func(method, path string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, "https://"+ln.Addr().String()+path, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	if r, _ := get("GET", "/v2/"); r.StatusCode != 200 {
		t.Fatalf("/v2/: %d", r.StatusCode)
	}
	if r, b := get("GET", "/v2/mirror/acme/widget/tags/list"); r.StatusCode != 200 || !strings.Contains(string(b), `"tags":["1.4.0"]`) {
		t.Fatalf("tags: %d %s", r.StatusCode, b)
	}
	r, byTag := get("GET", "/v2/mirror/acme/widget/manifests/1.4.0")
	if r.StatusCode != 200 || r.Header.Get("Docker-Content-Digest") != index || r.Header.Get("Content-Type") != mtIndex || digestOf(byTag) != index {
		t.Fatalf("manifest by tag: %d %v", r.StatusCode, r.Header)
	}
	if r, _ := get("HEAD", "/v2/mirror/acme/widget/manifests/1.4.0"); r.StatusCode != 200 || r.Header.Get("Docker-Content-Digest") != index {
		t.Fatalf("HEAD manifest by tag: %d", r.StatusCode)
	}
	var idx manifest
	_ = json.Unmarshal(byTag, &idx)
	r, mb := get("GET", "/v2/mirror/acme/widget/manifests/"+idx.Manifests[0].Digest)
	if r.StatusCode != 200 || r.Header.Get("Content-Type") != mtManifest || digestOf(mb) != idx.Manifests[0].Digest {
		t.Fatalf("manifest by digest: %d %v", r.StatusCode, r.Header)
	}
	var m manifest
	_ = json.Unmarshal(mb, &m)
	if r, blob := get("GET", "/v2/mirror/acme/widget/blobs/"+m.Layers[0].Digest); r.StatusCode != 200 || string(blob) != readFile(t, "/", z) {
		t.Fatalf("blob: %d", r.StatusCode)
	}
	if r, _ := get("GET", "/v2/mirror/acme/other/tags/list"); r.StatusCode != 404 {
		t.Fatalf("a repository that is not served: %d", r.StatusCode)
	}
	if r, _ := get("GET", "/v2/mirror/acme/widget/manifests/9.9.9"); r.StatusCode != 404 {
		t.Fatalf("a tag that does not exist: %d", r.StatusCode)
	}
	if r, _ := get("GET", "/v2/mirror/acme/widget/blobs/sha256:"+strings.Repeat("0", 64)); r.StatusCode != 404 {
		t.Fatalf("a blob that does not exist: %d", r.StatusCode)
	}
}

// The digest check holds a list against is the one pack gives the zips, and the
// one of the index the workflow published for the first of these before.
func TestIndexDigestIsThatOfPack(t *testing.T) {
	random := []zipFact{
		{platform: "linux/amd64", size: 6528875, sum: "sha256:624fb6ed552abc34a5aaac41e76a373da65ac08e524b09b672f29c60e6ac896a"},
		{platform: "linux/arm64", size: 5922309, sum: "sha256:09aaf19b0d22726d2378e0e89fbbefc183494d7bd585759d6c4e69ba50951a2f"},
	}
	if d, err := indexDigest(random[:1]); err != nil || d != "sha256:20534f2f67c1cf6749f10eabeab642eae08deccf85bf532674fbf4c7e4a22c0e" {
		t.Errorf("the published index of one zip: %s %v", d, err)
	}
	var zips []string
	var facts []zipFact
	for _, on := range platforms {
		z, err := writeStub(t.TempDir(), "registry.opentofu.org/acme/widget", "1.4.0", on)
		if err != nil {
			t.Fatal(err)
		}
		b := readFile(t, "/", z)
		zips = append(zips, z)
		facts = append(facts, zipFact{platform: on, size: int64(len(b)), sum: digestOf([]byte(b))})
	}
	packed, err := packLayout(filepath.Join(t.TempDir(), "l"), "1.4.0", zips)
	if d, derr := indexDigest(facts); err != nil || derr != nil || d != packed {
		t.Errorf("pack gives %s, the list's lines %s (%v %v)", packed, d, err, derr)
	}
	if _, err := writeStub(t.TempDir(), "registry.opentofu.org/acme/widget", "1.4.0", "linux/riscv64"); err == nil {
		t.Error("a stub was written for a platform no machine has")
	}
}

// Rules L6 and L7: each platform has its zip or its reason, the digest is that
// of the zips, and a sum the lock file does not hold is not a published one.
func TestTofuProvidersZips(t *testing.T) {
	head := func(d string) string { return "registry.opentofu.org/acme/gadget 2.1.0 " + d }
	_, other := standIn("3", "7")
	otherZips, _ := standIn("3", "7")
	one, err := indexDigest(zGadget[:1])
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, list, want string }{
		{"both", listed(head(dGadget), zGadget), ""},
		{"no line for arm64", listed(head(one), zGadget[:1]), `names the platforms ["linux/amd64"]`},
		{"no lines", head(dGadget) + "\n", "names the platforms []"},
		{"one twice", listed(head(dGadget), append(zGadget[:2:2], zGadget[1])), "names the platforms"},
		{"arm64 with its reason", listed(head(one), zGadget[:1]) + "  linux/arm64 none its authors publish linux/amd64 alone\n", ""},
		{"arm64 without a reason", listed(head(one), zGadget[:1]) + "  linux/arm64 none\n", ":3: "},
		{"neither", head(one) + "\n  linux/amd64 none x\n  linux/arm64 none x\n", "a zip for at least one"},
		{"the digest of amd64 alone", listed(head(one), zGadget), "the index of its zips is " + dGadget},
		{"a sum the lock file lacks", listed(head(other), otherZips), "the lock file holds no published sum sha256:7777"},
		{"a line above every package", "  linux/arm64 none x\n" + listed(head(dGadget), zGadget), ":1: "},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr := newTree(t)
			tr.write("infra/providers/beta/"+packListName, c.list)
			tr.regenerate()
			got := findings(t, tr.root)
			if c.want == "" {
				if len(got) != 0 {
					t.Fatalf("findings %q", got)
				}
				return
			}
			wantFinding(t, got, "infra/providers/beta/"+packListName, c.want)
		})
	}
	tr := newTree(t)
	lines, problems, err := zipLines(tr.root)
	if err != nil || len(problems) != 0 || len(lines) != 6 || lines[1] != "registry.opentofu.org/acme/gadget 2.1.0 linux/arm64 12 "+zGadget[1].sum {
		t.Errorf("zips: %q %q %v", lines, problems, err)
	}
}

// A tag moves only to an index that keeps all of the published one and adds to it.
func TestTofuProvidersExtends(t *testing.T) {
	dir := t.TempDir()
	index := func(name string, zips ...zipFact) string {
		var descs []descriptor
		for _, z := range zips {
			_, d, err := target(z.platform, descriptor{MediaType: mtZip, Digest: z.sum, Size: z.size})
			if err != nil {
				t.Fatal(err)
			}
			descs = append(descs, d)
		}
		b, err := providerIndex(descs)
		if err != nil {
			t.Fatal(err)
		}
		tree{t: t, root: dir}.write(name, string(b))
		return filepath.Join(dir, name)
	}
	amd, both := index("amd", zWidget[0]), index("both", zWidget...)
	changed := index("changed", zGadget[0], zWidget[1])
	tree{t: t, root: dir}.write("text", "not an index")
	tree{t: t, root: dir}.write("empty", "{}")
	for _, c := range []struct {
		name, have, next string
		want             int
	}{
		{"arm64 is added", amd, both, 0},
		{"the same", both, both, 1},
		{"arm64 is taken away", both, amd, 1},
		{"arm64 is added and the other zip is another", amd, changed, 1},
		{"what is published is no index", filepath.Join(dir, "text"), both, 2},
		{"what is published holds nothing", filepath.Join(dir, "empty"), both, 2},
		{"no file", filepath.Join(dir, "absent"), both, 2},
	} {
		if got := run(context.Background(), []string{"extends", c.have, c.next}, io.Discard, io.Discard); got != c.want {
			t.Errorf("%s: exit %d, want %d", c.name, got, c.want)
		}
	}
}

// installAs does what tofu init does on a machine of platform on for a provider
// of an OCI mirror: the index at the version's tag, in it the one manifest of the
// provider for that platform, in that the one zip, held against its digest, and
// the zip's executable.
func installAs(get func(path string) (int, []byte), repo, ver, on string) (string, error) {
	read := func(kind, ref string, into *manifest) error {
		code, b := get("/v2/" + repo + "/" + kind + "/" + ref)
		if code != http.StatusOK {
			return fmt.Errorf("%s %s: %d", kind, ref, code)
		}
		if digestRE.MatchString(ref) && digestOf(b) != ref {
			return fmt.Errorf("%s %s has other bytes", kind, ref)
		}
		return json.Unmarshal(b, into)
	}
	var idx, m manifest
	if err := read("manifests", ver, &idx); err != nil {
		return "", err
	}
	if idx.MediaType != mtIndex || idx.ArtifactType != atProvider {
		return "", fmt.Errorf("%s:%s is no provider index", repo, ver)
	}
	at := ""
	for _, d := range idx.Manifests {
		if d.ArtifactType == atProviderTarget && d.Platform != nil && d.Platform.OS+"/"+d.Platform.Architecture == on {
			at = d.Digest
		}
	}
	if at == "" {
		return "", fmt.Errorf("%s %s has no package for %s", repo, ver, on)
	}
	if err := read("manifests", at, &m); err != nil {
		return "", err
	}
	if m.ArtifactType != atProviderTarget || len(m.Layers) != 1 || m.Layers[0].MediaType != mtZip {
		return "", fmt.Errorf("%s is not the manifest of one zip", at)
	}
	code, b := get("/v2/" + repo + "/blobs/" + m.Layers[0].Digest)
	if code != http.StatusOK || digestOf(b) != m.Layers[0].Digest {
		return "", fmt.Errorf("the zip %s: %d", m.Layers[0].Digest, code)
	}
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil || len(zr.File) != 1 {
		return "", fmt.Errorf("the zip does not hold one file (%v)", err)
	}
	f, err := zr.File[0].Open()
	if err != nil {
		return "", err
	}
	text, err := io.ReadAll(f)
	return string(text), errors.Join(err, f.Close())
}

// INF-642: every provider the packs of this repository list is installed from a
// local registry by an arm64 machine as by an amd64 one, unless its list says
// why it has none; the package of the amd64 zip alone, as it was published
// before, is not found there by the arm64 machine.
func TestEveryListedProviderInstallsOnBothPlatforms(t *testing.T) {
	root, err := repositoryRoot()
	if err != nil {
		t.Fatal(err)
	}
	packs, err := readPacks(root)
	if err != nil {
		t.Fatal(err)
	}
	lists, problems, err := packLists(root, packs)
	if err != nil || len(problems) != 0 {
		t.Fatalf("%q %v", problems, err)
	}
	repos := map[string]string{}
	type machine struct{ source, version, on, none string }
	var machines []machine
	seen := map[string]bool{}
	for _, p := range packs {
		facts, _, err := zipFacts(root, p.dir+"/"+packListName)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range lists[p.dir+"/"+packListName] {
			if seen[e.source] {
				continue
			}
			seen[e.source] = true
			none := map[string]string{}
			var zips []string
			for _, f := range facts[e.source] {
				none[f.platform] = f.none
				if f.none != "" {
					continue
				}
				z, err := writeStub(t.TempDir(), e.source, e.version.String(), f.platform)
				if err != nil {
					t.Fatal(err)
				}
				zips = append(zips, z)
			}
			repo := strings.TrimPrefix(e.source, "registry.opentofu.org/")
			repos[repo] = filepath.Join(t.TempDir(), "layout")
			if _, err := packLayout(repos[repo], e.version.String(), zips); err != nil {
				t.Fatalf("%s: %v", e.source, err)
			}
			for _, on := range platforms {
				machines = append(machines, machine{e.source, e.version.String(), on, none[on]})
			}
		}
	}
	z, err := writeStub(t.TempDir(), "registry.opentofu.org/acme/before", "1.0.0", "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	repos["acme/before"] = filepath.Join(t.TempDir(), "layout")
	if _, err := packLayout(repos["acme/before"], "1.0.0", []string{z}); err != nil {
		t.Fatal(err)
	}
	h := registry{repos: repos}
	get := func(path string) (int, []byte) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code, w.Body.Bytes()
	}
	if len(machines) == 0 {
		t.Fatal("the packs list no provider")
	}
	for _, m := range machines {
		text, err := installAs(get, strings.TrimPrefix(m.source, "registry.opentofu.org/"), m.version, m.on)
		switch {
		case m.none != "" && err == nil:
			t.Errorf("%s has a package for %s, which its list denies", m.source, m.on)
		case m.none == "" && (err != nil || !strings.Contains(text, m.source+" "+m.version+" for "+m.on+",")):
			t.Errorf("a machine of %s: %v %q", m.on, err, text)
		}
	}
	if _, err := installAs(get, "acme/before", "1.0.0", "linux/amd64"); err != nil {
		t.Error(err)
	}
	if _, err := installAs(get, "acme/before", "1.0.0", "linux/arm64"); err == nil || !strings.Contains(err.Error(), "has no package for linux/arm64") {
		t.Errorf("the package of one zip, as an arm64 machine: %v", err)
	}
}

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// repo is the root of the repository, seen from this package's folder.
const repo = "../../../.."

func realTable(t *testing.T) table {
	t.Helper()
	text, err := os.ReadFile("ceilings.txt")
	if err != nil {
		t.Fatal(err)
	}
	tab, problems := parseTable(string(text))
	if len(problems) > 0 {
		t.Fatalf("the table of the repository does not parse: %v", problems)
	}
	return tab
}

func mustTable(t *testing.T, text string) table {
	t.Helper()
	tab, problems := parseTable(text)
	if len(problems) > 0 {
		t.Fatalf("the fixture table does not parse: %v", problems)
	}
	return tab
}

func judge(tab table, provider, sizes string, files map[string][]byte) (int, string) {
	var out bytes.Buffer
	r := &report{out: &out}
	judgeRenders(r, tab, provider, sizes, files)
	return r.findings, out.String()
}

// pad is a render of n bytes that is plain.
func pad(n int) []byte { return []byte(strings.Repeat("#", n)) }

func TestTheTableOfTheRepositoryIsValid(t *testing.T) {
	tab := realTable(t)
	measured, err := measuredProviders(os.DirFS(repo))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"hetzner", "huawei", "aws"} {
		if _, ok := measured[p]; !ok {
			t.Fatalf("the providers with a worst case are %v, and hetzner, huawei and aws are three of them", sortedKeys(measured))
		}
	}
	if _, refused := measured["aws"].of(cpLabel); !refused {
		t.Fatalf("the worst-case data of aws does not refuse %q: %v", cpLabel, measured["aws"])
	}
	if problems := validate(tab, measured); len(problems) > 0 {
		t.Fatalf("the table of the repository is not valid: %v", problems)
	}
	var out, errw bytes.Buffer
	if code := run([]string{"-root", repo}, &out, &errw); code != 0 {
		t.Fatalf("exit %d, want 0\n%s%s", code, out.String(), errw.String())
	}
}

// Every ceiling of the repository holds a surface at it, and one byte more is
// one finding of the rule ceiling, for every surface alone.
func TestEveryCeilingHoldsAndOneByteMoreFails(t *testing.T) {
	tab := realTable(t)
	for _, provider := range []string{"hetzner", "huawei", "aws"} {
		at := func(over string) (string, map[string][]byte) {
			var sizes strings.Builder
			files := map[string][]byte{}
			for _, c := range tab.ceilings {
				if c.provider != provider {
					continue
				}
				n := c.bytes
				if c.label == over {
					n++
				}
				fmt.Fprintf(&sizes, "%s\t%d\t%d\n", c.label, n, c.limit)
				files[renderName(provider, c.label)] = pad(n)
			}
			return sizes.String(), files
		}
		sizes, files := at("")
		if n, out := judge(tab, provider, sizes, files); n != 0 {
			t.Fatalf("%s at its ceilings: %d findings, want 0\n%s", provider, n, out)
		}
		for _, c := range tab.ceilings {
			if c.provider != provider {
				continue
			}
			sizes, files := at(c.label)
			n, out := judge(tab, provider, sizes, files)
			if n != 1 || !strings.Contains(out, "FAIL ceiling") || !strings.Contains(out, "first boot may not grow") {
				t.Errorf("%s %q one byte over its ceiling: %d findings, want 1 of the rule ceiling\n%s", provider, c.label, n, out)
			}
		}
	}
}

const (
	cpLabel     = "control-plane, primary region (worst case)"
	workerLabel = "worker, primary region (worst case)"
	fixture     = "ceiling\tp\t" + cpLabel + "\t1000\t2000\n" +
		"ceiling\tp\t" + workerLabel + "\t500\t2000\n" +
		"ceiling\tq\t" + workerLabel + "\t500\t2000\n"
)

func TestRenders(t *testing.T) {
	tab := mustTable(t, fixture)
	cases := []struct {
		name  string
		sizes []string
		edit  func(files map[string][]byte)
		want  int
		rule  string
		text  string
	}{
		{name: "every surface at or under its ceiling", want: 0},
		{name: "a surface over its ceiling", sizes: []string{cpLabel + "\t1001\t2000", workerLabel + "\t400\t2000"}, edit: func(f map[string][]byte) { f[renderName("p", cpLabel)] = pad(1001) }, want: 1, rule: "ceiling", text: "1 above its ceiling 1000"},
		{name: "a measured surface with no row", sizes: []string{cpLabel + "\t900\t2000", workerLabel + "\t400\t2000", "control-plane, tertiary region (worst case)\t10\t2000"}, want: 2, rule: "ceiling", text: "10 bytes and no row in"},
		{name: "a limit that is not the row's limit", sizes: []string{cpLabel + "\t900\t3000", workerLabel + "\t400\t2000"}, want: 1, rule: "ceiling", text: "the size check holds it to the limit 3000"},
		{name: "a row that was not measured", sizes: []string{cpLabel + "\t900\t2000"}, want: 2, rule: "ceiling", text: "the size check did not measure the surface"},
		{name: "a surface measured twice", sizes: []string{cpLabel + "\t900\t2000", workerLabel + "\t400\t2000", workerLabel + "\t400\t2000"}, want: 1, rule: "ceiling", text: "the surface is measured twice"},
		{name: "a size line that is not three fields", sizes: []string{cpLabel + "\t900", workerLabel + "\t400\t2000"}, want: 3, rule: "ceiling"},
		{name: "a size that is not a number", sizes: []string{cpLabel + "\tmany\t2000", workerLabel + "\t400\t2000"}, want: 3, rule: "ceiling"},
		{name: "no surface measured", sizes: []string{}, want: 5, rule: "ceiling"},
		{name: "a render missing", edit: func(f map[string][]byte) { delete(f, renderName("p", cpLabel)) }, want: 1, rule: "render"},
		{name: "a render empty", sizes: []string{cpLabel + "\t0\t2000", workerLabel + "\t400\t2000"}, edit: func(f map[string][]byte) { f[renderName("p", cpLabel)] = nil }, want: 1, rule: "render"},
		{name: "a render whose size is not the measured size", edit: func(f map[string][]byte) { f[renderName("p", cpLabel)] = pad(899) }, want: 1, rule: "render"},
		{name: "a render that was not measured", edit: func(f map[string][]byte) { f[renderName("p", "control-plane, tertiary region (worst case)")] = pad(10) }, want: 1, rule: "render"},
		{name: "a render that is packed", edit: func(f map[string][]byte) {
			f[renderName("p", cpLabel)] = []byte(padTo("write_files:\n  - path: /x\n    encoding: gz+b64\n    content: H4sI\n", 900))
		}, want: 1, rule: "plain"},
		{name: "a render that decodes", edit: func(f map[string][]byte) {
			f[renderName("p", cpLabel)] = []byte(padTo("runcmd:\n  - echo H4sI | base64 -d | gunzip\n", 900))
		}, want: 1, rule: "decoder"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sizes := c.sizes
			if sizes == nil {
				sizes = []string{cpLabel + "\t900\t2000", workerLabel + "\t400\t2000"}
			}
			files := map[string][]byte{renderName("p", cpLabel): pad(900), renderName("p", workerLabel): pad(400)}
			if c.edit != nil {
				c.edit(files)
			}
			n, out := judge(tab, "p", strings.Join(sizes, "\n"), files)
			if n != c.want {
				t.Fatalf("%d findings, want %d\n%s", n, c.want, out)
			}
			if c.rule != "" && !strings.Contains(out, "FAIL "+c.rule+" ") {
				t.Fatalf("no finding of the rule %s\n%s", c.rule, out)
			}
			if !strings.Contains(out, c.text) {
				t.Fatalf("no finding says %q\n%s", c.text, out)
			}
		})
	}
}

func padTo(s string, n int) string { return s + strings.Repeat("#", n-len(s)) }

func TestRenderNameIsTheFileTheSizeCheckWrites(t *testing.T) {
	for label, want := range map[string]string{
		"control-plane, primary region (worst case)":            "huawei_control-plane_primary_region_worst_case.yaml",
		"control-plane, primary region, 6 regions (worst case)": "huawei_control-plane_primary_region_6_regions_worst_case.yaml",
		"worker, secondary region, 6 regions (worst case)":      "huawei_worker_secondary_region_6_regions_worst_case.yaml",
	} {
		if got := renderName("huawei", label); got != want {
			t.Errorf("renderName(huawei, %q) = %q, want %q", label, got, want)
		}
	}
}

func entryRender(entries string) string {
	return "#cloud-config\npackages:\n  - curl\nwrite_files:\n" + entries + "runcmd:\n  - echo done\nfinal_message: done\n"
}

// key44 is a seal key as the packs write it: 32 random bytes, 44 in b64.
var key44 = strings.Repeat("A", 43) + "="

func sealEntry(p, content string) string {
	return "  - path: " + p + "\n    owner: '100:1000'\n    permissions: '0400'\n    encoding: b64\n    content: " + content + "\n"
}

func runcmdRender(cmd string) string {
	return "#cloud-config\nwrite_files:\n  - path: /etc/x\n    content: |\n      plain\nruncmd:\n  - " + cmd + "\nfinal_message: done\n"
}

func TestPlain(t *testing.T) {
	allows := realTable(t).allows
	cases := []struct {
		name, render string
		want         int
		rule         string
	}{
		{"no encoding", entryRender("  - path: /etc/x\n    permissions: '0600'\n    content: |\n      plain\n"), 0, ""},
		{"text/plain", entryRender("  - path: /etc/x\n    encoding: text/plain\n    content: plain\n"), 0, ""},
		{"an empty encoding", entryRender("  - path: /etc/x\n    encoding: ''\n    content: plain\n"), 1, "plain"},
		{"an encoding with no value", entryRender("  - path: /etc/x\n    encoding:\n    content: plain\n"), 1, "plain"},
		{"gz+b64", entryRender("  - path: /etc/x\n    permissions: '0600'\n    encoding: gz+b64\n    content: H4sI\n"), 1, "plain"},
		{"gzip+base64 quoted", entryRender("  - path: /etc/x\n    encoding: \"gzip+base64\"\n    content: H4sI\n"), 1, "plain"},
		{"GZ+B64 on the dash line", entryRender("  - encoding: GZ+B64\n    path: /etc/x\n    content: H4sI\n"), 1, "plain"},
		{"gzip", entryRender("  - path: /etc/x\n    encoding: gzip\n    content: H4sI\n"), 1, "plain"},
		{"gz", entryRender("  - path: /etc/x\n    encoding: gz\n    content: H4sI\n"), 1, "plain"},
		{"b64+gzip", entryRender("  - path: /etc/x\n    encoding: 'b64+gzip'\n    content: H4sI\n"), 1, "plain"},
		{"base64", entryRender("  - path: /etc/x\n    encoding: base64\n    content: cGxhaW4=\n"), 1, "plain"},
		{"b64 outside the seal stage", entryRender("  - path: /etc/x\n    encoding: b64\n    content: cGxhaW4=\n"), 1, "plain"},
		{"b64 in the seal stage", entryRender("  - path: /run/catalyst-seal-stage/openbao-seal-1.key\n    permissions: '0600'\n    encoding: b64\n    content: cGxhaW4=\n"), 0, ""},
		{"gzip in the seal stage", entryRender("  - path: /run/catalyst-seal-stage/openbao-seal-1.key\n    encoding: gzip\n    content: H4sI\n"), 1, "plain"},
		{"b64 in the image form's seal folder", entryRender("  - path: /run/node-firstboot/seal/openbao-seal-0123456789abcdef.key\n    permissions: '0400'\n    encoding: b64\n    content: " + key44 + "\n"), 0, ""},
		{"a seal key in a flow entry", entryRender("  - {path: /run/node-firstboot/seal/openbao-seal-1.key, encoding: b64, content: cGxhaW4=}\n"), 0, ""},
		{"a seal key at the byte cap", entryRender(sealEntry("/run/catalyst-seal-stage/openbao-seal-1.key", key44)), 0, ""},
		{"a seal key one byte above the byte cap", entryRender(sealEntry("/run/catalyst-seal-stage/openbao-seal-1.key", key44+"A")), 1, "plain"},
		{"two seal keys above the byte cap together", entryRender(sealEntry("/run/node-firstboot/seal/openbao-seal-1.key", key44) + sealEntry("/run/node-firstboot/seal/openbao-seal-2.key", key44)), 1, "plain"},
		{"a seal key in each folder above the byte cap together", entryRender(sealEntry("/run/catalyst-seal-stage/openbao-seal-1.key", key44) + sealEntry("/run/node-firstboot/seal/openbao-seal-1.key", key44)), 1, "plain"},
		{"a seal key as a literal block", entryRender("  - path: /run/node-firstboot/seal/openbao-seal-1.key\n    encoding: b64\n    content: |\n      cGxhaW4=\n"), 1, "plain"},
		{"a seal key as a folded block", entryRender("  - path: /run/node-firstboot/seal/openbao-seal-1.key\n    encoding: b64\n    content: >-\n      cGxhaW4=\n"), 1, "plain"},
		{"a seal key that goes on under its key line", entryRender("  - path: /run/node-firstboot/seal/openbao-seal-1.key\n    encoding: b64\n    content: cGxh\n      aW4=\n"), 1, "plain"},
		{"a seal key under an anchor", entryRender("  - path: /run/node-firstboot/seal/openbao-seal-1.key\n    encoding: b64\n    content: &k cGxhaW4=\n"), 1, "plain"},
		{"a seal key with no content", entryRender("  - path: /run/node-firstboot/seal/openbao-seal-1.key\n    encoding: b64\n"), 1, "plain"},
		{"a seal key in a flow entry that goes on under its line", entryRender("  - {path: /run/node-firstboot/seal/openbao-seal-1.key, encoding: b64, content: cGxh\n      aW4=}\n"), 1, "plain"},
		{"a flow entry", entryRender("  - {path: /etc/x, encoding: gzip, content: H4sI}\n"), 1, "plain"},
		{"a flow list", "#cloud-config\nwrite_files: [{path: /etc/x, encoding: gzip, content: H4sI}]\n", 1, "plain"},
		{"the keys under a bare dash", entryRender("  -\n    path: /etc/x\n    encoding: gz+b64\n    content: H4sI\n"), 1, "plain"},
		{"entries at column 0", entryRender("- path: /etc/x\n  encoding: gzip\n  content: H4sI\n"), 1, "plain"},
		{"the second entry packed", entryRender("  - path: /etc/a\n    content: a\n  # a comment\n\n  - path: /etc/b\n    encoding: gz+b64\n    content: H4sI\n"), 1, "plain"},
		{"encoding inside a content block is not a key", entryRender("  - path: /etc/x\n    content: |\n      encoding: gzip\n"), 0, ""},
		{"encoding outside write_files is not an entry", "#cloud-config\nwrite_files:\n  - path: /etc/x\n    content: a\nmounts:\n  - encoding: gzip\n", 0, ""},
		{"base64 -d", runcmdRender("echo cGxhaW4= | base64 -d > /etc/x"), 1, "decoder"},
		{"base64 --decode", runcmdRender("base64 --decode /etc/x.b64 > /etc/x"), 1, "decoder"},
		{"base64 -di", runcmdRender("base64 -di /etc/x.b64 > /etc/x"), 1, "decoder"},
		{"gunzip", runcmdRender("gunzip -c /etc/x.gz > /etc/x"), 1, "decoder"},
		{"zcat", runcmdRender("zcat /etc/x.gz > /etc/x"), 1, "decoder"},
		{"gzip -dc", runcmdRender("gzip -dc /etc/x.gz > /etc/x"), 1, "decoder"},
		{"openssl enc -d", runcmdRender("openssl enc -d -base64 -in /etc/x.b64 -out /etc/x"), 1, "decoder"},
		{"openssl base64 -d", runcmdRender("openssl base64 -d -in /etc/x.b64"), 1, "decoder"},
		{"b64decode", runcmdRender("python3 -c 'import base64,sys; sys.stdout.write(base64.b64decode(sys.argv[1]))' x"), 1, "decoder"},
		{"xzcat", runcmdRender("xzcat /etc/x.xz > /etc/x"), 1, "decoder"},
		{"a decoder in a written script", entryRender("  - path: /usr/local/bin/x\n    content: |\n      #!/bin/sh\n      echo H4sI | base64 -d | gunzip > /etc/x\n"), 1, "decoder"},
		{"base64 encoding is not decoding", runcmdRender("base64 -w0 /etc/x > /etc/x.b64"), 0, ""},
		{"gzip compressing is not decoding", runcmdRender("gzip -9 /etc/x"), 0, ""},
		{"a decoder after a pipe of a tr -d", runcmdRender("base64 /etc/x | tr -d '\\n'"), 0, ""},
		{"the run-time token", runcmdRender(`kubectl config set-credentials default --token="$(echo $T|base64 -d)"`), 0, ""},
		{"the release public key", runcmdRender(`kubectl create secret generic k --from-literal=cosign.pub="$(sed -n s/^RELEASE_PUBLIC_KEY_B64=//p /var/lib/catalyst/variables.env|base64 -d)"`), 0, ""},
		{"an allowed fragment and a decoder on one line", runcmdRender(`kubectl x --token="$(echo $T|base64 -d)" && echo H4sI | base64 -d`), 1, "decoder"},
		{"the fragment with another source", runcmdRender(`kubectl x --token="$(echo $U|base64 -d)"`), 1, "decoder"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := plainFindings(c.render, allows)
			if len(got) != c.want {
				t.Fatalf("%d findings, want %d: %v", len(got), c.want, got)
			}
			if c.want > 0 && got[0].rule != c.rule {
				t.Fatalf("the finding is of the rule %s, want %s: %v", got[0].rule, c.rule, got)
			}
		})
	}
}

// The renders of the repository, as the size check writes them, are plain
// once the exceptions of the table are applied, and each exception is used.
func TestEveryExceptionIsUsedByAShapeOfTheRenders(t *testing.T) {
	allows := realTable(t).allows
	for _, p := range []string{"/run/catalyst-seal-stage/openbao-seal-0123456789abcdef.key", "/run/node-firstboot/seal/openbao-seal-0123456789abcdef.key"} {
		if got := plainFindings(entryRender(sealEntry(p, key44)), allows); len(got) != 0 {
			t.Fatalf("the seal key entry %s: %v", p, got)
		}
	}
	for _, a := range allows {
		if a.kind == "allow-encoding" {
			// Every path glob of the row is used: a file it names is a finding
			// without the row.
			for _, g := range a.globs {
				p := strings.ReplaceAll(g, "*", "0123456789abcdef")
				render := entryRender(sealEntry(p, key44))
				if got := plainFindings(render, allows); len(got) != 0 {
					t.Errorf("the file %s the glob %q names: %v", p, g, got)
				}
				if got := plainFindings(render, nil); len(got) != 1 {
					t.Errorf("without its exception the file %s is %d findings, want 1", p, len(got))
				}
			}
			continue
		}
		if a.kind != "allow-decoder" {
			continue
		}
		if got := plainFindings(runcmdRender("x "+a.value+" y"), nil); len(got) != 1 {
			t.Errorf("without its exception the fragment %q is %d findings, want 1 (an exception that allows nothing is not needed)", a.value, len(got))
		}
	}
}

// The table of the repository has one exception for an encoded file: the seal
// key, in the seal folder of either form (the shell form's
// /run/catalyst-seal-stage, the image form's /run/node-firstboot/seal, both in
// memory). An encoded file anywhere else, in either form, is a finding.
func TestAnEncodedFileOutsideTheSealKeyFailsInEitherForm(t *testing.T) {
	allows := realTable(t).allows
	n := 0
	for _, a := range allows {
		if a.kind == "allow-encoding" {
			n++
			if a.value != "b64" || a.cap != len(key44) {
				t.Errorf("the exception for an encoded file is %s with %d bytes per render, want b64 with %d (one seal key)", a.value, a.cap, len(key44))
			}
		}
	}
	if n != 1 {
		t.Fatalf("the table has %d exceptions for an encoded file, want 1 (the seal key)", n)
	}
	allowed := []string{
		"/run/catalyst-seal-stage/openbao-seal-0123456789abcdef.key",
		"/run/node-firstboot/seal/openbao-seal-0123456789abcdef.key",
	}
	elsewhere := []string{
		"/etc/x",
		"/var/lib/catalyst/seal/openbao-seal-0123456789abcdef.key",
		"/var/lib/catalyst/k3s-join.yaml",
		"/var/lib/node-firstboot/openbao-seal-0123456789abcdef.key",
		"/var/lib/node-firstboot/seal/openbao-seal-0123456789abcdef.key",
		"/var/lib/node-firstboot/values.json",
		"/run/catalyst-seal-stage/k3s-join.yaml",
		"/run/catalyst-seal-stage/sub/openbao-seal-0123456789abcdef.key",
		"/run/node-firstboot/openbao-seal-0123456789abcdef.key",
		"/run/node-firstboot/seal/other.key",
		"/run/node-firstboot/seal/openbao-seal-0123456789abcdef.key.bak",
		"/run/node-firstboot/seal/sub/openbao-seal-0123456789abcdef.key",
		"/run/node-firstboot/seal/../openbao-seal-0123456789abcdef.key",
	}
	for _, p := range allowed {
		if got := plainFindings(entryRender(sealEntry(p, key44)), allows); len(got) != 0 {
			t.Errorf("the seal key %s: %v", p, got)
		}
		for _, enc := range []string{"base64", "gz+b64", "gzip"} {
			render := entryRender("  - path: " + p + "\n    encoding: " + enc + "\n    content: H4sI\n")
			if got := plainFindings(render, allows); len(got) != 1 || got[0].rule != "plain" {
				t.Errorf("the seal key %s with the encoding %s: %v, want one finding of the rule plain", p, enc, got)
			}
		}
	}
	for _, p := range elsewhere {
		for _, enc := range []string{"b64", "base64", "gz+b64", "gzip"} {
			render := entryRender("  - path: " + p + "\n    encoding: " + enc + "\n    content: cGxhaW4=\n")
			if got := plainFindings(render, allows); len(got) != 1 || got[0].rule != "plain" {
				t.Errorf("an encoded file %s (%s): %v, want one finding of the rule plain", p, enc, got)
			}
		}
	}
}

func TestTableValidity(t *testing.T) {
	measured := map[string]refusals{"p": {}}
	cases := []struct {
		name, text string
		want       int
	}{
		{"valid", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/a-*.key\t44\tthe reason\nallow-decoder\tbase64 -d\tthe reason\n", 0},
		{"an allow-encoding of two globs", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/a-*.key /run/y/a-*.key\t44\tthe reason\n", 0},
		{"an allow-encoding of the earlier shape (a path prefix, no byte cap)", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/\tthe reason\n", 1},
		{"a glob that is not absolute", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\trun/x/a-*.key\t44\tthe reason\n", 1},
		{"a glob that is not clean", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/../a-*.key\t44\tthe reason\n", 1},
		{"a glob that ends in a slash", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/\t44\tthe reason\n", 1},
		{"a glob that names every file of a folder", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/*\t44\tthe reason\n", 1},
		{"a glob of wildcards alone", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/*?*\t44\tthe reason\n", 1},
		{"a glob that does not parse", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/a-[.key\t44\tthe reason\n", 1},
		{"a glob written twice", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/a-*.key /run/x/a-*.key\t44\tthe reason\n", 1},
		{"no glob", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t \t44\tthe reason\n", 1},
		{"a byte cap of zero", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/a-*.key\t0\tthe reason\n", 1},
		{"a byte cap that is not a number", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/a-*.key\tmany\tthe reason\n", 1},
		{"an allow-encoding of six fields", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/a-*.key\t44\tthe reason\tmore\n", 1},
		{"an allow-encoding twice", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/a-*.key\t44\tone\nallow-encoding\tb64\t/run/x/a-*.key\t40\ttwo\n", 1},
		{"a ceiling above its limit", "ceiling\tp\ta\t2100\t2000\n", 1},
		{"a ceiling not rounded to 100", "ceiling\tp\ta\t1001\t2000\n", 1},
		{"a ceiling at its limit", "ceiling\tp\ta\t2000\t2000\n", 0},
		{"a surface twice", "ceiling\tp\ta\t1000\t2000\nceiling\tp\ta\t900\t2000\n", 1},
		{"an exception twice", "ceiling\tp\ta\t1000\t2000\nallow-decoder\tbase64 -d\tone\nallow-decoder\tbase64 -d\ttwo\n", 1},
		{"a provider not measured", "ceiling\tp\ta\t1000\t2000\nceiling\tz\ta\t1000\t2000\n", 1},
		{"a measured provider with no ceiling", "allow-decoder\tbase64 -d\tthe reason\n", 1},
		{"an allow-encoding without its reason", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/a-*.key\t44\t \n", 1},
		{"an allow-decoder without its reason", "ceiling\tp\ta\t1000\t2000\nallow-decoder\tbase64 -d\t\n", 1},
		{"an unknown row", "ceiling\tp\ta\t1000\t2000\nfloor\tp\ta\t1000\t2000\n", 1},
		{"a ceiling row of four fields", "ceiling\tp\ta\t1000\t2000\nceiling\tp\tb\t1000\n", 1},
		{"a ceiling that is not a number", "ceiling\tp\ta\t1000\t2000\nceiling\tp\tb\tmany\t2000\n", 1},
		{"a ceiling of zero", "ceiling\tp\ta\t1000\t2000\nceiling\tp\tb\t0\t2000\n", 1},
		{"an allow-encoding of three fields", "ceiling\tp\ta\t1000\t2000\nallow-encoding\tb64\t/run/x/\n", 1},
		{"comments, blank lines and CRLF", "# a comment\r\n\r\nceiling\tp\ta\t1000\t2000\r\n", 0},
		{"a row of a pack that refuses another surface", "ceiling\tp\ta\t1000\t2000\nceiling\tq\t" + workerLabel + "\t4500\t16384\n", 0},
		{"a row of a surface the pack refuses", "ceiling\tp\ta\t1000\t2000\nceiling\tq\t" + workerLabel + "\t4500\t16384\nceiling\tq\t" + cpLabel + "\t15300\t16384\n", 1},
		{"a label that only starts with the refused one", "ceiling\tp\ta\t1000\t2000\nceiling\tq\tcontrol-planes\t4500\t16384\n", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tab, problems := parseTable(c.text)
			measuredHere := map[string]refusals{"p": measured["p"]}
			if strings.Contains(c.text, "\tq\t") {
				measuredHere["q"] = refusals{"control-plane": "the pack refuses it"}
			}
			problems = append(problems, validate(tab, measuredHere)...)
			if len(problems) != c.want {
				t.Fatalf("%d problems, want %d: %v", len(problems), c.want, problems)
			}
		})
	}
}

func TestTheTableMayOnlyFall(t *testing.T) {
	base := "ceiling\tp\ta\t1000\t2000\nceiling\tp\tb\t500\t2000\nallow-decoder\tbase64 -d\tthe reason\n"
	cases := []struct {
		name, head string
		baseExists bool
		want       int
	}{
		{"the same table", base, true, 0},
		{"a ceiling lowered", "ceiling\tp\ta\t900\t2000\nceiling\tp\tb\t500\t2000\nallow-decoder\tbase64 -d\tthe reason\n", true, 0},
		{"an exception removed", "ceiling\tp\ta\t1000\t2000\nceiling\tp\tb\t500\t2000\n", true, 0},
		{"a reason reworded", "ceiling\tp\ta\t1000\t2000\nceiling\tp\tb\t500\t2000\nallow-decoder\tbase64 -d\tanother reason\n", true, 0},
		{"a ceiling raised", "ceiling\tp\ta\t1100\t2000\nceiling\tp\tb\t500\t2000\nallow-decoder\tbase64 -d\tthe reason\n", true, 1},
		{"a ceiling raised and a limit raised", "ceiling\tp\ta\t1100\t2100\nceiling\tp\tb\t500\t2000\nallow-decoder\tbase64 -d\tthe reason\n", true, 2},
		{"a limit raised", "ceiling\tp\ta\t1000\t2100\nceiling\tp\tb\t500\t2000\nallow-decoder\tbase64 -d\tthe reason\n", true, 1},
		{"a surface removed", "ceiling\tp\ta\t1000\t2000\nallow-decoder\tbase64 -d\tthe reason\n", true, 1},
		{"a surface renamed", "ceiling\tp\tc\t1000\t2000\nceiling\tp\tb\t500\t2000\nallow-decoder\tbase64 -d\tthe reason\n", true, 1},
		{"a new surface 1,000 under its limit", base + "ceiling\tp\tc\t1000\t2000\n", true, 0},
		{"a new surface 900 under its limit", base + "ceiling\tp\tc\t1100\t2000\n", true, 1},
		{"a new exception", base + "allow-encoding\tgzip\t/etc/a-*.conf\t10\tthe reason\n", true, 1},
		{"a new exception of the earlier shape", base + "allow-encoding\tgzip\t/etc/\tthe reason\n", true, 2},
		{"an exception widened", "ceiling\tp\ta\t1000\t2000\nceiling\tp\tb\t500\t2000\nallow-decoder\tbase64\tthe reason\n", true, 1},
		{"the table removed", "", true, 2},
		{"no table on the base", "ceiling\tp\ta\t1900\t2000\n", false, 0},
	}
	b := mustTable(t, base)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bt := b
			if !c.baseExists {
				bt = table{}
			}
			got := loosenings(bt, mustTable(t, c.head), c.baseExists)
			if len(got) != c.want {
				t.Fatalf("%d loosenings, want %d: %v", len(got), c.want, got)
			}
		})
	}
}

// The exception for an encoded file may only narrow: no more rows, no more
// bytes per render, no path the base does not name. A base row of the earlier
// shape (a path prefix, any bytes) gives way to a row with globs and a byte
// cap, the rows not more.
func TestTheEncodingExceptionMayOnlyNarrow(t *testing.T) {
	const c = "ceiling\tp\ta\t1000\t2000\n"
	old := c + "allow-encoding\tb64\t/run/old/\tthe reason\n"
	capped := c + "allow-encoding\tb64\t/run/old/k-*.key /run/new/k-*.key\t44\tthe reason\n"
	cases := []struct {
		name, base, head string
		want             int
	}{
		{"the earlier shape kept", old, old, 0},
		{"the earlier shape given globs and a byte cap", old, capped, 0},
		{"the earlier shape given globs and a byte cap in two rows", old, capped + "allow-encoding\tb64\t/run/other/k-*.key\t44\tthe reason\n", 1},
		{"the earlier shape kept beside a row with a byte cap", old, old + "allow-encoding\tb64\t/run/new/k-*.key\t44\tthe reason\n", 1},
		{"the earlier shape moved to another prefix", old, c + "allow-encoding\tb64\t/run/other/\tthe reason\n", 1},
		{"the earlier shape removed", old, c, 0},
		{"the same row", capped, capped, 0},
		{"a reason reworded", capped, c + "allow-encoding\tb64\t/run/old/k-*.key /run/new/k-*.key\t44\tanother reason\n", 0},
		{"fewer bytes", capped, c + "allow-encoding\tb64\t/run/old/k-*.key /run/new/k-*.key\t40\tthe reason\n", 0},
		{"a glob removed", capped, c + "allow-encoding\tb64\t/run/new/k-*.key\t44\tthe reason\n", 0},
		{"the globs reordered", capped, c + "allow-encoding\tb64\t/run/new/k-*.key /run/old/k-*.key\t44\tthe reason\n", 0},
		{"the row removed", capped, c, 0},
		{"more bytes", capped, c + "allow-encoding\tb64\t/run/old/k-*.key /run/new/k-*.key\t45\tthe reason\n", 1},
		{"a new glob", capped, c + "allow-encoding\tb64\t/run/old/k-*.key /run/new/k-*.key /etc/k-*.key\t44\tthe reason\n", 1},
		{"a glob widened", capped, c + "allow-encoding\tb64\t/run/old/k-*.key /run/new/*.key\t44\tthe reason\n", 1},
		{"a glob moved", capped, c + "allow-encoding\tb64\t/run/old/k-*.key /var/lib/new/k-*.key\t44\tthe reason\n", 1},
		{"the row split in two of half the bytes", capped, c + "allow-encoding\tb64\t/run/old/k-*.key\t22\tthe reason\nallow-encoding\tb64\t/run/new/k-*.key\t22\tthe reason\n", 1},
		{"the row given back the earlier shape", capped, c + "allow-encoding\tb64\t/run/old/\tthe reason\n", 1},
		{"the same row for another encoding", capped, capped + "allow-encoding\tgzip\t/run/old/k-*.key\t44\tthe reason\n", 1},
		{"the encoding changed", capped, c + "allow-encoding\tgzip\t/run/old/k-*.key /run/new/k-*.key\t44\tthe reason\n", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := loosenings(mustTable(t, tc.base), mustTable(t, tc.head), true)
			if len(got) != tc.want {
				t.Fatalf("%d loosenings, want %d: %v", len(got), tc.want, got)
			}
		})
	}
}

func TestARaiseNamesAnAcceptedDecisionRecord(t *testing.T) {
	records := map[string][][]string{
		"0001": {{"# ADR-0001", "Status: Accepted", "Unfreezes: first-boot-size"}},
		"0002": {{"# ADR-0002", "Status: Accepted", "Unfreezes: something-else"}},
		"0003": {{"# ADR-0003", "Status: Proposed", "Unfreezes: first-boot-size"}},
		"0004": {{"# ADR-0004", "Status: Accepted (2026-12-19)", "Unfreezes: first-boot-size"}},
	}
	adr := func(num string) ([][]string, error) { return records[num], nil }
	cases := []struct {
		name, body string
		want       int
	}{
		{"an accepted record that unfreezes the table", "Raise it.\n\nDecision: ADR-0001\n", 0},
		{"the line with CRLF", "Raise it.\r\nDecision: ADR-0001\r\n", 0},
		{"two records, one unfreezing", "Decision: ADR-0002\nDecision: ADR-0001\n", 0},
		{"no Decision line", "Raise it.\n", 1},
		{"a Decision line not at the start of a line", "Raise it. Decision: ADR-0001\n", 1},
		{"a Decision line with more after it", "Decision: ADR-0001 and more\n", 1},
		{"a record with no file", "Decision: ADR-0099\n", 2},
		{"a record that is not accepted", "Decision: ADR-0003\n", 2},
		{"a status line that is not exact", "Decision: ADR-0004\n", 2},
		{"an accepted record that unfreezes another entry", "Decision: ADR-0002\n", 1},
		{"an unfreezing record beside one that is not accepted", "Decision: ADR-0001\nDecision: ADR-0003\n", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := decision(c.body, adr)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != c.want {
				t.Fatalf("%d problems, want %d: %v", len(got), c.want, got)
			}
		})
	}
}

// The mode ratchet on a Git history: a base with the table, a head that raises
// a ceiling, and bodies with and without the decision record.
func TestRatchetOnAGitHistory(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	gitIn := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_CONFIG_COUNT=4",
			"GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=t",
			"GIT_CONFIG_KEY_1=user.email", "GIT_CONFIG_VALUE_1=t@example.invalid",
			"GIT_CONFIG_KEY_2=commit.gpgsign", "GIT_CONFIG_VALUE_2=false",
			"GIT_CONFIG_KEY_3=core.hooksPath", "GIT_CONFIG_VALUE_3=/dev/null")
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	write := func(p, text string) {
		t.Helper()
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(msg string) string {
		gitIn("add", "-A")
		gitIn("commit", "-q", "-m", msg)
		return gitIn("rev-parse", "HEAD")
	}
	gitIn("init", "-q", "-b", "main")
	write("infra/providers/p/"+worstCase, "MOST_REGIONS = 6\n")
	write("infra/providers/q/"+worstCaseJSON, `{"surfaces": [{"label": "control-plane", "refused": "the pack refuses it"}]}`)
	write("README", "x\n")
	empty := commit("no table")
	write(tablePath, "ceiling\tp\ta\t1000\t2000\n")
	write(adrDir+"/0001-raise.md", "# ADR-0001\n\nStatus: Accepted\nUnfreezes: first-boot-size\n")
	base := commit("the table")
	write(tablePath, "ceiling\tp\ta\t1100\t2000\n")
	raised := commit("a raise")
	gitIn("checkout", "-q", base)
	write(tablePath, "ceiling\tp\ta\t900\t2000\n")
	lowered := commit("a fall")
	enter := func(row string) string {
		gitIn("checkout", "-q", base)
		write(tablePath, "ceiling\tp\ta\t1000\t2000\nceiling\tq\t"+row+"\t2000\n")
		return commit("the pack q enters")
	}
	qAtMargin := enter("worker\t1000")
	qAboveMargin := enter("worker\t1100")
	qRefused := enter("control-plane, primary region\t1000")
	gitIn("checkout", "-q", qAtMargin)
	write(tablePath, "ceiling\tp\ta\t1000\t2000\nceiling\tq\tworker\t900\t2000\n")
	qFalls := commit("q falls")
	write(tablePath, "ceiling\tp\ta\t1000\t2000\nceiling\tq\tworker\t1000\t2000\n")
	qRaised := commit("q is raised")
	without := filepath.Join(dir, "body-without")
	with := filepath.Join(dir, "body-with")
	write("body-without", "Raise it.\n")
	write("body-with", "Raise it.\r\nDecision: ADR-0001\r\n")
	cases := []struct {
		name, base, head, body string
		want                   int
		says                   string
	}{
		{"a raise without a decision record", base, raised, without, 1, "FAIL ratchet"},
		{"a raise under an accepted decision record", base, raised, with, 0, "made under the decision record"},
		{"a fall", base, lowered, without, 0, "no ceiling"},
		{"the change that brings the table", empty, base, without, 0, "only its validity holds"},
		{"a raise judged from a later base", lowered, raised, without, 1, "FAIL ratchet"},
		{"a pack of worst-case data enters at its limit less the margin", base, qAtMargin, without, 0, "no ceiling"},
		{"a pack of worst-case data enters above its limit less the margin", base, qAboveMargin, without, 1, "the new surface q \"worker\" enters at 1100"},
		{"a pack of worst-case data enters with a surface it refuses", base, qRefused, without, 1, "not admitted: the pack refuses it"},
		{"a pack of worst-case data falls", qAtMargin, qFalls, without, 0, "no ceiling"},
		{"a pack of worst-case data raised", qFalls, qRaised, without, 1, "the ceiling of q \"worker\" is raised from 900 to 1000"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errw bytes.Buffer
			code := run([]string{"ratchet", "-root", dir, "-base", c.base, "-head", c.head, "-body-file", c.body}, &out, &errw)
			if code != c.want || !strings.Contains(out.String(), c.says) {
				t.Fatalf("exit %d, want %d, and the output says %q\n%s%s", code, c.want, c.says, out.String(), errw.String())
			}
		})
	}
}

// The mode renders reads the sizes and the renders from files.
func TestRendersFromFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(tablePath)), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, tablePath), []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	dump := t.TempDir()
	for name, n := range map[string]int{renderName("p", cpLabel): 900, renderName("p", workerLabel): 400, "p-worst-case.tf": 7, renderName("q", workerLabel): 3} {
		if err := os.WriteFile(filepath.Join(dump, name), pad(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sizes := filepath.Join(dump, "sizes")
	for _, c := range []struct {
		name, text string
		want       int
	}{
		{"inside the ceilings", cpLabel + "\t900\t2000\n" + workerLabel + "\t400\t2000\n", 0},
		{"one over", cpLabel + "\t1001\t2000\n" + workerLabel + "\t400\t2000\n", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := os.WriteFile(sizes, []byte(c.text), 0o600); err != nil {
				t.Fatal(err)
			}
			var out, errw bytes.Buffer
			if code := run([]string{"renders", "-root", root, "-provider", "p", "-dir", dump, "-sizes", sizes}, &out, &errw); code != c.want {
				t.Fatalf("exit %d, want %d\n%s%s", code, c.want, out.String(), errw.String())
			}
		})
	}
}

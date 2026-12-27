package main

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tools/guards/internal/namescan"
)

// The values of the worst case are the size check's own
// (scripts/cloudinit-size-check.py), printed once by it and written here.
func TestTheWorstCaseValuesAreThoseOfTheSizeCheck(t *testing.T) {
	cases := []struct{ name, got, want string }{
		{"filler hex", filler("deployment-id", 16, hexDigits), "63ccf96f83c59e51"},
		{"filler alnum", filler("aws-sk", 40, alnum), "UrJkKSBjsYDSqIIhptNUckmzMl0FBqSmAs043yNx"},
		{"label", label("parent", 33), "vhwtxhpiag5nlbjhyfkfz36kcox31rsv6"},
		{"ipv4", ipv4("mirror"), "100.121.171.197"},
		{"fqdn", fqdnOf(45), "ae1r3b3eqk10j5wbg8ulhppktid7yj0g9.omani.works"},
		{"api", catalystAPIURL, "https://console.vhwtxhpiag5nlbjhyfkfz36kcox31rsv6.omantel.biz/sovereign"},
		{"email", orgEmail(), "bkzitohxvpztjrswdqdfeabizcvnzixuevmihzkweoxgwumfqanrpcrfsbqvadii@puzeqhhzsnzqdxw9e76xanom0auqgruadge9gj3m5swml9pin0ctkj4pyxzwwoj.vskqogyim6cpkz3kygtk4sb9d5n73ierktp1yh3fixs06u61qzo5ga6nyoa47nl.jpvqlp3kcdxlicem3icpgrdvhkq3gbvq0afmz4y7czjaksfvbhgjxvj89o.om"},
		{"name", orgName(), "Omani National Sovereign Cloud Services & Data Platforms Company (Closed Joint Stock) & Partners LLC"},
		{"jwk", handoverJWK(), `{"alg":"RS256","e":"AQAB","kty":"RSA","n":"jFfiWIe242hUG0FlefX2yClTWSyh-4cTacQBjPJuGLoXnxhR4t0_0WZeah0ImeJsw9HMrloVq7ooT76jrcXebjmIEScBf0v7CN4Kj4bkkNUJRpLMDY56nzOPqALld61c8K3IDDdoAUR4tNoYEABKlWT8XD3oQMINzGg-x7kUsudqkheDYqziWbwd9EsWw2evx8l900IvGvXCfDEOAPe-YQBM5ENUdbbJyqKVl9BrQFVBOPO5c7fAI4uCeVNVzvIrl4IQ7i50i1kA5DS5YvCFSaPlXHxwDrZsn9TLuChC90XeLo_jcyfr_08yxGV5nUMcim2uYB8wNRzSA-xUeCZG8x","use":"sig"}`},
		{"cidrs", strings.Join(providerAPICIDRs(), " "), "149.104.149.0/24 141.131.193.0/24 117.133.108.0/24 171.108.110.0/24"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s: %q, want %q", c.name, c.got, c.want)
		}
	}
	if n := len(orgEmail()); n != 254 {
		t.Errorf("the e-mail is %d characters, want the most a mailbox takes, 254", n)
	}
}

const sampleMain = `resource "x" "y" {}
locals {
  # a comment line
  a = "${aws_eip.cp.public_ip} and local.b"
  b = aws_eip.cp["x"].public_ip
  c = <<-EOT
    aws_eip.cp local.zz ${local.b}
  EOT
  d = templatefile("${path.module}/x.tftpl", { k = local.a })
  e = data.aws_ami.x.id
  f = { for k, v in local.zones : k => v }
}
`

func TestTheLocalsAreReadAndRewritten(t *testing.T) {
	locals, err := moduleLocals(sampleMain)
	if err != nil {
		t.Fatal(err)
	}
	if len(locals) != 6 {
		t.Fatalf("%d locals, want 6: %v", len(locals), sortedKeys(locals))
	}
	if code := codeOf(locals["a"]); strings.Contains(code, "local.b") || !strings.Contains(code, "aws_eip.cp.public_ip") {
		t.Errorf("the code of a is %q: the interpolation is code, the literal text is not", code)
	}
	if code := codeOf(locals["c"]); strings.Contains(code, "local.zz") || !strings.Contains(code, "local.b") {
		t.Errorf("the code of c is %q: the heredoc's text is not code, its interpolation is", code)
	}
	cases := []struct{ name, want string }{
		{"a", `"${local.res.aws_eip.cp.public_ip} and local.b"`},
		{"b", `local.res.aws_eip.cp["x"].public_ip`},
		{"c", "<<-EOT\n    aws_eip.cp local.zz ${local.b}\n  EOT"},
		{"d", `templatefile("${local.module_dir}/x.tftpl", { k = local.a })`},
	}
	for _, c := range cases {
		if got := rewrite(locals[c.name], []string{"aws_eip"}); got != c.want {
			t.Errorf("local %s rewritten is %q, want %q", c.name, got, c.want)
		}
	}
	if _, err := moduleLocals("locals {\n  a = (1\n"); err == nil {
		t.Error("an expression that does not end is read")
	}
	if _, err := moduleLocals("locals {\n  a = 1\n}\nlocals {\n  a = 2\n}\n"); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("a local defined twice: %v", err)
	}
}

func TestTheNeededLocalsEndAtAStandIn(t *testing.T) {
	job := renderJob{provider: "p", roots: []string{"d"}, standins: map[string]any{"zones": nil}}
	names, _, err := job.needed(sampleMain)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names, " "); got != "a d" {
		t.Errorf("the locals d needs are %q, want \"a d\"", got)
	}
	job.roots = []string{"f"}
	if names, _, err = job.needed(sampleMain); err != nil || strings.Join(names, " ") != "f" {
		t.Errorf("f with the stand-in zones needs %v (%v), want only f", names, err)
	}
	job.standins = nil
	if _, _, err = job.needed(sampleMain); err == nil || !strings.Contains(err.Error(), "no local zones") {
		t.Errorf("f without the stand-in: %v, want the missing local named", err)
	}
	job.roots = []string{"e"}
	if _, _, err = job.needed(sampleMain); err == nil || !strings.Contains(err.Error(), "data source") {
		t.Errorf("a local that reads a data source: %v, want it refused", err)
	}
}

func TestTheGeneratedModule(t *testing.T) {
	locals, err := moduleLocals(sampleMain)
	if err != nil {
		t.Fatal(err)
	}
	job := renderJob{provider: "p", roots: []string{"b"}, standins: map[string]any{"zones": nil}, res: map[string]any{"aws_eip": nil}}
	got, err := job.mainTF("/m", []string{"b"}, locals)
	if err != nil {
		t.Fatal(err)
	}
	want := "# Generated by tools/guards/cmd/first-boot-size from infra/providers/p/main.tf.\nlocals {\n" +
		"  res        = jsondecode(file(\"${path.module}/res.json\")).res\n" +
		"  module_dir = \"/m\"\n" +
		"  zones = jsondecode(file(\"${path.module}/res.json\")).standins.zones\n" +
		"  b = local.res.aws_eip.cp[\"x\"].public_ip\n}\n" +
		"output \"b\" {\n  value     = local.b\n  sensitive = true\n}\n"
	if got != want {
		t.Errorf("the generated main.tf is\n%s\nwant\n%s", got, want)
	}
}

// fakeTofu answers like OpenTofu: the output of each root the generated
// main.tf names, per region of the variables it was given.
type fakeTofu struct {
	calls        []string
	fail         string
	noLastWorker bool
	// versions and digests are the node_content_version and the
	// node_content_digest of each render, in order.
	versions, digests []string
}

var reOutput = regexp.MustCompile(`output "(\w+)"`)

func (f *fakeTofu) run(dir string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, args[0])
	if args[0] == f.fail {
		return nil, errors.New("exit status 1: the fake fails")
	}
	if args[0] != "output" {
		return nil, nil
	}
	main, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "main.tf")))
	if err != nil {
		return nil, err
	}
	vars, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "terraform.tfvars.json")))
	if err != nil {
		return nil, err
	}
	var v struct {
		Regions []struct {
			Code string `json:"code"`
		} `json:"regions"`
		Version string `json:"node_content_version"`
		Digest  string `json:"node_content_digest"`
	}
	if err := json.Unmarshal(vars, &v); err != nil {
		return nil, err
	}
	f.versions = append(f.versions, v.Version)
	f.digests = append(f.digests, v.Digest)
	outputs := map[string]any{}
	for _, m := range reOutput.FindAllStringSubmatch(string(main), -1) {
		value := map[string]string{}
		for _, r := range v.Regions {
			value[r.Code] = strings.Repeat("c", 20000)
			if v.Version != "" {
				value[r.Code] = "#cloud-config\nwant: " + v.Version + "\n"
			}
			if !f.noLastWorker {
				value[r.Code+"-w80"] = "#cloud-config\n# a comment\nworker: " + r.Code + "\n"
			}
		}
		outputs[m[1]] = map[string]any{"value": value}
	}
	return json.Marshal(outputs)
}

func TestTheAWSWorstCaseAdmitsTheWorkersAndRefusesTheControlPlane(t *testing.T) {
	dir := t.TempDir()
	f := &fakeTofu{}
	var out, errw bytes.Buffer
	if code := worstCaseWith([]string{"-root", repo, "-provider", "aws", "-dir", dir}, &out, &errw, f.run); code != 0 {
		t.Fatalf("exit %d, want 0\n%s", code, errw.String())
	}
	want := "control-plane image form, primary region (worst case)\t85\t16384\n" +
		"control-plane image form, secondary region (worst case)\t85\t16384\n" +
		"worker, primary region (worst case)\t37\t16384\n" +
		"worker, secondary region (worst case)\t37\t16384\n" +
		"control-plane image form, primary region, 6 regions (worst case)\t85\t16384\n" +
		"control-plane image form, secondary region, 6 regions (worst case)\t85\t16384\n" +
		"worker, primary region, 6 regions (worst case)\t37\t16384\n" +
		"worker, secondary region, 6 regions (worst case)\t37\t16384\n"
	if out.String() != want {
		t.Errorf("the rows printed are\n%s\nwant\n%s", out.String(), want)
	}
	text, err := os.ReadFile(filepath.Join(repo, providersDir, "aws", worstCaseJSON))
	if err != nil {
		t.Fatal(err)
	}
	refused, err := packRefusals(text)
	if err != nil {
		t.Fatal(err)
	}
	why, ok := refused.of(cpLabel)
	if !ok || !strings.Contains(why, "a control plane on this cloud is refused until first boot is smaller") {
		t.Fatalf("the AWS worst-case data refuses the control plane with %q (%v), want the module's sentence", why, ok)
	}
	for _, l := range []string{"control-plane, primary region (worst case)", "control-plane, secondary region (worst case)", "control-plane, primary region, 6 regions (worst case)", "control-plane, secondary region, 6 regions (worst case)"} {
		line := "first-boot-size: not admitted: aws " + l + " measures 20000 bytes, limit 16384: " + why + "\n"
		if !strings.Contains(errw.String(), line) {
			t.Errorf("the error output does not state %q:\n%s", line, errw.String())
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 8 {
		t.Errorf("%d files written, want the 4 workers and the 4 control planes of the image form", len(files))
	}
	if _, ok := refused.of("control-plane image form, secondary region, 6 regions (worst case)"); ok {
		t.Error("the image form of the control plane is refused with the shell form")
	}
	version := filler("node-content-version", 64, alnum)
	if got := strings.Join(f.versions, ","); got != ","+version+",,"+version {
		t.Errorf("the content version of each render is %q: none for the shell form, the longest for the image form", got)
	}
	digest := "sha256:" + filler("node-content-digest", 64, hexDigits)
	if got := strings.Join(f.digests, ","); got != ","+digest+",,"+digest {
		t.Errorf("the content digest of each render is %q: none for the shell form, a digest with the version for the image form (the pinned node content sets both)", got)
	}
	last, err := os.ReadFile(filepath.Clean(filepath.Join(dir, renderName("aws", "worker, secondary region, 6 regions (worst case)"))))
	if err != nil {
		t.Fatal(err)
	}
	if string(last) != "#cloud-config\nworker: me-central-1-f\n" {
		t.Errorf("the six-region secondary worker is %q: the comment is stripped and the region is the sixth", last)
	}
	if got := strings.Join(f.calls, " "); got != strings.TrimSpace(strings.Repeat("init apply output ", 4)) {
		t.Errorf("the calls of OpenTofu are %q: the shell form and the image form at two and at six regions", got)
	}
}

func TestTheWorstCaseRefusesWhatItCannotRender(t *testing.T) {
	cases := []struct {
		name string
		args []string
		f    fakeTofu
		want string
	}{
		{"no provider", []string{"-root", repo, "-dir", "x"}, fakeTofu{}, "needs -dir and -provider, one of aws"},
		{"a provider with no worst-case data", []string{"-root", repo, "-dir", "x", "-provider", "huawei"}, fakeTofu{}, "needs -dir and -provider, one of aws"},
		{"no folder", []string{"-root", repo, "-provider", "aws"}, fakeTofu{}, "needs -dir and -provider"},
		{"OpenTofu fails", []string{"-root", repo, "-provider", "aws"}, fakeTofu{fail: "apply"}, "the aws worst-case render: exit status 1"},
		{"no last worker", []string{"-root", repo, "-provider", "aws"}, fakeTofu{noLastWorker: true}, "the aws render of worker_user_data has no key me-central-1-a-w80"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			args := c.args
			if c.name != "no folder" && !strings.Contains(strings.Join(args, " "), "-dir") {
				args = append(args, "-dir", t.TempDir())
			}
			var out, errw bytes.Buffer
			if code := worstCaseWith(args, &out, &errw, c.f.run); code != 2 || !strings.Contains(errw.String(), c.want) || out.Len() != 0 {
				t.Errorf("exit %d, want 2 with %q and nothing printed\n%s%s", code, c.want, out.String(), errw.String())
			}
		})
	}
}

// The operations of the worst-case data compute what the size check's Python
// computes, and an operation the data cannot mean is refused, never guessed.
func TestTheWorstCaseDataIsComputed(t *testing.T) {
	env := evalEnv{"fqdn": "a.b.c", "codes": []string{"r1", "r2"}}
	got, err := env.eval(map[string]any{
		"cat":    map[string]any{"$cat": []any{"x-", map[string]any{"$var": "fqdn"}, json.Number("7")}},
		"repl":   map[string]any{"$replace": []any{map[string]any{"$var": "fqdn"}, ".", "-"}},
		"trunc":  map[string]any{"$truncate": []any{"abcdef", json.Number("3")}},
		"trim":   map[string]any{"$trim": []any{"--ab--", "-"}},
		"fill":   map[string]any{"$filler": []any{"deployment-id", json.Number("16"), "hexDigits"}},
		"ip":     map[string]any{"$ipv4": "mirror"},
		"per":    map[string]any{"$perRegion": map[string]any{"$cat": []any{"n-", map[string]any{"$var": "code"}}}},
		"list":   []any{"plain", map[string]any{"two": "keys", "$var": "fqdn"}},
		"number": json.Number("4"),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"cat": "x-a.b.c7", "repl": "a-b-c", "trunc": "abc", "trim": "ab", "fill": "63ccf96f83c59e51", "ip": "100.121.171.197",
		"per":    map[string]any{"r1": "n-r1", "r2": "n-r2"},
		"list":   []any{"plain", map[string]any{"two": "keys", "$var": "fqdn"}},
		"number": json.Number("4"),
	}
	gotJSON, _ := jsonText(got)
	wantJSON, _ := jsonText(want)
	if gotJSON != wantJSON {
		t.Errorf("the data computes\n%s\nwant\n%s", gotJSON, wantJSON)
	}
	refused := []struct {
		name string
		v    any
		want string
	}{
		{"an unknown operation", map[string]any{"$sum": []any{"1", "2"}}, "$sum with 2 arguments is no operation"},
		{"a wrong count of arguments", map[string]any{"$replace": []any{"a", "b"}}, "$replace with 2 arguments is no operation"},
		{"a value it does not have", map[string]any{"$var": "nothing"}, "$var nothing names no value"},
		{"an alphabet it does not have", map[string]any{"$filler": []any{"n", json.Number("4"), "greek"}}, `no alphabet "greek"`},
		{"a length that is no count", map[string]any{"$truncate": []any{"abc", "-1"}}, `the length "-1" is not a count`},
		{"text that is not text", map[string]any{"$cat": []any{[]any{"a"}}}, "is not text"},
	}
	for _, c := range refused {
		if _, err := env.eval(c.v); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	if _, err := (evalEnv{}).eval(map[string]any{"$perRegion": "x"}); err == nil || !strings.Contains(err.Error(), "only for a region count") {
		t.Errorf("$perRegion outside a region count: %v", err)
	}
	if _, err := decodePack([]byte(`{"surfaces": [], "unknown": 1}`)); err == nil {
		t.Error("worst-case data with a field the guard does not know is read")
	}
}

// With OpenTofu on the machine, the AWS worst case of the tree is rendered and
// each worker holds its ceiling; the control plane is stated, never a row. The
// image form's user data holds no values file: the document it names does
// (TestTheAWSImageFormNamesNoProductOrCompanyWord reads its required fields).
func TestTheAWSWorstCaseOfTheTreeHoldsItsCeilings(t *testing.T) {
	if _, err := exec.LookPath("tofu"); err != nil {
		t.Skip("no OpenTofu on this machine; the workflow cloud-init-size renders the tree")
	}
	dir := t.TempDir()
	var out, errw bytes.Buffer
	if code := runWorstCase([]string{"-root", repo, "-provider", "aws", "-dir", dir}, &out, &errw); code != 0 {
		t.Fatalf("exit %d\n%s", code, errw.String())
	}
	files := map[string][]byte{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		label := strings.Split(line, "\t")[0]
		text, err := os.ReadFile(filepath.Clean(filepath.Join(dir, renderName("aws", label))))
		if err != nil {
			t.Fatal(err)
		}
		files[renderName("aws", label)] = text
	}
	if n, report := judge(realTable(t), "aws", out.String(), files); n != 0 {
		t.Errorf("%d findings on the AWS worst case of the tree\n%s", n, report)
	}
	if strings.Count(errw.String(), "not admitted: aws control-plane") != 4 {
		t.Errorf("the four control-plane surfaces are not stated as not admitted:\n%s", errw.String())
	}
	checked := 0
	for name, text := range files {
		if !strings.Contains(name, "_image_form_") {
			continue
		}
		checked++
		if strings.Contains(string(text), valuesPath) {
			t.Errorf("%s: the user data carries the values file", name)
		}
	}
	if checked != 4 {
		t.Errorf("%d image-form layouts checked, want the 4 of the AWS control plane", checked)
	}
}

// nameFindings is the verdict of the names scan on one rendered user data:
// one line for each occurrence, decoded or not; none is a pass.
func nameFindings(layout, text string) (map[string]int, []string) {
	found := namescan.Occurrences(reStrip.ReplaceAllString(text, ""))
	words := make([]string, 0, len(found))
	for m := range found {
		words = append(words, m)
	}
	slices.Sort(words)
	lines := make([]string, 0, len(words))
	for _, m := range words {
		lines = append(lines, fmt.Sprintf("%s carries %q %d times", layout, m, found[m]))
	}
	return found, lines
}

// plantedNames are the known answers of the names scan: the user data with a
// name planted plain, inside an encoded file of the cloud-config (base64, the
// same folded over lines, gzip in base64) and inside a base64 value of the env
// file of the seed (the registry login whose auth string names its account,
// and one where only the auth string does). Each must make the scan fail.
func plantedNames(t *testing.T, doc string) map[string]string {
	t.Helper()
	b64 := base64.StdEncoding.EncodeToString
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write([]byte("registry: Catalyst-mirror\n")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	long := b64([]byte(strings.Repeat("a line of the file\n", 6) + "owner: open_ova\n"))
	folded := ""
	for len(long) > 60 {
		folded += "      " + long[:60] + "\n"
		long = long[60:]
	}
	folded += "      " + long + "\n"
	pair := b64([]byte("openova-bot:token"))
	login := `{"auths":{"ghcr.io":{"auth":"` + pair + `","password":"token","username":"openova-bot"}}}`
	authOnly := `{"auths":{"ghcr.io":{"auth":"` + pair + `"}}}`
	file := func(entry string) string {
		return strings.Replace(doc, "write_files:\n", "write_files:\n  - path: /etc/planted\n"+entry, 1)
	}
	env := func(value string) string {
		return reSeedLine.ReplaceAllString(doc, "${1}PLANTED="+b64([]byte(value))+"\n${1}HARBOR_ROBOT_TOKEN=")
	}
	return map[string]string{
		"plain":                             file("    content: |\n      owner: OpenOva\n"),
		"plain, a separator inside":         file("    content: |\n      owner: Open_Ova\n"),
		"an encoded file":                   file("    encoding: b64\n    content: " + b64([]byte("name: openova\n")) + "\n"),
		"an encoded file folded over lines": file("    encoding: b64\n    content: |\n" + folded),
		"a gzip encoded file":               file("    encoding: gz+b64\n    content: " + b64(gz.Bytes()) + "\n"),
		"an env value, a registry login":    env(login),
		"an env value, only its auth":       env(authOnly),
	}
}

// reSeedLine finds the first line of the seed's env file in the user data.
var reSeedLine = regexp.MustCompile(`(?m)^( *)HARBOR_ROBOT_TOKEN=`)

// The known answers without OpenTofu: a small user data in the shape of the
// image form, clean, then with each name planted.
func TestTheNamesScanDecodesBeforeItSearches(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString
	login := b64([]byte(`{"auths":{"ghcr.io":{"auth":"` + b64([]byte("pull-bot:token")) + `","password":"token","username":"pull-bot"}}}`))
	doc := "#cloud-config\nwrite_files:\n  - path: " + valuesPath + "\n    permissions: '0600'\n    content: |\n      {\"node\":\"cp-1\"}\n" +
		"  - path: /var/lib/node-firstboot/bootstrap-seed.env\n    permissions: '0600'\n    content: |\n      HARBOR_ROBOT_TOKEN=abc\n      GHCR_PULL_DOCKERCONFIGJSON=" + login + "\n" +
		"  - path: /etc/x\n    encoding: b64\n    content: " + b64([]byte("name: generic\n")) + "\nruncmd: []\n"
	if found, lines := nameFindings("clean", doc); len(lines) != 0 {
		t.Errorf("the clean user data: %v", found)
	}
	want := map[string]int{"an env value, a registry login": 2}
	for name, planted := range plantedNames(t, doc) {
		if planted == doc {
			t.Fatalf("%s: nothing planted", name)
		}
		found, lines := nameFindings(name, planted)
		n := 0
		for _, c := range found {
			n += c
		}
		if w, ok := want[name]; (ok && n != w) || n == 0 || len(lines) == 0 {
			t.Errorf("%s: %d occurrences %v", name, n, found)
		}
	}
}

// With OpenTofu on the machine, the image form of the AWS control plane is
// rendered for every layout with the pack's real inputs, the pinned node
// content (node_content_digest and node_content_version set): its user data,
// which only names the object that holds the document, and the document. The
// user data carries no occurrence of the two words and no file, with the
// parent's constants from the image and with them carried. The document takes the
// parent's constants from the image: it carries no occurrence of the two
// words at all, plain or inside an encoded value (the scan decodes before it
// searches), each name of plantedNames put into that clean render is found,
// and every required field of the values contract is in its
// values or in the image's defaults. The worst case of the pack sets no
// resource_name_prefix, so the names built from the prefix are built from the
// pack's generic default, what a real installation on that cloud gets. The
// same layouts rendered with the constants carried are logged beside them and
// must carry some occurrence, so the lines the input takes out read in the
// test's output and the scan is shown to see the words.
func TestTheAWSImageFormNamesNoProductOrCompanyWord(t *testing.T) {
	if _, err := exec.LookPath("tofu"); err != nil {
		t.Skip("no OpenTofu on this machine; the workflow cloud-init-size renders the tree")
	}
	text, err := os.ReadFile(filepath.Clean(filepath.Join(repo, providersDir, "aws", worstCaseJSON)))
	if err != nil {
		t.Fatal(err)
	}
	wc, err := decodePack(text)
	if err != nil {
		t.Fatal(err)
	}
	// The pinned node content (both inputs set) leaves the constants to the
	// image whatever parent_defaults_from_image says (main.tf, the local
	// parent_defaults_from_image), so the pack's inputs give no image form with
	// them carried: that render stands the local in as false, a render of its
	// own, only to show the scan sees the words the image form takes out.
	const carriedMark = ", constants carried"
	// The template gets the API address of the parent the image is built for, so
	// it leaves the key out; a parent with another address carries the key, whose
	// name holds a product word.
	//
	// Known and not held by this test: the first region's document holds the
	// parent's address in kubeconfig_put_url, where the node sends its
	// kubeconfig, and the address of a real parent can name the company. That
	// one value is read here with the worst case's synthetic parent; the address
	// anywhere else in the document is a finding.
	imageAPIURL := imageParentAPIURL(t)
	const kubeconfigPath = "/api/v1/deployments/"
	// The surface is the user data; the document is the local it is made of.
	const document = "control_plane_render"
	const userDataMark = ", user data"
	var image, carriedOnes []packSurface
	for _, s := range wc.Surfaces {
		if _, ok := s.With["node_content_version"]; !ok {
			continue
		}
		if _, ok := s.With["node_content_digest"]; !ok {
			t.Fatalf("the image-form surface %s sets node_content_version without node_content_digest: the pinned node content sets both", s.Label)
		}
		userData := s
		userData.Label += userDataMark
		carriedOnes = append(carriedOnes, userData)
		image = append(image, userData)
		carried, fromImage := s, s
		carried.Local, fromImage.Local = document, document
		carried.Label += carriedMark
		fromImage.With = maps.Clone(s.With)
		fromImage.With["parent_defaults_from_image"] = true
		fromImage.With["catalyst_api_url"] = imageAPIURL
		image = append(image, fromImage)
		carriedOnes = append(carriedOnes, carried)
	}
	if len(image) != 2 {
		t.Fatalf("%d image-form surfaces in the AWS worst case, want the one of the control plane", len(image)/2)
	}
	carriedPack := wc
	carriedPack.Surfaces = carriedOnes
	carriedPack.Standins = maps.Clone(wc.Standins)
	carriedPack.Standins["parent_defaults_from_image"] = false
	wc.Surfaces = image
	surfaces, err := renderPack(repo, "aws", wc, execTofu)
	if err != nil {
		t.Fatal(err)
	}
	carriedSurfaces, err := renderPack(repo, "aws", carriedPack, execTofu)
	if err != nil {
		t.Fatal(err)
	}
	surfaces = append(surfaces, carriedSurfaces...)
	names, defaults := requiredFieldNames(t), imageDefaultNames(t)
	totals := map[string][2]int{}
	planted, userData := 0, 0
	for _, s := range surfaces {
		text := strings.ReplaceAll(reStrip.ReplaceAllString(s.text, ""), imageAPIURL+kubeconfigPath, catalystAPIURL+kubeconfigPath)
		found, findings := nameFindings(s.label, text)
		if strings.Contains(s.label, userDataMark) {
			userData++
			for _, f := range findings {
				t.Error(f)
			}
			if strings.Contains(text, "write_files") || !strings.Contains(text, "--document-sha256=") {
				t.Errorf("%s: carries a file, or does not name the document by its sha256", s.label)
			}
			continue
		}
		n := 0
		for _, c := range found {
			n += c
		}
		layout := strings.Replace(s.label, carriedMark, "", 1)
		pair := totals[layout]
		if layout != s.label {
			pair[1] = n
			totals[layout] = pair
			t.Logf("%s, the parent's constants carried: %d occurrences %v", layout, n, found)
			continue
		}
		pair[0] = n
		totals[layout] = pair
		t.Logf("%s, the parent's constants from the image: %d occurrences, decoded included %v", layout, n, found)
		for _, f := range findings {
			t.Error(f)
		}
		if n == 0 {
			for name, doc := range plantedNames(t, text) {
				if doc == text {
					t.Errorf("%s: nothing planted %s", layout, name)
				}
				if _, lines := nameFindings(layout, doc); len(lines) == 0 {
					t.Errorf("%s: a name planted %s is not found", layout, name)
				}
				planted++
			}
		}
		missing, err := missingValues([]byte(text), names)
		if err != nil {
			t.Errorf("%s: %v", layout, err)
		}
		for _, f := range missing {
			if !slices.Contains(defaults, f) {
				t.Errorf("%s: the required field %s is neither in the values nor in the image's defaults", layout, f)
			}
		}
	}
	if userData != 8 {
		t.Errorf("%d renders of the user data read, want the 4 layouts twice", userData)
	}
	if len(totals) != 4 {
		t.Errorf("%d layouts of the image form rendered, want the 4 of the AWS control plane", len(totals))
	}
	t.Logf("%d names planted in the clean renders, each found", planted)
	for layout, pair := range totals {
		if pair[1] == 0 {
			t.Errorf("%s: no occurrence with the constants carried: the scan does not see the words the input takes out", layout)
		}
		if pair[0] >= pair[1] {
			t.Errorf("%s: %d occurrences with the constants from the image, %d with them carried: the input takes nothing out", layout, pair[0], pair[1])
		}
	}
}

// The values file of the image form of the first boot, in the staging folder
// of the first-boot program, which places it at its final path.
const valuesPath = "/var/lib/node-firstboot/values.json"

// The names of the fields the values contract of the first-boot program marks
// required, read from infra/providers/_shared/tests/firstboot-required-fields.txt,
// a copy of the contract's required rows that names its source.
func requiredFieldNames(t *testing.T) []string {
	t.Helper()
	return namesOf(t, "firstboot-required-fields.txt")
}

// The fields the defaults file of the machine image provides when the values
// omit them, read from infra/providers/_shared/tests/firstboot-image-defaults.txt:
// a required field among them counts as present.
func imageDefaultNames(t *testing.T) []string {
	t.Helper()
	return namesOf(t, "firstboot-image-defaults.txt")
}

// namesOf reads one name per line of a list of infra/providers/_shared/tests,
// a line that starts with # being a comment.
func namesOf(t *testing.T, list string) []string {
	t.Helper()
	text, err := os.ReadFile(filepath.Clean(filepath.Join(repo, "infra", "providers", "_shared", "tests", list)))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, line := range strings.Split(string(text), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			names = append(names, line)
		}
	}
	return names
}

// missingValues reads the values file of an image-form first boot (one JSON
// line under its content key) and returns the names it does not carry or
// carries as null.
func missingValues(userData []byte, names []string) ([]string, error) {
	lines := strings.Split(string(userData), "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != "- path: "+valuesPath {
			continue
		}
		for j := i + 1; j+1 < len(lines) && j < i+4; j++ {
			if strings.TrimSpace(lines[j]) != "content: |" {
				continue
			}
			var values map[string]json.RawMessage
			if err := json.Unmarshal([]byte(strings.TrimSpace(lines[j+1])), &values); err != nil {
				return nil, err
			}
			var missing []string
			for _, n := range names {
				if v, ok := values[n]; !ok || string(v) == "null" {
					missing = append(missing, n)
				}
			}
			return missing, nil
		}
		return nil, errors.New("the values file has no content line")
	}
	return nil, errors.New("no " + valuesPath + " in the user data")
}

// The list of required fields is the contract's 22 names, and a value that is
// absent or null is reported missing, so the check of the AWS layouts can fail.
func TestTheRequiredFieldsAreReadFromTheValuesFile(t *testing.T) {
	names := requiredFieldNames(t)
	seen := map[string]bool{}
	for _, n := range names {
		seen[n] = true
	}
	if len(names) != 22 || len(seen) != 22 {
		t.Errorf("%d required names (%d distinct), want the contract's 22", len(names), len(seen))
	}
	if d := imageDefaultNames(t); len(d) != 6 || !slices.Contains(names, d[0]) {
		t.Errorf("the image's defaults %v, want the six the contract names, the first of them required", d)
	}
	doc := "#cloud-config\nwrite_files:\n  - path: " + valuesPath + "\n    permissions: '0600'\n    content: |\n      {\"deployment_id\":\"x\",\"provider\":null}\nruncmd: []\n"
	missing, err := missingValues([]byte(doc), []string{"deployment_id", "provider", "org_name"})
	if err != nil || strings.Join(missing, " ") != "provider org_name" {
		t.Errorf("missing %v (%v), want provider and org_name", missing, err)
	}
	if _, err := missingValues([]byte("#cloud-config\nwrite_files: []\n"), names); err == nil {
		t.Error("user data without the values file passes")
	}
}

// The control-plane template leaves a value of the parent to the defaults file
// of the machine image only where both are the same: it compares with the
// default of contract C5, and the parent's API address with the provisioner's
// own default, which is what the generator of that file writes. The origin
// registry's host is never left out: a region that read it from the image
// started with another origin registry than its peer.
func TestTheTemplateLeavesOnlyEqualValuesToTheImage(t *testing.T) {
	text, err := os.ReadFile(filepath.Clean(filepath.Join(repo, "infra", "providers", "_shared", "cloudinit-control-plane.tftpl")))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(repo, "docs", "contracts", "c5-upstream-variables.schema.json")))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties map[string]struct {
			Default string `json:"default"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	compared := regexp.MustCompile(`(?s)parent_defaults_from_image && lookup\(\{(.*?)\}, k, null\) == v`).FindAllStringSubmatch(string(text), -1)
	if len(compared) != 1 {
		t.Fatalf("%d comparisons with the image's defaults in the template, want one", len(compared))
	}
	got := map[string]string{}
	for _, m := range regexp.MustCompile(`([A-Z_]+)\s*=\s*"([^"]*)"`).FindAllStringSubmatch(compared[0][1], -1) {
		got[m[1]] = m[2]
	}
	want := map[string]string{}
	for _, k := range []string{"GITOPS_REPO_URL", "REGISTRY_PATH_CHARTS", "REGISTRY_PATH_RELEASE"} {
		if want[k] = schema.Properties[k].Default; want[k] == "" {
			t.Errorf("contract C5 has no default for %s", k)
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("the template compares with %v, contract C5's defaults are %v", got, want)
	}
	if left := `{ catalyst_api_url = catalyst_api_url } : k => v if !(parent_defaults_from_image && v == "` + imageParentAPIURL(t) + `")`; strings.Count(string(text), left) != 1 {
		t.Error("the template does not compare the parent's API address with the provisioner's own default")
	}
	if regexp.MustCompile(`parent_defaults_from_image && contains\(`).Match(text) {
		t.Error("the template leaves a variable to the image without comparing its value")
	}
}

// imageParentAPIURL is the parent's API address the generator of the image's
// defaults file reads: the provisioner's own default.
func imageParentAPIURL(t *testing.T) string {
	t.Helper()
	text, err := os.ReadFile(filepath.Clean(filepath.Join(repo, "products", "catalyst", "bootstrap", "api", "internal", "provisioner", "provisioner.go")))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`env\("CATALYST_API_PUBLIC_URL", "([^"]+)"\)`).FindSubmatch(text)
	if m == nil {
		t.Fatal("the provisioner has no default for CATALYST_API_PUBLIC_URL")
	}
	return string(m[1])
}

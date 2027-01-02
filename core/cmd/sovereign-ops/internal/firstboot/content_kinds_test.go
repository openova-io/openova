package firstboot

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// A node whose image carries the content of another processor kind stops before
// its first step: K3s is not installed, and the error names both kinds.
func TestTheContentOfAnotherProcessorKindIsRefusedBeforeK3s(t *testing.T) {
	other := map[string]string{"amd64": "arm64", "arm64": "amd64"}[runtime.GOARCH]
	for name, c := range map[string]struct{ mark, have string }{
		"another kind": {other + "\n", other},
		"no mark":      {"", "missing"},
	} {
		t.Run(name, func(t *testing.T) {
			b, f, log := newTestBoot(t, "", nil)
			if c.mark == "" {
				if err := os.Remove(filepath.Join(b.root, contentArch)); err != nil {
					t.Fatal(err)
				}
			} else {
				put(t, b.root, contentArch, c.mark)
			}
			_, err := runBoot(context.Background(), b, "v1")
			want := "the content is for " + c.have + " and this machine is " + runtime.GOARCH
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("got %v, want %q", err, want)
			}
			if !strings.Contains(log.String(), want) {
				t.Errorf("the boot's log does not say it: %s", log)
			}
			if len(f.cmds) != 0 {
				t.Errorf("a step ran before the refusal: %v", f.cmds)
			}
			if _, err := os.Stat(b.path(doneDir)); err == nil {
				t.Error("a step is marked done")
			}
		})
	}
}

type pinnedFile struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Path   string `json:"path"`
}

type pinnedInput struct {
	Name string `json:"name"`
	pinnedFile
	AMD64 *pinnedFile `json:"amd64"`
	ARM64 *pinnedFile `json:"arm64"`
}

var (
	kindWord  = regexp.MustCompile(`amd64|x86_64|arm64|aarch64`)
	armWord   = regexp.MustCompile(`arm64|aarch64`)
	intelWord = regexp.MustCompile(`amd64|x86_64`)
)

// pinnedForBoth tells what a list of pinned inputs lacks for one of the two
// processor kinds. A file that a machine runs, or that holds what it runs,
// differs between the kinds; it is known by its place and by a kind in its
// name, not by a list kept here.
func pinnedForBoth(manifest, containerfile string) []string {
	var m struct {
		Inputs []pinnedInput `json:"inputs"`
	}
	if err := yaml.Unmarshal([]byte(manifest), &m); err != nil {
		return []string{err.Error()}
	}
	var problems []string
	say := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	whole := func(f pinnedFile) bool {
		return strings.HasPrefix(f.URL, "https://") && sha256Text.MatchString(f.SHA256)
	}
	branches := map[string]string{}
	for _, kind := range []string{"amd64", "arm64"} {
		_, after, _ := strings.Cut(containerfile, "\n      "+kind+") \\\n")
		branches[kind], _, _ = strings.Cut(after, ";; \\\n")
	}
	if len(m.Inputs) == 0 {
		say("no input")
	}
	for _, in := range m.Inputs {
		if in.AMD64 == nil && in.ARM64 == nil {
			ofOneKind := kindWord.MatchString(in.URL+" "+in.Path) || strings.HasPrefix(in.Path, "/usr/local/bin/") ||
				strings.HasPrefix(in.Path, "/var/lib/rancher/")
			switch {
			case ofOneKind:
				say("%s: one file for both kinds, and it is a file of one kind: name it for amd64 and for arm64", in.Name)
			case !whole(in.pinnedFile):
				say("%s: no address or no sum", in.Name)
			}
			continue
		}
		if in.URL != "" || in.SHA256 != "" {
			say("%s: a file for both kinds beside the files of each", in.Name)
		}
		for kind, f := range map[string]*pinnedFile{"amd64": in.AMD64, "arm64": in.ARM64} {
			if f == nil || !whole(*f) {
				say("%s: nothing for %s", in.Name, kind)
				continue
			}
			wrong := armWord
			if kind == "arm64" {
				wrong = intelWord
			}
			if wrong.MatchString(f.URL + " " + f.Path) {
				say("%s: the file for %s is of the other kind", in.Name, kind)
			}
			if !strings.Contains(branches[kind], "'"+f.URL+"'") || !strings.Contains(branches[kind], " "+f.SHA256+" ") {
				say("%s: the Containerfile does not take it for %s", in.Name, kind)
			}
		}
		if in.AMD64 != nil && in.ARM64 != nil && in.AMD64.SHA256 == in.ARM64.SHA256 {
			say("%s: one sum for both kinds", in.Name)
		}
	}
	slices.Sort(problems)
	return problems
}

func TestTheNodeContentIsPinnedForBothKinds(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "infra", "node-content", name)) // #nosec G304 -- a file of the repository
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	manifest, containerfile := read("manifest.yaml"), read("Containerfile")
	if p := pinnedForBoth(manifest, containerfile); len(p) != 0 {
		t.Fatalf("the node content:\n%s", strings.Join(p, "\n"))
	}
	if !strings.Contains(containerfile, `echo "${TARGETARCH}" > /out`+contentArch+";") {
		t.Errorf("the Containerfile does not write %s", contentArch)
	}

	part := regexp.MustCompile(`(?m)^    arm64:\n(      .*\n)+`).FindAllString(manifest, -1)
	if len(part) < 3 {
		t.Fatalf("%d files for arm64", len(part))
	}
	sum := regexp.MustCompile(`[0-9a-f]{64}`)
	for name, c := range map[string]struct{ manifest, containerfile, want string }{
		"only amd64":        {strings.Replace(manifest, part[0], "", 1), containerfile, "k3s: nothing for arm64"},
		"no sum for arm64":  {strings.Replace(manifest, sum.FindString(part[1]), "", 1), containerfile, "k3s-airgap-images: nothing for arm64"},
		"another sum":       {manifest, strings.Replace(containerfile, sum.FindString(part[0]), strings.Repeat("0", 64), 1), "k3s: the Containerfile does not take it for arm64"},
		"the kind is amd64": {strings.Replace(manifest, "linux-arm64", "linux-amd64", 1), containerfile, "helm: the file for arm64 is of the other kind"},
		"a flat program": {"inputs:\n- {name: tool, url: 'https://x/tool', sha256: '" + strings.Repeat("1", 64) + "', path: /usr/local/bin/tool}\n", "",
			"tool: one file for both kinds, and it is a file of one kind"},
		"a flat file of a kind": {"inputs:\n- {name: notes, url: 'https://x/notes-aarch64', sha256: '" + strings.Repeat("1", 64) + "', path: /usr/local/share/notes}\n", "",
			"notes: one file for both kinds"},
		"no input": {"inputs: []\n", "", "no input"},
	} {
		if p := strings.Join(pinnedForBoth(c.manifest, c.containerfile), "\n"); !strings.Contains(p, c.want) {
			t.Errorf("%s: %q, want %q", name, p, c.want)
		}
	}
}

// firstBootFiles are the files the packs give a machine for its first boot.
func firstBootFiles(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "..", "..", "..", "..", "infra", "providers")
	var files []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".tftpl") {
			files = append(files, p)
		}
		return err
	})
	if err != nil || len(files) < 5 {
		t.Fatalf("%d templates, %v", len(files), err)
	}
	return files
}

// A first-boot file that names a processor kind works on that kind alone: the
// machine is asked instead.
func TestNoFirstBootFileNamesAProcessorKind(t *testing.T) {
	for _, file := range firstBootFiles(t) {
		b, err := os.ReadFile(filepath.Clean(file))
		if err != nil {
			t.Fatal(err)
		}
		for i, l := range strings.Split(string(b), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(l), "#") && armOrIntel(l) {
				t.Errorf("%s:%d names a processor kind: %s", file, i+1, strings.TrimSpace(l))
			}
		}
	}
}

// armOrIntel tells whether a line takes a file of one kind. The one kind a
// line may name is the one whose files carry no kind in their name, and only
// to leave the name away for it.
func armOrIntel(l string) bool {
	return kindWord.MatchString(strings.NewReplacer(`[ $a = amd64 ] ||`, "", `f=$${f%-amd64}`, "").Replace(l))
}

// A worker takes K3s for its own processor, by the sum of that processor's
// release file, and refuses a file of another sum. The step of each template
// runs here with a stand-in for the network.
func TestAWorkerTakesTheK3sOfItsOwnProcessor(t *testing.T) {
	ran := 0
	for _, file := range firstBootFiles(t) {
		b, err := os.ReadFile(filepath.Clean(file))
		if err != nil {
			t.Fatal(err)
		}
		step := ""
		for _, item := range regexp.MustCompile(`(?m)^ *- `).Split(string(b), -1) {
			if strings.HasPrefix(item, "|\n") && strings.Contains(item, "/sha256sum-") {
				step = strings.TrimPrefix(item, "|\n")
			}
		}
		if step == "" {
			continue
		}
		ran++
		for name, c := range map[string]struct{ kind, served, want string }{
			"amd64":       {"amd64", "k3s", "the amd64 program"},
			"arm64":       {"arm64", "k3s-arm64", "the arm64 program"},
			"another sum": {"arm64", "k3s-arm64 broken", ""},
		} {
			t.Run(filepath.Base(filepath.Dir(file))+" "+name, func(t *testing.T) {
				dir := t.TempDir()
				write := func(p, data string, mode os.FileMode) {
					p = filepath.Join(dir, p)
					if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(p, []byte(data), mode); err != nil {
						t.Fatal(err)
					}
				}
				// The release's list names other files too, one of them with a
				// name that ends as the program's does.
				for kind, program := range map[string]string{"amd64": "k3s", "arm64": "k3s-arm64"} {
					data := "the " + kind + " program"
					write("net/sha256sum-"+kind+".txt", sumOf("x")+"  k3s-airgap-images-"+kind+".tar\n"+sumOf(data)+"  "+program+"\n", 0o600)
					if strings.Contains(c.served, "broken") {
						data += " cut short"
					}
					write("net/"+program, data, 0o600)
				}
				write("stubs/dpkg", "#!/bin/sh\necho "+c.kind+"\n", 0o700)
				write("stubs/sleep", "#!/bin/sh\n", 0o700)
				write("stubs/curl", "#!/bin/sh\nout=\nfor a; do [ \"$last\" = -o ] && out=$a; [ \"$a\" = -O ] && named=1; last=$a; done\n"+
					"f="+dir+"/net/${last##*/}\n[ -z \"$named\" ] || out=${last##*/}\nif [ -n \"$out\" ]; then cp $f $out; else cat $f; fi\n", 0o700)
				write("tmp/.keep", "", 0o600)
				write("state/.keep", "", 0o600)
				write("bin/.keep", "", 0o600)
				script := strings.NewReplacer("$${", "${", "${k3s_release_url}", "https://release.example/v1%2Bk3s1", "${state_dir}", dir+"/state",
					"/var/lib/catalyst", dir+"/state", "/usr/local/bin", dir+"/bin", "cd /tmp", "cd "+dir+"/tmp").Replace(step)
				cmd := exec.Command("sh", "-c", script) // #nosec G204 -- the template's own step
				cmd.Env = []string{"PATH=" + dir + "/stubs:/usr/bin:/bin"}
				out, err := cmd.CombinedOutput()
				got, _ := os.ReadFile(filepath.Join(dir, "bin", "k3s")) // #nosec G304 -- the test's own folder
				if string(got) != c.want || (err == nil) != (c.want != "") {
					t.Fatalf("installed %q, want %q (%v)\n%s", got, c.want, err, out)
				}
				if _, err := os.Stat(filepath.Join(dir, "state", "k3s-install-FAILED")); (err == nil) != (c.want == "") {
					t.Errorf("the mark of a failed installation: %v", err)
				}
			})
		}
	}
	if ran < 4 {
		t.Errorf("%d templates install K3s, want the four workers", ran)
	}
}

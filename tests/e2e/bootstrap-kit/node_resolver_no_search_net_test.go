package bootstrapkit

// A node's resolver file names servers and no search domain.
//
// The kubelet puts the search domains of the node's resolver file behind the
// three cluster domains of every Pod. With ndots:5 a Pod then asks for each
// name of fewer than five dots once with that domain appended, before it asks
// for the name itself, and the cluster's name servers forward that question to
// the network's resolver. The domain comes from the network's DHCP, through
// the file systemd-resolved writes.
//
// The test runs the lines of each first-boot template that write
// /etc/resolv.conf, on a folder in place of the node's root, and reads the
// file they leave. A new template without such lines fails.

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	nrsResolved = "/run/systemd/resolve/resolv.conf"
	nrsServers  = "nameserver 192.0.2.53\nnameserver 192.0.2.54\n"
	nrsFull     = "# This file is managed by man:systemd-resolved(8). Do not edit.\n" + nrsServers + "search dhcp.example\n"
	nrsStub     = "nameserver 127.0.0.53\nsearch dhcp.example\n"
)

var (
	nrsDirective = regexp.MustCompile(`%\{[^}]*\}`)
	nrsK3sStart  = regexp.MustCompile(`INSTALL_K3S_EXEC=|systemctl enable --now k3s-agent\.service`)
)

// nrsStep gives the lines of a template's runcmd that name a resolver file,
// and whether all of them stand before the line that starts k3s.
func nrsStep(text string) (step string, beforeK3s bool) {
	var lines []string
	last, start, inRun := -1, -1, false
	for i, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(nrsDirective.ReplaceAllString(l, ""))
		switch {
		case l == "runcmd:":
			inRun = true
		case !inRun || strings.HasPrefix(l, "#"):
		case start < 0 && nrsK3sStart.MatchString(l):
			start = i
		case strings.Contains(l, "/etc/resolv.") || strings.Contains(l, nrsResolved):
			lines, last = append(lines, strings.TrimPrefix(l, "- ")), i
		}
	}
	return strings.Join(lines, "\n"), last >= 0 && last < start
}

// nrsRun runs the lines with root in front of /etc and /run and returns the
// path of the resolver file they leave.
func nrsRun(t *testing.T, step, resolved string) string {
	t.Helper()
	root := t.TempDir()
	for p, data := range map[string]string{nrsResolved: resolved, "/run/systemd/resolve/stub-resolv.conf": nrsStub} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "etc"), 0o750); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(root, "etc", "resolv.conf")
	if err := os.Symlink(filepath.Join(root, "run/systemd/resolve/stub-resolv.conf"), conf); err != nil {
		t.Fatal(err)
	}
	script := strings.NewReplacer("/etc/r", root+"/etc/r", "/run/systemd/", root+"/run/systemd/").Replace(step)
	// The exit code of the last line is not judged: cloud-init does not stop on it.
	out, _ := exec.Command("sh", "-c", script).CombinedOutput() //nolint:gosec // G204: the lines of the tree under test, in a folder of the test
	t.Logf("step:\n%s\noutput: %s", step, out)
	return conf
}

func TestNodeResolver_NoSearchDomainReachesThePods(t *testing.T) {
	root := repoRoot(t)
	var files []string
	for _, g := range []string{
		"infra/providers/*/cloudinit-*.tftpl",
		"infra/providers/*/day2/nodepool/cloudinit-*.tftpl",
		"platform/cluster-autoscaler-*/chart/templates/_worker-cloudinit.tpl",
	} {
		m, err := filepath.Glob(filepath.Join(root, g))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	checked := 0
	for _, f := range files {
		rel, _ := filepath.Rel(root, f)
		// The machines of the local pack are containers without
		// systemd-resolved; their step machine_resolver writes a plain list.
		if strings.HasPrefix(rel, "infra/providers/local/") {
			continue
		}
		checked++
		t.Run(rel, func(t *testing.T) {
			b, err := os.ReadFile(f) //nolint:gosec // G304: a file of the repository, named by the test
			if err != nil {
				t.Fatal(err)
			}
			step, before := nrsStep(string(b))
			if step == "" {
				t.Fatal("no line of runcmd writes /etc/resolv.conf: the search domain of the network's DHCP reaches every Pod")
			}
			if !before {
				t.Error("/etc/resolv.conf is written after k3s starts: the kubelet reads the old file")
			}
			conf := nrsRun(t, step, nrsFull)
			if got, err := os.ReadFile(conf); err != nil || string(got) != nrsServers { //nolint:gosec // G304: a file the test made
				t.Errorf("/etc/resolv.conf = %q (%v), want the name servers only: %q", got, err, nrsServers)
			}
			// No server known yet: the node keeps a link to a file
			// systemd-resolved fills, never an empty file, so DNS self-heals
			// once a server is known. The link must point at the resolver's
			// own uplink file, NEVER at the now-disabled stub (whose file keeps
			// the DHCP search domain and no longer answers on 127.0.0.53), and
			// following it must resolve with no search domain.
			conf = nrsRun(t, step, "# no server\n")
			st, err := os.Lstat(conf)
			if err != nil || st.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("without a known server /etc/resolv.conf must stay a link (%v)", err)
			}
			if target, _ := os.Readlink(conf); !strings.HasSuffix(target, nrsResolved) {
				t.Errorf("without a known server /etc/resolv.conf links %q, want the resolver's own file %q — never the disabled stub, which keeps the search domain and a dead 127.0.0.53", target, nrsResolved)
			}
			if got, err := os.ReadFile(conf); err != nil || strings.Contains(string(got), "search ") { //nolint:gosec // G304: a file the test made
				t.Errorf("without a known server /etc/resolv.conf resolves to %q (%v), want a search-free file (the kubelet hands its search domains to every Pod)", got, err)
			}
		})
	}
	if checked < 7 {
		t.Fatalf("%d first-boot templates checked, want at least 7", checked)
	}
}

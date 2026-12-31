package firstboot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const mine = "of the owner, with his secret"

// The owner uses kubectl and helm as root after the installation. Each of the
// four folders holds something of his: it stays, it is named, and what the
// first boot left beside it goes.
func TestWhatTheOwnerKeepsInRootsHomeStays(t *testing.T) {
	owners := map[string]string{
		"/root/.kube":             "/root/.kube/config",
		"/root/.config/helm":      "/root/.config/helm/registry/config.json",
		"/root/.cache/helm":       "/root/.cache/helm/repository/of-the-owner-1.0.0.tgz",
		"/root/.local/share/helm": "/root/.local/share/helm/plugins/one/plugin.yaml",
	}
	if len(owners) != len(homeFolders) {
		t.Fatal("a folder has no case")
	}
	for _, erase := range []bool{false, true} {
		for _, dir := range homeFolders {
			s := newStandIn(t)
			s.ready(testPlan(diskA))
			s.install()
			s.put(owners[dir], mine)
			out, err := s.m.remove(context.Background(), erase)
			s.must(err)
			text, last := strings.Join(out, "\n"), out[len(out)-1]
			if s.read(owners[dir]) != mine {
				t.Errorf("%s is gone", owners[dir])
			}
			if !strings.Contains(text, `"check":"left","state":"stated","subject":"`+dir+`"`) || strings.Contains(text, mine) {
				t.Errorf("%s is not named, or its content is: %s", dir, text)
			}
			if strings.Contains(last, nothingLeft) || !strings.Contains(last, dir) || strings.Contains(last, "the data is kept") == erase {
				t.Errorf("the last line: %s", last)
			}
			for _, p := range append([]string{"/root/.config/helm/repositories.yaml", "/root/.config/helm/repositories.lock"}, homeOfTheFirstBoot...) {
				if s.m.exists(p) {
					t.Errorf("%s of the first boot is left", p)
				}
			}
			for _, other := range homeFolders {
				if other != dir && s.m.exists(other) {
					t.Errorf("%s is empty and left", other)
				}
			}
		}
	}
}

// With the data kept, the run that erases it says again what stays.
func TestWhatStaysIsNamedByEveryRun(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	s.put("/root/.kube/config", mine)
	for _, erase := range []bool{false, false, true} {
		out, err := s.m.remove(context.Background(), erase)
		s.must(err)
		if last := out[len(out)-1]; !strings.Contains(last, "/root/.kube") {
			t.Errorf("%s", last)
		}
	}
	if s.read("/root/.kube/config") != mine {
		t.Error("it is gone")
	}
}

// Helm's list and kubectl's answers are one place for every cluster.
func TestWhatIsSharedInRootsHomeStaysWhole(t *testing.T) {
	const list = "/root/.config/helm/repositories.yaml"
	index, answers := homeOfTheFirstBoot[2], homeOfTheFirstBoot[1]
	for name, text := range map[string]string{
		"another repository":                    helmList(ownEntry, "- name: one\n  url: https://charts.example.test\n"),
		"the same with a password of the owner": helmList(strings.Replace(ownEntry, `password: ""`, "password: his", 1)),
		"another place under the same name":     helmList(strings.Replace(ownEntry, "helm.cilium.io", "charts.example.test", 1)),
		"no list at all":                        "{ of the owner",
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			s.ready(testPlan(diskA))
			s.install()
			s.put(list, text)
			s.put("/root/.kube/cache/discovery/api.example.test_443/v1/serverresources.json", mine)
			out, err := s.m.remove(context.Background(), true)
			s.must(err)
			if s.read(list) != text || !s.m.exists(index) || !s.m.exists(answers) {
				t.Error("helm's list, the index it names or the kept answers were changed")
			}
			if s.m.exists("/root/.kube/cache/discovery/127.0.0.1_6443") {
				t.Error("what kubectl kept of this cluster is left")
			}
			if said := strings.Contains(strings.Join(out, "\n"), "helm repo remove"); said != (name == "another repository") {
				t.Errorf("the entry of the first boot is said to be there: %v", said)
			}
		})
	}
}

// Behind a link lies something else than what the first boot wrote.
func TestNothingIsDeletedOverALinkInRootsHome(t *testing.T) {
	for _, dir := range []string{"/root/.kube", "/root/.cache"} {
		s := newStandIn(t)
		s.ready(testPlan(diskA))
		s.install()
		s.must(os.Rename(filepath.Join(s.root, dir), filepath.Join(s.root, "/srv")))
		s.must(os.Symlink("../srv", filepath.Join(s.root, dir)))
		before := s.state("/proc", "/sys", "/var", "/etc", "/usr", "/opt", "/boot", "/dev", "/run", "/root/.config", "/root/.kube/cache", "/root/.local")
		out, err := s.m.remove(context.Background(), true)
		s.must(err)
		after := s.state("/proc", "/sys", "/var", "/etc", "/usr", "/opt", "/boot", "/dev", "/run", "/root/.config", "/root/.kube/cache", "/root/.local")
		for p, was := range before {
			if (strings.HasPrefix(p, "/srv") || p == dir) && after[p] != was {
				t.Errorf("%s: %q, was %q", p, after[p], was)
			}
		}
		if last := out[len(out)-1]; !strings.Contains(last, dir) {
			t.Errorf("%s", last)
		}
	}
}

// A folder that was there and empty before is there and empty again.
func TestAnEmptyFolderOfTheOwnerInRootsHomeStays(t *testing.T) {
	s := newStandIn(t)
	for _, dir := range homeFolders {
		s.must(os.MkdirAll(filepath.Join(s.root, dir), 0o700))
	}
	before := s.state("/proc", "/sys", "/usr/local")
	s.ready(testPlan(diskA))
	s.install()
	out, err := s.m.remove(context.Background(), true)
	s.must(err)
	if d := diff(before, s.state("/proc", "/sys", "/usr/local")); d != nil || !strings.HasSuffix(out[len(out)-1], nothingLeft) {
		t.Errorf("%v, %v", d, out)
	}
}

// The names the removal deletes by are those the first boot gives to helm.
func TestTheRemovalKnowsTheChartOfTheFirstBoot(t *testing.T) {
	steps, err := os.ReadFile("steps.go")
	if err != nil {
		t.Fatal(err)
	}
	version := strings.TrimSuffix(strings.TrimPrefix(helmChart, "cilium-"), ".tgz")
	for _, want := range []string{`"repo", "add", "` + helmRepository + `", "` + helmRepositoryURL + `/"`, `"--version", "` + version + `"`} {
		if !strings.Contains(string(steps), want) {
			t.Errorf("the first boot does not say %s", want)
		}
	}
}

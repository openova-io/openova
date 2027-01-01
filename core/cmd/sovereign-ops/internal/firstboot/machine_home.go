package firstboot

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
	"sigs.k8s.io/yaml"
)

// homeFolders are where kubectl and helm keep their things for root. The first
// boot uses both programs, and the owner does so too, for clusters of his own.
// The check refuses a machine that has anything there, but the installation
// stands for months after it: so none of these folders is ever deleted whole.
var homeFolders = []string{kubeHome, helmConfig, helmCache, "/root/.local/share/helm"}

const (
	kubeHome   = "/root/.kube"
	helmConfig = "/root/.config/helm"
	helmCache  = "/root/.cache/helm"

	// The one repository the first boot tells helm of, and the chart it takes from it.
	helmRepository    = "cilium"
	helmRepositoryURL = "https://helm.cilium.io"
	helmChart         = "cilium-1.20.4.tgz"

	// localCluster is how kubectl names the installation's own API in its cache.
	localCluster = "127.0.0.1_6443"
)

// clearHome deletes in root's home what the first boot's kubectl and helm left
// there, and then each folder that is empty and was not there before.
func (m *machine) clearHome(rec *record) error {
	folders := func(list ...string) error {
		for _, p := range list {
			if slices.Contains(rec.Before, p) || m.overLink(p) {
				continue
			}
			// Rmdir takes an empty folder only, never a link or a file.
			err := unix.Rmdir(m.path(p))
			if err != nil && !slices.ContainsFunc([]error{unix.ENOENT, unix.ENOTEMPTY, unix.EEXIST, unix.ENOTDIR, unix.EBUSY}, func(e error) bool { return errors.Is(err, e) }) {
				return &fs.PathError{Op: "rmdir", Path: p, Err: err}
			}
		}
		return nil
	}
	discovery, answers := kubeHome+"/cache/discovery", kubeHome+"/cache/http"
	if err := m.clearOwn(discovery + "/" + localCluster); err != nil {
		return err
	}
	if err := folders(discovery); err != nil {
		return err
	}
	// The kept answers do not say whose they are. Only without another cluster
	// beside them they are the installation's.
	if !m.exists(discovery) {
		if err := m.clearOwn(answers); err != nil {
			return err
		}
	}
	// While helm's list names the repository, its index belongs to the list.
	if m.onlyOurRepository() {
		if err := m.clearFile(helmConfig + "/repositories.yaml"); err != nil {
			return err
		}
	}
	if !m.exists(helmConfig + "/repositories.yaml") {
		if st, err := os.Lstat(m.path(helmConfig + "/repositories.lock")); err == nil && st.Size() == 0 {
			if err := m.clearFile(helmConfig + "/repositories.lock"); err != nil {
				return err
			}
		}
		for _, n := range []string{helmRepository + "-index.yaml", helmRepository + "-charts.txt"} {
			if err := m.clearFile(helmCache + "/repository/" + n); err != nil {
				return err
			}
		}
	}
	if err := m.clearFile(helmCache + "/repository/" + helmChart); err != nil {
		return err
	}
	return folders(append([]string{kubeHome + "/cache", helmCache + "/repository"}, homeFolders...)...)
}

// statHome names what is still in the folders: it is the owner's, or this
// program does not know it as its own.
func (m *machine) statHome(f *findings) {
	for _, dir := range homeFolders {
		if !m.filled(dir) {
			continue
		}
		what := dir
		if list, err := os.ReadDir(m.path(dir)); err == nil {
			var names []string
			for _, e := range list {
				names = append(names, e.Name())
			}
			what = strings.Join(names, ", ")
		}
		reason, repair := "this program does not know it as its own, so it stays: "+what, "nothing has to be done; when nobody needs it, delete it yourself"
		if dir == helmConfig && slices.ContainsFunc(m.repositories(), ourRepository) {
			reason += ". Helm's list also names the repository " + helmRepository + ", which this program added, beside others"
			repair += ", and take that repository out of the list (helm repo remove " + helmRepository + ")"
		}
		f.add(foundLeft, findingStated, dir, reason, repair)
	}
}

// overLink tells whether p, or a folder above it, is reached over a link: what
// lies behind one is not where the first boot put its own.
func (m *machine) overLink(p string) bool {
	for ; p != "/" && p != "."; p = path.Dir(p) {
		if st, err := os.Lstat(m.path(p)); err == nil && st.Mode()&fs.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

func (m *machine) clearOwn(p string) error {
	if m.overLink(p) {
		return nil
	}
	return m.clear(p)
}

// clearFile deletes the file p, and nothing else that has its name.
func (m *machine) clearFile(p string) error {
	if st, err := os.Lstat(m.path(p)); err != nil || !st.Mode().IsRegular() {
		return nil
	}
	return m.clearOwn(p)
}

// repositories is helm's list for root; one that cannot be read is empty, and
// then nothing is deleted for it.
func (m *machine) repositories() []map[string]any {
	var list struct {
		Repositories []map[string]any `json:"repositories"`
	}
	if err := yaml.Unmarshal([]byte(m.text(helmConfig+"/repositories.yaml")), &list); err != nil {
		return nil
	}
	return list.Repositories
}

func (m *machine) onlyOurRepository() bool {
	list := m.repositories()
	return len(list) == 1 && ourRepository(list[0])
}

// ourRepository tells whether an entry of helm's list is as the first boot adds
// it: one with a name or a password of the owner in it is his.
func ourRepository(entry map[string]any) bool {
	url, _ := entry["url"].(string)
	if entry["name"] != helmRepository || strings.TrimSuffix(url, "/") != helmRepositoryURL {
		return false
	}
	for k, v := range entry {
		if k != "name" && k != "url" && v != nil && v != "" && v != false {
			return false
		}
	}
	return true
}

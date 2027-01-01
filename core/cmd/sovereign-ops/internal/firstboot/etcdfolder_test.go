package firstboot

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const regionFolder = "etcd/region-a"

// etcdFile is the file as user data writes it: the same on every
// control-plane server of a region. Its two keys hold every text the shell form
// looks for in the generated files: a key is given by the cloud and stays as it is.
const etcdFile = `etcd-snapshot-schedule-cron: "0 */12 * * *"
etcd-snapshot-retention: 5
etcd-s3: true
etcd-s3-endpoint: "s3.example.test"
etcd-s3-region: "region-1"
etcd-s3-bucket: "etcd-s3-folder"
etcd-s3-folder: "` + regionFolder + `"
etcd-s3-access-key: "podA_/A_/K"
etcd-s3-secret-key: "S,A_/config-folder:A_"
`

// snapshotStore is the bucket: the time of every object by its key.
type snapshotStore map[string]int

// upload does what K3s does for a scheduled snapshot of a server, with the
// server's own file (pkg/etcd/snapshot.go and pkg/etcd/s3/s3.go, v1.35.10):
// it puts the object and its metadata into the folder, lists every key that
// begins with <folder>/etcd-snapshot, and removes all but the newest of them
// up to the retention, each by its name in the folder.
func (s snapshotStore) upload(t *testing.T, root, node string, at int) (removed []string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, etcdBackup)) // #nosec G304 -- a file of the test's own fake root
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Folder    string `json:"etcd-s3-folder"`
		Retention int    `json:"etcd-snapshot-retention"`
	}
	if err := yaml.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("etcd-snapshot-%s-%d", node, at)
	s[path.Join(c.Folder, name)] = at
	s[path.Join(c.Folder, ".metadata", name)] = at
	var found []string
	for key := range s {
		if strings.HasPrefix(key, path.Join(c.Folder, "etcd-snapshot")) {
			found = append(found, key)
		}
	}
	slices.SortFunc(found, func(a, b string) int { return s[b] - s[a] })
	for _, key := range found[min(c.Retention, len(found)):] {
		base := path.Base(key)
		removed = append(removed, base)
		delete(s, path.Join(c.Folder, base))
		delete(s, path.Join(c.Folder, ".metadata", base))
	}
	return removed
}

// of returns the times of a server's snapshots in the region, wherever they
// lie, the newest first.
func (s snapshotStore) of(node string) (times []int) {
	for key, at := range s {
		if path.Base(key) == fmt.Sprintf("etcd-snapshot-%s-%d", node, at) && path.Base(path.Dir(key)) != ".metadata" {
			times = append(times, at)
		}
	}
	slices.Sort(times)
	slices.Reverse(times)
	return times
}

// atInstall is a runner that calls look when the installer of K3s runs.
type atInstall struct {
	*fakeRunner
	look func()
}

func (r atInstall) Run(ctx context.Context, c Cmd) ([]byte, error) {
	if c.Name == "sh" && len(c.Args) == 1 && strings.HasSuffix(c.Args[0], "/k3s-install.sh") {
		r.look()
	}
	return r.fakeRunner.Run(ctx, c)
}

// rendered is a fake node on which the program's step render has run.
func rendered(t *testing.T) (*boot, *fakeRunner) {
	t.Helper()
	b, f, _ := newTestBoot(t, "", nil)
	v, err := LoadValues(b.values)
	if err != nil {
		t.Fatal(err)
	}
	b.v = v
	if err := b.render(context.Background()); err != nil {
		t.Fatal(err)
	}
	return b, f
}

// imageForm runs the step k3s of the program on a server.
func imageForm(t *testing.T, node string) string {
	b, f := rendered(t)
	put(t, b.root, etcdBackup, etcdFile)
	b.hostname = func() (string, error) { return node, nil }
	b.r = atInstall{f, func() {
		if !strings.Contains(read(t, b.root), "/"+node+"\"\n") {
			t.Error("K3s starts before the file names the server's own folder")
		}
	}}
	for range 2 { // a second run of the step changes nothing more
		if err := b.k3s(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	return b.root
}

// shellForm runs the lines of the template's runcmd that touch the file. The
// line edits two more files, which must keep every line but the node's address
// and the short form of the AppArmor annotation.
func shellForm(t *testing.T, node string) string {
	root, bin := t.TempDir(), t.TempDir()
	put(t, root, etcdBackup, etcdFile)
	work := filepath.Join(root, "var/lib/catalyst")
	others := []string{"cilium-values.yaml", "flux-bootstrap.yaml"}
	const prefix = "container.apparmor.security.beta.kubernetes.io/"
	for _, name := range others {
		put(t, work, name, "path: \"a\"\nhost: \"NODE_IP_PLACEHOLDER\"\npodAnnotations: {A_/a: &u b,A_/c: *u}\n")
	}
	// #nosec G306 -- a program of the test
	if err := os.WriteFile(filepath.Join(bin, "hostname"), []byte("#!/bin/sh\necho "+node+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	tpl, err := os.ReadFile(templatePath)
	if err != nil {
		t.Fatal(err)
	}
	_, run, ok := strings.Cut(string(tpl), "\nruncmd:\n")
	if !ok {
		t.Fatal("the template has no runcmd")
	}
	run, _, ok = strings.Cut(run, "INSTALL_K3S_EXEC=")
	if !ok {
		t.Fatal("the template starts no K3s")
	}
	var lines []string
	for _, l := range strings.Split(run, "\n") {
		if l = strings.TrimSpace(l); !strings.HasPrefix(l, "#") && strings.Contains(l, "/etc/rancher/k3s/*/etcd") {
			lines = append(lines, l)
		}
	}
	script := strings.ReplaceAll(strings.Join(lines, "\n"), "/etc/", root+"/etc/")
	cmd := exec.Command("sh", "-c", script) // #nosec G204 -- the lines of the template under test, in a folder of the test
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "NODE_IP=192.0.2.7")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s\n%v %s", script, err, out)
	}
	for _, name := range others {
		data, err := os.ReadFile(filepath.Join(work, name)) // #nosec G304 -- a file of the test's own fake root
		if want := "path: \"a\"\nhost: \"192.0.2.7\"\npodAnnotations: {" + prefix + "a: &u b," + prefix + "c: *u}\n"; err != nil || string(data) != want {
			t.Errorf("%s: %q %v, want %q", name, data, err, want)
		}
	}
	return root
}

func read(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, etcdBackup)) // #nosec G304 -- a file of the test's own fake root
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestEveryServerKeepsItsOwnNewestSnapshots: three servers of one region, two
// with names that begin alike, upload seven snapshots each into a store that
// already holds five from before. Every server's newest five are there, and
// none of the old ones is gone.
func TestEveryServerKeepsItsOwnNewestSnapshots(t *testing.T) {
	servers := []string{"cp-1", "cp-10", "cp-2"}
	for form, boot := range map[string]func(*testing.T, string) string{"image form": imageForm, "shell form": shellForm} {
		t.Run(form, func(t *testing.T) {
			store, roots := snapshotStore{}, map[string]string{}
			for i := range 5 { // the region's folder before this change
				name := fmt.Sprintf("etcd-snapshot-%s-%d", servers[i%3], i+1)
				store[regionFolder+"/"+name], store[regionFolder+"/.metadata/"+name] = i+1, i+1
			}
			old := maps.Clone(store)
			for _, node := range servers {
				roots[node] = boot(t, node)
				want := strings.Replace(etcdFile, `"`+regionFolder+`"`, `"`+regionFolder+"/"+node+`"`, 1)
				if got := read(t, roots[node]); got != want {
					t.Errorf("%s: the file is\n%swant only its folder changed:\n%s", node, got, want)
				}
				info, err := os.Stat(filepath.Join(roots[node], etcdBackup))
				if err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("%s: %v (%v), want a file of mode 0600", node, info, err)
				}
			}
			for round := 1; round <= 7; round++ {
				for i, node := range servers {
					removed := store.upload(t, roots[node], node, 100*round+i)
					if round <= 5 && len(removed) != 0 {
						t.Errorf("upload %d of %s removed %v, want nothing before the sixth", round, node, removed)
					}
				}
			}
			for i, node := range servers {
				want := []int{700 + i, 600 + i, 500 + i, 400 + i, 300 + i}
				if got := store.of(node); len(got) < 5 || !slices.Equal(got[:5], want) {
					t.Errorf("%s has the snapshots %v, want its newest five %v", node, got, want)
				}
			}
			for key := range old {
				if _, ok := store[key]; !ok {
					t.Errorf("%s from before the change is gone", key)
				}
			}
			if want := 2 * (5 + 3*5); len(store) != want {
				t.Errorf("the store holds %d objects, want %d: five old and five of each server, each with its metadata", len(store), want)
			}
		})
	}
}

// A file that names no folder would send every server's snapshots to one
// place: the boot stops there and does not start K3s.
func TestNoSnapshotFolderStopsTheBoot(t *testing.T) {
	for name, change := range map[string]func(p string) error{
		"no file":   os.Remove,
		"no folder": func(p string) error { return os.WriteFile(p, []byte("etcd-s3: true\n"), 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			b, f := rendered(t)
			if err := change(filepath.Join(b.root, etcdBackup)); err != nil {
				t.Fatal(err)
			}
			if err := b.k3s(context.Background()); err == nil || !strings.Contains(err.Error(), "etcd-s3") {
				t.Errorf("the step ends with %v, want an error that names the file", err)
			}
			if n := f.count("/var/lib/catalyst/k3s-install.sh"); n != 0 {
				t.Errorf("K3s installed %d times, want 0", n)
			}
		})
	}
}

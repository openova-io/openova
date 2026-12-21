package firstboot

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// templateModes reads, from today's control-plane template, the mode each
// file it writes under /var/lib/catalyst has: its permissions line, or
// cloud-init's default 0644 when it has none.
func templateModes(t *testing.T) map[string]os.FileMode {
	t.Helper()
	data, err := os.ReadFile(templatePath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	modes := map[string]os.FileMode{}
	for i, l := range lines {
		p, ok := strings.CutPrefix(l, "  - path: ")
		if !ok {
			continue
		}
		mode := os.FileMode(0o644)
		if i+1 < len(lines) {
			if s, ok := strings.CutPrefix(lines[i+1], "    permissions: "); ok {
				if _, err := fmt.Sscanf(strings.Trim(s, "'\""), "%o", &mode); err != nil {
					t.Fatalf("%s: %v", p, err)
				}
			}
		}
		modes[strings.TrimSpace(p)] = mode
	}
	return modes
}

// stageBoot lays out a fake node whose user data hands every file in the
// staging folder: the values, the seed files, the seal profile, the fetch
// script and, when the values call for it, the Crossplane provider.
func stageBoot(t *testing.T, srvURL string, change func(Values)) (*boot, *fakeRunner, *bytes.Buffer) {
	t.Helper()
	b, f, log := newTestBoot(t, srvURL, change)
	move := func(from, to string) {
		data, err := os.ReadFile(filepath.Clean(filepath.Join(b.root, from)))
		if err != nil {
			t.Fatal(err)
		}
		put(t, b.root, to, string(data))
		if err := os.Remove(filepath.Join(b.root, from)); err != nil {
			t.Fatal(err)
		}
	}
	move(defaultValues, stagedValues)
	for _, name := range append([]string{"sovereign-seal-profile.yaml"}, seedSecrets...) {
		move(catalystDir+"/"+name, stagingDir+"/"+name)
	}
	// The seed as the template writes it today: with the release registry's
	// login, so it is placed as staged.
	put(t, b.root, stagingDir+"/"+seedName, "SECRET-SEED\n"+loginVariable+"=SECRET-SEED\n")
	put(t, b.root, stagingDir+"/oci_fetch", "#!/bin/sh\n")
	info, err := os.Lstat(filepath.Join(b.root, stagingDir))
	if err != nil {
		t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("no owner in the staging folder's status")
	}
	b.stageOwner = st.Uid                                     // the test's own user stands for root
	b.memoryFS = func(int) (bool, error) { return true, nil } // the fake root's /run stands for memory
	b.blockDevice = func(string) bool { return true }         // and its seal volume for a block device
	return b, f, log
}

// relink replaces a staged file by a symbolic link to target.
func relink(t *testing.T, b *boot, name, target string) {
	t.Helper()
	p := filepath.Join(b.root, stagingDir, name)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

// TestStagedEntryNotRootsRegularFileRefusedBeforeAnyChange: the program,
// root at first boot, takes from the staging folder only regular files root
// alone can write, in a real folder of root's. Anything else is refused by
// name before anything is changed: no link is followed, nothing is copied
// and nothing is shredded, inside or outside the fake root.
func TestStagedEntryNotRootsRegularFileRefusedBeforeAnyChange(t *testing.T) {
	const folder = "staging folder /var/lib/node-firstboot"
	staging := func(b *boot) string { return filepath.Join(b.root, stagingDir) }
	unchanged := func(t *testing.T, p, want string) {
		t.Helper()
		if data, err := os.ReadFile(filepath.Clean(p)); err != nil || string(data) != want {
			t.Errorf("%s changed: %q %v", p, data, err)
		}
	}
	cases := map[string]struct {
		setup func(t *testing.T, b *boot) func(t *testing.T)
		want  string
	}{
		"link to a file outside the folder": {func(t *testing.T, b *boot) func(t *testing.T) {
			outside := filepath.Join(t.TempDir(), "precious")
			if err := os.WriteFile(outside, []byte("precious"), 0o600); err != nil {
				t.Fatal(err)
			}
			relink(t, b, "k3s-join.yaml", outside)
			return func(t *testing.T) { unchanged(t, outside, "precious") }
		}, folder + ": refused files: k3s-join.yaml (a symbolic link)"},
		"link to a file inside the folder": {func(t *testing.T, b *boot) func(t *testing.T) {
			inside := filepath.Join(staging(b), "bootstrap-seed.env")
			data, err := os.ReadFile(filepath.Clean(inside))
			if err != nil {
				t.Fatal(err)
			}
			relink(t, b, "k3s-join.yaml", inside)
			return func(t *testing.T) { unchanged(t, inside, string(data)) }
		}, folder + ": refused files: k3s-join.yaml (a symbolic link)"},
		"hard link to a file outside the folder": {func(t *testing.T, b *boot) func(t *testing.T) {
			outside := filepath.Join(t.TempDir(), "precious")
			if err := os.WriteFile(outside, []byte("precious"), 0o600); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(staging(b), "k3s-join.yaml")
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(outside, p); err != nil {
				t.Fatal(err)
			}
			return func(t *testing.T) { unchanged(t, outside, "precious") }
		}, folder + ": refused files: k3s-join.yaml (more than one link)"},
		"values file a link": {func(t *testing.T, b *boot) func(t *testing.T) {
			outside := filepath.Join(t.TempDir(), "values.json")
			if err := os.WriteFile(outside, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			relink(t, b, "values.json", outside)
			return func(t *testing.T) { unchanged(t, outside, "{}") }
		}, folder + ": refused files: values.json (a symbolic link)"},
		"directory": {func(t *testing.T, b *boot) func(t *testing.T) {
			p := filepath.Join(staging(b), "k3s-join.yaml")
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(p, 0o700); err != nil {
				t.Fatal(err)
			}
			return func(*testing.T) {}
		}, folder + ": refused files: k3s-join.yaml (a directory)"},
		"named pipe": {func(t *testing.T, b *boot) func(t *testing.T) {
			p := filepath.Join(staging(b), "oci_fetch")
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(p, 0o600); err != nil {
				t.Fatal(err)
			}
			return func(*testing.T) {}
		}, folder + ": refused files: oci_fetch (not a regular file)"},
		"file writable by others": {func(t *testing.T, b *boot) func(t *testing.T) {
			if err := os.Chmod(filepath.Join(staging(b), "k3s-join.yaml"), 0o602); err != nil { //nolint:gosec // G302: the bad mode the program must refuse
				t.Fatal(err)
			}
			return func(*testing.T) {}
		}, folder + ": refused files: k3s-join.yaml (writable by group or others)"},
		"folder a link": {func(t *testing.T, b *boot) func(t *testing.T) {
			moved := filepath.Join(t.TempDir(), "moved")
			if err := os.Rename(staging(b), moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(moved, staging(b)); err != nil {
				t.Fatal(err)
			}
			before := tree(t, moved)
			return func(t *testing.T) {
				if after := tree(t, moved); !maps.Equal(before, after) {
					t.Errorf("the link's target folder changed: %d entries before, %d after", len(before), len(after))
				}
			}
		}, folder + " is a symbolic link"},
		"folder writable by others": {func(t *testing.T, b *boot) func(t *testing.T) {
			if err := os.Chmod(staging(b), 0o757); err != nil { //nolint:gosec // G302: the bad mode the program must refuse
				t.Fatal(err)
			}
			return func(*testing.T) {}
		}, folder + " is writable by others"},
		"folder not root's": {func(t *testing.T, b *boot) func(t *testing.T) {
			b.stageOwner++
			return func(*testing.T) {}
		}, folder + " is not owned by root"},
		"parent a link": {func(t *testing.T, b *boot) func(t *testing.T) {
			moved := filepath.Join(t.TempDir(), "moved")
			parent := filepath.Join(b.root, "var/lib")
			if err := os.Rename(parent, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(moved, parent); err != nil {
				t.Fatal(err)
			}
			before := tree(t, moved)
			return func(t *testing.T) {
				if after := tree(t, moved); !maps.Equal(before, after) {
					t.Errorf("the link's target folder changed: %d entries before, %d after", len(before), len(after))
				}
			}
		}, folder + ": /var/lib is a symbolic link"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv := newLogServer(t, http.StatusOK)
			b, f, log := stageBoot(t, srv.URL, nil)
			check := c.setup(t, b)
			before := tree(t, b.root)
			_, err := runBoot(context.Background(), b, "v1")
			if err == nil || err.Error() != c.want {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if after := tree(t, b.root); !maps.Equal(before, after) {
				t.Errorf("the fake root changed: %d entries before, %d after", len(before), len(after))
			}
			if len(f.cmds) != 0 || len(f.started) != 0 {
				t.Errorf("%d commands ran, %d started", len(f.cmds), len(f.started))
			}
			if !strings.Contains(log.String(), "FATAL: "+c.want) {
				t.Errorf("refusal not logged: %q", log.String())
			}
			check(t)
		})
	}
}

// TestShredNeverReachesAFileThroughALink: the shred of a staged name that
// is a link refuses it and leaves the link's target as it was.
func TestShredNeverReachesAFileThroughALink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "precious")
	if err := os.WriteFile(target, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _, _ := stageBoot(t, "https://console.example.test", nil)
	relink(t, b, "k3s-join.yaml", target)
	d, err := b.openStage(stagingDir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if err := d.shred("k3s-join.yaml"); err == nil {
		t.Error("the shred followed a link")
	}
	if data, err := os.ReadFile(filepath.Clean(target)); err != nil || string(data) != "precious" {
		t.Errorf("the link's target changed: %q %v", data, err)
	}
	if _, err := d.read("k3s-join.yaml"); err == nil {
		t.Error("the read followed a link")
	}
}

// TestShredNeverReachesAFileThroughAHardLink: a staged name that is a second
// link to a file elsewhere is refused by the read and the shred, from the
// opened descriptor's link count, and the other file keeps its content.
func TestShredNeverReachesAFileThroughAHardLink(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "precious")
	if err := os.WriteFile(outside, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _, _ := stageBoot(t, "https://console.example.test", nil)
	name := filepath.Join(b.root, stagingDir, "k3s-join.yaml")
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, name); err != nil {
		t.Fatal(err)
	}
	d, err := b.openStage(stagingDir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if _, err := d.read("k3s-join.yaml"); err == nil || !strings.Contains(err.Error(), "more than one link") {
		t.Errorf("the read took a hard link: %v", err)
	}
	if err := d.shred("k3s-join.yaml"); err == nil || !strings.Contains(err.Error(), "more than one link") {
		t.Errorf("the shred took a hard link: %v", err)
	}
	if data, err := os.ReadFile(filepath.Clean(outside)); err != nil || string(data) != "precious" {
		t.Errorf("the other file changed: %q %v", data, err)
	}
}

// TestStagedFilesLandAtTodaysPathsWithTodaysModes places every staged file
// and holds each to the path and mode today's template gives it; the values
// file to the contract's (0600, where the run reads it). Nothing is left in
// the staging folder.
func TestStagedFilesLandAtTodaysPathsWithTodaysModes(t *testing.T) {
	b, _, _ := stageBoot(t, "https://console.example.test", func(v Values) { v["crossplane_provider_yaml"] = "kind: Provider\n" })
	put(t, b.root, stagingDir+"/crossplane-provider.yaml", "kind: Provider\n")
	staged := map[string]string{}
	entries, err := os.ReadDir(filepath.Join(b.root, stagingDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(b.root, stagingDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		staged[e.Name()] = string(data)
	}
	if len(staged) != len(stagedFiles) {
		t.Fatalf("%d files staged, want %d", len(staged), len(stagedFiles))
	}
	d, err := b.openStage(stagingDir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if b.v, _, err = b.loadStaged(d); err != nil {
		t.Fatal(err)
	}
	if err := b.checkStaged(d); err != nil {
		t.Fatal(err)
	}
	if err := b.place(d); err != nil {
		t.Fatal(err)
	}
	modes := templateModes(t)
	modes[defaultValues] = 0o600
	for _, f := range stagedFiles {
		want, ok := modes[f.final]
		if !ok {
			t.Errorf("%s: today's template writes no %s", f.name, f.final)
			continue
		}
		p := filepath.Join(b.root, f.final)
		info, err := os.Stat(p)
		if err != nil {
			t.Errorf("%s not at %s: %v", f.name, f.final, err)
			continue
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s at %s has mode %o, today's is %o", f.name, f.final, info.Mode().Perm(), want)
		}
		if data, _ := os.ReadFile(filepath.Clean(p)); string(data) != staged[f.name] {
			t.Errorf("%s at %s does not hold the staged bytes", f.name, f.final)
		}
	}
	if left, _ := os.ReadDir(filepath.Join(b.root, stagingDir)); len(left) != 0 {
		t.Errorf("%d files left in the staging folder", len(left))
	}
	if !exists(b.root, placedMark) {
		t.Error("the placement is not marked")
	}
	// A second placement finds the mark and removes nothing more.
	if err := b.place(d); err != nil {
		t.Errorf("second placement: %v", err)
	}
}

// TestWholeBootFromTheStagingFolder runs the first boot from staged files:
// every step finds its file, nothing is left in the staging folder, and the
// secrets are gone from their final paths too, as today.
func TestWholeBootFromTheStagingFolder(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	b, f, log := stageBoot(t, srv.URL, nil)
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if !strings.Contains(log.String(), "placed 6 staged files") {
		t.Errorf("the log does not name the placement:\n%s", log)
	}
	if left, _ := os.ReadDir(filepath.Join(b.root, stagingDir)); len(left) != 0 {
		t.Errorf("%d files left in the staging folder", len(left))
	}
	for p, want := range map[string]os.FileMode{catalystDir + "/oci_fetch": 0o700, catalystDir + "/sovereign-seal-profile.yaml": 0o644} {
		if info, err := os.Stat(filepath.Join(b.root, p)); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want mode %o", p, info, err, want)
		}
	}
	for _, p := range append([]string{defaultValues}, catalystDir+"/cloud-credentials-secret.yaml", catalystDir+"/bootstrap-seed.env", catalystDir+"/k3s-join.yaml") {
		if exists(b.root, p) {
			t.Errorf("%s left behind", p)
		}
	}
	for _, s := range steps {
		if !exists(b.root, doneDir+"/"+s.name) {
			t.Errorf("step %s has no done mark", s.name)
		}
	}
	if len(f.started) == 0 || !strings.Contains(strings.Join(f.started[0].Args, " "), "--values="+b.values) {
		t.Errorf("the log push does not read the placed values: %v", f.started)
	}
}

// TestMissingStagedFileRefusedByNameBeforeAnyChange: a staging folder without
// a file the values call for is refused naming it, before the content check
// and before any step.
func TestMissingStagedFileRefusedByNameBeforeAnyChange(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	b, f, log := stageBoot(t, srv.URL, func(v Values) { v["crossplane_provider_yaml"] = "kind: Provider\n" })
	if err := os.Remove(filepath.Join(b.root, stagingDir, "bootstrap-seed.env")); err != nil {
		t.Fatal(err)
	}
	put(t, b.root, contentVersion, "v0\n")
	before := tree(t, b.root)
	_, err := runBoot(context.Background(), b, "v1")
	const want = "staging folder /var/lib/node-firstboot: missing files: bootstrap-seed.env, crossplane-provider.yaml"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
	if after := tree(t, b.root); !maps.Equal(before, after) {
		t.Errorf("the fake root changed: %d entries before, %d after", len(before), len(after))
	}
	if len(f.cmds) != 0 || len(f.started) != 0 {
		t.Errorf("%d commands ran, %d started", len(f.cmds), len(f.started))
	}
	if !strings.Contains(log.String(), "FATAL: "+want) {
		t.Errorf("refusal not logged: %q", log.String())
	}
}

// TestStagingPathsHoldNoProductWord holds the staging folder's name to its
// purpose: no path user data hands a file in names the product or company.
func TestStagingPathsHoldNoProductWord(t *testing.T) {
	for _, w := range []string{"catalyst", "openova"} {
		if strings.Contains(strings.ToLower(stagingDir), w) {
			t.Errorf("the staging folder %s holds %q", stagingDir, w)
		}
		for _, f := range stagedFiles {
			if strings.Contains(strings.ToLower(f.name), w) {
				t.Errorf("the staged name %s holds %q", f.name, w)
			}
		}
	}
}

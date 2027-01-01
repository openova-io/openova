package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// jobsAt is a machine without containers or mounts, and the ids whose containers were asked for.
func jobsAt(t *testing.T) (jobFolders, *[]string) {
	t.Helper()
	asked := &[]string{}
	return jobFolders{
		dir:        t.TempDir(),
		containers: func(id string) error { *asked = append(*asked, id); return nil },
		mounts:     func() ([]string, error) { return []string{"/", "/proc"}, nil },
	}, asked
}

// aRunsFolder makes the folder of a run as job-folder.sh does, with a read-only folder in it.
func aRunsFolder(t *testing.T, dir, id string, lock bool) {
	t.Helper()
	ro := filepath.Join(dir, id, "go", "mod", "m@v1")
	if err := os.MkdirAll(ro, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ro, "f"), []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0o500); err != nil { //nolint:gosec // G302: as Go writes its module cache
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) }) //nolint:gosec // G302: for the removal of the test's folder
	if lock {
		if err := os.WriteFile(filepath.Join(dir, id+".lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func there(p string) bool { _, err := os.Lstat(p); return err == nil }

// hold starts a process that holds the run's lock as a job does: the lock was taken by a shell that has
// ended, and lives on in the descriptor its child inherited.
func hold(t *testing.T, lock string) (end func()) {
	t.Helper()
	cmd := exec.Command("sh", "-c", `exec 9>> "$1"; flock 9; echo held; exec sleep 300`, "sh", lock) //nolint:gosec // G204: the test's own file
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := out.Read(make([]byte, 8)); err != nil {
		t.Fatal(err)
	}
	return func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
}

func TestSweepKeepsARunThatLivesAndRemovesItWhenItWasKilled(t *testing.T) {
	j, asked := jobsAt(t)
	aRunsFolder(t, j.dir, "7-a-1-1", true)
	aRunsFolder(t, j.dir, "8-b-1-2", true)
	end := hold(t, filepath.Join(j.dir, "7-a-1-1.lock"))
	defer end()
	// As old as can be: age is no proof.
	old := time.Now().Add(-90 * 24 * time.Hour)
	for _, p := range []string{"7-a-1-1", "7-a-1-1.lock"} {
		if err := os.Chtimes(filepath.Join(j.dir, p), old, old); err != nil {
			t.Fatal(err)
		}
	}
	gone, err := j.sweep()
	if err != nil || !slices.Equal(gone, []string{"8-b-1-2"}) {
		t.Fatalf("the sweep removed %v, %v", gone, err)
	}
	if !there(filepath.Join(j.dir, "7-a-1-1", "go", "mod", "m@v1", "f")) || !there(filepath.Join(j.dir, "7-a-1-1.lock")) {
		t.Fatal("the folder of a run that lives was touched")
	}
	if there(filepath.Join(j.dir, "8-b-1-2")) || there(filepath.Join(j.dir, "8-b-1-2.lock")) {
		t.Fatal("the folder of a run that ended is left")
	}
	if !slices.Equal(*asked, []string{"8-b-1-2"}) {
		t.Fatalf("the containers of %v were removed", *asked)
	}
	end() // killed: nothing of the run's own cleaning ran
	if gone, err = j.sweep(); err != nil || !slices.Equal(gone, []string{"7-a-1-1"}) {
		t.Fatalf("after the kill the sweep removed %v, %v", gone, err)
	}
	if left, _ := os.ReadDir(j.dir); len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
}

func TestSweepTakesAFolderWithoutALockAndAnUnfinishedRemoval(t *testing.T) {
	j, _ := jobsAt(t)
	aRunsFolder(t, j.dir, "7-a-1-1", false)
	if err := os.WriteFile(filepath.Join(j.dir, "7-a-1-2.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if gone, err := j.sweep(); err != nil || len(gone) != 2 {
		t.Fatalf("removed %v, %v", gone, err)
	}
	if left, _ := os.ReadDir(j.dir); len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
	j.dir = filepath.Join(j.dir, "none")
	if gone, err := j.sweep(); err != nil || len(gone) != 0 {
		t.Fatalf("a machine without the folder: %v, %v", gone, err)
	}
}

func TestSweepNeverDeletesThroughAMountOrALink(t *testing.T) {
	j, _ := jobsAt(t)
	aRunsFolder(t, j.dir, "7-a-1-1", true)
	aRunsFolder(t, j.dir, "8-b-1-2", true)
	other := filepath.Join(t.TempDir(), "kept")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(other), filepath.Join(j.dir, "8-b-1-2", "link")); err != nil {
		t.Fatal(err)
	}
	j.mounts = func() ([]string, error) { return []string{filepath.Join(j.dir, "7-a-1-1", "tmp", "m")}, nil }
	gone, err := j.sweep()
	if err == nil || !strings.Contains(err.Error(), "something is mounted at") || !slices.Equal(gone, []string{"8-b-1-2"}) {
		t.Fatalf("removed %v, %v", gone, err)
	}
	if !there(filepath.Join(j.dir, "7-a-1-1", "go", "mod", "m@v1", "f")) || !there(filepath.Join(j.dir, "7-a-1-1.lock")) {
		t.Fatal("a folder with a mount in it was deleted")
	}
	if !there(other) {
		t.Fatal("a file behind a link was deleted")
	}
}

func TestAFolderStaysWhileItsContainersCannotBeRemoved(t *testing.T) {
	j, _ := jobsAt(t)
	aRunsFolder(t, j.dir, "7-a-1-1", true)
	j.containers = func(string) error { return errors.New("no answer") }
	if gone, err := j.sweep(); err == nil || len(gone) != 0 || !there(filepath.Join(j.dir, "7-a-1-1")) {
		t.Fatalf("removed %v, %v", gone, err)
	}
}

func TestRemoveRefusesWhatIsNoRun(t *testing.T) {
	for _, id := range []string{"..", ".", "../x", "a/b", "/etc", "-x", "a.lock"} {
		if err := runJobs([]string{"-dir", t.TempDir(), "-remove=" + id}); err == nil || !strings.Contains(err.Error(), "is no name of a run") {
			t.Errorf("%q was taken for a run: %v", id, err)
		}
	}
}

func TestMountPointsAreReadAsTheKernelWritesThem(t *testing.T) {
	if got := unescapeMount(`/a\040b\134c`); got != `/a b\c` {
		t.Fatalf("got %q", got)
	}
	m, err := mountPoints()
	if err != nil || !slices.Contains(m, "/") {
		t.Fatalf("%v, %v", m, err)
	}
}

func TestARunThatOverfillsItsFolderIsEnded(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), make([]byte, 3<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if gb := folderGB(dir); gb < 2.9/1024 || gb > 3.2/1024 {
		t.Fatalf("3 MB measured as %f GB", gb)
	}
	begin := func() *watcher {
		w := &watcher{p: newPoster("o/r", "sha", "", true), logdir: dir, results: filepath.Join(dir, "results.tsv"), workflow: "a.yaml", runner: "r",
			jobs: map[string]*selJob{"one": {ID: "one", Name: "One"}, "two": {ID: "two", Name: "Two"}}, dupNames: map[string]bool{}, entries: map[string]*entry{},
			attempt: 1, try: 1, minFree: 5, free: func() float64 { return 1 }}
		w.entries["one"] = &entry{job: w.jobs["one"], context: "One", start: time.Now(), logPath: filepath.Join(dir, "one.log")}
		w.order = []string{"one"}
		return w
	}

	// Under the bound the run goes on. The looks at the time limits ask for each measure, and go on while
	// one takes its time.
	w := begin()
	w.limits = map[string]time.Duration{"one": time.Hour}
	measure := make(chan struct{})
	stop := make(chan struct{})
	seen := make(chan struct{}, 100)
	ended := make(chan struct{})
	w.stopAct = func() { t.Error("ended under its bound") }
	go func() {
		w.checkFolder(stop, measure, func() float64 { seen <- struct{}{}; return 60 }, 60)
		close(ended)
	}()
	go w.checkLimits(stop, time.Millisecond, measure)
	<-seen
	<-seen
	close(stop)
	<-ended

	// Over it: act is stopped, the job is an error that says why, the disk being full is not blamed on the
	// machine, and the workflow is neither run again nor queued again.
	w = begin()
	stopped := 0
	w.stopAct = func() { stopped++ }
	ask := make(chan struct{}, 1)
	ask <- struct{}{}
	w.checkFolder(make(chan struct{}), ask, func() float64 { return 61.5 }, 60)
	if stopped != 1 {
		t.Fatalf("act was stopped %d times", stopped)
	}
	err := w.finish(143, "")
	if err == nil || errors.Is(err, errRunAgain) || errors.Is(err, errDiskFull) {
		t.Fatalf("the run ended with %v", err)
	}
	if e := w.entries["one"]; e.result != "overfull" {
		t.Fatalf("the job's result is %q", e.result)
	}
	b, err := os.ReadFile(filepath.Join(dir, "results.tsv")) //nolint:gosec // G304: the folder of this test
	if err != nil || strings.Count(string(b), "error") != 2 {
		t.Fatalf("results: %s, %v", b, err)
	}
	if got := w.why(); got != "it filled its folder on the runner: 61.5 GB, its bound is 60" {
		t.Fatalf("the reason is %q", got)
	}

	// A measure that does not end holds no time limit up.
	w = begin()
	w.limits = map[string]time.Duration{"one": 20 * time.Millisecond}
	stop = make(chan struct{})
	defer close(stop)
	measuring, hang := make(chan struct{}), make(chan struct{})
	defer close(hang)
	late := make(chan struct{})
	w.stopAct = func() { close(late) }
	measure = make(chan struct{})
	go w.checkFolder(stop, measure, func() float64 { close(measuring); <-hang; return 0 }, 60)
	measure <- struct{}{}
	<-measuring
	go w.checkLimits(stop, time.Millisecond, measure)
	select {
	case <-late:
	case <-time.After(10 * time.Second):
		t.Fatal("the job ran past its limit while its folder was measured")
	}
}

package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The folders of the runs of pull requests (job-folder.sh): <dir>/<id>/ is what one run of a workflow
// may write on the machine, and <dir>/<id>.lock is locked by the run for as long as it lives. The
// kernel gives the lock back when the last process that holds it ends, however it ends, and a restart
// of the machine ends them all. So a lock that can be taken is the proof that the run is gone; its
// folder, and the containers that carry its id, may go. Nothing else is taken as that proof: no age, no
// process id, no name.

const jobsDir = "/var/lib/ci/jobs"

var jobID = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._-]*$`)

// jobFolders removes the folders of runs. containers removes the containers of a run by its id, and
// mounts lists the mount points of the machine.
type jobFolders struct {
	dir        string
	containers func(id string) error
	mounts     func() ([]string, error)
}

func runJobs(args []string) error {
	fs := flag.NewFlagSet("jobs", flag.ContinueOnError)
	dir := fs.String("dir", jobsDir, "the folder of the runs' folders")
	id := fs.String("remove", "", "remove the folder of this run, which the caller holds and has ended")
	if err := fs.Parse(args); err != nil {
		return err
	}
	j := jobFolders{dir: *dir, containers: removeJobContainers, mounts: mountPoints}
	if *id != "" {
		if !jobID.MatchString(*id) || strings.HasSuffix(*id, ".lock") {
			return fmt.Errorf("jobs: %q is no name of a run", *id)
		}
		return j.remove(*id)
	}
	gone, err := j.sweep()
	for _, g := range gone {
		fmt.Printf("ownci jobs: removed the folder of the run %s, which no longer runs\n", g)
	}
	return err
}

// sweep removes the folders of the runs that ended without removing them, and names them. One it could
// not remove does not keep it from the next.
func (j jobFolders) sweep() ([]string, error) {
	entries, err := os.ReadDir(j.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// A run makes its lock before its folder and removes it after, so a folder in this list whose lock
	// is not there now belongs to no run.
	ids := map[string]bool{}
	var order []string
	for _, e := range entries {
		id := strings.TrimSuffix(e.Name(), ".lock")
		if jobID.MatchString(id) && !ids[id] {
			ids[id] = true
			order = append(order, id)
		}
	}
	var gone []string
	var errs []error
	for _, id := range order {
		removed, err := j.removeIfDead(id)
		if err != nil {
			errs = append(errs, err)
		} else if removed {
			gone = append(gone, id)
		}
	}
	return gone, errors.Join(errs...)
}

// removeIfDead removes the run's folder when its lock can be taken, and holds the lock meanwhile.
func (j jobFolders) removeIfDead(id string) (bool, error) {
	f, err := os.OpenFile(j.lock(id), os.O_RDWR|syscall.O_NOFOLLOW, 0) //nolint:gosec // G304: a name that jobID allows, in the runner's own folder
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true, j.remove(id)
	case err != nil:
		return false, err
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false, nil // the run lives
		}
		return false, err
	}
	return true, j.remove(id)
}

func (j jobFolders) lock(id string) string { return filepath.Join(j.dir, id+".lock") }

// remove takes the run's containers, its folder and, last, its lock: after a removal that was cut
// short the lock is still there, and the next sweep goes on.
func (j jobFolders) remove(id string) error {
	if err := j.containers(id); err != nil {
		return fmt.Errorf("the containers of the run %s: %w", id, err)
	}
	folder := filepath.Join(j.dir, id)
	mounts, err := j.mounts()
	if err != nil {
		return err
	}
	for _, m := range mounts {
		// What is mounted there is not the run's: to delete through it would delete the original.
		if m == folder || strings.HasPrefix(m, folder+"/") {
			return fmt.Errorf("the folder of the run %s stays: something is mounted at %s", id, m)
		}
	}
	if err := removeTree(folder); err != nil {
		return err
	}
	if err := os.Remove(j.lock(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// removeTree is os.RemoveAll for a tree with read-only folders (Go writes its module cache so). It
// follows no link.
func removeTree(root string) error {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(p, 0o700) //nolint:gosec // G302: a folder that is deleted next
		}
		return nil
	})
	return os.RemoveAll(root)
}

// removeJobContainers removes the containers that carry the run's id, with their own volumes.
func removeJobContainers(id string) error {
	out, err := exec.Command("docker", "ps", "-aq", "--filter", "label=ownci.job="+id).Output() //nolint:gosec // G204: a name that jobID allows
	if err != nil {
		return err
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil
	}
	return exec.Command("docker", append([]string{"rm", "-f", "-v"}, ids...)...).Run() //nolint:gosec // G204: ids of docker's own
}

// mountPoints reads the mount points of this process's view of the machine.
func mountPoints() ([]string, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if w := strings.Fields(sc.Text()); len(w) > 4 {
			out = append(out, unescapeMount(w[4]))
		}
	}
	return out, sc.Err()
}

var mountEscape = regexp.MustCompile(`\\[0-7]{3}`)

// unescapeMount undoes the kernel's writing of a space, a tab, a line end and a backslash.
func unescapeMount(s string) string {
	return mountEscape.ReplaceAllStringFunc(s, func(e string) string {
		n, err := strconv.ParseUint(e[1:], 8, 8)
		if err != nil {
			return e
		}
		return string([]byte{byte(n)})
	})
}

// folderGB is the room the files below a folder take on the disk. A file that goes away meanwhile
// counts nothing.
func folderGB(root string) float64 {
	var blocks int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil //nolint:nilerr // what is gone or unreadable takes no part in the sum
		}
		if i, err := d.Info(); err == nil {
			if st, ok := i.Sys().(*syscall.Stat_t); ok {
				blocks += st.Blocks
			}
		}
		return nil
	})
	return float64(blocks) * 512 / (1 << 30)
}

// why says what ended the run before its jobs did.
func (w *watcher) why() string {
	if w.endedBy != "" {
		return "it " + w.endedBy
	}
	return w.timedOut + " timed out on the runner"
}

// checkFolder ends the run when its folder holds more than the bound: each job that runs gets the
// status error with the reason, and act is stopped as for a job past its time (checkLimits). A folder
// can hold hundreds of thousands of files, so it is measured every two minutes.
func (w *watcher) checkFolder(stop chan struct{}, every time.Duration, size func() float64, bound float64) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		gb := size()
		if gb <= bound {
			continue
		}
		w.em.Lock()
		if w.timedOut == "" {
			w.timedOut = w.workflow
			w.endedBy = fmt.Sprintf("filled its folder on the runner: %.1f GB, its bound is %.0f", gb, bound)
			for _, k := range w.order {
				if e := w.entries[k]; e.result == "" {
					w.complete(e, "overfull", "")
				}
			}
		}
		w.em.Unlock()
		fmt.Fprintf(os.Stderr, "ownci: %s %s: the run is ended\n", w.workflow, w.endedBy)
		if w.stopAct != nil {
			w.stopAct()
		}
		return
	}
}

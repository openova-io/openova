package main

// ownci fetch-logs: the copies of logs from another machine into the head folder here.
//
// light-remote.sh copied the WHOLE head folder of the light machine after one of its workflows
// ended, and poll.sh the whole head folder of a machine whose run ended, with rsync -a, which puts
// a changed file in place by a rename. On 19 December (pull request 11011, head fe62044d1e) a
// copy of a log a job on ci-runner-1 still wrote, made by ci-runner-2 at 12:55:47 UTC, was copied
// back over the live file at 12:56:04 UTC: the job went on writing into the replaced file, and its
// build output, its error line and its result line were lost on all three machines.
//
// Now a light workflow brings back its own files by name: the logs its results lines name (its
// job logs and act's log), finished when it ended, and nothing else of the head folder there. The
// copy of a run that ended (poll.sh) takes the head folder but the checkouts. Both copy with
// --update: a file that is newer here is never replaced (a job may still write it); with the log
// names of each run and machine (attemptTag) no file written here has the name of one written
// there.

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func runFetchLogs(args []string) error {
	fs := flag.NewFlagSet("fetch-logs", flag.ContinueOnError)
	from := fs.String("from", "", "user@address of the machine the logs are on")
	ssh := fs.String("ssh", "", "the ssh command that reaches it (rsync -e)")
	logdir := fs.String("logdir", "", "the head folder, /var/lib/ci/<pr>/<sha> (the same path on both machines)")
	lines := fs.String("lines", "", "the results lines of a workflow that ended there: only the files they name come; without: the head folder but the checkouts")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *from == "" || *logdir == "" {
		return fmt.Errorf("usage: ownci fetch-logs -from user@address -logdir D [-ssh CMD] [-lines F]")
	}
	var files []string
	if *lines != "" {
		b, err := os.ReadFile(*lines)
		if err != nil {
			return err
		}
		if files = logsOfLines(string(b), *logdir); len(files) == 0 {
			return nil
		}
	}
	return fetchLogs(*from+":"+*logdir, *logdir, *ssh, files)
}

// logsOfLines is the files results lines name (their fifth field) directly in logdir, by their
// names in it, each once.
func logsOfLines(lines, logdir string) []string {
	dir := filepath.Clean(logdir)
	seen := map[string]bool{}
	out := []string{}
	for _, l := range strings.Split(lines, "\n") {
		f := strings.Split(l, "\t")
		if len(f) < 5 || f[4] == "" {
			continue
		}
		p := filepath.Clean(f[4])
		if filepath.Dir(p) != dir || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, filepath.Base(p))
	}
	return out
}

// fetchLogs copies src (a folder, or host:folder) into the folder dst: the files named (names in
// src), or with files nil the folder but the checkouts and workflow copies of its runs. A file
// that is newer in dst stays.
func fetchLogs(src, dst, ssh string, files []string) error {
	args := []string{"-a", "--update"}
	if ssh != "" {
		args = append(args, "-e", ssh)
	}
	if files != nil {
		if len(files) == 0 {
			return nil
		}
		list, err := os.CreateTemp("", "ownci-fetch-logs-")
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(list.Name()) }()
		if _, err := list.WriteString(strings.Join(files, "\n") + "\n"); err != nil {
			_ = list.Close()
			return err
		}
		if err := list.Close(); err != nil {
			return err
		}
		args = append(args, "--ignore-missing-args", "--files-from="+list.Name())
	} else {
		args = append(args, "--exclude", "run-*/src", "--exclude", "run-*/variants")
	}
	args = append(args, strings.TrimSuffix(src, "/")+"/", strings.TrimSuffix(dst, "/")+"/")
	cmd := exec.Command("rsync", args...) //nolint:gosec // G204: rsync of the runner's own folders
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("rsync from %s: %v", src, err)
	}
	return nil
}

// Package firstboot is the first boot of a control-plane node as a program
// the node image carries, in place of the shell items of the control-plane
// cloud-init template (infra/providers/_shared/cloudinit-control-plane.tftpl).
//
// User data places one values file: the template's own input, as JSON. The
// program renders the files the template writes today from it, then runs
// the template's steps in the same order. Every step leaves a done mark, so
// a run that stopped part way continues where it stopped. Differences
// between clouds arrive as values (address commands, the prelude, the
// kubeconfig post-back, the mark command); the program names no cloud.
//
// The parent's constants (its API address, the origin registry's host, the
// pull user) come from the image's defaults file (defaults.go) when the
// values omit them; a key in the values overrides the default. User data may
// hand the values file and its other files in one generic staging folder
// (staging.go); the program places each at its final path before the steps.
// Where a cloud may store no value of the installation in user data, user data
// names an object instead, and the program reads the same files from it
// (document.go).
//
//	sovereign-ops firstboot run --want <version>   the whole first boot
//	sovereign-ops firstboot run --document <address> --document-region <region> --document-sha256 <sum>
//	                                               the same, the files and the version from an object
//	sovereign-ops firstboot run --document-file <file or ->
//	                                               the same from a file or, with -, from the standard input
//	sovereign-ops firstboot machine-check | machine-prepare | machine-content | machine-remove | machine-encryption
//	                                               a machine the owner has already (machine.go)
//	sovereign-ops firstboot render --values <file> --root <dir>
//	sovereign-ops firstboot log-push               the boot log, every 30s
//	sovereign-ops firstboot retry-apply --file <file>
//	sovereign-ops firstboot defaults --repo <dir> (--out <file> | --check <file>)
package firstboot

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const usage = "usage: firstboot run (--want <version> | --document <https address> --document-region <region> --document-sha256 <sum> | --document-file <file or ->) [--root <dir>] [--values <file>] | render --values <file> --root <dir> | log-push [--root <dir>] [--values <file>] | retry-apply --file <file> [--root <dir>] | defaults --repo <dir> (--out <file> | --check <file>) | (machine-check | machine-prepare) --plan <file> | machine-content --want <version> --layer-sha256 <sum> | machine-remove [--installation <id>] [--erase-data] | machine-encryption [--turn-on | --rotate-key]"

// Main runs one action of the first boot.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	if len(args) == 0 {
		return nil, errors.New(usage)
	}
	if strings.HasPrefix(args[0], "machine-") {
		return machineMain(ctx, args[0], args[1:], stderr)
	}
	fs := flag.NewFlagSet("firstboot "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", "/", "the root folder of the node")
	values := fs.String("values", "", "the values file (default <root>"+defaultValues+")")
	want := fs.String("want", "", "the node content version the values were written for")
	docURL := fs.String("document", "", "the https address of the object that holds the first boot's document")
	docRegion := fs.String("document-region", "", "the region of the object's store")
	docSum := fs.String("document-sha256", "", "the sha256 of the object")
	docFile := fs.String("document-file", "", "the file that holds the first boot's document; - reads the standard input")
	file := fs.String("file", "", "the manifest retry-apply applies")
	interval := fs.Duration("every", 30*time.Second, "the wait between two tries")
	times := fs.Int("times", 60, "how often log-push sends the log")
	span := fs.Duration("for", 30*time.Minute, "how long retry-apply tries")
	repo := fs.String("repo", "", "the repository defaults reads the parent's constants from")
	out := fs.String("out", "", "the defaults file to write")
	check := fs.String("check", "", "the defaults file to compare with the repository")
	if err := fs.Parse(args[1:]); err != nil {
		return nil, errors.New(usage)
	}
	vals := *values
	if vals == "" {
		vals = filepath.Join(*root, defaultValues)
	}
	switch args[0] {
	case "run":
		named := *docURL != "" || *docRegion != "" || *docSum != ""
		sources := 0
		for _, given := range []bool{*want != "", named, *docFile != ""} {
			if given {
				sources++
			}
		}
		if sources != 1 {
			return nil, errors.New(usage)
		}
		var doc *document
		if named {
			var err error
			if doc, err = newDocument(*docURL, *docRegion, *docSum); err != nil {
				return nil, err
			}
		}
		self, err := os.Executable()
		if err != nil {
			return nil, err
		}
		log, done, err := machineLog(*root, stderr)
		if err != nil {
			return nil, err
		}
		defer done()
		b := &boot{root: *root, values: vals, doc: doc, r: execRunner{log: log}, log: log, sleep: sleepCtx, self: self, hostname: os.Hostname}
		if *docFile != "" {
			b.docBody = func() ([]byte, error) { return readDocument(*docFile, os.Stdin) }
		}
		return runBoot(ctx, b, *want)
	case "render":
		if *values == "" || *root == "/" {
			return nil, errors.New(usage)
		}
		v, _, err := loadWithDefaults(*root, vals)
		if err != nil {
			return nil, err
		}
		if err := checkRequired(v); err != nil {
			return nil, err
		}
		b := &boot{root: *root, v: v}
		if err := b.render(ctx); err != nil {
			return nil, err
		}
		return []string{"rendered under " + *root}, nil
	case "log-push":
		v, _, err := loadWithDefaults(*root, vals)
		if err != nil {
			return nil, err
		}
		host, _ := os.Hostname()
		t, ok := newLogTarget(v, host)
		if !ok {
			return []string{"no log target in the values"}, nil
		}
		lines := stderr
		logFile := bootLog(*root)
		if f, err := nodeLogWriter(logFile); err == nil {
			defer func() { _ = f.Close() }()
			lines = f
		}
		pushLoop(ctx, pushClient(), t, logFile, *interval, *times, lines)
		return []string{"log pushed"}, nil
	case "retry-apply":
		if *file == "" {
			return nil, errors.New(usage)
		}
		return retryApply(ctx, execRunner{log: stderr}, sleepCtx, *root, *file, *span, *interval)
	case "defaults":
		if *repo == "" || (*out == "") == (*check == "") {
			return nil, errors.New(usage)
		}
		return defaultsAction(*repo, *out, *check)
	}
	return nil, errors.New(usage)
}

// runBoot is the whole first boot: refuse values that lack a required key
// (after the image's defaults fill the parent's constants), a staging folder
// that lacks a file and a node of another content version, place the staged
// files, then run every step not done yet. A failed log push is logged,
// never the boot's failure.
func runBoot(ctx context.Context, b *boot, want string) ([]string, error) {
	if _, err := os.Stat(b.path(doneDir + "/complete")); err == nil {
		return []string{"first boot already complete"}, nil
	}
	release, err := b.hold()
	if err != nil {
		return nil, err
	}
	defer release()
	if b.doc != nil || b.docBody != nil {
		version, err := b.placeDocument(ctx)
		if err != nil {
			return nil, b.fail(ctx, documentMark, err)
		}
		want = version
	}
	// The staging folder is opened once, its path checked on the handles,
	// and every staged file is reached through it; a folder or values file
	// not root's alone is refused before the values are read.
	d, err := b.openStage(stagingDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		b.logf("FATAL: %v", err)
		return nil, err
	}
	if d != nil && !d.has("values.json") {
		d.close()
		d = nil
	}
	staged := d != nil
	defer b.closeSeal()
	if staged {
		defer d.close()
		if err := d.refuse([]string{"values.json"}, nil); err != nil {
			b.logf("FATAL: %v", err)
			return nil, err
		}
	}
	var v Values
	var sources []string
	if _, perr := os.Stat(b.path(placedMark)); staged && perr != nil {
		v, sources, err = b.loadStaged(d)
	} else {
		v, sources, err = loadWithDefaults(b.root, b.values)
	}
	if err != nil {
		return nil, err
	}
	b.v = v
	b.logf("first-boot document: release %s, consume %s, sha256 %s", coalesce(v.Vars()["RELEASE_VERSION"], "none"), coalesce(v.Vars()["SOVEREIGN_CONSUME"], "none"), b.documentSum(d))
	if sources != nil {
		b.logf("parent's constants: %s", strings.Join(sources, ", "))
	}
	host, _ := os.Hostname()
	target, push := newLogTarget(v, host)
	pushNow := func() {
		if push {
			if err := pushLog(ctx, pushClient(), target, bootLog(b.root)); err != nil {
				b.logf("log push: %v", err)
			}
		}
	}
	if err := checkRequired(v); err != nil {
		b.logf("FATAL: %v", err)
		pushNow()
		return nil, err
	}
	if staged {
		if err := b.checkStaged(d); err != nil {
			b.logf("FATAL: %v", err)
			pushNow()
			return nil, err
		}
	}
	if err := b.checkContent(want); err != nil {
		err = b.fail(ctx, "node-content-FAILED", err)
		pushNow()
		return nil, err
	}
	if staged {
		if err := b.place(d); err != nil {
			err = b.fail(ctx, "staging-FAILED", err)
			pushNow()
			return nil, err
		}
	}
	if push {
		if err := b.r.Start(Cmd{Name: b.self, Args: []string{"firstboot", "log-push", "--root=" + b.root, "--values=" + b.values}}); err != nil {
			b.logf("log push not started: %v", err)
		}
	}
	// The whole log goes once more at the end, also after a success: the
	// uploader started above stops after a fixed time, whatever the boot takes.
	evidence, err := b.runSteps(ctx)
	pushNow()
	return evidence, err
}

// retryApply applies file until it takes or span runs out, every interval.
func retryApply(ctx context.Context, r Runner, sleep func(context.Context, time.Duration) error, root, file string, span, interval time.Duration) ([]string, error) {
	tries := 1
	if interval > 0 {
		tries = int(span/interval) + 1
	}
	var err error
	for i := 1; i <= tries; i++ {
		_, err = r.Run(ctx, Cmd{Name: "kubectl", Args: []string{"--kubeconfig=" + filepath.Join(root, k3sKubeconfig), "apply", "-f", file}})
		if err == nil {
			return []string{fmt.Sprintf("applied %s on try %d", file, i)}, nil
		}
		if i < tries {
			if serr := sleep(ctx, interval); serr != nil {
				return nil, serr
			}
		}
	}
	return nil, fmt.Errorf("%s not applied after %d tries: %w", file, tries, err)
}

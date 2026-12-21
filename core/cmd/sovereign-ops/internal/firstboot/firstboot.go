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
//	sovereign-ops firstboot run --want <version>   the whole first boot
//	sovereign-ops firstboot render --values <file> --root <dir>
//	sovereign-ops firstboot log-push               the boot log, every 30s
//	sovereign-ops firstboot retry-apply --file <file>
package firstboot

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

const usage = "usage: firstboot run --want <version> [--root <dir>] [--values <file>] | render --values <file> --root <dir> | log-push [--root <dir>] [--values <file>] | retry-apply --file <file> [--root <dir>]"

// Main runs one action of the first boot.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	if len(args) == 0 {
		return nil, errors.New(usage)
	}
	fs := flag.NewFlagSet("firstboot "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", "/", "the root folder of the node")
	values := fs.String("values", "", "the values file (default <root>"+defaultValues+")")
	want := fs.String("want", "", "the node content version the values were written for")
	file := fs.String("file", "", "the manifest retry-apply applies")
	interval := fs.Duration("every", 30*time.Second, "the wait between two tries")
	times := fs.Int("times", 60, "how often log-push sends the log")
	span := fs.Duration("for", 30*time.Minute, "how long retry-apply tries")
	if err := fs.Parse(args[1:]); err != nil {
		return nil, errors.New(usage)
	}
	vals := *values
	if vals == "" {
		vals = filepath.Join(*root, defaultValues)
	}
	switch args[0] {
	case "run":
		if *want == "" {
			return nil, errors.New(usage)
		}
		self, err := os.Executable()
		if err != nil {
			return nil, err
		}
		b := &boot{root: *root, values: vals, r: execRunner{log: stderr}, log: stderr, sleep: sleepCtx, self: self, hostname: os.Hostname}
		return runBoot(ctx, b, *want)
	case "render":
		if *values == "" || *root == "/" {
			return nil, errors.New(usage)
		}
		v, err := LoadValues(vals)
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
		v, err := LoadValues(vals)
		if err != nil {
			return nil, err
		}
		host, _ := os.Hostname()
		t, ok := newLogTarget(v, host)
		if !ok {
			return []string{"no log target in the values"}, nil
		}
		pushLoop(ctx, pushClient(), t, filepath.Join(*root, nodeLog), *interval, *times, stderr)
		return []string{"log pushed"}, nil
	case "retry-apply":
		if *file == "" {
			return nil, errors.New(usage)
		}
		return retryApply(ctx, execRunner{log: stderr}, sleepCtx, *root, *file, *span, *interval)
	}
	return nil, errors.New(usage)
}

// runBoot is the whole first boot: refuse values that lack a required key
// and a node of another content version, then run every step not done yet. A failed log push is logged,
// never the boot's failure.
func runBoot(ctx context.Context, b *boot, want string) ([]string, error) {
	if _, err := os.Stat(b.path(doneDir + "/complete")); err == nil {
		return []string{"first boot already complete"}, nil
	}
	v, err := LoadValues(b.values)
	if err != nil {
		return nil, err
	}
	b.v = v
	host, _ := os.Hostname()
	target, push := newLogTarget(v, host)
	pushNow := func() {
		if push {
			if err := pushLog(ctx, pushClient(), target, b.path(nodeLog)); err != nil {
				b.logf("log push: %v", err)
			}
		}
	}
	if err := checkRequired(v); err != nil {
		b.logf("FATAL: %v", err)
		pushNow()
		return nil, err
	}
	if err := b.checkContent(want); err != nil {
		err = b.fail(ctx, "node-content-FAILED", err)
		pushNow()
		return nil, err
	}
	if push {
		if err := b.r.Start(Cmd{Name: b.self, Args: []string{"firstboot", "log-push", "--root=" + b.root, "--values=" + b.values}}); err != nil {
			b.logf("log push not started: %v", err)
		}
	}
	evidence, err := b.runSteps(ctx)
	if err != nil {
		pushNow()
	}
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

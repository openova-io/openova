package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/vm-migration/internal/convert"
	"github.com/openova-io/openova/products/vm-migration/internal/probe"
	"github.com/openova-io/openova/products/vm-migration/internal/reader"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

const usage = `usage: vmcopy <command> [flags]

Commands:
  sync     copy the disks of a VM, or what changed since the last cycle, to block devices
  fetch    download disk images, check their sha256 and write them to block devices
  convert  make a copied guest ready to boot on KubeVirt
  ping     sign in to the source and report its product and instance identifier
  describe-refs  report the VLAN of networks and whether datastores exist at the source
  describe       print the facts of VMs at the source on a RESULT line of the output
  list-machines  print the VMs at the source whose name holds a text on a RESULT line
  remove-stale-snapshots  remove the cycle snapshots of a migration that a cycle left behind
  fence    disconnect the network cards of the source machine and record how each was
  unfence  restore the network cards of the source machine as the fence recorded them
  probe    try TCP ports of an address until one answers or the wait is over

Each command writes its result as JSON to --result-file, by default the
termination log of the container. Run "vmcopy <command> -h" for its flags.
The last line of fence, unfence and probe says whether their end is a
verdict: the provider or the address answered, or it is not one.
`

const defaultResultFile = "/dev/termination-log"

// The exit codes: a command that ran and reported ok, one that failed (its
// result says why), flags that could not be used (no result is written), and
// a fence, unfence or probe that reached no verdict (its result says why).
const (
	exitOK        = 0
	exitFail      = 1
	exitUsage     = 2
	exitUnreached = 3
)

// verdictOf says, for each command whose failure may be no verdict, whether
// the reason of its failure is one. It holds the controller's own rule: a
// fence or an unfence failed on a provider that could not be read or did not
// end in time is tried again, and so is a probe that could not try.
var verdictOf = map[string]func(result.Reason) bool{
	"fence":   func(r result.Reason) bool { return !result.Unreached(r) },
	"unfence": func(r result.Reason) bool { return !result.Unreached(r) },
	"probe":   probe.Verdict,
}

type app struct {
	nbdkit  string
	workDir string
	runner  convert.Runner // the conversion tools run as processes when nil
	// vddk reads the disks of a VM through the vendor's disk library. No
	// vmcopy is built with it yet: it is nil, and --reader=vddk fails
	// LibraryLoadFailed.
	vddk reader.Reader
	// out is the standard output of the run, where an answer line goes. run
	// sets it before any command runs and refuses to start without it, so an
	// answer line never goes to a writer that discards it.
	out io.Writer
	// prober makes the prober of a probe; probe.New when nil.
	prober func(wait time.Duration) probe.Prober
}

func newApp() *app {
	return &app{nbdkit: "nbdkit", workDir: convert.DefaultWorkDir}
}

// command is a command whose flags were read and checked.
type command func(ctx context.Context, log io.Writer) result.Result

// declare adds the flags of a command to fs and returns the check that turns
// them, once parsed, into the command.
type declare func(fs *flag.FlagSet) func() (command, error)

func (a *app) commands() map[string]declare {
	return map[string]declare{
		"sync":                   a.syncFlags,
		"fetch":                  notBuiltIn(result.ReadFailed, "the fetch command is not built into this vmcopy"),
		"convert":                a.convertFlags,
		"ping":                   a.pingFlags,
		"describe-refs":          a.describeRefsFlags,
		"describe":               a.describeFlags,
		"list-machines":          a.listMachinesFlags,
		"remove-stale-snapshots": a.removeStaleSnapshotsFlags,
		"fence":                  a.fenceFlags,
		"unfence":                a.unfenceFlags,
		"probe":                  a.probeFlags,
	}
}

func (a *app) run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if stderr == nil {
		return exitUsage
	}
	if stdout == nil {
		say(stderr, "vmcopy: the run has no standard output for its answer line\n")
		return exitUsage
	}
	a.out = stdout
	if len(args) == 0 {
		say(stderr, "%s", usage)
		return exitUsage
	}
	name := args[0]
	switch name {
	case "-h", "-help", "--help", "help":
		say(stdout, "%s", usage)
		return exitOK
	}
	decl, ok := a.commands()[name]
	if !ok {
		say(stderr, "vmcopy: unknown command %q\n\n%s", name, usage)
		return exitUsage
	}
	fs := flag.NewFlagSet("vmcopy "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	resultFile := fs.String("result-file", defaultResultFile, "the file the result is written to, as JSON")
	check := decl(fs)
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if fs.NArg() > 0 {
		say(stderr, "vmcopy %s: unexpected argument %q\n", name, fs.Arg(0))
		return exitUsage
	}
	do, err := check()
	if err != nil {
		say(stderr, "vmcopy %s: %v\n", name, err)
		return exitUsage
	}
	start := time.Now()
	res := do(ctx, stderr)
	res.Command = name
	res.Seconds = math.Round(time.Since(start).Seconds()*1000) / 1000
	judge, judged := verdictOf[name]
	if err := result.Write(*resultFile, res); err != nil {
		say(stderr, "vmcopy %s: %v\n", name, err)
		if judged {
			say(stderr, "vmcopy %s: not a verdict: the result could not be written\n", name)
			return exitUnreached
		}
		return exitFail
	}
	return exitOf(stderr, name, res, judge)
}

// exitOf is the exit code of a command's written result. judge is nil for a
// command whose every failure is a verdict; a failure without an error is one.
func exitOf(stderr io.Writer, name string, res result.Result, judge func(result.Reason) bool) int {
	switch {
	case res.OK:
		return exitOK
	case res.Error == nil:
		return exitFail
	case judge == nil:
		say(stderr, "vmcopy %s: %s: %s\n", name, res.Error.Reason, res.Error.Message)
		return exitFail
	case judge(res.Error.Reason):
		say(stderr, "vmcopy %s: verdict: %s: %s\n", name, res.Error.Reason, res.Error.Message)
		return exitFail
	}
	say(stderr, "vmcopy %s: not a verdict: %s: %s\n", name, res.Error.Reason, res.Error.Message)
	return exitUnreached
}

// notBuiltIn declares a command this vmcopy lists but cannot run: it fails
// with the reason given.
func notBuiltIn(reason result.Reason, message string) declare {
	return func(*flag.FlagSet) func() (command, error) {
		return func() (command, error) {
			return func(context.Context, io.Writer) result.Result {
				return result.Result{Error: result.Fail(reason, message)}
			}, nil
		}
	}
}

// failure is the error of a command: the reason given, or Timeout when the
// command was stopped or ran out of time.
func failure(ctx context.Context, reason result.Reason, err error) *result.Error {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		reason = result.Timeout
	}
	return result.Fail(reason, err.Error())
}

func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

// diskFlag is a repeatable --disk flag: key=device, then name=value fields of
// the known names; a part not starting with a known name and "=" continues the
// field before it. The first flag that cannot be read is kept in err for the
// command's check, not returned by Set, so the flag package never prints a value.
type diskFlag struct {
	known []string
	specs []diskSpec
	err   error
}

type diskSpec struct {
	key    int32
	device string
	fields map[string]string
}

func (f *diskFlag) String() string { return "" }

func (f *diskFlag) Set(s string) error {
	if f.err != nil {
		return nil
	}
	d, err := parseDisk(s, f.known)
	if err != nil {
		f.err = fmt.Errorf("--disk: %w", err)
		return nil
	}
	for _, o := range f.specs {
		if o.key == d.key {
			f.err = fmt.Errorf("--disk: disk %d is given twice", d.key)
			return nil
		}
		if o.device == d.device {
			f.err = fmt.Errorf("--disk: disks %d and %d name the same device", o.key, d.key)
			return nil
		}
	}
	f.specs = append(f.specs, d)
	return nil
}

func parseDisk(s string, known []string) (diskSpec, error) {
	parts := strings.Split(s, ",")
	k, device, ok := strings.Cut(parts[0], "=")
	if !ok || device == "" {
		return diskSpec{}, errors.New("want key=device first")
	}
	key, err := strconv.ParseInt(k, 10, 32)
	if err != nil || key < 0 {
		return diskSpec{}, fmt.Errorf("the disk key %q is not a number from 0 to %d", k, math.MaxInt32)
	}
	d := diskSpec{key: int32(key), device: device, fields: map[string]string{}}
	last := ""
	for _, p := range parts[1:] {
		name, value, ok := strings.Cut(p, "=")
		if ok && slices.Contains(known, name) {
			if _, dup := d.fields[name]; dup {
				return diskSpec{}, fmt.Errorf("%s is given twice", name)
			}
			if value == "" {
				return diskSpec{}, fmt.Errorf("%s has no value", name)
			}
			d.fields[name] = value
			last = name
			continue
		}
		switch {
		case last == "" && !ok:
			// The part may be a value given without its name; it is not shown.
			return diskSpec{}, errors.New("want name=value after the device")
		case last == "":
			return diskSpec{}, fmt.Errorf("unknown field %q, want %s", name, strings.Join(known, " or "))
		}
		d.fields[last] += "," + p
	}
	return d, nil
}

// Package bundle carries a release to a Sovereign that reaches no origin
// registry: bundle-make copies the closure of one release from a registry
// into a file, bundle-load copies it from that file into the region's
// registry. The file is a tar archive of an OCI image layout, so a person can
// read it with any OCI tool before it crosses the air gap.
//
// Both subcommands run the copy of closure-copy against a registry this
// process serves on a loopback address from the layout, so a release in a
// bundle is checked as a release on a registry is: every digest present,
// every listed tag at its digest, catalyst-bom and catalyst-kit signed by the
// release key of RELEASE_PUBLIC_KEY_B64, never by a key the bundle carries.
// bundle-load verifies the whole bundle before it writes a byte to the
// region's registry, and it moves no channel tag: release-sync, run with an
// empty origin, finds the loaded release and moves the channel.
//
// A bundle holds the whole release. --capabilities, the flag of closure-copy,
// leaves out the images of the capabilities that are off: bundle-make needs it to
// read a region, whose registry lacks them, and bundle-load needs the same for a
// bundle made that way. Without it a bundle that lacks an image is refused.
package bundle

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/closure"
)

const (
	loadUsage = "usage: bundle-load --input <file> --to <host> --release-path <path> [--auth-file <file>]... " +
		"[--version <v>] [--capabilities <NAME>=<value>,...] [--to-scheme https|http] [--to-ca <file>]"
	makeUsage = "usage: bundle-make --version <v> --from <host> --release-path <path> --output <file> " +
		"[--capabilities <NAME>=<value>,...] [--auth-file <file>]... [--from-scheme https|http] [--from-ca <file>]"
)

type files []string

func (f *files) String() string     { return strings.Join(*f, ",") }
func (f *files) Set(v string) error { *f = append(*f, v); return nil }

// endpoint is the registry one side of the copy names.
type endpoint struct {
	host, scheme, ca string
	auth             files
}

func (e endpoint) flags(side string) []string {
	out := []string{"--" + side, e.host, "--" + side + "-scheme", e.scheme}
	if e.ca != "" {
		out = append(out, "--"+side+"-ca", e.ca)
	}
	for _, a := range e.auth {
		out = append(out, "--auth-file", a)
	}
	return out
}

func (e *endpoint) bind(fs *flag.FlagSet, side string) {
	fs.StringVar(&e.host, side, "", "the registry host")
	fs.StringVar(&e.scheme, side+"-scheme", "https", "https, or http for a registry inside the cluster")
	fs.StringVar(&e.ca, side+"-ca", "", "a PEM file of the CA the registry's certificate chains to")
	fs.Var(&e.auth, "auth-file", "a registry auth file ({\"auths\":{host:{auth}}}); repeatable")
}

// capabilities is the flag of closure-copy, handed on when it is set.
type capabilities string

func (c *capabilities) bind(fs *flag.FlagSet) {
	fs.StringVar((*string)(c), "capabilities", "", "the switches of the Sovereign as closure-copy takes them; empty: the whole release")
}

func (c capabilities) flags() []string {
	if c == "" {
		return nil
	}
	return []string{"--capabilities", string(c)}
}

// LoadMain is the subcommand bundle-load.
func LoadMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	var to endpoint
	var state capabilities
	var input, path, version string
	fs := flag.NewFlagSet("bundle-load", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&input, "input", "", "the bundle file bundle-make wrote")
	fs.StringVar(&path, "release-path", "", "the path of the release repositories, as on the origin")
	fs.StringVar(&version, "version", "", "the release to load, when the bundle holds more than one")
	state.bind(fs)
	to.bind(fs, "to")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || input == "" || to.host == "" || path == "" {
		return nil, errors.New(loadUsage)
	}
	dir, err := os.MkdirTemp("", "bundle-load-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	s, err := readBundle(input, dir)
	if err != nil {
		return nil, err
	}
	if version == "" {
		// A release is tagged by its version or its candidate id, both of
		// which begin with a digit; a channel tag or a signature does not.
		var held []string
		for _, t := range s.tagsOf(path + "/catalyst-bom") {
			if t[0] >= '0' && t[0] <= '9' {
				held = append(held, t)
			}
		}
		switch len(held) {
		case 0:
			return nil, fmt.Errorf("the bundle %s holds no release under %s", input, path)
		case 1:
			version = held[0]
		default:
			return nil, fmt.Errorf("the bundle %s holds the releases %s: name one with --version", input, strings.Join(held, ", "))
		}
	}
	addr, stop, err := serve(s)
	if err != nil {
		return nil, err
	}
	defer stop()
	bundle := endpoint{host: addr, scheme: "http"}
	common := append([]string{"--version", version, "--release-path", path}, state.flags()...)
	ev, err := closure.Main(ctx, slices.Concat([]string{"--verify-only"}, common, bundle.flags("to")), stderr)
	if err != nil {
		return nil, fmt.Errorf("the bundle %s does not hold the release %s whole and signed by the release key, nothing was written to %s: %w",
			input, version, to.host, named(err, addr, input))
	}
	ev2, err := closure.Main(ctx, slices.Concat(common, bundle.flags("from"), to.flags("to")), stderr)
	if err != nil {
		return nil, named(err, addr, input)
	}
	ev = append(names(slices.Concat(ev, ev2), addr, input),
		fmt.Sprintf("the release %s is on %s; no channel tag was moved: release-sync moves the channel to it", version, to.host))
	return ev, nil
}

// MakeMain is the subcommand bundle-make.
func MakeMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	var from endpoint
	var state capabilities
	var output, path, version string
	fs := flag.NewFlagSet("bundle-make", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&version, "version", "", "the release: the tag of catalyst-bom")
	fs.StringVar(&path, "release-path", "", "the path of the release repositories on --from")
	fs.StringVar(&output, "output", "", "the bundle file to write")
	state.bind(fs)
	from.bind(fs, "from")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || version == "" || from.host == "" || path == "" || output == "" {
		return nil, errors.New(makeUsage)
	}
	dir, err := os.MkdirTemp("", "bundle-make-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	s, err := newStore(dir, true)
	if err != nil {
		return nil, err
	}
	addr, stop, err := serve(s)
	if err != nil {
		return nil, err
	}
	defer stop()
	bundle := endpoint{host: addr, scheme: "http"}
	ev, err := closure.Main(ctx, slices.Concat([]string{"--version", version, "--release-path", path}, state.flags(), from.flags("from"), bundle.flags("to")), stderr)
	if err != nil {
		return nil, named(err, addr, output)
	}
	manifests, blobs, err := s.write(output)
	if err != nil {
		return nil, fmt.Errorf("the bundle %s: %w", output, err)
	}
	ev = append(names(ev, addr, output),
		fmt.Sprintf("wrote the bundle %s: the release %s of %s, %d manifests and %d blobs", output, version, from.host, manifests, blobs))
	return ev, nil
}

// names says "the bundle <file>" where closure-copy names the loopback
// address it was given, which means nothing once the process ends.
func names(ev []string, addr, file string) []string {
	out := make([]string, len(ev))
	for i, e := range ev {
		out[i] = strings.ReplaceAll(e, addr, "the bundle "+file)
	}
	return out
}

func named(err error, addr, file string) error {
	if !strings.Contains(err.Error(), addr) {
		return err
	}
	return &renamed{msg: strings.ReplaceAll(err.Error(), addr, "the bundle "+file), err: err}
}

// renamed keeps what errors.Is finds in err, ErrTransient first, under a
// message that names the bundle.
type renamed struct {
	msg string
	err error
}

func (r *renamed) Error() string { return r.msg }
func (r *renamed) Unwrap() error { return r.err }

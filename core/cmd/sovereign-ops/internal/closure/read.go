package closure

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// ReadRelease reads the release a run of closure-copy with these flags would
// copy, and writes nothing: the bill of materials at --version, else
// --channel, on --from (a candidate's beside its kit, every release's on --to
// with --verify-only), verified with the release
// key of RELEASE_PUBLIC_KEY_B64, refused when it is not of that version or
// channel, and the kit it names verified too. --set-channel, --pack-repo and
// --list-charts write, so they are refused here. release-sync reads a
// candidate this way before it decides whether to copy it.
func ReadRelease(ctx context.Context, args []string, stderr io.Writer) (*release.Release, error) {
	c, err := parse(args, stderr)
	if err != nil {
		return nil, err
	}
	if c.setChannel != "" || c.packRepo != "" || c.listCharts != "" {
		return nil, errors.New("a read of the release takes neither --set-channel, --pack-repo nor --list-charts: " + usage)
	}
	key, err := parseKey(os.Getenv("RELEASE_PUBLIC_KEY_B64"))
	if err != nil {
		return nil, err
	}
	logins, err := loginsOf(c.authFiles)
	if err != nil {
		return nil, err
	}
	host, scheme, ca := c.from, c.fromScheme, c.fromCA
	if c.verifyOnly {
		host, scheme, ca = c.to, c.toScheme, c.toCA
	}
	src, err := newRegistry(host, scheme, ca, logins[host])
	if err != nil {
		return nil, err
	}
	o := Options{Version: c.version, Channel: c.channel, ReleasePath: c.releasePath, From: src, To: src, Key: key, VerifyOnly: c.verifyOnly, Log: stderr}
	if !c.verifyOnly {
		if o.Candidate, err = c.staged(src, logins, stderr); err != nil {
			return nil, err
		}
	}
	rel, _, err := o.readRelease(ctx, o.billSource())
	return rel, err
}

const tagsUsage = "usage: --to <host> --release-path <path> [--auth-file <file>]... [--to-scheme https|http] [--to-ca <file>]"

// ReleaseTags lists the tags of catalyst-bom under --release-path on --to: the
// versions, channels and signatures the registry holds. It writes nothing and
// verifies nothing: a release a tag names is read with ReadRelease. A registry
// without catalyst-bom holds no tag. release-sync lists the releases an offline
// bundle loaded into the region's registry this way.
func ReleaseTags(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	var to, scheme, ca, path string
	var auth []string
	fs := flag.NewFlagSet("release-tags", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&to, "to", "", "the registry host")
	fs.StringVar(&scheme, "to-scheme", "https", "https or http")
	fs.StringVar(&ca, "to-ca", "", "a PEM bundle trusted for --to beside the system's")
	fs.StringVar(&path, "release-path", "", "REGISTRY_PATH_RELEASE: the path of catalyst-bom")
	fs.Var((*files)(&auth), "auth-file", "a Docker configuration with registry logins (repeatable)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || to == "" || path == "" {
		return nil, errors.New(tagsUsage)
	}
	logins, err := loginsOf(auth)
	if err != nil {
		return nil, err
	}
	r, err := newRegistry(to, scheme, ca, logins[to])
	if err != nil {
		return nil, err
	}
	return r.tags(ctx, path+"/catalyst-bom")
}

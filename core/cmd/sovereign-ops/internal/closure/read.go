package closure

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// ReadRelease reads the release a run of closure-copy with these flags would
// copy, and writes nothing: the bill of materials at --version, else
// --channel, on --from (on --to with --verify-only), verified with the release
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
	o := Options{Version: c.version, Channel: c.channel, ReleasePath: c.releasePath, Key: key, Log: stderr}
	rel, _, err := o.readRelease(ctx, src)
	return rel, err
}

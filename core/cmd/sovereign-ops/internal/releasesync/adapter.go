package releasesync

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/closure"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// AuthFile is where the CronJob mounts the registry logins from the secrets
// store: a Docker configuration with the login of LOCAL_REGISTRY_HOST and,
// when the origin wants one, of ORIGIN_REGISTRY_HOST.
const AuthFile = "/var/run/release-sync/registry/config.json"

// ChainFile is where the CronJob mounts the key ca.crt of the Secret
// flux-system/cutover-harbor-ca, the chain of the region's registry the
// cutover flip writes (internal/flip); it is absent before the cutover.
const ChainFile = "/var/run/release-sync/registry-chain/ca.crt"

// flagSet are the flags of closure-copy for this Sovereign's variables:
// origin names the origin registry and is empty offline, when
// ORIGIN_REGISTRY_HOST is empty; local names the region's registry, the
// release path and the logins; self names the region's registry as the
// source of a copy, which moves a channel tag of a release a bundle loaded.
type flagSet struct {
	origin, local, self []string
	// state names the Sovereign's switches (--capabilities), so a copy leaves out
	// the images of the capabilities that are off; empty: it leaves out nothing.
	state []string
}

// registryClosure is the Closure of a run: the reader, the copier and the tag
// lister of closure-copy, with the flags of this Sovereign's variables.
// Without an origin it reads only the region's registry, where bundle-load
// put the releases of offline media.
type registryClosure struct {
	flags flagSet
	log   io.Writer
	read  func(context.Context, []string, io.Writer) (*release.Release, error)
	copy  func(context.Context, []string, io.Writer) ([]string, error)
	tags  func(context.Context, []string, io.Writer) ([]string, error)
}

func (r registryClosure) offline() bool { return len(r.flags.origin) == 0 }

func (r registryClosure) args(lead []string, sets ...[]string) []string {
	a := append([]string{}, lead...)
	for _, s := range sets {
		a = append(a, s...)
	}
	return a
}

// Read returns the release the origin's channel tag names; offline, the
// highest release of the channel a bundle loaded into the region's registry.
func (r registryClosure) Read(ctx context.Context, channel string) (*release.Release, error) {
	if r.offline() {
		return r.loaded(ctx, channel)
	}
	return r.read(ctx, r.args([]string{"--channel", channel}, r.flags.origin, r.flags.local), r.log)
}

// loaded reads the version tags of the bill of materials on the region's
// registry, highest first, and returns the first release of channel. A bill
// that cannot be read or verified is an error, never skipped; no release of
// the channel is closure.ErrNoRelease.
func (r registryClosure) loaded(ctx context.Context, channel string) (*release.Release, error) {
	tags, err := r.tags(ctx, r.flags.local, r.log)
	if err != nil {
		return nil, fmt.Errorf("the releases of the region's registry: %w", err)
	}
	type tagged struct {
		tag string
		v   version
	}
	var vs []tagged
	for _, t := range tags {
		if v, err := parseVersion(t); err == nil {
			vs = append(vs, tagged{t, v})
		}
	}
	sort.SliceStable(vs, func(i, j int) bool { return vs[i].v.compare(vs[j].v) > 0 })
	for _, v := range vs {
		rel, err := r.read(ctx, r.args([]string{"--verify-only", "--version", v.tag}, r.flags.local), r.log)
		if errors.Is(err, closure.ErrNoRelease) {
			// The registry lists the tag: a bill it then cannot serve is a
			// release that cannot be read, never "no bundle loaded".
			return nil, fmt.Errorf("the release %s the region's registry lists cannot be read: %v", v.tag, err)
		}
		if err != nil {
			return nil, fmt.Errorf("the release %s of the region's registry: %w", v.tag, err)
		}
		if rel.Channel == channel {
			return rel, nil
		}
	}
	return nil, fmt.Errorf("the region's registry holds no release of the channel %s: %w", channel, closure.ErrNoRelease)
}

// Local reads the verified release the region's own channel tag names
// (closure-copy --verify-only reads the bill on --to); a tag that does not
// exist is no release there, every other failed read an error.
func (r registryClosure) Local(ctx context.Context, channel string) (string, bool, error) {
	rel, err := r.read(ctx, r.args([]string{"--verify-only", "--channel", channel}, r.flags.local), r.log)
	switch {
	case errors.Is(err, closure.ErrNoRelease):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("the channel tag %s of the region's registry: %w", channel, err)
	}
	return rel.Version, true, nil
}

// Copy copies the closure of the release and verifies it on the region's
// registry; it moves no channel tag. Offline the bundle put it there, so it
// only verifies it. An image held without one of platforms, those of the nodes,
// is copied again, or fails the check.
func (r registryClosure) Copy(ctx context.Context, version string, platforms []string) error {
	if r.offline() {
		return r.run(ctx, r.args([]string{"--verify-only", "--version", version}, r.flags.local, r.flags.state, nodes(platforms)))
	}
	return r.run(ctx, r.args([]string{"--version", version}, r.flags.origin, r.flags.local, r.flags.state, nodes(platforms)))
}

// nodes is the flag that hands on platforms, none without one.
func nodes(platforms []string) []string {
	if len(platforms) == 0 {
		return nil
	}
	return []string{"--node-platforms", strings.Join(platforms, ",")}
}

// MoveChannel verifies the release on the region's registry once more and
// then moves the channel tag to it, the bill of materials last. Offline the
// region's registry is the source as well, so nothing is copied.
func (r registryClosure) MoveChannel(ctx context.Context, version, channel string, platforms []string) error {
	from := r.flags.origin
	if r.offline() {
		from = r.flags.self
	}
	return r.run(ctx, r.args([]string{"--version", version, "--set-channel", channel}, from, r.flags.local, r.flags.state, nodes(platforms)))
}

func (r registryClosure) run(ctx context.Context, args []string) error {
	evidence, err := r.copy(ctx, args, r.log)
	for _, e := range evidence {
		_, _ = fmt.Fprintln(r.log, "release-sync: closure-copy: "+e)
	}
	return err
}

// registryFlags are the flags of closure-copy: the origin, unless
// ORIGIN_REGISTRY_HOST is empty, the region's registry, the release path and
// the logins. A non-empty ORIGIN_REGISTRY_CA_B64 is written to dir and trusted
// for the origin, a non-empty chainFile for the region's registry. A non-empty
// RELEASE_CAPABILITIES names the Sovereign's switches.
func registryFlags(getenv func(string) string, authFile, chainFile, dir string) (flagSet, error) {
	var f flagSet
	for _, k := range []string{"LOCAL_REGISTRY_HOST", "REGISTRY_PATH_RELEASE"} {
		if getenv(k) == "" {
			return f, fmt.Errorf("%s is empty: release-sync cannot name the registries", k)
		}
	}
	host := getenv("LOCAL_REGISTRY_HOST")
	f.local = []string{"--to", host, "--release-path", getenv("REGISTRY_PATH_RELEASE"), "--auth-file", authFile}
	f.self = []string{"--from", host, "--from-scheme", "https"}
	if v := getenv("RELEASE_CAPABILITIES"); v != "" {
		f.state = []string{"--capabilities", v}
	}
	switch st, err := os.Stat(chainFile); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return flagSet{}, fmt.Errorf("the chain of %s: %w", host, err)
	case st.Size() > 0:
		f.local = append(f.local, "--to-ca", chainFile)
		f.self = append(f.self, "--from-ca", chainFile)
	}
	origin := getenv("ORIGIN_REGISTRY_HOST")
	if origin == "" {
		return f, nil
	}
	scheme := getenv("ORIGIN_REGISTRY_SCHEME")
	if scheme == "" {
		return flagSet{}, errors.New("ORIGIN_REGISTRY_SCHEME is empty: release-sync cannot name the registries")
	}
	f.origin = []string{"--from", origin, "--from-scheme", scheme}
	// Which registry an artifact of another registry belongs to: it is read there, not at the parent's.
	if projects := getenv("REGISTRY_PROXY_PROJECTS_JSON"); projects != "" {
		f.origin = append(f.origin, "--proxy-projects", projects)
		if v := getenv("REGISTRY_PATH_XPKG"); v != "" {
			f.origin = append(f.origin, "--xpkg-path", v)
		}
	}
	if ca := getenv("ORIGIN_REGISTRY_CA_B64"); ca != "" {
		pem, err := base64.StdEncoding.DecodeString(ca)
		if err != nil {
			return flagSet{}, fmt.Errorf("ORIGIN_REGISTRY_CA_B64 is not base64: %w", err)
		}
		p := filepath.Join(dir, "origin-ca.pem")
		if err := os.WriteFile(p, pem, 0o600); err != nil {
			return flagSet{}, err
		}
		f.origin = append(f.origin, "--from-ca", p)
	}
	return f, nil
}

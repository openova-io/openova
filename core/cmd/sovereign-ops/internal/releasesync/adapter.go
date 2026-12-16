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

// registryClosure is the Closure of a run: the reader and the copier of
// closure-copy, with the flags of this Sovereign's variables.
type registryClosure struct {
	flags []string
	log   io.Writer
	read  func(context.Context, []string, io.Writer) (*release.Release, error)
	copy  func(context.Context, []string, io.Writer) ([]string, error)
}

func (r registryClosure) Read(ctx context.Context, channel string) (*release.Release, error) {
	return r.read(ctx, append([]string{"--channel", channel}, r.flags...), r.log)
}

// Local reads the verified release the region's own channel tag names
// (closure-copy --verify-only reads the bill on --to); a tag that does not
// exist is no release there, every other failed read an error.
func (r registryClosure) Local(ctx context.Context, channel string) (string, bool, error) {
	rel, err := r.read(ctx, append([]string{"--verify-only", "--channel", channel}, r.flags...), r.log)
	switch {
	case errors.Is(err, closure.ErrNoRelease):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("the channel tag %s of the region's registry: %w", channel, err)
	}
	return rel.Version, true, nil
}

// Copy copies the closure of the release and verifies it on the region's
// registry; it moves no channel tag.
func (r registryClosure) Copy(ctx context.Context, version string) error {
	return r.run(ctx, "--version", version)
}

// MoveChannel verifies the release on the region's registry once more and
// then moves the channel tag to it, the bill of materials last.
func (r registryClosure) MoveChannel(ctx context.Context, version, channel string) error {
	return r.run(ctx, "--version", version, "--set-channel", channel)
}

func (r registryClosure) run(ctx context.Context, lead ...string) error {
	evidence, err := r.copy(ctx, append(lead, r.flags...), r.log)
	for _, e := range evidence {
		_, _ = fmt.Fprintln(r.log, "release-sync: closure-copy: "+e)
	}
	return err
}

// registryFlags are the flags of closure-copy every call shares: the origin
// and the region's registry, the release path and the logins. A non-empty
// ORIGIN_REGISTRY_CA_B64 is written to dir and trusted for the origin, a
// non-empty chainFile for the region's registry.
func registryFlags(getenv func(string) string, authFile, chainFile, dir string) ([]string, error) {
	need := map[string]string{}
	for _, k := range []string{"ORIGIN_REGISTRY_HOST", "ORIGIN_REGISTRY_SCHEME", "LOCAL_REGISTRY_HOST", "REGISTRY_PATH_RELEASE"} {
		if need[k] = getenv(k); need[k] == "" {
			return nil, fmt.Errorf("%s is empty: release-sync cannot name the registries", k)
		}
	}
	flags := []string{"--from", need["ORIGIN_REGISTRY_HOST"], "--from-scheme", need["ORIGIN_REGISTRY_SCHEME"],
		"--to", need["LOCAL_REGISTRY_HOST"], "--release-path", need["REGISTRY_PATH_RELEASE"], "--auth-file", authFile}
	if ca := getenv("ORIGIN_REGISTRY_CA_B64"); ca != "" {
		pem, err := base64.StdEncoding.DecodeString(ca)
		if err != nil {
			return nil, fmt.Errorf("ORIGIN_REGISTRY_CA_B64 is not base64: %w", err)
		}
		f := filepath.Join(dir, "origin-ca.pem")
		if err := os.WriteFile(f, pem, 0o600); err != nil {
			return nil, err
		}
		flags = append(flags, "--from-ca", f)
	}
	switch st, err := os.Stat(chainFile); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("the chain of %s: %w", need["LOCAL_REGISTRY_HOST"], err)
	case st.Size() > 0:
		flags = append(flags, "--to-ca", chainFile)
	}
	return flags, nil
}

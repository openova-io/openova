// Package releasesync is the subcommand release-sync, the CronJob every region
// runs on RELEASE_SYNC_SCHEDULE. Unless SOVEREIGN_CONSUME is origin, it reads
// the release the origin's channel tag names (verified with
// RELEASE_PUBLIC_KEY_B64); with ORIGIN_REGISTRY_HOST empty (offline media) it
// reads the highest release of the channel that bundle-load put in the
// region's registry, and no bundle loaded is nothing to do. The release
// RELEASE_RUNNING_VERSION already runs is nothing to do; it refuses one
// lower, outside its upgradeFrom or its Kubernetes range, or any while a
// candidate runs. It then reads the release the region's own channel tag
// names: at that release is nothing to do, above it the region is held; else
// it copies and verifies the closure in the region's registry and, only when
// RELEASE_AUTO is true, then moves the channel tag. A refusal or a hold ends
// the run with success; nothing is deleted, and no tag is moved back.
//
// In a region added after the hand-over that has a registry of its own the
// origin is the writer region's registry, and a run first fills the own one
// with the running release (fill.go).
package releasesync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/closure"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// Closure reads and copies releases between the origin and the region's registry.
type Closure interface {
	// Read returns the verified release the origin's tag channel names or,
	// with no origin, the highest verified release of the channel a bundle
	// loaded into the region's registry.
	Read(ctx context.Context, channel string) (*release.Release, error)
	// Local returns the version of the verified release the region's own tag
	// channel names, or present false when that tag does not exist; a bill
	// that exists but cannot be read or verified is an error.
	Local(ctx context.Context, channel string) (version string, present bool, err error)
	// Copy copies and verifies a release's closure for nodes of platforms, moving no channel tag.
	Copy(ctx context.Context, version string, platforms []string) error
	// MoveChannel verifies the release in the region's registry and moves channel to it.
	MoveChannel(ctx context.Context, version, channel string, platforms []string) error
}

// Node is a node of the region with the kubelet version and the platform
// (<os>/<architecture>) it reports.
type Node struct {
	Name, Kubelet, Platform string
}

// Cluster lists the region's nodes.
type Cluster interface {
	Nodes(ctx context.Context) ([]Node, error)
}

// Config is what a run reads from the Sovereign's variables.
type Config struct {
	Consume string // SOVEREIGN_CONSUME: origin or local
	Origin  string // ORIGIN_REGISTRY_HOST
	Channel string // RELEASE_CHANNEL
	Auto    string // RELEASE_AUTO: true or false
	Running string // RELEASE_RUNNING_VERSION
}

// ConfigFrom reads a Config with getenv.
func ConfigFrom(getenv func(string) string) Config {
	return Config{Consume: getenv("SOVEREIGN_CONSUME"), Origin: getenv("ORIGIN_REGISTRY_HOST"),
		Channel: getenv("RELEASE_CHANNEL"), Auto: getenv("RELEASE_AUTO"), Running: getenv("RELEASE_RUNNING_VERSION")}
}

// idle returns the evidence of a run with nothing to do, or done false.
func (c Config) idle() (evidence []string, done bool, err error) {
	switch c.Consume {
	case "origin":
		return []string{"SOVEREIGN_CONSUME is origin: the Sovereign reads the origin registry, so nothing is copied"}, true, nil
	case "local":
	default:
		return nil, true, fmt.Errorf("SOVEREIGN_CONSUME is %q, want origin or local", c.Consume)
	}
	return nil, false, nil
}

// source names where the releases of a run come from, in its evidence.
func (c Config) source() string {
	if c.Origin == "" {
		return "an offline bundle loaded"
	}
	return "the origin offers"
}

// Run runs release-sync with c against the closure cl and the cluster k.
func Run(ctx context.Context, c Config, cl Closure, k Cluster, log io.Writer) ([]string, error) {
	if evidence, done, err := c.idle(); done {
		return evidence, err
	}
	switch {
	case c.Channel != "stable" && c.Channel != "candidate" && c.Channel != "edge":
		return nil, fmt.Errorf("RELEASE_CHANNEL is %q, want stable, candidate or edge", c.Channel)
	case c.Auto != "true" && c.Auto != "false":
		return nil, fmt.Errorf("RELEASE_AUTO is %q, want true or false", c.Auto)
	case c.Running == "":
		return nil, errors.New("RELEASE_RUNNING_VERSION is empty: the version this Sovereign runs is unknown, so no release is compared with it")
	case candidateRe.MatchString(c.Running):
		return refuse(log, "the running version %s is a candidate of the release train, not a release, so no release of the channel %s is compared with it", c.Running, c.Channel)
	}
	running, err := parseVersion(c.Running)
	if err != nil {
		return nil, fmt.Errorf("RELEASE_RUNNING_VERSION: %w", err)
	}
	rel, err := cl.Read(ctx, c.Channel)
	switch {
	case errors.Is(err, closure.ErrNoRelease) && c.Origin == "":
		return say(log, "nothing to do: no offline bundle loaded a release of the channel %s into the region's registry", c.Channel)
	case errors.Is(err, closure.ErrNoRelease):
		return nil, fmt.Errorf("the origin %s does not publish the channel %s: %w", c.Origin, c.Channel, err)
	}
	if err != nil {
		return nil, err
	}
	next, err := parseVersion(rel.Version)
	if err != nil {
		return nil, fmt.Errorf("the release of the channel %s: %w", c.Channel, err)
	}
	switch d := next.compare(running); {
	case d == 0 && c.Origin == "":
		return say(log, "nothing to do: the release %s of the channel %s, which an offline bundle loaded, is the release this Sovereign runs", rel.Version, c.Channel)
	case d == 0:
		return say(log, "nothing to do: the channel %s offers the release %s, which this Sovereign runs", c.Channel, rel.Version)
	case d < 0:
		return refuse(log, "the release %s of the channel %s is lower than the running version %s", rel.Version, c.Channel, c.Running)
	}
	if evidence, done, err := held(ctx, cl, c.Channel, next, rel.Version, c.source(), log); done {
		return evidence, err
	}
	if !anyRange(rel.UpgradeFrom, running) {
		return refuse(log, "the release %s takes an upgrade only from [%s], and the running version %s is in none of these ranges",
			rel.Version, strings.Join(rel.UpgradeFrom, ", "), c.Running)
	}
	nodes, err := k.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	if reason, err := outsideKubernetes(nodes, rel); err != nil || reason != "" {
		if err != nil {
			return nil, err
		}
		return refuse(log, "%s", reason)
	}
	platforms := platformsOf(nodes)
	if err := cl.Copy(ctx, rel.Version, platforms); err != nil {
		return nil, err
	}
	evidence := []string{fmt.Sprintf("copied the release %s of the channel %s from %s to the region's registry and verified it there", rel.Version, c.Channel, c.Origin)}
	if c.Origin == "" {
		evidence = []string{fmt.Sprintf("verified the release %s of the channel %s, which an offline bundle loaded, in the region's registry", rel.Version, c.Channel)}
	}
	if c.Auto != "true" {
		return append(evidence, fmt.Sprintf("RELEASE_AUTO is false: the channel tag %s of the region's registry is not moved", c.Channel)), nil
	}
	if err := cl.MoveChannel(ctx, rel.Version, c.Channel, platforms); err != nil {
		return nil, err
	}
	return append(evidence, fmt.Sprintf("moved the channel tag %s of the region's registry to the release %s", c.Channel, rel.Version)), nil
}

// refuse logs why a release is not taken and returns it as evidence.
func refuse(log io.Writer, format string, a ...interface{}) ([]string, error) {
	return say(log, "refused: "+format+"; nothing is copied", a...)
}

// say logs the one line of a run that ends with success and copies nothing,
// and returns it as evidence.
func say(log io.Writer, format string, a ...interface{}) ([]string, error) {
	line := fmt.Sprintf(format, a...)
	_, _ = fmt.Fprintln(log, "release-sync: "+line)
	return []string{line}, nil
}

// held reads the release the region's own channel tag names and ends the run
// (done) when it is the release next, which source names, (nothing to do) or
// higher (the region is held: no copy over it, no tag moved back). An absent
// tag or a lower release goes on; a bill that cannot be read is an error.
func held(ctx context.Context, cl Closure, channel string, next version, offered, source string, log io.Writer) ([]string, bool, error) {
	at, present, err := cl.Local(ctx, channel)
	if err != nil {
		return nil, true, err
	}
	if !present {
		return nil, false, nil
	}
	local, err := parseVersion(at)
	if err != nil {
		return nil, true, fmt.Errorf("the release of the channel tag %s of the region's registry: %w", channel, err)
	}
	var evidence []string
	switch d := local.compare(next); {
	case d == 0:
		evidence, err = say(log, "nothing to do: the channel tag %s of the region's registry is at the release %s, which %s", channel, at, source)
	case d > 0:
		evidence, err = say(log, "held: the local channel is at %s, %s %s", at, source, offered)
	default:
		return nil, false, nil
	}
	return evidence, true, err
}

// anyRange reports whether v lies in one of ranges (none when empty).
func anyRange(ranges []string, v version) bool {
	for _, r := range ranges {
		if inRange(r, v) {
			return true
		}
	}
	return false
}

// platformsOf are the platforms of the nodes, each once.
func platformsOf(nodes []Node) []string {
	var out []string
	for _, n := range nodes {
		if n.Platform != "" && !slices.Contains(out, n.Platform) {
			out = append(out, n.Platform)
		}
	}
	slices.Sort(out)
	return out
}

// outsideKubernetes names the first node outside the release's Kubernetes
// [minimum, maximum], or is empty when every node fits.
func outsideKubernetes(nodes []Node, rel *release.Release) (string, error) {
	lo, err := kubeVersion(rel.Kubernetes.Minimum)
	if err != nil {
		return "", fmt.Errorf("the release %s, kubernetes.minimum: %w", rel.Version, err)
	}
	hi, err := kubeVersion(rel.Kubernetes.Maximum)
	if err != nil {
		return "", fmt.Errorf("the release %s, kubernetes.maximum: %w", rel.Version, err)
	}
	if len(nodes) == 0 {
		return "", errors.New("the region lists no node, so no Kubernetes version is checked")
	}
	for _, n := range nodes {
		v, err := kubeVersion(n.Kubelet)
		if err != nil {
			return "", fmt.Errorf("the node %s: %w", n.Name, err)
		}
		if compareKube(v, lo) < 0 || compareKube(v, hi) > 0 {
			return fmt.Sprintf("the node %s runs Kubernetes %s, outside the range [%s, %s] of the release %s",
				n.Name, n.Kubelet, rel.Kubernetes.Minimum, rel.Kubernetes.Maximum, rel.Version), nil
		}
	}
	return "", nil
}

// wiring is what Main and CapabilityImagesMain hand a run: the environment, the region's cluster,
// the reader, the copier and the tag lister of closure-copy and the mounted
// files.
type wiring struct {
	getenv          func(string) string
	cluster         func() (Region, error)
	read            func(context.Context, []string, io.Writer) (*release.Release, error)
	copy            func(context.Context, []string, io.Writer) ([]string, error)
	tags            func(context.Context, []string, io.Writer) ([]string, error)
	auth, chainFile string
	writerAuth      string // the login of the writer region's registry, for a fill
}

// production is the wiring of the CronJob.
var production = wiring{getenv: os.Getenv, cluster: regionCluster, read: closure.ReadRelease, copy: closure.Main,
	tags: closure.ReleaseTags, auth: AuthFile, chainFile: ChainFile, writerAuth: WriterAuthFile}

// regionCluster is the API server of the Pod's own cluster.
func regionCluster() (Region, error) {
	a, err := inCluster()
	if err != nil {
		return nil, err
	}
	return a, nil
}

// Main runs release-sync with the CronJob's environment; it takes no arguments.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	return production.main(ctx, args, stderr)
}

func (w wiring) main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	if len(args) != 0 {
		return nil, errors.New("usage: release-sync")
	}
	c := ConfigFrom(w.getenv)
	if evidence, done, err := c.idle(); done {
		return evidence, err
	}
	cl, done, err := w.closure(ctx, stderr)
	if err != nil {
		return nil, err
	}
	defer done()
	k, err := w.cluster()
	if err != nil {
		return nil, err
	}
	var filled []string
	if w.fills() {
		if filled, err = fill(ctx, c, cl, k, stderr); err != nil {
			return filled, err
		}
		c.Origin = w.getenv("LOCAL_REGISTRY_HOST") // of the writer region
	}
	evidence, err := Run(ctx, c, cl, k, stderr)
	return append(filled, evidence...), err
}

// fills tells whether this region's registry is filled from the writer region's.
func (w wiring) fills() bool { return w.getenv(fillKey) == "true" }

// closure is the closure of this Sovereign's variables; done removes what it
// keeps on disk. In a region whose registry is filled from the writer region's
// it asks the cluster for the address of the region's own.
func (w wiring) closure(ctx context.Context, log io.Writer) (cl registryClosure, done func(), err error) {
	dir, err := os.MkdirTemp("", "release-sync-")
	if err != nil {
		return cl, nil, err
	}
	done = func() { _ = os.RemoveAll(dir) }
	flags, err := registryFlags(w.getenv, w.auth, w.chainFile, dir)
	if err != nil {
		done()
		return cl, nil, err
	}
	if w.fills() {
		if flags.origin != nil {
			done()
			return cl, nil, fmt.Errorf("%s is true beside an ORIGIN_REGISTRY_HOST: the registry of a region is filled from one source", fillKey)
		}
		k, err := w.cluster()
		if err != nil {
			done()
			return cl, nil, err
		}
		gateway, err := k.Gateway(ctx)
		if err != nil {
			done()
			return cl, nil, err
		}
		flags = fillFlags(flags, w.getenv("LOCAL_REGISTRY_HOST"), w.getenv("REGISTRY_PATH_RELEASE"), w.auth, w.writerAuth, gateway)
	}
	return registryClosure{flags: flags, log: log, read: w.read, copy: w.copy, tags: w.tags}, done, nil
}

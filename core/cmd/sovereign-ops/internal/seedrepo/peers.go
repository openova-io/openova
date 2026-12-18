package seedrepo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// Peer is one follower region that the writer region reads through a
// kubeconfig of the Secret catalyst/cutover-secondary-kubeconfigs, the same
// Secret and mount (/secondary-kubeconfigs) that the last cutover step,
// egress-block-test, reads each peer region through. Key is the file name
// without .yaml, the region key the Secret names the kubeconfig by. Err is set
// when the kubeconfig could not be loaded.
type Peer struct {
	Key     string
	Cluster Cluster
	Err     error
}

// SeedRegions seeds the root of the writer region and of every follower
// region, from the writer region. The writer's content comes from its own
// cluster (local); each follower's content comes from the follower's own
// cluster, read through its Peer: the ConfigMap flux-system/sovereign-variables
// (its key SOVEREIGN_REGION_CANONICAL_LABEL names the region folder, its key
// SOVEREIGN_FQDN must be the writer's), the OCIRepository flux-system/catalog
// and the Kustomizations of RootKustomizations, with the verb get only.
//
// When every expected region (the writer and followers) is seeded already, it
// reads no peer at all: an unreachable follower never fails a later run. When
// one is not, every region's root is read first, and a peer that cannot be
// read (its ConfigMap, its catalogue or a Kustomization), or a follower that
// no peer names, fails the run before anything is committed: a seed never
// leaves a region out. The roots not seeded yet are then written in ONE
// commit, so a seed is whole or absent. A peer that names a region not listed
// in followers is seeded too.
func SeedRegions(ctx context.Context, local Cluster, peers []Peer, newWriter func(fqdn string) (gitwrite.Writer, error),
	writer string, followers []string, repo gitwrite.Repo) ([]string, error) {
	fqdn, _, err := variables(ctx, local, "the writer region "+writer)
	if err != nil {
		return nil, err
	}
	expected := append([]string{writer}, followers...)
	seeded, err := allSeeded(ctx, newWriter, fqdn, expected, repo)
	if err != nil {
		return nil, err
	}
	if seeded != nil {
		return seeded, nil
	}
	byLabel := map[string]Cluster{}
	for _, p := range sortedPeers(peers) {
		if p.Err != nil {
			return nil, fmt.Errorf("region %s: its kubeconfig cannot be loaded: %w; nothing is committed", p.Key, p.Err)
		}
		pfqdn, label, err := variables(ctx, p.Cluster, "region "+p.Key)
		if err != nil {
			return nil, err
		}
		switch {
		case label == "":
			return nil, fmt.Errorf("region %s: ConfigMap flux-system/sovereign-variables has no value SOVEREIGN_REGION_CANONICAL_LABEL; nothing is committed", p.Key)
		case pfqdn != fqdn:
			return nil, fmt.Errorf("region %s: it belongs to %s, not to %s; nothing is committed", p.Key, pfqdn, fqdn)
		case byLabel[label] != nil:
			return nil, fmt.Errorf("region %s: two peer kubeconfigs name the region %s; nothing is committed", p.Key, label)
		case label != writer:
			byLabel[label] = p.Cluster
		}
	}
	for _, f := range followers {
		if byLabel[f] == nil {
			return nil, fmt.Errorf("the follower region %s cannot be read: no kubeconfig of the Secret catalyst/cutover-secondary-kubeconfigs names it; nothing is committed", f)
		}
	}
	changeID := gitwrite.NewChangeID()
	own, err := readRoot(ctx, local, newWriter, writer, repo, changeID)
	if err != nil {
		return nil, fmt.Errorf("region %s: %w", writer, err)
	}
	roots := []seedRoot{own}
	labels := make([]string, 0, len(byLabel))
	for l := range byLabel {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	for _, l := range labels {
		r, err := readRoot(ctx, byLabel[l], newWriter, l, repo, changeID)
		if err != nil {
			return nil, fmt.Errorf("region %s: %w", l, err)
		}
		roots = append(roots, r)
	}
	return commitRoots(ctx, roots, repo, changeID)
}

// variables reads the ConfigMap flux-system/sovereign-variables of a cluster
// and returns its values SOVEREIGN_FQDN and SOVEREIGN_REGION_CANONICAL_LABEL.
// who names the region in the error.
func variables(ctx context.Context, c Cluster, who string) (fqdn, label string, err error) {
	vars, err := c.Get(ctx, "v1", "ConfigMap", "flux-system", "sovereign-variables")
	if err != nil {
		return "", "", fmt.Errorf("%s: read ConfigMap flux-system/sovereign-variables: %w; nothing is committed", who, err)
	}
	data, _ := vars["data"].(map[string]interface{})
	fqdn, _ = data["SOVEREIGN_FQDN"].(string)
	label, _ = data["SOVEREIGN_REGION_CANONICAL_LABEL"].(string)
	if fqdn == "" {
		return "", "", fmt.Errorf("%s: ConfigMap flux-system/sovereign-variables does not exist or has no value SOVEREIGN_FQDN; nothing is committed", who)
	}
	return fqdn, label, nil
}

// allSeeded returns one line of evidence per region when the root of every
// region exists in Git, and nil when one does not.
func allSeeded(ctx context.Context, newWriter func(fqdn string) (gitwrite.Writer, error), fqdn string, regions []string, repo gitwrite.Repo) ([]string, error) {
	w, err := newWriter(fqdn)
	if err != nil {
		return nil, err
	}
	var evidence []string
	for _, region := range regions {
		scope := gitwrite.RegionPlatform(fqdn, []string{"root"}, []string{region})
		if len(scope.Prefixes) != 1 {
			return nil, fmt.Errorf("%q and %q do not name one region folder", fqdn, region)
		}
		file := scope.Prefixes[0] + "kustomization.yaml"
		_, sha, err := w.Read(ctx, scope, repo, file)
		switch {
		case errors.Is(err, gitwrite.ErrNotFound):
			return nil, nil
		case err != nil:
			return nil, gitError("read "+file, err)
		}
		evidence = append(evidence, "seeded already: "+file+" is blob "+sha)
	}
	return evidence, nil
}

// sortedPeers returns the peers ordered by key, so the first error is always
// the same one.
func sortedPeers(peers []Peer) []Peer {
	out := append([]Peer(nil), peers...)
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// LoadPeers returns one Peer per file <key>.yaml of dir, the mount of the
// Secret catalyst/cutover-secondary-kubeconfigs. The Secret is optional: a
// single-region Sovereign has none, so a dir that does not exist gives no
// peer. A file that is not a usable kubeconfig gives a Peer with Err set.
func LoadPeers(dir string) ([]Peer, error) {
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var peers []Peer
	for _, e := range entries {
		key, ok := strings.CutSuffix(e.Name(), ".yaml")
		// A Secret volume also holds ..data and the timestamped folder.
		if !ok || key == "" || strings.HasPrefix(key, ".") {
			continue
		}
		p := Peer{Key: key}
		if c, err := fromKubeconfig(filepath.Join(dir, e.Name())); err != nil {
			p.Err = err
		} else {
			p.Cluster = c
		}
		peers = append(peers, p)
	}
	return peers, nil
}

// splitList returns the non-empty items of a comma-separated list.
func splitList(s string) []string {
	var out []string
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

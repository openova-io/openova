// Package command is the subcommand roll-storage-nodes: the flags, the API of
// each region and the records of the cutover's status, around package
// storageroll. It is a package of its own because it reads the records of
// package pivot, and pivot can then use storageroll itself.
package command

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/storageroll"
	"github.com/openova-io/openova/core/controllers/pkg/regions"
)

const usage = "usage: roll-storage-nodes [--status-configmap <name>] [--bootstrap-credentials-secret <namespace>/<name>] [--kubeconfig-dir <dir>] [--pod <name>] [--empty-limit <d>] [--replace-limit <d>] [--lock-ttl <d>] [--interval <d>]"

var objectName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

// Main moves the node Pods of the pack's disk driver, in every region the
// Sovereign lists on the own region's cloud, to the key the bootstrap Secret
// holds. In a peer region it acts with that region's kubeconfig. Exit code 0:
// every node runs on it, or the pack's driver takes a changed key by itself.
// 75: run it again, from a new Pod. 1: a node cannot be emptied, and the
// evidence names it, or a listed region cannot be reached at all.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	fs := flag.NewFlagSet("roll-storage-nodes", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	host, _ := os.Hostname()
	status := fs.String("status-configmap", "self-sovereign-cutover-status", "")
	secret := fs.String("bootstrap-credentials-secret", "flux-system/cloud-credentials", "")
	dir := fs.String("kubeconfig-dir", "/secondary-kubeconfigs", "")
	pod := fs.String("pod", host, "")
	o := storageroll.Options{Clock: wallClock{}, Log: stderr}
	fs.DurationVar(&o.EmptyLimit, "empty-limit", storageroll.DefaultEmptyLimit, "")
	fs.DurationVar(&o.ReplaceLimit, "replace-limit", storageroll.DefaultReplaceLimit, "")
	fs.DurationVar(&o.LockTTL, "lock-ttl", storageroll.DefaultLockTTL, "")
	fs.DurationVar(&o.Interval, "interval", storageroll.DefaultInterval, "")
	err := fs.Parse(args)
	ns, name, _ := strings.Cut(*secret, "/")
	if err != nil || fs.NArg() != 0 || !objectName.MatchString(ns) || !objectName.MatchString(name) || !objectName.MatchString(*pod) || !objectName.MatchString(*status) {
		return nil, errors.New(usage)
	}
	o.SecretNamespace, o.SecretName = ns, name

	own, podNS, err := inCluster()
	if err != nil {
		return nil, err
	}
	sov, all, err := peers(ctx, own, *dir)
	if err != nil {
		return sov.said, err
	}
	// The own region last: the run ends at the node it is on.
	all = append(all, storageroll.Region{Name: sov.self, API: own, PodNamespace: podNS, PodName: *pod})

	cm, err := own.configMap(ctx, podNS, *status)
	if err != nil {
		return nil, err
	}
	if o.Readers, err = pivot.BringUpReaders(cm); err != nil {
		return nil, err
	}
	if len(o.Readers) > 0 {
		if o.Keys, err = pivot.BootstrapSecretKeys(cm); err != nil {
			return nil, err
		}
	}
	unique := make([]byte, 4)
	if _, err := rand.Read(unique); err != nil {
		return nil, err
	}
	o.Run = storageroll.RunID(*pod, hex.EncodeToString(unique))
	said, err := storageroll.Roll(ctx, all, o)
	return append(sov.said, said...), err
}

// sovereign is the regions of the Sovereign as its kit variables name them.
type sovereign struct {
	self  string
	all   []string // every region but the own one
	peers []string // of the own region's provider: they run on the same key
	said  []string // a region left out, with the reason
}

// readSovereign reads the regions from the data of the ConfigMap
// flux-system/sovereign-variables. The mounted kubeconfigs are no such list:
// their Secret is optional, and a region without one would be left out in
// silence and keep the old key. A region of another provider keeps its own
// provider's key, as the write of the key leaves it out too.
func readSovereign(vars map[string]string) (sovereign, error) {
	const where = "the ConfigMap flux-system/sovereign-variables"
	s := sovereign{self: strings.TrimSpace(vars["SOVEREIGN_REGION_CANONICAL_LABEL"])}
	if !objectName.MatchString(s.self) {
		return s, errors.New(where + " names no SOVEREIGN_REGION_CANONICAL_LABEL: which region this is, is not known")
	}
	raw := vars["SOVEREIGN_REGIONS_JSON"]
	reg, err := regions.Parse(raw)
	if err != nil {
		return s, fmt.Errorf("%s: SOVEREIGN_REGIONS_JSON: %w", where, err)
	}
	if reg.Len() == 0 {
		return s, nil
	}
	if !reg.Contains(s.self) {
		return s, fmt.Errorf("%s: the own region %s is not in SOVEREIGN_REGIONS_JSON", where, s.self)
	}
	providers, err := pivot.RegionProviders(raw)
	if err != nil {
		return s, fmt.Errorf("%s: SOVEREIGN_REGIONS_JSON: %w", where, err)
	}
	own := strings.TrimSpace(vars["PROVIDER"])
	s.all = regions.Peers(s.self, reg.IDs())
	for _, id := range s.all {
		switch p := providers[id]; {
		case !objectName.MatchString(id):
			return s, fmt.Errorf("%s: the region %q is not the name of a region", where, id)
		case p == "" || own == "":
			return s, fmt.Errorf("%s names no provider of region %s or of the own one: whether it runs on this key is not known", where, id)
		case p != own:
			s.said = append(s.said, fmt.Sprintf("region %s: of the provider %s, whose key is another one; nothing to roll", id, p))
		default:
			s.peers = append(s.peers, id)
		}
	}
	return s, nil
}

// peers reads the Sovereign's regions from own, the API of the region the run
// is in, and opens those the run has to roll besides it.
func peers(ctx context.Context, own *apiServer, dir string) (sovereign, []storageroll.Region, error) {
	vars, err := own.configMap(ctx, "flux-system", "sovereign-variables")
	if err != nil {
		return sovereign{}, nil, err
	}
	s, err := readSovereign(vars)
	if err != nil {
		return s, nil, err
	}
	out, err := reach(dir, s)
	return s, out, err
}

// reach opens each peer region with its kubeconfig, <region>.yaml in dir. One
// without a kubeconfig is an error: its nodes would keep the old key. So is a
// kubeconfig of a region the list does not name: the list is then not whole.
func reach(dir string, s sovereign) ([]storageroll.Region, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if id := strings.TrimSuffix(filepath.Base(f), ".yaml"); id != s.self && !slices.Contains(s.all, id) {
			return nil, fmt.Errorf("%s holds a kubeconfig of region %s, which the Sovereign's list of regions does not name", dir, id)
		}
	}
	var out []storageroll.Region
	for _, id := range s.peers {
		b, err := os.ReadFile(filepath.Join(dir, id+".yaml")) // #nosec G304 -- a key of the mounted kubeconfig Secret, named by a checked region
		if err != nil {
			return nil, fmt.Errorf("the kubeconfig of region %s cannot be read, its nodes would keep the old key: %w", id, err)
		}
		a, err := fromKubeconfig(b)
		if err != nil {
			return nil, fmt.Errorf("region %s: %w", id, err)
		}
		out = append(out, storageroll.Region{Name: id, API: a})
	}
	return out, nil
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

func (wallClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

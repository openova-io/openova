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
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/storageroll"
)

const usage = "usage: roll-storage-nodes [--status-configmap <name>] [--bootstrap-credentials-secret <namespace>/<name>] [--kubeconfig-dir <dir>] [--pod <name>] [--empty-limit <d>] [--replace-limit <d>] [--lock-ttl <d>] [--interval <d>]"

var objectName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

// Main moves the node Pods of the pack's disk driver, in every region, to the
// cloud key the bootstrap Secret holds. Exit code 0: every node runs on it, or
// the pack's driver takes a changed key by itself. 75: run it again, from a new
// Pod. 1: a node cannot be emptied; the evidence names it.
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
	regions, err := peers(*dir)
	if err != nil {
		return nil, err
	}
	// The own region last: the run ends at the node it is on.
	regions = append(regions, storageroll.Region{Name: "own", API: own, PodNamespace: podNS, PodName: *pod})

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
	return storageroll.Roll(ctx, regions, o)
}

// peers are the peer regions, one kubeconfig <region>.yaml each in dir; a
// Sovereign of one region has none.
func peers(dir string) ([]storageroll.Region, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	var out []storageroll.Region
	for _, f := range files {
		id := strings.TrimSuffix(filepath.Base(f), ".yaml")
		if !objectName.MatchString(id) {
			return nil, fmt.Errorf("the kubeconfig file %s is not named by a region", f)
		}
		b, err := os.ReadFile(f) // #nosec G304 -- a key of the mounted kubeconfig Secret
		if err != nil {
			return nil, fmt.Errorf("the kubeconfig of region %s cannot be read: %w", id, err)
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

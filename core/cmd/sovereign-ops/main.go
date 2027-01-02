// Command sovereign-ops runs one life-cycle action of a Sovereign, as a
// Kubernetes Job or CronJob: sovereign-ops <subcommand> [flags]. Every
// subcommand is idempotent and ends with the result line and exit code of
// package internal/ops. Logs go to standard error.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/admissiongate"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bundle"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/capools"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/closure"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudopening"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/egressways"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/etcdsnapshotkey"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/fileplace"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/firstboot"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/flip"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/fluxfirst"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/imagehosts"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/listenerca"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/nodehosts"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/nodepackages"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/noderegistries"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/nodesshtrust"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/oldtestpods"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/proof"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/registryretention"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/release"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/releasebuild"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/releaselogin"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/releaseowners"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/releasesync"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/restore"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/secretlessapi"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/seedrepo"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/sovereignobject"
	storageroll "github.com/openova-io/openova/core/cmd/sovereign-ops/internal/storageroll/command"
)

// subcommands is the dispatcher's table. A subcommand is one entry here and
// one package under internal/; release-refs is the kit reader of
// release-build alone and release-chart is release-build over one chart of
// the tree, so both live in that package, and bundle-make and
// bundle-load are the two ends of one offline bundle. decommission, and
// decommission-check, which destroys nothing, share the scratch OpenBao of
// restore-drill and run on the owner's machine, never in a Pod.
// api-without-secrets is no action: it serves beside another program until its
// Pod ends.
var subcommands = map[string]func(ctx context.Context, args []string, stderr io.Writer) ([]string, error){
	"agent-snapshot-key":  capools.AgentSnapshotKeyMain,
	"api-admission-gate":  admissiongate.Main,
	"api-without-secrets": secretlessapi.Main,
	"bundle-load":         bundle.LoadMain,
	"bundle-make":         bundle.MakeMain,
	"actor-pools":         capools.ActorPoolsMain,
	"ca-pools":            capools.Main,
	"postgres-client-ca":  capools.PostgresClientCAMain,
	"capability-images":   releasesync.CapabilityImagesMain,
	"closure-copy":        closure.Main,
	"cloud-opening":       cloudopening.Main,
	"decommission":        restore.DecommissionMain,
	"decommission-check":  restore.CheckMain,
	"egress-ways":         egressways.Main,
	"etcd-snapshot-key":   etcdsnapshotkey.Main,
	"file-place":          fileplace.Main,
	"firstboot":           firstboot.Main,
	"flux-first":          fluxfirst.Main,
	"image-hosts":         imagehosts.Main,
	"independence-begin":  proof.BeginMain,
	"independence-proof":  proof.Main,
	"listener-ca":         listenerca.Main,
	"measure-cloud-key":   pivot.MeasureMain,
	"node-packages":       nodepackages.Main,
	"node-registries":     noderegistries.Main,
	"node-registry-pin":   nodehosts.Main,
	"node-ssh-trust":      nodesshtrust.Main,
	"old-test-pods":       oldtestpods.Main,
	"origin-login-drop":   proof.DropMain,
	"ownership-pivot":     pivot.Main,
	"pack-push":           closure.PackMain,
	"parent-release":      release.Main,
	"registry-retention":  registryretention.Main,
	"release-build":       releasebuild.Main,
	"release-chart":       releasebuild.ChartCheck,
	"release-login":       releaselogin.Main,
	"release-owners":      releaseowners.Main,
	"release-refs":        releasebuild.KitRefs,
	"release-sync":        releasesync.Main,
	"restore-drill":       restore.Main,
	"roll-storage-nodes":  storageroll.Main,
	"rotate-credential":   pivot.RotateMain,
	"seed-repo":           seedrepo.Main,
	"sovereign-object":    sovereignobject.Main,
	"upstream-flip":       flip.Main,
	"watch-clouds":        pivot.WatchMain,
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, "/dev/termination-log")
	stop()
	os.Exit(code)
}

// run dispatches args to a subcommand and returns the exit code. A missing
// or unknown subcommand fails with exit code 1.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, termLog string) int {
	var names []string
	for n := range subcommands {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(args) == 0 {
		return ops.Finish(stdout, termLog, "", nil, fmt.Errorf("usage: sovereign-ops <subcommand> [flags]; subcommands: [%s]", strings.Join(names, " ")))
	}
	cmd, ok := subcommands[args[0]]
	if !ok {
		return ops.Finish(stdout, termLog, args[0], nil, fmt.Errorf("unknown subcommand %q; subcommands: [%s]", args[0], strings.Join(names, " ")))
	}
	evidence, err := cmd(ctx, args[1:], stderr)
	return ops.Finish(stdout, termLog, args[0], evidence, err)
}

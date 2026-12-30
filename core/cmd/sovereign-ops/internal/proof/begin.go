package proof

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// The records of the step the proof owns besides the four probes. Every one is
// stamped "<run>:<value>" by the attempt that wrote it.
const (
	// RunRecord names the run id of the step's latest attempt.
	RunRecord = "proof.run"
	// FreshRecord is the pull of a fresh image under the hold.
	FreshRecord = "step.egress-block-test.freshPull"
	// ResultRecord is "success" once the origin login was dropped, the last
	// command of an attempt that passed.
	ResultRecord = "step.egress-block-test.proofResult"
	// LeftRecord names what a clean-up of the probes could not remove.
	LeftRecord = "step.egress-block-test.leftBehind"
	// HoldRecord names the regions in which the hold could not be removed.
	HoldRecord = "step.egress-block-test.holdLeft"
	// NoProofRecord says why an attempt that ended well is no proof.
	NoProofRecord = "step.egress-block-test.notAProof"
)

// owned reports a record the proof owns on the status ConfigMap.
func owned(k string) bool {
	if strings.HasPrefix(k, "proof.") || k == FreshRecord || k == ResultRecord || k == LeftRecord || k == HoldRecord || k == NoProofRecord {
		return true
	}
	if !strings.HasPrefix(k, "step.egress-block-test.region.") {
		return false
	}
	for _, s := range []string{".holdStart", ".holdSeconds", ".policyReadBack", ".stayedOpen", ".notProven", ".hostNetwork"} {
		if strings.HasSuffix(k, s) {
			return true
		}
	}
	return false
}

const beginUsage = "usage: independence-begin --run <id> [--status-namespace <ns>] [--status-configmap <name>]"

// BeginMain is the subcommand independence-begin, the first command of an
// attempt of the step: in one patch it removes every record the proof owns,
// whichever attempt wrote it, and names the attempt's run id.
func BeginMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	var c Config
	fs := flag.NewFlagSet("independence-begin", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.Run, "run", "", "")
	fs.StringVar(&c.StatusNamespace, "status-namespace", os.Getenv("CUTOVER_NAMESPACE"), "")
	fs.StringVar(&c.StatusName, "status-configmap", os.Getenv("STATUS_CONFIGMAP"), "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || !runRE.MatchString(c.Run) || c.StatusNamespace == "" || c.StatusName == "" {
		return nil, errors.New(beginUsage)
	}
	return (&Prober{Cfg: c, Kubectl: ExecKubectl}).Begin(ctx)
}

// Begin removes every owned record and writes RunRecord.
func (p *Prober) Begin(ctx context.Context) ([]string, error) {
	st, err := p.configMap(ctx, "", p.Cfg.StatusNamespace, p.Cfg.StatusName)
	if err == nil && st == nil {
		err = errors.New("it does not exist")
	}
	if err != nil {
		return nil, fmt.Errorf("read the status ConfigMap %s/%s: %w", p.Cfg.StatusNamespace, p.Cfg.StatusName, err)
	}
	data := map[string]any{}
	var cleared []string
	for k := range st {
		if owned(k) {
			data[k] = nil
			cleared = append(cleared, k)
		}
	}
	sort.Strings(cleared)
	data[RunRecord] = p.Cfg.Run
	if err := p.record(ctx, data); err != nil {
		return nil, err
	}
	return []string{fmt.Sprintf("run %s begins: %d records of earlier attempts removed", p.Cfg.Run, len(cleared))}, nil
}

const dropUsage = "usage: origin-login-drop --run <id> --variables-name <configmap> [--variables-namespace <ns>] [--pull-secret-namespace <ns>] [--secondary-kubeconfigs <dir>] [--status-namespace <ns>] [--status-configmap <name>]"

// DropMain is the subcommand origin-login-drop, the last command of an
// attempt whose probes passed: it removes the origin login from the pull
// Secret of every region (Drop) and then records the attempt's success.
func DropMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	var c Config
	fs := flag.NewFlagSet("origin-login-drop", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.Run, "run", "", "")
	fs.StringVar(&c.VarsNamespace, "variables-namespace", "flux-system", "")
	fs.StringVar(&c.VarsName, "variables-name", "", "")
	fs.StringVar(&c.PullSecretNS, "pull-secret-namespace", "flux-system", "")
	fs.StringVar(&c.SecondaryDir, "secondary-kubeconfigs", "/secondary-kubeconfigs", "")
	fs.StringVar(&c.StatusNamespace, "status-namespace", os.Getenv("CUTOVER_NAMESPACE"), "")
	fs.StringVar(&c.StatusName, "status-configmap", os.Getenv("STATUS_CONFIGMAP"), "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || !runRE.MatchString(c.Run) || c.VarsName == "" || c.StatusNamespace == "" || c.StatusName == "" {
		return nil, errors.New(dropUsage)
	}
	return (&Prober{Cfg: c, Kubectl: ExecKubectl}).DropLogin(ctx)
}

// DropLogin drops the origin login of every region and, only when that
// succeeded, records ResultRecord success for the attempt.
func (p *Prober) DropLogin(ctx context.Context) ([]string, error) {
	evidence, err := Drop(ctx, p.Kubectl, p.Cfg.VarsNamespace, p.Cfg.VarsName, p.Cfg.PullSecretNS, Regions(p.Cfg.SecondaryDir))
	if err != nil {
		return evidence, err
	}
	if err := p.record(ctx, map[string]any{ResultRecord: p.stamp("success")}); err != nil {
		return evidence, err
	}
	return append(evidence, "run "+p.Cfg.Run+": "+ResultRecord+"=success"), nil
}

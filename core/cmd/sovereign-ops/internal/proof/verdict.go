package proof

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
)

// The bootstrap variables of a region that name it: SOVEREIGN_REGION_KEY of
// ConfigMap flux-system/sovereign-variables, else the substitute of the same
// name of Kustomization flux-system/bootstrap-kit. This is the acceptance
// suite's order (check SOV-G02 reads the verdict under that key).
const (
	regionKeyNamespace = "flux-system"
	regionKeyConfigMap = "sovereign-variables"
	regionKeyKit       = "kustomizations.kustomize.toolkit.fluxcd.io"
	regionKeyKitName   = "bootstrap-kit"
	regionKeyName      = "SOVEREIGN_REGION_KEY"
)

// verdictTime is the layout of a verdict's finishedAt, as date -u
// +%Y-%m-%dT%H:%M:%SZ prints it.
const verdictTime = "2006-01-02T15:04:05Z"

// Verdict writes the result of the hold of every region a second time, under
// the region's SOVEREIGN_REGION_KEY: step.egress-block-test.region.<key>.result
// and .finishedAt (SOV-610). The step writes the line under the kubeconfig name
// of each secondary itself (#5359), after the hold is removed, and then runs
// this phase. A secondary failed when its name is a whole line of failedFile;
// the region the step runs in, "primary", failed when ownFile is not empty (its
// HelmReleases, Kustomizations or Workspaces regressed in the window). A file
// that is absent holds no failure. Each region's key is read from that
// region's own apiserver; a region without the key is named and gets no line.
// A write that fails is named and the next region is still written: the phase
// never fails the step, as the lines of the step did not.
func (p *Prober) Verdict(ctx context.Context, regions []Region, failedFile, ownFile string) []string {
	var evidence []string
	failed, ferr := failedLines(failedFile)
	if ferr != nil {
		evidence = append(evidence, "WARNING: "+failedFile+" cannot be read, so no secondary reads failed: "+ferr.Error())
	}
	own, oerr := os.Stat(ownFile)
	if oerr != nil && !errors.Is(oerr, fs.ErrNotExist) {
		evidence = append(evidence, "WARNING: "+ownFile+" cannot be read, so region primary reads success: "+oerr.Error())
	}
	var primary *Region
	for i := range regions {
		if regions[i].Kubeconfig == "" { // the region the step runs in; a secondary kubeconfig named primary.yaml stays a secondary
			primary = &regions[i]
			continue
		}
		result := "success"
		if failed[regions[i].Name] {
			result = "failed"
		}
		evidence = append(evidence, p.verdictUnderKey(ctx, regions[i], result))
	}
	if primary != nil {
		result := "success"
		if oerr == nil && own.Size() > 0 {
			result = "failed"
		}
		evidence = append(evidence, p.verdictUnderKey(ctx, *primary, result))
	}
	return evidence
}

// verdictUnderKey records the result of one region under its key and says
// what it did.
func (p *Prober) verdictUnderKey(ctx context.Context, r Region, result string) string {
	key := p.regionKey(ctx, r.Kubeconfig)
	if key == "" {
		return "region " + r.Name + ": no " + regionKeyName + " in " + regionKeyNamespace + "/" + regionKeyConfigMap +
			" or " + regionKeyNamespace + "/" + regionKeyKitName + "; " + holdKey("<"+regionKeyName+">") + "result not written"
	}
	data := map[string]any{holdKey(key) + "result": result, holdKey(key) + "finishedAt": p.now().UTC().Format(verdictTime)}
	if err := p.record(ctx, data); err != nil {
		return "WARNING: region " + r.Name + ": " + holdKey(key) + "result=" + result + " not written: " + err.Error()
	}
	return "region " + r.Name + ": " + holdKey(key) + "result=" + result
}

// regionKey reads SOVEREIGN_REGION_KEY from the region's own apiserver: from
// ConfigMap flux-system/sovereign-variables when that read succeeds (its value
// is then taken, empty or not), else from Kustomization
// flux-system/bootstrap-kit. "" when neither names it.
func (p *Prober) regionKey(ctx context.Context, kubeconfig string) string {
	out, err := p.Kubectl(ctx, kubeconfig, nil, "-n", regionKeyNamespace, "get", "configmap", regionKeyConfigMap,
		"-o", "jsonpath={.data."+regionKeyName+"}")
	if err != nil {
		if out, err = p.Kubectl(ctx, kubeconfig, nil, "-n", regionKeyNamespace, "get", regionKeyKit, regionKeyKitName,
			"-o", "jsonpath={.spec.postBuild.substitute."+regionKeyName+"}"); err != nil {
			return ""
		}
	}
	return strings.TrimRight(string(out), "\n")
}

// failedLines returns the whole lines of the file: the secondaries whose hold
// failed. An absent file holds none.
func failedLines(name string) (map[string]bool, error) {
	b, err := os.ReadFile(name) // #nosec G304 -- the step's own record file
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return map[string]bool{}, err
	}
	out := map[string]bool{}
	s := bufio.NewScanner(bytes.NewReader(b))
	for s.Scan() {
		out[s.Text()] = true
	}
	return out, s.Err()
}

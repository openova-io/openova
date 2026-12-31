package egressways

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/proof"
)

// recorder writes what the step reports to its log and, stamped with the run,
// to its status ConfigMap in the region the step runs in.
type recorder struct {
	kubectl              proof.Kubectl
	namespace, name, run string
	log                  io.Writer
}

// record says value and writes it under key. A write that fails is a warning
// in the log and never fails the step, as with every other line of its status.
func (r recorder) record(ctx context.Context, words, key, value string) {
	_, _ = fmt.Fprintf(r.log, "[egress-block-test] %s: %s\n", words, value)
	patch, _ := json.Marshal(map[string]any{"data": map[string]string{key: r.run + ":" + value}})
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	if _, err := r.kubectl(ctx, "", nil, "-n", r.namespace, "patch", "configmap", r.name, "--type=merge", "-p", string(patch)); err != nil {
		_, _ = fmt.Fprintf(r.log, "[egress-block-test] WARNING: could not write %s to %s/%s: %v\n", key, r.namespace, r.name, err)
	}
}

// linesOf returns the lines of one of the step's record files that are not
// empty. An absent file holds none.
func linesOf(work, name string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(work, name)) //nolint:gosec // G304: the step's own record file
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return slices.DeleteFunc(strings.Split(string(b), "\n"), func(l string) bool { return strings.TrimSpace(l) == "" }), nil
}

// notJudged is the whole list of what this run did not judge in a region: what
// its hold does not prove (the second evidence of close, which the step keeps in
// not_proven_<region>.txt) and what the step's own records say about the run.
func notJudged(work, region string, frontDoor bool) (string, error) {
	out, err := linesOf(work, "not_proven_"+region+".txt")
	if err != nil {
		return "", err
	}
	if len(out) == 0 {
		return "", errors.New("the step kept no list of what the hold does not prove")
	}
	out = append(out, "a fresh pull by a workload that the step did not roll before the hold (its log names each)")
	suffix := ""
	if region != "primary" {
		suffix = "_" + region
		out = append(out, "the front door as this region reaches it (it is asked from the first region alone)")
	} else if !frontDoor {
		out = append(out, "the front door (no host of it is named, or it did not answer clean before the hold)")
	}
	workspaces, err := linesOf(work, "ws_not_measured.txt")
	if err != nil {
		return "", err
	}
	for _, l := range workspaces {
		if rest, ok := strings.CutPrefix(l, region+" ("); ok {
			out = append(out, "cloud Workspaces: "+strings.TrimSuffix(rest, ")"))
		}
	}
	var notReady []string
	for _, kind := range []string{"hr", "ks"} {
		baseline, err := linesOf(work, "baseline_"+kind+suffix+".txt")
		if err != nil {
			return "", err
		}
		for _, l := range baseline {
			if name, ok := strings.CutSuffix(l, "=False"); ok {
				notReady = append(notReady, name)
			}
		}
	}
	if len(notReady) > 0 {
		slices.Sort(notReady)
		out = append(out, "what was not Ready before the window: "+strings.Join(slices.Compact(notReady), " "))
	}
	return strings.Join(out, "; "), nil
}

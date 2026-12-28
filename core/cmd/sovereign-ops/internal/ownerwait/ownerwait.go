// Package ownerwait ends the waits that an earlier release left in the
// cutover's status ConfigMap. That release let a cutover step stop for an act
// of the Sovereign's owner and wrote what it waited for. No step waits for a
// person any more, and this package has no way to say that one does: a run
// only removes a wait it finds, so that a cutover that stands waiting goes on
// at its next run.
package ownerwait

import (
	"context"
	"fmt"
	"time"
)

// The keys of the status ConfigMap. The engine (catalyst-api, package
// cutoverreconcile) and the console still read them under the same names.
const (
	// KeyWait held the wait as a JSON object.
	KeyWait = "ownerWait"
	// KeyStep named the step whose run ended waiting.
	KeyStep = "ownerWaitStep"
	// KeyRequest held, as a JSON object, which key the owner was asked for.
	KeyRequest = "ownerKeyRequest"
	// KeyBootstrapDeadAt is when the cloud first refused the bootstrap key.
	KeyBootstrapDeadAt = "ownerBootstrapKeyDeadAt"
)

// TimeLayout is the layout of every time under these keys.
const TimeLayout = "2006-01-02T15:04:05Z"

// Patch removes what an earlier release's wait left in the status ConfigMap.
// It is nil when status holds nothing of it.
func Patch(status map[string]string) map[string]string {
	var out map[string]string
	for _, k := range []string{KeyWait, KeyStep, KeyRequest} {
		if status[k] == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[k] = ""
	}
	return out
}

// The tries of one write of a patch, and the pause between two.
const (
	recordTries = 3
	recordPause = 300 * time.Millisecond
)

// Record writes the patch and returns what the run ends with. A patch that
// cannot be written is said: with the run's error, whose kind stays, or as a
// line of the evidence of a run that passed. The console goes on asking the
// owner while the wait stands there, so the write is tried more than once.
func Record(ctx context.Context, evidence []string, err error, patch map[string]string, clean func(string) string,
	write func(map[string]string) error,
) ([]string, error) {
	if patch == nil {
		return evidence, err
	}
	failed := write(patch)
	for i := 1; i < recordTries && failed != nil && ctx.Err() == nil; i++ {
		select {
		case <-ctx.Done():
		case <-time.After(recordPause):
			failed = write(patch)
		}
	}
	switch {
	case failed == nil:
		return evidence, err
	case err != nil:
		return evidence, fmt.Errorf("%w; the cutover status still shows an ended wait for the owner: %s", err, clean(failed.Error()))
	default:
		return append(evidence, "the cutover status still shows an ended wait for the owner: "+clean(failed.Error())), nil
	}
}

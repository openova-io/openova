// Package ownerwait ends the waits that an earlier release left in the
// cutover's status ConfigMap. That release let a cutover step stop for an act
// of the Sovereign's owner and wrote what it waited for. No step waits for a
// person any more, and this package has no way to say that one does: a run
// removes a wait it finds, so that a cutover that stands waiting goes on at its
// next run. What a run can still say is that the cloud refuses every key the
// Sovereign holds (KeyRefused): the step has failed, and the request it leaves
// opens the route that takes another key.
package ownerwait

import (
	"context"
	"encoding/json"
	"errors"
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
	// KeyRequest is, as a JSON object, the cloud and the fields of the key the
	// route takes. It stands from the refusal of the last key the Sovereign
	// holds until a run ends well, and while it stands the engine runs
	// ownership-pivot again before any step after it.
	KeyRequest = "ownerKeyRequest"
	// KeyBootstrapDeadAt is when the cloud first refused the bootstrap key.
	KeyBootstrapDeadAt = "ownerBootstrapKeyDeadAt"
)

// TimeLayout is the layout of every time under these keys.
const TimeLayout = "2006-01-02T15:04:05Z"

// KeyRefused is the error Err of a run whose step failed because the cloud
// refuses the key the Sovereign works with and the run has no other to take.
type KeyRefused struct {
	Provider string
	Fields   []string // the credential fields of a key of the pack
	Err      error
}

func (e *KeyRefused) Error() string { return e.Err.Error() }

func (e *KeyRefused) Unwrap() error { return e.Err }

// Patch is what a run that ended with err writes: it removes the wait an
// earlier release left, opens the request for a key when err is a KeyRefused,
// and closes it when the run ended well. A run that failed for another reason
// leaves the request as it is. It is nil when status says all that already.
func Patch(status map[string]string, err error) map[string]string {
	request := status[KeyRequest]
	var refused *KeyRefused
	switch {
	case err == nil:
		request = ""
	case errors.As(err, &refused):
		if raw, jerr := json.Marshal(map[string]any{"provider": refused.Provider, "fields": refused.Fields}); jerr == nil {
			request = string(raw)
		}
	}
	out := map[string]string{}
	for k, want := range map[string]string{KeyWait: "", KeyStep: "", KeyRequest: request} {
		if status[k] != want {
			out[k] = want
		}
	}
	if len(out) == 0 {
		return nil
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
// line of the evidence of a run that passed. The console shows the owner what
// stands there, so the write is tried more than once.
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
		return evidence, fmt.Errorf("%w; the cutover status does not say what the owner can do: %s", err, clean(failed.Error()))
	default:
		return append(evidence, "the cutover status still asks the owner for something that is done: "+clean(failed.Error())), nil
	}
}

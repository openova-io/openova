// Package ownerwait is the contract by which a cutover step says that it
// waits for an act of the Sovereign's owner. A step that cannot go on until
// the owner acts has not failed: it returns an Error, and the run writes the
// wait into the cutover's status ConfigMap. The cutover engine reads it there,
// repeats the step without counting the repeat as an attempt, and the console
// tells the owner what to do.
package ownerwait

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// The keys of the status ConfigMap. The engine (catalyst-api, package
// cutoverreconcile) and the console read them under the same names.
const (
	// KeyWait holds the wait as a JSON object (Wait).
	KeyWait = "ownerWait"
	// KeyStep names the step whose run ended waiting.
	KeyStep = "ownerWaitStep"
	// KeyRequest holds, as a JSON object (Request), which key the owner may
	// supply. It is there from the first look for the key until a plan has
	// passed with it.
	KeyRequest = "ownerKeyRequest"
	// KeyBootstrapDeadAt is when the cloud first refused the bootstrap key.
	KeyBootstrapDeadAt = "ownerBootstrapKeyDeadAt"
)

// TimeLayout is the layout of every time under these keys.
const TimeLayout = "2006-01-02T15:04:05Z"

// The reasons of a wait.
const (
	// OwnKeyRequired: the Sovereign has no cloud key of its own yet.
	OwnKeyRequired = "own-key-required"
	// OwnKeyRefused: the cloud refuses the key the owner supplied.
	OwnKeyRefused = "own-key-refused"
	// BootstrapKeyInUse: something still uses the bootstrap key, so the owner
	// must not delete it yet.
	BootstrapKeyInUse = "bootstrap-key-in-use"
	// BootstrapKeyStillValid: the owner may delete the bootstrap key, and the
	// cloud still accepts it.
	BootstrapKeyStillValid = "bootstrap-key-still-valid"
)

// Wait is the value of KeyWait. It never holds a value of a key.
type Wait struct {
	Reason    string `json:"reason"`
	Step      string `json:"step"`
	Provider  string `json:"provider"`
	Detail    string `json:"detail"`
	CheckedAt string `json:"checkedAt"`
}

// Request is the value of KeyRequest: the names of the fields of the key.
type Request struct {
	Provider string   `json:"provider"`
	Fields   []string `json:"fields"`
}

// Error is a run that ended because it waits for the owner.
type Error struct {
	Reason   string
	Provider string
	// Fields are the names of the fields of the key the owner is asked for;
	// empty when the wait asks for no key.
	Fields []string
	Err    error
}

func (e *Error) Error() string { return e.Err.Error() }

func (e *Error) Unwrap() error { return e.Err }

// RequestValue is the value of KeyRequest for a key of the provider, and
// empty, which removes the key, for a pack without a cloud key.
func RequestValue(provider string, fields []string) string {
	if len(fields) == 0 {
		return ""
	}
	return encode(Request{Provider: provider, Fields: fields})
}

// maxDetail keeps the detail to what a person reads.
const maxDetail = 1000

// Patch is what the end of a run writes into the status ConfigMap: the wait
// when err is one, and otherwise the removal of a wait that status still
// holds. It returns nil when there is nothing to write. clean removes the
// secret values of the run from a text.
func Patch(err error, step string, now time.Time, clean func(string) string, status map[string]string) map[string]string {
	var w *Error
	if errors.As(err, &w) {
		detail := []rune(clean(w.Error()))
		if len(detail) > maxDetail {
			detail = detail[:maxDetail]
		}
		out := map[string]string{
			KeyStep: step,
			KeyWait: encode(Wait{Reason: w.Reason, Step: step, Provider: w.Provider, Detail: string(detail), CheckedAt: now.UTC().Format(TimeLayout)}),
		}
		if len(w.Fields) > 0 {
			out[KeyRequest] = RequestValue(w.Provider, w.Fields)
		}
		return out
	}
	if status[KeyWait] == "" && status[KeyStep] == "" {
		return nil
	}
	return map[string]string{KeyWait: "", KeyStep: ""}
}

// The tries of one write of a patch, and the pause between two.
const (
	recordTries = 3
	recordPause = 300 * time.Millisecond
)

// Record writes the patch and returns what the run ends with. A patch that
// cannot be written is said: with the run's error, whose kind stays, or as a
// line of the evidence of a run that passed. An engine that reads no wait
// counts the run as a failed attempt, so the write is tried more than once.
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
		return evidence, fmt.Errorf("%w; the cutover status does not say what this run waits for: %s", err, clean(failed.Error()))
	default:
		return append(evidence, "the cutover status still shows an ended wait for the owner: "+clean(failed.Error())), nil
	}
}

// encode writes a value of this package as JSON; its types always encode.
func encode(v interface{}) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

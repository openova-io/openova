// Package rotation holds the stages of replacing a cloud credential, in their
// order: obtain the new key, store it as its own entry of the Sovereign's
// OpenBao, propagate it until every consumer carries it, verify the new key
// (a plan of sovereign-base succeeds with it), revoke the old key, and verify
// the old key is dead (a provider-identity probe with it is rejected).
//
// Run enforces the one rule every caller relies on: the old key is never
// revoked unless the new key was verified earlier in the same run. A run that
// skips verify-new, or whose verify-new failed, stops before revoke-old, so the
// Sovereign keeps a key that works. The hand-over's parent-release step uses
// the last two stages; the rotation of a running Sovereign uses all six.
package rotation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Stage is one stage of a rotation.
type Stage string

// The stages, named as the status ConfigMap and the logs name them.
const (
	Obtain        Stage = "obtain"
	Store         Stage = "store"
	Propagate     Stage = "propagate"
	VerifyNew     Stage = "verify-new"
	RevokeOld     Stage = "revoke-old"
	VerifyOldDead Stage = "verify-old-dead"
)

// Order is the order in which Run runs the stages.
var Order = []Stage{Obtain, Store, Propagate, VerifyNew, RevokeOld, VerifyOldDead}

// ErrNotVerified is returned when revoke-old would run before verify-new
// succeeded in the same run.
var ErrNotVerified = errors.New("the old credential is revoked only after the new one is verified, and verify-new has not succeeded in this run")

// ErrOldCredentialStillValid is the failure of verify-old-dead: the cloud
// still accepts the old credential.
var ErrOldCredentialStillValid = errors.New("OldCredentialStillValid: the cloud still accepts the old credential")

// Func runs one stage. It returns a short line of evidence that names no
// secret value.
type Func func(ctx context.Context) (string, error)

// Run runs the stages of steps in the order of Order; a stage steps does not
// hold is not part of this rotation. It stops at the first stage that fails
// and returns the evidence of the stages that succeeded. revoke-old runs only
// when verify-new is one of steps and succeeded earlier in this run.
func Run(ctx context.Context, steps map[Stage]Func) ([]string, error) {
	for s := range steps {
		if !known(s) {
			return nil, fmt.Errorf("%q is not a stage of a rotation", s)
		}
	}
	var evidence []string
	verified := false
	for _, s := range Order {
		f, ok := steps[s]
		if !ok {
			continue
		}
		if s == RevokeOld && !verified {
			return evidence, fmt.Errorf("%s: %w", s, ErrNotVerified)
		}
		ev, err := f(ctx)
		if err != nil {
			return evidence, fmt.Errorf("%s: %w", s, err)
		}
		if s == VerifyNew {
			verified = true
		}
		evidence = append(evidence, string(s)+": "+ev)
	}
	return evidence, nil
}

func known(s Stage) bool {
	for _, o := range Order {
		if o == s {
			return true
		}
	}
	return false
}

// Fingerprint is the sha256 of a key in hex: what a consumer is compared by,
// so no stage, log or error ever holds the key itself.
func Fingerprint(key string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(key)))
	return hex.EncodeToString(sum[:])
}

// Consumer is one reader of the cloud credential that the secrets area lists:
// a file mounted in a Pod (the provider's Pod, the API's Pod) or a synced
// Secret a driver chart reads.
type Consumer interface {
	Name() string
	// Carries tells whether the consumer holds the key whose Fingerprint is
	// fingerprint. An error is a read that may succeed on a later try.
	Carries(ctx context.Context, fingerprint string) (bool, error)
}

// Read returns the value a consumer holds now.
type Read func(ctx context.Context) (string, error)

// MountedFile is a consumer that reads the key from a file mounted in a Pod;
// Read reads that file in that Pod.
type MountedFile struct {
	Pod, Path string
	Read      Read
}

// Name names the Pod and the file.
func (m MountedFile) Name() string { return "file " + m.Path + " of " + m.Pod }

// Carries compares the file's fingerprint.
func (m MountedFile) Carries(ctx context.Context, fingerprint string) (bool, error) {
	return carries(ctx, m.Read, fingerprint)
}

// SyncedSecret is a consumer that reads the key from a Secret the store
// syncs for a driver chart, registered as such; Read reads its key.
type SyncedSecret struct {
	Namespace, Secret, Key string
	Read                   Read
}

// Name names the Secret and its key.
func (s SyncedSecret) Name() string {
	return "Secret " + s.Namespace + "/" + s.Secret + " key " + s.Key
}

// Carries compares the Secret's fingerprint.
func (s SyncedSecret) Carries(ctx context.Context, fingerprint string) (bool, error) {
	return carries(ctx, s.Read, fingerprint)
}

func carries(ctx context.Context, read Read, fingerprint string) (bool, error) {
	if read == nil {
		return false, errors.New("the consumer has no reader")
	}
	v, err := read(ctx)
	if err != nil {
		return false, err
	}
	return v != "" && Fingerprint(v) == fingerprint, nil
}

// Clock is the time a wait reads: Now, and Sleep, which returns early with
// the context's error.
type Clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

// ErrRefused is a consumer that reports the cloud refuses the key it carries:
// Wait stops at once with it, as waiting longer changes nothing.
var ErrRefused = errors.New("CredentialRefused: a consumer reports the cloud refuses the key it carries")

// Wait is the propagate stage: it asks every consumer, every interval, until
// each carries the key whose fingerprint is fingerprint, or the deadline
// passes. It fails naming each consumer that does not carry it yet and the
// last read error of each, never a value; it fails the same way when the
// context ends first. A consumer whose error is ErrRefused ends the wait at
// once with that error. No consumer is a failure: a key no one reads has not
// reached anyone.
func Wait(ctx context.Context, consumers []Consumer, fingerprint string, clock Clock, interval, deadline time.Duration) (string, error) {
	if len(consumers) == 0 {
		return "", errors.New("the secrets area lists no consumer of the cloud credential")
	}
	if interval <= 0 || deadline <= 0 {
		return "", errors.New("the propagate wait needs an interval and a deadline above zero")
	}
	end := clock.Now().Add(deadline)
	for {
		lagging := map[string]string{}
		for _, c := range consumers {
			ok, err := c.Carries(ctx, fingerprint)
			switch {
			case errors.Is(err, ErrRefused):
				return "", fmt.Errorf("%s: %w", c.Name(), err)
			case err != nil:
				lagging[c.Name()] = err.Error()
			case !ok:
				lagging[c.Name()] = "holds another key"
			}
		}
		if len(lagging) == 0 {
			return fmt.Sprintf("all %d consumers carry the new key", len(consumers)), nil
		}
		if !clock.Now().Before(end) {
			return "", fmt.Errorf("after %s, %s", deadline, lags(lagging, len(consumers)))
		}
		if err := clock.Sleep(ctx, interval); err != nil {
			return "", fmt.Errorf("the wait ended (%w) before every consumer carried the new key: %s", err, lags(lagging, len(consumers)))
		}
	}
}

// lags names each lagging consumer with its reason, sorted.
func lags(lagging map[string]string, of int) string {
	names := make([]string, 0, len(lagging))
	for n, why := range lagging {
		names = append(names, n+" ("+why+")")
	}
	sort.Strings(names)
	return fmt.Sprintf("%d of %d consumers do not carry the new key: %s", len(lagging), of, strings.Join(names, "; "))
}

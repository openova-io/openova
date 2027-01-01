package pivot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// The keys of the status ConfigMap that tell where the replacement of the cloud
// key stands. None holds a key, and of a key id only its last four characters.
const (
	ckKeyState        = "cloudKey.state"
	ckKeyStep         = "cloudKey.step"
	ckKeyShared       = "cloudKey.shared"
	ckKeyNotice       = "cloudKey.notice"
	ckKeyAttempts     = "cloudKey.attempts"
	ckKeyNext         = "cloudKey.nextAttemptAt"
	ckKeyReplacedAt   = "cloudKey.replacedAt"
	ckKeyDisabledAt   = "cloudKey.firstKeyDisabledAt"
	ckKeyEndedAt      = "cloudKey.firstKeyEndedAt"
	ckKeyFingerprints = "cloudKey.fingerprints"
)

// The values of cloudKey.state.
const (
	ckFirst     = "first"     // the Sovereign runs on the key it had
	ckReplacing = "replacing" // a replacement is under way
	ckDisabled  = "disabled"  // the old key is switched off and not yet deleted
	ckSettled   = "settled"   // the old key is deleted
	ckNoticed   = "notice"    // the owner has something to do
)

// The reasons of a notice.
const (
	whyShared      = "shared-key"
	whyNoAPI       = "no-api"
	whyIdentity    = "unsuitable-identity"
	whyRight       = "right-missing"
	whyLimit       = "limit-reached"
	whyUnconfirmed = "unconfirmed-key"
	whyRefused     = "new-key-refused"
	whyNoKey       = "no-key-accepted"
	whyReader      = "reader-held"
	whyUsed        = "still-used"
	whyUnread      = "use-unreadable"
	whyUnmeasured  = "cloud-not-measured"
	whyEndRefused  = "end-refused"
	whyStillValid  = "first-key-still-valid"
)

// ckNotice is the value of cloudKey.notice.
type ckNotice struct {
	Reason    string   `json:"reason"`
	Provider  string   `json:"provider"`
	Fields    []string `json:"fields,omitempty"`
	KeyIDEnd  string   `json:"keyIdEnd,omitempty"`
	Since     string   `json:"since"`
	CheckedAt string   `json:"checkedAt"`
	Detail    string   `json:"detail,omitempty"`
	// Fingerprint is that of the key the notice speaks of, where that key was in
	// use before: the console offers its end only while it is still the old key.
	Fingerprint string `json:"fingerprint,omitempty"`
}

// ckRest ends a run that waits for the owner: nothing runs again until the
// owner asks for a check or enters a key.
type ckRest struct{ reason, keyID, detail string }

func (e *ckRest) Error() string { return e.reason + ": " + e.detail }

// ckPause ends a run that waits for a time or for a reader. reason is "" for a
// wait the owner need not know of.
type ckPause struct {
	until                 time.Time
	reason, keyID, detail string
}

func (e *ckPause) Error() string { return e.detail }

// errNothing ends a run that found nothing to do and changed nothing.
type errNothing struct{ why string }

func (e *errNothing) Error() string { return e.why }

func nothing(format string, a ...interface{}) error {
	return &errNothing{why: fmt.Sprintf(format, a...)}
}

// keyEnd is what a notice shows of a key id.
func keyEnd(id string) string {
	if len(id) <= 4 {
		return ""
	}
	return id[len(id)-4:]
}

const (
	ckBackoffMin = 10 * time.Minute
	ckBackoffMax = 6 * time.Hour
)

// backoff is the pause after the n-th failed attempt in a row: twice as long
// each time, up to six hours, less a random part of up to half.
func backoff(n int, rand float64) time.Duration {
	d := ckBackoffMax
	if n < 1 {
		n = 1
	}
	if n < 10 {
		d = min(ckBackoffMin<<(n-1), ckBackoffMax)
	}
	return max(ckBackoffMin, d-time.Duration(rand*float64(d)/2))
}

// tell writes facts into the status ConfigMap; an empty value removes its key.
func (c *ckRun) tell(ctx context.Context, facts map[string]string) error {
	if err := c.d.cluster.patchConfigMap(ctx, c.cfg.statusNS, c.cfg.statusName, facts); err != nil {
		return ops.Transient(fmt.Errorf("write the status ConfigMap %s/%s: %w", c.cfg.statusNS, c.cfg.statusName, err))
	}
	for k, v := range facts {
		if v == "" {
			delete(c.status, k)
		} else {
			c.status[k] = v
		}
	}
	return nil
}

// noticeJSON is a notice as cloudKey.notice holds it. The time since when it
// stands is kept while it speaks of the same thing.
func (c *ckRun) noticeJSON(reason, keyID, fp, since, detail string) (string, error) {
	now := c.stamp()
	if since == "" {
		since = now
		var cur ckNotice
		if json.Unmarshal([]byte(c.status[ckKeyNotice]), &cur) == nil && cur.Reason == reason && cur.KeyIDEnd == keyEnd(keyID) && cur.Since != "" {
			since = cur.Since
		}
	}
	detail = c.red.clean(detail)
	if len(detail) > 600 {
		detail = detail[:600]
	}
	raw, err := json.Marshal(ckNotice{Reason: reason, Provider: c.kit.provider, Fields: c.fields, KeyIDEnd: keyEnd(keyID),
		Since: since, CheckedAt: now, Detail: detail, Fingerprint: fp})
	return string(raw), err
}

// firstPrint is the fingerprint of the key with this id where it is the first
// key of the running replacement, else "".
func (c *ckRun) firstPrint(keyID string) string {
	if c.saga == nil || keyID != c.saga.FirstKeyID {
		return ""
	}
	return c.saga.FirstFingerprint
}

// lastLeft is the key that was left last, false for none. The key in use, or one
// that a replacement moves to, is not named: its owner entered it again.
func (c *ckRun) lastLeft() (ckLeft, bool) {
	var inUse struct{ Current string }
	_ = json.Unmarshal([]byte(c.status[ckKeyFingerprints]), &inUse)
	for i := len(c.left) - 1; i >= 0; i-- {
		fp := c.left[i].Fingerprint
		if fp == "" || fp != inUse.Current && (c.saga == nil || fp != c.saga.Fingerprint) {
			return c.left[i], true
		}
	}
	return ckLeft{}, false
}

// outcome writes how the run ended into the record and the status, and returns
// the error the run ends with: a wait and a rest are no failure.
func (c *ckRun) outcome(ctx context.Context, err error) error {
	ctx = context.WithoutCancel(ctx)
	var none *errNothing
	if errors.As(err, &none) {
		c.ev = append(c.ev, none.why)
		return nil
	}
	facts := map[string]string{ckKeyNext: "", ckKeyNotice: "", ckKeyStep: "", ckKeyAttempts: "", keyRotationError: ""}
	if l, ok := c.lastLeft(); ok {
		n, merr := c.noticeJSON(l.Reason, "0000"+l.KeyIDEnd, l.Fingerprint, l.Since, "an earlier key of this Sovereign that it can no longer check is left to its owner")
		if merr != nil {
			return merr
		}
		facts[ckKeyNotice] = n
	}
	if c.saga != nil && c.saga.Refused != nil {
		r := c.saga.Refused
		n, merr := c.noticeJSON(r.Reason, "0000"+r.KeyIDEnd, "", r.Since, "the entered key is not used; the running replacement was not touched and goes on")
		if merr != nil {
			return merr
		}
		facts[ckKeyNotice] = n
	}
	state := c.end
	if c.saga != nil {
		facts[ckKeyStep] = strconv.Itoa(c.saga.Step)
		state = ckReplacing
		if c.saga.off() {
			state = ckDisabled
		}
	} else if state == ckSettled && facts[ckKeyNotice] != "" {
		state = ckNoticed
	}
	var rest *ckRest
	var pause *ckPause
	switch {
	case errors.As(err, &rest):
		if c.saga != nil {
			c.saga.Rest = true
			if serr := c.save(ctx); serr != nil {
				return serr
			}
		}
		state = ckNoticed
		n, merr := c.noticeJSON(rest.reason, rest.keyID, c.firstPrint(rest.keyID), "", rest.detail)
		if merr != nil {
			return merr
		}
		facts[ckKeyNotice] = n
		c.ev, err = append(c.ev, "waits for the owner: "+rest.Error()), nil
	case errors.As(err, &pause):
		if pause.reason != "" {
			n, merr := c.noticeJSON(pause.reason, pause.keyID, c.firstPrint(pause.keyID), "", pause.detail)
			if merr != nil {
				return merr
			}
			facts[ckKeyNotice] = n
		}
		// While the old key is switched off every slot looks at the readers.
		if !c.saga.off() {
			facts[ckKeyNext] = pause.until.UTC().Format(time.RFC3339)
		}
		c.ev, err = append(c.ev, "waits: "+pause.detail), nil
	case err != nil:
		delete(facts, ckKeyNotice)
		var again *ckAgain
		if errors.As(err, &again) {
			delete(facts, ckKeyAttempts)
			break
		}
		facts[keyRotationError] = c.red.clean(err.Error())
		if !c.saga.off() {
			n, _ := strconv.Atoi(c.status[ckKeyAttempts])
			n++
			facts[ckKeyAttempts] = strconv.Itoa(n)
			facts[ckKeyNext] = c.now().Add(backoff(n, c.o.rand())).UTC().Format(time.RFC3339)
		}
	}
	if state != "" {
		facts[ckKeyState] = state
	}
	if terr := c.tell(ctx, facts); terr != nil {
		if err != nil {
			return fmt.Errorf("%w; and %v", err, terr)
		}
		return terr
	}
	return err
}

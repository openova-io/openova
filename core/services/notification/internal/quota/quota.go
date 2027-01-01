// Package quota limits what one caller may send, with token buckets in Valkey
// and a small local bucket when Valkey is down (ADR-0044 N13).
package quota

import (
	"context"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/clock"
)

// Ask is one notice that wants to go in.
type Ask struct {
	CallerID      string
	Channel       string
	Credential    bool   // sign-in notices have a bucket of their own
	Allowance     string // a share of the caller's with buckets of its own, "" = the common one
	RecipientHash []byte // never an address
}

// Decision is the answer. RetryAfter is set when Allowed is false.
type Decision struct {
	Allowed    bool
	RetryAfter time.Duration
}

// Limiter takes one token from each bucket that applies, or from none.
type Limiter interface {
	Take(ctx context.Context, a Ask) (Decision, error)
	// Use reads one bucket of a caller and takes nothing.
	Use(ctx context.Context, callerID, channel string, credential bool) (Use, error)
}

// Use is the state of one bucket: Remaining notices may leave at once, and one
// more becomes free every Rate.Every until it is Rate.Burst again.
type Use struct {
	Rate
	Remaining int
}

// The two buckets that a caller has for each channel.
const (
	ClassNotice     = "notice"
	ClassCredential = "credential"
)

// Rate is a bucket: Burst tokens, one more every Every.
type Rate struct {
	Burst int
	Every time.Duration
}

// Limits are the buckets of the settings.
type Limits struct {
	Notices     Rate // per caller and channel
	Credentials Rate // per caller and channel, sign-in notices
	Recipient   Rate // per recipient
	Local       Rate // per replica and caller while Valkey does not answer
}

// Script is the one call the limiter needs from Valkey: an atomic script. The
// adapter over the platform's client is part of the work package.
type Script interface {
	Eval(ctx context.Context, script string, keys, args []string) ([]int64, error)
}

// Buckets is the Limiter.
type Buckets struct {
	store  Script
	limits Limits
	clock  clock.Clock
	local  local
}

var _ Limiter = (*Buckets)(nil)

// New returns the limiter.
func New(store Script, limits Limits, c clock.Clock) *Buckets {
	return &Buckets{store: store, limits: limits, clock: c}
}

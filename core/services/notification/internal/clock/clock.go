// Package clock is the seam for time, so that expiry, leases, backoff and
// quotas are tested without waiting.
package clock

import "time"

// Clock tells the time.
type Clock interface {
	Now() time.Time
}

// System is the machine's clock, in UTC.
type System struct{}

// Now returns the present time in UTC.
func (System) Now() time.Time { return time.Now().UTC() }

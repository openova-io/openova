// Package platform is the chargeback → platform seam for ENFORCEMENT
// (DESIGN.md §9.6): suspending an Organization when collections escalate or
// a prepaid balance reaches zero, resuming it when the account is settled,
// and holding a grow Organization at its package headline while its spend
// limit is reached.
//
// The Organization sync (internal/adapter/openova) runs the other way — CR →
// customer. Enforcement runs on events: Events (events.go) records each
// decision and its catalyst.entitlement.decision.v1 event in one
// transaction, the relay of internal/bus publishes it, and catalyst-api
// commits the decision to the Organization in the fleet repository, where
// the org-controller parks the per-Org Flux reconciliation. The engine makes
// no call to the sovereign-admin API; the HTTP doors it once called are
// deleted.
//
// It is deliberately a seam: a Fake for tests, a Nop that only logs when
// enforcement is off, and Events for the real thing; ENFORCEMENT_TRANSPORT
// chooses (Choose). Every call is audited by the caller, whatever the
// outcome.
package platform

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Client suspends and resumes an Organization at the platform.
type Client interface {
	// SuspendOrganization asks the platform to suspend the Organization
	// named by slug, with the reason the Organization's owners will see.
	SuspendOrganization(ctx context.Context, slug, reason string) error
	// ResumeOrganization lifts a suspension this product asked for.
	ResumeOrganization(ctx context.Context, slug string) error
	// Name is what the audit entry records as the enforcement target.
	Name() string
}

// ErrNotConfigured is returned by Nop: enforcement is off, so nothing is
// suspended — the customer's own status still flips, and the audit says so.
var ErrNotConfigured = errors.New("platform enforcement is off (ENFORCEMENT_TRANSPORT=none, or events without the bus); the Organization was not suspended at the platform")

// Nop is the client wired when enforcement is off.
type Nop struct{}

func (Nop) SuspendOrganization(_ context.Context, slug, _ string) error {
	slog.Warn("platform enforcement: off; Organization not suspended at the platform", "org", slug)
	return ErrNotConfigured
}

func (Nop) ResumeOrganization(_ context.Context, slug string) error {
	slog.Warn("platform enforcement: off; Organization not resumed at the platform", "org", slug)
	return ErrNotConfigured
}

func (Nop) Name() string { return "none" }

// Fake records every call, for tests. Err, when set, is returned by both
// methods so a test can prove the failure is audited and retried.
type Fake struct {
	mu    sync.Mutex
	Calls []FakeCall
	Err   error
}

// FakeCall is one recorded call.
type FakeCall struct {
	Action string
	Slug   string
	Reason string
	// Until is the instant an overage stop lasts to (overage-stop only).
	Until time.Time
}

func (f *Fake) SuspendOrganization(_ context.Context, slug, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, FakeCall{Action: "suspend", Slug: slug, Reason: reason})
	return f.Err
}

func (f *Fake) ResumeOrganization(_ context.Context, slug string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, FakeCall{Action: "resume", Slug: slug})
	return f.Err
}

func (f *Fake) Name() string { return "fake" }

// Recorded returns a copy of the calls so far.
func (f *Fake) Recorded() []FakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]FakeCall{}, f.Calls...)
}

// OverageClient holds a grow Organization at its package headline while its
// spend limit is reached (DESIGN.md §22.11), by the same decision event as
// suspension (overage-stop with its until, overage-resume). catalyst-api
// commits spec.overageStoppedUntil (and spec.overageStopReason) on the
// Organization; the org-controller renders the ResourceQuota and the
// application storage quota as capped while now < spec.overageStoppedUntil,
// and requeues itself at that instant, so grow returns at the period start
// even if the resume never arrives.
type OverageClient interface {
	StopOverage(ctx context.Context, slug string, until time.Time, reason string) error
	ResumeOverage(ctx context.Context, slug string) error
}

func (Nop) StopOverage(_ context.Context, slug string, _ time.Time, _ string) error {
	slog.Warn("platform enforcement: off; the spend limit is recorded but the Organization's quota is not lowered", "org", slug)
	return ErrNotConfigured
}

func (Nop) ResumeOverage(_ context.Context, slug string) error {
	slog.Warn("platform enforcement: off; the Organization's grow quota is not restored at the platform", "org", slug)
	return ErrNotConfigured
}

func (f *Fake) StopOverage(_ context.Context, slug string, until time.Time, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, FakeCall{Action: "overage-stop", Slug: slug, Reason: reason, Until: until.UTC()})
	return f.Err
}

func (f *Fake) ResumeOverage(_ context.Context, slug string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, FakeCall{Action: "overage-resume", Slug: slug})
	return f.Err
}

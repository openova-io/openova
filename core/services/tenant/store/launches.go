package store

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// LaunchRecords is what a launch reads and writes. Only the functions of this
// file and its tests use its methods: a launch is written, announced and noted
// in one order, and that order stands here.
type LaunchRecords interface {
	GetTenant(ctx context.Context, id string) (*Tenant, error)
	LaunchWrites
}

// LaunchWrites are the writes of a launch.
type LaunchWrites interface {
	// Together runs the steps of one launch. A store with transactions makes
	// them one: all of their writes and events stand, or none, and it may run
	// the steps again from the start. On the documents it only runs them. The
	// error of the steps comes back as it is; they have written themselves what
	// became of the launch, so it takes nothing back.
	Together(ctx context.Context, steps func(ctx context.Context) error) error
	LaunchTenant(ctx context.Context, id, from, to, run string, c Commerce) (*Tenant, error)
	LaunchAnnounced(ctx context.Context, id, run string) error
	TakeOverAnnouncement(ctx context.Context, id, launched string, c Commerce) (*Tenant, error)
	TakeBackLaunch(ctx context.Context, t *Tenant, to, reason string) (bool, error)
	EndLaunch(ctx context.Context, id, from, run, to, reason string) (bool, error)
	GiveUpLaunch(ctx context.Context, id, run, reason string, is LaunchStatuses) (string, error)
}

// announceTime is how long the announcement of a launch may take; it ends
// before another caller may take it over (AnnounceLimit).
const announceTime = 20 * time.Second

// Announce sends the events of a launch, for the record as it was written.
type Announce func(ctx context.Context, t *Tenant) error

// Launch launches a tenant that has the status `from`: the status and the
// purchase change in one conditional call, then the events go out for the
// record as that call left it. nil without an error: another call was
// first, or the tenant has another status. An error says "unknown", never "not
// launched": the caller asks again and gets what holds then.
//
// Every launch after the first has a mark, written onto the record and carried
// by its events: what an earlier launch still sends does not end this one.
func Launch(ctx context.Context, s LaunchWrites, id, from string, is LaunchStatuses, c Commerce, send Announce) (*Tenant, error) {
	var t *Tenant
	err := s.Together(ctx, func(ctx context.Context) (err error) {
		t, err = launchTogether(ctx, s, id, from, is, c, send)
		return err
	})
	return answered(t, err)
}

// answered is the answer of steps that ran Together. When their transaction
// could not end, nothing says that the record t is written.
func answered(t *Tenant, err error) (*Tenant, error) {
	if errors.Is(err, ErrAnotherChange) {
		return nil, err
	}
	return t, err
}

// launchTogether are the steps of Launch.
func launchTogether(ctx context.Context, s LaunchWrites, id, from string, is LaunchStatuses, c Commerce, send Announce) (*Tenant, error) {
	run, back := "", from
	if from != is.Unpaid {
		run, back = NewLaunchRun(time.Now()), is.Failed
	}
	t, err := s.LaunchTenant(ctx, id, from, is.Launched, run, c)
	if err != nil || t == nil {
		return nil, err
	}
	return t, announceLaunch(ctx, s, t, back, send)
}

// ErrCartNotSent is what an Announce returns when the broker took tenant.created
// and not every install of the cart: the launch is out and stays.
var ErrCartNotSent = errors.New("not every application of the order was sent")

// announceLaunch sends the events of the launch that is written on the record,
// also when the caller has hung up meanwhile: nobody else knows of it.
//
// When the broker does not take tenant.created, the tenant gets the status
// `back` and the caller an error, so the next attempt (billing's reconciler, or
// the administrator) launches it. Otherwise it would stay at provisioning with
// nobody working on it. A tenant that was at provisioning already gets failed:
// nothing ends the launch that was just given up. When another process has taken
// the announcement over meanwhile, the launch is its own and stays.
//
// When only installs of the cart were not taken (ErrCartNotSent), the
// Organization is being made already and the launch stays. It is not noted as
// announced either, so the next offer of the order announces all of it again
// (FinishLaunch); what arrived the first time is known by its key and number.
func announceLaunch(ctx context.Context, s LaunchWrites, t *Tenant, back string, send Announce) error {
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), announceTime)
	defer cancel()
	notSent := send(sendCtx, t)

	noteCtx, cancelNote := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelNote()
	if notSent == nil {
		// Without the note the launch is announced a second time, and its
		// receivers know it by its key.
		if err := s.LaunchAnnounced(noteCtx, t.ID, t.LaunchRun); err != nil {
			slog.Warn("launch: announced, but not noted", "tenant_id", t.ID, "error", err)
		}
		return nil
	}
	if errors.Is(notSent, ErrCartNotSent) {
		slog.Error("launch: the Organization is announced, not all its applications are; the next offer of the order sends them",
			"tenant_id", t.ID, "error", notSent)
		return notSent
	}
	if _, err := s.TakeBackLaunch(noteCtx, t, back, "the launch could not be announced"); err != nil {
		slog.Error("launch: not announced and not taken back; the next offer of the order announces it",
			"tenant_id", t.ID, "error", err)
	}
	return notSent
}

// FinishLaunch announces a launch that was written and never announced: its
// process ended in between. It announces the purchase c, which is written onto
// the record again: the record may have been changed since the launch. nil
// without an error: there is none.
func FinishLaunch(ctx context.Context, s LaunchWrites, id string, is LaunchStatuses, c Commerce, send Announce) (*Tenant, error) {
	var t *Tenant
	err := s.Together(ctx, func(ctx context.Context) (err error) {
		t, err = finishLaunchTogether(ctx, s, id, is, c, send)
		return err
	})
	return answered(t, err)
}

// finishLaunchTogether are the steps of FinishLaunch.
func finishLaunchTogether(ctx context.Context, s LaunchWrites, id string, is LaunchStatuses, c Commerce, send Announce) (*Tenant, error) {
	t, err := s.TakeOverAnnouncement(ctx, id, is.Launched, c)
	if err != nil || t == nil {
		return nil, err
	}
	back := is.Failed
	if t.LaunchRun == "" || t.LaunchGivenUp {
		back = is.Unpaid
	}
	return t, announceLaunch(ctx, s, t, back, send)
}

// LaunchEnded writes down that the launch `run` ended with the status `to`,
// for a tenant that has one of the statuses `from`; the first that fits counts.
// false: none did, and nothing was written.
func LaunchEnded(ctx context.Context, s LaunchWrites, id, run, to, reason string, from ...string) (bool, error) {
	for _, status := range from {
		if ended, err := s.EndLaunch(ctx, id, status, run, to, reason); err != nil || ended {
			return ended, err
		}
	}
	return false, nil
}

// LaunchGivenUp is GiveUpLaunch: provisioning gave up the launch `run`.
func LaunchGivenUp(ctx context.Context, s LaunchWrites, id, run, reason string, is LaunchStatuses) (string, error) {
	return s.GiveUpLaunch(ctx, id, run, reason, is)
}

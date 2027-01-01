package report

import (
	"context"
	"log/slog"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/notice"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

// followLimit bounds what a reader of a state waits for the parent.
const followLimit = 5 * time.Second

// Parent knows what became of the notices handed to it.
type Parent interface {
	Status(ctx context.Context, parentNoticeID string) (notice.Status, error)
}

// Sent is the part of the store the follower needs.
type Sent interface {
	Store
	ProviderRef(ctx context.Context, noticeID string) (string, error)
}

// Follower brings the newer state of a notice that went through the parent. It
// asks when somebody reads the state, over a connection this service opens
// (ADR-0044 N8): it never asks by itself.
type Follower struct {
	parent Parent
	store  Sent
	log    *slog.Logger
}

// NewFollower returns a follower.
func NewFollower(p Parent, s Sent, log *slog.Logger) *Follower {
	return &Follower{parent: p, store: s, log: log}
}

// Follow stores what the parent knows by now. Whatever goes wrong leaves the
// stored state as it is: it is still true, only older.
func (f *Follower) Follow(ctx context.Context, noticeID string) {
	ctx, cancel := context.WithTimeout(ctx, followLimit)
	defer cancel()
	ref, err := f.store.ProviderRef(ctx, noticeID)
	if err != nil || ref == "" {
		return
	}
	got, err := f.parent.Status(ctx, ref)
	if err != nil {
		f.log.Info("the parent did not say what became of a notice", "notice", noticeID, "error", err)
		return
	}
	if got.State != notice.Delivered && got.State != notice.Failed && got.Delivery != notice.Waiting {
		return
	}
	r := store.Reported{State: got.State, Reason: got.Reason}
	if got.State == notice.Sent {
		r.Delivery = got.Delivery
	}
	if err := f.store.Report(ctx, noticeID, r); err != nil {
		f.log.Warn("the parent's word on a notice was not stored", "notice", noticeID, "error", err)
	}
}

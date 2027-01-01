package store

import (
	"context"
	"errors"
	"testing"

	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

func TestReportMovesTheState(t *testing.T) {
	waits := Reported{State: notice.Sent, Delivery: notice.Waiting}
	delivered := Reported{State: notice.Delivered}
	bounced := Reported{State: notice.Failed, Reason: notice.RecipientRefused}
	expired := Reported{State: notice.Failed, Reason: notice.ChannelUnavailable}
	for name, tc := range map[string]struct {
		reports  []Reported
		state    notice.State
		delivery notice.Delivery
		reason   notice.Reason
		changes  int
	}{
		"no report":                            {nil, notice.Sent, notice.Accepted, "", 0},
		"waits":                                {[]Reported{waits}, notice.Sent, notice.Waiting, "", 1},
		"waits, told twice":                    {[]Reported{waits, waits}, notice.Sent, notice.Waiting, "", 1},
		"waits, then arrives":                  {[]Reported{waits, delivered}, notice.Delivered, "", "", 2},
		"bounces, told twice":                  {[]Reported{bounced, bounced}, notice.Failed, "", notice.RecipientRefused, 1},
		"the next server took it, then not":    {[]Reported{delivered, bounced}, notice.Failed, "", notice.RecipientRefused, 2},
		"an old report after the arrival":      {[]Reported{delivered, waits}, notice.Delivered, "", "", 1},
		"nothing follows the final failure":    {[]Reported{expired, delivered, waits}, notice.Failed, "", notice.ChannelUnavailable, 1},
		"waits until the mail server gives up": {[]Reported{waits, expired}, notice.Failed, "", notice.ChannelUnavailable, 2},
	} {
		t.Run(name, func(t *testing.T) {
			f, ctx := newFixture(t), context.Background()
			n := f.codeNotice(t, "caller-a")
			f.accept(t, n)
			if err := f.Report(ctx, n.ID, bounced); !errors.Is(err, ErrNotSettled) {
				t.Fatalf("a report before the end of the attempt: %v", err)
			}
			if err := f.Settle(ctx, f.claimOne(t, Delivery).Lease, Outcome{State: notice.Sent, Channel: "mail", ProviderRef: "ref-1"}); err != nil {
				t.Fatal(err)
			}
			if ref, err := f.ProviderRef(ctx, n.ID); err != nil || ref != "ref-1" {
				t.Errorf("the reference is %q, %v", ref, err)
			}
			before := f.count(t, `SELECT count(*) FROM outbox`)
			for _, r := range tc.reports {
				if err := f.Report(ctx, n.ID, r); err != nil {
					t.Fatal(err)
				}
			}
			s, err := f.Get(ctx, "caller-a", n.ID)
			if err != nil || s.State != tc.state || s.Delivery != tc.delivery || s.Reason != tc.reason || s.Channel != "mail" {
				t.Errorf("the notice is %+v, %v", s, err)
			}
			if got := f.count(t, `SELECT count(*) FROM outbox`) - before; got != tc.changes {
				t.Errorf("%d events, want %d", got, tc.changes)
			}
		})
	}
}

func TestReportOfNothing(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	if err := f.Report(ctx, "00000000000000000000000000", Reported{State: notice.Delivered}); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown notice: %v", err)
	}
	if _, err := f.ProviderRef(ctx, "00000000000000000000000000"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the reference of an unknown notice: %v", err)
	}
	for _, r := range []Reported{{}, {State: notice.Queued}, {State: notice.Sent}, {State: notice.Sent, Delivery: notice.Accepted}} {
		if err := f.Report(ctx, "00000000000000000000000000", r); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("%+v is no report, but: %v", r, err)
		}
	}
}

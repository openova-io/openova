package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/openova-io/openova/core/services/billing/store"
)

// launchOutcome is what the tenant service said about the Organization of a
// paid order when its launch was offered.
type launchOutcome int

const (
	// launchNotAsked: there is nobody to ask, or nothing to launch.
	launchNotAsked launchOutcome = iota
	// launchWaits: it is not launched yet, or there was no answer.
	launchWaits
	// launchStarts: its launch was taken, by this offer or before, and it is
	// being set up. That can still fail.
	launchStarts
	// launchApplies: the order changes an Organization that runs, and the change
	// is on its way. That can still fail, and the customer has nothing of it yet.
	launchApplies
	// launchStopped: a launch was taken and it is not active: its setup was
	// called failed, it is suspended, or the launch was announced and did not
	// go out as a whole. The customer may use it all the same.
	launchStopped
	// launchDone: it is active.
	launchDone
	// launchDeleted: it is deleted and can never be launched.
	launchDeleted
	// launchNoRecord: the tenant service has no record of it.
	launchNoRecord
)

// changeFailedError is the reason the tenant service gives for a change that
// failed.
type changeFailedError struct{ reason string }

func (e *changeFailedError) Error() string {
	return "the change failed and is tried again: " + e.reason
}

// readLaunchAnswer reads InternalLaunchTenant's answer. Only the service's own
// words count: a 404 without its JSON error comes from something else on the
// way (as in isDeleted), and money may go back on the word "deleted".
//
// change is the id of an order that changes a running Organization, else "". The
// state of the Organization does not say that it has the change; only an answer
// that names the order does. Until then the answer says "applying", or "failed"
// with the reason of the last try. A service that does not know changes says
// neither, and the order stays open until one does.
func readLaunchAnswer(resp *http.Response, change string) (launchOutcome, error) {
	var answer struct {
		Launched  bool   `json:"launched"`
		Announced bool   `json:"announced"`
		Status    string `json:"status"`
		OrderID   string `json:"order_id"`
		Change    string `json:"change"`
		Reason    string `json:"reason"`
		Error     string `json:"error"`
	}
	err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		if err == nil && answer.Announced {
			return launchStopped, fmt.Errorf("the tenant service answered %d after the launch was announced", resp.StatusCode)
		}
		return launchWaits, fmt.Errorf("the tenant service answered %d", resp.StatusCode)
	}
	if err != nil {
		return launchWaits, fmt.Errorf("the tenant service answered %d and it is not read: %w", resp.StatusCode, err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound && answer.Error != "":
		return launchNoRecord, nil
	case resp.StatusCode == http.StatusNotFound:
		return launchWaits, fmt.Errorf("the tenant service answered 404 without a reason")
	case change != "" && answer.Status != "deleted" && answer.OrderID != change && answer.Change == "applying":
		return launchApplies, nil
	case change != "" && answer.Status != "deleted" && answer.OrderID != change && answer.Change == "failed":
		return launchWaits, &changeFailedError{answer.Reason}
	case change != "" && answer.Status != "deleted" && answer.OrderID != change:
		return launchWaits, fmt.Errorf("the Organization does not have the change yet")
	case answer.Status == "active":
		return launchDone, nil
	case answer.Launched || answer.Status == "provisioning":
		return launchStarts, nil
	case answer.Status == "deleted":
		return launchDeleted, nil
	case answer.Status == "" || answer.Status == "pending_payment":
		return launchWaits, fmt.Errorf("the Organization is %q", answer.Status)
	}
	// Every other status lies behind a launch. When the setup failed, the
	// sovereign-admin has to launch it again.
	return launchStopped, fmt.Errorf("the Organization is %q", answer.Status)
}

// launchRecorder keeps what came of an offer (store/awaiting_launch.go).
type launchRecorder interface {
	NoteLaunch(ctx context.Context, orderID, state string, taken bool) error
	NoteChangeFailure(ctx context.Context, orderID, reason string) error
	CloseDeletedOrder(ctx context.Context, orderID string, noRecord bool) (paidBack bool, err error)
}

// recordLaunch closes the order when its Organization runs, and when that is
// deleted: paid back if no launch of it was ever taken, marked for a person to
// decide otherwise (store.CloseDeletedOrder). Else the order stays open: it is
// offered again, and is marked in the sovereign-admin's list of orders unless its
// Organization is being set up or changed. An order whose change is on its way
// was not taken yet: when its Organization is deleted first, it is paid back.
// What cannot be written down here is found again by the next sweep.
func recordLaunch(ctx context.Context, s launchRecorder, order *store.Order, outcome launchOutcome, launchErr error) {
	log := slog.With("tenant_id", order.TenantID, "order_id", order.ID)
	var err error
	switch outcome {
	case launchNotAsked:
		return
	case launchDone:
		err = s.NoteLaunch(ctx, order.ID, store.LaunchDone, true)
	case launchStarts:
		err = s.NoteLaunch(ctx, order.ID, store.LaunchStarts, true)
	case launchApplies:
		err = s.NoteLaunch(ctx, order.ID, store.LaunchStarts, false)
	case launchDeleted, launchNoRecord:
		var paidBack bool
		paidBack, err = s.CloseDeletedOrder(ctx, order.ID, outcome == launchNoRecord)
		log.Warn("a paid order's Organization is not there to launch", "no_record", outcome == launchNoRecord, "paid_back", paidBack)
	default:
		log.Error("a paid order is not launched; it stays open and is offered again", "paid_at", order.CreatedAt, "error", launchErr)
		err = s.NoteLaunch(ctx, order.ID, store.LaunchWaits, outcome == launchStopped)
		if failed := (*changeFailedError)(nil); errors.As(launchErr, &failed) {
			err = errors.Join(err, s.NoteChangeFailure(ctx, order.ID, failed.reason))
		}
	}
	if err != nil {
		log.Error("the state of a paid order is not written down; the next sweep asks again", "error", err)
	}
}

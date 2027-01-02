package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// Before the name of an unpaid order is given away, billing is asked whether
// the order was paid. The record cannot tell: an order whose launch never
// arrived here is paid and carries no mark of it.

// DefaultBillingTokenFile is where the chart mounts this service's projected
// token for billing (organization.yaml, volume billing-token).
const DefaultBillingTokenFile = "/var/run/secrets/openova.io/billing/token" //nolint:gosec // a path, no credential

// paymentWait is how long billing may take to answer about the orders of one
// name. A person waits for it, and so does the console's create of an
// Organization, which gives the whole name check 8 seconds (nameCheckBudget of
// products/catalyst/bootstrap/api/internal/orgintake) of which the platform's
// answer may take 5.
const paymentWait = 2 * time.Second

// anyPaid tells whether billing holds one of the orders as paid. Each is asked
// about once. An error means that billing gave no clear answer, which is never
// "not paid": the caller keeps the name and removes nothing.
func (h *Handler) anyPaid(ctx context.Context, orders []store.Tenant) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, paymentWait)
	defer cancel()
	for _, t := range orders {
		if paid, err := h.organizationPaid(ctx, t.ID); err != nil || paid {
			return paid, err
		}
	}
	return false, nil
}

// paidOf are the ids of those orders that billing says are paid, asked for
// within one paymentWait. An order without a clear answer is left out: nothing
// is given away by it, its owner only reads less.
func (h *Handler) paidOf(ctx context.Context, orders []store.Tenant) map[string]bool {
	ctx, cancel := context.WithTimeout(ctx, paymentWait)
	defer cancel()
	ids := map[string]bool{}
	for _, t := range orders {
		paid, err := h.organizationPaid(ctx, t.ID)
		if err != nil {
			slog.Warn("the owner is not told whether his order is paid", "tenant_id", t.ID, "error", err)
			break
		}
		if paid {
			ids[t.ID] = true
		}
	}
	return ids
}

// organizationPaid asks billing, with this service's own identity, whether an
// order of the Organization id is paid. The request's sign-in is not used: it
// is a stranger's, to whom billing does not say it. Only a 200 that names the
// Organization and says "paid" or "not paid" is an answer.
func (h *Handler) organizationPaid(ctx context.Context, id string) (bool, error) {
	failed := func(err error) (bool, error) {
		return false, fmt.Errorf("ask billing whether the order %s is paid: %w", id, err)
	}
	file, base := h.BillingTokenFile, h.BillingURL
	if file == "" {
		file = DefaultBillingTokenFile
	}
	if base == "" {
		base = defaultBillingURL
	}
	// The kubelet renews the file, so it is read at every call.
	token, err := os.ReadFile(file) //nolint:gosec // G304: the token file the kubelet mounts into the Pod
	if err != nil {
		return failed(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		base+"/billing/internal/organizations/"+url.PathEscape(id)+"/paid", nil)
	if err != nil {
		return failed(err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := billingClient.Do(req)
	if err != nil {
		return failed(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return failed(fmt.Errorf("billing answered %d", resp.StatusCode))
	}
	var answer struct {
		OrganizationID string `json:"organization_id"`
		Paid           *bool  `json:"paid"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&answer); err != nil {
		return failed(err)
	}
	if answer.Paid == nil || answer.OrganizationID != id {
		return failed(errors.New("billing's answer does not say it"))
	}
	return *answer.Paid, nil
}

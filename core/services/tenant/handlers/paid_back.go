package handlers

import (
	"cmp"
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

	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// paidBackSentence answers whoever asks for an Organization back whose order
// the customer has the money of.
const paidBackSentence = "the order of this Organization was paid back; it stays deleted"

var (
	// errRuns refuses to close an Organization that runs or is being set up.
	errRuns = errors.New("the Organization runs or is being set up")
	// errChanged: it was launched again or changed since it was looked at.
	errChanged = errors.New("the Organization changed meanwhile, try again")
	// errOnlyRead ends a change that only wants to see the record.
	errOnlyRead = errors.New("only read")
)

// closability answers whether an Organization may be closed for good. Status is
// the one of its record; Applications are those that are ready at the moment of
// the answer.
type closability struct {
	Name         string   `json:"name"`
	Slug         string   `json:"slug"`
	Status       string   `json:"status"`
	Applications []string `json:"applications"`
	Closes       bool     `json:"closes"`

	run string // the launch it was asked about
}

// InternalUnlaunched is what billing shows before a pay-back is confirmed:
// GET /tenant/internal/tenants/{id}/close-unlaunched. It changes nothing.
func (h *Handler) InternalUnlaunched(w http.ResponseWriter, r *http.Request) {
	if now, ok := h.lookAtUnlaunched(w, r, h.changing(nil), r.PathValue("id")); ok {
		respond.OK(w, now)
	}
}

// InternalCloseUnlaunched is billing's question before it pays an order back:
// POST /tenant/internal/tenants/{id}/close-unlaunched. 200 = the Organization is
// deleted and stays deleted, so the money may go back. 409 with its status = it
// runs, is being set up or has ready Applications, and nothing was changed.
// Repeating it is safe.
func (h *Handler) InternalCloseUnlaunched(w http.ResponseWriter, r *http.Request) {
	orgs := h.organizations()
	h.over(orgs.Events()).closeUnlaunched(w, r, changing{orgs, nil}, r.PathValue("id"))
}

func neverRan(status string) bool { return status == statusPendingPayment || status == statusFailed }

// lookAtUnlaunched reads the record and, where that does not already decide,
// asks the cluster what is ready now: "failed" says that a setup did not end in
// its time, and an Application may have come up after it. false = answered, also
// when the cluster cannot be read: then nobody knows, and nothing is closed.
func (h *Handler) lookAtUnlaunched(w http.ResponseWriter, r *http.Request, s recordChanger, id string) (closability, bool) {
	now := closability{Applications: []string{}}
	_, read := changeOrganization(w, r, s, id, "tenant not found", "failed to read the Organization",
		func(t *store.Tenant) error {
			now.Name, now.Slug, now.Status, now.run = cmp.Or(t.Name, t.Slug), t.Slug, t.Status, t.LaunchRun
			return errOnlyRead
		})
	if read == nil {
		return now, false
	}
	if neverRan(now.Status) {
		ready, err := h.applicationsReady(r.Context(), now.Slug)
		if err != nil {
			slog.Error("whether an Organization is used cannot be read; it is not closed", "tenant_id", id, "error", err)
			respond.Error(w, http.StatusServiceUnavailable, "the Applications of the Organization cannot be read, try again")
			return now, false
		}
		now.Applications = ready
	}
	now.Closes = now.Status == statusDeleted || neverRan(now.Status) && len(now.Applications) == 0
	return now, true
}

// closeUnlaunched decides on the record as it is at the moment of the write, as
// a launch does, so one of the two wins: a launch that was written first keeps
// the Organization, and after the closure none is written any more. The cluster
// is asked before the write, and the write counts only for the launch it was
// asked about.
func (h *Handler) closeUnlaunched(w http.ResponseWriter, r *http.Request, s recordChanger, id string) {
	now, ok := h.lookAtUnlaunched(w, r, s, id)
	if !ok {
		return
	}
	if len(now.Applications) > 0 {
		respond.JSON(w, http.StatusConflict, map[string]any{
			"error": "the Organization has Applications that are ready", "status": now.Status, "applications": now.Applications})
		return
	}
	var status string
	t, refused := changeOrganization(w, r, s, id, "tenant not found", "failed to close the Organization",
		func(t *store.Tenant) error {
			status = t.Status
			switch {
			case status == statusDeleted:
			case !neverRan(status):
				return errRuns
			case status != now.Status || t.LaunchRun != now.run:
				return errChanged
			}
			t.Status, t.PaidBack = statusDeleted, true
			return nil
		})
	switch {
	case errors.Is(refused, errChanged):
		respond.Error(w, http.StatusServiceUnavailable, refused.Error())
	case refused != nil:
		respond.JSON(w, http.StatusConflict, map[string]string{"error": refused.Error(), "status": status})
	case t == nil: // answered
	default:
		// Whatever a launch left behind goes with this event. Billing asks again
		// until it is out.
		if err := tenantDeleted(context.WithoutCancel(r.Context()), h.Producer, t); err != nil {
			slog.Error("the removal of an Organization that is paid back is not announced; billing asks again", "tenant_id", id, "error", err)
			respond.Error(w, http.StatusServiceUnavailable, "the removal could not be announced, try again")
			return
		}
		slog.Info("an Organization was closed because its order is paid back", "tenant_id", id, "from", status)
		respond.JSON(w, http.StatusOK, map[string]string{"status": t.Status})
	}
}

// applicationsReady asks the provisioning service, which alone reads the
// cluster's pods, what of the Organization is ready now. The call carries this
// service's own projected token. Everything but a clear answer is an error.
func (h *Handler) applicationsReady(ctx context.Context, slug string) ([]string, error) {
	if h.ProvisioningURL == "" {
		return nil, errors.New("provisioning URL not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	path := "/provisioning/internal/organizations/" + url.PathEscape(slug) + "/ready-applications"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.ProvisioningURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	token, err := os.ReadFile(h.ProvisioningTokenFile)
	if err != nil {
		return nil, fmt.Errorf("no service-account token for provisioning: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		Applications []string `json:"applications"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer)
	if resp.StatusCode != http.StatusOK || err != nil || answer.Applications == nil {
		return nil, fmt.Errorf("provisioning %s returned %d without a clear answer", path, resp.StatusCode)
	}
	return answer.Applications, nil
}

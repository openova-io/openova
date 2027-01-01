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
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// The routes of a customer's erasure (BSS-623). The saga is described in
// store/erasure.go.

// maxErasureBody bounds the body of the two writes: a few short fields each.
const maxErasureBody = 16 << 10

// erasureForbidden is the refusal of every erasure route.
const erasureForbidden = "only a sovereign-admin or a superadmin may erase a customer, read the report or set the keeping time"

func mayErase(r *http.Request) bool {
	role := middleware.RoleFromContext(r.Context())
	return role == "superadmin" || role == "sovereign-admin"
}

// decodeErasureBody reads exactly one JSON object with known fields.
func decodeErasureBody(w http.ResponseWriter, r *http.Request, into any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxErasureBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("more than one JSON value")
	}
	return nil
}

// GetErasureSettings serves GET /billing/admin/erasure-settings: how long
// this Sovereign keeps the records of a purchase, null while not recorded.
func (h *Handler) GetErasureSettings(w http.ResponseWriter, r *http.Request) {
	if !mayErase(r) {
		respond.Error(w, http.StatusForbidden, erasureForbidden)
		return
	}
	months, err := h.Store.PurchaseRecordsKeepMonths(r.Context())
	if err != nil {
		slog.Error("erasure: read keeping time", "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to load the keeping time")
		return
	}
	respond.OK(w, map[string]*int{"purchase_records_keep_months": months})
}

// PutErasureSettings serves PUT /billing/admin/erasure-settings.
func (h *Handler) PutErasureSettings(w http.ResponseWriter, r *http.Request) {
	if !mayErase(r) {
		respond.Error(w, http.StatusForbidden, erasureForbidden)
		return
	}
	var in struct {
		Months *int `json:"purchase_records_keep_months"`
	}
	if err := decodeErasureBody(w, r, &in); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if in.Months == nil || *in.Months < store.MinPurchaseRecordsKeepMonths || *in.Months > store.MaxPurchaseRecordsKeepMonths {
		respond.Error(w, http.StatusBadRequest, fmt.Sprintf("purchase_records_keep_months must be a whole number of months from %d to %d",
			store.MinPurchaseRecordsKeepMonths, store.MaxPurchaseRecordsKeepMonths))
		return
	}
	if err := h.Store.SetPurchaseRecordsKeepMonths(r.Context(), *in.Months); err != nil {
		slog.Error("erasure: set keeping time", "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to save the keeping time")
		return
	}
	respond.OK(w, map[string]*int{"purchase_records_keep_months": in.Months})
}

// RequestErasure serves POST /billing/admin/erasures. It answers 202 with the
// report as it stands: the services answer after it. Whether the person still
// owns an Organization is asked before anything is written, and no answer to
// that question refuses the erasure.
func (h *Handler) RequestErasure(w http.ResponseWriter, r *http.Request) {
	if !mayErase(r) {
		respond.Error(w, http.StatusForbidden, erasureForbidden)
		return
	}
	var in struct {
		UserID string   `json:"user_id"`
		Phones []string `json:"phones"` // E.164; what the person is reached at beside the mail address
		Names  []string `json:"names"`  // as they may stand inside a notice to somebody else
	}
	if err := decodeErasureBody(w, r, &in); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	userID := strings.TrimSpace(in.UserID)
	if userID == "" {
		respond.Error(w, http.StatusBadRequest, "user_id is required")
		return
	}
	details := store.ErasureDetails{Phones: in.Phones, Names: in.Names}
	if err := details.Check(); err != nil {
		respond.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	owned, err := h.ownedOrganizations(r.Context(), userID)
	if err != nil {
		slog.Error("erasure: read the person's Organizations", "error", err)
		respond.Error(w, http.StatusServiceUnavailable,
			"nothing was erased: it could not be checked whether this person still owns an Organization; try again")
		return
	}
	if len(owned) > 0 {
		respond.Error(w, http.StatusConflict,
			"nothing was erased: this person still owns the Organization "+strings.Join(owned, ", ")+
				"; delete it or give it another owner first")
		return
	}

	details.NotInstalled = h.ErasureOptional.NotInstalled(r.Context())
	report, err := h.Store.RequestErasure(r.Context(), userID, middleware.UserIDFromContext(r.Context()), details)
	switch {
	case errors.Is(err, store.ErrErasureNoCustomer):
		respond.Error(w, http.StatusNotFound, "no customer has this user id")
	case errors.Is(err, store.ErrErasureNoAddress):
		respond.Error(w, http.StatusConflict,
			"nothing was erased: this customer has no mail address on record, so the services cannot find its rows")
	case errors.Is(err, store.ErrErasureKeepingTimeUnset):
		respond.Error(w, http.StatusConflict,
			"nothing was erased: record first how long this Sovereign keeps the records of a purchase (purchase_records_keep_months)")
	case errors.Is(err, store.ErrErasureFinished):
		respond.Error(w, http.StatusConflict,
			"nothing was changed: every service has answered this erasure, so a telephone number or a name can no longer be added to it")
	case errors.Is(err, store.ErrErasureTooMany):
		respond.Error(w, http.StatusConflict,
			"nothing was changed: one erasure looks for at most 100 telephone numbers and 100 names")
	case err != nil:
		slog.Error("erasure: request", "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to record the erasure")
	default:
		slog.Info("erasure requested", "erasure_id", report.ID, "complete", report.Complete)
		respond.JSON(w, http.StatusAccepted, report)
	}
}

// GetErasure serves GET /billing/admin/erasures/{id}: the report.
func (h *Handler) GetErasure(w http.ResponseWriter, r *http.Request) {
	if !mayErase(r) {
		respond.Error(w, http.StatusForbidden, erasureForbidden)
		return
	}
	report, err := h.Store.GetErasure(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrErasureUnknown) {
		respond.Error(w, http.StatusNotFound, "no erasure has this id")
		return
	}
	if err != nil {
		slog.Error("erasure: read report", "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to load the report")
		return
	}
	respond.OK(w, report)
}

// ownedOrganizations returns the names of the Organizations the user still
// owns. Every doubt is an error: a wrong "none" would erase the owner of a
// running Organization.
func (h *Handler) ownedOrganizations(ctx context.Context, userID string) ([]string, error) {
	if h.TenantURL == "" {
		return nil, errors.New("the address of the Organization service is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		h.TenantURL+"/internal/users/"+url.PathEscape(userID)+"/organizations", nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	resp, err := h.callTenant(req)
	if err != nil {
		return nil, fmt.Errorf("ask the Organization service: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the Organization service answered %d", resp.StatusCode)
	}
	var body struct {
		Organizations *[]struct {
			ID   string `json:"id"`
			Slug string `json:"slug"`
		} `json:"organizations"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("read the Organization service's answer: %w", err)
	}
	if body.Organizations == nil {
		return nil, errors.New("the Organization service's answer holds no list")
	}
	names := make([]string, 0, len(*body.Organizations))
	for _, o := range *body.Organizations {
		name := o.Slug
		if name == "" {
			name = o.ID
		}
		names = append(names, name)
	}
	return names, nil
}

// ErasureConsumer writes the services' answers into the report.
type ErasureConsumer struct {
	Store *store.Store
}

// Start consumes store.ErasureAnsweredSubject until ctx ends.
func (c *ErasureConsumer) Start(ctx context.Context, consumer events.BrokerSubscriber) error {
	return consumer.Subscribe(ctx, func(event *events.Event) error { return c.handle(ctx, event) })
}

// handle records one answer. A repeated delivery changes nothing. An answer
// that can never be recorded is logged and dropped, and its service stays
// missing in the report; a failed write is an error, so the bus delivers the
// answer again.
func (c *ErasureConsumer) handle(ctx context.Context, event *events.Event) error {
	var a store.ErasureAnswer
	if err := json.Unmarshal(event.Data, &a); err != nil {
		slog.Error("erasure answer dropped: malformed", "event_id", event.ID, "error", err)
		return nil
	}
	if a.ErasureID == "" || a.Service == "" || a.Removed == nil || a.Kept == nil {
		slog.Error("erasure answer dropped: a required field is absent", "event_id", event.ID, "erasure_id", a.ErasureID, "service", a.Service)
		return nil
	}
	for _, k := range a.Kept {
		if k.Reason == "" {
			slog.Error("erasure answer dropped: a kept record has no reason", "erasure_id", a.ErasureID, "service", a.Service, "what", k.What)
			return nil
		}
	}
	err := c.Store.RecordErasureAnswer(ctx, a)
	if errors.Is(err, store.ErrErasureUnknown) {
		slog.Error("erasure answer dropped: unknown erasure", "erasure_id", a.ErasureID, "service", a.Service)
		return nil
	}
	return err
}

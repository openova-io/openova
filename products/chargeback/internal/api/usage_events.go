package api

import (
	"net/http"
	"strconv"

	"github.com/openova-io/openova/products/chargeback/internal/access"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The received model usage events (BSS-131): how one event was booked, and
// the events the engine holds because it cannot book them yet. A held event
// is shown with the sentence of its reason, which says what clears it; a
// booked SKU without a price item in the source's book is listed as
// unpriced, never as zero.

// usageEventDoc is one event as the API shows it.
type usageEventDoc struct {
	store.UsageEvent
	// ReasonText is the sentence of Reason: why the event, or a measure of
	// it, is not booked, and what books it.
	ReasonText string `json:"reason_text,omitempty"`
	// Unpriced are the booked SKUs the source's price book has no item for
	// (all of them without a book). Set on the single event when it has a
	// source and a booked line, and then always: [] says all are priced.
	Unpriced *[]string `json:"unpriced_skus,omitempty"`
}

func newUsageEventDoc(e store.UsageEvent) usageEventDoc {
	return usageEventDoc{UsageEvent: e, ReasonText: store.HoldSentence[e.Reason]}
}

// usageEvent — GET /api/v1/usage-events/{id}?source=: one event by its
// CloudEvents id and, when two sources used the id, its source.
func (h *Handler) usageEvent(w http.ResponseWriter, r *http.Request) {
	s, ok := h.requireCrossCustomer(w, r, access.MeteringRead)
	if !ok {
		return
	}
	e, err := h.Store.GetUsageEvent(r.Context(), s.Scope(), r.URL.Query().Get("source"), r.PathValue("id"))
	if err != nil {
		storeErr(w, err)
		return
	}
	doc := newUsageEventDoc(e)
	if doc.Unpriced, err = h.unpricedSKUs(r, s.Scope(), e); err != nil {
		storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

// unpricedSKUs lists the event's booked SKUs its source's book does not
// price; nil when the event has no source or no booked line.
func (h *Handler) unpricedSKUs(r *http.Request, scope store.Scope, e store.UsageEvent) (*[]string, error) {
	var booked []string
	for _, l := range e.Lines {
		if l.State == store.UsageEventBooked && l.SKU != "" {
			booked = append(booked, l.SKU)
		}
	}
	if len(booked) == 0 || e.SourceID == "" {
		return nil, nil
	}
	src, err := h.Store.GetSource(r.Context(), scope, e.SourceID)
	if err != nil {
		return nil, err
	}
	priced := map[string]bool{}
	if src.PriceBookID != nil && *src.PriceBookID != "" {
		items, err := h.Store.ListPriceItems(r.Context(), *src.PriceBookID)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			priced[it.SKU] = true
		}
	}
	out := []string{}
	for _, sku := range booked {
		if !priced[sku] {
			out = append(out, sku)
		}
	}
	return &out, nil
}

// usageEvents — GET /api/v1/usage-events?reason=&limit=: the events with a
// held part, newest first, with the sentence of every reason.
func (h *Handler) usageEvents(w http.ResponseWriter, r *http.Request) {
	s, ok := h.requireCrossCustomer(w, r, access.MeteringRead)
	if !ok {
		return
	}
	q := r.URL.Query()
	reason := q.Get("reason")
	if _, known := store.HoldSentence[reason]; reason != "" && !known {
		writeErr(w, http.StatusBadRequest, "reason must be one of the hold reasons: bad-event, unknown-kind, in-future, unknown-organization, source-disabled, unknown-meter")
		return
	}
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			writeErr(w, http.StatusBadRequest, "limit must be a whole number from 1 to 500")
			return
		}
		limit = n
	}
	events, err := h.Store.ListHeldUsageEvents(r.Context(), s.Scope(), reason, limit)
	if err != nil {
		storeErr(w, err)
		return
	}
	docs := make([]usageEventDoc, 0, len(events))
	for _, e := range events {
		docs = append(docs, newUsageEventDoc(e))
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": docs, "reasons": store.HoldSentence})
}

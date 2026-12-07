package api

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/access"
	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/sourcekind"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// purgeExcluded removes the usage a source collected for resources its scope
// token now excludes (#6867). Setting a scope stops NEW records for the
// excluded resources, but the hours collected before the scope existed stay
// in the ledger and on every explorer view and draft statement — measured on
// hw307, the bastion's EIP still carried 225 OMR for 1–3 September after
// #6859 had scoped the source. This is the operator's explicit, audited way
// to take those hours off the bill.
//
// The excluded set is recomputed from the source's inventory by the source
// kind's own collector (its PurgeSource), with the scope rule that collector
// applies while collecting, so the purge can never disagree with what the
// collector keeps. Operator-only; the customer never rewrites its ledger.
func (h *Handler) purgeExcluded(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireSovereign(w, r, access.CustomersManage); !ok {
		return
	}
	src, err := h.Store.GetSource(r.Context(), store.OperatorScope, r.PathValue("id"))
	if err != nil {
		storeErr(w, err)
		return
	}
	c, _ := collector.Get(src.Kind)
	purger, ok := c.(collector.Purger)
	if !ok {
		writeErr(w, http.StatusBadRequest, "a source of kind "+src.Kind+" has no scope to purge")
		return
	}
	items, err := h.Store.ListInventory(r.Context(), src.ID)
	if err != nil {
		storeErr(w, err)
		return
	}
	req := &sourcekind.Purge{ScopeToken: src.ScopeToken, Inventory: items}
	if err := purger.PurgeSource(sourcekind.WithPurge(r.Context(), req), collectorSource(src)); err != nil {
		if errors.Is(err, sourcekind.ErrNoScope) {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		slog.Error("purge excluded", "source", src.ID, "error", err)
		writeErr(w, http.StatusInternalServerError, "the excluded resources could not be computed: "+err.Error())
		return
	}
	ids := req.Excluded
	deleted, err := h.Store.DeleteUsageForResources(r.Context(), src.ID, ids)
	if err != nil {
		storeErr(w, err)
		return
	}
	// The excluded resources are gone from this customer's view: mark them
	// deleted in the inventory so the resources page and the recommendations
	// stop listing them (the collector keeps them marked on every pass).
	now := h.Now()
	for _, id := range ids {
		at := now
		if err := h.Store.SetInventoryBounds(r.Context(), src.ID, id, nil, &at); err != nil {
			storeErr(w, err)
			return
		}
	}
	h.audit(r, &src.CustomerID, "source.purge_excluded", map[string]any{"source_id": src.ID, "scope_token": src.ScopeToken, "resources": len(ids), "usage_records_deleted": deleted})
	writeJSON(w, http.StatusOK, map[string]any{
		"source_id":             src.ID,
		"scope_token":           src.ScopeToken,
		"excluded_resources":    ids,
		"usage_records_deleted": deleted,
		"at":                    now.UTC().Format(time.RFC3339),
	})
}

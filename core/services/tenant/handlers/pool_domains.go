package handlers

import "github.com/openova-io/openova/core/services/tenant/store"

// addressRefusal says why the address of an Organization that is not paid yet
// can no longer be made as sold, "" when it can: the pool may have changed
// between the order and its payment. An Organization that was launched has its
// address and is never refused.
func (h *Handler) addressRefusal(t *store.Tenant) string {
	if t.Status != statusPendingPayment {
		return ""
	}
	if _, err := h.Pool.Resolve(t.ParentDomain); err != nil {
		return err.Error()
	}
	return ""
}

// domainOffered reports whether the pool still offers the domain.
func (h *Handler) domainOffered(domain string) bool {
	_, err := h.Pool.Resolve(domain)
	return err == nil
}

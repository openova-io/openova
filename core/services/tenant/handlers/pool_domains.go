package handlers

import (
	"github.com/openova-io/openova/core/services/shared/orgslug"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// addressRefusal says why the address of an Organization that is not paid yet
// can no longer be made as sold, "" when it can: the pool and the names the
// platform keeps (orgslug) may have changed between the order and its payment. An Organization that was launched has its
// address and is never refused.
func (h *Handler) addressRefusal(t *store.Tenant) string {
	if t.Status != statusPendingPayment {
		return ""
	}
	domain, err := h.Pool.Resolve(t.ParentDomain)
	if err != nil {
		return err.Error()
	}
	return orgslug.Refusal(t.Slug, domain, h.SovereignFQDN, h.Pool...)
}

// domainOffered reports whether the pool still offers the domain.
func (h *Handler) domainOffered(domain string) bool {
	_, err := h.Pool.Resolve(domain)
	return err == nil
}

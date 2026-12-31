package handlers

import (
	"fmt"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// slugTaken is the reason for a name that another Organization holds.
const slugTaken = "slug is already taken"

// takenSlugRefusal decides an order for a name that already has a record. ""
// means the caller takes up his own unpaid order again: the payment failed, or
// he went back and changed the cart. Anything else is the reason to refuse.
//
// The domain of an unpaid order is never changed: its payment page may still be
// open, and what is paid there was sold under the first address. offered says
// whether a domain is still in the pool: one that is not is never advised, and
// an old order may name none. The storefront says the same (heldUnder and its
// neighbours in core/marketplace/src/lib/address.ts).
func takenSlugRefusal(holder *store.Tenant, userID, parentDomain string, deferred bool, offered func(domain string) bool) string {
	if holder == nil || !deferred || holder.OwnerID != userID || holder.Status != statusPendingPayment {
		return slugTaken
	}
	if holder.ParentDomain != parentDomain {
		if holder.ParentDomain == "" {
			return fmt.Sprintf("You already hold %q from an order that is not paid yet and names no domain. Choose another name.", holder.Slug)
		}
		if !offered(holder.ParentDomain) {
			return fmt.Sprintf("You already hold %q from an order that is not paid yet, under a domain that is no longer offered. Choose another name.",
				holder.Slug)
		}
		return fmt.Sprintf("You already hold %q under %q from an order that is not paid yet. Choose %q again, or another name.",
			holder.Slug, holder.ParentDomain, holder.ParentDomain)
	}
	return ""
}

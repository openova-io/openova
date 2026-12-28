package handlers

import (
	"fmt"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// slugTaken is the reason for a name that another Organization holds.
const slugTaken = "slug is already taken"

// orderPaid is the reason for a name whose own order is paid and not set up
// yet: a second order would be paid a second time.
const orderPaid = "You already paid for %q and it is not set up yet. Please do not order it again: write to support, they can start the setup again."

// takenSlugRefusal decides an order for a name that already has a record. ""
// means the caller takes up his own unpaid order again: the payment failed, or
// he went back and changed the cart. Anything else is the reason to refuse.
//
// The domain of an unpaid order is never changed: its payment page may still be
// open, and what is paid there was sold under the first address. offered says
// whether a domain is still in the pool: one that is not is never advised.
func takenSlugRefusal(holder *store.Tenant, userID, parentDomain string, deferred bool, offered func(domain string) bool) string {
	if holder == nil || !deferred || holder.OwnerID != userID || holder.Status != statusPendingPayment {
		return slugTaken
	}
	if holder.LaunchGivenUp {
		return fmt.Sprintf(orderPaid, holder.Slug)
	}
	if holder.ParentDomain != parentDomain {
		if holder.ParentDomain == "" || !offered(holder.ParentDomain) {
			return fmt.Sprintf("You already hold %q from an order that is not paid yet, under a domain that is no longer offered. Choose another name.",
				holder.Slug)
		}
		return fmt.Sprintf("You already hold %q under %q from an order that is not paid yet. Choose %q again, or another name.",
			holder.Slug, holder.ParentDomain, holder.ParentDomain)
	}
	return ""
}

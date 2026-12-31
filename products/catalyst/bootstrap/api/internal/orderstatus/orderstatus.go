// Package orderstatus reads the status words of the billing service's orders
// for the sovereign-admin's pages.
package orderstatus

// PaidBack is billing's status of an order whose amount the customer has back.
// Such an order is no revenue.
const PaidBack = "refunded"

// Shown collapses the billing service's order status vocabulary onto the four
// buckets the orders page renders (pending / completed / failed / cancelled).
// The billing store uses "paid"/"settled"/"complete" for finished orders;
// those are "completed", so the green pill renders. An unknown word is
// "pending".
func Shown(status string) string {
	switch status {
	case "completed", "complete", "paid", "settled", "succeeded":
		return "completed"
	case "failed", "error":
		return "failed"
	case "cancelled", "canceled", "void", PaidBack:
		return "cancelled"
	default:
		return "pending"
	}
}

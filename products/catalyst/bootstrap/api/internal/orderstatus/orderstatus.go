// Package orderstatus reads the status words of the billing service's orders
// for the sovereign-admin's pages.
package orderstatus

// PaidBack is billing's status of an order whose amount the customer has back.
// Such an order is no revenue.
const PaidBack = "refunded"

// BilledMarks are billing's marks on a paid order that needs a person's look.
type BilledMarks struct {
	// LaunchWaits: its Organization is not launched yet.
	LaunchWaits bool `json:"launch_waits"`
	// DeletedAfterLaunch: its Organization was deleted after its launch.
	DeletedAfterLaunch bool `json:"deleted_after_launch"`
	// PayingBack: its pay-back began and the money has not moved yet.
	PayingBack bool `json:"paying_back"`
	// ChangeFailure: why a paid change of a running Organization is not in
	// force; empty on every other order.
	ChangeFailure string `json:"change_failure"`
}

// Marks are BilledMarks under the names the orders page reads.
type Marks struct {
	LaunchWaits        bool   `json:"launchWaits"`
	DeletedAfterLaunch bool   `json:"deletedAfterLaunch"`
	PayingBack         bool   `json:"payingBack"`
	ChangeFailure      string `json:"changeFailure,omitempty"`
}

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

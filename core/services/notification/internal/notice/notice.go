// Package notice holds the words every other package of the notification
// service shares: a notice, its recipient, its states and its reasons. It
// imports no other package of the service (ADR-0044).
package notice

import (
	"encoding/json"
	"errors"
	"time"
)

// ErrNotBuilt is what an empty constructor's methods answer until their work
// package fills them. The last work package removes it.
var ErrNotBuilt = errors.New("notification: not built")

// State is where a notice stands (ADR-0044, the HTTP contract).
type State string

// The four states. Delivered is set by delivery reports only. Sent ends the
// attempts of this service, but not the notice: a report can still turn it into
// Delivered or Failed, and a mail that comes back turns Delivered into Failed.
const (
	Queued    State = "queued"
	Sent      State = "sent"
	Delivered State = "delivered"
	Failed    State = "failed"
)

// Final says that no further attempt to send is made.
func (s State) Final() bool { return s != Queued }

// Delivery says what is known of a notice in the state Sent.
type Delivery string

// Accepted: the mail server took the notice, and nothing else is known.
// Waiting: the mail server reported that it could not hand it on yet and tries
// again.
const (
	Accepted Delivery = "accepted"
	Waiting  Delivery = "waiting"
)

// Reason says why a notice failed.
type Reason string

// The reasons of Failed, exactly the contract's.
const (
	RecipientRefused    Reason = "recipient-refused"
	RecipientSuppressed Reason = "recipient-suppressed"
	Expired             Reason = "expired"
	ChannelUnavailable  Reason = "channel-unavailable"
)

// Recipient is who a notice is for. It never reaches a log, an event or an
// error text.
type Recipient struct {
	Mail  string `json:"mail,omitempty"`
	Phone string `json:"phone,omitempty"` // E.164
}

// Request is the body of POST /v1/notices.
type Request struct {
	Notice    string                     `json:"notice"`
	To        Recipient                  `json:"to"`
	Language  string                     `json:"language,omitempty"` // BCP 47
	Values    map[string]json.RawMessage `json:"values"`
	ExpiresAt *time.Time                 `json:"expiresAt,omitempty"`
}

// Status is the answer of POST /v1/notices and GET /v1/notices/{id}.
type Status struct {
	ID        string    `json:"id"`
	State     State     `json:"state"`
	Delivery  Delivery  `json:"delivery,omitempty"` // of Sent only
	Channel   string    `json:"channel,omitempty"`
	Reason    Reason    `json:"reason,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// Package channel is the port between the dispatcher and a way to reach a
// person (ADR-0044 N6). Each adapter lives in its own sub-package and keeps
// its provider's words to itself.
package channel

import (
	"context"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

// Message is one notice on its way out. Its values are in the clear: it lives
// in memory for the length of one attempt and is never logged.
type Message struct {
	NoticeID   string // also the idempotency key of the hop to a parent
	CallerID   string // the caller as the service itself identified it
	Account    string // the identity of the caller's service account, see caller.Caller
	CallerName string // the registered display name of the caller
	Operator   string // the domain the channel sends from; set by the channel
	Request    notice.Request
	Texts      Renderer // the product's own notice type; nil means the catalogue
}

// Rendered is the text of a message on one channel.
type Rendered struct {
	Subject string // never holds a credential value
	Text    string
	HTML    string
}

// Result is what an accepted attempt reached: Sent, or Queued when a parent
// took the notice and has not sent it yet.
type Result struct {
	State       notice.State
	ProviderRef string // the provider's own id of the message
}

// Channel is one way to reach a person.
type Channel interface {
	// Name is the channel's name in Status.Channel, for example "mail".
	Name() string
	// Carries says whether the channel can reach this recipient.
	Carries(to notice.Recipient) bool
	// Render makes the text. The adapter "parent" returns an empty Rendered:
	// the parent renders.
	Render(ctx context.Context, m Message) (Rendered, error)
	// Send makes one attempt. It returns *Refusal when trying again is
	// pointless, *Later when the other side names a time, and any other error
	// for a temporary failure.
	Send(ctx context.Context, m Message, r Rendered) (Result, error)
}

// Renderer turns a notice into text for one channel: the catalogue, or the one
// type a product registered.
type Renderer interface {
	Render(channel string, m Message) (Rendered, error)
}

// Refusal ends a notice as failed. Its text names the reason, never the
// recipient, a value or the provider's sentence.
type Refusal struct {
	Reason notice.Reason
}

func (r *Refusal) Error() string { return "notification: refused: " + string(r.Reason) }

// Later is a temporary failure with the earliest time of the next attempt.
type Later struct {
	After time.Duration
}

func (l *Later) Error() string { return "notification: try later" }

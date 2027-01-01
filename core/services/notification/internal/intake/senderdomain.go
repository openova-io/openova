package intake

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/senderdomain"
)

// SenderDomains is the registry of the domains products send from. Every method
// works on the domain of the caller it is given and on no other.
type SenderDomains interface {
	Put(ctx context.Context, c caller.Caller, domain string) (senderdomain.Status, error)
	NewKey(ctx context.Context, c caller.Caller) (senderdomain.Status, error)
	Get(ctx context.Context, c caller.Caller) (senderdomain.Status, error)
	Remove(ctx context.Context, c caller.Caller) error
}

// putDomain names the sender domain of this product. The answer holds the DNS
// records to publish.
func (h handler) putDomain(w http.ResponseWriter, r *http.Request, who caller.Caller) (senderdomain.Status, error) {
	var body struct {
		Domain string `json:"domain"`
	}
	if err := registration(w, r, who, &body); err != nil {
		return senderdomain.Status{}, err
	}
	status, err := h.SenderDomains.Put(r.Context(), who, body.Domain)
	return status, refusedDomain(err)
}

// nextKey asks for the next signing key of this product's domain. The body is
// empty: there is nothing to choose.
func (h handler) nextKey(_ http.ResponseWriter, r *http.Request, who caller.Caller) (senderdomain.Status, error) {
	if who.Kind != caller.Organization {
		return senderdomain.Status{}, refused(caller.ErrForbidden)
	}
	status, err := h.SenderDomains.NewKey(r.Context(), who)
	return status, refusedDomain(err)
}

func (h handler) domain(_ http.ResponseWriter, r *http.Request, who caller.Caller) (senderdomain.Status, error) {
	if who.Kind != caller.Organization {
		return senderdomain.Status{}, refused(caller.ErrForbidden)
	}
	status, err := h.SenderDomains.Get(r.Context(), who)
	return status, refusedDomain(err)
}

func (h handler) removeDomain(_ http.ResponseWriter, r *http.Request, who caller.Caller) (struct{}, error) {
	if who.Kind != caller.Organization {
		return struct{}{}, refused(caller.ErrForbidden)
	}
	return struct{}{}, refusedDomain(h.SenderDomains.Remove(r.Context(), who))
}

func refusedDomain(err error) error {
	var waits senderdomain.KeyWaitsError
	switch {
	case errors.Is(err, senderdomain.ErrNotFound):
		return &failure{status: http.StatusNotFound, code: "not-found", text: "This caller has no sender domain."}
	case errors.Is(err, senderdomain.ErrInvalid):
		return invalid("invalid-registration", "domain must be a public domain name of at most 200 bytes, in ASCII.")
	case errors.Is(err, senderdomain.ErrReserved):
		return invalid("invalid-registration", "domain is one of the environment's own, or lies above or below one.")
	case errors.As(err, &waits):
		return &failure{status: http.StatusConflict, code: "key-change-waits",
			text: "A key change is under way since " + waits.Since.Format(time.RFC3339) + ". Publish the record in nextKey, or wait until it is read."}
	case errors.Is(err, senderdomain.ErrTooSoon):
		return &failure{status: http.StatusTooManyRequests, after: senderdomain.KeyPause, code: "quota-exceeded",
			text: "This Organization asked for a key of a sender domain a moment ago."}
	}
	return refused(err)
}

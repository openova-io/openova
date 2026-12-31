package openova

// BSS-623: the engine's answer to the erasure of a customer. Billing starts
// an erasure and publishes catalyst.erasure.requested.v1; every service
// erases its own rows and answers catalyst.erasure.answered.v1 through its
// outbox. The store does both in one transaction.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"

	"github.com/openova-io/openova/products/chargeback/internal/bus"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

const (
	// ErasureRequestedSubject is the subject billing asks an erasure on.
	ErasureRequestedSubject = "catalyst.erasure.requested.v1"
	// ErasureRequestedDurable is the durable consumer of the subject.
	ErasureRequestedDurable = "chargeback-erasure"
)

var (
	erasureDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)
	erasureID     = regexp.MustCompile(`^[0-9a-f-]{36}$`)
)

// erasureRequestedWire holds every field as a pointer so a missing field is
// told apart from an empty one.
type erasureRequestedWire struct {
	ErasureID     *string `json:"erasureId"`
	UserID        *string `json:"userId"`
	AddressDigest *string `json:"addressDigest"`
	KeepMonths    *int    `json:"keepMonths"`
}

// DecodeErasureRequested reads the data of an event as the contract states
// it. A field the contract adds later on v1 is accepted and ignored.
func DecodeErasureRequested(data []byte) (store.ErasureRequest, error) {
	var w erasureRequestedWire
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&w); err != nil {
		return store.ErasureRequest{}, fmt.Errorf("erasure requested: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return store.ErasureRequest{}, errors.New("erasure requested: data follows the event")
	}
	switch {
	case w.ErasureID == nil || !erasureID.MatchString(*w.ErasureID):
		return store.ErasureRequest{}, errors.New("erasure requested: erasureId is missing or not an id")
	case w.UserID == nil || *w.UserID == "":
		return store.ErasureRequest{}, errors.New("erasure requested: userId is missing")
	case w.AddressDigest == nil || !erasureDigest.MatchString(*w.AddressDigest):
		return store.ErasureRequest{}, errors.New("erasure requested: addressDigest is missing or not a digest")
	case w.KeepMonths == nil || *w.KeepMonths < 1:
		return store.ErasureRequest{}, errors.New("erasure requested: keepMonths is missing or below one")
	}
	return store.ErasureRequest{ID: *w.ErasureID, AddressDigest: *w.AddressDigest, KeepMonths: *w.KeepMonths}, nil
}

// CustomerEraser is the part of the store the consumer writes.
type CustomerEraser interface {
	EraseCustomer(ctx context.Context, req store.ErasureRequest) error
}

// ErasureRequestedHandler erases each request of a batch and returns the
// messages that are done. A request the store could not finish stays
// unacknowledged: the bus delivers it again and the report names the engine
// as missing until then.
func ErasureRequestedHandler(e CustomerEraser) func(context.Context, []bus.Message) []int {
	return func(ctx context.Context, batch []bus.Message) []int {
		var ack []int
		for i, m := range batch {
			req, err := DecodeErasureRequested(m.Data)
			if err != nil {
				slog.Error("erasure requested: malformed event acknowledged and dropped", "event", m.ID, "source", m.Source, "error", err)
				ack = append(ack, i)
				continue
			}
			if err := e.EraseCustomer(ctx, req); err != nil {
				slog.Warn("erasure requested: not erased; the bus delivers it again", "erasure", req.ID, "error", err)
				continue
			}
			ack = append(ack, i)
		}
		return ack
	}
}

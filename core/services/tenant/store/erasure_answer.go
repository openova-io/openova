package store

import (
	"context"
	"crypto/sha256"
	"time"

	"github.com/openova-io/openova/core/services/shared/outbox"
)

// ErasureAnsweredSubject takes the answers of the services to a person's
// erasure, docs/contracts/C3-event-subjects.yaml.
const ErasureAnsweredSubject = "catalyst.erasure.answered.v1"

// SendErasureAnswer sends the answer of service to the erasure erasureID. It
// writes no outbox row, which the document database could not hold: the request
// comes again until the bus has taken the answer. The id is the same at each
// repeat, so that the bus takes it once.
func SendErasureAnswer(ctx context.Context, to outbox.Publisher, source, service, erasureID string, answer []byte) error {
	sum := sha256.Sum256([]byte(erasureID + "/" + service))
	id := outbox.EncodeID([16]byte(sum[:16]))
	body, err := outbox.Encode(outbox.Event{ID: id, Subject: ErasureAnsweredSubject, Payload: answer, CreatedAt: time.Now()}, source)
	if err != nil {
		return err
	}
	return to.PublishRaw(ctx, ErasureAnsweredSubject, id, body)
}

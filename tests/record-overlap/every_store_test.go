package recordoverlap

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
	"github.com/openova-io/openova/core/services/tenant/store/storetest"
)

// sentTypes is a broker that takes every event and keeps its type.
type sentTypes struct {
	mu    sync.Mutex
	types []string
}

func (b *sentTypes) Publish(_ context.Context, _ string, e *events.Event) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.types = append(b.types, e.Type)
	return nil
}

func (*sentTypes) Close() {}

// The documents pass the same tests as the store that the Organizations move
// into: what a caller can see of the two is the same.
func TestTheDocumentsPassTheTestsOfEveryStore(t *testing.T) {
	storetest.Run(t, func(t *testing.T) storetest.Subject {
		s, broker := store.New(client, newDatabase(t)), &sentTypes{}
		return storetest.Subject{
			Organizations: s.Organizations(broker),
			SetClock:      s.SetClock,
			Pause:         func() { time.Sleep(3 * time.Millisecond) },
			Sent: func(*testing.T) []string {
				broker.mu.Lock()
				defer broker.mu.Unlock()
				return slices.Clone(broker.types)
			},
		}
	})
}

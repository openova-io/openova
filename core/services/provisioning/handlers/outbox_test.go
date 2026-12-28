// outbox_test.go — an outboxStore in memory over the stand-ins of the
// Provisions and the Jobs, for the tests that ask what a handler does. What the
// database itself promises is tested on a document store: see real_store_test.go.

package handlers

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
)

type memOutbox struct {
	h        *Handler
	mu       sync.Mutex
	seq      map[string]int64
	incoming map[string]*store.Incoming
	listErrs int // how many more ListOutgoing calls fail
}

// withOutbox gives h the store in memory. It reads h's Jobs and Provisions at
// each call, so a test may still set them.
func withOutbox(h *Handler) *Handler {
	h.Outbox = &memOutbox{h: h, seq: map[string]int64{}, incoming: map[string]*store.Incoming{}}
	return h
}

// runSender runs h's sender until the test ends.
func runSender(t *testing.T, h *Handler) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.RunSender(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func (m *memOutbox) memJobs() *memJobs {
	switch j := m.h.Jobs.(type) {
	case *memJobs:
		return j
	case failingJobs:
		return j.memJobs
	}
	return nil
}

func (m *memOutbox) NextSequence(_ context.Context, org string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq[org]++
	return m.seq[org], nil
}

func (m *memOutbox) ListOutgoing(_ context.Context, org string) ([]store.Pending, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.listErrs > 0 {
		m.listErrs--
		return nil, errors.New("the database is away")
	}
	var out []store.Pending
	add := func(record string, slot store.Slot, e *store.Outgoing) {
		if e != nil && (org == "" || e.Org == org) {
			out = append(out, store.Pending{RecordID: record, Slot: slot, Event: *e})
		}
	}
	if ps, ok := m.h.Provisions.(*memProvisions); ok {
		ps.mu.Lock()
		for _, p := range ps.inflight {
			add(p.ID, store.ProvisionOutgoingStart, p.OutgoingStart)
			add(p.ID, store.ProvisionOutgoingEnd, p.OutgoingEnd)
		}
		ps.mu.Unlock()
	}
	if jobs := m.memJobs(); jobs != nil {
		jobs.mu.Lock()
		for _, j := range jobs.byKey {
			add(j.ID, store.JobOutgoing, j.Outgoing)
		}
		jobs.mu.Unlock()
	}
	for id, in := range m.incoming {
		add(id, store.IncomingAnswer, in.Answer)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Event.Seq < out[k].Event.Seq })
	return out, nil
}

func (m *memOutbox) ClearOutgoing(ctx context.Context, p store.Pending) error {
	switch p.Slot {
	case store.IncomingAnswer:
		m.mu.Lock()
		defer m.mu.Unlock()
		if in := m.incoming[p.RecordID]; in != nil && in.Answer != nil && in.Answer.ID == p.Event.ID {
			in.Answer = nil
		}
		return nil
	case store.JobOutgoing:
		return m.memJobs().ClearOutgoing(ctx, p)
	default:
		return m.h.Provisions.(*memProvisions).ClearOutgoing(ctx, p)
	}
}

func (m *memOutbox) TakeIncoming(_ context.Context, in store.Incoming) (store.Incoming, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old := m.incoming[in.ID]; old != nil {
		return *old, nil
	}
	in.ReceivedAt = time.Now().UTC()
	m.incoming[in.ID] = &in
	return in, nil
}

func (m *memOutbox) EndIncoming(_ context.Context, id string, answer *store.Outgoing) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if in := m.incoming[id]; in != nil && !in.Done {
		now := time.Now().UTC()
		in.Done, in.DoneAt, in.Answer, in.Event = true, &now, answer, nil
	}
	return nil
}

func (m *memOutbox) OpenIncoming(_ context.Context, before time.Time) ([]store.Incoming, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Incoming
	for _, in := range m.incoming {
		if !in.Done && in.ReceivedAt.Before(before) {
			out = append(out, *in)
		}
	}
	return out, nil
}

func (m *memOutbox) ReceivedFor(_ context.Context, org, eventType string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, in := range m.incoming {
		if in.Org == org && in.Type == eventType {
			return true, nil
		}
	}
	return false, nil
}

func (m *memOutbox) ForgetJobs(_ context.Context, before time.Time) (removed int64, _ error) {
	jobs := m.memJobs()
	jobs.mu.Lock()
	defer jobs.mu.Unlock()
	for key, j := range jobs.byKey {
		if (j.Status == "succeeded" || j.Status == "failed") && j.UpdatedAt.Before(before) && j.Outgoing == nil &&
			!strings.HasPrefix(j.IdempotencyKey, store.RefusedJobPrefix) {
			delete(jobs.byKey, key)
			removed++
		}
	}
	return removed, nil
}

func (m *memOutbox) ForgetIncoming(_ context.Context, before time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, in := range m.incoming {
		if in.Done && in.DoneAt.Before(before) && in.Answer == nil {
			delete(m.incoming, id)
		}
	}
	return nil
}

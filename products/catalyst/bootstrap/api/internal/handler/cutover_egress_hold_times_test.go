package handler

import (
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/egresshold"
)

func shortEgressHoldTimes(h *Handler) {
	h.egressHold.Times = egresshold.Times{
		Call: 300 * time.Millisecond, Pause: 50 * time.Millisecond, PauseMax: 100 * time.Millisecond,
		Wait: time.Second, Watch: 50 * time.Millisecond, Next: 400 * time.Millisecond,
	}
}

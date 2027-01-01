package provisioner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ModelKeyEndBounds bounds EndModelKey: Total for all tries together, First
// for the wait after the first try, doubled after each further one.
type ModelKeyEndBounds struct{ Total, First time.Duration }

// modelKeyEnd is atomic for the same reason as modelKeyIssuer.
var modelKeyEnd atomic.Pointer[ModelKeyEndBounds]

func init() { SetModelKeyEndBounds(ModelKeyEndBounds{Total: time.Minute, First: 2 * time.Second}) }

// SetModelKeyEndBounds sets the bounds of EndModelKey and returns the ones before.
func SetModelKeyEndBounds(b ModelKeyEndBounds) *ModelKeyEndBounds { return modelKeyEnd.Swap(&b) }

// EndModelKey ends the virtual key of this Sovereign's model gateway that the
// Sovereign of deployment id was given, as the first act of the end of that
// deployment: before its cloud is destroyed, and before its record is reaped
// (AIP-623). It is best effort within a bound: it tries RevokeModelKey with
// backoff for at most ModelKeyEndBounds.Total and never waits longer, so
// neither a wipe nor the janitor hangs on the gateway or its registry.
//
// It returns "" when no key stands any more, else one sentence that names the
// key's id (never its value) and what a person does. The sentence is kept in
// ModelKeyStanding of kept, the deployment's request, read and written under
// mu, and told as an error event; save is called when it changed. The record
// that holds it is not removed, and a later call tries again and clears it.
func EndModelKey(mu sync.Locker, kept *Request, id string, emit func(phase, level, msg string), save func()) string {
	return endKeptModelKey(*modelKeyEnd.Load(), mu, kept, id, emit, save)
}

// EndModelKeyOfRequest is EndModelKey for a person who waits for the answer: it
// takes half of ModelKeyEndBounds.Total, because the proxy before the API ends a
// request after 60 seconds.
func EndModelKeyOfRequest(mu sync.Locker, kept *Request, id string, emit func(phase, level, msg string), save func()) string {
	bounds := *modelKeyEnd.Load()
	bounds.Total /= 2
	return endKeptModelKey(bounds, mu, kept, id, emit, save)
}

func endKeptModelKey(bounds ModelKeyEndBounds, mu sync.Locker, kept *Request, id string, emit func(phase, level, msg string), save func()) string {
	mu.Lock()
	req := *kept
	mu.Unlock()
	req.DeploymentID = id
	standing := ""
	if err := endModelKey(req, bounds); err != nil {
		standing = fmt.Sprintf("the virtual key sovereign-%s of %s may still be valid: revoke it at the gateway, the model gateway of this Sovereign, which registers it (%v)",
			strings.ToLower(strings.TrimSpace(id)), req.SovereignFQDN, err)
		emit("wipe", "error", standing)
	}
	mu.Lock()
	changed := kept.ModelKeyStanding != standing
	kept.ModelKeyStanding = standing
	mu.Unlock()
	if changed {
		save()
	}
	return standing
}

// endModelKey tries RevokeModelKey until it succeeds or the bounds end. The
// tries run beside it, so a revoker that ignores its context holds nothing up.
func endModelKey(req Request, bounds ModelKeyEndBounds) error {
	ctx, cancel := context.WithTimeout(context.Background(), bounds.Total)
	defer cancel()
	tries := make(chan error) // never closed: a closed one reads as nil, which says that the key is ended
	// The tries of one end ask the revoker that is registered when the end begins:
	// a try that is still on its way when the bound ends never meets another one.
	revoke := modelKeyRevoker.Load()
	go func() {
		for wait := bounds.First; ; wait *= 2 {
			if ctx.Err() != nil {
				return // no try begins after the bound
			}
			// A try gets a share of the bound: one that hangs leaves room for the next.
			tryCtx, end := context.WithTimeout(ctx, bounds.Total/4)
			err := revokeModelKeyBy(tryCtx, req, revoke)
			end()
			select {
			case tries <- err:
			case <-ctx.Done():
				return
			}
			if err == nil {
				return
			}
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return
			}
		}
	}()
	last := errors.New("no try was answered")
	for {
		select {
		case err := <-tries:
			if err == nil {
				return nil
			}
			last = err
		case <-ctx.Done():
			return fmt.Errorf("tried for %s: %w", bounds.Total, last)
		}
	}
}

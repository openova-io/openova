package quota

import (
	"context"
	"fmt"
)

const forgetScript = `return {redis.call('DEL', unpack(KEYS))}`

// Forget empties the buckets of callers that are gone, also the ones of this
// replica alone. The bucket of a recipient belongs to no caller and stays; it
// ends by itself once it is full.
func (b *Buckets) Forget(ctx context.Context, callerIDs, channels []string) error {
	var keys []string
	b.local.mu.Lock()
	for _, class := range []string{ClassNotice, ClassCredential} {
		for _, id := range callerIDs {
			delete(b.local.full, class+":"+id)
			for _, channel := range channels {
				keys = append(keys, keyPrefix+class+":"+channel+":"+id)
			}
		}
	}
	b.local.mu.Unlock()
	if len(keys) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, evalTimeout)
	defer cancel()
	if _, err := b.store.Eval(ctx, forgetScript, keys, nil); err != nil {
		return fmt.Errorf("quota: the counters are not removed: %w", err)
	}
	return nil
}

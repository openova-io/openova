package pivot

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/custodybundle"
)

// The status keys of the custody bundle's end. custody-proof writes the first
// one with the path of the bundle; the removal takes it away and writes the
// second one, so the status holds one of the two from the proof on.
const (
	KeyBundleDeletionOwed = "custodyBundleDeletionOwed"
	KeyBundleDeletedAt    = "custodyBundleDeletedAt"
)

// bundleStore is the store as custodybundle.Remove uses it.
type bundleStore struct{ listingStore }

func (s bundleStore) List(ctx context.Context, path string) ([]string, error) {
	return s.list(ctx, path)
}

func (s bundleStore) Remove(ctx context.Context, path string) error { return s.remove(ctx, path) }

// dropUsedBundle removes the custody bundle from the Sovereign's OpenBao, with
// all its parts, when nothing needs it any more: the gate of the rotation is
// open (the cutover is complete, the Sovereign holds its own custody),
// custody-proof recorded the deletion as owed, and the status names every
// further cloud as taken over. A proof of an earlier release did not ask for
// the last one, and the bundle is then the only copy of that cloud's state.
//
// The status is written after the removal. A run that ends in between finds the
// deletion still owed and removes what is left, also when that is nothing.
// "" with no error means that no deletion is owed now.
func (p *pivot) dropUsedBundle(ctx context.Context) (string, error) {
	if p.gateClosed() != "" || p.status[KeyBundleDeletionOwed] != custodyPath {
		return "", nil
	}
	groups, err := p.groups()
	if err == nil {
		_, err = TakenOver(p.status, groups)
	}
	if err != nil {
		return "the custody bundle is kept: " + err.Error(), nil
	}
	if err := p.logIn(ctx); err != nil {
		return "", fmt.Errorf("the used custody bundle is not removed: %w", err)
	}
	kv, ok := p.kv.(listingStore)
	if !ok {
		return "", errors.New("the used custody bundle is not removed: the store lists no paths")
	}
	if err := custodybundle.Remove(ctx, bundleStore{kv}); err != nil {
		return "", fmt.Errorf("the used custody bundle is not removed; the next run goes on with it: %w", err)
	}
	if err := p.d.cluster.patchConfigMap(ctx, p.cfg.statusNS, p.cfg.statusName, map[string]string{
		KeyBundleDeletionOwed: "",
		KeyBundleDeletedAt:    p.d.now().UTC().Format(time.RFC3339),
	}); err != nil {
		return "", fmt.Errorf("the used custody bundle is removed and the status ConfigMap %s/%s does not say so yet: %w", p.cfg.statusNS, p.cfg.statusName, err)
	}
	return "removed the used custody bundle " + kvMount + "/" + custodyPath + " with all its parts", nil
}

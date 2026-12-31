// secondary_kubeconfig_secret_materializer.go gives the kubeconfigs of the
// further regions to the services and Jobs of a Sovereign, as the Secret
// catalyst/cutover-secondary-kubeconfigs with one "<regionKey>.yaml" each. The
// organization-controller writes the listeners of an Organization into every
// region with it, so it must exist without a cutover (#6027): this loop
// writes it as soon as a delivered file lands and keeps it.
//
// One function writes the Secret, materializeSecondaryKubeconfigsSecret, and
// each write is a no-op once the object matches. runCutover calls it before
// its first step and aborts on an error, this loop on an interval and on a
// kick of the delivery endpoint, and RegionLogins after a login was replaced.
//
// The declared number of regions decides, not the files: with one region the
// function removes a stale Secret and writes none.
//
// Refs #6015 #6027.
package handler

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/crossregion"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// secondaryKubeconfigSecretIntervalDefault — cadence of the level-triggered
// materializer. Faster than the 5-minute delivery loop because this side is a
// local read plus (in the converged case) a single Get: the cost of a pass is
// negligible and the reward is that a Sovereign converges soon after the
// delivery loop lands a file, even if the kick is missed across a restart.
const secondaryKubeconfigSecretIntervalDefault = 60 * time.Second

// secondaryKubeconfigSecretKickChan returns the coalescing kick channel,
// allocating it on first use. Capacity 1: a burst of deliveries collapses into
// one extra pass instead of queueing one pass per POST.
func (h *Handler) secondaryKubeconfigSecretKickChan() chan struct{} {
	h.secondaryKubeconfigSecretKickOnce.Do(func() {
		h.secondaryKubeconfigSecretKick = make(chan struct{}, 1)
	})
	return h.secondaryKubeconfigSecretKick
}

// kickSecondaryKubeconfigSecret asks the materializer for an immediate pass.
// Non-blocking and safe to call when no loop is running (the buffered slot
// simply stays full until one starts).
func (h *Handler) kickSecondaryKubeconfigSecret() {
	select {
	case h.secondaryKubeconfigSecretKickChan() <- struct{}{}:
	default:
	}
}

// RunSecondaryKubeconfigSecretMaterializer is the level-triggered producer of
// the secondary-region credential Secret. It runs on the chroot Sovereign only
// — the mothership holds no cutover namespace and serves no deployment record
// of its own — and returns when ctx is cancelled.
//
// Every pass delegates to materializeSecondaryKubeconfigsSecret, so the
// contract is that function's: a complete set of USABLE secondary kubeconfigs
// produces the Secret, an incomplete set produces nothing and says which
// region fell short, and a single-region Sovereign produces nothing at all.
// The difference here is only WHEN it is asked — every tick and on delivery,
// rather than once, if and when an operator fires a cutover.
//
// A shortfall is logged and retried, never fatal: the region-B file may simply
// not have been delivered yet, and this loop is the thing that notices when it
// arrives. runCutover keeps the hard abort, because starting the 11-step chain
// against a half-known topology is the #5359 false positive.
func (h *Handler) RunSecondaryKubeconfigSecretMaterializer(ctx context.Context) {
	if !isChroot() {
		h.log.Debug("secondary-kubeconfig-secret: materializer not started — SOVEREIGN_FQDN unset (mothership mode)")
		return
	}
	interval := h.secondaryKubeconfigSecretInterval
	if interval <= 0 {
		interval = secondaryKubeconfigSecretIntervalDefault
	}
	kick := h.secondaryKubeconfigSecretKickChan()

	h.log.Info("secondary-kubeconfig-secret: level-triggered materializer started — the per-Org console credential for a peer region no longer waits on a cutover (#6027)",
		"secret", cutoverSecondaryKubeconfigsSecretName(),
		"interval", interval.String(),
	)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		h.reconcileSecondaryKubeconfigsSecret(ctx)
		select {
		case <-ctx.Done():
			return
		case <-kick:
		case <-ticker.C:
		}
	}
}

// reconcileSecondaryKubeconfigsSecret runs one pass. Exported only to the
// package so a test can drive a single pass deterministically instead of
// racing the loop's timer.
func (h *Handler) reconcileSecondaryKubeconfigsSecret(ctx context.Context) {
	deps, err := h.cutoverDepsFor()
	if err != nil || deps == nil {
		h.logSecondaryKubeconfigSecretState("deps-unavailable",
			func() {
				h.log.Warn("secondary-kubeconfig-secret: cannot build an in-cluster client this pass; retrying", "err", err)
			})
		return
	}
	n, merr := h.materializeSecondaryKubeconfigsSecret(ctx, deps)
	switch {
	case merr != nil:
		// Not fatal here. The most common cause is the one this loop exists
		// to wait out: the peer region's kubeconfig has not been delivered
		// (or is the credential-less shell #6054 now refuses at the door and
		// the read path now refuses off disk). Say which, once per change of
		// state, and try again next tick.
		h.logSecondaryKubeconfigSecretState("incomplete:"+merr.Error(),
			func() {
				h.log.Warn("secondary-kubeconfig-secret: the peer region(s) have no usable kubeconfig yet — the per-Org console listener cannot be written there until one lands; retrying",
					"secret", deps.ns+"/"+cutoverSecondaryKubeconfigsSecretName(),
					"detail", merr.Error())
			})
	case n == 0:
		h.logSecondaryKubeconfigSecretState("single-region",
			func() {
				h.log.Info("secondary-kubeconfig-secret: no secondary regions — no Secret is produced (single-region Sovereign; behaviour identical to before this loop existed)",
					"secret", deps.ns+"/"+cutoverSecondaryKubeconfigsSecretName())
			})
	default:
		h.logSecondaryKubeconfigSecretState("materialized:"+strconv.Itoa(n),
			func() {
				h.log.Info("secondary-kubeconfig-secret: peer-region credential materialized — the organization-controller can now write the per-Org console listener pair into every region (#6027)",
					"secret", deps.ns+"/"+cutoverSecondaryKubeconfigsSecretName(),
					"regions", n)
			})
	}
}

// logSecondaryKubeconfigSecretState emits `emit` only when the outcome differs
// from the previous pass. A converged Sovereign is quiet; a state change is
// always on the record. Without this a 60-second loop would print the same
// line 1440 times a day and bury the transition that matters.
func (h *Handler) logSecondaryKubeconfigSecretState(state string, emit func()) {
	h.secondaryKubeconfigSecretStateMu.Lock()
	changed := h.secondaryKubeconfigSecretState != state
	h.secondaryKubeconfigSecretState = state
	h.secondaryKubeconfigSecretStateMu.Unlock()
	if changed {
		emit()
	}
}

// secretDataEqualBytes compares two Secret data maps byte-for-byte. Used by
// the convergence check that keeps a level-triggered pass from rewriting an
// already-correct object.
func secretDataEqualBytes(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || string(av) != string(bv) {
			return false
		}
	}
	return true
}

// regionLogins is the store of the further regions' kubeconfigs as the route
// of their logins sees it (crossregion.LoginRoute).
type regionLogins struct{ h *Handler }

// RegionLogins returns the store of h.
func RegionLogins(h *Handler) crossregion.LoginStore { return regionLogins{h} }

func (l regionLogins) Files() (map[string]string, error) {
	res := secondaryKubeconfigsForCutover(l.h.resolveCutoverDeployment(), childDeployments(l.h)...)
	if len(res.ambiguousPrefixes) > 0 {
		return nil, fmt.Errorf("the stored kubeconfigs are of more than one deployment: %s", strings.Join(res.ambiguousPrefixes, ", "))
	}
	return res.paths, nil
}

func (l regionLogins) Store(_, path string, doc []byte) error {
	id := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if _, err := persistSecondaryKubeconfig(filepath.Dir(path), id, string(doc)); err != nil || l.h.k8sCache == nil {
		return err
	}
	return l.h.k8sCache.AddCluster(k8scache.ClusterRef{ID: id, KubeconfigPath: path})
}

func (l regionLogins) Publish(ctx context.Context) error {
	deps, err := l.h.cutoverDepsFor()
	if err != nil {
		return err
	}
	if n, err := l.h.materializeSecondaryKubeconfigsSecret(ctx, deps); err != nil || n > 0 {
		return err
	}
	return errors.New("the kubeconfigs of the further regions were not published: this Sovereign declares none")
}

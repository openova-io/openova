package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/offer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/commerce"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// The waits between the tries of the adoption of the default offer: the
// first after the first failed try, then doubled, at most offerRetryMax. The
// fleet repository may not exist yet when catalyst-api starts on a new
// Sovereign; the values are those of the placeholder of the fleet intent
// path (core/controllers/organization/internal/intentroot, DefaultRetry).
const (
	offerRetryFirst = 5 * time.Second
	offerRetryMax   = 5 * time.Minute
)

// startCommerce adopts the default offer at start-up (registerPublicCommerce
// calls it once, when main() builds the router): in the background it calls
// intent.EnsureOffer until the fleet repository holds an offer, with the
// commit library of package intent (CATALYST_GITEA_URL, CATALYST_OPENBAO_ADDR
// and SOVEREIGN_FQDN). Without that configuration it logs why, starts nothing
// and returns false. It never delays the API. getenv reads the environment
// (os.Getenv in production).
func startCommerce(ctx context.Context, log *slog.Logger, getenv func(string) string) bool {
	cfg, err := intentGitConfig(getenv)
	var w *gitwrite.Client
	if err == nil {
		w, err = gitwrite.New(cfg)
	}
	if err != nil {
		log.Warn("commerce: the default offer is not adopted; the commit library is not configured", "err", err)
		return false
	}
	d := intent.Deps{Git: w, FQDN: strings.TrimSpace(getenv("SOVEREIGN_FQDN"))}
	go func() {
		_ = ensureOfferRetrying(ctx, log, d, offerRetryFirst, offerRetryMax)
	}()
	return true
}

// ensureOfferRetrying calls intent.EnsureOffer until it returns nil, and
// returns nil then. It returns the error at once when no new try can change
// it (a refusal before any call to Git), and ctx.Err() when ctx ends first.
// Every other failed try is logged with the wait before the next one.
func ensureOfferRetrying(ctx context.Context, log *slog.Logger, d intent.Deps, first, maxWait time.Duration) error {
	wait := first
	for {
		err := intent.EnsureOffer(ctx, d)
		if err == nil {
			log.Info("commerce: the fleet repository holds an offer", "path", intent.OfferPath(d.FQDN))
			return nil
		}
		if offerFinal(err) {
			log.Error("commerce: the default offer cannot be committed; GET /api/v1/commerce/offer serves it from the binary", "err", err)
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Warn("commerce: the default offer is not committed yet; trying again", "path", intent.OfferPath(d.FQDN), "wait", wait.String(), "err", err)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		if wait *= 2; wait > maxWait {
			wait = maxWait
		}
	}
}

// offerFinal reports whether err is one that a new try of EnsureOffer cannot
// change: the refusals made before any network call.
func offerFinal(err error) bool {
	return errors.Is(err, intent.ErrInvalid) || errors.Is(err, gitwrite.ErrInvalid) ||
		errors.Is(err, gitwrite.ErrForbiddenPath) || errors.Is(err, gitwrite.ErrSecretContent)
}

// offerSource is the commerce.OfferSource of GET /api/v1/commerce/offer: an
// informer of its own on the one ConfigMap catalyst-system/commerce-offer
// (field selector metadata.name) of the cluster that applies the intent.
// The informer cache of package k8scache watches every ConfigMap, but every
// read of it (List, the event fan-out, the tree lookups) strips the data of a
// ConfigMap (redactObject), so the offer cannot be read there. The informer
// starts on the first call for which client returns a client, and stops when
// stop closes (nil: never).
type offerSource struct {
	client func() kubernetes.Interface // nil while the cluster is not known
	stop   <-chan struct{}

	mu     sync.Mutex
	lister corelisters.ConfigMapNamespaceLister
	synced func() bool
}

var _ commerce.OfferSource = (*offerSource)(nil)

// newOfferSource reads the ConfigMap from the cluster of the informer cache
// of h that applies the intent (intentClusterID), once the cache has
// started and holds it.
func newOfferSource(h *handler.Handler, getenv func(string) string) *offerSource {
	return &offerSource{client: func() kubernetes.Interface {
		f := h.K8sCache()
		if f == nil {
			return nil
		}
		id := intentClusterID(f.Clusters(), getenv)
		if id == "" {
			return nil
		}
		return f.CoreClient(id)
	}}
}

// CommerceOffer returns the ConfigMap, nil when the cluster has none, and
// false until the informer has synced.
func (s *offerSource) CommerceOffer() (*corev1.ConfigMap, bool) {
	s.mu.Lock()
	if s.synced == nil {
		c := s.client()
		if c == nil {
			s.mu.Unlock()
			return nil, false
		}
		f := informers.NewSharedInformerFactoryWithOptions(c, 0,
			informers.WithNamespace(offer.ConfigMapNamespace),
			informers.WithTweakListOptions(func(o *metav1.ListOptions) {
				o.FieldSelector = fields.OneTermEqualSelector("metadata.name", offer.ConfigMapName).String()
			}))
		cms := f.Core().V1().ConfigMaps()
		s.synced = cms.Informer().HasSynced
		s.lister = cms.Lister().ConfigMaps(offer.ConfigMapNamespace)
		f.Start(s.stop)
	}
	lister, synced := s.lister, s.synced
	s.mu.Unlock()
	if !synced() {
		return nil, false
	}
	cm, err := lister.Get(offer.ConfigMapName)
	if err != nil {
		return nil, apierrors.IsNotFound(err)
	}
	return cm, true
}

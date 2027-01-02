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

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/core/controllers/pkg/offer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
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
// and SOVEREIGN_FQDN). With CATALYST_NATS_URL set it also starts the consumer
// that commits every offer the billing engine publishes (runOfferConsumer),
// whose refusals go to bus. Without the Git configuration it logs why, starts
// nothing and returns false. It never delays the API. getenv reads the
// environment (os.Getenv in production).
func startCommerce(ctx context.Context, log *slog.Logger, getenv func(string) string, bus *audit.Bus) bool {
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
	if url := strings.TrimSpace(getenv("CATALYST_NATS_URL")); url != "" {
		go runOfferConsumer(ctx, log, url, d, offerAudit(bus))
	} else {
		log.Warn("commerce: CATALYST_NATS_URL is empty; no offer the billing engine publishes is committed")
	}
	return true
}

// offerRedeliver is how long an offer event that is not committed waits
// before the stream delivers it again.
const offerRedeliver = 30 * time.Second

// runOfferConsumer runs intent.ConsumeOffers on the bus at url until ctx
// ends, and starts it again after a failure, with the waits of the adoption.
func runOfferConsumer(ctx context.Context, log *slog.Logger, url string, d intent.Deps, refused intent.OfferRefused) {
	nc, err := nats.Connect(url, append(natsbus.SignIn(), nats.Name("catalyst-api-offer"), nats.RetryOnFailedConnect(true), nats.MaxReconnects(-1), nats.ReconnectWait(2*time.Second))...)
	if err != nil {
		log.Error("commerce: the offer consumer cannot connect to the bus", "err", err)
		return
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		log.Error("commerce: the offer consumer has no JetStream", "err", err)
		return
	}
	log.Info("commerce: the offer consumer started", "subject", intent.OfferSubject, "durable", intent.OfferDurable)
	wait := offerRetryFirst
	for {
		err := intent.ConsumeOffers(ctx, js, d, log, refused, offerRedeliver)
		if ctx.Err() != nil {
			return
		}
		log.Warn("commerce: the offer consumer stopped; it starts again", "wait", wait.String(), "err", err)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if wait *= 2; wait > offerRetryMax {
			wait = offerRetryMax
		}
	}
}

// offerAudit publishes the refusal of an offer event on the audit bus; with
// no bus the consumer's log line is the only record.
func offerAudit(bus *audit.Bus) intent.OfferRefused {
	return func(ctx context.Context, id, reason string) {
		if bus != nil {
			bus.Publish(ctx, audit.Event{AuditType: "commerce-offer-refused", Actor: "catalyst-api", Result: "error", Detail: "offer event " + id + ": " + reason})
		}
	}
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
// ConfigMap (redactObject), so the offer cannot be read there. start opens the
// informer when the process starts, so that no reader pays for its first sync.
// The cluster may still be unknown then (the cache registers one that becomes
// readable later); a later call opens the informer in that case. It stops
// when ctx ends.
type offerSource struct {
	ctx    context.Context             // the life of the informer
	client func() kubernetes.Interface // nil while the cluster is not known
	wait   time.Duration               // how long one call waits for the first sync

	mu     sync.Mutex
	lister corelisters.ConfigMapNamespaceLister
	synced <-chan struct{} // closed at the first sync; nil before the start
}

var _ commerce.OfferSource = (*offerSource)(nil)

// offerSyncWait is how long a request waits for the first sync of the
// informer. The billing service gives its call five seconds
// (core/services/billing/packages), so the answer still reaches it.
const offerSyncWait = 2 * time.Second

// newOfferSource reads the ConfigMap from the cluster of the informer cache
// of h that applies the intent (intentClusterID), once the cache has
// started and holds it.
func newOfferSource(ctx context.Context, h *handler.Handler, getenv func(string) string) *offerSource {
	return &offerSource{ctx: ctx, wait: offerSyncWait, client: func() kubernetes.Interface {
		f := h.K8sCache()
		if f == nil {
			return nil
		}
		id := intentClusterID(f.Scope("").Clusters(), getenv)
		if id == "" {
			return nil
		}
		return f.CoreClient(id)
	}}
}

// start opens the informer, once, and returns its lister and the channel that
// closes at its first sync; both are nil while the cluster is not known. It
// does not block and does not fail: the informer itself retries a list that
// is refused, with its own backoff.
func (s *offerSource) start() (corelisters.ConfigMapNamespaceLister, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.synced != nil {
		return s.lister, s.synced
	}
	c := s.client()
	if c == nil {
		return nil, nil
	}
	f := informers.NewSharedInformerFactoryWithOptions(c, 0,
		informers.WithNamespace(offer.ConfigMapNamespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.FieldSelector = fields.OneTermEqualSelector("metadata.name", offer.ConfigMapName).String()
		}))
	cms := f.Core().V1().ConfigMaps()
	s.synced = cms.Informer().HasSyncedChecker().Done()
	s.lister = cms.Lister().ConfigMaps(offer.ConfigMapNamespace)
	f.Start(s.ctx.Done())
	return s.lister, s.synced
}

// CommerceOffer returns the ConfigMap, nil when the cluster has none. It waits
// for the informer's first sync at most s.wait, and no longer than ctx, and
// returns false when there is none by then; without a cluster, at once.
func (s *offerSource) CommerceOffer(ctx context.Context) (*corev1.ConfigMap, bool) {
	lister, synced := s.start()
	if synced == nil {
		return nil, false
	}
	select {
	case <-synced:
	default:
		wait, cancel := context.WithTimeout(ctx, s.wait)
		defer cancel()
		select {
		case <-synced:
		case <-wait.Done():
			return nil, false
		}
	}
	cm, err := lister.Get(offer.ConfigMapName)
	if err != nil {
		return nil, apierrors.IsNotFound(err)
	}
	return cm, true
}

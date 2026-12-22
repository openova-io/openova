package openova

// The committed offer: the commerce-offer ConfigMap catalyst-api commits to
// the Sovereign's intent after the engine publishes a version. The adapter
// reads it at start, so an engine whose plans book carries no package adopts
// it (offerpub.Import) instead of the default offer, and watches it, so the
// store learns which published version reached the cluster (committed_at) and
// a publication whose outcome stays open is reported. The engine never writes
// the ConfigMap; the chart grants it get, list and watch on that one name.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/offerpub"
)

// ReadCommittedOffer returns the offer the cluster holds: a published one, or
// the platform's default, never published (Committed.IsDefault). ok is false
// when the ConfigMap is absent or holds no committed offer (no version, hash
// or document); any other read failure is an error.
func ReadCommittedOffer(ctx context.Context, client kubernetes.Interface) (offerpub.Committed, bool, error) {
	cm, err := client.CoreV1().ConfigMaps(offerpub.ConfigMapNamespace).Get(ctx, offerpub.ConfigMapName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return offerpub.Committed{}, false, nil
	}
	if err != nil {
		return offerpub.Committed{}, false, fmt.Errorf("read %s/%s: %w", offerpub.ConfigMapNamespace, offerpub.ConfigMapName, err)
	}
	c, ok := offerpub.CommittedFrom(cm.Annotations, cm.Data)
	return c, ok, nil
}

// ReadCommittedOfferWithin retries ReadCommittedOffer until it answers or
// within has passed: the API server may not answer the first call of a
// starting Pod. The last error is returned when it never answers.
func ReadCommittedOfferWithin(ctx context.Context, client kubernetes.Interface, within, every time.Duration) (offerpub.Committed, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	for {
		c, ok, err := ReadCommittedOffer(ctx, client)
		if err == nil {
			return c, ok, nil
		}
		select {
		case <-ctx.Done():
			return offerpub.Committed{}, false, errors.Join(err, ctx.Err())
		case <-time.After(every):
		}
	}
}

// OfferWatch marks the version the cluster holds as committed and reports a
// publication whose outcome stays open.
type OfferWatch struct {
	Client kubernetes.Interface
	Repo   Repository
	// Resync is the informer's resync period (default one hour).
	Resync time.Duration
	// Open is how long a published version may wait for the cluster before
	// its outcome is reported open, and how often that is checked (default
	// fifteen minutes).
	Open    time.Duration
	Metrics *metrics.Registry
	// Import, when set, is called with every committed offer the watch
	// observes, before it is marked: an engine that waits for the committed
	// offer (not imported) imports it once the cluster holds it. It gets the
	// platform's default offer too (Committed.IsDefault), which ends the wait.
	Import func(ctx context.Context, c offerpub.Committed)
}

const (
	metricOfferCommitted = "chargeback_offer_committed_total"
	metricOfferOpen      = "chargeback_offer_publication_open"
)

func (w *OfferWatch) metricsReg() *metrics.Registry {
	if w.Metrics != nil {
		return w.Metrics
	}
	return metrics.Default
}

func (w *OfferWatch) resync() time.Duration {
	if w.Resync > 0 {
		return w.Resync
	}
	return time.Hour
}

func (w *OfferWatch) open() time.Duration {
	if w.Open > 0 {
		return w.Open
	}
	return 15 * time.Minute
}

// Observe hands the committed offer a ConfigMap holds to Import, then marks
// its version as committed; the platform's default offer is no published
// version, so it is handed over and not marked. A ConfigMap of another name,
// or one holding no committed offer, changes nothing.
func (w *OfferWatch) Observe(ctx context.Context, cm *corev1.ConfigMap) {
	if cm == nil || cm.Namespace != offerpub.ConfigMapNamespace || cm.Name != offerpub.ConfigMapName {
		return
	}
	c, ok := offerpub.CommittedFrom(cm.Annotations, cm.Data)
	if !ok {
		return
	}
	if w.Import != nil {
		w.Import(ctx, c)
	}
	if c.IsDefault() {
		return
	}
	marked, err := w.Repo.MarkOfferCommitted(ctx, c.Version, c.Hash)
	if err != nil {
		slog.Warn("openova adapter: marking the committed offer failed; the watch continues", "version", c.Version, "error", err)
		w.metricsReg().Inc(metricOfferCommitted, "Committed-offer observations by result", map[string]string{"result": "error"}, 1)
		return
	}
	if marked {
		slog.Info("openova adapter: the cluster holds the published offer", "version", c.Version, "hash", c.Hash)
		w.metricsReg().Inc(metricOfferCommitted, "Committed-offer observations by result", map[string]string{"result": "marked"}, 1)
	}
}

// CheckOpen reports the newest published version when the cluster has not
// received it within Open: it logs a warning and sets the open gauge to its
// version (0 when no publication is open). It returns whether one is open.
func (w *OfferWatch) CheckOpen(ctx context.Context) bool {
	version, createdAt, ok, err := w.Repo.OfferNotCommitted(ctx, w.open())
	if err != nil {
		slog.Warn("openova adapter: reading the publication outcome failed", "error", err)
		return false
	}
	if !ok {
		w.metricsReg().Set(metricOfferOpen, "The published offer version the cluster has not received in time, 0 when none", nil, 0)
		return false
	}
	slog.Warn("openova adapter: the published offer has not reached the cluster", "version", version, "published_at", createdAt.UTC().Format(time.RFC3339), "waited", time.Since(createdAt).Round(time.Second).String())
	w.metricsReg().Set(metricOfferOpen, "The published offer version the cluster has not received in time, 0 when none", nil, float64(version))
	return true
}

// Run watches the one ConfigMap and checks the publication outcome every
// Open until ctx is done.
func (w *OfferWatch) Run(ctx context.Context) {
	name := fields.OneTermEqualSelector("metadata.name", offerpub.ConfigMapName).String()
	factory := informers.NewSharedInformerFactoryWithOptions(w.Client, w.resync(), informers.WithNamespace(offerpub.ConfigMapNamespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.FieldSelector = name }))
	inf := factory.Core().V1().ConfigMaps().Informer()
	handle := func(obj any) {
		if cm, ok := obj.(*corev1.ConfigMap); ok {
			w.Observe(ctx, cm)
		}
	}
	if _, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    handle,
		UpdateFunc: func(_, obj any) { handle(obj) },
	}); err != nil {
		slog.Error("openova adapter: register committed-offer handler", "error", err)
		return
	}
	factory.Start(ctx.Done())
	slog.Info("openova adapter: committed-offer watch started", "configmap", offerpub.ConfigMapNamespace+"/"+offerpub.ConfigMapName, "open_after", w.open())
	tick := time.NewTicker(w.open())
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			factory.Shutdown()
			return
		case <-tick.C:
			w.CheckOpen(ctx)
		}
	}
}

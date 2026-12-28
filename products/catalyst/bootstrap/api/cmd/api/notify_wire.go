package main

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifydomain"
)

// The namespace of the Sovereign's mail server (slot 95). Its chart leaves the
// records of the sender domain there in the ConfigMap NOTIFY_RECORDS_CONFIGMAP.
const mailRecordsNamespace = "platform"

// ownRecordsResync is how often the public records of the own domain are
// compared without a change of a source: a record someone removed comes back.
const ownRecordsResync = 10 * time.Minute

// mailRecordsClient is the in-cluster client that reads the document; a test
// replaces it.
var mailRecordsClient = func() (kubernetes.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(cfg)
}

func readMailRecords(ctx context.Context, name string) (map[string]string, error) {
	cs, err := mailRecordsClient()
	if err != nil {
		return nil, err
	}
	cm, err := cs.CoreV1().ConfigMaps(mailRecordsNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return cm.Data, nil
}

// readOwnMailRecords reads the document of the mail server and the network
// registry. A cluster without the document has no mail server: no data, no error.
func readOwnMailRecords(ctx context.Context, name string) (map[string]string, string, error) {
	data, err := readMailRecords(ctx, name)
	if apierrors.IsNotFound(err) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	cs, err := mailRecordsClient()
	if err != nil {
		return nil, "", err
	}
	cm, err := cs.CoreV1().ConfigMaps(lifecycle.NetworkRegistryNamespace).Get(ctx, lifecycle.NetworkRegistryName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, "", err
	}
	return data, cm.Data[lifecycle.NetworkRegistryKey], nil
}

// watchConfigMap signals out, which holds one signal, at every event of one
// ConfigMap and at every resync. The informer repeats a refused list itself.
func watchConfigMap(ctx context.Context, cs kubernetes.Interface, namespace, name string, resync time.Duration, out chan<- struct{}) error {
	signal := func() {
		select {
		case out <- struct{}{}:
		default:
		}
	}
	f := informers.NewSharedInformerFactoryWithOptions(cs, resync,
		informers.WithNamespace(namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.FieldSelector = fields.OneTermEqualSelector("metadata.name", name).String()
		}))
	_, err := f.Core().V1().ConfigMaps().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { signal() },
		UpdateFunc: func(any, any) { signal() },
		DeleteFunc: func(any) { signal() },
	})
	if err != nil {
		return err
	}
	f.Start(ctx.Done())
	return nil
}

// publishOwnMailDomain keeps the SPF, DKIM and DMARC records of this
// Sovereign's own domain in its own name server equal to what its mail server
// declares and signs with (SVC-623). The parent has no SOVEREIGN_FQDN and
// publishes none here.
func publishOwnMailDomain(ctx context.Context, dns notifydomain.Zones) {
	domain := strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN"))
	records := strings.TrimSpace(os.Getenv("NOTIFY_RECORDS_CONFIGMAP"))
	if domain == "" || records == "" {
		return
	}
	log := slog.With("domain", domain)
	zones, ok := dns.(notifydomain.OwnZones)
	if !ok {
		log.Error("mail records of the own domain not published: this API has no DNS client")
		return
	}
	cs, err := mailRecordsClient()
	if err != nil {
		log.Error("mail records of the own domain not published: no cluster", "err", err)
		return
	}
	changed := make(chan struct{}, 1)
	for _, at := range [][2]string{
		{mailRecordsNamespace, records},
		{lifecycle.NetworkRegistryNamespace, lifecycle.NetworkRegistryName},
	} {
		if err := watchConfigMap(ctx, cs, at[0], at[1], ownRecordsResync, changed); err != nil {
			log.Error("mail records of the own domain: no watch", "configmap", at[1], "err", err)
		}
	}
	read := func(ctx context.Context) (map[string]string, string, error) { return readOwnMailRecords(ctx, records) }
	go notifydomain.OwnPublisher{Log: slog.Default(), DNS: zones, Read: read}.Run(ctx, domain, changed)
}

// publishNotifyDomain publishes the sender domain this Sovereign offers to its
// children (NOTIFY_OFFER_DOMAIN, ADR-0044 N12). Without a DNS client
// or the name of the records document it says so and offers nothing: a repeat
// cannot change that.
func publishNotifyDomain(ctx context.Context, dns notifydomain.Zones) {
	domain := strings.TrimSpace(os.Getenv("NOTIFY_OFFER_DOMAIN"))
	if domain == "" {
		return
	}
	if dns == nil {
		slog.Error("notification domain not offered: this API has no DNS client", "domain", domain)
		return
	}
	records := strings.TrimSpace(os.Getenv("NOTIFY_RECORDS_CONFIGMAP"))
	if records == "" {
		slog.Error("notification domain not offered: NOTIFY_RECORDS_CONFIGMAP names no document", "domain", domain)
		return
	}
	read := func(ctx context.Context) (map[string]string, error) { return readMailRecords(ctx, records) }
	// Without a cluster the read fails and Run says so.
	changed := make(chan struct{}, 1)
	if cs, err := mailRecordsClient(); err == nil {
		if err := watchConfigMap(ctx, cs, mailRecordsNamespace, records, 0, changed); err != nil {
			slog.Error("notification domain: no watch", "configmap", records, "err", err)
		}
	}
	go notifydomain.Publisher{Log: slog.Default(), DNS: dns, Read: read}.Run(ctx, domain, changed)
}

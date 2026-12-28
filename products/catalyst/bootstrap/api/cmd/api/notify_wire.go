package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifydomain"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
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

// mailDNSKeyFile is the mounted key of the Sovereign's own name server. The
// Secret behind it may arrive after this API has started.
var mailDNSKeyFile = "/var/run/secrets/org-dns/api-key"

var errNoMailDNSKey = errors.New("the key of the name server is not there yet")

// mailZones is the DNS client of the mail records. It reads the key at each use,
// so a key that arrives or changes later needs no restart. The parent has no such
// file and keeps the key of its environment.
type mailZones struct{}

func (mailZones) client() (*powerdns.Client, error) {
	raw, err := os.ReadFile(filepath.Clean(mailDNSKeyFile))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		key = strings.TrimSpace(os.Getenv("CATALYST_POWERDNS_API_KEY"))
	}
	if key == "" {
		return nil, errNoMailDNSKey
	}
	return powerdns.New(
		env("CATALYST_POWERDNS_API_URL", "http://powerdns.powerdns.svc.cluster.local:8081"),
		key,
		env("CATALYST_POWERDNS_SERVER_ID", "localhost"),
	), nil
}

func (z mailZones) ZoneExists(ctx context.Context, zone string) (bool, error) {
	c, err := z.client()
	if err != nil {
		return false, err
	}
	return c.ZoneExists(ctx, zone)
}

func (z mailZones) PatchRRSets(ctx context.Context, zone string, sets []powerdns.RRSet) error {
	c, err := z.client()
	if err != nil {
		return err
	}
	return c.PatchRRSets(ctx, zone, sets)
}

func (z mailZones) TXTRecords(ctx context.Context, zone, name string) ([]powerdns.Record, error) {
	c, err := z.client()
	if err != nil {
		return nil, err
	}
	return c.TXTRecords(ctx, zone, name)
}

func readMailRecords(ctx context.Context, name string) (map[string]string, error) {
	cm, err := getMailRecords(ctx, name)
	if err != nil {
		return nil, err
	}
	return cm.Data, nil
}

func getMailRecords(ctx context.Context, name string) (*corev1.ConfigMap, error) {
	cs, err := mailRecordsClient()
	if err != nil {
		return nil, err
	}
	return cs.CoreV1().ConfigMaps(mailRecordsNamespace).Get(ctx, name, metav1.GetOptions{})
}

// readOwnMailRecords reads the document of the mail server and the network
// registry. A cluster without the document has no mail server: no data, no error.
func readOwnMailRecords(ctx context.Context, name string) (notifydomain.OwnSources, error) {
	var src notifydomain.OwnSources
	doc, err := getMailRecords(ctx, name)
	if apierrors.IsNotFound(err) {
		return src, nil
	}
	if err != nil {
		return src, err
	}
	src.Records, src.Version = doc.Data, doc.ResourceVersion
	cs, err := mailRecordsClient()
	if err != nil {
		return src, err
	}
	reg, err := cs.CoreV1().ConfigMaps(lifecycle.NetworkRegistryNamespace).Get(ctx, lifecycle.NetworkRegistryName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return src, nil
	}
	if err != nil {
		return src, err
	}
	src.Registry = reg.Data[lifecycle.NetworkRegistryKey]
	return src, nil
}

// mailRecordsStatus is the suffix of the ConfigMap beside the records document
// that holds the outcome. The mail server's chart creates it and its setup Job
// ends green only on state Published for the present version of the document.
const mailRecordsStatus = "-status"

// reportOwnMailRecords writes the outcome when it differs from the one that is
// there. A chart that has no such ConfigMap reads none. The last replaced values
// stay until others are replaced.
func reportOwnMailRecords(ctx context.Context, records string, s notifydomain.OwnStatus) error {
	cs, err := mailRecordsClient()
	if err != nil {
		return err
	}
	cms := cs.CoreV1().ConfigMaps(mailRecordsNamespace)
	have, err := cms.Get(ctx, records+mailRecordsStatus, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	want := map[string]string{
		"state": s.State, "reason": s.Reason, "zone": s.Zone, "observedResourceVersion": s.Version,
	}
	if len(s.Replaced) > 0 {
		want["replaced"] = strings.Join(s.Replaced, "\n")
	}
	for k, v := range want {
		if old, ok := have.Data[k]; ok && old == v {
			delete(want, k)
		}
	}
	if len(want) == 0 {
		return nil
	}
	patch, err := json.Marshal(map[string]any{"data": want})
	if err != nil {
		return err
	}
	_, err = cms.Patch(ctx, records+mailRecordsStatus, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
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
// declares and signs with (SVC-623), until ctx ends. The parent has no
// SOVEREIGN_FQDN and publishes none here.
func publishOwnMailDomain(ctx context.Context, dns notifydomain.OwnZones) {
	domain := strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN"))
	records := strings.TrimSpace(os.Getenv("NOTIFY_RECORDS_CONFIGMAP"))
	if domain == "" || records == "" {
		return
	}
	log := slog.With("domain", domain)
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
	notifydomain.OwnPublisher{
		Log:  slog.Default(),
		DNS:  dns,
		Read: func(ctx context.Context) (notifydomain.OwnSources, error) { return readOwnMailRecords(ctx, records) },
		Report: func(ctx context.Context, s notifydomain.OwnStatus) error {
			return reportOwnMailRecords(ctx, records, s)
		},
	}.Run(ctx, domain, changed)
}

// publishNotifyDomain publishes the sender domain this Sovereign offers to its
// children (NOTIFY_OFFER_DOMAIN, ADR-0044 N12). Without the name of
// the records document it says so and offers nothing: a repeat cannot change that.
// It works until ctx ends.
func publishNotifyDomain(ctx context.Context, dns notifydomain.Zones) {
	domain := strings.TrimSpace(os.Getenv("NOTIFY_OFFER_DOMAIN"))
	if domain == "" {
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
	notifydomain.Publisher{Log: slog.Default(), DNS: dns, Read: read}.Run(ctx, domain, changed)
}

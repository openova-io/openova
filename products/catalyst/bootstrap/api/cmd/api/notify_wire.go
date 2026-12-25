package main

import (
	"context"
	"log/slog"
	"os"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifydomain"
)

// The namespace of the Sovereign's mail server (slot 95). Its chart leaves the
// records of the sender domain there in the ConfigMap NOTIFY_RECORDS_CONFIGMAP.
const mailRecordsNamespace = "platform"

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
	go notifydomain.Publisher{Log: slog.Default(), DNS: dns, Read: read}.Run(ctx, domain)
}

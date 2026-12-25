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

// The ConfigMap in which the chart of the Sovereign's mail server leaves the
// records of the sender domain: release bp-stalwart-sovereign, slot 95.
const (
	mailRecordsNamespace = "platform"
	mailRecordsConfigMap = "bp-stalwart-sovereign-dns-records-required"
)

// mailRecordsClient is the in-cluster client that reads the document; a test
// replaces it.
var mailRecordsClient = func() (kubernetes.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(cfg)
}

func readMailRecords(ctx context.Context) (map[string]string, error) {
	cs, err := mailRecordsClient()
	if err != nil {
		return nil, err
	}
	cm, err := cs.CoreV1().ConfigMaps(mailRecordsNamespace).Get(ctx, mailRecordsConfigMap, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return cm.Data, nil
}

// publishNotifyDomain publishes the sender domain this Sovereign offers to its
// children (NOTIFY_OFFER_DOMAIN, ADR-0044 N12). Without a DNS client it says so
// and offers nothing: a repeat cannot change that.
func publishNotifyDomain(ctx context.Context, dns notifydomain.Zones) {
	domain := strings.TrimSpace(os.Getenv("NOTIFY_OFFER_DOMAIN"))
	if domain == "" {
		return
	}
	if dns == nil {
		slog.Error("notification domain not offered: this API has no DNS client", "domain", domain)
		return
	}
	go notifydomain.Publisher{Log: slog.Default(), DNS: dns, Read: readMailRecords}.Run(ctx, domain)
}

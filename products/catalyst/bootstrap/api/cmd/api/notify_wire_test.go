package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
)

// TestReadMailRecords: the document is read where slot 95 installs the mail
// server; a missing one is an error, so the publisher tries again.
func TestReadMailRecords(t *testing.T) {
	const name = "mail-dns-records-required"
	prev := mailRecordsClient
	t.Cleanup(func() { mailRecordsClient = prev })
	cs := fake.NewClientset()
	mailRecordsClient = func() (kubernetes.Interface, error) { return cs, nil }
	if _, err := readMailRecords(context.Background(), name); err == nil {
		t.Error("a missing document was read")
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: name},
		Data:       map[string]string{"notify.json": "{}"},
	}
	if _, err := cs.CoreV1().ConfigMaps("platform").Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if data, err := readMailRecords(context.Background(), name); err != nil || data["notify.json"] != "{}" {
		t.Errorf("read %v, %v", data, err)
	}
}

// ownZone is a name server with one zone.
type ownZone struct {
	mu   sync.Mutex
	sets map[string][]powerdns.Record
}

func (z *ownZone) ZoneExists(_ context.Context, name string) (bool, error) {
	return name == "cloud.example.org", nil
}

func (z *ownZone) TXTRecords(_ context.Context, _, name string) ([]powerdns.Record, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.sets[name], nil
}

func (z *ownZone) PatchRRSets(_ context.Context, _ string, sets []powerdns.RRSet) error {
	z.mu.Lock()
	defer z.mu.Unlock()
	for _, s := range sets {
		z.sets[strings.TrimSuffix(s.Name, ".")] = s.Records
	}
	return nil
}

func (z *ownZone) waitFor(t *testing.T, name, part string) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		have, _ := z.TXTRecords(context.Background(), "", name)
		if len(have) == 1 && strings.Contains(have[0].Content, part) {
			return
		}
	}
	t.Fatalf("%s never held %q", name, part)
}

// TestPublishOwnMailDomain: the records follow the two ConfigMaps without a
// hand: they appear when the mail server's document appears, and change with an
// egress address and with the keys of a new mail volume.
func TestPublishOwnMailDomain(t *testing.T) {
	const name = "mail-dns-records-required"
	t.Setenv("SOVEREIGN_FQDN", "cloud.example.org")
	t.Setenv("NOTIFY_RECORDS_CONFIGMAP", name)
	prev := mailRecordsClient
	cs := fake.NewClientset()
	mailRecordsClient = func() (kubernetes.Interface, error) { return cs, nil }
	t.Cleanup(func() { mailRecordsClient = prev })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	registry := func(address string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "flux-system", Name: "sovereign-network-registry"},
			Data:       map[string]string{"NETWORK_REGISTRY_JSON": `{"regions":[{"egressAddresses":["` + address + `"]}]}`},
		}
	}
	mail := func(key string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: name},
			Data: map[string]string{
				"records.json": `{"publish":true,"sovereignFQDN":"cloud.example.org","spf":{"value":"v=spf1 <egress> -all"},"dmarc":{"value":"v=DMARC1; p=none"}}`,
				"dkim.json": `{"domain":"cloud.example.org","records":[{"selector":"a","value":"v=DKIM1; k=rsa; h=sha256; p=` + key +
					`"},{"selector":"b","value":"v=DKIM1; k=ed25519; h=sha256; p=` + key + `"}]}`,
			},
		}
	}
	must := func(_ *corev1.ConfigMap, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	z := &ownZone{sets: map[string][]powerdns.Record{}}
	must(cs.CoreV1().ConfigMaps("flux-system").Create(ctx, registry("198.51.100.7"), metav1.CreateOptions{}))
	publishOwnMailDomain(ctx, z)
	// The fake client gives a watch no event of before its start.
	time.Sleep(300 * time.Millisecond)

	must(cs.CoreV1().ConfigMaps("platform").Create(ctx, mail("b25l"), metav1.CreateOptions{}))
	z.waitFor(t, "cloud.example.org", "ip4:198.51.100.7 ")
	z.waitFor(t, "b._domainkey.cloud.example.org", "p=b25l")
	must(cs.CoreV1().ConfigMaps("flux-system").Update(ctx, registry("2001:db8::9"), metav1.UpdateOptions{}))
	z.waitFor(t, "cloud.example.org", "ip6:2001:db8::9 ")
	must(cs.CoreV1().ConfigMaps("platform").Update(ctx, mail("dHdv"), metav1.UpdateOptions{}))
	z.waitFor(t, "b._domainkey.cloud.example.org", "p=dHdv")
}

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifydomain"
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

// serve answers as the API of the name server does, to key alone.
func (z *ownZone) serve(key string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != key {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if ok, _ := z.ZoneExists(r.Context(), strings.TrimSuffix(path.Base(r.URL.Path), ".")); !ok {
			http.Error(w, "no such zone", http.StatusNotFound)
			return
		}
		var body struct {
			RRSets []powerdns.RRSet `json:"rrsets"`
		}
		if r.Method == http.MethodPatch {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_ = z.PatchRRSets(r.Context(), "", body.RRSets)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		z.mu.Lock()
		defer z.mu.Unlock()
		for name, have := range z.sets {
			body.RRSets = append(body.RRSets, powerdns.RRSet{Name: name + ".", Type: "TXT", Records: have})
		}
		_ = json.NewEncoder(w).Encode(body)
	})
}

// TestMailRecordsWaitForTheKey: an API that starts before the key of the name
// server is there says so where the mail server's setup Job reads it, and
// publishes both mail domains once the key arrives, without a restart.
func TestMailRecordsWaitForTheKey(t *testing.T) {
	const name = "mail-dns-records-required"
	z := &ownZone{sets: map[string][]powerdns.Record{"cloud.example.org": {{Content: `"v=spf1 ip4:192.0.2.1 -all"`}}}}
	srv := httptest.NewServer(z.serve("late"))
	t.Cleanup(srv.Close)
	t.Setenv("SOVEREIGN_FQDN", "cloud.example.org")
	t.Setenv("NOTIFY_OFFER_DOMAIN", "notify.cloud.example.org")
	t.Setenv("NOTIFY_RECORDS_CONFIGMAP", name)
	t.Setenv("CATALYST_POWERDNS_API_URL", srv.URL)
	t.Setenv("CATALYST_POWERDNS_API_KEY", "")
	prevFile, prevClient, prevDelay := mailDNSKeyFile, mailRecordsClient, notifycallers.RetryDelay
	prevStatus := ownMailStatus
	mailDNSKeyFile = filepath.Join(t.TempDir(), "api-key")
	notifycallers.RetryDelay = func(int) time.Duration { return 20 * time.Millisecond }
	cm := func(ns, name, version string, data map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, ResourceVersion: version}, Data: data}
	}
	const keys = `"records":[{"selector":"a","value":"v=DKIM1; k=rsa; h=sha256; p=b25l"},{"selector":"b","value":"v=DKIM1; k=ed25519; h=sha256; p=b25l"}]}`
	cs := fake.NewClientset(
		cm("flux-system", "sovereign-network-registry", "3", map[string]string{"NETWORK_REGISTRY_JSON": `{"regions":[{"egressAddresses":["198.51.100.7"]}]}`}),
		cm("platform", name, "41", map[string]string{
			"records.json":     `{"publish":true,"sovereignFQDN":"cloud.example.org","spf":{"value":"v=spf1 <egress> -all"},"dmarc":{"value":"v=DMARC1; p=none"}}`,
			"dkim.json":        `{"domain":"cloud.example.org",` + keys,
			"notify.json":      `{"domain":"notify.cloud.example.org","mailHost":"mail.cloud.example.org","mxPriority":10,"spf":"v=spf1 mx -all","dmarc":"v=DMARC1; p=reject; adkim=s; aspf=s; rua=mailto:dmarc@cloud.example.org","selectors":["a","b"]}`,
			"notify-dkim.json": `{"domain":"notify.cloud.example.org",` + keys,
		}))
	mailRecordsClient = func() (kubernetes.Interface, error) { return cs, nil }
	reviewer := fake.NewClientset()
	reviewer.PrependReactor("create", "tokenreviews", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &authnv1.TokenReview{Status: authnv1.TokenReviewStatus{
			Authenticated: true, User: authnv1.UserInfo{Username: notifydomain.MailSetupServiceAccount},
		}}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	var publishers sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		publishers.Wait() // they read these variables
		mailDNSKeyFile, mailRecordsClient, notifycallers.RetryDelay = prevFile, prevClient, prevDelay
		ownMailStatus = prevStatus
	})
	ownMailStatus = notifydomain.NewStatusRoute(func() (kubernetes.Interface, error) { return reviewer, nil })
	status := func(state, reason string) map[string]string {
		t.Helper()
		var data map[string]string
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Authorization", "Bearer x")
			rec := httptest.NewRecorder()
			ownMailStatus.HandleStatus(rec, req)
			if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
				t.Fatal(err)
			}
			if data["state"] == state && strings.Contains(data["reason"], reason) && data["observedResourceVersion"] == "41" {
				return data
			}
		}
		t.Fatalf("status %v, want %s: %s", data, state, reason)
		return nil
	}

	publishers.Go(func() { publishNotifyDomain(ctx, mailZones{}) })
	publishers.Go(func() { publishOwnMailDomain(ctx, mailZones{}) })
	status("Waiting", errNoMailDNSKey.Error())
	if have, _ := z.TXTRecords(ctx, "", "_dmarc.cloud.example.org"); len(have) != 0 {
		t.Fatalf("published without the key: %v", have)
	}
	if err := os.WriteFile(mailDNSKeyFile, []byte("late\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	z.waitFor(t, "cloud.example.org", "ip4:198.51.100.7 ")
	z.waitFor(t, "b._domainkey.cloud.example.org", "p=b25l")
	z.waitFor(t, "_dmarc.notify.cloud.example.org", "v=DMARC1")
	data := status("Published", "")
	if data["reason"] != "" || !strings.Contains(data["replaced"], "ip4:192.0.2.1 ") {
		t.Errorf("status %v", data)
	}
}

// TestMailZonesKeyOfTheEnvironment: the parent mounts no key and keeps the one
// of its environment.
func TestMailZonesKeyOfTheEnvironment(t *testing.T) {
	srv := httptest.NewServer((&ownZone{}).serve("parent"))
	t.Cleanup(srv.Close)
	t.Setenv("CATALYST_POWERDNS_API_URL", srv.URL)
	t.Setenv("CATALYST_POWERDNS_API_KEY", "parent")
	if ok, err := (mailZones{}).ZoneExists(context.Background(), "cloud.example.org"); err != nil || !ok {
		t.Errorf("%v, %v", ok, err)
	}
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
	ctx, cancel := context.WithCancel(context.Background())
	var publisher sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		publisher.Wait()
		mailRecordsClient = prev
	})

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
	publisher.Go(func() { publishOwnMailDomain(ctx, z) })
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

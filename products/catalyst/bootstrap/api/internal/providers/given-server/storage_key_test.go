package givenserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound/outboundtest"
)

func storeKey(endpoint, id string) providers.StorageKeyInput {
	return providers.StorageKeyInput{KeyID: id, Creds: providers.ProviderCreds{Raw: map[string]string{
		fieldEndpoint: endpoint, fieldRegion: "site-1", fieldBucket: "backups", fieldAccessKey: "fixture-id", fieldSecretKey: "fixture-secret"}}}
}

// TestReadStorageKeys: the key is off only when the store does not take it; a
// store that says anything else leaves the state of the key unknown.
func TestReadStorageKeys(t *testing.T) {
	outboundtest.StandIns(t)
	for name, tc := range map[string]struct {
		status int
		body   string
		active bool
		known  bool
	}{
		"empty bucket": {200, `<ListBucketResult><Name>backups</Name></ListBucketResult>`, true, true},
		"objects":      {200, `<ListBucketResult><Name>backups</Name><Contents><Key>a</Key><Size>1</Size></Contents></ListBucketResult>`, true, true},
		"no such key":  {403, `<Error><Code>InvalidAccessKeyId</Code></Error>`, false, true},
		"wrong secret": {403, `<Error><Code>SignatureDoesNotMatch</Code></Error>`, false, true},
		"no right":     {403, `<Error><Code>AccessDenied</Code></Error>`, false, false},
		"no bucket":    {404, `<Error><Code>NoSuchBucket</Code></Error>`, false, false},
		"broken":       {500, ``, false, false},
	} {
		store := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/backups") || !strings.Contains(r.Header.Get("Authorization"), "fixture-id") {
				t.Errorf("%s: %s %s", name, r.Method, r.URL.Path)
			}
			w.WriteHeader(tc.status)
			_, _ = fmt.Fprint(w, tc.body)
		}))
		roots := x509.NewCertPool()
		roots.AddCert(store.Certificate())
		p := &Provider{storeTLS: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
		got, err := p.ReadStorageKeys(context.Background(), storeKey(store.URL, "fixture-id"))
		over, cancel := context.WithCancel(context.Background())
		cancel()
		if late, err := p.ReadStorageKeys(over, storeKey(store.URL, "fixture-id")); err == nil {
			t.Errorf("%s: a run whose time is up says %+v", name, late)
		}
		store.Close()
		if (err == nil) != tc.known || tc.known && (len(got.Keys) != 1 || got.Keys[0].Active != tc.active || got.Keys[0].LastUsedUnread == "" || got.Keys[0].LastUsedUnread == providers.NoUseReported) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

// TestReadStorageKeysAsksNobodyElse: a key that is not the owner's one and an
// address of the installation itself open no connection.
func TestReadStorageKeysAsksNobodyElse(t *testing.T) {
	outboundtest.StandIns(t, own...)
	l := outboundtest.Listen(t)
	var said *providers.OwnKeyError
	if _, err := New().ReadStorageKeys(context.Background(), storeKey("https://"+l.Addr, "another")); !errors.As(err, &said) || said.Kind != providers.OwnKeyUnsuitable {
		t.Errorf("another key: %v", err)
	}
	if _, err := New().ReadStorageKeys(context.Background(), storeKey("https://"+l.Addr, "fixture-id")); !errors.Is(err, outbound.ErrRefused) {
		t.Errorf("the installation itself: %v", err)
	}
	l.Untouched(t)
}

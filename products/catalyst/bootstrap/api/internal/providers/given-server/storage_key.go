package givenserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound"
)

var _ providers.StorageKeyReader = (*Provider)(nil)

// ReadStorageKeys implements providers.StorageKeyReader with one look into the
// owner's bucket that his own key signs. The store is his, so the adapter has
// no call that ends the key and is no providers.StorageKeyManager. The key is
// off only when the store said that it does not take it; every other failure,
// a refused right too, is an error and says nothing about the key.
func (p *Provider) ReadStorageKeys(ctx context.Context, in providers.StorageKeyInput) (providers.OwnKeys, error) {
	id := strings.TrimSpace(in.Creds.Get(fieldAccessKey))
	if in.KeyID != id {
		return providers.OwnKeys{}, &providers.OwnKeyError{Kind: providers.OwnKeyUnsuitable, Said: "the key named is not the one of the credentials, and no other can be read"}
	}
	if _, err := wholeStore(in.Creds); err != nil {
		return providers.OwnKeys{}, err
	}
	get := func(field string) string { return strings.TrimSpace(in.Creds.Get(field)) }
	// The owner names the address, so it is checked as the server's is, and no
	// proxy stands in between.
	transport := &http.Transport{
		DialContext:         outbound.Dialer(net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSClientConfig:     p.storeTLS,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	defer transport.CloseIdleConnections()
	client, err := minio.New(strings.TrimPrefix(get(fieldEndpoint), "https://"), &minio.Options{
		Creds: credentials.NewStaticV4(id, get(fieldSecretKey), ""), Secure: true, Region: get(fieldRegion),
		Transport: transport, MaxRetries: 1,
	})
	if err != nil {
		return providers.OwnKeys{}, fmt.Errorf("the object store: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// The first answer is enough. The client may leave out its error when the
	// time is up, so the context is asked too.
	o := <-client.ListObjects(ctx, get(fieldBucket), minio.ListObjectsOptions{MaxKeys: 1})
	if o.Err == nil {
		o.Err = ctx.Err()
	}
	active := true
	var said minio.ErrorResponse
	if errors.As(o.Err, &said) && (said.Code == "InvalidAccessKeyId" || said.Code == "SignatureDoesNotMatch") {
		active = false
	} else if o.Err != nil {
		return providers.OwnKeys{}, fmt.Errorf("the object store: %w", o.Err)
	}
	return providers.OwnKeys{Keys: []providers.OwnKey{{ID: id, Active: active, LastUsedUnread: "this object store does not report the use of a key"}}}, nil
}

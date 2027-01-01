// storage_key.go: providers.StorageKeyManager of this adapter, the access keys
// of the user that the pack's module makes for the object store
// (aws_iam_user.obj). That user may use its buckets and nothing else, so the
// cloud key signs, and each call names the user.

package aws

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.StorageKeyManager = (*Provider)(nil)

// storageUserSuffix ends the name of every user the module makes for an object
// store, and of no other user it makes.
const storageUserSuffix = "-obj"

func storageUser(in providers.StorageKeyInput) (url.Values, error) {
	if len(in.Identity) <= len(storageUserSuffix) || !strings.HasSuffix(in.Identity, storageUserSuffix) {
		return nil, &providers.OwnKeyError{Kind: providers.OwnKeyUnsuitable, Said: "the user named is not one that the pack makes for an object store"}
	}
	return url.Values{"UserName": {in.Identity}}, nil
}

// ReadStorageKeys implements providers.StorageKeyReader.
func (p *Provider) ReadStorageKeys(ctx context.Context, in providers.StorageKeyInput) (providers.OwnKeys, error) {
	user, err := storageUser(in)
	if err != nil {
		return providers.OwnKeys{}, err
	}
	keys, err := p.listKeys(ctx, in.Creds, user)
	if err != nil {
		return providers.OwnKeys{}, err
	}
	for _, k := range keys {
		if k.ID == in.KeyID {
			return providers.OwnKeys{User: in.Identity, Keys: keys}, nil
		}
	}
	// The user does not hold the key. A wrong name is no success, so the owner
	// of the id is asked for. The service may answer an id that is not there
	// with AccessDenied; that counts only when the same call was answered for
	// another key of this user, so that the right is there.
	mayAsk := slices.ContainsFunc(keys, func(k providers.OwnKey) bool { return !k.LastUsedAt.IsZero() })
	owner, err := p.keyOwner(ctx, in.Creds, in.KeyID)
	var said *providers.OwnKeyError
	switch {
	case err == nil && owner == in.Identity:
		return providers.OwnKeys{}, errors.New("aws: the user's list and the key's own record do not agree yet; read again later")
	case err == nil:
		return providers.OwnKeys{}, &providers.OwnKeyError{Kind: providers.OwnKeyUnsuitable, Said: "the key does not belong to the user named"}
	case errors.As(err, &said) && (said.Kind == providers.OwnKeyGone || mayAsk && said.Kind == providers.OwnKeyRightMissing):
		return providers.OwnKeys{User: in.Identity, Keys: keys}, nil
	}
	return providers.OwnKeys{}, err
}

// keyOwner is the user that holds the key id.
func (p *Provider) keyOwner(ctx context.Context, creds providers.ProviderCreds, id string) (string, error) {
	var used struct {
		User string `xml:"GetAccessKeyLastUsedResult>UserName"`
	}
	if err := p.iamCall(ctx, creds, "GetAccessKeyLastUsed", url.Values{"AccessKeyId": {id}}, &used); err != nil {
		return "", err
	}
	if used.User == "" {
		return "", errors.New("aws: GetAccessKeyLastUsed answered no user")
	}
	return used.User, nil
}

// DisableStorageKey implements providers.StorageKeyManager.
func (p *Provider) DisableStorageKey(ctx context.Context, in providers.StorageKeyInput) error {
	return p.changeStorageKey(ctx, in, "UpdateAccessKey", "switched off")
}

// EndStorageKey implements providers.StorageKeyManager.
func (p *Provider) EndStorageKey(ctx context.Context, in providers.StorageKeyInput) error {
	return p.changeStorageKey(ctx, in, "DeleteAccessKey", "deleted")
}

func (p *Provider) changeStorageKey(ctx context.Context, in providers.StorageKeyInput, action, what string) error {
	args, err := storageUser(in)
	if err != nil {
		return err
	}
	if err := notTheSigner(in.Creds, in.KeyID, what); err != nil {
		return err
	}
	args.Set("AccessKeyId", in.KeyID)
	if action == "UpdateAccessKey" {
		args.Set("Status", keyInactive)
	}
	return p.iamCall(ctx, in.Creds, action, args, nil)
}

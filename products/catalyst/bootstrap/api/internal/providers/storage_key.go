package providers

import "context"

// The sources of the key that opens a pack's object store, the values of
// spec.identity.objectStorageKey.source of its profile. The source says which
// of the two interfaces below the adapter has.
const (
	// StorageKeyOfInstallation: the pack's module makes an identity for the
	// object store alone. The adapter is a StorageKeyManager.
	StorageKeyOfInstallation = "installation"
	// StorageKeyOfOwner: the owner made the key and gave it as a credential
	// field. The adapter is a StorageKeyReader and no StorageKeyManager, so
	// there is no call that ends it.
	StorageKeyOfOwner = "owner"
	// StorageKeyIsCloudKey: the cloud key itself opens the store. The adapter
	// has neither; the key is ended as the cloud key is, or not at all.
	StorageKeyIsCloudKey = "cloud-key"
	// StorageKeyNone: the store is the installation's own and no key of a cloud
	// opens it. The adapter has neither.
	StorageKeyNone = "none"
)

// StorageKeyInput names one key of the object store.
type StorageKeyInput struct {
	// Creds are the credentials the call is signed with: the cloud key on a pack
	// whose installation makes the storage key, the storage key itself on one
	// whose owner gave it.
	Creds ProviderCreds
	// Identity is the cloud's name of the identity that holds the key. A pack
	// whose storage key has no identity of its own ignores it.
	Identity string
	KeyID    string
}

// StorageKeyReader reads the separate key of a pack's object store. It changes
// nothing.
type StorageKeyReader interface {
	// ReadStorageKeys returns every key that the reader can see beside KeyID:
	// all keys of the identity, or the owner's one key, whose Active then says
	// whether the store accepts it. An identity that is not one of an object
	// store is an *OwnKeyError. A key that is in no answer is not there.
	ReadStorageKeys(ctx context.Context, in StorageKeyInput) (OwnKeys, error)
}

// StorageKeyManager switches off and ends a key that the installation made for
// its object store. Neither method decides whether the key may be ended: package
// storagekey does, and nothing else calls them. An *OwnKeyError says that the
// cloud changed nothing; after any other error the state is read again.
type StorageKeyManager interface {
	StorageKeyReader
	// IdentityAddress is that of OwnKeyManager: the address of the identity
	// service that ends the key, which the record of a measurement names.
	IdentityAddress(creds ProviderCreds) (string, error)
	DisableStorageKey(ctx context.Context, in StorageKeyInput) error
	// EndStorageKey deletes the key, which cannot be undone.
	EndStorageKey(ctx context.Context, in StorageKeyInput) error
}

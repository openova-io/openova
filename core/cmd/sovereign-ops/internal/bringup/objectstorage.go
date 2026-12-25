package bringup

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

// The key pair of a region's object storage. A cloud whose object storage signs
// with the account's own key has that key in flux-system/object-storage; a
// hand-over or a rotation that revokes the account's key must first replace it
// there, or the registry, the backups and the state back end stop.
//
// Flux renders object-storage from the seed Secret of the region (clusters/
// _template/bootstrap-secrets) every few minutes, so a write of object-storage
// itself is undone: the seed is the one place to write.

const (
	seedNamespace, seedName       = "flux-system", "bootstrap-seed"
	storageNamespace, storageName = "flux-system", "object-storage"
)

// The two parts of a key pair, by the names this package gives them.
const (
	StorageAccessKey = "access-key"
	StorageSecretKey = "secret-key"
)

// seedStorageKeys are the keys of the seed that hold the pair. The seed holds
// each value as base64 text, which object-storage takes as its data.
var seedStorageKeys = map[string]string{StorageAccessKey: "OBJECT_STORAGE_ACCESS_KEY", StorageSecretKey: "OBJECT_STORAGE_SECRET_KEY"}

// storageCopy is a Secret made from object-storage. rolls is one whose
// workloads take the pair as environment, fixed at their start: they carry a
// new pair only once rolled. The others are read again at each use.
type storageCopy struct {
	Reader
	rolls bool
}

func sameNames(ns string) Reader {
	return Reader{Namespace: ns, Secret: storageName, Fields: map[string]string{StorageAccessKey: "s3-access-key", StorageSecretKey: "s3-secret-key"}}
}

// storageCopies are the Secrets the kit makes from object-storage, the same in
// every region of every cloud: one that is absent is not made yet, or is named
// wrongly here, and holds the old key's revoke back. A copy the reflector makes
// is listed when clusters/_template/bootstrap-secrets/object-storage.yaml names
// its namespace.
var storageCopies = []storageCopy{
	// The registry (kit slot 19): environment, rolled by Reloader.
	{Reader{Namespace: "harbor", Secret: "harbor-objectstorage-credentials",
		Fields: map[string]string{StorageAccessKey: "REGISTRY_STORAGE_S3_ACCESSKEY", StorageSecretKey: "REGISTRY_STORAGE_S3_SECRETKEY"}}, true},
	// The backup tool (kit slot 34): a mounted file, read at each backup.
	{Reader{Namespace: "velero", Secret: "velero-objectstorage-credentials", INIKey: "cloud",
		Fields: map[string]string{StorageAccessKey: "aws_access_key_id", StorageSecretKey: "aws_secret_access_key"}}, false},
	// The state back end of the Workspaces: environment of the provider pod,
	// rolled by Reloader.
	{sameNames("crossplane-system"), true},
	// The copy for the Jobs of the secrets store, which mount it at each run.
	{sameNames("openbao"), false},
	// The copy for the shared databases (kit slots 16a, 16c and 16d): the
	// instance reads it through the API at each archive and each backup.
	{sameNames("shared-data"), false},
}

// WriteObjectStorage makes the seed of one region hold the key pair, from which
// Flux renders the region's object-storage Secret. It returns whether it wrote.
func WriteObjectStorage(ctx context.Context, api API, pair map[string]string) (bool, error) {
	enc := map[string]string{}
	for f := range seedStorageKeys {
		v := strings.TrimSpace(pair[f])
		if v == "" {
			return false, fmt.Errorf("the key pair of the object storage has no %s", f)
		}
		enc[f] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	return Write(ctx, api, seedNamespace, seedName, seedStorageKeys, enc)
}

// ObjectStorageConsumers are, per region, the Secret object-storage and each
// Secret the kit makes from it, as rotation consumers that compare with the
// Fingerprint of the key pair.
func ObjectStorageConsumers(regions []Region) []rotation.Consumer {
	var out []rotation.Consumer
	for _, g := range regions {
		out = append(out, storageSecret{bringUpSecret{region: g, ns: storageNamespace, name: storageName, keys: sameNames("").Fields}})
		for _, c := range storageCopies {
			out = append(out, storageReader{reader{region: g, r: c.Reader}, c.rolls})
		}
	}
	return out
}

type storageSecret struct{ bringUpSecret }

func (s storageSecret) Name() string {
	return "region " + s.region.Name + ": the Secret " + s.ns + "/" + s.name + " that Flux renders from " + seedNamespace + "/" + seedName
}

type storageReader struct {
	reader
	rolls bool
}

func (c storageReader) Name() string {
	if c.rolls {
		return c.reader.Name()
	}
	return "region " + c.region.Name + ": Secret " + c.r.Namespace + "/" + c.r.Secret
}

// Carries is false, with an error that says so, when the region has no such
// Secret: every region has each copy, so its absence proves nothing about the
// key its reader runs on.
func (c storageReader) Carries(ctx context.Context, fingerprint string) (bool, error) {
	values, changed, err := c.rendered(ctx)
	if err != nil {
		return false, err
	}
	if Fingerprint(values) != fingerprint {
		return false, nil
	}
	if !c.rolls {
		return true, nil
	}
	lag, _, err := c.rolled(ctx, changed)
	if err != nil {
		return false, err
	}
	// A Secret no workload reads is on no old key: rolled names that apart.
	if lag != "" && lag != c.noWorkload() {
		return false, errors.New(lag)
	}
	return true, nil
}

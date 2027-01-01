package bringup

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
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
// primaryOnly is one whose namespace exists in the primary region alone.
type storageCopy struct {
	Reader
	rolls       bool
	primaryOnly bool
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
		Fields: map[string]string{StorageAccessKey: "REGISTRY_STORAGE_S3_ACCESSKEY", StorageSecretKey: "REGISTRY_STORAGE_S3_SECRETKEY"}}, true, false},
	// The backup tool (kit slot 34): a mounted file, read at each backup.
	{Reader{Namespace: "velero", Secret: "velero-objectstorage-credentials", INIKey: "cloud",
		Fields: map[string]string{StorageAccessKey: "aws_access_key_id", StorageSecretKey: "aws_secret_access_key"}}, false, false},
	// The state back end of the Workspaces: environment of the provider pod,
	// rolled by Reloader.
	{sameNames("crossplane-system"), true, false},
	// The copy for the Jobs of the secrets store, which mount it at each run.
	{sameNames("openbao"), false, false},
	// The copy for the shared databases (kit slots 16a, 16c and 16d): the
	// instance reads it through the API at each archive and each backup.
	{sameNames("shared-data"), false, false},
	// The copies for the databases the platform's own charts bring (slots 10,
	// 11, 11a, 16b and 86), read the same way. The Git bundle Job of namespace
	// gitea mounts its copy anew at each run.
	{sameNames("gitea"), false, false},
	{sameNames("powerdns"), false, false},
	{sameNames("powerdns-admin"), false, false},
	{sameNames("cnpg"), false, false},
	{sameNames("ate-system"), false, false},
	// Slots 13, 13f, 13g and 83 run in the primary region only, and their
	// namespaces with them. Slot 13g makes its namespace only where the
	// Sovereign uses the notification service.
	{sameNames("org-services"), false, true},
	{sameNames("chargeback"), false, true},
	{sameNames("notification"), false, true},
	{sameNames("ops-records"), false, true},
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
			out = append(out, storageReader{reader{region: g, r: c.Reader}, c.rolls, c.primaryOnly})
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
	rolls       bool
	primaryOnly bool
}

func (c storageReader) Name() string {
	if c.rolls {
		return c.reader.Name()
	}
	return "region " + c.region.Name + ": Secret " + c.r.Namespace + "/" + c.r.Secret
}

// Carries is false, with an error that says so, when the region has no such
// Secret: every region has each copy, so its absence proves nothing about the
// key its reader runs on. A primaryOnly copy is the exception: where its whole
// namespace is absent, nothing there reads any key.
func (c storageReader) Carries(ctx context.Context, fingerprint string) (bool, error) {
	if c.primaryOnly {
		there, err := c.namespaceExists(ctx)
		if err != nil {
			return false, err
		}
		if !there {
			return true, nil
		}
	}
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

// namespaceExists reads the copy's namespace. Only the API server's own "not
// found" says it is absent; any other answer is an error.
func (c storageReader) namespaceExists(ctx context.Context) (bool, error) {
	path := "/api/v1/namespaces/" + c.r.Namespace
	code, body, err := c.region.API.Get(ctx, path)
	if err != nil {
		return false, err
	}
	switch code {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, apiError(http.MethodGet, path, code, body)
}

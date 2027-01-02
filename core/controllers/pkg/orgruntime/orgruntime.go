// Package orgruntime names the backup of the database of an Organization's agent
// runtime, once for the two that make it (docs/adr/0083): the API orders the
// bucket in the cluster's object store, whose chart writes the login into the
// secret store, and the Organization controller delivers that login to the
// release of the runtime. No customer orders this release, so there is no
// Application whose binding would carry the path between them; both compute it
// from the Organization.
package orgruntime

import (
	"crypto/sha256"
	"encoding/binary"
	"strconv"
)

const (
	// KitNamespace is the namespace of the installation's own releases.
	KitNamespace = "flux-system"
	// Release is the chart of the agent runtime, the name of the installation's
	// own release of it and of the release in an Organization's namespace.
	Release = "bp-kagent"
	// Database is the CloudNativePG Cluster the release brings
	// (platform/kagent/chart/templates/organization-postgres.yaml).
	Database = Release + "-postgres"
	// ObjectStore is the release and the chart that make a bucket in the
	// cluster's object store.
	ObjectStore = "bp-object-bucket"
	// BackupAlias is the alias of the backup's bucket. It is the platform's: no
	// Application's binding on ObjectStore may have it.
	BackupAlias = "agent-runtime-backup"
	// BackupSecret is the Secret the login is delivered in.
	BackupSecret = Release + "-backup-store"
	// OrganizationIDAnnotation holds the identity of an Organization: another one
	// for an Organization made again under the slug of a removed one.
	OrganizationIDAnnotation = "catalyst.openova.io/organization-id"
)

// BackupEpoch is the epoch of the backup's binding: one per life of an
// Organization, so that one made again under an old slug never takes the login of
// the one before it. An Organization without an identity has the first epoch.
func BackupEpoch(organizationID string) string {
	if organizationID == "" {
		return "e1"
	}
	sum := sha256.Sum256([]byte(organizationID))
	var b [8]byte
	copy(b[2:], sum[:6]) // 48 bits: a whole number in every JSON reader
	return "e" + strconv.FormatUint(binary.BigEndian.Uint64(b[:])+1, 10)
}

// BackupKey is the key of the login in the secret store, below its mount, for the
// Organization whose namespace and identity these are.
func BackupKey(namespace, organizationID string) string {
	return namespace + "/backup/binding-" + BackupAlias + "/" + BackupEpoch(organizationID)
}

// BackupPath is the path of the binding of that login, as the chart that writes
// it takes it.
func BackupPath(namespace, organizationID string) string {
	return "mounted/data/" + BackupKey(namespace, organizationID)
}

package binding

import (
	"fmt"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// The bucket of a database's backup (docs/adr/0053): a requires entry with backupOf gets a binding no Pod reads,
// in a bucket outside the cluster where the Sovereign offers one.

// backupTier holds the bindings of the buckets that keep a database's backup: the External Secrets reader of the
// namespace reads it for the database operator, and no Pod's role does (platform/openbao, policy workload).
const backupTier = "backup"

// stem is mounted/data/<consumer namespace>/<readers>/binding-<alias>, a binding path without its epoch.
func stem(consumerNamespace, readers, alias string) string {
	return fmt.Sprintf("mounted/data/%s/%s/binding-%s", consumerNamespace, readers, alias)
}

// path is the binding path of r for a consumer in consumerNamespace, with epoch as its last segment: the backup
// tier for the backup of a database, else the tier of the entry's service account.
func (r *Resolved) path(consumerNamespace, epoch string) string {
	if r.BackupOf != "" {
		return stem(consumerNamespace, backupTier, r.Alias) + "/" + epoch
	}
	return pathStem(consumerNamespace, r.ServiceAccount, r.Alias) + epoch
}

// pendingPath is PendingPath in the tier of r.
func (r *Resolved) pendingPath(consumerNamespace string) string {
	return r.path(consumerNamespace, intent.PendingEpoch(r.Capability))
}

// backupImplementation is the implementation a backup gets when nobody chose one: a bucket of the cloud, outside
// the cluster the database runs in, where o offers it and the sovereign-admin leaves the choice open. Empty: the
// Sovereign's default.
func backupImplementation(o capability.Offer) string {
	if o.OrganizationChoice == "fixed" {
		return ""
	}
	for _, im := range o.Offered {
		if im.Implementation == "cloud-native" {
			return im.Blueprint
		}
	}
	return ""
}

// BackupNotice says that the backup of r lies in the cluster of the database it protects; empty for every other
// element.
func BackupNotice(r *Resolved) string {
	if r == nil || r.BackupOf == "" || r.Implementation.Implementation == "cloud-native" {
		return ""
	}
	return fmt.Sprintf("the backup of database %s (%s) goes to %s, a bucket inside this cluster: it does not outlive the cluster", r.BackupOf, r.Alias, r.Implementation.Blueprint)
}

// contextTier is the tier a Context's binding lies in: the backup tier for a bucket whose consumer is the
// database of an Application (consumer.database), else the shared one.
func contextTier(served string, consumer map[string]interface{}) string {
	if served == "object-storage" && text(consumer["database"]) != "" {
		return backupTier
	}
	return "shared"
}

// keepsBackups reports whether the shared instance of p whose InstanceFile is raw installs a chart that writes the
// binding of a backup. The file is written once (Project), so an instance may be older than this catalogue, and
// one Context its chart refuses would stop the Contexts of every Organization.
func keepsBackups(raw []byte) bool {
	var hr struct {
		Spec struct {
			Chart struct {
				Spec struct {
					Version string `json:"version"`
				} `json:"spec"`
			} `json:"chart"`
		} `json:"spec"`
	}
	return yaml.Unmarshal(raw, &hr) == nil && capability.KeepsBackupBindings(hr.Spec.Chart.Spec.Version)
}

// withoutBackups takes the backup Contexts of p's implementation out of bs, each with the reason: the shared
// instance of p is too old to write their bindings.
func withoutBackups(p capability.Placement, bs []SharedBinding) (in []SharedBinding, out []Refused) {
	for _, b := range bs {
		consumer, _ := b.Context["consumer"].(map[string]interface{})
		if b.Implementation == p.Blueprint && contextTier(b.Capability, consumer) == backupTier {
			out = append(out, Refused{b, fmt.Sprintf("the shared %s runs a chart that writes no binding of a database's backup; update it first", p.SharedInstance)})
			continue
		}
		in = append(in, b)
	}
	return in, out
}

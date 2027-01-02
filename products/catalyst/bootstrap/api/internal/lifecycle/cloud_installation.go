// The installation document of a Sovereign's cloud reaches the cluster of
// every region.
//
// A provider pack that serves more than one cloud installation is completed by
// an installation document: regions, zones and flavors of the one installation.
// A person applies it on the parent (cmd/cloud-installation). The Sovereign's
// own catalyst-api reads the same document from its own cluster
// (cloudprofile.InstallationFromCluster) and derives from it the sizes of a
// virtual machine, the flavors of a migration and the regions that can be
// added. So the hand-over delivers it, with the network registry and the
// infrastructure facts (runPostHandoverStateDelivery, handler file
// phase1_watch.go).
//
// The document is the one the deployment was made with
// (provisioner.DeploymentInstallation). The ConfigMap is built anew from it:
// it carries the document and nothing else that the parent's ConfigMap may
// hold. A pack that requires no document has none to deliver.
//
// The delivery is a state, not a step: InstallationLoop
// (cloud_installation_loop.go) looks at every region until each one holds the
// document. This file is one look.
//
// Who wins where a region holds another document: the parent, until it has read
// its own document back in that region once. What lies there before that is a
// leftover or a broken copy, never a decision of the Sovereign, also when the
// hand-over is on record already. After that, and after the hand-over, the
// Sovereign wins: it may change its document on purpose, so the parent never
// writes over it again. Not even over one that this parent cannot read: a newer
// Sovereign may write a form that an older parent does not know. The parent
// names such a region as not holding the document, and goes on looking. What
// was read back is kept in the record (InstallationDelivery.Delivered), so a
// restart does not forget it.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const cloudInstallationManager = "catalyst-api/cloud-installation"

// installationRegionTimeout bounds the calls to one region, so that a region
// that does not answer holds up neither the others nor the loop.
const installationRegionTimeout = 30 * time.Second

// RegionKey is the key of region idx of a request in the names of its
// kubeconfig and of its cluster; "" for the primary region. The index is the
// one of the request, as in OpenTofu's secondary_regions ("<cloudRegion>-<i>").
func RegionKey(rs provisioner.RegionSpec, idx int) string {
	if idx == 0 {
		return ""
	}
	return fmt.Sprintf("%s-%d", rs.CloudRegion, idx)
}

// installationDocuments returns the ConfigMaps of the documents that the
// clouds of the request require: none, one, or one per cloud. The name that
// the record stores belongs to the home cloud, the first group; for another
// cloud the parent's documents decide.
func installationDocuments(ctx context.Context, req *provisioner.Request) ([]*unstructured.Unstructured, error) {
	ctx, cancel := context.WithTimeout(ctx, installationRegionTimeout)
	defer cancel()
	var out []*unstructured.Unstructured
	for i, group := range provisioner.ProviderGroups(req) {
		stored := ""
		if i == 0 {
			stored = req.Installation
		}
		cm, err := cloudInstallationConfigMap(ctx, group.Provider, req.CloudAccount(group.Provider), stored)
		if err != nil {
			return nil, fmt.Errorf("the document of %s: %w", group.Provider, err)
		}
		if cm != nil && !slices.ContainsFunc(out, func(o *unstructured.Unstructured) bool { return o.GetName() == cm.GetName() }) {
			out = append(out, cm)
		}
	}
	return out, nil
}

// installationTargets returns the cluster ids that have to hold the document,
// the primary first: every cluster of the deployment that the cache lists, and
// every region of the request that it does not list. A region without a cloud
// region in its spec is recognised by its index.
func installationTargets(req *provisioner.Request, deploymentID string, listed []string) (targets []string, absent map[string]bool) {
	targets, absent = slices.Clone(listed), map[string]bool{}
	for i := range max(1, len(req.Regions)) {
		id := deploymentID
		if i > 0 {
			id += "-" + RegionKey(req.Regions[i], i)
		}
		if !slices.ContainsFunc(listed, func(have string) bool {
			return have == id || (i > 0 && strings.HasSuffix(have, fmt.Sprintf("-%d", i)))
		}) {
			targets, absent[id] = append(targets, id), true
		}
	}
	return NetworkRegistryClusters(targets, deploymentID), absent
}

// reconcileInstallation is one look: it makes every region of req hold every
// required document and returns what it saw. ownVersion says that the
// installation has taken over. last is the look before, or nil: what it read
// back stays on record, also through a look that reaches no region.
func reconcileInstallation(ctx context.Context, req *provisioner.Request, deploymentID string, clusters Clusters, ownVersion bool, last *store.InstallationDelivery) store.InstallationDelivery {
	out := store.InstallationDelivery{Delivered: map[string][]string{}}
	if last != nil {
		maps.Copy(out.Delivered, last.Delivered)
	}
	docs, err := installationDocuments(ctx, req)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	if len(docs) == 0 {
		out.Complete = true
		return out
	}
	for _, cm := range docs {
		out.Documents = append(out.Documents, cm.GetName())
	}
	listed, err := deploymentClusters(clusters, deploymentID)
	if err != nil && !errors.Is(err, ErrNoRegionCluster) {
		out.Error = err.Error()
		return out
	}
	targets, absent := installationTargets(req, deploymentID, listed)
	held, differs := true, false
	for _, id := range targets {
		region := store.InstallationRegion{Cluster: id}
		if absent[id] {
			err = errors.New("the parent's cluster cache does not hold this region")
		} else {
			var own, delivered []string
			own, delivered, err = holdInstallation(ctx, clusters, id, docs, ownVersion, out.Delivered[id])
			if len(delivered) > 0 {
				out.Delivered[id] = delivered
			}
			if len(own) > 0 {
				differs = true
				region.Detail = "keeps its own version of " + strings.Join(own, ", ")
			}
		}
		if region.Held = err == nil; !region.Held {
			region.Detail, held = err.Error(), false
		}
		out.Regions = append(out.Regions, region)
	}
	out.Complete, out.Differs = held && !differs, held && differs
	return out
}

// holdInstallation makes the cluster id hold docs. before names the documents
// that were read back there at an earlier look; delivered is before with what
// this look read back. own names the documents that the region keeps in its own
// version. A document that fails does not hold up the next one.
func holdInstallation(ctx context.Context, clusters Clusters, id string, docs []*unstructured.Unstructured, ownVersion bool, before []string) (own, delivered []string, err error) {
	ctx, cancel := context.WithTimeout(ctx, installationRegionTimeout)
	defer cancel()
	delivered = slices.Clone(before)
	dyn, err := clusters.DynamicClientFor(id)
	if err != nil {
		return nil, delivered, err
	}
	var failed []error
	for _, cm := range docs {
		keeps, err := holdDocument(ctx, dyn, cm, ownVersion && slices.Contains(before, cm.GetName()))
		switch {
		case err != nil:
			failed = append(failed, err)
		case keeps:
			own = append(own, cm.GetName())
		case !slices.Contains(delivered, cm.GetName()):
			delivered = append(delivered, cm.GetName())
		}
	}
	return own, delivered, errors.Join(failed...)
}

// holdDocument makes one cluster hold want and reads it back. A document that is
// there already is not written again. theirs: the document of this region is the
// installation's own, so another version of it is kept, never written over.
func holdDocument(ctx context.Context, dyn dynamic.Interface, want *unstructured.Unstructured, theirs bool) (keeps bool, err error) {
	at := dyn.Resource(configMapsGVR).Namespace(want.GetNamespace())
	live, err := at.Get(ctx, want.GetName(), metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return false, fmt.Errorf("read %s: %w", want.GetName(), err)
	case sameInstallation(live, want):
		return false, nil
	case theirs:
		if err := readableInstallation(live, want); err != nil {
			return false, fmt.Errorf("%s was delivered once and is not written over, but what the region holds now cannot be used: %w", want.GetName(), err)
		}
		return true, nil
	}
	if err := applyConfigMapAs(ctx, dyn, cloudInstallationManager, want); err != nil {
		return false, fmt.Errorf("write %s: %w", want.GetName(), err)
	}
	live, err = at.Get(ctx, want.GetName(), metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("read %s back: %w", want.GetName(), err)
	}
	if !sameInstallation(live, want) {
		return false, fmt.Errorf("read %s back: it holds another document", want.GetName())
	}
	return false, nil
}

// readableInstallation says why live is no document that the Sovereign can use:
// it reads its document by the label and with the check that is made here.
func readableInstallation(live, want *unstructured.Unstructured) error {
	if live.GetLabels()[cloudprofile.InstallationLabel] != want.GetLabels()[cloudprofile.InstallationLabel] {
		return fmt.Errorf("it does not carry the label %s", cloudprofile.InstallationLabel)
	}
	data, _, err := unstructured.NestedString(live.Object, "data", cloudprofile.InstallationKey)
	if err != nil {
		return err
	}
	have, err := cloudprofile.CheckInstallation(provisioner.ProvidersDir, []byte(data))
	if err != nil {
		return err
	}
	if name := cloudprofile.InstallationConfigMapPrefix + have.Metadata.Name; name != live.GetName() {
		return fmt.Errorf("it is the document of %s", name)
	}
	return nil
}

// sameInstallation reports whether live is a ConfigMap that the reader of the
// document finds (by the label) and carries the document of want.
func sameInstallation(live, want *unstructured.Unstructured) bool {
	have, found, err := unstructured.NestedString(live.Object, "data", cloudprofile.InstallationKey)
	wanted, _, _ := unstructured.NestedString(want.Object, "data", cloudprofile.InstallationKey)
	return err == nil && found && have == wanted &&
		live.GetLabels()[cloudprofile.InstallationLabel] == want.GetLabels()[cloudprofile.InstallationLabel]
}

// cloudInstallationConfigMap builds the ConfigMap of the deployment's
// installation document; nil when the pack requires none.
func cloudInstallationConfigMap(ctx context.Context, provider, account, stored string) (*unstructured.Unstructured, error) {
	name, _, err := provisioner.DeploymentInstallation(ctx, provider, account, stored)
	if err != nil || name == "" {
		return nil, err
	}
	if provisioner.ReadInstallation == nil {
		return nil, errors.New("the installation documents of the parent cannot be read here")
	}
	data, err := provisioner.ReadInstallation(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("installation %q: %w", name, err)
	}
	raw, err := cloudprofile.InstallationConfigMap(provisioner.ProvidersDir, data)
	if err != nil {
		return nil, fmt.Errorf("installation %q: %w", name, err)
	}
	cm := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(raw, &cm.Object); err != nil {
		return nil, fmt.Errorf("installation %q: %w", name, err)
	}
	return cm, nil
}

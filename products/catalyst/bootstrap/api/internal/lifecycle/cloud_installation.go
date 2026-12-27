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
package lifecycle

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const cloudInstallationManager = "catalyst-api/cloud-installation"

// ApplyCloudInstallation server-side applies the document's ConfigMap.
func ApplyCloudInstallation(ctx context.Context, dyn dynamic.Interface, cm *unstructured.Unstructured) error {
	return applyConfigMapAs(ctx, dyn, cloudInstallationManager, cm)
}

// DeliverCloudInstallation applies the installation document of a deployment
// of provider, whose record stores stored, to every cluster of the deployment.
// It returns one line per cluster, or one line that says why there is nothing
// to deliver.
func DeliverCloudInstallation(ctx context.Context, provider, stored, deploymentID string, clusters Clusters, apply ApplyFunc) []string {
	cm, source, err := cloudInstallationConfigMap(ctx, provider, stored)
	if err != nil {
		return []string{"not delivered: " + err.Error()}
	}
	if cm == nil {
		return []string{"none to deliver: the pack requires no installation document"}
	}
	ids, err := deploymentClusters(clusters, deploymentID)
	if err != nil {
		return []string{"not delivered: " + err.Error()}
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		dyn, err := clusters.DynamicClientFor(id)
		if err == nil {
			err = apply(ctx, dyn, cm.DeepCopy())
		}
		if err != nil {
			out = append(out, fmt.Sprintf("%s: %v", id, err))
			continue
		}
		out = append(out, fmt.Sprintf("%s: %s delivered (%s)", id, cm.GetName(), source))
	}
	return out
}

// cloudInstallationConfigMap builds the ConfigMap of the deployment's
// installation document and says where its name was found; nil when the pack
// requires none.
func cloudInstallationConfigMap(ctx context.Context, provider, stored string) (*unstructured.Unstructured, string, error) {
	name, source, err := provisioner.DeploymentInstallation(ctx, provider, stored)
	if err != nil || name == "" {
		return nil, "", err
	}
	if provisioner.ReadInstallation == nil {
		return nil, "", errors.New("the installation documents of the parent cannot be read here")
	}
	data, err := provisioner.ReadInstallation(ctx, name)
	if err != nil {
		return nil, "", fmt.Errorf("installation %q: %w", name, err)
	}
	raw, err := cloudprofile.InstallationConfigMap(provisioner.ProvidersDir, data)
	if err != nil {
		return nil, "", fmt.Errorf("installation %q: %w", name, err)
	}
	cm := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(raw, &cm.Object); err != nil {
		return nil, "", fmt.Errorf("installation %q: %w", name, err)
	}
	return cm, source, nil
}

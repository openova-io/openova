package controller

// agent_database_clients.go: which Pods the Pod Certificate signer admits as
// clients of an Organization's agent database.
//
// The kagent controller of an Organization's agent runtime opens its session
// database with a Pod Certificate and no password. The signer
// (podcertificate-controller, slot 86 of the bootstrap kit) gives a PostgreSQL
// client certificate only to a service account of its list, and that list is a
// value of the cluster's release bp-kagent. So the list is derived here from
// the live agent spaces, as the router's caller list is, and written into one
// ConfigMap in flux-system that the release reads as a values document
// (valuesFrom). Flux watches the ConfigMap by its label and upgrades the
// release when the list changes.
//
// The kit seeds the ConfigMap with the empty list. The controller only updates
// it: a right to create could not be limited to one name (Kubernetes RBAC), and
// this one would lie in the namespace of the kit's own releases.

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
)

const (
	// AgentDatabaseClientsConfigMap holds the signer's client list.
	AgentDatabaseClientsConfigMap = "bp-kagent-organization-database-clients"
	agentDatabaseClientsNamespace = kitKagentNamespace
	agentDatabaseClientsKey       = "values.yaml"
)

// deriveDatabaseClients is the values document that admits the kagent
// controller of each live agent space, by its namespace and service account,
// as the users of its session database.
func deriveDatabaseClients(live []string) (string, error) {
	clients := make([]string, 0, len(live))
	for _, slug := range live {
		clients = append(clients, slug+"/"+gitops.AgentRuntimeControllerAccount+"="+strings.Join(gitops.AgentRuntimeDatabaseUsers, ","))
	}
	b, err := yaml.Marshal(map[string]any{"substrate-podcert": map[string]any{"postgresClients": clients}})
	if err != nil {
		return "", fmt.Errorf("write the agent databases' client list: %w", err)
	}
	return string(b), nil
}

// writeDatabaseClients writes the list of the live spaces into the seed.
func (w *AgentSpaceWriter) writeDatabaseClients(ctx context.Context) error {
	live, err := w.liveAgentSpaces(ctx)
	if err != nil {
		return err
	}
	value, err := deriveDatabaseClients(live)
	if err != nil {
		return err
	}
	var cm corev1.ConfigMap
	if err := w.Reader.Get(ctx, types.NamespacedName{Namespace: agentDatabaseClientsNamespace, Name: AgentDatabaseClientsConfigMap}, &cm); err != nil {
		return fmt.Errorf("read the agent databases' client list %s/%s: %w", agentDatabaseClientsNamespace, AgentDatabaseClientsConfigMap, err)
	}
	if v, ok := cm.Data[agentDatabaseClientsKey]; ok && v == value {
		return nil
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[agentDatabaseClientsKey] = value
	if err := w.Client.Update(ctx, &cm); err != nil {
		return fmt.Errorf("update the agent databases' client list %s/%s: %w", agentDatabaseClientsNamespace, AgentDatabaseClientsConfigMap, err)
	}
	return nil
}

// withdrawConfigs takes a removed Organization out of every derived
// configuration. A list that does not exist admits nobody: nothing to withdraw.
func (w *AgentSpaceWriter) withdrawConfigs(ctx context.Context) error {
	if err := w.writeConfigs(ctx); err != nil {
		return err
	}
	if err := w.writeDatabaseClients(ctx); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

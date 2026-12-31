// Package platformscope is the one definition of which Pods inside a platform
// release are the customer's own usage. Two programs of two Go modules apply
// it: the organization controller (which quota a Pod is admitted against) and
// the usage collector of the billing (whose bill the Pod appears on). They must
// never disagree, or a customer pays for what its plan did not count.
//
// The file exists twice, byte for byte, because the billing module imports
// nothing of the platform's modules:
//
//	core/controllers/pkg/platformscope/platformscope.go
//	products/chargeback/internal/adapter/openova/platformscope/platformscope.go
//
// Change the first and copy it over the second; TestSharedDefinitionIsOneText
// of the collector is red while they differ. The file imports nothing.
package platformscope

// ComponentLabel is the Pod label that names a Pod's part in its release.
const ComponentLabel = "app.kubernetes.io/component"

// AgentPod is the ComponentLabel value of a Pod that runs one agent of an
// Organization. The agent workspace starts it, so it carries the labels of a
// platform release, but the agent works for the customer.
const AgentPod = "agent-pod"

// CustomerComponents are the ComponentLabel values that are the customer's
// usage whatever platform release the Pod belongs to: such a Pod counts in the
// plan the customer bought and on its bill, never as the platform's own.
func CustomerComponents() []string {
	return []string{AgentPod}
}

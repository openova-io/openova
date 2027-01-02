package operations

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
)

// The reasons of a cluster that does not encrypt the traffic between its
// machines, or not in one way.
const (
	WorkerReasonClear = "ClusterNotEncrypted"
	WorkerReasonMixed = "EncryptionNotUniform"
)

var ciliumNodeList = schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNodeList"}

// encryption reads how the network agents are told to encrypt, and whether each
// node says it does. With a reason no machine may join, and a joined one is not
// ready. The worker's own node counts once it has joined: then it must say so.
func (p *workerPass) encryption(ctx context.Context, cluster []corev1.Node, joined bool) (mode, reason, message string, err error) {
	config := &corev1.ConfigMap{}
	if err := p.Reader.Get(ctx, types.NamespacedName{Namespace: metav1.NamespaceSystem, Name: "cilium-config"}, config); err != nil {
		return "", "", "", fmt.Errorf("read how the cluster encrypts the traffic between its machines: %w", err)
	}
	if len(config.Data) == 0 {
		return "", "", "", errors.New("read how the cluster encrypts the traffic between its machines: the settings of the network agent are empty")
	}
	wireguard, ipsec := config.Data["enable-wireguard"] == "true", config.Data["enable-ipsec"] == "true"
	switch {
	case wireguard && ipsec:
		return "", WorkerReasonMixed, "the network agent is told to encrypt with WireGuard and with IPsec at once: no machine joins until it is told one", nil
	case wireguard:
		mode = runner.EncryptionWireGuard
	case ipsec:
		mode = runner.EncryptionIPsec
	default:
		return "", WorkerReasonClear, "the cluster does not encrypt the traffic between its machines, so a second machine would talk in the clear. " +
			"Where the cluster is one server of its owner: give it a kernel with WireGuard or IPsec and run firstboot machine-encryption --turn-on there; the machine joins after that", nil
	}
	nodes := &unstructured.UnstructuredList{}
	nodes.SetGroupVersionKind(ciliumNodeList)
	if err := p.Reader.List(ctx, nodes); err != nil {
		return "", "", "", fmt.Errorf("read how each node encrypts: %w", err)
	}
	says := map[string]string{}
	for i := range nodes.Items {
		says[nodes.Items[i].GetName()] = nodeEncryption(&nodes.Items[i])
	}
	var other []string
	for _, n := range cluster {
		if (joined || n.Name != p.w.Name) && says[n.Name] != mode {
			other = append(other, n.Name)
		}
	}
	if len(other) > 0 {
		slices.Sort(other)
		return mode, WorkerReasonMixed, "the cluster encrypts the traffic between its machines with " + mode + ", and these nodes do not say that they do: " + strings.Join(other, ", "), nil
	}
	return mode, "", "", nil
}

// nodeEncryption is how a node's agent says it encrypts: with WireGuard it
// publishes its public key, with IPsec the number of the key it uses, 1 to 15.
func nodeEncryption(n *unstructured.Unstructured) string {
	if n.GetAnnotations()["network.cilium.io/wg-pub-key"] != "" {
		return runner.EncryptionWireGuard
	}
	if key, _, _ := unstructured.NestedInt64(n.Object, "spec", "encryption", "key"); key >= 1 && key <= 15 {
		return runner.EncryptionIPsec
	}
	return ""
}

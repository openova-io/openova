package gitops

// modelTrialFenceDoc is the host-apps-tree filename of the fence around the
// model trial of the agent workspace.
const modelTrialFenceDoc = "agenity-model-trial-fence.yaml"

// modelTrialFenceTemplate closes the Pod of the model trial (AIP-620,
// products/agenity/chart/templates/model-trial.yaml), in which the commands of
// the measured models run: it denies every address but the cluster DNS and the
// Pods of the model gateway. allow-gateway-and-apiserver opens those two for
// every Pod of the namespace, and more; a deny wins over every allow. The
// policy itself opens nothing and selects no other Pod, so an Organization
// without a trial has no use of it and no harm from it.
const modelTrialFenceTemplate = `apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: agenity-model-trial-fence
  namespace: {{ .AppNamespace }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
    catalyst.openova.io/component: agenity-model-trial-fence
spec:
  endpointSelector:
    matchLabels:
      app.kubernetes.io/name: agenity-model-trial
  enableDefaultDeny:
    ingress: false
    egress: false
  egressDeny:
    # Every other Pod, of every cluster of the mesh.
    - toEndpoints:
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: Exists
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:io.kubernetes.pod.namespace
              operator: NotIn
              values:
                - "kube-system"
                - "model-gateway"
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: In
              values:
                - "kube-system"
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:k8s-app
              operator: NotIn
              values:
                - "kube-dns"
        - matchExpressions:
            - key: k8s:io.kubernetes.pod.namespace
              operator: In
              values:
                - "model-gateway"
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
            - key: k8s:catalyst.openova.io/model-plane
              operator: NotIn
              values:
                - "gateway"
    # The nodes, the Kubernetes API, the platform's own front door, the internet.
    - toEntities:
        - host
        - remote-node
        - kube-apiserver
        - ingress
        - world
`

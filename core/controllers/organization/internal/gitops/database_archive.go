package gitops

// databaseArchiveDoc is the host-apps-tree filename of the way from the
// Organization's databases to the store of their backups.
const databaseArchiveDoc = "database-archive.yaml"

// databaseArchiveTemplate opens that way (docs/adr/0083). Every database of an
// Organization archives its changes and its daily base backup into a bucket: of
// the object store in the cluster, or of the cloud where the Sovereign offers
// one, and the cloud serves its buckets on public addresses. The egress of every
// Pod of the namespace is closed but for what a policy opens
// (ciliumNetworkPolicyTemplate), and the chart of a database does not know where
// its bucket lies, so the namespace opens both.
//
// The collector of the cluster reads the metrics of the same Pods, which say
// that an archive fails (the alerts DatabaseArchiveFailing and
// DatabaseArchiveWaiting); the ingress of every Pod of the namespace is closed
// but for what a policy opens, as well.
//
// The rule is for the Pods the database operator makes and for no other: the
// instances, which archive, and the Job that restores a database into an empty
// one, which reads. A connection pool reads no backup. The Pods the vCluster
// syncs are left out by name: the organization fence denies them every other
// namespace, but not the internet, and they run what a customer labels.
const databaseArchiveTemplate = `apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: allow-database-archive
  namespace: {{ .AppNamespace }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
    catalyst.openova.io/component: database-archive
spec:
  endpointSelector:
    matchExpressions:
      - key: cnpg.io/cluster
        operator: Exists
      - key: cnpg.io/podRole
        operator: NotIn
        values:
          - pooler
      - key: vcluster.loft.sh/managed-by
        operator: DoesNotExist
  ingress:
    # The collector of the cluster, the metrics of an instance only.
    - fromEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: opentelemetry
      toPorts:
        - ports:
            - port: "9187"
              protocol: TCP
  egress:
    # The object store in the cluster, its S3 gateway only.
    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: seaweedfs
            k8s:app.kubernetes.io/component: s3
      toPorts:
        - ports:
            - port: "8333"
              protocol: TCP
    # The object store of the cloud.
    - toEntities:
        - world
      toPorts:
        - ports:
            - port: "443"
              protocol: TCP
`

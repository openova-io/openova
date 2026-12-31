package bootstrapkit

// NET-165: ring 4 of default deny, the kernel namespaces. The eleven
// namespaces of the ring (cnpg-system, crossplane-system,
// external-secrets-system, kyverno, cluster-autoscaler, the two namespaces of
// the clouds' disk drivers, cert-manager, openbao, flux-system and
// kube-system) have their allow files
// (platform/network-policies/chart/templates/allow/<namespace>.yaml, and
// cloud-drivers.yaml for the namespaces of chart value cloudDrivers, which a
// provider pack names) and are not in enforcedNamespaces of kit slot 26:
// NET-166 enforces them after the 24-hour audit run, kube-system last. Until
// then this test judges the files by a render of the chart with the values
// of slot 26 and every ring enforced as a test value (n165Render), and holds:
//
//  1. the kit: slot 26 names no namespace of the ring, passes meshPeers from
//     the kit key CILIUM_MESH_PEERS_JSON that the mesh layer reads, and its
//     render enforces nothing of ring 4 and is byte for byte the render of a
//     copy of the chart without the ring's files;
//  2. with every ring enforced, each namespace of the ring has one allow
//     object;
//  3. every edge (n165Edges, the edges step 3 reads from the values and the
//     code, and the mirror of every rule of rings 1 to 3 that names a
//     namespace of the ring) is admitted on each of its sides that is under
//     default deny, and no allow object of the ring admits an edge of
//     n165Unconfigured, nor a flow of n165DeniedDialed, which a line of the
//     tree dials and a row of audit/intended-denials.yaml names;
//  4. every rule of the ring is an edge;
//  5. over the whole render, the namespaces of the Organizations are named by
//     exactly the rules of n165OrgRules, and the cloud's API ranges by
//     exactly the rules of n165RangeRules;
//  6. the components the walk calls host-network are on the host network in
//     their charts, and the labels the pods rules select by are the labels the
//     charts give;
//  7. the dial table holds, for each namespace of the ring that exists on
//     every cloud, an allow row and a deny row that only its own allow object
//     decides, and no row for the namespaces of the clouds' disk drivers.
//
// The judge is the one of ring 3 (n164Admits: the endpoint selectors of each
// rule list, the cluster key, ports with endPort and the protocol).

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var n165Ring4 = []string{"cnpg-system", "crossplane-system", "external-secrets-system", "kyverno", "cluster-autoscaler", "hcloud-csi", "huawei-evs-csi", "cert-manager", "openbao", "flux-system", "kube-system"}

// n165DriverNS are the namespaces of the clouds' disk drivers (kit slots 55a
// and 55b): each exists on one cloud only, and the test gives them as the
// value cloudDrivers with the ports their charts probe (the healthz port of
// the hcloud-csi controller and node plugin, upstream values
// containerPorts.healthz; the four sidecars and the health port of the
// huawei-evs-csi controller, platform/huawei-evs-csi/chart/templates/
// controller-deployment.yaml lines 86 to 198).
var n165DriverNS = map[string][]int{
	"hcloud-csi":     {9808},
	"huawei-evs-csi": {8080, 8081, 8082, 8083, 9809},
}

const (
	n165Resolver    = "100.125.1.250"
	n165Peer        = "198.51.100.7"
	n165PeerPort    = 12379
	n165ObjectStore = "obs.example.test"
	n165Metadata    = "169.254.169.254"
	// n165CloudAPI is the value cloudApiNames the test gives, a pattern of the
	// cloud's API, and n165CloudHost a service name under it.
	n165CloudAPI  = "**.cloud-api.example.test"
	n165CloudHost = "compute.region-1.cloud-api.example.test"
	// n165Solver is the pod of cert-manager that dials PowerDNS: the solver of
	// bp-cert-manager-powerdns-webhook (templates/deployment.yaml line 21,
	// _helpers.tpl line 30, its name from Chart.yaml, step 6). n165Webhook and
	// n165Injector are cert-manager's webhook and CA injector (cert-manager
	// v1.16.5 templates/webhook-deployment.yaml lines 35 and 37,
	// cainjector-deployment.yaml lines 36 and 38), which do not.
	n165Solver   = "cert-manager/app.kubernetes.io/name=bp-cert-manager-powerdns-webhook"
	n165Webhook  = "cert-manager/app.kubernetes.io/component=webhook,app.kubernetes.io/name=webhook"
	n165Injector = "cert-manager/app.kubernetes.io/component=cainjector,app.kubernetes.io/name=cainjector"
)

// n165Edges are the flows of the ring that no value names (step 3 adds the
// outside hosts the values and the code name, and the mirror of rings 1 to
// 3). Each is a row of the rule walk of the ticket, with its dialing line.
var n165Edges = []n164Edge{
	// cnpg-system: the webhooks of the operator; the operator reads the
	// instances of the Organizations' databases.
	{from: "entity:kube-apiserver", to: "cnpg-system", port: 9443},
	{from: "entity:remote-node", to: "cnpg-system", port: 9443},
	{from: "entity:host", to: "cnpg-system", port: 9443},
	{from: "cnpg-system", to: "entity:kube-apiserver", port: 443},
	{from: "cnpg-system", to: "entity:kube-apiserver", port: 6443},
	{from: "cnpg-system", to: "org", port: 8000},
	{from: "cnpg-system", to: "notification", port: 8000},
	{from: "cnpg-system", to: "ate-system", port: 8000},
	// crossplane-system: webhooks, probes, the key provider of the state.
	{from: "entity:kube-apiserver", to: "crossplane-system", port: 9443},
	{from: "entity:remote-node", to: "crossplane-system", port: 9443},
	{from: "entity:host", to: "crossplane-system", port: 8081},
	{from: "entity:host", to: "crossplane-system", port: 8080},
	{from: "crossplane-system", to: "entity:kube-apiserver", port: 443},
	{from: "crossplane-system", to: "entity:kube-apiserver", port: 6443},
	{from: "crossplane-system", to: "openbao", port: 8200},
	{from: "crossplane-system", to: "openbao", port: 8202},
	{from: "crossplane-system/app=crossplane", to: "entity:ingress", port: 443},
	{from: "crossplane-system/app=crossplane", to: "entity:host", port: 443},
	{from: "crossplane-system/app=crossplane", to: "entity:remote-node", port: 443},
	{from: "crossplane-system/app=crossplane", to: "dns:harbor." + n164FQDN, port: 443},
	// The provider pod: tofu init installs the OpenTofu providers from the
	// Sovereign's registry after the cutover (step 11 rewrites the mirror).
	{from: "crossplane-system/pkg.crossplane.io/provider=provider-opentofu", to: "entity:ingress", port: 443},
	{from: "crossplane-system/pkg.crossplane.io/provider=provider-opentofu", to: "entity:host", port: 443},
	{from: "crossplane-system/pkg.crossplane.io/provider=provider-opentofu", to: "entity:remote-node", port: 443},
	{from: "crossplane-system/pkg.crossplane.io/provider=provider-opentofu", to: "dns:registry." + n164FQDN, port: 443},
	// The module of a Workspace of source Remote (SOV-716).
	{from: "crossplane-system/pkg.crossplane.io/provider=provider-opentofu", to: "gitea", port: 3000},
	// The state of the Workspaces, where the object store is the S3 gateway
	// of SeaweedFS.
	{from: "crossplane-system/pkg.crossplane.io/provider=provider-opentofu", to: "seaweedfs", port: 8333},
	// external-secrets-system: the webhook, the stores of both regions.
	{from: "entity:kube-apiserver", to: "external-secrets-system", port: 10250},
	{from: "entity:remote-node", to: "external-secrets-system", port: 10250},
	{from: "entity:host", to: "external-secrets-system", port: 8081},
	{from: "external-secrets-system", to: "entity:kube-apiserver", port: 443},
	{from: "external-secrets-system", to: "entity:kube-apiserver", port: 6443},
	{from: "external-secrets-system", to: "openbao", port: 8200, peer: true},
	{from: "external-secrets-system", to: "openbao", port: 8202, peer: true},
	// kyverno: the webhooks and probes on 9443.
	{from: "entity:kube-apiserver", to: "kyverno", port: 9443},
	{from: "entity:remote-node", to: "kyverno", port: 9443},
	{from: "entity:host", to: "kyverno", port: 9443},
	{from: "kyverno", to: "entity:kube-apiserver", port: 443},
	{from: "kyverno", to: "entity:kube-apiserver", port: 6443},
	// cluster-autoscaler.
	{from: "entity:host", to: "cluster-autoscaler", port: 8085},
	{from: "cluster-autoscaler", to: "entity:kube-apiserver", port: 443},
	{from: "cluster-autoscaler", to: "entity:kube-apiserver", port: 6443},
	// cert-manager: the webhook, the solver, OpenBao's issuers.
	{from: "entity:kube-apiserver", to: "cert-manager", port: 10250},
	{from: "entity:remote-node", to: "cert-manager", port: 10250},
	{from: "entity:kube-apiserver", to: "cert-manager", port: 8443},
	{from: "entity:remote-node", to: "cert-manager", port: 8443},
	{from: "entity:host", to: "cert-manager", port: 9403},
	{from: "entity:host", to: "cert-manager", port: 6080},
	{from: "entity:host", to: "cert-manager", port: 8443},
	{from: "cert-manager", to: "entity:kube-apiserver", port: 443},
	{from: "cert-manager", to: "entity:kube-apiserver", port: 6443},
	{from: "cert-manager", to: "openbao", port: 8200},
	{from: "cert-manager", to: "openbao", port: 8202},
	// The solver writes the records of the Sovereign's own zone into its
	// PowerDNS (ownZone.host of slot 49, the webhook config of the solvers).
	{from: n165Solver, to: "powerdns", port: 8081},
	// openbao: the callers of plane-isolation's entry that no allow file of
	// rings 1 to 3 names (the mirror adds the others), the peers, the gateway.
	{from: "notification", to: "openbao", port: 8200},
	{from: "notification", to: "openbao", port: 8202},
	{from: "platform", to: "openbao", port: 8200},
	{from: "platform", to: "openbao", port: 8202},
	{from: "axon", to: "openbao", port: 8200},
	{from: "axon", to: "openbao", port: 8202},
	{from: "ate-system", to: "openbao", port: 8200},
	{from: "ate-system", to: "openbao", port: 8202},
	{from: "model-gateway", to: "openbao", port: 8200},
	{from: "model-gateway", to: "openbao", port: 8202},
	{from: "ops-records", to: "openbao", port: 8200},
	{from: "ops-records", to: "openbao", port: 8202},
	{from: "openbao", to: "openbao", port: 8200, peer: true},
	{from: "openbao", to: "openbao", port: 8202, peer: true},
	{from: "org", to: "openbao", port: 8200, peer: true},
	{from: "org", to: "openbao", port: 8202, peer: true},
	{from: "entity:ingress", to: "openbao", port: 8200},
	{from: "entity:ingress", to: "openbao", port: 8202},
	{from: "entity:host", to: "openbao", port: 8200},
	{from: "entity:host", to: "openbao", port: 8202},
	{from: "entity:remote-node", to: "openbao", port: 8200},
	{from: "entity:remote-node", to: "openbao", port: 8202},
	{from: "entity:ingress", to: "openbao", port: 8080},
	{from: "entity:host", to: "openbao", port: 8080},
	{from: "entity:remote-node", to: "openbao", port: 8080},
	{from: "openbao", to: "entity:kube-apiserver", port: 443},
	{from: "openbao", to: "entity:kube-apiserver", port: 6443},
	{from: "openbao", to: "org", port: 5432},
	{from: "openbao/app.kubernetes.io/name=openbao,component=server", to: "entity:ingress", port: 443},
	{from: "openbao/app.kubernetes.io/name=openbao,component=server", to: "entity:host", port: 443},
	{from: "openbao/app.kubernetes.io/name=openbao,component=server", to: "entity:remote-node", port: 443},
	{from: "openbao/app.kubernetes.io/name=openbao,component=server", to: "dns:auth." + n164FQDN, port: 443},
	// The pods of CronJob openbao-listener-ca read the listener CA of every
	// peer region at https://bao-<peer>.<domain> (SEC-330).
	{from: "openbao/app.kubernetes.io/name=openbao-listener-ca", to: "entity:ingress", port: 443},
	{from: "openbao/app.kubernetes.io/name=openbao-listener-ca", to: "entity:host", port: 443},
	{from: "openbao/app.kubernetes.io/name=openbao-listener-ca", to: "entity:remote-node", port: 443},
	{from: "openbao/app.kubernetes.io/name=openbao-listener-ca", to: "dns:bao-b." + n164FQDN, port: 443},
	// The snapshot and the drill that reads one back, where the object store
	// is the S3 gateway of SeaweedFS.
	{from: "openbao/app.kubernetes.io/name=openbao-backup", to: "seaweedfs", port: 8333},
	{from: "openbao/app.kubernetes.io/name=openbao-restore-drill", to: "seaweedfs", port: 8333},
	// flux-system: probes, the vClusters of the Organizations, the local
	// registry after the cutover.
	{from: "entity:host", to: "flux-system", port: 9440},
	{from: "entity:host", to: "flux-system", port: 9090},
	{from: "flux-system", to: "entity:kube-apiserver", port: 443},
	{from: "flux-system", to: "entity:kube-apiserver", port: 6443},
	{from: "flux-system", to: "org", port: 8443},
	{from: "flux-system/app=source-controller", to: "entity:ingress", port: 443},
	{from: "flux-system/app=source-controller", to: "entity:host", port: 443},
	{from: "flux-system/app=source-controller", to: "entity:remote-node", port: 443},
	{from: "flux-system/app=source-controller", to: "dns:registry." + n164FQDN, port: 443},
	// kube-system: the cluster resolver, metrics-server, Hubble, the mesh.
	{from: "default", to: "kube-system/k8s-app=kube-dns", port: 53, proto: "UDP"},
	{from: "default", to: "kube-system/k8s-app=kube-dns", port: 53},
	{from: "org", to: "kube-system/k8s-app=kube-dns", port: 53, proto: "UDP"},
	{from: "entity:host", to: "kube-system/k8s-app=kube-dns", port: 53, proto: "UDP"},
	{from: "entity:remote-node", to: "kube-system/k8s-app=kube-dns", port: 53, proto: "UDP"},
	{from: "entity:host", to: "kube-system", port: 8080},
	{from: "entity:host", to: "kube-system", port: 8181},
	{from: "entity:host", to: "kube-system", port: 4222},
	{from: "entity:host", to: "kube-system", port: 8081},
	{from: "entity:host", to: "kube-system", port: 9880},
	{from: "entity:host", to: "kube-system", port: 9881},
	{from: "entity:host", to: "kube-system", port: 9808},
	{from: "kube-system", to: "entity:kube-apiserver", port: 443},
	{from: "kube-system", to: "entity:kube-apiserver", port: 6443},
	{from: "entity:kube-apiserver", to: "kube-system/k8s-app=metrics-server", port: 10250},
	{from: "entity:remote-node", to: "kube-system/k8s-app=metrics-server", port: 10250},
	{from: "entity:host", to: "kube-system/k8s-app=metrics-server", port: 10250},
	{from: "kube-system/k8s-app=metrics-server", to: "entity:host", port: 10250},
	{from: "kube-system/k8s-app=metrics-server", to: "entity:remote-node", port: 10250},
	{from: "kube-system/k8s-app=hubble-relay", to: "entity:host", port: 4244},
	{from: "kube-system/k8s-app=hubble-relay", to: "entity:remote-node", port: 4244},
	{from: "entity:ingress", to: "kube-system/app.kubernetes.io/component=hubble-ui-oauth2-proxy", port: 4180},
	{from: "entity:host", to: "kube-system/app.kubernetes.io/component=hubble-ui-oauth2-proxy", port: 4180},
	{from: "entity:remote-node", to: "kube-system/app.kubernetes.io/component=hubble-ui-oauth2-proxy", port: 4180},
	{from: "entity:host", to: "kube-system/k8s-app=clustermesh-apiserver", port: 2379},
	{from: "entity:remote-node", to: "kube-system/k8s-app=clustermesh-apiserver", port: 2379},
}

// n165IngressOnly are flows of the ring whose sending side the allow file of
// a ring already enforced does not admit (found file): the birth Jobs of
// chargeback, gitea, harbor and keycloak write into the OpenBao of every
// region (peerTrust.birthNamespaces of slot 08), and their allow files admit
// OpenBao of their own region only. Judged on the side of openbao alone.
var n165IngressOnly = []n164Edge{
	{from: "chargeback", to: "openbao", port: 8200, peer: true},
	{from: "gitea", to: "openbao", port: 8200, peer: true},
	{from: "harbor", to: "openbao", port: 8200, peer: true},
	{from: "keycloak", to: "openbao", port: 8200, peer: true},
}

// n165Unconfigured are flows no allow object of the ring may admit, judged
// on its sides in the ring: the namespace default on each listener; the
// metrics ports, which nothing scrapes; flows the plane-isolation entries
// name and no line dials; the plain pods of a namespace, to the peers only
// some of its pods reach (the list pods); the world, to CoreDNS; the plain
// pods of catalyst, to the stores of OpenBao of either region, and the pods
// of step ownership-pivot, to the cluster port of a peer's server (SOV-420:
// the step alone, on the API port alone).
var n165Unconfigured = []n164Edge{
	{from: "catalyst", to: "openbao/app.kubernetes.io/name=openbao,component=server", port: 8200},
	{from: "catalyst", to: "openbao/app.kubernetes.io/name=openbao,component=server", port: 8200, peer: true},
	{from: "catalyst/cutover.openova.io/step=ownership-pivot", to: "openbao/app.kubernetes.io/name=openbao,component=server", port: 8201, peer: true},
	{from: "default", to: "cnpg-system", port: 9443},
	{from: "default", to: "crossplane-system", port: 9443},
	{from: "default", to: "external-secrets-system", port: 10250},
	{from: "default", to: "kyverno", port: 9443},
	{from: "default", to: "cert-manager", port: 10250},
	{from: "default", to: "cert-manager", port: 8443},
	{from: "default", to: "flux-system", port: 9292},
	{from: "default", to: "openbao", port: 8200},
	{from: "default", to: "kube-system/k8s-app=metrics-server", port: 10250},
	{from: "default", to: "kube-system/app.kubernetes.io/component=hubble-ui-oauth2-proxy", port: 4180},
	{from: "default", to: "kube-system/k8s-app=clustermesh-apiserver", port: 2379},
	{from: "opentelemetry", to: "cnpg-system", port: 8080},
	{from: "opentelemetry", to: "kyverno", port: 8000},
	{from: "opentelemetry", to: "cert-manager", port: 9402},
	{from: "opentelemetry", to: "flux-system", port: 8080},
	{from: "opentelemetry", to: "kube-system/k8s-app=kube-dns", port: 9153},
	{from: "cnpg-system", to: "shared-data", port: 9187},
	{from: "cnpg-system", to: "org", port: 9187},
	{from: "cnpg-system", to: "openbao", port: 8200},
	{from: "cnpg-system", to: "keycloak", port: 8080},
	{from: "external-secrets-system", to: "keycloak", port: 8080},
	{from: "openbao", to: "keycloak", port: 8080},
	{from: "kyverno", to: "dns:ghcr.io", port: 443},
	{from: "gitea", to: "flux-system", port: 9090},
	{from: "org", to: "flux-system", port: 9292},
	{from: "crossplane-system", to: "dns:xpkg.upbound.io", port: 443},
	{from: "crossplane-system", to: "dns:ghcr.io", port: 443},
	{from: "crossplane-system", to: "gitea", port: 3000},
	{from: "crossplane-system/app=crossplane", to: "gitea", port: 3000},
	{from: "crossplane-system", to: "entity:ingress", port: 443},
	{from: "crossplane-system", to: "dns:" + n165CloudHost, port: 443},
	{from: "crossplane-system/app=crossplane", to: "dns:" + n165CloudHost, port: 443},
	{from: "flux-system", to: "dns:github.com", port: 443},
	{from: "flux-system", to: "dns:ghcr.io", port: 443},
	{from: "flux-system", to: "entity:ingress", port: 443},
	{from: "cert-manager", to: "dns:acme-v02.api.letsencrypt.org", port: 443},
	{from: "cert-manager", to: "ip:1.1.1.1", port: 53, proto: "UDP"},
	{from: "cert-manager", to: "dns:pdns.openova.io", port: 443},
	{from: "cert-manager/app.kubernetes.io/name=cert-manager,app.kubernetes.io/component=controller", to: "dns:pdns.openova.io", port: 443},
	// The solver holds no key to the parent's PowerDNS (SOV-311): it writes
	// only to the Sovereign's own PowerDNS on 8081.
	{from: n165Solver, to: "dns:pdns.openova.io", port: 443},
	// PowerDNS on 8081 is the solver's: not cert-manager's webhook, CA
	// injector or controller.
	{from: n165Webhook, to: "powerdns", port: 8081},
	{from: n165Injector, to: "powerdns", port: 8081},
	{from: "cert-manager/app.kubernetes.io/name=cert-manager,app.kubernetes.io/component=controller", to: "powerdns", port: 8081},
	// The mesh API server's remote-node rule is its own: not the other pods'.
	{from: "kube-system", to: "entity:remote-node", port: n165PeerPort},
	{from: "openbao", to: "dns:auth." + n164FQDN, port: 443},
	{from: "openbao", to: "entity:ingress", port: 443},
	{from: "kube-system", to: "keycloak", port: 8080},
	{from: "kube-system", to: "ip:" + n165Peer, port: n165PeerPort},
	{from: "kube-system", to: "ip:" + n165Resolver, port: 53, proto: "UDP"},
	{from: "kube-system", to: "entity:host", port: 10250},
	{from: "kube-system", to: "entity:host", port: 4244},
	{from: "kube-system", to: "ip:" + n164RangeIP, port: 443},
	{from: "entity:world", to: "kube-system/k8s-app=kube-dns", port: 53, proto: "UDP"},
	// A name server outside upstreamResolvers that no line dials (the floor
	// that first boot gives CoreDNS is n165DeniedDialed).
	{from: "kube-system/k8s-app=kube-dns", to: "ip:203.0.113.53", port: 53, proto: "UDP"},
}

// n165DeniedDialed are flows that a line of the tree dials and that the
// allow objects of the ring deny on purpose: the test reads the peers from
// the dialing line, holds that no allow object of the ring admits them for
// the pod, and that a row of audit/intended-denials.yaml names each.
var n165DeniedDialed = []struct {
	from, file, pattern string
	port                int
	protos              []string
}{
	// The floor of the server block of the github zones that first boot gives
	// CoreDNS where the nodes are IPv4-only (cloudinit-control-plane.tftpl
	// line 1314); story SOV-152 deletes the block.
	{from: "kube-system/k8s-app=kube-dns", file: "infra/providers/_shared/cloudinit-control-plane.tftpl", pattern: `forward \. ((?:[0-9]{1,3}\.){3}[0-9]{1,3}(?: (?:[0-9]{1,3}\.){3}[0-9]{1,3})*)\\n`, port: 53, protos: []string{"UDP", "TCP"}},
}

// n165DefaultDecided are the namespaces of the ring whose dialed port no
// policy of their own charts selects (flux2's are off), so that a deny row
// from default to it proves the allow object.
var n165DefaultDecided = map[string]bool{"cnpg-system": true, "external-secrets-system": true, "kyverno": true, "cert-manager": true, "flux-system": true}

// n165OrgRules are the rules of the whole render that name the
// Organizations: those of ring 3, and of ring 4 the operator's read of their
// databases, Flux applying into their vClusters, their birth Jobs at OpenBao
// and OpenBao's database engine, and of ring 1 the collector, which the agent
// runtimes of an Organization send their traces to (AIP-280).
var n165OrgRules = []string{
	"catalyst-system ingress 8080/TCP org,corporate both",
	"cnpg-system egress 8000/TCP org,corporate local",
	"flux-system egress 8443/TCP org,corporate local",
	"keycloak ingress 8080/TCP org,corporate both",
	"openbao egress 5432/TCP org,corporate local",
	"openbao ingress 8200/TCP,8202/TCP org,corporate both",
	"opentelemetry ingress 4317/TCP org,corporate local",
	"seaweedfs ingress 8333/TCP org,corporate local",
}

// n165RangeRules are the rules of the whole render that name the cloud's API
// ranges: catalyst-system's (ring 3), the autoscaler's, the disk drivers' and
// the VPC route reconciler's and the cloud controller's of kube-system (two
// rules, one per component label, NET-184), each on 443 alone.
var n165RangeRules = []string{
	"catalyst-system egress " + n164Ranges + " 443-0/TCP",
	"cluster-autoscaler egress " + n164Ranges + " 443-0/TCP",
	"hcloud-csi egress " + n164Ranges + " 443-0/TCP",
	"huawei-evs-csi egress " + n164Ranges + " 443-0/TCP",
	"kube-system egress " + n164Ranges + " 443-0/TCP",
	"kube-system egress " + n164Ranges + " 443-0/TCP",
}

// n165Render renders the chart with the values of slot 26, every ring
// enforced, and the values of ring 4 the kit does not pass yet.
func n165Render(t *testing.T, root, helmBin string, override map[string]any) (map[string]n164Policy, map[string]bool, string) {
	t.Helper()
	enforced := map[string]bool{}
	list := []any{}
	slotList, _ := n164SlotValues(t, root)["enforcedNamespaces"].([]any)
	for _, ns := range append(append(slotList, toAny(n164Ring3)...), toAny(n165Ring4)...) {
		if s := fmt.Sprint(ns); !enforced[s] {
			enforced[s] = true
			list = append(list, s)
		}
	}
	drivers := []any{}
	for _, ns := range []string{"hcloud-csi", "huawei-evs-csi"} {
		drivers = append(drivers, map[string]any{"namespace": ns, "kubeletPorts": toAny(n165DriverNS[ns])})
	}
	v := map[string]any{
		"enforcedNamespaces":    list,
		"cloudDrivers":          drivers,
		"upstreamResolvers":     []any{n165Resolver + "/32"},
		"meshPeers":             []any{map[string]any{"name": "t99-zoneb", "port": n165PeerPort, "ips": []any{n165Peer}}},
		"objectStorageEndpoint": "https://" + n165ObjectStore,
		"cloudApiNames":         []any{n165CloudAPI},
	}
	for k, x := range override {
		v[k] = x
	}
	allow, _, failed := n164Render(t, root, helmBin, v)
	return allow, enforced, failed
}

func toAny[T any](in []T) []any {
	out := make([]any, 0, len(in))
	for _, x := range in {
		out = append(out, x)
	}
	return out
}

// n165Template runs helm template on a chart with the values and returns
// its output.
func n165Template(t *testing.T, helmBin, chart string, values map[string]any) string {
	t.Helper()
	raw, err := yaml.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(f, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(helmBin, "template", "network-policies", chart, "--namespace", "catalyst-system", "--skip-tests", "-f", f).CombinedOutput() //nolint:gosec // G204: the helm of the test, a chart of the tree
	if err != nil {
		t.Fatalf("helm template %s: %v\n%s", chart, err, out)
	}
	return string(out)
}

// n165End names the end of an edge from a selector of a rendered rule: the
// namespace and the pod labels the selector names, in order.
func n165End(s n164Sel) (string, bool) {
	ns, cluster := "", false
	var labels []string
	for k, v := range s.MatchLabels {
		switch n164Key(k) {
		case n164NSLabel:
			ns = v
		case n164Cluster:
			cluster = true
		default:
			labels = append(labels, n164Key(k)+"="+v)
		}
	}
	for _, x := range s.MatchExpressions {
		switch k := n164Key(x.Key); {
		case k == n164NSLabel && x.Operator == "In" && len(x.Values) == 1:
			ns = x.Values[0]
		case k == n164Cluster:
			cluster = true
		case x.Operator == "In" && len(x.Values) > 0 && k != "access.openova.io/session":
			labels = append(labels, k+"="+x.Values[0])
		}
	}
	sort.Strings(labels)
	if len(labels) > 0 {
		ns += "/" + strings.Join(labels, ",")
	}
	return ns, cluster
}

// n165MirrorPod names the pod that dials a mirror edge whose rule of rings 1
// to 3 names the whole namespace of ring 4: the ingress of PowerDNS on 8081
// (allow/powerdns.yaml line 44) admits every pod of cert-manager, and the one
// that dials it is the solver (found file). The edge is judged for that pod.
var n165MirrorPod = map[string]string{
	"cert-manager>powerdns:8081": n165Solver,
}

// n165Mirror returns, for every rule of an allow object outside ring 4 that
// names a namespace of the ring, the edge it admits: a rule of a ring
// already walked is a flow the ring's own file must admit on its side.
func n165Mirror(allow map[string]n164Policy, ring4 map[string]bool) []n164Edge {
	var out []n164Edge
	for ns, p := range allow {
		if ring4[ns] {
			continue
		}
		for _, s := range p.all() {
			self, _ := n165End(s.EndpointSelector)
			for _, ingress := range []bool{false, true} {
				rules := s.Egress
				if ingress {
					rules = s.Ingress
				}
				for _, r := range rules {
					sels := r.ToEndpoints
					if ingress {
						sels = r.FromEndpoints
					}
					for _, sel := range sels {
						other, peer := n165End(sel)
						if !ring4[strings.SplitN(other, "/", 2)[0]] {
							continue
						}
						for _, tp := range r.ToPorts {
							for _, pp := range tp.Ports {
								port, _ := strconv.Atoi(pp.Port)
								e := n164Edge{from: self, to: other, port: port, proto: strings.ToUpper(pp.Protocol), peer: peer}
								if ingress {
									e.from, e.to = other, self
								}
								if pod, ok := n165MirrorPod[fmt.Sprintf("%s>%s:%d", e.from, e.to, e.port)]; ok {
									e.from = pod
								}
								out = append(out, e)
							}
						}
					}
				}
			}
		}
	}
	return out
}

func TestNetworkPolicies_Ring4(t *testing.T) {
	root := repoRoot(t)
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	ring4 := map[string]bool{}
	for _, ns := range n165Ring4 {
		ring4[ns] = true
	}
	chart := filepath.Join(root, "platform", "network-policies", "chart")
	files := []string{"cloud-drivers.yaml"}
	for _, ns := range n165Ring4 {
		if _, ok := n165DriverNS[ns]; !ok {
			files = append(files, ns+".yaml")
		}
	}

	// 1. The kit: nothing of ring 4 is enforced, and the render of the slot is
	// that of a chart without the ring's files.
	slot := n164SlotValues(t, root)
	slotList, _ := slot["enforcedNamespaces"].([]any)
	for _, ns := range slotList {
		if ring4[fmt.Sprint(ns)] {
			t.Errorf("slot 26 enforces %v, a namespace of ring 4; NET-166 enforces the ring after the audit run", ns)
		}
	}
	if got, mesh := n164HelmValue(t, root, "26-network-policies.yaml", "meshPeers"), n165Read(t, root, "clusters/_template/sovereign-tls/cilium-mesh-values.yaml"); got != "${CILIUM_MESH_PEERS_JSON:=[]}" || !strings.Contains(mesh, "clusters: ${CILIUM_MESH_PEERS_JSON:=[]}") {
		t.Errorf("slot 26 sets meshPeers to %v; it and the mesh layer must both read ${CILIUM_MESH_PEERS_JSON:=[]}", got)
	}
	for _, k := range []string{"cloudDrivers", "upstreamResolvers", "cloudApiNames"} {
		if _, set := slot[k]; set {
			t.Errorf("slot 26 sets %s, which no kit key carries yet (found file)", k)
		}
	}
	kit := n165Template(t, helmBin, chart, slot)
	without := t.TempDir()
	if err := os.CopyFS(without, os.DirFS(chart)); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if err := os.Remove(filepath.Join(without, "templates", "allow", f)); err != nil {
			t.Fatalf("the chart has no templates/allow/%s: %v", f, err)
		}
	}
	if bare := n165Template(t, helmBin, without, slot); kit != bare {
		t.Error("the render of slot 26 differs from the render of the chart without the files of ring 4: the kit enforces something of the ring")
	}
	for _, ns := range n165Ring4 {
		if strings.Contains(kit, "name: allow-"+ns+"\n") {
			t.Errorf("the render of slot 26 holds allow-%s", ns)
		}
	}

	// 2. Every ring enforced: one allow object each.
	allow, enforced, failed := n165Render(t, root, helmBin, nil)
	if failed != "" {
		t.Fatalf("helm template bp-network-policies with every ring enforced: %s", failed)
	}
	for _, ns := range n165Ring4 {
		if _, ok := allow[ns]; !ok {
			t.Errorf("namespace %s of ring 4 has no rendered allow-%s", ns, ns)
		}
	}

	// 3. The edges read from the values and the code, and the mirror.
	var dynamic []n164Edge
	add := func(from string, hosts []string, port int, protos ...string) {
		if len(hosts) == 0 {
			t.Errorf("no outside host is read for %s: the list is empty", from)
		}
		if len(protos) == 0 {
			protos = []string{""}
		}
		for _, h := range hosts {
			to := "dns:" + h
			if net.ParseIP(h) != nil {
				to = "ip:" + h
			}
			for _, p := range protos {
				dynamic = append(dynamic, n164Edge{from: from, to: to, port: port, proto: p})
			}
		}
	}
	re := func(pattern string, paths ...string) []string {
		var out []string
		for _, p := range paths {
			for _, m := range regexp.MustCompile(pattern).FindAllStringSubmatch(n165Read(t, root, p), -1) {
				if !slices.Contains(out, m[1]) {
					out = append(out, m[1])
				}
			}
		}
		return out
	}
	controller := "cert-manager/app.kubernetes.io/component=controller,app.kubernetes.io/name=cert-manager"
	add(controller, re(`acmeServer: "?https://([a-z0-9.-]+)/`, "platform/cert-manager-issuers/chart/values.yaml", "platform/cert-manager-powerdns-webhook/chart/values.yaml", "clusters/_template/bootstrap-kit/49-bp-cert-manager-powerdns-webhook.yaml"), 443)
	var resolvers []string
	for _, r := range re(`--dns01-recursive-nameservers=([0-9.:,]+)`, "platform/cert-manager/chart/values.yaml") {
		for _, hp := range strings.Split(r, ",") {
			resolvers = append(resolvers, strings.TrimSuffix(hp, ":53"))
		}
	}
	add(controller, resolvers, 53, "UDP", "TCP")
	add("crossplane-system/app=crossplane", re(`(?m)^  package: ([a-z0-9.-]+)/`, "clusters/_template/infrastructure/providers/base/provider-opentofu.yaml", "clusters/_template/infrastructure/providers/base/function-patch-and-transform.yaml"), 443)
	// The OCI mirror every tofu init of the provider pod installs from, and its blob host;
	// a host written as REGISTRY_HOST with its default is read as the default.
	var tofuMirrors []string
	for _, h := range re(`(?m)^ +repository_template += "(?:\$\{REGISTRY_HOST:=)?([a-z0-9.-]+)\}?/`, "clusters/_template/infrastructure/providers/base/opentofu-cli-config.yaml") {
		tofuMirrors = append(append(tofuMirrors, h), n164Also[h]...)
	}
	add("crossplane-system/pkg.crossplane.io/provider=provider-opentofu", tofuMirrors, 443)
	// The cloud's API, which the CloudAdoption Workspaces of the provider pod
	// read, by the names of cloudApiNames.
	add("crossplane-system/pkg.crossplane.io/provider=provider-opentofu", []string{n165CloudHost}, 443)
	sources := re(`"gitops_repo_url": env\("CATALYST_GITOPS_REPO_URL", "https://([a-z0-9.-]+)/`, "products/catalyst/bootstrap/api/internal/provisioner/provisioner.go")
	slots, err := filepath.Glob(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "*.yaml"))
	if err != nil || len(slots) == 0 {
		t.Fatalf("the kit has no slots: %v", err)
	}
	for _, f := range slots {
		rel, _ := filepath.Rel(root, f)
		for _, h := range re(`(?m)^ +url: (?:oci|https)://(?:\$\{REGISTRY_HOST:=)?([a-z0-9.-]+)`, rel) {
			if !slices.Contains(sources, h) {
				sources = append(append(sources, h), n164Also[h]...)
			}
		}
	}
	add("flux-system/app=source-controller", sources, 443)
	// The object storage by its name, and a bucket in front of it (network-policies.urlEgress).
	add("crossplane-system", []string{n165ObjectStore, "state." + n165ObjectStore}, 443)
	add("openbao", []string{n165ObjectStore, "snapshots." + n165ObjectStore}, 443)
	if !strings.Contains(n165Read(t, root, "clusters/_template/infrastructure/base/provider-config-cloud.yaml"), `endpoints                   = { s3 = "${OBJECT_STORAGE_ENDPOINT}" }`) || !strings.Contains(n165Read(t, root, "platform/openbao/chart/templates/backup-snapshot.yaml"), `ENDPOINT="$(cat "${BUCKET_DIR}/s3-endpoint")"`) {
		t.Error("the state backend of crossplane-system or the snapshot of openbao no longer reads the region's object storage, which their allow files name")
	}
	add("kube-system/k8s-app=clustermesh-apiserver", []string{n165Peer}, n165PeerPort)
	// The same peer once the mesh has imported its nodes: Cilium gives a node
	// address the identity remote-node, which a range does not select while
	// policy-cidr-match-mode is not nodes (no file of the tree sets it).
	dynamic = append(dynamic, n164Edge{from: "kube-system/k8s-app=clustermesh-apiserver", to: "entity:remote-node", port: n165PeerPort})
	add("kube-system/k8s-app=kube-dns", []string{n165Resolver}, 53, "UDP", "TCP")
	for _, from := range []string{"cluster-autoscaler", "hcloud-csi", "huawei-evs-csi", "kube-system/app.kubernetes.io/component=vpc-podcidr-route-reconciler", "kube-system/app.kubernetes.io/component=cloud-controller"} {
		add(from, []string{n164RangeIP}, 443)
	}
	for ns, ports := range n165DriverNS {
		for _, p := range ports {
			dynamic = append(dynamic, n164Edge{from: "entity:host", to: ns, port: p})
		}
		dynamic = append(dynamic,
			n164Edge{from: ns, to: "entity:kube-apiserver", port: 443},
			n164Edge{from: ns, to: "entity:kube-apiserver", port: 6443},
			n164Edge{from: ns + "/network.openova.io/metadata-access=true", to: "ip:" + n165Metadata, port: 80})
	}
	mirror := n165Mirror(allow, ring4)
	if len(mirror) < 20 {
		t.Errorf("the rules of rings 1 to 3 name the namespaces of ring 4 %d times; the walk found them in more than 20", len(mirror))
	}

	side := func(e n164Edge, ingress bool) (bool, bool) {
		from, to := n164Parse(t, e.from), n164Parse(t, e.to)
		self, other := from, to
		if ingress {
			self, other = to, from
		}
		p, ok := allow[self.ns]
		if !self.pod() || !ok || !enforced[self.ns] {
			return false, false
		}
		cluster := "local"
		if e.peer {
			cluster = "peer"
		}
		return true, n164Admits(p, self.podLabels("local"), ingress, other, cluster, e.port, n164Proto(e))
	}
	edges := append(append(append(append([]n164Edge{}, n165Edges...), dynamic...), mirror...), n165IngressOnly...)
	for _, e := range edges {
		judged := 0
		for _, ingress := range []bool{false, true} {
			if !ingress && slices.Contains(n165IngressOnly, e) {
				continue
			}
			end := n164Parse(t, e.from)
			if ingress {
				end = n164Parse(t, e.to)
			}
			under, ok := side(e, ingress)
			if !under {
				continue
			}
			judged++
			if !ok {
				t.Errorf("%s: the allow object of %s does not admit it for the pod (an edge between the regions needs the cluster key)", e, end.ns)
			}
		}
		if judged == 0 {
			t.Errorf("%s: neither end is under default deny; the edge judges nothing", e)
		}
	}
	for _, e := range n165Unconfigured {
		judged := 0
		for _, ingress := range []bool{false, true} {
			end := n164Parse(t, e.from)
			if ingress {
				end = n164Parse(t, e.to)
			}
			if !ring4[end.ns] {
				continue
			}
			judged++
			if _, ok := side(e, ingress); ok {
				t.Errorf("%s: the allow object of %s admits it, and no line of the tree dials it from that pod", e, end.ns)
			}
		}
		if judged == 0 {
			t.Errorf("%s: neither end is a namespace of ring 4; the edge judges nothing", e)
		}
	}
	var denials []n164Denial
	if err := yaml.Unmarshal([]byte(n165Read(t, root, "platform/network-policies/audit/intended-denials.yaml")), &denials); err != nil {
		t.Fatalf("audit/intended-denials.yaml: %v", err)
	}
	for _, d := range n165DeniedDialed {
		m := regexp.MustCompile(d.pattern).FindStringSubmatch(n165Read(t, root, d.file))
		if m == nil {
			// The story that deletes the line (SOV-152 for the CoreDNS floor)
			// may not change this test: the flow is gone, nothing is judged.
			t.Logf("%s no longer holds the dialing line of %s (%s): the entry of n165DeniedDialed and its row of audit/intended-denials.yaml may go", d.file, d.from, d.pattern)
			continue
		}
		ns := n164Parse(t, d.from).ns
		for _, peer := range strings.Fields(m[1]) {
			for _, proto := range d.protos {
				e := n164Edge{from: d.from, to: "ip:" + peer, port: d.port, proto: proto}
				if _, ok := side(e, false); ok {
					t.Errorf("%s: dialed by %s and denied on purpose (audit/intended-denials.yaml), and the allow object of %s admits it", e, d.file, ns)
				}
			}
			if !n164DeniedFor(denials, ns, peer, "") {
				t.Errorf("%s to %s on %d: dialed by %s and denied by the allow object of %s, and no row of audit/intended-denials.yaml names it", d.from, peer, d.port, d.file, ns)
			}
		}
	}

	// 4. Every rule of the ring is an edge.
	for _, ns := range n165Ring4 {
		for si, s := range allow[ns].all() {
			for _, ingress := range []bool{false, true} {
				dir, rules := "egress", s.Egress
				if ingress {
					dir, rules = "ingress", s.Ingress
				}
				for ri, r := range rules {
					if si == 0 && ri == 0 {
						continue // the same-namespace rule the helper adds
					}
					for _, atom := range n164Atoms(r, ingress) {
						named := false
						for _, e := range edges {
							self, other := n164Parse(t, e.from), n164Parse(t, e.to)
							if ingress {
								self, other = other, self
							}
							cluster := "local"
							if e.peer {
								cluster = "peer"
							}
							if self.ns == ns && n164Matches(s.EndpointSelector, self.podLabels("local")) && n164PortOK(atom, e.port, n164Proto(e)) && n164PeerOK(atom, ingress, other, cluster) {
								named = true
								break
							}
						}
						if !named {
							t.Errorf("allow-%s, rule list %d, %s rule %d: the peer and port %s admit no edge of the test; every rule is an edge", ns, si, dir, ri, n164AtomString(atom))
						}
					}
				}
			}
		}
	}

	// 5. The Organizations and the cloud's API ranges, over the whole render.
	var orgRules, ranged []string
	_, rangeNet, _ := net.ParseCIDR(n164Ranges)
	for ns, p := range allow {
		for _, s := range p.all() {
			for _, ingress := range []bool{false, true} {
				dir, rules := "egress", s.Egress
				if ingress {
					dir, rules = "ingress", s.Ingress
				}
				for _, r := range rules {
					var ports, spans []string
					for _, tp := range r.ToPorts {
						for _, pp := range tp.Ports {
							ports = append(ports, pp.Port+"/"+pp.Protocol)
							spans = append(spans, fmt.Sprintf("%s-%d/%s", pp.Port, pp.EndPort, pp.Protocol))
						}
					}
					sels := r.ToEndpoints
					if ingress {
						sels = r.FromEndpoints
					}
					for _, sel := range sels {
						if !n164Matches(sel, n164Parse(t, "org").podLabels("local")) && !n164Matches(sel, n164Parse(t, "org").podLabels("peer")) {
							continue
						}
						var tiers []string
						for _, tier := range []string{"org", "corporate"} {
							if n164Matches(sel, n164End{ns: "conformance", labels: map[string]string{n164Tier: tier}}.podLabels("local")) {
								tiers = append(tiers, tier)
							}
						}
						regions := "local"
						if n164Matches(sel, n164Parse(t, "org").podLabels("peer")) {
							regions = "both"
						}
						orgRules = append(orgRules, fmt.Sprintf("%s %s %s %s %s", ns, dir, strings.Join(ports, ","), strings.Join(tiers, ","), regions))
					}
					for _, cidr := range append(append([]string{}, r.ToCIDR...), r.FromCIDR...) {
						if ip, n, err := net.ParseCIDR(cidr); err == nil && (rangeNet.Contains(ip) || n.Contains(rangeNet.IP)) {
							ranged = append(ranged, fmt.Sprintf("%s %s %s %s", ns, dir, cidr, strings.Join(spans, ",")))
						}
					}
				}
			}
		}
	}
	sort.Strings(orgRules)
	sort.Strings(ranged)
	if !slices.Equal(orgRules, n165OrgRules) {
		t.Errorf("the rules of the whole render that name the Organizations are %q; want %q", orgRules, n165OrgRules)
	}
	if !slices.Equal(ranged, n165RangeRules) {
		t.Errorf("the rules of the whole render that name the cloud's API range are %q; want %q", ranged, n165RangeRules)
	}
	none, _, failed := n165Render(t, root, helmBin, map[string]any{"providerAPICIDRs": []any{}, "upstreamResolvers": []any{}, "meshPeers": []any{}, "cloudApiNames": []any{}})
	if failed != "" {
		t.Fatalf("helm template with providerAPICIDRs, upstreamResolvers, meshPeers and cloudApiNames empty: %s", failed)
	}
	for _, e := range []n164Edge{
		{from: "cluster-autoscaler", to: "ip:" + n164RangeIP, port: 443},
		{from: "hcloud-csi", to: "ip:" + n164RangeIP, port: 443},
		{from: "kube-system/app.kubernetes.io/component=cloud-controller", to: "ip:" + n164RangeIP, port: 443},
		{from: "kube-system/k8s-app=kube-dns", to: "ip:" + n165Resolver, port: 53, proto: "UDP"},
		{from: "kube-system/k8s-app=clustermesh-apiserver", to: "ip:" + n165Peer, port: n165PeerPort},
		{from: "kube-system/k8s-app=clustermesh-apiserver", to: "entity:remote-node", port: n165PeerPort},
		{from: "crossplane-system/pkg.crossplane.io/provider=provider-opentofu", to: "dns:" + n165CloudHost, port: 443},
	} {
		self := n164Parse(t, e.from)
		if n164Admits(none[self.ns], self.podLabels("local"), false, n164Parse(t, e.to), "local", e.port, n164Proto(e)) {
			t.Errorf("%s: admitted while the value that names the peer is empty", e)
		}
	}

	// 6. The charts behind the walk's claims.
	for _, l := range []struct{ file, text, what string }{
		{"platform/cilium/chart/templates/clustermesh-proxy-daemonset.yaml", "      hostNetwork: true", "the mesh proxy runs on the host network"},
		{"platform/huawei-evs-csi/chart/templates/node-daemonset.yaml", "      hostNetwork: true", "the node plugin of the Huawei disk driver runs on the host network"},
		{"platform/huawei-cloud-controller/chart/templates/vpc-podcidr-route-reconciler.yaml", "        app.kubernetes.io/component: vpc-podcidr-route-reconciler", "the pods of the VPC route reconciler carry their label"},
		{"platform/huawei-cloud-controller/chart/templates/cloud-controller.yaml", "        app.kubernetes.io/component: cloud-controller", "the pods of the cloud controller carry their label"},
		{"platform/cilium/chart/templates/hubble-ui-oauth2-proxy-deployment.yaml", "        app.kubernetes.io/component: hubble-ui-oauth2-proxy", "the pods of the Hubble UI's sign-on proxy carry their label"},
		{"platform/cert-manager-powerdns-webhook/chart/Chart.yaml", "name: bp-cert-manager-powerdns-webhook", "the solver's pods carry app.kubernetes.io/name=bp-cert-manager-powerdns-webhook"},
		{"platform/hcloud-csi/chart/values.yaml", `network.openova.io/metadata-access: "true"`, "the node plugin of the Hetzner disk driver carries the metadata label"},
		{"tests/acceptance/sovereign/internal/suite/check_state_canary.go", `"pkg.crossplane.io/provider=provider-opentofu"`, "the pods of provider-opentofu carry the label Crossplane gives a Provider's pods"},
		{"platform/flux/chart/values.yaml", "  policies:\n    create: false", "flux2's own policies are off"},
		{"infra/providers/_shared/cloudinit-control-plane.tftpl", "--disable=traefik --disable=servicelb", "k3s keeps CoreDNS and metrics-server"},
		{"clusters/_template/bootstrap-kit/50-cluster-autoscaler-source.yaml", "kind: Namespace", "the namespace cluster-autoscaler exists on every cloud"},
	} {
		if !strings.Contains(n165Read(t, root, l.file), l.text) {
			t.Errorf("%s no longer holds %q: %s is the claim of an allow file of ring 4", l.file, l.text, l.what)
		}
	}

	// 7. The dial table.
	tableRaw := n165Read(t, root, "tests/acceptance/sovereign/policy-dials.yaml")
	var kept strings.Builder
	for _, line := range strings.Split(tableRaw, "\n") {
		if !strings.HasPrefix(strings.TrimLeft(line, " \t"), "#") {
			kept.WriteString(line + "\n")
		}
	}
	var table struct {
		Dials []struct {
			Name string `yaml:"name"`
			From struct {
				Namespace string `yaml:"namespace"`
			} `yaml:"from"`
			To struct {
				Namespace string `yaml:"namespace"`
				Service   string `yaml:"service"`
				Port      int    `yaml:"port"`
			} `yaml:"to"`
			Expect string `yaml:"expect"`
		} `yaml:"dials"`
	}
	if err := yaml.Unmarshal([]byte(kept.String()), &table); err != nil {
		t.Fatalf("the dial table is not YAML once its comment lines are left out: %v", err)
	}
	podPortOf := map[string]int{"keycloak/keycloak/80": 8080, "cnpg-system/cnpg-webhook-service/443": 9443, "external-secrets-system/external-secrets-webhook/443": 10250, "kyverno/kyverno-svc/443": 9443, "cert-manager/cert-manager-webhook/443": 10250, "flux-system/webhook-receiver/80": 9292}
	rows, canFail := map[string]map[string]bool{}, map[string]bool{}
	for _, d := range table.Dials {
		for _, ns := range []string{d.From.Namespace, d.To.Namespace} {
			if rows[ns] == nil {
				rows[ns] = map[string]bool{}
			}
			rows[ns][d.Expect] = true
		}
		peer, open := n163OpenTargets[d.To.Namespace+"/"+d.To.Service]
		from, to, port := n164Parse(t, d.From.Namespace), n164Parse(t, d.To.Namespace), d.To.Port
		if open {
			to = n164Parse(t, peer)
		} else if p, ok := podPortOf[fmt.Sprintf("%s/%s/%d", d.To.Namespace, d.To.Service, d.To.Port)]; ok {
			port = p
		}
		if d.Expect == "deny" {
			if d.From.Namespace == "default" && n165DefaultDecided[d.To.Namespace] {
				canFail[d.To.Namespace] = true
				if n164Admits(allow[d.To.Namespace], to.podLabels("local"), true, from, "local", port, "TCP") {
					t.Errorf("the dial table row %s expects deny, and the ingress of allow-%s admits default on %d", d.Name, d.To.Namespace, port)
				}
			}
			if open && ring4[d.From.Namespace] {
				canFail[d.From.Namespace] = true
				if n164Admits(allow[d.From.Namespace], from.podLabels("local"), false, to, "local", port, "TCP") {
					t.Errorf("the dial table row %s expects deny, and the egress of allow-%s admits %s on %d", d.Name, d.From.Namespace, peer, port)
				}
			}
			continue
		}
		if !ring4[d.From.Namespace] && !ring4[d.To.Namespace] {
			continue
		}
		if p, ok := allow[from.ns]; ok && enforced[from.ns] && !n164Admits(p, from.podLabels("local"), false, to, "local", port, "TCP") {
			t.Errorf("the dial table row %s expects allow, and the egress of allow-%s does not admit it", d.Name, from.ns)
		}
		if p, ok := allow[to.ns]; ok && enforced[to.ns] && to.pod() && !n164Admits(p, to.podLabels("local"), true, from, "local", port, "TCP") {
			t.Errorf("the dial table row %s expects allow, and the ingress of allow-%s does not admit it", d.Name, to.ns)
		}
	}
	for _, ns := range n165Ring4 {
		if _, driver := n165DriverNS[ns]; driver {
			if len(rows[ns]) != 0 {
				t.Errorf("the dial table has a row of namespace %s, which exists on one cloud only: the check would fail on the other", ns)
			}
			continue
		}
		if !rows[ns]["allow"] || !rows[ns]["deny"] || !canFail[ns] {
			t.Errorf("namespace %s of ring 4 needs an allow row and a deny row that only allow-%s can drop (allow %v, deny %v, decided %v)", ns, ns, rows[ns]["allow"], rows[ns]["deny"], canFail[ns])
		}
	}
}

// n165Read reads a file of the repository by its path with slashes.
func n165Read(t *testing.T, root, path string) string {
	t.Helper()
	return n164Read(t, root, strings.Split(path, "/")...)
}

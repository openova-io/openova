package bootstrapkit

// NET-164: ring 3 of default deny, identity, data and edge helpers. The
// eleven namespaces of the ring (keycloak, oidc-gate, sso-bridge, cnpg,
// shared-data, powerdns, external-dns, catalyst, catalyst-system, org-services
// and reflector) have their allow files
// (platform/network-policies/chart/templates/allow/<namespace>.yaml) and are
// not yet in enforcedNamespaces of kit slot 26: they hold the flows no local
// run makes (public DNS, the cutover, the front door), and NET-166 enforces
// them after the 24-hour audit run has compared its flow report with their
// rules. Until then this test judges the files by a render of the chart with
// the values of slot 26, as Flux substitutes them, and the ring enforced as a
// test value (n164Render), and holds:
//
//  1. slot 26 passes providerAPICIDRs from PROVIDER_API_CIDRS_YAML, the key
//     the deny-egress hold reads in each region, and parentDomains from
//     PARENT_DOMAINS_YAML, the key slot 11 reads; with the ring enforced each
//     namespace has one allow object;
//  2. every edge (n164Edges, and the edges step 6 reads from the values and
//     the code) is admitted on its port and protocol by the egress of its
//     source pod and by the ingress of its destination pod, where that side
//     is under default deny: a rule of the list pods counts only for the pods
//     its selector selects, and a selector without a term on the cluster key
//     matches only the local region; no allow object of the ring admits an
//     edge of n164Unconfigured. The judge (n164Admits) reads matchLabels with
//     and without the prefix k8s:, matchExpressions In, NotIn, Exists and
//     DoesNotExist, port ranges with endPort, and the protocol;
//  3. every rule of the ring is an edge: each peer and each port of each
//     rule admits at least one edge on its side, so a rule no edge names
//     fails here and a rule that is deleted fails its edge in 2;
//  4. the namespaces of the Organizations, by their label openova.io/tier and
//     of either region, are named by exactly three rules of the whole render
//     (every ring enforced): ingress to seaweedfs on 8333, to keycloak on 8080
//     and to catalyst-system on 8080;
//  5. the ranges of providerAPICIDRs are named by one rule of the whole
//     render, allow-catalyst-system's, on 443 over TCP and on no other port;
//     an empty list renders no range on 443 there; a range wider than /8
//     stops the render;
//  6. the outside hosts the pods of the ring dial, read from the values and
//     the code that name them (the cutover's values, the mounts of the
//     follower's kubeconfigs, the name servers of the pool-domain manager, the
//     resolvers of the propagation panel, the WHOIS servers,
//     the parent domains), are each admitted to the pods that dial them, or a
//     row of intended-denials.yaml of the namespace names them; no host of the
//     deny-egress hold (callHomeAssertion.hosts, blockedDomains) nor any
//     outside host the other pods of catalyst are granted is admitted to the pods of step
//     egress-block-test, and a row names each; no list may be empty; the
//     labels the rules select by are the labels the charts and the code give
//     the pods;
//  7. the deny-egress object step egress-block-test writes (the default-deny
//     branch of 08-egress-block-test-job.yaml, run under sh) and the rules of
//     allow-catalyst that select the test Job's pod together admit no host of
//     the hold on 443: neither names one of them, the entity world, or a range
//     that is not private or the cloud's API;
//  8. the dial table holds, for each namespace of the ring, a row that expects
//     allow and a deny row that only its own allow object can drop, and the
//     named rows of the ring; each allow row with an end in the ring is
//     admitted by the allow objects of its ends. A session pod of the access
//     plane (label access.openova.io/session), which no allow object selects,
//     is judged in 2 and 8 by its fence (n164Fence): access-session-base of
//     bp-guacamole with the values of slot 52 and the session's own policy,
//     read from the access controller's code; a session pod that no object
//     selects is denied.

import (
	"bytes"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

var n164Ring3 = []string{"keycloak", "oidc-gate", "sso-bridge", "cnpg", "shared-data", "powerdns", "external-dns", "catalyst", "catalyst-system", "org-services", "reflector"}

const (
	// n164Ranges is the providerAPICIDRs the test gives in place of the kit
	// key, and n164RangeIP an address inside it.
	n164Ranges  = "192.0.2.0/24"
	n164RangeIP = "192.0.2.10"
	// n164FQDN is the SOVEREIGN_FQDN the test substitutes.
	n164FQDN = "t99.omani.works"
	// n164Cluster is the label Cilium gives every endpoint with the name of
	// its cluster; a selector without a term on it matches the local one.
	n164Cluster = "io.cilium.k8s.policy.cluster"
	n164Tier    = "io.cilium.k8s.namespace.labels.openova.io/tier"
	n164NSLabel = "io.kubernetes.pod.namespace"
)

// n164Parents is the parentDomains the test gives in place of the kit key.
var n164Parents = []string{"omani.works", "omani.homes"}

// n164Edge is one flow from an end to an end, on the port and the protocol
// (empty: TCP) the destination listens on. An end is a namespace, with pod
// labels after a slash ("catalyst/cutover.openova.io/step=harbor-prewarm");
// "org", a pod of an Organization, with pod labels after a slash
// ("org/fingate.openova.io/listener=authz"); "entity:<name>"; "dns:<name>"; or
// "ip:<address>". peer: the far end runs in the other region.
type n164Edge struct {
	from, to string
	port     int
	proto    string
	peer     bool
}

func (e n164Edge) String() string {
	p := e.proto
	if p == "" {
		p = "TCP"
	}
	return fmt.Sprintf("%s to %s on %d/%s", e.from, e.to, e.port, p)
}

var n164Edges = []n164Edge{
	// keycloak: the gateway serves auth.<fqdn>; every in-cluster caller of the
	// global Service may come from either region.
	{from: "entity:ingress", to: "keycloak", port: 8080},
	{from: "entity:host", to: "keycloak", port: 8080},
	{from: "entity:remote-node", to: "keycloak", port: 8080},
	{from: "oidc-gate", to: "keycloak", port: 8080, peer: true},
	{from: "gitea", to: "keycloak", port: 8080, peer: true},
	{from: "kube-system/app.kubernetes.io/component=hubble-ui-oauth2-proxy", to: "keycloak", port: 8080, peer: true},
	{from: "sso-bridge", to: "keycloak", port: 8080, peer: true},
	{from: "catalyst-system", to: "keycloak", port: 8080, peer: true},
	{from: "org", to: "keycloak", port: 8080, peer: true},
	{from: "keycloak", to: "keycloak", port: 7800, peer: true},
	{from: "keycloak", to: "catalyst-system/app.kubernetes.io/name=catalyst-api", port: 8080, peer: true},
	{from: "keycloak", to: "shared-data", port: 5432, peer: true},
	{from: "keycloak", to: "openbao", port: 8200},
	{from: "keycloak", to: "openbao", port: 8202},
	{from: "keycloak", to: "entity:kube-apiserver", port: 443},
	{from: "keycloak", to: "entity:kube-apiserver", port: 6443},
	{from: "keycloak", to: "org/fingate.openova.io/listener=authz", port: 8081, peer: true},
	// oidc-gate: the gateway in front, Keycloak and the upstreams behind.
	{from: "entity:ingress", to: "oidc-gate", port: 4180},
	{from: "entity:host", to: "oidc-gate", port: 4180},
	{from: "entity:remote-node", to: "oidc-gate", port: 4180},
	// The name servers' admin page: its own gate alone, of either region.
	{from: "oidc-gate/catalyst.openova.io/component=oidc-gate-powerdns-admin", to: "powerdns-admin", port: 80, peer: true},
	{from: "oidc-gate", to: "chargeback", port: 8080, peer: true},
	// ACC-107: the guacamole gate alone, to the access controller, of either
	// region: on a pair of regions (ACC-250) it dials the global Service whose
	// endpoints are the writer region's controller, so the peer leg is used.
	{from: "oidc-gate/catalyst.openova.io/component=oidc-gate-guacamole", to: "guacamole/app.kubernetes.io/name=access-controller", port: 8080, peer: true},
	// ACC-250: the gate of this region's host, to its own region's controller.
	{from: "oidc-gate/catalyst.openova.io/component=oidc-gate-guacamole-region", to: "guacamole/app.kubernetes.io/name=access-controller", port: 8080},
	// ACC-250: the gate of another region's host, to that region's controller
	// through its global Service.
	{from: "oidc-gate/catalyst.openova.io/peer-gate=guacamole-region", to: "guacamole/app.kubernetes.io/name=access-controller", port: 8080, peer: true},
	// sso-bridge: the reconciler.
	{from: "sso-bridge", to: "openbao", port: 8200},
	{from: "sso-bridge", to: "openbao", port: 8202},
	{from: "sso-bridge", to: "entity:kube-apiserver", port: 443},
	{from: "sso-bridge", to: "entity:kube-apiserver", port: 6443},
	// cnpg: the pair streams and probes across the regions.
	{from: "cnpg", to: "cnpg", port: 5432, peer: true},
	{from: "cnpg-system", to: "cnpg", port: 8000},
	{from: "opentelemetry", to: "cnpg/cnpg.io/podRole=instance", port: 9187},
	// Continuum reads there whether the pair's other member streams (CTL-828).
	{from: "catalyst-system/app.kubernetes.io/name=continuum-controller", to: "cnpg/cnpg.io/podRole=instance", port: 9187},
	{from: "catalyst-system/app.kubernetes.io/name=continuum-controller", to: "org/cnpg.io/podRole=instance", port: 9187},
	// The state of the archive of an Organization's database (SOV-689).
	{from: "opentelemetry", to: "org/cnpg.io/podRole=instance", port: 9187},
	{from: "entity:host", to: "cnpg", port: 8000},
	{from: "cnpg", to: "entity:kube-apiserver", port: 443},
	{from: "cnpg", to: "entity:kube-apiserver", port: 6443},
	// shared-data: the consumers its slots point at it, the peer region.
	{from: "harbor", to: "shared-data", port: 5432, peer: true},
	{from: "grafana", to: "shared-data", port: 5432, peer: true},
	{from: "powerdns-admin", to: "shared-data", port: 5432, peer: true},
	// The Organization service, where the bundled Cluster is off (decision record 0049).
	{from: "org-services/app=org-organizations", to: "shared-data/cnpg.io/podRole=instance", port: 5432, peer: true},
	{from: "org-services/app=org-organizations-erase-old-documents", to: "shared-data/cnpg.io/podRole=instance", port: 5432, peer: true},
	{from: "shared-data", to: "shared-data", port: 5432, peer: true},
	// The database engine of the region's OpenBao server logs in to the
	// instances and rotates the static roles of the consumers (SEC-292).
	{from: "openbao/app.kubernetes.io/name=openbao,component=server", to: "shared-data/cnpg.io/podRole=instance", port: 5432},
	{from: "cnpg-system", to: "shared-data", port: 8000},
	{from: "opentelemetry", to: "shared-data/cnpg.io/podRole=instance", port: 9187},
	// Continuum reads the writer's own view of its standby in the other region
	// there: a member that does not stream may not pin the writer (CTL-624).
	{from: "catalyst-system/app.kubernetes.io/name=continuum-controller", to: "shared-data/cnpg.io/podRole=instance", port: 9187},
	{from: "entity:host", to: "shared-data", port: 8000},
	// The archive and the scheduled backups, where the object store is the
	// S3 gateway of SeaweedFS: the instance pods alone.
	{from: "shared-data/cnpg.io/podRole=instance", to: "seaweedfs", port: 8333},
	{from: "powerdns/cnpg.io/podRole=instance", to: "seaweedfs", port: 8333},
	{from: "powerdns-admin/cnpg.io/podRole=instance", to: "seaweedfs", port: 8333},
	{from: "cnpg/cnpg.io/podRole=instance", to: "seaweedfs", port: 8333},
	{from: "org-services/cnpg.io/podRole=instance", to: "seaweedfs", port: 8333},
	{from: "chargeback/cnpg.io/podRole=instance", to: "seaweedfs", port: 8333},
	{from: "ate-system/cnpg.io/podRole=instance", to: "seaweedfs", port: 8333},
	{from: "ops-records/cnpg.io/podRole=instance", to: "seaweedfs", port: 8333},
	{from: "notification/cnpg.io/podRole=instance", to: "seaweedfs", port: 8333},
	// The state of the infrastructure in the same store: the step of the
	// cutover that writes it there, the step that reads it before the parent is
	// asked to erase its copy, and the two runs that renew the cloud's key and
	// plan with it.
	{from: "catalyst/cutover.openova.io/step=ownership-pivot", to: "seaweedfs", port: 8333},
	{from: "catalyst/cutover.openova.io/step=parent-release", to: "seaweedfs", port: 8333},
	{from: "catalyst/app.kubernetes.io/name=credential-rotation", to: "seaweedfs", port: 8333},
	{from: "catalyst/app.kubernetes.io/name=cloud-key-replacement", to: "seaweedfs", port: 8333},
	{from: "shared-data", to: "openbao", port: 8200},
	{from: "shared-data", to: "openbao", port: 8202},
	{from: "shared-data", to: "entity:kube-apiserver", port: 443},
	{from: "shared-data", to: "entity:kube-apiserver", port: 6443},
	// powerdns: the API and its callers, the name servers on 53.
	{from: "entity:ingress", to: "powerdns", port: 8081},
	{from: "entity:host", to: "powerdns", port: 8081},
	{from: "entity:remote-node", to: "powerdns", port: 8081},
	{from: "external-dns", to: "powerdns", port: 8081},
	{from: "powerdns-admin", to: "powerdns", port: 8081},
	{from: "catalyst-system", to: "powerdns", port: 8081},
	{from: "cert-manager", to: "powerdns", port: 8081},
	{from: "qa-omantel", to: "powerdns", port: 8081},
	{from: "cnpg-system", to: "powerdns", port: 8000},
	{from: "opentelemetry", to: "powerdns/cnpg.io/podRole=instance", port: 9187},
	{from: "entity:host", to: "powerdns", port: 53},
	{from: "entity:host", to: "powerdns", port: 8000},
	{from: "entity:world", to: "powerdns/app.kubernetes.io/name=dnsdist", port: 53, proto: "UDP"},
	{from: "entity:world", to: "powerdns/app.kubernetes.io/name=dnsdist", port: 53, proto: "TCP"},
	// The PowerDNS server of another region asks these name servers for the zone
	// transfer and forwards signed updates to them. Its packets leave with an
	// address of its node, which is remote-node once the mesh knows that node.
	{from: "entity:remote-node", to: "powerdns/app.kubernetes.io/name=dnsdist", port: 53, proto: "UDP"},
	{from: "entity:remote-node", to: "powerdns/app.kubernetes.io/name=dnsdist", port: 53, proto: "TCP"},
	// cert-manager's controller sends its signed update to this region's server
	// (Service port 53, server port 5353), which forwards it to the writer.
	{from: "cert-manager/app.kubernetes.io/name=cert-manager,app.kubernetes.io/component=controller", to: "powerdns/app.kubernetes.io/name=powerdns", port: 5353, proto: "UDP"},
	{from: "cert-manager/app.kubernetes.io/name=cert-manager,app.kubernetes.io/component=controller", to: "powerdns/app.kubernetes.io/name=powerdns", port: 5353, proto: "TCP"},
	{from: "powerdns", to: "openbao", port: 8200},
	{from: "powerdns", to: "openbao", port: 8202},
	{from: "powerdns", to: "entity:kube-apiserver", port: 443},
	{from: "powerdns", to: "entity:kube-apiserver", port: 6443},
	// external-dns and reflector: the kubelet and the API server.
	{from: "entity:host", to: "external-dns", port: 7979},
	{from: "external-dns", to: "entity:kube-apiserver", port: 443},
	{from: "external-dns", to: "entity:kube-apiserver", port: 6443},
	{from: "entity:host", to: "reflector", port: 8080},
	{from: "reflector", to: "entity:kube-apiserver", port: 443},
	{from: "reflector", to: "entity:kube-apiserver", port: 6443},
	// catalyst: what every pod of the cutover reaches (step 6 adds the
	// outside hosts of each Job, read from the cutover's values).
	{from: "catalyst", to: "gitea", port: 3000},
	{from: "catalyst", to: "harbor", port: 8080},
	// The follower's copy in namespace harbor reads a candidate beside its kit,
	// and the artifacts of other
	// registries, which it reads at those registries, never at the parent's.
	{from: "harbor/app.kubernetes.io/component=secondary-harbor-prewarm", to: "dns:parent.example.test", port: 443},
	{from: "harbor/app.kubernetes.io/component=secondary-harbor-prewarm", to: "dns:registry-1.docker.io", port: 443},
	{from: "harbor/app.kubernetes.io/component=secondary-harbor-prewarm", to: "dns:auth.docker.io", port: 443},
	{from: "harbor/app.kubernetes.io/component=secondary-harbor-prewarm", to: "dns:mirror.gcr.io", port: 443},
	{from: "harbor/app.kubernetes.io/component=secondary-harbor-prewarm", to: "dns:quay.io", port: 443},
	{from: "harbor/app.kubernetes.io/component=secondary-harbor-prewarm", to: "dns:registry.k8s.io", port: 443},
	{from: "harbor/app.kubernetes.io/component=secondary-harbor-prewarm", to: "dns:prod-registry-k8s-io-eu-west-1.s3.dualstack.eu-west-1.cloud.example.test", port: 443},
	{from: "harbor/app.kubernetes.io/component=secondary-harbor-prewarm", to: "dns:gcr.io", port: 443},
	{from: "harbor/app.kubernetes.io/component=secondary-harbor-prewarm", to: "dns:public.ecr.aws", port: 443},
	{from: "harbor/app.kubernetes.io/component=secondary-harbor-prewarm", to: "dns:xpkg.upbound.io", port: 443},
	{from: "harbor/app.kubernetes.io/component=secondary-harbor-prewarm", to: "dns:d3qrbvrml4iuq4.cloudfront.net", port: 443},
	{from: "harbor/app.kubernetes.io/component=secondary-harbor-prewarm", to: "dns:nvcr.io", port: 443},
	{from: "harbor/app.kubernetes.io/component=secondary-harbor-prewarm", to: "dns:layers.nvcr.io", port: 443},
	{from: "catalyst", to: "dns:registry." + n164FQDN, port: 443},
	{from: "catalyst", to: "entity:ingress", port: 443},
	{from: "catalyst", to: "entity:host", port: 443},
	{from: "catalyst", to: "entity:remote-node", port: 443},
	{from: "catalyst", to: "entity:kube-apiserver", port: 443},
	{from: "catalyst", to: "entity:kube-apiserver", port: 6443},
	// The pods of step ownership-pivot write the cloud's values into the
	// store of OpenBao of every region (SOV-420).
	{from: "catalyst/cutover.openova.io/step=ownership-pivot", to: "openbao/app.kubernetes.io/name=openbao,component=server", port: 8200},
	{from: "catalyst/cutover.openova.io/step=ownership-pivot", to: "openbao/app.kubernetes.io/name=openbao,component=server", port: 8202},
	{from: "catalyst/cutover.openova.io/step=ownership-pivot", to: "openbao/app.kubernetes.io/name=openbao,component=server", port: 8200, peer: true},
	{from: "catalyst/cutover.openova.io/step=ownership-pivot", to: "openbao/app.kubernetes.io/name=openbao,component=server", port: 8202, peer: true},
	// The watch of the clouds reads the keys in this region's OpenBao and the
	// states at the S3 gateway, where that is the store.
	{from: "catalyst/app.kubernetes.io/name=cloud-watch", to: "openbao/app.kubernetes.io/name=openbao,component=server", port: 8200},
	{from: "catalyst/app.kubernetes.io/name=cloud-watch", to: "openbao/app.kubernetes.io/name=openbao,component=server", port: 8202},
	{from: "catalyst/app.kubernetes.io/name=cloud-watch", to: "seaweedfs", port: 8333},
	// catalyst-system: callers in, the control plane's dials out.
	{from: "entity:ingress", to: "catalyst-system", port: 8080},
	{from: "entity:host", to: "catalyst-system", port: 8080},
	{from: "entity:remote-node", to: "catalyst-system", port: 8080},
	{from: "chargeback", to: "catalyst-system/app.kubernetes.io/name=catalyst-api", port: 8080},
	{from: "opentelemetry", to: "catalyst-system/app.kubernetes.io/name=catalyst-api", port: 8080},
	{from: "opentelemetry", to: "catalyst-system/app.kubernetes.io/name=continuum-controller", port: 9090},
	{from: "model-gateway", to: "catalyst-system", port: 8080},
	{from: "org", to: "catalyst-system", port: 8080, peer: true},
	{from: "catalyst-system", to: "catalyst-system", port: 8082, peer: true},
	{from: "entity:host", to: "catalyst-system", port: 8081},
	// A session pod of the access plane to the exec proxy's access leg (kind
	// pod); its egress is judged by its fence: no allow object selects it.
	{from: "guacamole/access.openova.io/session=true", to: "catalyst-system/app.kubernetes.io/instance=k8s-ws-proxy", port: 8443},
	// A session pod of kind database runs in the target's namespace (ACC-132)
	// and its guacd execs psql through the same leg: the proxy's pods entry
	// admits the session label of any namespace of this region's cluster.
	{from: "acme/access.openova.io/session=true", to: "catalyst-system/app.kubernetes.io/instance=k8s-ws-proxy", port: 8443},
	// The broker's tunnel to a session pod's agent (ACC-107): the access
	// controller's pods entry, by the session label in any namespace of this
	// region's cluster (ACC-131), and the session pod's fence.
	{from: "guacamole/app.kubernetes.io/name=access-controller", to: "guacamole/access.openova.io/session=true", port: 8443},
	{from: "catalyst-system", to: "gitea", port: 3000, peer: true},
	{from: "catalyst-system", to: "nats-system", port: 4222},
	{from: "catalyst-system", to: "newapi", port: 3000, peer: true},
	{from: "catalyst-system", to: "openbao", port: 8200},
	{from: "catalyst-system", to: "openbao", port: 8202},
	{from: "catalyst-system", to: "mimir", port: 8080},
	{from: "catalyst-system", to: "org-services", port: 8080},
	{from: "catalyst-system", to: "org-services", port: 8082},
	{from: "catalyst-system", to: "axon", port: 3001},
	{from: "catalyst-system/app.kubernetes.io/name=catalyst-api", to: "notification", port: 8080, peer: true},
	// ACC-204: catalyst-api alone forwards the disposition of a finding to the
	// access controller of this region's cluster, on its internal port.
	{from: "catalyst-system/app.kubernetes.io/name=catalyst-api", to: "guacamole/app.kubernetes.io/name=access-controller", port: 8081},
	// catalyst-api alone passes the Operations page through to ops-records and
	// the Migrations page to the controller of machine migrations; the policy
	// of each one's own chart admits it.
	{from: "catalyst-system/app.kubernetes.io/name=catalyst-api", to: "ops-records/app.kubernetes.io/name=ops-records", port: 8081},
	{from: "catalyst-system/app.kubernetes.io/name=catalyst-api", to: "vm-migration-system/app.kubernetes.io/name=bp-vm-migration,app.kubernetes.io/component=controller", port: 8080},
	// ACC-617: the record of ended sign-in sessions in this region's Valkey:
	// catalyst-api writes and reads it, the catalog service reads it.
	{from: "catalyst-system/app.kubernetes.io/name=catalyst-api", to: "valkey", port: 6379},
	{from: "catalyst-system/app.kubernetes.io/name=catalyst-catalog", to: "valkey", port: 6379},
	{from: "catalyst-system", to: "entity:kube-apiserver", port: 443},
	{from: "catalyst-system", to: "entity:kube-apiserver", port: 6443},
	{from: "catalyst-system", to: "entity:remote-node", port: 6443},
	// The serving probes of the Application controller and of the continuum
	// observer dial the gateway at the load balancer addresses in its Service's
	// status, a node's address among them, on either listener port
	// (core/controllers/pkg/serving/gateway_address.go).
	{from: "catalyst-system", to: "entity:ingress", port: 443},
	{from: "catalyst-system", to: "entity:ingress", port: 8443},
	{from: "catalyst-system", to: "entity:host", port: 443},
	{from: "catalyst-system", to: "entity:host", port: 8443},
	{from: "catalyst-system", to: "entity:remote-node", port: 443},
	{from: "catalyst-system", to: "entity:remote-node", port: 8443},
	{from: "catalyst-system", to: "dns:pool.openova.io", port: 443},
	{from: "catalyst-system", to: "dns:mail." + n164FQDN, port: 587},
	{from: "catalyst-system", to: "platform", port: 587},
	{from: "catalyst-system", to: "ip:" + n164RangeIP, port: 443},
	// org-services: the gateway in front, the platform services behind, the
	// kubelet on every port it probes.
	{from: "entity:ingress", to: "org-services", port: 8080},
	{from: "entity:host", to: "org-services", port: 8080},
	{from: "entity:remote-node", to: "org-services", port: 8080},
	{from: "chargeback", to: "org-services", port: 8085},
	{from: "cnpg-system", to: "org-services", port: 8000},
	{from: "opentelemetry", to: "org-services/cnpg.io/podRole=instance", port: 9187},
	{from: "opentelemetry", to: "org-services/app=org-provisioning", port: 8084},
	// The Organizations' own database: its owner, and the database engine that
	// sets the password of the role (organizations-database.yaml, SEC-628).
	{from: "org-services/app=org-organizations", to: "org-services/cnpg.io/cluster=org-pg,cnpg.io/podRole=instance", port: 5432},
	{from: "org-services/app=org-organizations-erase-old-documents", to: "org-services/cnpg.io/cluster=org-pg,cnpg.io/podRole=instance", port: 5432},
	{from: "openbao/app.kubernetes.io/name=openbao,component=server", to: "org-services/cnpg.io/cluster=org-pg,cnpg.io/podRole=instance", port: 5432},
	{from: "entity:host", to: "org-services", port: 8081},
	{from: "entity:host", to: "org-services", port: 8082},
	{from: "entity:host", to: "org-services", port: 8083},
	{from: "entity:host", to: "org-services", port: 8084},
	{from: "entity:host", to: "org-services", port: 8085},
	{from: "entity:host", to: "org-services", port: 8086},
	{from: "entity:host", to: "org-services", port: 8087},
	{from: "entity:host", to: "org-services", port: 27017},
	{from: "entity:host", to: "org-services", port: 8000},
	{from: "org-services", to: "nats-system", port: 4222},
	{from: "org-services", to: "valkey", port: 6379},
	{from: "org-services", to: "gitea", port: 3000},
	{from: "org-services", to: "openbao", port: 8200},
	{from: "org-services", to: "openbao", port: 8202},
	{from: "org-services", to: "entity:kube-apiserver", port: 443},
	{from: "org-services", to: "entity:kube-apiserver", port: 6443},
	{from: "org-services", to: "dns:mail." + n164FQDN, port: 587},
	{from: "org-services", to: "platform", port: 587},
	{from: "org-services", to: "dns:oauth2.googleapis.com", port: 443},
	{from: "org-services", to: "dns:www.googleapis.com", port: 443},
	{from: "org-services/app=org-provisioning", to: "entity:ingress", port: 443},
	{from: "org-services/app=org-provisioning", to: "entity:host", port: 443},
	{from: "org-services/app=org-provisioning", to: "entity:remote-node", port: 443},
	// CTL-205: the provisioning service creates an Organization on catalyst-api.
	{from: "org-services/app=org-provisioning", to: "catalyst-system/app.kubernetes.io/name=catalyst-api", port: 8080},
	// ACC-630: the organizations service writes a change of a team into the
	// Organization's record through catalyst-api.
	{from: "org-services/app=org-organizations", to: "catalyst-system/app.kubernetes.io/name=catalyst-api", port: 8080},
	// CTL-710: the Organization gateway relays the state stream of an
	// Organization from catalyst-api.
	{from: "org-services/app=org-gateway", to: "catalyst-system/app.kubernetes.io/name=catalyst-api", port: 8080},
	// SVC-623: the mail server's setup Job asks catalyst-api whether the DNS
	// records of the mail domain are published.
	{from: "platform/catalyst.openova.io/job=stalwart-sovereign-setup", to: "catalyst-system/app.kubernetes.io/name=catalyst-api", port: 8080},
}

// n164EgressOnly are flows of the ring whose receiving side a policy of the
// receiver's own chart admits and its allow object does not (found file): the
// billing engine admits the billing service of org-services by the L7 rule of
// its chart; catalyst-api admits the billing service's pods, for the committed
// offer (BSS-104), by baseline-allow-billing-offer of its own chart
// (products/catalyst/chart/templates/org-services/billing-offer-ingress.yaml),
// and auth's, for the storefront's sign-in code (SVC-621), by
// baseline-allow-gateway-org-stream.
var n164EgressOnly = []n164Edge{
	{from: "org-services", to: "chargeback", port: 8080, peer: true},
	{from: "org-services/app=org-billing", to: "catalyst-system/app.kubernetes.io/name=catalyst-api", port: 8080},
	{from: "org-services/app=org-auth", to: "catalyst-system/app.kubernetes.io/name=catalyst-api", port: 8080},
}

// n164Unconfigured are flows no allow object of the ring may admit, judged on
// the sides in the ring: the callers no line of the tree points at Keycloak's
// Service, and Grafana, which signs on at auth.<fqdn> through the gateway; the
// pods of kube-system but the Hubble UI's sign-on proxy; the collector, to
// which no workload of catalyst-system sends; the continuum controller, which
// opens no database connection to the pair (it reads the instances' metrics);
// the databases of shared-data whose slots
// reflect a Secret that no consumer reads; the operator's metrics port, which
// nothing scrapes; the namespace catalyst, which dials nothing of
// catalyst-system; the namespace default, on the main port of each namespace
// of the ring; the plain pods of catalyst, powerdns and org-services, to
// the peers only some of their pods reach (the list pods); the pods of
// guacamole that are not session pods, to the exec proxy's access leg; a
// session pod, to the plain pods of catalyst-system on that port; the access
// leg from a plain pod of a target's namespace, from a session pod of the peer
// region and on another port (ACC-132: the session label of this region's
// cluster alone reaches it from outside guacamole); a pod
// of the sign-on gate but the page's own, to the name servers' admin page; a pod
// of the sign-on gate but the guacamole ones, to the access controller, the
// gate of a region's own host from the peer region, and a peer gate of another
// name (ACC-250: only the gate of another region's host crosses the mesh); and
// the plain pods of catalyst, to the stores of OpenBao, and the pods of step
// ownership-pivot, to a pod of openbao that is not a server and to the
// cluster port of a server (SOV-420: the step alone, on the API port alone);
// and another node, to a PowerDNS pod that is not a name server, and any peer
// but cert-manager's controller of this cluster, to the server's port 5353;
// and a pod of platform but the mail server's setup Job, to catalyst-api;
// and the collector, to the metrics port of a pod of catalyst-system that is
// not the continuum controller;
// and the pods of catalyst but those of the infrastructure's state, to the S3
// gateway of SeaweedFS, and those pods to its filer.
var n164Unconfigured = []n164Edge{
	{from: "catalyst", to: "seaweedfs", port: 8333},
	{from: "catalyst/cutover.openova.io/step=harbor-prewarm", to: "seaweedfs", port: 8333},
	{from: "catalyst/cutover.openova.io/step=ownership-pivot", to: "seaweedfs", port: 8888},
	{from: "catalyst", to: "openbao/app.kubernetes.io/name=openbao,component=server", port: 8200},
	{from: "catalyst", to: "openbao/app.kubernetes.io/name=openbao,component=server", port: 8200, peer: true},
	// The watch of the clouds reads the store of this region alone.
	{from: "catalyst/app.kubernetes.io/name=cloud-watch", to: "openbao/app.kubernetes.io/name=openbao,component=server", port: 8200, peer: true},
	{from: "catalyst/cutover.openova.io/step=ownership-pivot", to: "openbao/app.kubernetes.io/name=openbao", port: 8200, peer: true},
	{from: "catalyst/cutover.openova.io/step=ownership-pivot", to: "openbao/app.kubernetes.io/name=openbao,component=server", port: 8201, peer: true},
	{from: "org-services", to: "keycloak", port: 8080},
	{from: "external-secrets-system", to: "keycloak", port: 8080},
	{from: "cnpg-system", to: "keycloak", port: 8000},
	{from: "grafana", to: "keycloak", port: 8080},
	{from: "harbor", to: "keycloak", port: 8080},
	{from: "newapi", to: "keycloak", port: 8080},
	{from: "kube-system", to: "keycloak", port: 8080},
	{from: "catalyst-system", to: "opentelemetry", port: 4317},
	{from: "catalyst-system", to: "opentelemetry", port: 4318},
	{from: "opentelemetry", to: "catalyst-system", port: 9090},
	{from: "catalyst-system", to: "cnpg", port: 5432},
	{from: "org-services", to: "shared-data", port: 5432},
	// Of openbao the server pods alone, and of the databases org-pg alone.
	{from: "openbao", to: "org-services/cnpg.io/cluster=org-pg,cnpg.io/podRole=instance", port: 5432},
	{from: "openbao/app.kubernetes.io/name=openbao,component=server", to: "org-services/cnpg.io/podRole=instance", port: 5432},
	{from: "gitea", to: "shared-data", port: 5432},
	{from: "newapi", to: "shared-data", port: 5432},
	{from: "powerdns", to: "shared-data", port: 5432},
	{from: "catalyst-system", to: "shared-data", port: 5432},
	{from: "cnpg-system", to: "shared-data", port: 9187},
	{from: "cnpg-system", to: "cnpg", port: 9187},
	{from: "catalyst", to: "catalyst-system", port: 8080},
	{from: "platform", to: "catalyst-system/app.kubernetes.io/name=catalyst-api", port: 8080},
	{from: "guacamole", to: "catalyst-system", port: 8443},
	{from: "guacamole/access.openova.io/session=true", to: "catalyst-system", port: 8443},
	{from: "acme", to: "catalyst-system/app.kubernetes.io/instance=k8s-ws-proxy", port: 8443},
	{from: "acme/access.openova.io/session=true", to: "catalyst-system/app.kubernetes.io/instance=k8s-ws-proxy", port: 8443, peer: true},
	{from: "acme/access.openova.io/session=true", to: "catalyst-system/app.kubernetes.io/instance=k8s-ws-proxy", port: 22},
	{from: "oidc-gate/catalyst.openova.io/component=oidc-gate-chargeback", to: "powerdns-admin", port: 80},
	{from: "oidc-gate/catalyst.openova.io/component=oidc-gate-chargeback", to: "powerdns-admin", port: 80, peer: true},
	{from: "oidc-gate/catalyst.openova.io/component=oidc-gate-chargeback", to: "guacamole/app.kubernetes.io/name=access-controller", port: 8080},
	{from: "oidc-gate/catalyst.openova.io/component=oidc-gate-guacamole-region", to: "guacamole/app.kubernetes.io/name=access-controller", port: 8080, peer: true},
	{from: "oidc-gate/catalyst.openova.io/peer-gate=chargeback", to: "guacamole/app.kubernetes.io/name=access-controller", port: 8080, peer: true},
	{from: "catalyst-system", to: "valkey", port: 6379},
	{from: "default", to: "keycloak", port: 8080},
	{from: "default", to: "oidc-gate", port: 4180},
	{from: "default", to: "cnpg", port: 5432},
	{from: "default", to: "shared-data", port: 5432},
	{from: "default", to: "powerdns", port: 8081},
	{from: "default", to: "powerdns", port: 53},
	{from: "default", to: "powerdns/app.kubernetes.io/name=dnsdist", port: 53, proto: "UDP"},
	{from: "default", to: "external-dns", port: 7979},
	{from: "default", to: "catalyst-system", port: 8080},
	{from: "default", to: "org-services", port: 8080},
	{from: "default", to: "reflector", port: 8080},
	{from: "catalyst", to: "dns:github.com", port: 443},
	{from: "catalyst", to: "dns:ghcr.io", port: 443},
	{from: "catalyst", to: "dns:harbor.openova.io", port: 443},
	{from: "catalyst", to: "entity:remote-node", port: 6443},
	{from: "entity:world", to: "powerdns", port: 53, proto: "UDP"},
	{from: "entity:world", to: "powerdns", port: 53},
	// Another node reaches the name servers alone, and the server's own port
	// is open to cert-manager's controller of this region's cluster alone.
	{from: "entity:remote-node", to: "powerdns", port: 53, proto: "UDP"},
	{from: "entity:remote-node", to: "powerdns", port: 53},
	{from: "entity:remote-node", to: "powerdns/app.kubernetes.io/name=powerdns", port: 5353, proto: "UDP"},
	{from: "entity:remote-node", to: "powerdns/app.kubernetes.io/name=powerdns", port: 5353},
	{from: "entity:world", to: "powerdns/app.kubernetes.io/name=powerdns", port: 5353, proto: "UDP"},
	{from: "default", to: "powerdns/app.kubernetes.io/name=powerdns", port: 5353, proto: "UDP"},
	{from: "cert-manager/app.kubernetes.io/name=cert-manager", to: "powerdns/app.kubernetes.io/name=powerdns", port: 5353, proto: "UDP"},
	{from: "cert-manager/app.kubernetes.io/name=cert-manager", to: "powerdns/app.kubernetes.io/name=powerdns", port: 5353},
	{from: "cert-manager/app.kubernetes.io/name=cert-manager,app.kubernetes.io/component=controller", to: "powerdns/app.kubernetes.io/name=powerdns", port: 5353, proto: "UDP", peer: true},
	{from: "cert-manager/app.kubernetes.io/name=cert-manager,app.kubernetes.io/component=controller", to: "powerdns/app.kubernetes.io/name=powerdns", port: 5353, peer: true},
	{from: "cert-manager/app.kubernetes.io/name=cert-manager,app.kubernetes.io/component=controller", to: "powerdns", port: 5353, proto: "UDP"},
	{from: "powerdns", to: "dns:ns1.openova.io", port: 53},
	{from: "org-services", to: "entity:ingress", port: 443},
	{from: "org-services", to: "dns:console.acme.omani.homes", port: 443},
	{from: "org-services", to: "catalyst-system/app.kubernetes.io/name=catalyst-api", port: 8080},
	// The parent's PowerDNS: no workload of a Sovereign holds its key or
	// endpoint (SOV-311), so the control plane may not reach it.
	{from: "catalyst-system", to: "dns:pdns.openova.io", port: 443},
	{from: "catalyst-system/app.kubernetes.io/name=catalyst-api", to: "dns:pdns.openova.io", port: 443},
}

// n164DefaultDecided are the namespaces of the ring whose main port no policy
// of their own charts selects, so that a dial of the namespace default to it
// connects unless default deny is in force and their allow object does not
// admit it. Cilium admits the union of every policy that selects a pod: a
// chart policy that admits every source (Keycloak's on 8080) keeps the port
// open whatever the allow file says, and one that already selects the pods
// and admits named callers only (the sign-on gate's, ExternalDNS's,
// catalyst-system's namespace baseline) drops the dial with or without the
// ring, so a deny row from default to them proves nothing of the allow file.
var n164DefaultDecided = map[string]bool{"powerdns": true, "org-services": true}

// n164ServicePods are the labels of the pods behind a Service of the dial
// table whose allow rules, or the fence of a session pod, select by more than
// the namespace.
var n164ServicePods = map[string]string{
	"catalyst-system/catalyst-api": "catalyst-system/app.kubernetes.io/name=catalyst-api",
	"catalyst-system/k8s-ws-proxy": "catalyst-system/app.kubernetes.io/instance=k8s-ws-proxy",
	"guacamole/access-controller":  "guacamole/app.kubernetes.io/name=access-controller",
	"conformance/fingate-api":      "org/fingate.openova.io/listener=authz",
}

// n164Sel is an endpoint selector of a rendered rule.
type n164Sel struct {
	MatchLabels      map[string]string `yaml:"matchLabels"`
	MatchExpressions []struct {
		Key      string   `yaml:"key"`
		Operator string   `yaml:"operator"`
		Values   []string `yaml:"values"`
	} `yaml:"matchExpressions"`
}

type n164Port struct {
	Port     string `yaml:"port"`
	EndPort  int    `yaml:"endPort"`
	Protocol string `yaml:"protocol"`
}

type n164Name struct {
	MatchName    string `yaml:"matchName"`
	MatchPattern string `yaml:"matchPattern"`
}

type n164CIDRSet struct {
	CIDR string `yaml:"cidr"`
}

// n164Rule is one ingress or egress rule of a rendered policy.
type n164Rule struct {
	FromEndpoints []n164Sel     `yaml:"fromEndpoints"`
	ToEndpoints   []n164Sel     `yaml:"toEndpoints"`
	FromEntities  []string      `yaml:"fromEntities"`
	ToEntities    []string      `yaml:"toEntities"`
	FromCIDR      []string      `yaml:"fromCIDR"`
	ToCIDR        []string      `yaml:"toCIDR"`
	FromCIDRSet   []n164CIDRSet `yaml:"fromCIDRSet"`
	ToCIDRSet     []n164CIDRSet `yaml:"toCIDRSet"`
	ToFQDNs       []n164Name    `yaml:"toFQDNs"`
	ToPorts       []struct {
		Ports []n164Port `yaml:"ports"`
	} `yaml:"toPorts"`
}

type n164Spec struct {
	EndpointSelector n164Sel    `yaml:"endpointSelector"`
	Ingress          []n164Rule `yaml:"ingress"`
	Egress           []n164Rule `yaml:"egress"`
}

// n164Policy is a rendered CiliumClusterwideNetworkPolicy: its rule spec and
// its list specs, each with its own endpoint selector.
type n164Policy struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec  *n164Spec  `yaml:"spec"`
	Specs []n164Spec `yaml:"specs"`
}

func (p n164Policy) all() []n164Spec {
	var out []n164Spec
	if p.Spec != nil {
		out = append(out, *p.Spec)
	}
	return append(out, p.Specs...)
}

// n164End is one end of an edge.
type n164End struct {
	ns, entity, dns string
	ip              net.IP
	labels          map[string]string
	org             bool
}

func n164Parse(t *testing.T, s string) n164End {
	t.Helper()
	switch {
	case strings.HasPrefix(s, "entity:"):
		return n164End{entity: strings.TrimPrefix(s, "entity:")}
	case strings.HasPrefix(s, "dns:"):
		return n164End{dns: strings.TrimPrefix(s, "dns:")}
	case strings.HasPrefix(s, "ip:"):
		ip := net.ParseIP(strings.TrimPrefix(s, "ip:"))
		if ip == nil {
			t.Fatalf("the end %q holds no address", s)
		}
		return n164End{ip: ip}
	}
	ns, rest, _ := strings.Cut(s, "/")
	e := n164End{ns: ns, labels: map[string]string{}}
	if ns == "org" {
		e = n164End{ns: "conformance", org: true, labels: map[string]string{n164Tier: "org"}}
	}
	if rest != "" {
		for _, kv := range strings.Split(rest, ",") {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				t.Fatalf("the end %q has a label without a value", s)
			}
			e.labels[k] = v
		}
	}
	return e
}

func (e n164End) pod() bool { return e.ns != "" }

// podLabels are the labels Cilium gives the pod of the end in cluster.
func (e n164End) podLabels(cluster string) map[string]string {
	l := map[string]string{n164NSLabel: e.ns, n164Cluster: cluster}
	for k, v := range e.labels {
		l[k] = v
	}
	return l
}

// n164Key strips the source prefix of a label key in a selector.
func n164Key(k string) string {
	return strings.TrimPrefix(strings.TrimPrefix(k, "k8s:"), "any:")
}

// n164Matches reports whether a selector selects a pod with labels. A
// selector without a term on the cluster key selects the local cluster only
// (the policy-default-local-cluster of Cilium).
func n164Matches(s n164Sel, labels map[string]string) bool {
	cluster := false
	for k, v := range s.MatchLabels {
		k = n164Key(k)
		cluster = cluster || k == n164Cluster
		if lv, ok := labels[k]; !ok || lv != v {
			return false
		}
	}
	for _, x := range s.MatchExpressions {
		k := n164Key(x.Key)
		cluster = cluster || k == n164Cluster
		v, ok := labels[k]
		switch x.Operator {
		case "In":
			if !ok || !slices.Contains(x.Values, v) {
				return false
			}
		case "NotIn":
			if ok && slices.Contains(x.Values, v) {
				return false
			}
		case "Exists":
			if !ok {
				return false
			}
		case "DoesNotExist":
			if ok {
				return false
			}
		default:
			return false
		}
	}
	return cluster || labels[n164Cluster] == "local"
}

// n164PortOK reports whether a rule admits port over proto ("TCP" or "UDP").
func n164PortOK(r n164Rule, port int, proto string) bool {
	if len(r.ToPorts) == 0 {
		return true
	}
	for _, tp := range r.ToPorts {
		for _, p := range tp.Ports {
			lo, err := strconv.Atoi(p.Port)
			if err != nil {
				continue
			}
			hi := lo
			if p.EndPort > lo {
				hi = p.EndPort
			}
			pr := strings.ToUpper(p.Protocol)
			if (pr == "" || pr == "ANY" || pr == proto) && (lo == 0 || (port >= lo && port <= hi)) {
				return true
			}
		}
	}
	return false
}

// n164NameMatches reports whether a toFQDNs entry admits a DNS name: a
// matchName exactly, a matchPattern "*.<x>" one label under x, "**.<x>" one or
// more labels under x.
func n164NameMatches(f n164Name, name string) bool {
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	if f.MatchName != "" && strings.ToLower(strings.TrimSuffix(f.MatchName, ".")) == name {
		return true
	}
	p := strings.ToLower(f.MatchPattern)
	switch {
	case p == "":
		return false
	case p == "*":
		return true
	case strings.HasPrefix(p, "**."):
		under, ok := strings.CutSuffix(name, "."+p[3:])
		return ok && under != ""
	case strings.HasPrefix(p, "*."):
		under, ok := strings.CutSuffix(name, "."+p[2:])
		return ok && under != "" && !strings.Contains(under, ".")
	}
	return p == name
}

// n164World are the entities that hold an address outside the cluster.
var n164World = []string{"world", "world-ipv4", "world-ipv6", "all"}

// n164PeerOK reports whether a rule names the peer: an endpoint selector
// that selects the peer's pod in cluster, its entity, its DNS name, a range
// holding its address, or (a peer outside the cluster) an entity of the
// world. A rule that names no peer at all admits every peer.
func n164PeerOK(r n164Rule, ingress bool, peer n164End, cluster string) bool {
	sels, ents, cidrs := r.ToEndpoints, r.ToEntities, r.ToCIDR
	sets, fqdns := r.ToCIDRSet, r.ToFQDNs
	if ingress {
		sels, ents, cidrs, sets, fqdns = r.FromEndpoints, r.FromEntities, r.FromCIDR, r.FromCIDRSet, nil
	}
	for _, s := range sets {
		cidrs = append(cidrs, s.CIDR)
	}
	if len(sels) == 0 && len(ents) == 0 && len(cidrs) == 0 && len(fqdns) == 0 {
		return true
	}
	outside := peer.dns != "" || (peer.ip != nil && !peer.ip.IsPrivate()) || peer.entity == "world"
	for _, e := range ents {
		switch {
		case e == "all", outside && slices.Contains(n164World, e):
			return true
		case peer.entity != "" && e == peer.entity:
			return true
		case e == "cluster" && !outside && cluster == "local":
			return true
		}
	}
	switch {
	case peer.dns != "":
		for _, f := range fqdns {
			if n164NameMatches(f, peer.dns) {
				return true
			}
		}
	case peer.ip != nil:
		for _, c := range cidrs {
			if !strings.Contains(c, "/") {
				c += "/32"
			}
			if _, n, err := net.ParseCIDR(c); err == nil && n.Contains(peer.ip) {
				return true
			}
		}
	case peer.pod():
		l := peer.podLabels(cluster)
		for _, s := range sels {
			if n164Matches(s, l) {
				return true
			}
		}
	}
	return false
}

// n164Selects reports whether an allow object judges the pod with labels. A
// pod that is not a session pod of the access plane: always, as before the
// session pods (n164Admits then finds whether a spec selects it; a pod that
// none selects is denied, as the namespace's default deny selects every pod).
// A session pod: when the endpoint selector of one of its specs selects it.
// No allow object selects one (the helper's term access.openova.io/session
// DoesNotExist): its fence judges it (n164FenceAdmits).
func n164Selects(p n164Policy, labels map[string]string) bool {
	if _, session := labels["access.openova.io/session"]; !session {
		return true
	}
	for _, s := range p.all() {
		if n164Matches(s.EndpointSelector, labels) {
			return true
		}
	}
	return false
}

// n164Admits reports whether a policy admits, for the pod with labels
// subject, the peer (in cluster) on port over proto, in the direction given:
// any rule of a spec whose endpoint selector selects the pod. The empty rule
// {} admits nothing: it only puts the pods under default deny
// (access-session-base's ingress).
func n164Admits(p n164Policy, subject map[string]string, ingress bool, peer n164End, cluster string, port int, proto string) bool {
	for _, s := range p.all() {
		if !n164Matches(s.EndpointSelector, subject) {
			continue
		}
		rules := s.Egress
		if ingress {
			rules = s.Ingress
		}
		for _, r := range rules {
			if n164Empty(r) {
				continue
			}
			if n164PortOK(r, port, proto) && n164PeerOK(r, ingress, peer, cluster) {
				return true
			}
		}
	}
	return false
}

func n164Empty(r n164Rule) bool {
	return len(r.FromEndpoints)+len(r.ToEndpoints)+len(r.FromEntities)+len(r.ToEntities)+len(r.FromCIDR)+len(r.ToCIDR)+
		len(r.FromCIDRSet)+len(r.ToCIDRSet)+len(r.ToFQDNs)+len(r.ToPorts) == 0
}

// n164FenceAdmits reports whether the fence of a session pod admits the peer
// for the pod with labels subject: the objects of the fence that select the
// pod (n164Fence), which carries its session's UID besides. It never skips
// the pod: when no object selects it, nothing admits it, and it is denied.
func n164FenceAdmits(t *testing.T, root, helmBin string, subject map[string]string, ingress bool, peer n164End, cluster string, port int, proto string) bool {
	t.Helper()
	fence, uid := n164Fence(t, root, helmBin, subject[n164NSLabel])
	pod := map[string]string{}
	for k, v := range subject {
		pod[k] = v
	}
	for k, v := range uid {
		pod[k] = v
	}
	for _, p := range fence {
		if n164Admits(p, pod, ingress, peer, cluster, port, proto) {
			return true
		}
	}
	return false
}

// n164Fence is the fence of a session pod of kind pod in namespace ns
// (ADR-0033), the objects that select it where no allow object does: every
// Cilium policy bp-guacamole renders with the values of slot 52
// (access-session-base), and the session's own CiliumNetworkPolicy, which
// the access controller creates for each session (n164SessionOwn). It also
// returns the label of the session's UID that the controller gives the pod.
func n164Fence(t *testing.T, root, helmBin, ns string) ([]n164Policy, map[string]string) {
	t.Helper()
	values := n164KitValues(t, root, "52-bp-guacamole.yaml")
	n164SessionBase.once.Do(func() { n164SessionBase.docs, n164SessionBase.err = n164RenderGuacamole(root, helmBin, values) })
	if n164SessionBase.err != nil {
		t.Fatalf("bp-guacamole with the values of slot 52: %v", n164SessionBase.err)
	}
	own, uid := n164SessionOwn(t, root, ns)
	return append(append([]n164Policy{}, n164SessionBase.docs...), own), uid
}

// n164SessionBase holds the Cilium policies of bp-guacamole, rendered once
// for the tests of the package.
var n164SessionBase struct {
	once sync.Once
	docs []n164Policy
	err  error
}

// n164RenderGuacamole renders bp-guacamole (kit slot 52, namespace guacamole)
// with values, its dependencies built in a copy of the chart, and returns its
// Cilium policies; a namespaced one selects in its namespace only.
func n164RenderGuacamole(root, helmBin string, values map[string]any) ([]n164Policy, error) {
	dir, err := os.MkdirTemp("", "bp-guacamole-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	// The chart's file:// dependency is resolved from its own folder, so the copy holds both.
	chart := filepath.Join(dir, "platform", "guacamole", "chart")
	if err := os.CopyFS(filepath.Join(dir, "platform", "secrets-lib"), os.DirFS(filepath.Join(root, "platform", "secrets-lib"))); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(chart), 0o750); err != nil {
		return nil, err
	}
	if out, err := exec.Command("cp", "-r", filepath.Join(root, "platform", "guacamole", "chart"), chart).CombinedOutput(); err != nil { //nolint:gosec // the chart of the repository into the test's folder
		return nil, fmt.Errorf("copy the chart: %v %s", err, out)
	}
	for _, d := range []string{"charts", "tests"} {
		if err := os.RemoveAll(filepath.Join(chart, d)); err != nil {
			return nil, err
		}
	}
	dep := exec.Command("bash", filepath.Join(root, "scripts", "helm-dep.sh"), "build", chart) //nolint:gosec // the repository's dependency script on the test's copy
	dep.Env = append(os.Environ(), "HELM_BIN="+helmBin)
	if out, err := dep.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("scripts/helm-dep.sh build: %v\n%s", err, out)
	}
	raw, err := yaml.Marshal(values)
	if err != nil {
		return nil, err
	}
	file := filepath.Join(dir, "slot-52.yaml")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		return nil, err
	}
	out, err := exec.Command(helmBin, "template", "guacamole", chart, "--namespace", "guacamole", "-f", file).CombinedOutput() //nolint:gosec // G204: the helm of the test, the chart of the tree
	if err != nil {
		return nil, fmt.Errorf("helm template: %v\n%s", err, out)
	}
	var docs []n164Policy
	for _, doc := range strings.Split(string(out), "\n---") {
		var p n164Policy
		if yaml.Unmarshal([]byte(doc), &p) != nil || (p.Kind != "CiliumClusterwideNetworkPolicy" && p.Kind != "CiliumNetworkPolicy") {
			continue
		}
		if p.Kind == "CiliumNetworkPolicy" {
			if p.Spec != nil {
				p.Spec.EndpointSelector.MatchLabels = n164With(p.Spec.EndpointSelector.MatchLabels, n164NSLabel, "guacamole")
			}
			for i := range p.Specs {
				p.Specs[i].EndpointSelector.MatchLabels = n164With(p.Specs[i].EndpointSelector.MatchLabels, n164NSLabel, "guacamole")
			}
		}
		docs = append(docs, p)
	}
	return docs, nil
}

func n164With(m map[string]string, k, v string) map[string]string {
	out := map[string]string{k: v}
	for key, val := range m {
		out[key] = val
	}
	return out
}

// n164SessionOwn is the session's own CiliumNetworkPolicy for a session pod
// of kind pod in namespace ns, as the access controller builds it, read from
// its code: Policy and Rule in kinds.go (the controller's port 8081, the
// selector by the session's UID), the egress of kind pod in pod.go (the exec
// proxy), the proxy's port in cmd/main.go; and the label of the session's UID
// that Pod in kinds.go gives the pod.
func n164SessionOwn(t *testing.T, root, ns string) (n164Policy, map[string]string) {
	t.Helper()
	kinds := n164Read(t, root, "core", "controllers", "access", "internal", "kinds", "kinds.go")
	pod := n164Read(t, root, "core", "controllers", "access", "internal", "kinds", "pod.go")
	main := n164Read(t, root, "core", "controllers", "access", "cmd", "main.go")
	labels := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^\s*(Label\w+)\s*=\s*"([^"]+)"`).FindAllStringSubmatch(kinds, -1) {
		labels[m[1]] = m[2]
	}
	sel := regexp.MustCompile(`"endpointSelector": map\[string\]any\{"matchLabels": map\[string\]string\{(Label\w+): string\(s\.UID\)\}\}`).FindStringSubmatch(kinds)
	uid := regexp.MustCompile(`Labels:\s+map\[string\]string\{LabelSession: "true", (Label\w+): string\(s\.UID\)`).FindStringSubmatch(kinds)
	base := regexp.MustCompile(`append\(\[\]EgressRule\{Rule\(env\.AccessNamespace, "([^"]+)", "([^"]+)", "([0-9]+)"\)\}, p\.Egress\.\.\.\)`).FindStringSubmatch(kinds)
	kind := regexp.MustCompile(`Egress:\s+\[\]EgressRule\{Rule\("([^"]+)", "([^"]+)", "([^"]+)", strconv\.Itoa\(env\.ProxyPort\)\)\}`).FindStringSubmatch(pod)
	port := regexp.MustCompile(`ProxyPort: ([0-9]+)`).FindStringSubmatch(main)
	if sel == nil || uid == nil || base == nil || kind == nil || port == nil || labels[sel[1]] == "" || labels[uid[1]] == "" ||
		!strings.Contains(kinds, `{"port": port, "protocol": "TCP"}`) || !strings.Contains(pod, "PodNamespace: env.AccessNamespace") {
		t.Fatal("core/controllers/access no longer builds the session's own policy as this test reads it: Policy, Rule and Pod in kinds.go, the egress of kind pod in pod.go, ProxyPort in cmd/main.go")
	}
	text := fmt.Sprintf("kind: CiliumNetworkPolicy\nspec:\n  endpointSelector: {matchLabels: {%q: %q, %q: the-session}}\n  egress:\n"+
		"    - toEndpoints: [{matchLabels: {%q: %q, %q: %q}}]\n      toPorts: [{ports: [{port: %q, protocol: TCP}]}]\n"+
		"    - toEndpoints: [{matchLabels: {%q: %q, %q: %q}}]\n      toPorts: [{ports: [{port: %q, protocol: TCP}]}]\n",
		n164NSLabel, ns, labels[sel[1]], n164NSLabel, ns, base[1], base[2], base[3], n164NSLabel, kind[1], kind[2], kind[3], port[1])
	var p n164Policy
	if err := yaml.Unmarshal([]byte(text), &p); err != nil {
		t.Fatalf("the session's own policy does not read: %v\n%s", err, text)
	}
	return p, map[string]string{labels[uid[1]]: "the-session"}
}

func n164Proto(e n164Edge) string {
	if e.proto == "" {
		return "TCP"
	}
	return e.proto
}

// n164SlotValues returns the values of the HelmRelease of slot 26 as Flux
// substitutes the manifest: ${NAME:=default} gives its default before the
// YAML is read, so a list default stays a list; ${SOVEREIGN_FQDN} the test
// FQDN.
func n164SlotValues(t *testing.T, root string) map[string]any {
	t.Helper()
	return n164KitValues(t, root, "26-network-policies.yaml")
}

// n164KitValues returns the values of the HelmRelease of the kit slot file,
// substituted as n164SlotValues says.
func n164KitValues(t *testing.T, root, slot string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "clusters", "_template", "bootstrap-kit", slot)) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	text := n162Var.ReplaceAllStringFunc(string(raw), func(m string) string {
		p := n162Var.FindStringSubmatch(m)
		if p[1] == "SOVEREIGN_FQDN" {
			return n164FQDN
		}
		return p[3]
	})
	for _, doc := range strings.Split(text, "\n---") {
		var hr struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Values map[string]any `yaml:"values"`
			} `yaml:"spec"`
		}
		if yaml.Unmarshal([]byte(doc), &hr) == nil && hr.Kind == "HelmRelease" {
			return hr.Spec.Values
		}
	}
	t.Fatalf("%s holds no HelmRelease", slot)
	return nil
}

// n164Render renders bp-network-policies with the values of slot 26, the
// ring enforced beside the slot's own list, and the overrides, and returns
// the allow objects by namespace, the enforced namespaces, and the output of
// a render that fails ("" when it passes).
func n164Render(t *testing.T, root, helmBin string, override map[string]any) (map[string]n164Policy, map[string]bool, string) {
	t.Helper()
	v := n164SlotValues(t, root)
	enforced := map[string]bool{}
	list := []any{}
	slotList, _ := v["enforcedNamespaces"].([]any)
	for _, ns := range append(slotList, func() []any {
		out := []any{}
		for _, ns := range n164Ring3 {
			out = append(out, ns)
		}
		return out
	}()...) {
		if s := fmt.Sprint(ns); !enforced[s] {
			enforced[s] = true
			list = append(list, s)
		}
	}
	v["enforcedNamespaces"] = list
	parents := []any{}
	for _, p := range n164Parents {
		parents = append(parents, map[string]any{"name": p, "role": "org-pool"})
	}
	v["parentDomains"] = parents
	v["providerAPICIDRs"] = []any{n164Ranges}
	for k, x := range override {
		v[k] = x
	}
	out, err := yaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, out, 0o600); err != nil {
		t.Fatal(err)
	}
	chart := filepath.Join(root, "platform", "network-policies", "chart")
	rendered, err := exec.Command(helmBin, "template", "network-policies", chart, "--namespace", "catalyst-system", "--skip-tests", "-f", values).CombinedOutput() //nolint:gosec // G204: the helm of the test, the chart of the tree
	if err != nil {
		return nil, enforced, string(rendered)
	}
	allow := map[string]n164Policy{}
	dec := yaml.NewDecoder(strings.NewReader(string(rendered)))
	for {
		var p n164Policy
		if dec.Decode(&p) != nil {
			break
		}
		if ns, ok := strings.CutPrefix(p.Metadata.Name, "allow-"); ok && p.Kind == "CiliumClusterwideNetworkPolicy" {
			if _, twice := allow[ns]; twice {
				t.Errorf("the render holds allow-%s twice", ns)
			}
			allow[ns] = p
		}
	}
	return allow, enforced, ""
}

// n164HelmValue returns the raw value of key path in the values of the
// HelmRelease of a kit slot, before Flux substitutes it.
func n164HelmValue(t *testing.T, root, slot string, path ...string) any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "clusters", "_template", "bootstrap-kit", slot)) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range strings.Split(string(raw), "\n---") {
		var hr struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Values map[string]any `yaml:"values"`
			} `yaml:"spec"`
		}
		if yaml.Unmarshal([]byte(doc), &hr) != nil || hr.Kind != "HelmRelease" {
			continue
		}
		var v any = hr.Spec.Values
		for _, k := range path {
			m, _ := v.(map[string]any)
			v = m[k]
		}
		return v
	}
	t.Fatalf("%s holds no HelmRelease", slot)
	return nil
}

// n164Read reads a file of the repository.
func n164Read(t *testing.T, root string, path ...string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(append([]string{root}, path...)...)) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// n164CutoverValues are the values of the cutover chart that name the outside
// hosts its pods dial.
type n164CutoverValues struct {
	Upstream struct {
		RepoURL string `yaml:"repoURL"`
	} `yaml:"upstream"`
	ClosureCopy struct {
		OriginHost   string `yaml:"originHost"`
		OriginScheme string `yaml:"originScheme"`
	} `yaml:"closureCopy"`
	EgressTest struct {
		BlockedDomains []string `yaml:"blockedDomains"`
		FrontDoor      struct {
			Hosts []string `yaml:"hosts"`
		} `yaml:"frontDoor"`
		CallHomeAssertion struct {
			Hosts []string `yaml:"hosts"`
		} `yaml:"callHomeAssertion"`
	} `yaml:"egressTest"`
}

// n164Also are the hosts a registry or a download answers from beside its
// own: Docker Hub gives its token at auth.docker.io and its blobs from three
// hosts, and its images lie on mirror.gcr.io too; ghcr.io serves its blobs from
// pkg-containers.githubusercontent.com; registry.k8s.io from a bucket per region.
var n164Also = map[string][]string{
	"docker.io": {"registry-1.docker.io", "auth.docker.io", "production.cloudflare.docker.com", "production.cloudfront.docker.com",
		"docker-images-prod.6aa30f8b08e16409b46e0173d6de2f56.r2.cloudflarestorage.com", "mirror.gcr.io"},
	"gcr.io":               {"storage.googleapis.com"},
	"quay.io":              {"cdn.quay.io", "cdn01.quay.io"},
	"registry.k8s.io":      n164K8sBuckets(),
	"public.ecr.aws":       {"d5l0dvt14r5h8.cloudfront.net"},
	"registry-1.docker.io": {"auth.docker.io", "production.cloudflare.docker.com"},
	"index.docker.io":      {"auth.docker.io", "production.cloudflare.docker.com"},
	"ghcr.io":              {"pkg-containers.githubusercontent.com"},
	"xpkg.upbound.io":      {"d3qrbvrml4iuq4.cloudfront.net"},
	"nvcr.io":              {"layers.nvcr.io"},
}

// n164K8sBuckets are the hosts registry.k8s.io redirects a blob to; the buckets
// lie under the domain of the reader's cloud (CLOUD_API_DOMAIN).
func n164K8sBuckets() []string {
	out := []string{"us-west1-docker.pkg.dev", "767373bbdcb8270361b96548387bf2a9ad0d48758c35-eu-west-2.s3.dualstack.eu-west-2.cloud.example.test"}
	for _, r := range strings.Fields(`af-south-1 ap-east-1 ap-northeast-1 ap-northeast-2 ap-northeast-3 ap-south-1 ap-south-2
		ap-southeast-1 ap-southeast-2 ap-southeast-3 ap-southeast-4 ap-southeast-5 ap-southeast-6 ap-southeast-7 ca-central-1 ca-west-1
		eu-central-1 eu-central-2 eu-north-1 eu-south-1 eu-south-2 eu-west-1 eu-west-3 il-central-1 me-central-1 mx-central-1
		sa-east-1 us-east-1 us-east-2 us-west-1 us-west-2`) {
		out = append(out, "prod-registry-k8s-io-"+r+".s3.dualstack."+r+".cloud.example.test")
	}
	return out
}

// n164Kit is CATALOG_URL on a Sovereign that was made from a candidate its
// parent's registry serves.
const n164Kit = "https://parent.example.test/proxy-ghcr/acme/candidates/catalyst-kit"

// n164Registries are the addresses the cutover's copy reads the artifacts of
// other registries at: each registry the contract's fixture gives a project
// (REGISTRY_PROXY_PROJECTS_JSON), and nvcr.io, the source of one image of the
// release.
func n164Registries(t *testing.T, root string) []string {
	t.Helper()
	var fixture struct {
		Variables map[string]string `yaml:"variables"`
	}
	raw := n164Read(t, root, "infra", "providers", "_contract", "fixtures", "single-region.tfvars.json")
	projects := map[string]string{}
	if err := yaml.Unmarshal([]byte(raw), &fixture); err != nil {
		t.Fatal(err)
	} else if err := yaml.Unmarshal([]byte(fixture.Variables["REGISTRY_PROXY_PROJECTS_JSON"]), &projects); err != nil || len(projects) < 5 {
		t.Fatalf("the fixture's REGISTRY_PROXY_PROJECTS_JSON names %d registries: %v", len(projects), err)
	}
	out := []string{"https://nvcr.io"}
	for name := range projects {
		out = append(out, "https://"+name)
	}
	return out
}

// n164CutoverDialers are the pods of namespace catalyst that dial the
// outside source each key of the cutover's values names (the reference text
// of the key in the pod's template in brackets): the release fetches the
// upstream (upstream.repoURL, release-region.sh); harbor-prewarm and the
// release (which runs the candidate's step 03 as its prewarm) copy from the
// origin registry with sovereign-ops closure-copy (closureCopy.originHost), a
// candidate beside its kit (closureCopy.candidateKit), and the artifacts of
// other registries from those registries (closureCopy.proxyProjectsJSON).
// The CronJob pack-push of the kit is no template of the cutover, but its pod
// runs in the same namespace and reads the provider pack from the same origin
// (ORIGIN_REGISTRY_HOST) until the cutover.
// The day-two reconciler is deleted (SOV-540): no row names it, so a rule of
// allow-catalyst for its label admits no edge and fails step 3. The test Job of egress-block-test is in no row:
// what it must find closed is a row of intended-denials.yaml.
var n164CutoverDialers = map[string][]string{
	"upstream.repoURL":              {"app.kubernetes.io/component=sovereign-release"},
	"closureCopy.originHost":        {"cutover.openova.io/step=harbor-prewarm", "app.kubernetes.io/component=sovereign-release", n164PackPush},
	"closureCopy.candidateKit":      {"cutover.openova.io/step=harbor-prewarm", "app.kubernetes.io/component=sovereign-release"},
	"closureCopy.proxyProjectsJSON": {"cutover.openova.io/step=harbor-prewarm", "app.kubernetes.io/component=sovereign-release"},
}

// n164PackPush is the pod label by which allow-catalyst selects pack-push.
const n164PackPush = "app.kubernetes.io/name=pack-push"

// n164Reference is the text by which a template of the cutover reads each
// key of n164CutoverDialers.
var n164Reference = map[string]string{
	"upstream.repoURL":              "upstream.repoURL",
	"closureCopy.originHost":        "bp-self-sovereign-cutover.closureCopyEnv",
	"closureCopy.candidateKit":      "closureCopy.candidateKit",
	"closureCopy.proxyProjectsJSON": "bp-self-sovereign-cutover.closureCopyEnv",
}

// n164Denied are the rows of intended-denials.yaml: per namespace and
// direction, the peer text of each row.
type n164Denial struct {
	Namespace string `yaml:"namespace"`
	Direction string `yaml:"direction"`
	Peer      string `yaml:"peer"`
}

// n164DeniedFor reports whether a row of ns, egress, names host for the pod
// with the step label step: a row that names a step names it for that step's
// pods only.
func n164DeniedFor(rows []n164Denial, ns, host, step string) bool {
	word := regexp.MustCompile(`(^|[\s,"(])` + regexp.QuoteMeta(host) + `($|[\s,")])`)
	for _, r := range rows {
		if r.Namespace != ns || r.Direction != "egress" || !word.MatchString(r.Peer) {
			continue
		}
		named := regexp.MustCompile(`step ([a-z-]+)`).FindStringSubmatch(r.Peer)
		if named == nil || named[1] == step {
			return true
		}
	}
	return false
}

// n164Hold runs the default-deny branch of step egress-block-test of the
// cutover chart under sh and returns the deny-egress object it writes.
func n164Hold(t *testing.T, root, helmBin string, allowCIDRs []string) n164Policy {
	t.Helper()
	out, err := exec.Command(helmBin, "template", "t", filepath.Join(root, "platform", "self-sovereign-cutover", "chart"), "--show-only", "templates/08-egress-block-test-job.yaml").CombinedOutput() //nolint:gosec // G204: the helm of the test, the chart of the tree
	if err != nil {
		t.Fatalf("helm template of step egress-block-test: %v\n%s", err, out)
	}
	var cm struct {
		Data struct {
			PodSpec string `yaml:"podSpec"`
		} `yaml:"data"`
	}
	if err := yaml.Unmarshal(out, &cm); err != nil {
		t.Fatal(err)
	}
	var pod struct {
		Containers []struct {
			Name string   `yaml:"name"`
			Args []string `yaml:"args"`
		} `yaml:"containers"`
	}
	if err := yaml.Unmarshal([]byte(cm.Data.PodSpec), &pod); err != nil {
		t.Fatal(err)
	}
	script := ""
	for _, c := range pod.Containers {
		if c.Name == "egress-block-test" && len(c.Args) > 0 {
			script = c.Args[0]
		}
	}
	lines := strings.Split(script, "\n")
	start, end := -1, -1
	for i, l := range lines {
		if start < 0 && strings.Contains(l, `echo "apiVersion: cilium.io/v2"`) {
			start = i
		}
		if start >= 0 && end < 0 && strings.Contains(l, "} >/work/egress-deny.yaml") {
			end = i
		}
	}
	if start < 2 || end < 0 || !strings.Contains(lines[start-2], `[ "${DEFAULT_DENY_EGRESS}" = "true" ]`) {
		t.Fatal("08-egress-block-test-job.yaml holds no default-deny branch that writes /work/egress-deny.yaml: the hold is not judged")
	}
	cmd := exec.Command("sh", "-c", strings.Join(lines[start:end], "\n")) //nolint:gosec // G204: a block of a chart of this repository
	cmd.Env = append(os.Environ(), "ALLOW_CIDRS="+strings.Join(allowCIDRs, " "), "FRONT_DOOR_HOSTS=", "SOVEREIGN_FQDN="+n164FQDN)
	doc, err := cmd.Output()
	if err != nil {
		t.Fatalf("the default-deny branch of step egress-block-test does not run: %v", err)
	}
	var p n164Policy
	if err := yaml.Unmarshal(doc, &p); err != nil || p.Spec == nil {
		t.Fatalf("the default-deny branch of step egress-block-test writes no policy: %v\n%s", err, doc)
	}
	return p
}

func TestNetworkPolicies_Ring3(t *testing.T) {
	root := repoRoot(t)
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}

	// 1. The slot's values and one allow object each.
	if got := n164HelmValue(t, root, "26-network-policies.yaml", "providerAPICIDRs"); got != "${PROVIDER_API_CIDRS_YAML:=[]}" {
		t.Errorf("slot 26 sets providerAPICIDRs to %v; it must read the kit key ${PROVIDER_API_CIDRS_YAML:=[]}", got)
	}
	if got, zones := n164HelmValue(t, root, "26-network-policies.yaml", "parentDomains"), n164HelmValue(t, root, "11-powerdns.yaml", "zones"); got != "${PARENT_DOMAINS_YAML:=[]}" || zones != "${PARENT_DOMAINS_YAML}" {
		t.Errorf("slot 26 sets parentDomains to %v and slot 11 its zones to %v; both must read the kit key PARENT_DOMAINS_YAML", got, zones)
	}
	for _, slot := range [][]string{{"26-network-policies.yaml", "releaseKit"}, {"06a-bp-self-sovereign-cutover.yaml", "closureCopy", "candidateKit"}} {
		if got := n164HelmValue(t, root, slot[0], slot[1:]...); got != "${CATALOG_URL:=}" {
			t.Errorf("%s sets %v to %v; the copy and the rules that let it out must both read CATALOG_URL", slot[0], slot[1:], got)
		}
	}
	if got := n164HelmValue(t, root, "26-network-policies.yaml", "cloudAPIDomain"); got != "${CLOUD_API_DOMAIN:=}" {
		t.Errorf("slot 26 sets cloudAPIDomain to %v: the buckets of registry.k8s.io lie under CLOUD_API_DOMAIN", got)
	}
	allow, enforced, failed := n164Render(t, root, helmBin, map[string]any{"releaseKit": n164Kit, "cloudAPIDomain": "cloud.example.test"})
	if failed != "" {
		t.Fatalf("helm template bp-network-policies with the ring enforced: %s", failed)
	}
	ring3 := map[string]bool{}
	for _, ns := range n164Ring3 {
		ring3[ns] = true
		if _, ok := allow[ns]; !ok {
			t.Errorf("namespace %s of ring 3 has no rendered allow-%s", ns, ns)
		}
	}

	// side judges one side of an edge: the egress of its source pod or the
	// ingress of its destination pod. It reports whether that side is under
	// default deny, and whether its allow object admits the edge; for a
	// session pod, which no allow object selects, whether its fence does.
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
		if !n164Selects(p, self.podLabels("local")) {
			return true, n164FenceAdmits(t, root, helmBin, self.podLabels("local"), ingress, other, cluster, e.port, n164Proto(e))
		}
		return true, n164Admits(p, self.podLabels("local"), ingress, other, cluster, e.port, n164Proto(e))
	}

	// 6 (read first, judged in 2 and 3). The edges the values and the code
	// name: the outside hosts the pods of the ring dial.
	var dynamic, dynamicNot []n164Edge
	var c n164CutoverValues
	if err := yaml.Unmarshal([]byte(n164Read(t, root, "platform", "self-sovereign-cutover", "chart", "values.yaml")), &c); err != nil {
		t.Fatal(err)
	}
	urls := map[string][]string{
		"upstream.repoURL":              {c.Upstream.RepoURL},
		"closureCopy.originHost":        {c.ClosureCopy.OriginScheme + "://" + c.ClosureCopy.OriginHost},
		"closureCopy.candidateKit":      {n164Kit},
		"closureCopy.proxyProjectsJSON": n164Registries(t, root),
	}
	if c.ClosureCopy.OriginHost == "" || c.ClosureCopy.OriginScheme == "" {
		urls["closureCopy.originHost"] = nil
	}
	deniedRaw := n164Read(t, root, "platform", "network-policies", "audit", "intended-denials.yaml")
	var denials []n164Denial
	if err := yaml.Unmarshal([]byte(deniedRaw), &denials); err != nil {
		t.Fatal(err)
	}
	// The labels each pod gets from its chart or its code, read from there.
	templates := filepath.Join(root, "platform", "self-sovereign-cutover", "chart", "templates")
	podFile := map[string]string{}
	files, err := filepath.Glob(filepath.Join(templates, "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("the cutover chart has no templates: %v", err)
	}
	stepRE := regexp.MustCompile(`(?m)^  stepName: ([a-z-]+)$`)
	compRE := regexp.MustCompile(`(?m)^kind: (CronJob|Deployment)$[\s\S]*?template:[\s\S]*?app\.kubernetes\.io/component: ([a-z-]+)`)
	for _, f := range files {
		text := n164Read(t, f)
		if m := stepRE.FindStringSubmatch(text); m != nil {
			podFile["cutover.openova.io/step="+m[1]] = text
		} else if m := compRE.FindStringSubmatch(text); m != nil {
			podFile["app.kubernetes.io/component="+m[2]] = text
		}
	}
	cutoverGo := n164Read(t, root, "products", "catalyst", "bootstrap", "api", "internal", "handler", "cutover.go")
	if strings.Count(cutoverGo, `"cutover.openova.io/step": step.stepName,`) < 2 {
		t.Error("createCutoverJob (handler/cutover.go) no longer gives the pods of a step the label cutover.openova.io/step=<step>, by which allow-catalyst selects them")
	}
	releaseGo := n164Read(t, root, "products", "catalyst", "bootstrap", "api", "internal", "lifecycle", "release_job.go")
	if !strings.Contains(releaseGo, `releaseComponent        = "sovereign-release"`) || !strings.Contains(releaseGo, `j.Spec.Template.Labels["app.kubernetes.io/component"] = releaseComponent`) {
		t.Error("the release Jobs (internal/lifecycle/release_job.go) no longer carry the pod label app.kubernetes.io/component=sovereign-release, by which allow-catalyst selects them")
	}
	podFile["app.kubernetes.io/component=sovereign-release"] = releaseGo
	packPush := n164Read(t, root, "clusters", "_template", "release-sync", "pack-push.yaml")
	if !regexp.MustCompile(`(?m)^      template:\n        metadata:\n          labels:\n            app\.kubernetes\.io/name: pack-push$`).MatchString(packPush) || !strings.Contains(packPush, "- name: ORIGIN_REGISTRY_HOST\n") {
		t.Error("the pod of the CronJob pack-push (release-sync/pack-push.yaml) no longer carries the label app.kubernetes.io/name=pack-push, by which allow-catalyst selects it, or reads no ORIGIN_REGISTRY_HOST")
	}
	podFile[n164PackPush] = packPush
	for key, pods := range n164CutoverDialers {
		if len(urls[key]) == 0 {
			t.Errorf("the cutover's values hold no %s: the outside sources it names are not checked", key)
		}
		for _, pod := range pods {
			text, ok := podFile[pod]
			if !ok {
				t.Errorf("no template of the cutover gives a pod the label %s", pod)
				continue
			}
			if pod != "app.kubernetes.io/component=sovereign-release" && pod != n164PackPush && !strings.Contains(text, n164Reference[key]) {
				t.Errorf("the pod %s reads no %s (%s): it is not a dialer of that source", pod, key, n164Reference[key])
			}
			for _, u := range urls[key] {
				if strings.TrimPrefix(u, "oci://") == "" {
					continue
				}
				host, _, port := n163Host(t, u)
				hosts := append([]string{host}, n164Also[host]...)
				for _, h := range hosts {
					if h == "docker.io" {
						continue
					}
					e := n164Edge{from: "catalyst/" + pod, to: "dns:" + h, port: port}
					if _, ok := side(e, false); ok || !n164DeniedFor(denials, "catalyst", h, "") {
						dynamic = append(dynamic, e)
					}
				}
			}
		}
	}
	// The pods that run kubectl against the follower region's API server.
	follower := 0
	for pod, text := range podFile {
		if strings.Contains(text, "/secondary-kubeconfigs") {
			follower++
			dynamic = append(dynamic, n164Edge{from: "catalyst/" + pod, to: "entity:remote-node", port: 6443})
		}
	}
	if follower != 6 {
		t.Errorf("%d pods of the cutover mount the follower's kubeconfigs; the steps harbor-prewarm, upstream-flip, ownership-pivot, parent-release and egress-block-test and the release do", follower)
	}
	// The front door the test Job samples, and the hosts of the hold, which
	// it must find closed.
	if len(c.EgressTest.FrontDoor.Hosts) == 0 {
		t.Error("the cutover's values hold no egressTest.frontDoor.hosts: the front-door samples of egress-block-test are not checked")
	}
	testJob := "catalyst/app.kubernetes.io/part-of=self-sovereign-cutover,app.kubernetes.io/component=cutover-job,cutover.openova.io/step=egress-block-test"
	for _, h := range c.EgressTest.FrontDoor.Hosts {
		dynamic = append(dynamic, n164Edge{from: testJob, to: "dns:" + h + "." + n164FQDN, port: 443})
	}
	var holdHosts []string
	for _, u := range c.EgressTest.CallHomeAssertion.Hosts {
		host, _, _ := n163Host(t, u)
		holdHosts = append(holdHosts, host)
	}
	holdHosts = append(holdHosts, c.EgressTest.BlockedDomains...)
	if len(c.EgressTest.CallHomeAssertion.Hosts) == 0 || len(c.EgressTest.BlockedDomains) == 0 {
		t.Error("the cutover's values hold no egressTest.callHomeAssertion.hosts or no egressTest.blockedDomains: the hosts of the hold are not checked")
	}
	// The outside hosts other pods of namespace catalyst are granted (the
	// release fetches github.com; harbor-prewarm, the release and pack-push
	// read ghcr.io, the first two also the registries of the artifacts of others):
	// the pods of egress-block-test must find
	// them closed too.
	grantedElsewhere := []string{"github.com", "ghcr.io", "pkg-containers.githubusercontent.com",
		"xpkg.upbound.io", "d3qrbvrml4iuq4.cloudfront.net", "nvcr.io", "layers.nvcr.io", "gcr.io", "storage.googleapis.com",
		"quay.io", "cdn.quay.io", "registry.k8s.io", "us-west1-docker.pkg.dev", "prod-registry-k8s-io-us-east-1.s3.dualstack.us-east-1.cloud.example.test",
		"public.ecr.aws", "d5l0dvt14r5h8.cloudfront.net"}
	grantedElsewhere = append(grantedElsewhere, n164Also["docker.io"]...)
	for _, h := range append(append([]string{}, holdHosts...), grantedElsewhere...) {
		dynamicNot = append(dynamicNot, n164Edge{from: testJob, to: "dns:" + h, port: 443})
		if !n164DeniedFor(denials, "catalyst", h, "egress-block-test") {
			t.Errorf("no row of intended-denials.yaml names %s for the pods of step egress-block-test", h)
		}
	}
	// The name servers of the parent, which the zone-bootstrap Job reads the
	// referral from.
	ns := regexp.MustCompile(`nsRaw = "([^"]+)"`).FindStringSubmatch(n164Read(t, root, "core", "pool-domain-manager", "cmd", "pdm", "main.go"))
	if ns == nil {
		t.Fatal("core/pool-domain-manager/cmd/pdm/main.go names no default name servers: the parent's name servers are not checked")
	}
	for _, h := range strings.Split(ns[1], ",") {
		dynamic = append(dynamic, n164Edge{from: "powerdns/catalyst.openova.io/component=zone-bootstrap", to: "dns:" + strings.TrimSpace(h), port: 53})
	}
	// The resolvers of the propagation panel.
	block := regexp.MustCompile(`(?s)var defaultResolvers = \[\]resolverSpec\{(.*?)\n\}`).FindStringSubmatch(n164Read(t, root, "products", "catalyst", "bootstrap", "api", "internal", "handler", "parent_domains.go"))
	if block == nil {
		t.Fatal("internal/handler/parent_domains.go holds no defaultResolvers: the resolvers of the propagation panel are not checked")
	}
	resolvers := regexp.MustCompile(`IP: "([0-9.]+)"`).FindAllStringSubmatch(block[1], -1)
	if len(resolvers) == 0 {
		t.Fatal("defaultResolvers names no address")
	}
	for _, m := range resolvers {
		dynamic = append(dynamic, n164Edge{from: "catalyst-system", to: "ip:" + m[1], port: 53, proto: "UDP"})
	}
	// The WHOIS servers of the domain service.
	whois := regexp.MustCompile(`"(whois\.[a-z0-9.-]+)"`).FindAllStringSubmatch(n164Read(t, root, "core", "services", "domain", "handlers", "whois.go"), -1)
	if len(whois) == 0 {
		t.Fatal("core/services/domain/handlers/whois.go names no WHOIS server: the servers the domain service dials are not checked")
	}
	for _, m := range whois {
		dynamic = append(dynamic, n164Edge{from: "org-services", to: "dns:" + m[1], port: 43})
	}
	// The console of an Organization under each parent domain.
	for _, p := range n164Parents {
		dynamic = append(dynamic, n164Edge{from: "org-services/app=org-provisioning", to: "dns:console.acme." + p, port: 443})
	}
	// The labels the pods rules select by are the labels their charts give.
	for _, l := range []struct{ file, text, what string }{
		{"platform/powerdns/chart/templates/dnsdist.yaml", "app.kubernetes.io/name: dnsdist", "the dnsdist pods"},
		{"platform/powerdns/chart/templates/_helpers.tpl", "\ncatalyst.openova.io/component: zone-bootstrap\n", "the pods of the zone-bootstrap Job"},
		{"platform/powerdns/chart/templates/zone-bootstrap-job.yaml", "      labels:\n        {{- include \"bp-powerdns.zoneJobPodLabels\" . | nindent 8 }}\n", "the pods of the zone-bootstrap Job (the helper of their labels)"},
		{"products/catalyst/chart/templates/org-services/provisioning.yaml", "        app: org-provisioning", "the pods of the provisioning service"},
		{"products/catalyst/chart/templates/org-services/organization.yaml", "        app: org-organizations", "the pods of the organizations service"},
		{"products/catalyst/chart/templates/org-services/gateway.yaml", "        app: org-gateway", "the pods of the Organization gateway"},
		{"products/catalyst/chart/templates/org-services/billing.yaml", "        app: org-billing", "the pods of the billing service"},
		{"platform/cilium/chart/templates/hubble-ui-oauth2-proxy-deployment.yaml", "        app.kubernetes.io/component: hubble-ui-oauth2-proxy", "the pods of the Hubble UI's sign-on proxy"},
		{"products/catalyst/chart/templates/api-deployment.yaml", "        app.kubernetes.io/name: catalyst-api", "the pods of catalyst-api"},
		{"platform/k8s-ws-proxy/chart/templates/_helpers.tpl", "app.kubernetes.io/instance: {{ .Release.Name }}", "the pods of the exec proxy"},
		{"clusters/_template/bootstrap-kit/51-bp-k8s-ws-proxy.yaml", "  releaseName: k8s-ws-proxy", "the pods of the exec proxy (the release name)"},
	} {
		if !strings.Contains(n164Read(t, root, l.file), l.text) {
			t.Errorf("%s no longer gives %s the label %q, by which an allow file of the ring selects them", l.file, l.what, strings.TrimSpace(l.text))
		}
	}

	// 2. Each edge on both of its sides that are under default deny.
	edges := append(append([]n164Edge{}, n164Edges...), dynamic...)
	// whose names what judges an end (side): its allow object, or the fence
	// of a session pod that the allow object does not select.
	whose := func(end string) string {
		p := n164Parse(t, end)
		if a, ok := allow[p.ns]; ok && !n164Selects(a, p.podLabels("local")) {
			return "the fence of the session pod of " + p.ns
		}
		return "allow-" + p.ns
	}
	judge := func(e n164Edge, egressOnly bool) {
		t.Helper()
		judged := 0
		if under, ok := side(e, false); under {
			judged++
			if !ok {
				t.Errorf("%s: the egress of %s does not admit it for the pod (an edge between the regions needs the cluster key)", e, whose(e.from))
			}
		}
		if under, ok := side(e, true); under && !egressOnly {
			judged++
			if !ok {
				t.Errorf("%s: the ingress of %s does not admit it for the pod (an edge between the regions needs the cluster key)", e, whose(e.to))
			}
		}
		if judged == 0 {
			t.Errorf("%s: neither end is under default deny; the edge judges nothing", e)
		}
	}
	for _, e := range edges {
		judge(e, false)
	}
	for _, e := range n164EgressOnly {
		judge(e, true)
	}
	for _, e := range append(append([]n164Edge{}, n164Unconfigured...), dynamicNot...) {
		judged := 0
		for _, ingress := range []bool{false, true} {
			end := n164Parse(t, e.from)
			if ingress {
				end = n164Parse(t, e.to)
			}
			if !ring3[end.ns] {
				continue
			}
			judged++
			if _, ok := side(e, ingress); ok {
				t.Errorf("%s: the allow object of %s admits it, and no line of the tree dials it from that pod (or the pod must find it closed)", e, end.ns)
			}
		}
		if judged == 0 {
			t.Errorf("%s: neither end is a namespace of ring 3; the edge judges nothing", e)
		}
	}

	// 3. Every rule of the ring is an edge.
	for _, ns := range n164Ring3 {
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
						for _, e := range append(append([]n164Edge{}, edges...), n164EgressOnly...) {
							self, other := n164Parse(t, e.from), n164Parse(t, e.to)
							if ingress {
								if slices.Contains(n164EgressOnly, e) {
									continue
								}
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

	// 4. The Organizations, over the whole render.
	var orgRules []string
	for ns, p := range allow {
		for _, s := range p.all() {
			for _, ingress := range []bool{false, true} {
				dir, rules := "egress", s.Egress
				if ingress {
					dir, rules = "ingress", s.Ingress
				}
				for _, r := range rules {
					sels := r.ToEndpoints
					if ingress {
						sels = r.FromEndpoints
					}
					for _, sel := range sels {
						tier := false
						for k := range sel.MatchLabels {
							tier = tier || n164Key(k) == n164Tier
						}
						for _, x := range sel.MatchExpressions {
							tier = tier || n164Key(x.Key) == n164Tier
						}
						if !tier {
							continue
						}
						// A pod of an Organization of the tier that carries the
						// pod labels the selector names; the rule names them.
						var only []string
						for k, v := range sel.MatchLabels {
							if n164Key(k) != n164Tier && n164Key(k) != n164NSLabel {
								only = append(only, k+"="+v)
							}
						}
						sort.Strings(only)
						orgPod := func(tier, cluster string) map[string]string {
							l := n164End{ns: "conformance", labels: map[string]string{n164Tier: tier}}.podLabels(cluster)
							for _, kv := range only {
								k, v, _ := strings.Cut(kv, "=")
								l[k] = v
							}
							return l
						}
						var tiers []string
						for _, tier := range []string{"org", "corporate"} {
							if n164Matches(sel, orgPod(tier, "local")) {
								tiers = append(tiers, tier)
							}
						}
						regions := "local"
						if n164Matches(sel, orgPod("org", "peer")) {
							regions = "both"
						}
						var ports []string
						for _, tp := range r.ToPorts {
							for _, pp := range tp.Ports {
								ports = append(ports, pp.Port+"/"+pp.Protocol)
							}
						}
						rule := fmt.Sprintf("%s %s %s %s %s", ns, dir, strings.Join(ports, ","), strings.Join(tiers, ","), regions)
						if len(only) > 0 {
							rule += " pods " + strings.Join(only, ",")
						}
						orgRules = append(orgRules, rule)
					}
				}
			}
		}
	}
	sort.Strings(orgRules)
	// The collector's rule on 4317 admits the traces of the agent runtimes of the
	// Organizations (AIP-280). Keycloak's egress rule on 8081 reaches the
	// authorization listener of the open-banking product (NET-171), its pods
	// alone. The continuum controller and the collector read the metrics of the
	// database instances of the Organizations on 9187 (ADR-0054, ADR-0083).
	if want := []string{"catalyst-system egress 9187/TCP org,corporate local pods cnpg.io/podRole=instance", "catalyst-system ingress 8080/TCP org,corporate both", "keycloak egress 8081/TCP org,corporate both pods fingate.openova.io/listener=authz", "keycloak ingress 8080/TCP org,corporate both", "opentelemetry egress 9187/TCP org,corporate local pods cnpg.io/podRole=instance", "opentelemetry ingress 4317/TCP org,corporate local", "seaweedfs ingress 8333/TCP org,corporate local"}; !slices.Equal(orgRules, want) {
		t.Errorf("the rules of the whole render that name the Organizations are %q; want %q (an ingress rule each, Keycloak's egress rule to the authorization listener and those of Continuum and of the collector to the database instances' metrics, of the tiers org and corporate; those of the ring of either region)", orgRules, want)
	}

	// 5. The cloud's API ranges: one rule, catalyst-system's, on 443 alone.
	_, rangeNet, _ := net.ParseCIDR(n164Ranges)
	var ranged []string
	for ns, p := range allow {
		for _, s := range p.all() {
			for _, ingress := range []bool{false, true} {
				dir, rules := "egress", s.Egress
				if ingress {
					dir, rules = "ingress", s.Ingress
				}
				for _, r := range rules {
					cidrs := append(append([]string{}, r.ToCIDR...), r.FromCIDR...)
					for _, x := range append(append([]n164CIDRSet{}, r.ToCIDRSet...), r.FromCIDRSet...) {
						cidrs = append(cidrs, x.CIDR)
					}
					for _, cidr := range cidrs {
						ip, n, err := net.ParseCIDR(cidr)
						if err != nil {
							ip = net.ParseIP(cidr)
						}
						if ip == nil || (!rangeNet.Contains(ip) && (n == nil || !n.Contains(rangeNet.IP))) {
							continue
						}
						var ports []string
						for _, tp := range r.ToPorts {
							for _, pp := range tp.Ports {
								ports = append(ports, fmt.Sprintf("%s-%d/%s", pp.Port, pp.EndPort, pp.Protocol))
							}
						}
						ranged = append(ranged, fmt.Sprintf("%s %s %s %s", ns, dir, cidr, strings.Join(ports, ",")))
					}
				}
			}
		}
	}
	if want := []string{"catalyst-system egress " + n164Ranges + " 443-0/TCP"}; !slices.Equal(ranged, want) {
		t.Errorf("the rules of the whole render that name the cloud's API range %s are %q; want %q", n164Ranges, ranged, want)
	}
	none, _, failed := n164Render(t, root, helmBin, map[string]any{"providerAPICIDRs": []any{}})
	if failed != "" {
		t.Fatalf("helm template with an empty providerAPICIDRs: %s", failed)
	}
	if n164Admits(none["catalyst-system"], n164Parse(t, "catalyst-system").podLabels("local"), false, n164End{ip: net.ParseIP(n164RangeIP)}, "local", 443, "TCP") {
		t.Error("allow-catalyst-system admits the cloud's API range while the slot's providerAPICIDRs is empty")
	}
	if _, _, out := n164Render(t, root, helmBin, map[string]any{"providerAPICIDRs": []any{"0.0.0.0/0"}}); !strings.Contains(out, "names the range 0.0.0.0/0, wider than /8") {
		t.Errorf("providerAPICIDRs [0.0.0.0/0] does not stop the render on the range:\n%s", out)
	}

	// 7. The hold: the deny-egress object and allow-catalyst together admit no
	// host of the hold to the test Job's pod.
	var allowCIDRs []string
	raw, _ := n164HelmValue(t, root, "06a-bp-self-sovereign-cutover.yaml", "egressTest", "allowIntraClusterCIDRs").([]any)
	for _, x := range raw {
		allowCIDRs = append(allowCIDRs, strings.ReplaceAll(fmt.Sprint(x), "${CILIUM_NATIVE_ROUTING_CIDR}", "10.40.0.0/13"))
	}
	if len(allowCIDRs) == 0 {
		t.Fatal("slot 06a gives the hold no allowIntraClusterCIDRs")
	}
	hold := n164Hold(t, root, helmBin, allowCIDRs)
	subject := n164Parse(t, testJob).podLabels("local")
	for _, p := range []n164Policy{hold, allow["catalyst"]} {
		for _, s := range p.all() {
			if !n164Matches(s.EndpointSelector, subject) {
				continue
			}
			for _, r := range s.Egress {
				for _, h := range holdHosts {
					if n164PortOK(r, 443, "TCP") && n164PeerOK(r, false, n164End{dns: h}, "local") {
						t.Errorf("%s admits %s on 443 to the pods of step egress-block-test, which must find it closed during the hold", p.Metadata.Name, h)
					}
				}
				for _, e := range r.ToEntities {
					if slices.Contains(n164World, e) {
						t.Errorf("%s names the entity %s for the pods of step egress-block-test", p.Metadata.Name, e)
					}
				}
				for _, cidr := range append(append([]string{}, r.ToCIDR...), func() []string {
					var out []string
					for _, x := range r.ToCIDRSet {
						out = append(out, x.CIDR)
					}
					return out
				}()...) {
					ip, n, err := net.ParseCIDR(cidr)
					if err != nil {
						t.Errorf("%s names the range %q, which is no range", p.Metadata.Name, cidr)
						continue
					}
					if !ip.IsPrivate() && n.String() != n164Ranges {
						t.Errorf("%s names the range %s for the pods of step egress-block-test, which is neither private nor the cloud's API", p.Metadata.Name, cidr)
					}
				}
			}
		}
	}

	// 8. The dial table.
	tableRaw := n164Read(t, root, "tests", "acceptance", "sovereign", "policy-dials.yaml")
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
				Namespace string            `yaml:"namespace"`
				Labels    map[string]string `yaml:"labels"`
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
	podPortOf := map[string]int{"keycloak/keycloak/80": 8080, "harbor/harbor-core/80": 8080, "flux-system/webhook-receiver/80": 9292}
	rows, canFail, named := map[string]map[string]bool{}, map[string]bool{}, map[string]string{}
	for _, d := range table.Dials {
		named[d.Name] = fmt.Sprintf("%s %s/%s:%d %s", d.From.Namespace, d.To.Namespace, d.To.Service, d.To.Port, d.Expect)
		for _, ns := range []string{d.From.Namespace, d.To.Namespace} {
			if rows[ns] == nil {
				rows[ns] = map[string]bool{}
			}
			rows[ns][d.Expect] = true
		}
		peer, open := n163OpenTargets[d.To.Namespace+"/"+d.To.Service]
		from := n164End{ns: d.From.Namespace, labels: d.From.Labels}
		if d.From.Namespace == "conformance" {
			from = n164Parse(t, "org")
		}
		port := d.To.Port
		to := n164Parse(t, d.To.Namespace)
		if pod, ok := n164ServicePods[d.To.Namespace+"/"+d.To.Service]; ok {
			to = n164Parse(t, pod)
		}
		if open {
			to = n164Parse(t, peer)
		} else if p, ok := podPortOf[fmt.Sprintf("%s/%s/%d", d.To.Namespace, d.To.Service, d.To.Port)]; ok {
			port = p
		}
		e := n164Edge{from: d.From.Namespace, to: d.To.Namespace, port: port}
		if d.Expect == "deny" {
			if d.From.Namespace == "default" && n164DefaultDecided[d.To.Namespace] {
				canFail[d.To.Namespace] = true
			}
			if open && ring3[d.From.Namespace] {
				canFail[d.From.Namespace] = true
				if n164Admits(allow[d.From.Namespace], from.podLabels("local"), false, to, "local", port, "TCP") {
					t.Errorf("the dial table row %s expects deny, and the egress of allow-%s admits %s on %d", d.Name, d.From.Namespace, peer, port)
				}
			}
			continue
		}
		if !ring3[d.From.Namespace] && !ring3[d.To.Namespace] {
			continue
		}
		if p, ok := allow[from.ns]; ok && enforced[from.ns] {
			if n164Selects(p, from.podLabels("local")) && !n164Admits(p, from.podLabels("local"), false, to, "local", port, "TCP") {
				t.Errorf("the dial table row %s expects allow, and the egress of allow-%s does not admit %s", d.Name, from.ns, e)
			} else if !n164Selects(p, from.podLabels("local")) && !n164FenceAdmits(t, root, helmBin, from.podLabels("local"), false, to, "local", port, "TCP") {
				t.Errorf("the dial table row %s expects allow, and the fence of the session pod of %s does not admit %s", d.Name, from.ns, e)
			}
		}
		if p, ok := allow[to.ns]; ok && enforced[to.ns] && to.pod() {
			if n164Selects(p, to.podLabels("local")) && !n164Admits(p, to.podLabels("local"), true, from, "local", port, "TCP") {
				t.Errorf("the dial table row %s expects allow, and the ingress of allow-%s does not admit %s", d.Name, to.ns, e)
			} else if !n164Selects(p, to.podLabels("local")) && !n164FenceAdmits(t, root, helmBin, to.podLabels("local"), true, from, "local", port, "TCP") {
				t.Errorf("the dial table row %s expects allow, and the fence of the session pod of %s does not admit %s", d.Name, to.ns, e)
			}
		}
	}
	for _, ns := range n164Ring3 {
		if !rows[ns]["allow"] || !rows[ns]["deny"] {
			t.Errorf("the dial table has no allow row or no deny row for namespace %s of ring 3 (allow %v, deny %v)", ns, rows[ns]["allow"], rows[ns]["deny"])
		}
		if !canFail[ns] {
			t.Errorf("the dial table has no deny row that only allow-%s can drop: its deny rows pass whatever its allow object says", ns)
		}
	}
	// The named flows of the ring, among them the four the services of the
	// Organizations and of catalyst-system ask for: the bus, the Organization
	// gateway, the sign-on backchannel and the DNS API; and the API server of
	// the four namespaces whose rule for it no other row dials.
	for name, want := range map[string]string{
		"keycloak-to-secrets-store":    "keycloak openbao/openbao:8202 allow",
		"sign-on-to-catalyst-api":      "keycloak catalyst-system/catalyst-api:8080 allow",
		"gate-to-sign-on":              "oidc-gate keycloak/keycloak:80 allow",
		"sso-bridge-to-sign-on":        "sso-bridge keycloak/keycloak:80 allow",
		"cnpg-pair-to-api":             "cnpg default/kubernetes:443 allow",
		"shared-data-to-secrets-store": "shared-data openbao/openbao:8202 allow",
		"shared-data-to-api":           "shared-data default/kubernetes:443 allow",
		"dns-sync-to-dns-api":          "external-dns powerdns/powerdns:8081 allow",
		"dns-zone-jobs-to-api":         "powerdns default/kubernetes:443 allow",
		"catalyst-api-to-dns-api":      "catalyst-system powerdns/powerdns:8081 allow",
		"catalyst-system-to-api":       "catalyst-system default/kubernetes:443 allow",
		"cutover-to-git":               "catalyst gitea/gitea-http:3000 allow",
		"catalyst-api-to-org-gateway":  "catalyst-system org-services/gateway:8080 allow",
		"org-services-to-bus":          "org-services nats-system/nats-jetstream:4222 allow",
		"org-services-to-api":          "org-services default/kubernetes:443 allow",
		"provisioning-to-catalyst-api": "org-services catalyst-system/catalyst-api:8080 allow",
		"org-gateway-to-catalyst-api":  "org-services catalyst-system/catalyst-api:8080 allow",
		"org-services-to-catalyst-api": "org-services catalyst-system/catalyst-api:8080 deny",
		"reflector-to-api":             "reflector default/kubernetes:443 allow",
		"default-to-dns-api":           "default powerdns/powerdns:8081 deny",
		"default-to-org-gateway":       "default org-services/gateway:8080 deny",
	} {
		if named[name] != want {
			t.Errorf("the dial table row %s is %q; want %q", name, named[name], want)
		}
	}
}

// n164Atoms splits a rule into rules of one peer and one port each.
func n164Atoms(r n164Rule, ingress bool) []n164Rule {
	var peers []n164Rule
	sels, ents, cidrs := r.ToEndpoints, r.ToEntities, r.ToCIDR
	sets := r.ToCIDRSet
	if ingress {
		sels, ents, cidrs, sets = r.FromEndpoints, r.FromEntities, r.FromCIDR, r.FromCIDRSet
	}
	for _, s := range sets {
		cidrs = append(cidrs, s.CIDR)
	}
	for _, s := range sels {
		if ingress {
			peers = append(peers, n164Rule{FromEndpoints: []n164Sel{s}})
		} else {
			peers = append(peers, n164Rule{ToEndpoints: []n164Sel{s}})
		}
	}
	for _, e := range ents {
		if ingress {
			peers = append(peers, n164Rule{FromEntities: []string{e}})
		} else {
			peers = append(peers, n164Rule{ToEntities: []string{e}})
		}
	}
	for _, c := range cidrs {
		if ingress {
			peers = append(peers, n164Rule{FromCIDR: []string{c}})
		} else {
			peers = append(peers, n164Rule{ToCIDR: []string{c}})
		}
	}
	if !ingress {
		for _, f := range r.ToFQDNs {
			peers = append(peers, n164Rule{ToFQDNs: []n164Name{f}})
		}
	}
	var out []n164Rule
	for _, p := range peers {
		for _, tp := range r.ToPorts {
			for _, pp := range tp.Ports {
				a := p
				a.ToPorts = []struct {
					Ports []n164Port `yaml:"ports"`
				}{{Ports: []n164Port{pp}}}
				out = append(out, a)
			}
		}
	}
	return out
}

func n164AtomString(r n164Rule) string {
	b, _ := yaml.Marshal(r)
	return strings.Join(strings.Fields(string(b)), " ")
}

// SEC-330: the TLS of OpenBao's listener changes the address the two internal
// PKI issuers dial and the CA they check, never which issuer the mesh
// authority sovereign-mesh-ca is. An earlier head made slot 08 depend on
// bp-cert-manager-issuers; local-kit.py then put slot 02a in the local pack,
// whose mesh test (case A) makes sovereign-mesh-ca of type ca, and
// cert-manager refused it ("may not specify more than one issuer type"). This
// test holds: the local pack's kit installs no bp-cert-manager-issuers, no
// release depends on it, no object is a ClusterIssuer sovereign-mesh-ca; in
// each cloud kit the tree's chart, rendered with slot 02a's values at every
// listener stage, makes both issuers of type vault: main's spec where the
// stage serves the plain address, plus only the https address and its CA
// bundle where it does not. A kit is read as kustomize lists it, after Flux's
// substitution; a patch that names these issuers or the stage fails the test.
const (
	meshIssuersChart = "bp-cert-manager-issuers"
	meshAuthority    = "sovereign-mesh-ca"
	meshStageKey     = "OPENBAO_LISTENER_STAGE"
)

var meshIssuerPaths = map[string]string{
	"openbao-internal": "pki/sign/internal-server",
	meshAuthority:      "pki/sign/mesh",
}

var meshCloudKits = []string{
	"clusters/_template/bootstrap-kit",
	"clusters/_template/providers/huawei/kit-profiles/cce-standard-vpc",
}

func TestKitMeshAuthorityIssuerKeepsItsTypeAtEveryListenerStage(t *testing.T) {
	repo := os.DirFS(repoRoot(t))

	t.Run("local pack", func(t *testing.T) {
		docs := meshKitDocs(t, repo, "clusters/_template/providers/local/kit", nil)
		openbao := false
		for _, d := range docs {
			kind, name := kiString(d, "kind"), kiString(d, "metadata", "name")
			if kind == "ClusterIssuer" && name == meshAuthority {
				t.Errorf("the local pack's kit holds a ClusterIssuer %s: the mesh test makes that object itself", meshAuthority)
			}
			if kind != "HelmRelease" {
				continue
			}
			if name == "bp-openbao" {
				openbao = true
			}
			if name == meshIssuersChart || kiString(d, "spec", "chart", "spec", "chart") == meshIssuersChart {
				t.Errorf("the local pack's kit installs %s (HelmRelease %s): its %s is of type vault and the mesh test's, of type ca, is refused", meshIssuersChart, name, meshAuthority)
			}
			deps, _ := kiAt(d, "spec.dependsOn").([]any)
			for _, dep := range deps {
				if kiString(dep, "name") == meshIssuersChart {
					t.Errorf("HelmRelease %s of the local pack's kit depends on %s: the local pack's generator puts every release a kit release depends on into the pack", name, meshIssuersChart)
				}
			}
		}
		if !openbao {
			t.Fatalf("the local pack's kit holds no HelmRelease bp-openbao: the test read the wrong kit (%d objects)", len(docs))
		}
	})

	stages := []struct {
		name  string
		vars  map[string]string
		https bool
	}{
		{"unset, the kit default", nil, false},
		{"both-clients-plain", map[string]string{meshStageKey: "both-clients-plain"}, false},
		{"both-clients-tls", map[string]string{meshStageKey: "both-clients-tls"}, true},
		{"tls", map[string]string{meshStageKey: "tls"}, true},
	}
	chart := meshIssuersChartCopy(t, repo)
	for _, kit := range meshCloudKits {
		for _, st := range stages {
			t.Run(kit+"/"+st.name, func(t *testing.T) {
				values := meshIssuersValues(t, meshKitDocs(t, repo, kit, st.vars))
				got := meshRenderIssuers(t, chart, values)
				for name, pki := range meshIssuerPaths {
					want := meshExpectedSpec(pki, st.https)
					d, ok := got[name]
					if !ok {
						t.Fatalf("%s renders no ClusterIssuer %s", meshIssuersChart, name)
					}
					if !reflect.DeepEqual(d["spec"], want) {
						gotYAML, _ := yaml.Marshal(d["spec"])
						wantYAML, _ := yaml.Marshal(want)
						t.Errorf("ClusterIssuer %s at stage %q:\ngot spec:\n%s\nwant spec:\n%s", name, st.name, gotYAML, wantYAML)
					}
					if l := kiAt(d, "metadata.labels"); !reflect.DeepEqual(l, map[string]any{"catalyst.openova.io/component": "cert-manager", "catalyst.openova.io/issuer-class": "openbao-pki"}) {
						t.Errorf("ClusterIssuer %s at stage %q: labels %v, want component cert-manager and issuer-class openbao-pki only", name, st.name, l)
					}
				}
			})
		}
	}
}

// meshExpectedSpec is main's spec of the issuer of the PKI path pki; on the
// https listener the address is the TLS port and the issuer checks the
// listener's CA.
func meshExpectedSpec(pki string, https bool) map[string]any {
	vault := map[string]any{"server": "http://openbao.openbao.svc.cluster.local:8200", "path": pki, "auth": map[string]any{
		"kubernetes": map[string]any{"mountPath": "/v1/auth/kubernetes", "role": "cert-manager-pki",
			"serviceAccountRef": map[string]any{"name": "cert-manager", "audiences": []any{"openbao"}}}}}
	if https {
		vault["server"] = "https://openbao.openbao.svc.cluster.local:8202"
		vault["caBundleSecretRef"] = map[string]any{"name": "openbao-listener-ca", "key": "ca.crt"}
	}
	return map[string]any{"vault": vault}
}

// meshKitDocs reads the objects of the kustomization at dir of the repository:
// each resource, a file or a folder with its own kustomization.yaml, after
// Flux's post-build substitution with vars.
func meshKitDocs(t *testing.T, repo fs.FS, dir string, vars map[string]string) []map[string]any {
	t.Helper()
	raw, err := fs.ReadFile(repo, path.Join(dir, "kustomization.yaml"))
	if err != nil {
		t.Fatalf("read the kit: %v", err)
	}
	var k struct {
		Resources             []string `yaml:"resources"`
		Components            []string `yaml:"components"`
		Patches               []any    `yaml:"patches"`
		PatchesStrategicMerge []any    `yaml:"patchesStrategicMerge"`
	}
	if uerr := yaml.Unmarshal(raw, &k); uerr != nil {
		t.Fatalf("parse %s/kustomization.yaml: %v", dir, uerr)
	}
	for _, p := range append(k.Patches, k.PatchesStrategicMerge...) {
		text, _ := yaml.Marshal(p)
		if file := kiString(p, "path"); file != "" {
			body, rerr := fs.ReadFile(repo, path.Join(dir, file))
			if rerr != nil {
				t.Fatalf("read the patch %s of %s: %v", file, dir, rerr)
			}
			text = append(text, body...)
		}
		for _, word := range []string{"cert-manager-issuers", meshAuthority, "openbaoListenerStage", meshStageKey} {
			if strings.Contains(string(text), word) {
				t.Fatalf("a patch of %s names %s: this test reads resources only and must learn to apply it", dir, word)
			}
		}
	}
	var docs []map[string]any
	for _, r := range append(k.Resources, k.Components...) {
		p := path.Join(dir, r)
		info, serr := fs.Stat(repo, p)
		if serr != nil {
			t.Fatalf("resource %s of %s: %v", r, dir, serr)
		}
		if info.IsDir() {
			docs = append(docs, meshKitDocs(t, repo, p, vars)...)
			continue
		}
		body, rerr := fs.ReadFile(repo, p)
		if rerr != nil {
			t.Fatalf("read %s: %v", p, rerr)
		}
		docs = append(docs, kiDocs(kiSubstitute(string(body), vars))...)
	}
	return docs
}

// meshIssuersValues is spec.values of the kit's one HelmRelease of
// bp-cert-manager-issuers.
func meshIssuersValues(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, d := range docs {
		if kiString(d, "kind") == "HelmRelease" && kiString(d, "spec", "chart", "spec", "chart") == meshIssuersChart {
			found = append(found, d)
		}
	}
	if len(found) != 1 {
		t.Fatalf("the kit holds %d HelmReleases of %s, want 1", len(found), meshIssuersChart)
	}
	values, _ := kiAt(found[0], "spec.values").(map[string]any)
	if values == nil {
		t.Fatalf("HelmRelease %s has no spec.values: the kit sets the listener stage there", kiString(found[0], "metadata", "name"))
	}
	return values
}

// meshIssuersChartCopy copies the tree's bp-cert-manager-issuers to a folder
// helm renders offline: a Chart.yaml of its name without the library
// dependency (the two templates read no .Chart field), values.yaml and the
// two templates of the internal PKI issuers.
func meshIssuersChartCopy(t *testing.T, repo fs.FS) string {
	t.Helper()
	const src = "platform/cert-manager-issuers/chart"
	dir := t.TempDir()
	files := map[string][]byte{"Chart.yaml": []byte("apiVersion: v2\nname: " + meshIssuersChart + "\nversion: 0.0.0\n")}
	for _, name := range []string{"values.yaml", "templates/_openbao-listener.tpl", "templates/clusterissuer-openbao-internal.yaml"} {
		raw, rerr := fs.ReadFile(repo, path.Join(src, name))
		if rerr != nil {
			t.Fatalf("read %s: %v", name, rerr)
		}
		files[name] = raw
	}
	if merr := os.MkdirAll(filepath.Join(dir, "templates"), 0o700); merr != nil {
		t.Fatalf("mkdir: %v", merr)
	}
	for name, raw := range files {
		if werr := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), raw, 0o600); werr != nil {
			t.Fatalf("write %s: %v", name, werr)
		}
	}
	return dir
}

// meshRenderIssuers renders the chart copy with the release's values and
// returns its ClusterIssuers by name.
func meshRenderIssuers(t *testing.T, chart string, values map[string]any) map[string]map[string]any {
	t.Helper()
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	bin, err := exec.LookPath(helmBin)
	if err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	raw, err := yaml.Marshal(values)
	if err != nil {
		t.Fatalf("marshal the values: %v", err)
	}
	file := filepath.Join(t.TempDir(), "values.yaml")
	if werr := os.WriteFile(file, raw, 0o600); werr != nil {
		t.Fatalf("write the values: %v", werr)
	}
	var stdout, stderr bytes.Buffer
	cmd := &exec.Cmd{
		Path:   bin,
		Args:   []string{"helm", "template", meshIssuersChart, chart, "--namespace", "cert-manager", "-f", file},
		Stdout: &stdout,
		Stderr: &stderr,
	}
	if rerr := cmd.Run(); rerr != nil {
		t.Fatalf("helm template %s: %v\n%s", meshIssuersChart, rerr, stderr.String())
	}
	issuers := map[string]map[string]any{}
	for _, d := range kiDocs(stdout.String()) {
		if kiString(d, "kind") != "ClusterIssuer" {
			continue
		}
		name := kiString(d, "metadata", "name")
		if _, dup := issuers[name]; dup {
			t.Fatalf("%s renders the ClusterIssuer %s twice", meshIssuersChart, name)
		}
		issuers[name] = d
	}
	return issuers
}

{{/*
The allow files of bp-network-policies. This file renders nothing.

A namespace under default deny (chart value enforcedNamespaces, object
baseline-default-deny) receives only what its allow object lets in, and sends
only DNS to the cluster resolver and what its allow object lets out. The
allow object of namespace <namespace> is written in this folder, in the file
<namespace>.yaml, and in no other place; the one exception is the namespaces
of the cloud's own disk driver, which a provider pack names (chart value
cloudDrivers): cloud-drivers.yaml renders theirs from one rule set, so that
no shared file names a cloud.

THE RULE TEMPLATE. A whole file, for a namespace named gitea (the ports and
peers are an illustration of the form, not the rules of that namespace):

  {{- define "allow.gitea.rules" }}
  ingress:
    - fromEntities: [ingress]
      toPorts: [{ports: [{port: "3000", protocol: TCP}]}]
    - fromEndpoints: [{matchLabels: {io.kubernetes.pod.namespace: flux-system}}]
      toPorts: [{ports: [{port: "3000", protocol: TCP}]}]
  egress:
    - toEndpoints: [{matchLabels: {io.kubernetes.pod.namespace: shared-data}}]
      toPorts: [{ports: [{port: "5432", protocol: TCP}]}]
    - toFQDNs: [{matchName: "git.upstream.example"}]
      toPorts: [{ports: [{port: "443", protocol: TCP}]}]
  {{- end }}
  {{- include "network-policies.allow" . }}

The template is named allow.<namespace>.rules and the file <namespace>.yaml.
The helper network-policies.allow (_helpers.tpl) renders the object
allow-<namespace> from them, and only while the namespace is in
enforcedNamespaces. It adds the selector, the pods of the namespace that are
not session pods (label access.openova.io/session), and same-namespace
traffic in both directions; the file writes neither.

The rules of an allow file:
  1. One object per namespace, one file per object.
  2. Every rule names a peer and at least one port, and no other key. A peer
     is a namespace, by the label io.kubernetes.pod.namespace in each endpoint
     selector; the namespaces of the Organizations, whose names are not fixed,
     by their namespace label openova.io/tier (the key
     io.cilium.k8s.namespace.labels.openova.io/tier, operator In); the session
     pods of the access plane, by the one label access.openova.io/session "true"
     alone, without a namespace, because that label is fenced by admission and
     its holders are as narrow as a namespace; one of the
     entities ingress, kube-apiserver, host and remote-node (and, in the
     ingress of a pods entry, world and cluster: rule 6); a range; or, for
     egress, a DNS name. A peer that may run in the other region also names
     the key io.cilium.k8s.policy.cluster with Exists, without which Cilium
     matches only the local cluster. A chart value that names a service
     outside the cluster by its URL becomes a rule by the helper
     network-policies.urlEgress (_helpers.tpl).
  3. A webhook or conversion server admits kube-apiserver and remote-node on
     its webhook port.
  4. Internet egress is a toFQDNs rule or a toCIDR list taken from the cloud
     profile. Forbidden: every other entity (world, world-ipv4, world-ipv6,
     all, cluster among them), a range wider than /8 (IPv4) or /16 (IPv6), a
     DNS wildcard other than one leading *. or **. before a name that holds
     a dot, the port 0 in any spelling (a port is a number from 1 to 65535
     in decimal without a leading zero), and the range from the port 1 to
     the endPort 65535. The helper stops the render on each of them.
  5. The rules come from the flows the namespace really has, measured, not
     from what its chart might do. Each rule has a line of a chart or of the
     code that opens its connection (for an ingress rule, the listener and
     its caller); a flow without one gets no rule, and the change that adds
     the flow adds its rule. The steps of the self-sovereign cutover
     (platform/self-sovereign-cutover) re-point the registry, the Git source
     and the mirrors after the install, so a flow that only exists after a
     step is in no chart default: it is admitted both before the step and
     after it, the local endpoint by its namespace, or through the gateway by
     its DNS name and the entities ingress, host and remote-node on 443.
  6. A rule that only some pods of the namespace need goes into the list
     `pods` of the rules, in an entry that selects those pods by the labels
     their chart (or the component that creates them) gives them:
     matchLabels, or matchExpressions terms with the operator In. The helper
     renders the entry as one rule of `specs` of the same object, for the
     pods of the namespace that are not session pods and carry those labels.
     Cilium admits for a pod the union of every rule that selects it, so a
     rule for an outside host selects the pods that dial it, never the whole
     namespace when another pod of it must find that host closed (the
     hand-over proof's test Job of namespace catalyst must find the
     mothership closed while other Jobs of the namespace fetch from it). The
     ingress of a pods entry may name the entity world, the internet as the
     caller of a public listener (the name servers on port 53), and the
     entity cluster, every pod and node of the cluster as the caller of the
     cluster resolver (CoreDNS of kube-system on port 53); no other rule
     names them.

THE STANDING RULE. A change that adds a kit namespace, or that adds a flow to
a namespace in enforcedNamespaces (a step of the cutover that moves one
included), carries in its own pull request:
  - the allow file of that namespace, new or changed, by the rule template;
  - for a new namespace, its entry in enforcedNamespaces;
  - one row with expect allow (a flow its workload needs) and one row with
    expect deny (a dial from the namespace default to its main port) in the
    dial table tests/acceptance/sovereign/policy-dials.yaml, which check
    NET-G06 (tests/acceptance/sovereign/internal/suite/check_policy_dials.go)
    dials in every region.
The chart test tests/render.sh renders every file of this folder: it must
render nothing while its namespace is not enforced and exactly one object,
allow-<namespace>, while it is.
*/}}

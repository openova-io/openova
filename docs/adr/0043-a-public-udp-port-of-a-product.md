# ADR-0043 — A product's public UDP port

Status: Accepted
Date: 2026-12-23

Written for the architect's decision of 23 December 2026. It answers how a product of the catalog that speaks UDP to the internet, for example a relay or a tunnel, gets a public port: who declares it, who admits it, and where its pod runs. It decides the shape; nothing is built until a product asks.

## Context

- ADR-0026 decision 6 sets the only form of a new public port: a host port behind the region's balancer, no Service of type LoadBalancer and no NodePort.
- The platform has one public UDP port today, the name service on port 53: `platform/powerdns/chart/templates/dnsdist.yaml` binds the host port, and the balancer of each provider module forwards to it.
- On Huawei the listener, the pool and the health monitor for that port are written one by one in `infra/providers/huawei/main.tf`; the pool goes round without holding a caller to one member. On AWS `infra/providers/aws/main.tf` keeps a map of ports behind one network balancer per region, whose only target is the control-plane machine.
- The type UDPRoute is installed with the Gateway API and nothing uses it. That the gateway serves it is not proven.
- An Organization's namespace enforces the Pod Security level `baseline`, which refuses a host port. So a product's pod cannot take one there.

Network pattern: a layer-4 balancer in front of a host port; least privilege per namespace; one register as the only admission of a port.

## Decision

| # | Decision |
|---|---|
| U1 | **The Blueprint declares.** Under `endpoints` it states a name, the protocol UDP, the port, and whether the pod needs the caller's own address. The chart declares only the pod's normal port. |
| U2 | **The sovereign-admin admits.** One list per Sovereign, `extraPublicUdpPorts`, holds each admitted port with the product that uses it. An empty list is the default and changes nothing. Two products cannot hold one port. |
| U3 | **One edge namespace.** The pod that binds the host port runs in one edge namespace with a wider Pod Security level, and a Kyverno rule there admits only the listed host ports. It refuses the host network, host paths and privileged containers. The Organization's namespace stays at `baseline`. |
| U4 | **One replica on a targeted node.** The pod runs once, on a node that the balancer targets. A session of a UDP protocol lives in one pod. |
| U5 | **Huawei.** For each listed port one listener, one pool, one health monitor and one rule, with the edge nodes as members; the pool holds a caller to one member by the source address. |
| U6 | **AWS.** For each listed port one more entry of the port map. A target group for a worker edge node comes first, because the only target today is the control-plane machine. The health check needs a TCP port on the pod. |
| U7 | **Names.** An object on AWS carries a generic name, never a product's name. |
| U8 | **When it is built.** When a product asks for its first port. NET-333 and CLD-223 are in the plan for that moment; a third package, named under "Consequences", is written then. |

## Alternatives rejected

**U1.** The chart sets the host port itself: any product could take a public port by a value, and two could take the same one.

**U3.** (a) A wider Pod Security level in the Organization's namespace: every workload of that Organization gets it for the sake of one port. (b) A Service of type LoadBalancer or a NodePort: refused by ADR-0026 decision 6. (c) UDPRoute on the shared gateway: not proven, and the caller's own address, which a relay needs, is not shown to survive it. It may replace the host port later by a new record with a measurement.

**U4.** Several replicas behind the balancer: neither balancer is shown to hold a UDP caller to one pod.

## Consequences

- A product with a public UDP port can be planned and its Blueprint written before the port exists; it is not reachable by UDP until NET-333, CLD-223 and a third package are done.
- Two things are open, and neither NET-333 nor CLD-223 brings them: how the pod of a product that is installed in an Organization's namespace comes to run in the edge namespace, and how the one list of U2 (`extraPublicUdpPorts`, NET-333) reaches the balancer's input (`extra_public_udp_ports`, CLD-223). The third package decides and builds both. It is written when a product asks for a port.
- One replica means that a restart of the pod or the loss of its node ends the sessions; the protocol has to connect again.
- Three things are not proven and are measured by CLD-223 before a product relies on them: that Huawei's balancer keeps the caller's address over UDP, that its pool holds a UDP caller to one member, and that the port map on AWS serves UDP on a worker node.

## Shipped via

- NET-332: `docs/SECURITY.md` states the rule of U2 and U3 where the public ports are described.
- NET-333: the edge namespace, its admission rule and the field of the Blueprint.
- CLD-223: the ports on both balancers.
- Not in the plan yet: the third package that "Consequences" names.

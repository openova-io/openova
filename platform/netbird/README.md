# NetBird

WireGuard-based zero-trust mesh and remote access for a Sovereign: management, signal and coturn, with sign-in through Keycloak. **Optional Blueprint**, one for each Sovereign, not in the bootstrap kit. The design is in [`DESIGN.md`](DESIGN.md), its place in the platform in [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md).

## Configuration

`blueprint.yaml` lists the parameters: `enabled` (off by default), `domain`, `oidcIssuer` and `dataStoreSize`. The host of the route is `netbird.httproute.hostname`, or the management domain when it is empty.

## What the admission policy `route-host-ownership` needs

A route is admitted only when its namespace owns the host it names (`platform/kyverno-policies`). `netbird.<sovereign-fqdn>` is a host of the platform, so:

- installed by the platform on that host, the namespace of the release must stand in `compliancePolicies.routeHostOwnership.platformNamespaces` of `bp-kyverno-policies` and in `routeNamespaces` of `bp-sovereign-tls-vars`, the same list in both;
- installed by an Organization, the host is one of its own zone, `netbird.<zone>`, and `netbird.httproute.parentRef` names `cilium-gateway-console` in `kube-system`, the Gateway that carries the zone.

## Operation

The management state is one volume (`dataStoreSize`); the chart runs in one region and has no standby.

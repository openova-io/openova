# bp-sovereign-tls-vars

Renders the `sovereign-tls-vars` ConfigMap in `flux-system`. Where the shared
Gateway gave up port 443 (`sharedGateway.httpsPort`, off by default) it also
renders the Flux Kustomizations that bring the firewall in front of the Gateway
([ADR-0050](../../docs/adr/0050-a-new-installation-has-a-firewall-in-front-of-its-gateway.md)):
`sovereign-firewall-gate`, `sovereign-firewall`, `sovereign-firewall-intent`,
`sovereign-firewall-front` and `sovereign-firewall-ports`. The listeners take the
inner ports only after the last two have seen the front on the public ports of
every edge node (`frontReady`); until then the Gateway answers there.
After the ports went back to 443 and 80 it renders the form that takes the
firewall away again, once the Gateway holds its public listeners.
The console's own Gateway has the same switch (`consoleGateway.httpsPort`, off
at `443` and at `8443`) and Kustomizations of its own, whose names begin with
`sovereign-console-firewall`; the gate is one for both.

## What it is

A single-ConfigMap Catalyst Blueprint. It is the Flux
`postBuild.substituteFrom` source the `sovereign-tls` Kustomization
(`clusters/_template/sovereign-tls/`) reads to materialise the shared
Cilium Gateway's and console Gateway's listener arrays
(`PARENT_DOMAINS_LISTENERS_YAML` / `CONSOLE_LISTENERS_YAML`), and
`SHARED_GATEWAY_HTTP_PORT`, the port of the shared Gateway's plain-HTTP
listeners. Those listeners admit only routes of the Gateway's own
namespace: the redirect to https for every host.

What stands in front of the shared Gateway reads its listeners too
(NET-633): `SHARED_GATEWAY_HTTP_PORT` is the port the route
`console-http-redirect` attaches to, and `SHARED_FRONT_SERVER_NAMES` and
`SHARED_FRONT_CERTIFICATES` are the host names and certificates the
Composition `waf-coraza` serves (Kustomization `provider-compositions`).
`CONSOLE_FRONT_SERVER_NAMES` and `CONSOLE_FRONT_CERTIFICATES` are the same two
for the console's own Gateway, each host by its exact name; the hosts of
Organizations are not in them, because the organization controller writes those
into the firewall object (`spec.organizationHosts`).
Without a `WebApplicationFirewall` object nothing reads these four.

`sovereign-tls` owns the shared Gateway: `PARENT_DOMAINS_LISTENERS_YAML` is
its whole listener list, one https/http pair per zone, the pair of
`*.<sovereignFQDN>` when no zone is that name, and `apex-https` for the bare
host. The Gateway in bootstrap-kit slot 01 is a create-only first-boot copy;
every host it serves must be in this list
(`tests/e2e/bootstrap-kit/gateway_one_owner_net635_test.go`).

## Its role in Catalyst

Control plane — foundation infrastructure, installed by the bootstrap
kit (slot 12a, `clusters/_template/bootstrap-kit/
12a-bp-sovereign-tls-vars.yaml`), not an operator-visible Application
Blueprint. See [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md) §2/§3
for the bootstrap-kit slot model.

## Why this chart exists (Refs #5187)

The listener-array data used to be rendered by `bp-catalyst-platform`
(`products/catalyst/chart`, bootstrap-kit slot 13). That HelmRelease is
**primary-region-only** — `suspend: ${SECONDARY_HR_SUSPEND:=false}`
(G2 #2574): the Sovereign control plane (catalyst-api/catalyst-ui/...)
installs on the primary region's cluster only.

The `sovereign-tls` Kustomization that *consumes* the ConfigMap,
however, reconciles on **every** region's own control plane — it has
no region-role gate (see the top-of-block comment in
`infra/providers/_shared/cloudinit-control-plane.tftpl`) and its
`postBuild.substituteFrom` is `optional: false`. On a 2-region
Sovereign the secondary (DR-standby) region therefore never got the
ConfigMap — its own `sovereign-tls` Kustomization sat `Ready=False`
forever (`configmaps "sovereign-tls-vars" not found`), and the
standby's own wildcard `Certificate` + `Gateway` never issued /
programmed.

This is not purely cosmetic: a region-kill promotes the standby to
primary, and the platform's shared-EIP / LB-IPAM Gateway design (see
repo `CLAUDE.md` §NodePorts, `lbipam.cilium.io/sharing-key`) expects
the standby's own Gateway + wildcard cert to already be warm — DNS-01
issuance + propagation takes minutes, which a live region-A failure
can't wait for. Pre-warming both regions is the correct DR posture.

## Fix shape

Extracted the ConfigMap template verbatim (same rendering logic,
same values contract: `global.sovereignFQDN` / `parentZones` /
`consoleGateway.{httpsPort,httpPort}`) out of `bp-catalyst-platform`
into this dedicated chart, installed via a NEW bootstrap-kit slot
(12a) with **no** `region-role` / `suspend` gate — the same
"no gate ⇒ every region" shape `bp-cilium` / `bp-gateway-api` /
`bp-cert-manager` already use. Region-a is unaffected: it now gets the
identical ConfigMap from this chart instead of from
`bp-catalyst-platform` (the old template was deleted there to avoid a
two-Helm-release-owner conflict on the same-named ConfigMap).

## Configuration knobs / configSchema highlights

| Value | Default | Source |
|---|---|---|
| `global.sovereignFQDN` | `""` | `${SOVEREIGN_FQDN}` cloud-init substitute |
| `parentZones` | `[]` | `${PARENT_DOMAINS_YAML}` cloud-init substitute |
| `consoleGateway.httpsPort` | `443` | `${CONSOLE_GATEWAY_HTTPS_PORT:=443}` (`8443` where the Gateway is served on the nodes' own ports); `8445` behind its firewall |
| `consoleGateway.httpPort` | `80` | `${CONSOLE_GATEWAY_HTTP_PORT:=80}` (`8080` where the Gateway is served on the nodes' own ports); `8082` behind its firewall |
| `sharedGateway.httpsPort` | `443` | `${SOVEREIGN_GATEWAY_HTTPS_PORT:=443}`; `8444` behind the firewall `waf-coraza` |
| `sharedGateway.httpPort` | `80` | `${SOVEREIGN_GATEWAY_HTTP_PORT:=80}`; `8081` behind the firewall `waf-coraza` |
| `sharedGateway.frontReady`, `consoleGateway.frontReady` | `false` | the ConfigMaps `sovereign-firewall-ports` and `sovereign-console-firewall-ports` (`valuesFrom` of slot 12a), written by the kit. Never set by hand: it moves the Gateway off its public ports |

`8444`, `8081`, `8445` and `8082` are the ports the serving probe of the
Applications knows beside the public ones (`GatewayProbePort`, `core/controllers/pkg/serving`):
behind other ports an Application's state reads Unknown.

Empty `global.sovereignFQDN` (Catalyst-Zero / not-yet-provisioned)
renders **zero** resources — see `chart/templates/configmap.yaml`'s
top-level guard.

## Operational notes

- No backups (stateless render, no PVC).
- No CRDs, no dependencies — installs immediately (`depends: []`).
- Multi-region: installs identically on every region (`active-active`
  placement) — this IS the fix; do not re-add a `region-role`/`suspend`
  gate without re-introducing the #5187 gap on a future secondary
  region.

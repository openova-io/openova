# bp-k8s-ws-proxy — k8s-ws-proxy Blueprint

Catalyst-built Go binary + Helm chart wrapping the per-node
WebSocket exec proxy (`core/cmd/k8s-ws-proxy/`).

## Why this exists

Browsers can't reach the kube-apiserver directly without exposing
kubeconfig tokens (INVIOLABLE-PRINCIPLES #5). Putting a per-node
DaemonSet in front lets:

1. A session pod reach one container's exec stream with an access
   certificate scoped to that container — **no kubeconfig in the
   browser**.
2. Sessions stay node-local (`internalTrafficPolicy: Local`) — the
   kube-proxy short-circuits onto the same node's pod, eliminating
   cross-node hops.
3. NetworkPolicy gates exec traffic at the per-node DaemonSet's
   pod IPs (one selector, one policy).

See `core/cmd/k8s-ws-proxy/DESIGN.md` for the wire contract +
failure-mode matrix.

## One credential, one listener (ACC-260)

The proxy listens on TLS `:8443` only and accepts exactly one credential:
an **access certificate** issued by the pki/ role `access-exec`. Its URI
name `urn:openova:access:exec:<ns>:<pod>:<container>` is its whole scope,
decided in one place — `auth.Authorizer` in
`core/cmd/k8s-ws-proxy/internal/auth/authorize.go`.

- The listener trusts the access authority alone, read from
  `TLS_ACCESS_CLIENT_CA_FILE` (the Secret `k8s-ws-proxy-access-trust`,
  issued by the ClusterIssuer `openbao-internal`). A certificate chained
  anywhere else fails the TLS handshake before a handler runs.
- A certificate whose name does not match the requested
  namespace/pod/container is `403`; no certificate is `401`.
- The trust file may appear after the proxy starts; it is re-read on
  every handshake.
- The kubelet's HTTPS probes reach `/healthz` and `/readyz` without a
  certificate (the listener asks for one but does not require it).

There is no plaintext listener, no shared-secret header leg and no
client-subject allow-list.

## Certificates

`templates/certs.yaml` keeps a private CA for the server side: a
selfSigned Issuer, the CA, the CA Issuer, the server leaf
(`k8s-ws-proxy-server-tls`) and the authority leaf (`k8s-ws-proxy-authority`).
The authority leaf exists to publish the CA's `ca.crt` to the namespaces
in `tls.reflectAuthorityTo` (default `guacamole`), where session pods
verify the server with it. Its key opens nothing — the listener does not
trust this CA for callers.

The certificates render only when `tls.enabled` is true and the
`cert-manager.io/v1` API is present. Without them the DaemonSet waits on
its server Secret; it never serves without TLS.

## Default-OFF gate

`values.yaml` ships `k8sWsProxy.enabled: false`. Per-Sovereign
overlay flips on AND populates:

- `k8sWsProxy.image.tag` — SHA-pinned (CI populates)

An empty tag fails the `helm template` render.

## Render check

```bash
# 0 resources when off
helm template bp-k8s-ws-proxy . | grep -c '^kind:'

# Full set when on
helm template bp-k8s-ws-proxy . \
  --set k8sWsProxy.enabled=true \
  --set k8sWsProxy.image.tag=abc1234 \
  --api-versions cert-manager.io/v1 \
  | grep -c '^kind:'
```

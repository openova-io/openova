# k8s-ws-proxy — design

EPIC-4 K1 — `core/cmd/k8s-ws-proxy/` is a per-node WebSocket exec
proxy. It accepts WebSocket upgrades over TLS from callers presenting an
access certificate (Guacamole's guacd, for one session) and bridges them
to the local kube-apiserver `/api/v1/.../pods/exec` stream.

## Why this exists

The browser cannot reach the kube-apiserver directly without exposing
kubeconfig tokens to the SPA — that violates INVIOLABLE-PRINCIPLES #5
(credential exposure). The catalyst-api could in principle proxy exec
streams itself; we put a per-node DaemonSet in front instead because:

1. Exec sessions are sticky to a single TCP connection. Landing on the
   target Pod's node minimizes session jitter.
2. Per-node proxies make NetworkPolicy effective (operator can
   `default-deny` exec from anywhere except the per-node DaemonSet
   IPs).
3. The catalyst-api Pod is a single Deployment behind one HTTPRoute;
   sharing one TCP connection across N concurrent exec streams creates
   head-of-line blocking the kube-apiserver doesn't have.

## Wire contract

### Inbound (caller → proxy) — the access certificate

The proxy serves ONE listener, TLS on `:8443`, and the access
certificate is its only credential. There is no plain listener and no
header credential.

```
WebSocket UPGRADE GET /api/v1/namespaces/{ns}/pods/{pod}/exec
                      ?command=…&container=…&stdin=true&stdout=true&tty=true
  (or /proxy/exec/{ns}/{pod}/{container}?command=…)
  over TLS on :8443, caller presenting an access certificate
Headers:
  Sec-WebSocket-Protocol: v4.channel.k8s.io
```

The apiserver-shaped path is the one guacd builds: its `kubernetes`
protocol writes the PATH with a literal `snprintf`
(guacamole-server 1.5.5, `src/protocols/kubernetes/url.c`) and exposes
no hook for custom HTTP headers (`src/protocols/kubernetes/kubernetes.c`).
What it *does* expose is TLS client-certificate material —
`client-cert`, `client-key`, `ca-cert`, read as in-memory PEM in
`src/protocols/kubernetes/ssl.c`.

An access certificate is issued for ONE session by `pki/issue/access-exec`
and names its scope in a URI name:
`urn:openova:access:exec:<namespace>:<pod>:<container>`.
`auth.Authorizer` (`internal/auth/authorize.go`) is the single seam that
decides:

1. the TLS stack verifies the presented chain against the access
   authority read from `TLS_ACCESS_CLIENT_CA_FILE`, re-read on every
   handshake so a rotated authority is trusted with no restart. The
   listener trusts that authority ONLY; the chart's own CA, which signs
   the serving certificate, opens nothing;
2. no certificate of that authority ⇒ 401;
3. a certificate whose scope does not name the request's namespace, pod
   and container ⇒ 403. The pod segment is a literal Pod name: the
   scope is exactly what the certificate names.

`ClientAuth` is `VerifyClientCertIfGiven`, so the kubelet's HTTPS probes,
which present nothing, still reach `/healthz` and `/readyz`; every exec
path still requires the certificate.

### Inside the WebSocket (channelled binary frames)

K8s exec channel protocol (v4): each frame's first byte = channel id.

| Channel | Direction | Purpose |
|---|---|---|
| 0 | client → proxy | stdin |
| 1 | proxy → client | stdout |
| 2 | proxy → client | stderr |
| 3 | proxy → client | error |
| 4 | client → proxy | resize (E2 follow-up) |

Browsers using xterm.js + the `@kubernetes/client-node` helpers
already speak this protocol; the proxy is byte-transparent.

### Outbound (proxy → kube-apiserver)

The proxy uses `k8s.io/client-go/tools/remotecommand.NewSPDYExecutor`
with the in-cluster ServiceAccount token. The apiserver speaks SPDY
(or v4 channelled WebSocket — the SDK negotiates); the SDK abstracts
this away behind `StreamWithContext(StreamOptions{Stdin, Stdout,
Stderr, Tty})`.

## tmux cascade

When `TMUX_CASCADE=true`, the requested exec command is wrapped in:

```
sh -c 'tmux attach -t catalyst-ops 2>/dev/null || tmux new -s catalyst-ops "<orig>"'
```

This is the bastion-shell pattern: every operator dropping into the
same node lands in the same tmux session — useful for SRE incident
pair-debugging. Default off; only enable on dedicated bastion nodes.

## Failure modes

| Failure | HTTP status | Action |
|---|---|---|
| Bad path | 404 | None |
| No access certificate presented | 401 | Logged WARN with reason |
| Client cert of any other authority | TLS handshake failure | No handler runs |
| Access certificate expired or naming no scope | 401 | Logged WARN with reason |
| Access certificate scope does not name the target | 403 | Logged WARN |
| WS upgrade failed | upgrade writes its own error | Logged WARN |
| Apiserver dial failed | WS close 1011 (server-error) | Logged WARN, frame carries err |
| Browser closed | WS clean close | None |

## Configuration env-vars

| Var | Default | Purpose |
|---|---|---|
| `TLS_LISTEN_ADDR` | `:8443` | TLS bind, the only listener |
| `TLS_CERT_FILE` | (REQUIRED) | Server cert PEM |
| `TLS_KEY_FILE` | (REQUIRED) | Server key PEM |
| `TLS_ACCESS_CLIENT_CA_FILE` | (REQUIRED) | The access authority's PEM, re-read per handshake |
| `TMUX_CASCADE` | `false` | Wrap exec in shared tmux session |
| `LOG_LEVEL` | `info` | debug/info/warn/error |
| `WS_PING_PERIOD` | `30s` | WebSocket keepalive |
| `WS_HANDSHAKE_TIMEOUT` | `10s` | HTTP→WS upgrade cap |

Startup fails (exit 2) rather than degrading quietly when any of the
three files is not configured: without them the proxy has no listener
and no credential.

## Tests

| Test | Tier |
|---|---|
| `internal/auth.*_test.go` | Unit — scope parsing, the access verifier + the Authorizer policy |
| `internal/proxy.*_test.go` | Integration — upgrade + protocol echo via httptest; the handler's call site |
| `internal/runtime/config_test.go` | Unit — the fail-fast startup rules |
| `main_test.go` | End-to-end over real TLS: the binary's own `newMux` + `listenerTLS`, with real CAs and real certificates |

`main_test.go` carries the CONTROLS that keep "auth accepted"
meaningful: the same certificate for another pod is refused 403 after
authenticating, and a certificate of the chart's own CA naming the very
same scope fails the handshake. A third control forces a certificate
from an unknown CA onto the wire via `GetClientCertificate` — without
that, Go's client silently withholds the certificate against the
server's advertised CA list and the test would pass for the wrong
reason.

`go test -count=1 -race ./...` is run in CI on every push touching
`core/cmd/k8s-ws-proxy/**`.

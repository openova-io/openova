# ADR-0050 — A new installation has a web application firewall in front of its shared gateway in every region

Status: Accepted
Date: 2026-12-28
Supersedes: ADR-0038 WF6, only the part that leaves a firewall to the choice of each Sovereign, and only for new installations; WF1 to WF5, WF7 and WF8 stay as they are

## Context

[ADR-0038](0038-firewall-mechanism.md) chose the mechanism and it is built. This record settles what that one left
open: whether a new installation has a firewall without anyone asking for it, and what must be true before it does.
Each statement below is read in this repository, unless it says "inferred" or "not measured".

**What exists.**

- The shared Gateway `cilium-gateway` is served by Cilium's own Envoy on host ports 443 and 80 of the edge nodes, without
  a node port ([ADR-0026](0026-nodeport-ban-and-the-gateway-serving-model.md)). This holds in the packs with
  `gatewayAPI.hostNetwork` on. The Hetzner pack still serves it through a load balancer Service of the cloud.
- The firewall is Coraza 3.3.3 with the OWASP Core Rule Set 4.14.0, as the WebAssembly filter `coraza-proxy-wasm` 0.6.0
  (Apache-2.0). It is on the technology list (`docs/ARCHITECTURE.md` section 3). There is no folder of its own under
  `platform/`: the filter comes with `bp-cilium` (slot 01, a DaemonSet that places the file on each edge node after a
  checksum), the kind `WebApplicationFirewall` with `bp-crossplane-claims` (slot 14), and the Composition `waf-coraza`
  with each provider pack. The Composition writes a front listener on 443 and 80, which passes a request on by the Gateway's own route table.
- Nothing creates a `WebApplicationFirewall`. The console can commit one to the fleet intent folder, but the
  Kustomization that applies that folder runs in the writer region only, so the other regions would have none.
- Gate check NET-G15 fails on an installation without one: at least one host must refuse the attack corpus with
  403 and at least one must let it pass and log it (WAF-1 to WAF-5).

**What was measured** (spike NET-252, one node, HTTPS, 200 requests per second):

| | Without the filter | With the filter |
|---|---|---|
| Time inside Envoy, p50 / p95 / p99 | under 1 ms up to p99.9 | 1.05 / 3.06 / 4.06 ms |
| Envoy memory | 53 to 54 MiB | 315 to 321 MiB, at start up to about 368 MiB |

So the cost is about 265 MiB on each edge node, and a region has at least two. Not measured: several nodes,
two regions, the reference cloud, HTTP/2, a wildcard host, the filter with `failureMode: open`.

**What breaks if the object is simply added today.**

1. *Names in an Organization zone.* The shared Gateway also listens for `*.<zone>` of each Organization zone. The front answers only for the
   installation's own name and one level below it, so such a name matches no filter chain, and Envoy closes the connection. The
   applications of Organizations are not concerned: their routes attach to the console Gateway (next paragraph).
2. *The redirect.* `console-http-redirect.yaml` binds to `port: 80` of the shared Gateway. When that listener moves, the
   route has no parent, and the console over HTTP answers 404.
3. *The registry and Git.* With host networking the addresses of the Gateway's Service are the edge nodes themselves. Nodes and Pods
   pull images from the installation's own registry through these addresses on 443
   ([ADR-0048](0048-the-registry-of-a-multi-region-sovereign-is-region-local.md)). Once the front holds 443, every image pull and
   push passes it (inferred). The filter refuses a body above `requestBodyLimitKb`, 128 KiB by default, and an image
   layer or a Git push is larger. Worse, the filter's own image comes from this registry: if every edge node were
   replaced at once, a front that fails closed would refuse the pull that repairs it.
4. *Uploads.* The same limit holds for every host, so an ordinary file upload to an Application above 128 KiB would be refused.
   Step 1 measured it: it happens in mode `detect` too. `requestBody: pass` in `hostOverrides` lifts it for one host.
5. *A second object.* Two objects for one Gateway make two fronts for the same ports of the same nodes. Envoy rejects one of them, and nothing says so at admission.
6. *Region proof.* The hourly proof finds hosts by DNS, so it may measure another region's front. An object
   in mode `detect` gets the reason `ProofFailed` although it does what it should.
7. *The gate inside the installation.* The conformance image holds no copy of `tests/waf/corpus`, so NET-G15 fails there before its first request.

**Which public Gateways an installation has** (read in the kit and in the charts).

| Gateway | Reached at | What attaches to it | Behind this firewall |
|---|---|---|---|
| `kube-system/cilium-gateway`, the shared one | 443 and 80 of the edge nodes | The installation's own hosts from the kit's namespaces: sign-in, registry, Git, Grafana, secrets, DNS API, notifications, `mcp.<fqdn>`, the published model endpoint, the usage report, and the console's redirect on port 80 | yes |
| `kube-system/cilium-gateway-console` | its own public address | `console`, `api` and `marketplace` of the installation, and **every host of an Organization**: its console, its applications, its webmail, its agent workspace. The organization controller adds one listener and one certificate for each Organization while the installation runs | by its own front, with its own switch (point 12) |
| the model gateway's own Gateway | inside the cluster only (`ClusterIP`) | the model routes; from outside only through a route on the shared Gateway | through the shared Gateway |

Mail (SMTP, IMAP), DNS and the link between regions have public ports of their own. They are no Gateways, and no HTTP firewall applies.
An installation without the second Gateway (one public address, `SOVEREIGN_CONSOLE_GATEWAY` set to `cilium-gateway`) attaches the console's
routes to the shared Gateway, so they do pass this firewall there.

## Options

**(a) The filter inside the gateway's own proxy.** Cilium's shipped Envoy carries `envoy.filters.http.wasm`, and neither
`lua` nor `golang`: it can load Coraza as WebAssembly, and it did in the measurements. It cannot be added to the listener that Cilium writes,
because the operator puts that listener back within 0.2 seconds. It needs a listener of its own in the same Envoy.

**(b) A separate proxy.**

- *In front of the gateway:* it ends TLS, so it needs every certificate and every rotation, and it must take 443 and 80 of the edge nodes. The gateway
  behind it sees the proxy's address, and the caller's address survives only in a header it must be told to trust.
- *Behind the gateway:* TLS and the ports stay, but every route must point at the firewall and the firewall must hold a second route table. A route that is
  forgotten goes around it, which is what WAF-4 forbids.
- The measured candidate, Envoy Gateway 1.5.9 as a second tier, passed and costs about 384 MiB more on each edge node.
  It also adds a second Gateway controller, which is not on the technology list. This record does not admit it.

**(c) Attachment to each route by a Gateway API policy.** The vendored Gateway API 1.6.1 defines no firewall policy and no
extension policy, and Cilium 1.20.4 reads none. The policy of this kind belongs to Envoy Gateway, so (c) is the second tier of (b).
What it promises, a setting for each host or path, the contract already gives: `hostOverrides` and `exclusions`.

| | (a) Filter in Cilium's Envoy | (b) Separate proxy | (c) Policy on each route |
|---|---|---|---|
| Works with what is shipped | yes, measured | yes, with a second controller | no |
| TLS ends | in the same Envoy, with the Gateway's certificates | in the new proxy, or in the gateway | in the gateway |
| Caller's address | kept, the front is the first hop | in a trusted header | in a trusted header |
| Node port | none | none only if it takes the host ports itself | none |
| When the firewall fails | every host of the shared Gateway in that region | the same, and the proxy can fail as well | the hosts that carry the policy |
| Fails open or closed | `failureMode`, sovereign-admin by commit | setting of the proxy | setting of the policy |
| Cost on each edge node | about 265 MiB, p99 4.06 ms | about 384 MiB on top, one more hop | as (b) |
| Rules after the cutover | in the filter's image, own registry | proxy image and filter, own registry | as (b) |
| Proof | NET-G15 as it is written | NET-G15 needs a new WAF-4 | NET-G15 needs a new WAF-4 |

## Decision

1. **A new installation gets the firewall of option (a), one in every region, from its first boot.** The kit in Git
   creates one `WebApplicationFirewall` named `cilium-gateway` for the shared Gateway with the implementation
   `waf-coraza`, and gives that Gateway's listeners inner ports. Both follow from one value: where
   `SOVEREIGN_GATEWAY_HTTPS_PORT` is 443 there is no object, where it is an inner port there is one. An inner port is below 30000,
   differs from the console Gateway's ports, and is not opened by the cloud's firewall rules.
2. **An installed Sovereign does not change by an upgrade.** Its ports stay, so no object appears. Its sovereign-admin
   takes the firewall with one commit that changes the ports, and leaves it the same way: with 443 and 80 back in place the kit removes
   the front and its object in that region, also after the console has changed the object, and it removes them only once the Gateway holds the
   ports again. The file in the fleet intent folder stays in Git and is not applied while the firewall is off; switched on again, it holds again.
3. **Detect first, with one host that blocks.** `mode` is `detect` at level 1. The sign-in host blocks from the first day through
   `hostOverrides`: it is the most attacked host. The test `tests/waf/front` sends it what an ordinary user and an administrator send: a save, a
   delete, passwords with punctuation signs, and the sign-in of `kubectl` and `bao`, which returns to `localhost`. All other hosts **of the shared Gateway** are watched and not yet protected. The hosts of
   the console Gateway, those of the Organizations included, are neither watched nor protected by this front; point 12 gives them their own. The sovereign-admin turns a host to `block` by commit once its log shows no false match.
4. **Fail closed.** `failureMode` stays `closed`, and a change is a commit of the sovereign-admin.
   *Only a well-formed host gets as far as the rules.* The route table and the firewall's rules both decide by the request's host, and they read it differently: Cilium gives each
   route the names `<host>` and `<host>:*`, so a route also takes a host with anything behind the colon, while a rule for one host asks for the exact name. A host that only the route
   understands would get the mode of the object instead of its own. So Envoy's access filter stands first in both listeners, port 80 included, and refuses each request whose host is
   not a name of letters, digits, dots, hyphens and underscores with at most one port of digits. The place is the trust boundary: what is no well-formed host is refused
   before anything judges it, once, and not in each rule that names a host. An IPv6 address as host is refused on purpose, no route has one.
   *On HTTPS the host is also the name of the TLS handshake* (NET-628). The certificate and the filter chain go by the TLS name, the route and the rules by the host, and one certificate
   covers several hosts. A request for another host than its TLS name is answered with 421 (Misdirected Request), on both fronts: a browser that shares one connection between two hosts
   asks again on a connection of its own. The first filter notes the comparison, the filter behind the rules refuses.
   The registry and Git hosts pass the same filter chain as every other host. They are watched, and `requestBody: pass` lets an image layer or a push of any size through unread.
   A chain of their own that fails open was measured in step 1 and not built: Envoy chooses a chain by the TLS name alone, so it needs a second guard for the `Host`, and it costs 27 to 53 MiB on
   each edge node. The price is stated here: while the filter is crashed on a node, that node's port 443 refuses image pulls too, the pull of a repaired filter included. Step 9 decides with a measurement whether that is acceptable.
   **Fail open would not cover a missing or damaged filter file either:** Envoy refuses the
   whole listener then ([NET-626](../../platform/crossplane-claims/firewall-filter-measurements.md)). So the file is on the edge nodes before the front:
   the kit creates the object only once the DaemonSet that places and checks the file is ready. A listener that already runs keeps running when the file disappears.
5. **The hosts that take uploads never lose a request to the size limit.** The kit's object gives `requestBody: pass` to the registry, Git, OpenBao, Grafana, the published models and the agents' tools:
   a body of any size passes unread, and the address and the headers are judged. On every other host, watched or blocking, a body over the limit is refused with 413. A sovereign-admin adds a host with one entry.
   An installation whose console and Organizations use the shared Gateway (one public address) has more such hosts than the eight entries hold; it does not switch the firewall on before that is settled.
6. **The front answers for exactly the zones the Gateway answers for.** Its names and certificates are rendered from the same zone list
   as the Gateway's listeners (`bp-sovereign-tls-vars`), never from a second list.
7. **One front for each public Gateway of a region, held at admission.** An object with `waf-coraza` is accepted only for the
   shared Gateway and for the console Gateway, and for each only under one name. Kubernetes allows one object of a name, so a second one is refused and is never reported ready.
8. **One owner of the object.** The kit creates the object only where none exists. A file in the fleet intent folder takes it over,
   and that file is applied in every region, no longer in the writer region alone. Deleting the file brings the default back; removing the firewall is the change of ports in point 2.
   The console refuses to change this firewall to `waf-native`, and to remove it while the Gateway is on its inner ports: it holds the public ports then,
   and without it the region has no public listener until the kit creates it again. Once the Gateway holds 443 and 80 the console lets it go.
9. **The secrets of the sign-in server, Grafana and OpenBao are not judged and not logged.** The Core Rule Set takes some passwords for an attack, and the filter writes what matched into the
   log. So the rules do not look at a closed list of fields, each by path and method: the passwords, codes, tokens and application secrets in a form sent
   to the sign-in server and the credential values in its admin API. No body is read of the import of a whole realm (`POST /admin/realms`), and on the hosts of point 5, Grafana and OpenBao among them.
   The runbook (`docs/RUNBOOKS.md` section 16) describes the list. Every other field is judged, a secret in a partial import included,
   and a password in the form of another application can stand in the log where it looks like an attack: an exception for any field of that name on any host would hide attacks there. The methods `PUT`,
   `PATCH` and `DELETE` are ordinary on every host: a browser application saves and deletes with them. The rule set's own list has only `GET`, `HEAD`, `POST` and `OPTIONS`.
   *The addresses of the sign-in server's clients are judged by host* (NET-636). `kubectl` and `bao` sign in at `http://localhost`, and general rules (931100, 934110, 932130) refuse
   such an address, or its form `[::1]`, in any field. On the sign-in host alone they do not judge the return addresses under `/realms/`, nor the addresses of a client that the admin API saves,
   whether a person or a controller sends it. The sign-in server compares these with the client's list and does not call them. What 932130 refuses otherwise stays refused in these
   fields by a rule of our own. On any other host nothing is lifted: a field of the same name in an Organization's application is judged as before.
   A built-in client keeps the one variable it holds in its root address and its name; any other variable is refused.
   The addresses the server does call (`adminUrl`, back-channel logout, `jwks.url`) may be of digits, but not of its own machine or network link, nor relative behind such a root address.
   The rule sees one request: a local root address and a relative `adminUrl` saved in two separate requests are not seen together. That gives a sovereign-admin nothing new, as a host name may
   point to any address; what the sign-in server can reach is for its network policy to decide. No host has to leave mode `block` to save a client. The runbook names what stays refused.
   *Each exception belongs to one host* (NET-631). It names that host whole, in the first rule of its chain, as an entry of `exclusions` does; on any other host, blocking or watched, it does not exist. Those above
   are for the sign-in host alone. The storefront's host has two of its own, for the texts and the names of the catalog that its back office saves. An Organization cannot write one: they stand in the Composition and in
   the object, which come from Git. `tests/waf/front/exception_host_test.go` refuses one without a host.
10. **An edge node takes the front only when it holds the filter file.** A DaemonSet checks the file on its own node and labels the node, and the
   front selects that label. A new edge node without the file has no front and no traffic of its own listener. The hourly proof and NET-G15 ask every edge node and count such a one as red (NET-630).
11. **A pack without host ports gets no firewall by default.** On Hetzner the gateway first moves to host ports of edge nodes (ADR-0026, CLD-184).
   Until then an object there would report a front that no traffic passes, so none is created and NET-G15 stays red there.
12. **The console Gateway has a front of its own, behind a switch of its own** (NET-634). Points 1 to 10 hold for it, with these differences:
   - *Ports.* Its public ports are 8443 and 8080 on the edge nodes, where its load balancer sends 443 and 80. With `CONSOLE_GATEWAY_HTTPS_PORT` 8445 and
     `CONSOLE_GATEWAY_HTTP_PORT` 8082 the Gateway leaves them and its front takes them. The two fronts claim different ports, so both are ready side by side,
     and each is switched without the other. The console Gateway stays a bulkhead: its front, its object and its Kustomizations are not shared with the other one.
   - *The object* is `kube-system/cilium-gate-bee0b646`, the name the console derives from that Gateway's name. Admission accepts these two names, each for its own Gateway, and no third.
   - *Names of the installation.* The console, its API and the storefront are fixed: the kit renders names and certificate from the same values as the Gateway's listeners.
   - *Names of the Organizations* come and go while the installation runs. The organization controller, which writes their listeners, derives `spec.organizationHosts` of the object from
     the live Gateway, in every region. No file and no person writes that field. These hosts are a second filter chain with the same filter and the same routes.
     A host whose TLS ends at the Organization's own server cannot be read here: a third chain hands its bytes to the Gateway unread.
     When the Gateway changes its ports, the listeners of all Organizations follow it, in every region and in one write, so that none keeps the Gateway answering on a public port past the front:
     behind the front once it carries every host (NET-629), back to the public ports at once.
     The organization controller looks at the Gateway of each region once a minute for this: it watches its own cluster only, and an Organization that is Ready has no pass of its own.
   - *Mode.* The storefront blocks from the first day: strangers reach it, and its requests are short. The console, its API and every host of an Organization are watched, and their bodies
     pass unread, so no upload is refused for its size and no application of an Organization for what is in a body.
     What a sovereign-admin saves in the back office on the storefront's host is read and judged; the exceptions for its texts and names are those of point 9.
   - *Proof.* NET-G15 asks each edge node of each region by itself, for every public host of either front, over a forward to the proxy of that node.
     It also dials the inner ports 8445 and 8082 from outside, which must be refused.
   - *Long connections.* A server-sent event stream and a WebSocket stay open through the front in both modes (`tests/waf/front/console_test.go`, measured in the proxy alone).
   - *Limits.* When an Organization is added or removed, Envoy drains the Organizations' chain: their open connections end within its drain time and the pages connect again. The console's chain is another one
     and is not touched, but for the first Organization that comes and the last that goes: then the listener gains or loses that chain and is made new. An object that was deleted and made
     again has no Organization in it until the controller's next look, about a minute. Memory, measured with the platform's proxy and this rule set, one front against two: 63 MiB more with 2 workers, 49 with 4, 113 with 8, on each edge node (375, 453 and 558 MiB with one front). On a standing installation the Gateway leaves its ports only
     after the front stands beside it on every edge node, and the listeners of all Organizations follow in one write once the front carries their hosts (NET-629). On Hetzner there is no front (point 11).

**Condition of the acceptance.** The default for new installations comes on only in the last step of the build plan (step 10), and only
after the step that measures on an installation (step 9) is green. Until then nothing changes on any installation, new or standing.

**A false positive.** The match stands in Envoy's log with the rule number and the path, not the host that was asked, also in `detect`. It is
switched off for one route by one entry in `exclusions` (host, path prefix, rule numbers, an end date at most 180
days away) in one commit, without touching another host or rule.

**The rules on a Sovereign that is cut off.** The Core Rule Set is compiled into the filter. A new rule set is a new filter
image, pinned by digest and by the file's checksum, in a release of `bp-cilium`. After the cutover it comes from the Sovereign's
own registry and the version from its own Git. Envoy downloads nothing.

**Why not block everywhere from the first day.** The Core Rule Set refuses ordinary requests of some applications. An
Organization would meet the refusal before anyone had read a single log line of its application. **Why not detect
everywhere.** Then nothing is protected, and NET-G15 rightly stays red.

**Patterns.** A gateway filter in the shared proxy, not a second hop. Desired state in Git, one writer for each object. Bulkhead: the
console Gateway stays a separate path, with a front of its own. Fail closed at the trust boundary. Progressive enforcement, host by host.

## Consequences

- **The blast radius is a region's shared Gateway.** If the front is broken, every host of the shared Gateway in that region is dark: sign-in,
  Grafana, the registry, Git and more (point 4). The console, its API, the marketplace and every host of an Organization stay up in both cases, because they have their own Gateway.
- **For the same reason this front does not cover them.** That Gateway has its own address and ports, exact host names, and one listener and
  certificate for each Organization that come while the installation runs. It has a front of its own (point 12). Where that one is broken, the console, its API, the storefront and
  every host of an Organization in that region are dark, and the shared hosts stay up.
- **On a new installation port 443 can be dark until the kit's slot 12a.** The Gateway of slot 01 is created on its inner ports; slot 12a puts it on the public ones until the front stands. That nothing needs a shared
  host in between is inferred: certificates are issued by DNS and the console has its own path. Step 9 proves it, before the default is on.
  On a standing installation the switch is make-before-break in both directions (NET-629): both bind the ports, and the old one leaves only after the new one was seen there on
  every edge node. An edge node whose front does not come keeps the Gateway on the public ports of the whole region, so the firewall is not on and nobody is cut off. Step 9 measures it
  with a client that asks every host through both changes.
- **Each edge node needs about 330 to 390 MiB more**, with two and with four worker threads (NET-626, on a build host).
  Whether the smallest edge flavor has that room is measured in step 9.
- **The text of the documents changes.** `docs/ARCHITECTURE.md` said "Target, not built" and `docs/SECURITY.md` that no object exists. Step 8 corrects both.

## What step 1 answered, and what stays open

The report is [NET-626](../../platform/crossplane-claims/firewall-filter-measurements.md), measured on a build host with the Envoy and the filter the platform pins.

- `failureMode: open` passes requests after a crash of the filter, not when its file is missing. Point 4 says so now.
- A body above the limit was refused in `detect` too, and body reading can be turned off for a host. Point 5 is built on that.
- A second chain costs 27 to 53 MiB, not a second copy; none is built (point 4). The zones share one chain with several certificates; a missing certificate harms its own zone only.
- Several directives in one entry of the filter's list damage its memory at some starts: such a worker lets an attack through, or the port does not answer.
  With one directive for each entry 408 of 408 starts were good. The cause is not understood, so this is no proof. Step 9 settles it before any installation keeps the firewall on.
- HTTP/2 works through the front, and the front offers it (`tests/waf/front` sends uploads, attacks and streams over it).

Open until step 9, on an installation:

- The way through the Cilium agent, and memory on the edge nodes.
- That the filter loads its rules in every worker at every start, in each region. The hourly proof (first region) and NET-G15 (every region) measure it: they send an attack to every
  edge node on as many new connections as meet every worker, and name each node with its state (NET-630). They read no old log line as today's fault. The cause of the failed starts is still not known;
  with lists of one and of several directives an entry it did not come back on a build host (`tests/waf/front/starts_test.go` starts the gateway 24 times).
- That Cilium moves the front to a node when the node gets the label, and that both listeners load at the same time through its agent as they do in Envoy alone.

## Build plan

Steps 1 to 8 change no running or new installation, because the default ports stay 443 and 80 until step 10. They are built, parts of 2, 4, 5 and 6 with NET-623 and NET-633 and the proof on each edge node with NET-630.
Step 10 is the last one and starts only when step 9 is green: this is the condition under which the record was accepted.

| # | Step | Files | Test |
|---|---|---|---|
| 1 | Measure the open points: fail open without the file, a body above the limit in both modes, body reading off for a path, memory for each chain, HTTP/2 | a spike report under `docs/ledger/plan/spikes/` | the spike's own pass rule; a red result comes back to this record |
| 2 | The front's names and certificates come from the zone list; the bodies of the registry and Git pass; a malformed host is refused; the sign-in server's secrets are not judged | `platform/sovereign-tls-vars/chart` (slot 12a), the four `clusters/_template/providers/*/compositions/waf-coraza.yaml` | render test: the names of the front equal the names of the Gateway's listeners, for zero, one and two Organization zones; first render of the Composition against an object |
| 3 | One front for a region, held at admission | `platform/crossplane-claims/chart/templates/policies/waf-admission.yaml` (slot 14) | `chart/tests/waf-composition.sh`: a second object and one for another Gateway are refused |
| 4 | The redirect follows the port variable | `clusters/_template/sovereign-tls/console-http-redirect.yaml` | render test with 80 and with an inner port |
| 5 | The proof measures its own region's edge nodes, and judges `detect` as `detect` | the hourly proof in `tests/acceptance/sovereign`, `platform/conformance/chart` | unit tests with two regions, and with an object in `detect` |
| 6 | NET-G15 reads the corpus that is built into the program | `tests/acceptance/sovereign/internal/suite/check_waf.go` | the check runs without a repository beside it |
| 7 | The object from the kit, in its own Kustomization, so that a missing kind holds nothing else; the intent file takes it over in every region | `platform/sovereign-tls-vars/chart`, a new folder `clusters/_template/sovereign-firewall/`, `clusters/_template/sovereign-region/`; the console, which today refuses to change an object without a file: `products/catalyst/bootstrap/api/internal/intent/firewall.go` and `internal/handler/gatewayfirewall/routes.go` | render: no object with 443, exactly one with an inner port; the follower region applies the firewall folder; unit test: the first change to the kit's object writes the file |
| 8 | The documents say what is built | `docs/ARCHITECTURE.md`, `docs/SECURITY.md`, `platform/cilium/README.md` | `scripts/check-doc-state.py` |
| 9 | Proof on one installation, ports changed by commit | none, or the repairs it finds | the fault of the filter's memory at a start is settled, before the firewall stays on there; NET-G15 green in each region; the front binds on a node whose IPv6 is switched off by the kernel's boot parameter or by sysctl; a save, a delete and each secret of point 9 in the sign-in server's admin console; on, off and on again; an image above 128 KiB is pushed and pulled; a new edge node joins after the cutover; memory on the edge nodes read |
| 10 | The default for new installations, only after step 9 is green | the port variables of the packs `local`, `aws` and `huawei`, set when an installation is created: `provider-variables.yaml` also reaches the standing ones, which point 2 leaves as they are; their tests and fixtures | the provider overlay and parity tests; `scripts/check-live-gateway-host-ports.sh` with inner ports; `scripts/check-no-nodeports.sh` |

The gate proves it with NET-G15: each corpus request to the sign-in host answers 403, the same request to a host
in `detect` passes and leaves a log line with its marker, and a plain `GET /` answers 200 or a redirect on every host. The hourly proof inside an installation covers the first region only. NET-G12 is about the
separation of regions and asserts nothing about a firewall.

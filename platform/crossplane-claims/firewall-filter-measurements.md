# NET-626 result: what the firewall's filter does without its file, above the body limit, and with several chains

- Measured: 2026-12-27, about 20:50 UTC, to 2026-12-28, 05:18 on the build host's clock. A build host without a cluster, no cloud account.
- Outcome: **two of the five questions come back to ADR-0050 with a correction, three hold.** `failureMode: open` covers a crash of the running filter only, never a missing or damaged file. A body above the limit is refused in `detect` as the Composition stands today. Both have a measured remedy.
- Memory: a second filter chain in the same virtual machine costs 27 to 53 MiB for each Envoy, not a second copy of the rules.
- Found on the way: with `requestBodyLimitKb` above 128 the filter let large bodies pass unread in `block` mode. The remedy is one more directive.

**What was built differs from what was measured here.** The delivered Composition has one filter chain, not a second one for the registry and Git, and those hosts have `requestBody: pass` instead. A body above the limit is therefore still refused with 413 on a host that is only watched, unless it has that field. The values below stand for the form they name.

## Question

ADR-0050 left these points open:

- Does `failureMode: open` pass requests when the filter file is missing?
- What happens to a body above the limit in `detect`, and can body reading be turned off for a path?
- Does a second filter chain cost a second copy of the rules in memory? Can the zones share one chain with several certificates?
- Does HTTP/2 work through the front?

## What was run

**Where.** One build host, x86_64, Envoy as a plain process of an unprivileged account, listeners delivered by file-based discovery, a small HTTP server as the upstream, `curl` and Python's `ssl` as the caller, all on the loopback address.

**Versions.**
- Envoy 1.39.5 from the image that `platform/cilium/chart` pins: `quay.io/cilium/cilium-envoy:v1.39.5-1792733054-8c73b2816bc8239e27f1fd53b271884688137459@sha256:547ab45f6092f681d9f54f3be9fa8fb1e705c9c5dc2df388efe3a52aa6965629`.
- coraza-proxy-wasm 0.6.0 (Coraza 3.3.3, Core Rule Set 4.14.0), the module file's sha256 `f36e710529167482df820b790981230092da098d26d21aebb16f1d9c8c4e26d5` checked before each run.

**Configuration.** The listener, the connection manager and the directives of `clusters/_template/providers/*/compositions/waf-coraza.yaml`, with the changes named below. Limit 128 KiB unless said otherwise.

**Not run.** Anything through the Cilium agent or its eBPF redirect, a push with a real registry or Git program, gRPC, memory on an edge node, and the body cases at the speed of a real network. They belong to step 9 of ADR-0050.

## Measured values

**The filter file.**

| Case | `closed` | `open` |
|---|---|---|
| File missing | the whole listener is refused (`Invalid path`), the port does not answer | the same |
| File damaged | the whole listener is refused (`Failed to parse corrupted Wasm module`) | the same |
| Directives the filter cannot read | the whole listener is refused | the same |
| The running filter crashes at a request | 503 for every request | 503 once, then 200 |

- A listener with two chains is refused as a whole when the file of either one is missing, and a chain without any filter goes down with it.
- The file removed under a running front: the front goes on, a clean request 200 and an attack 403. A change of the listener while the file is gone is refused, and the old configuration stays in force, still blocking.

**A body above the limit, as the Composition is today** (no `SecRequestBodyLimitAction`): 413 in `block` and in `detect`, with a length and chunked.

**With the remedy** (`SecRequestBodyLimitAction ProcessPartial`; a rule on `INBOUND_DATA_ERROR` that denies with 413 where the mode is `block`; in `detect`, body reading off for a request whose `Content-Length` is above the limit; Envoy's connection buffer 1 MiB). 30 requests for each cell:

| Body | detect, with length | detect, chunked | block |
|---|---|---|---|
| 128 KiB | 30 × 200, whole | 30 × 200 | 30 × 413 |
| 128 KiB + 1 | 30 × 200, whole | 30 × 200 | 30 × 413 |
| 600 KiB | 30 × 200, whole | 30 × 200 | 30 × 413 |
| 5 MiB | 30 × 200, whole | 27 × 200, 3 × 413 | 30 × 413 |
| 20 MiB | 30 × 200, whole | 27 × 200, 3 × 413 | 30 × 413 |

- `block` refuses from the limit on, not only above it: a body of exactly 128 KiB is answered 413.
- The six 413 of the chunked bodies come from Envoy: the filter holds the first part back until the limit is reached, and at loopback speed more than the buffer can arrive in that time. A larger buffer does not remove them (512 KiB to 8 MiB tried).
- What this costs: in `detect`, a body above the limit that states its length is passed on without its body being judged. Its address, headers and arguments still are. A chunked one is judged up to the limit.

**The six 413 are gone** (second measurement). In `detect` a request that does not state its length is not read either. For `POST`, `PUT` and `PATCH` the log names it: "Request body not judged: sent without its length". A chunked `DELETE` leaves no line: the filter does not see the header `Transfer-Encoding`. 60 chunked requests for each cell:

| Body | before | after |
|---|---|---|
| 5 MiB | 51 × 200, 9 × 413 | 60 × 200, whole |
| 20 MiB | 57 × 200, 3 × 413 | 60 × 200, whole |

In `block` nothing changes: a chunked body over the limit is refused.

**The sign-in host in `block`: methods and passwords** (second measurement). The passwords hold every printable ASCII punctuation sign, alone and in pairs, and some that look like an attack.

| Request | before | after |
|---|---|---|
| `PUT`, `PATCH`, `DELETE` | 403, rule 911100 | 200 |
| `TRACE` | 403 | 403 |
| sign-in form, 1,070 passwords | 19 refused | none refused |
| change, registration, token, new user by the admin API, 46 each | 11 refused in each | none refused |
| reset by the admin API, 46 | 46 refused | none refused |
| text of a password in the log, in these requests | yes, in both modes | none |
| attack in the user name or in another form field | 403 | 403 |
| attack in a JSON field that is no credential, `POST` and `PUT`, on the admin API and elsewhere | 403 | 403, 40 of 40 for each case |

**Several directives in one list entry damage the filter's memory.** The filter reads its rules when it starts, once in each worker thread. With an entry that held several directives,
some starts failed with `proxy_on_configure failed: Uncaught RuntimeError: memory access out of bounds`. The crash is in the filter's garbage collector while it reads the Core Rule Set.

| Form of the list | Good starts |
|---|---|
| several directives in one entry | 18 of 24, 11 of 16, 20 of 24 |
| the same, with other settings of the collector | 18, 14 and 16 of 24 |
| one directive, or one whole chain, for each entry | 408 of 408 |

- A worker whose filter did not start answers an attack with 200 at times, also with `failureMode: closed`. In other bad starts the listener does not answer at all.
- The Composition therefore has one directive for each entry, and `waf-composition.sh` refuses any other form.
- The cause inside the filter is not understood. That it depends on the layout of the list is inferred from these counts: 408 good starts are not a proof. Step 9 of ADR-0050 settles it before any installation keeps the firewall on.

**Two listeners on one port.** While the firewall is switched off or on, the Gateway's listener and the front exist together for a moment.

| Addresses | Result |
|---|---|
| both on `0.0.0.0` | the second listener is refused (`has duplicate address`) and is not loaded when the first one leaves, only when it is sent again |
| Gateway on `0.0.0.0`, front on `::` with `ipv4Compat` | both load; the Gateway answers while both exist; when it leaves the front answers at once, and the other way round. All answers 200, 1,300 to 1,650 requests in each phase |

**A limit above 128 KiB.** The filter keeps 128 KiB of a body in memory unless `SecRequestBodyInMemoryLimit` says otherwise, and cannot write the rest to a disk. With `requestBodyLimitKb: 10240` and without that directive it logged `Failed to write request body`, and in `block` a larger body passed without inspection. With `SecRequestBodyInMemoryLimit` equal to the limit, and the buffer at twice the limit, 5 requests each: 9 MiB clean 200 and whole, 9 MiB with an attack 403, 12 MiB 200 in `detect` and 413 in `block`.

**Body reading off for a path.** The rule on `/v2/`, `git-upload-pack`, `git-receive-pack` and `/info/lfs/` with `ctl:requestBodyAccess=Off`: an upload of 20 MiB to a registry path, with a length and chunked, and 5 MiB to a Git path arrive whole, also with a buffer of 32 KiB. The Git path itself matches the rules 920420 and 930130, so in `block` every Git push would be refused: this chain has to stay in `detect`. The Composition now reads no body at all in this chain.

**Secrets outside the sign-in form** (third measurement). The second one covered forms and three calls of the admin API. JSON sign-ins of applications, writes to a secret store, and a save of the mail password, a provider's secret or a directory's credential were still judged. They were refused in `block` where the value looked like an attack, and the value stood in the log. The list is now by path, method and field, and is in point 9 of ADR-0050. After it: each listed request passes and leaves no text of the secret in the log; the same value in a field that is not listed is judged and can stand in the log.

**The TLS name and the host disagree** (third measurement). Envoy chooses the chain by the TLS name. A request with the TLS name of the registry or Git host and the `Host` of the sign-in host went through the watched chain and was not refused. With Envoy's access filter first in that chain it is refused with 403, also when the firewall's filter has crashed.

**A host that is not well formed** (fourth measurement, the rendered Composition). Cilium's route table takes `<host>:*`, so Envoy routes a host with a malformed port to the same application, while a rule for the exact host does not match it: the mode of the object applied. Envoy's access filter is now first in all three chains and lets only `[A-Za-z0-9._-]+(:[0-9]*)?` pass.

| Request | before | after |
|---|---|---|
| attack on the sign-in host, six malformed ports, on 443, on 443 with the TLS name of another watched host, and on 80, each over HTTP/1.1 and HTTP/2 | 200 | refused |
| the same through the chain of the registry and Git hosts | 200 | 403 |
| clean request to the sign-in host, with and without `:443`; the Git and registry hosts | 200 | 200 |
| 246 ordinary requests of a user and an administrator | none refused | none refused |
| an IPv6 address as host | no route | refused, on purpose |

**Three more places for a secret** (fourth measurement). A Git or registry password in a body over plain HTTP, `subject_token` in a token exchange, and the secrets in the import of a realm were judged, and stood in the log where they looked like an attack. After the change none is refused and none leaves its text in the log.

**Chains, certificates and memory.**

| Configuration | MiB resident, 2 worker threads | 4 worker threads |
|---|---|---|
| no filter | 49 | 49 |
| one chain | 380 | 438 |
| two chains, one virtual machine id | 407 | 491 |
| two chains, two virtual machine ids | 496 | 616 |
| three chains, one virtual machine id | 449 | 538 |

- An exact name in one chain wins over a wildcard in another: the registry and Git hosts reach their own chain, every other host the main one.
- One chain with three certificates: each name got the certificate of its own zone. With one certificate absent, only the names of that zone got a wrong certificate, all others went on; when it arrived it was used without a change of the listener.
- A name outside all zones: the TLS handshake is refused.
- The sign-in host in `block`: an attack 403, the same attack on every other host 200 with its log line.

**HTTP/2.** With `h2` offered, a clean request and an attack get the same answers over HTTP/2 as over HTTP/1.1, in both chains.

**How the filter takes its configuration.** The Composition handed the directives to the filter as a `google.protobuf.Struct`. The shipped filter answers `Failed to parse plugin configuration: invalid json`, and Envoy rejects the listener: no front would ever have come up from it. The same directives as JSON text in a `google.protobuf.StringValue` are read: a clean request 200, an attack 403.

**The corrected Composition as a whole.** The Composition of build step 2 of ADR-0050, rendered by the function package the platform pins (two zones, level 1, `mode: detect`, the sign-in host in `block`), its listeners given to the same Envoy. Resident memory 409 to 422 MiB.

| Request | Answer |
|---|---|
| sign-in host, clean | 200 |
| sign-in host, attack in the address | 403 |
| sign-in host, attack in the body | 403 |
| sign-in host, body over the limit | 413 |
| application host, attack | 200, one log line |
| application host, body of 300 KB, with a length and chunked | 200, the whole body arrived |
| host of the second zone | 200 |
| registry host, attack | 200 |
| registry layer and Git pack of 30 MB | 200, the whole body arrived |
| plain HTTP, sign-in host, attack | 403 |

# ARSVP

The server side of ARSVP, a browser extension that shows a web page as an adaptive reading stream, word for word. The extension cleans up most pages by itself. Where it cannot tell the article from the menus and adverts around it, it sends the title, the address without the part after `?`, and the first 300 characters of each block here. The backend asks a language model which blocks are clutter, headings or captions, and answers with their numbers. It never returns text, so the author's words cannot change.

- **Role:** Application Blueprint, one per Organization. It is not part of the control plane.
- **Model:** [the architecture](../../docs/ARCHITECTURE.md) and [the contract of model calls](../../docs/contracts/model-contract.md). This folder holds the card and the chart; the program is built elsewhere, and its image is not published yet.
- **Model calls:** through Axon (`bp-axon`), by the platform's model gateway, with this Application's own key.

## Settings

| Setting | Default | Meaning |
|---|---|---|
| `modelKey.enabled` | `false` | mounts the model gateway's key. While it is off, no page is sent to a model, and the extension keeps its own clean-up |
| `modelKey.name` | `arsvp` | the name under which a sovereign-admin issued the key. A change starts the Pod anew, so have the new key issued first: without it there is no running Pod while the upgrade is tried and rolled back |
| `model.alias` | `agent-fast` | the model gateway's name for the model |
| `limits.pagesPerDay` | 20 | pages per reader and day that are sent to the model |

These are all that an Organization can set. Everything else exists in the chart only. `global.imageRegistry`, `identity` and `extensionIDs` decide whose image runs, and in which realm the platform registers a sign-in client for which extension; `openbao`, `telemetry` and `networkPolicy` decide where the key is read and what the Pod may reach. No install through the platform can set them today, not even one by a sovereign-admin, because every install is checked against the same form. The readers' realm needs no setting: the platform writes it (`openova.identity`).

## The order of a first install

1. Install it. Without a realm it refuses every page; without a key it sends none to a model. In both cases it runs, and its function test **passes** and says in its last line what is missing: a green test alone does not show that a reader is served.
2. A sovereign-admin issues the model key (`POST /api/v1/organizations/{id}/model-keys` with `{"name": "arsvp"}`); then `modelKey.enabled` is switched on. Not the other way round: a Pod waits for a key that does not exist.
3. Sign-in comes with the install. The platform writes the realm of the Organization's users into the Application: the platform's own realm for an internal Organization, the Organization's own realm for a customer once that realm is ready. The chart then asks `bp-sso-bridge` by the ConfigMap `<release>-sso-registration` for the extension's client in that realm. While a customer has no realm of its own (it is not ready, or realms per Organization are off), the platform names none, there is no sign-in, and every page is refused; the condition `IdentityValues` on the Application says why. A refusal, also of an id that the bridge keeps for itself (`agenity-*`, `*-broker`), is an Event `AppRegistrationRefused` on that ConfigMap; a realm that does not exist is only a line in the bridge's log. The client is public, so there is no secret to wait for, and `fullScopeAllowed` is false: a token carries no right of the reader in the realm. The chart itself refuses only the realm `master`.
4. After that, a reader opens the extension's options, enters the address of the Application, allows the browser's question about two sites (this Application and the sign-in host) and signs in.

## Operation

- **Data:** none is stored. The daily counts, and the answers for pages that were opened lately (block numbers under a hash of the page), live in the memory of the Pod; a restart clears them. The model gateway passes the start of each block on to the model.
- **Backup:** nothing to save.
- **Scaling:** one Pod, on purpose: the limits are counted in its memory. One model call runs at a time; the function test makes one of its own beside it, and repeats it at most every five minutes until it passes, for seven days at the longest.
- **Regions:** one region (`singleton`).
- **Logs:** one JSON line per page with status, time and token counts. No address, title, text or reader. While the collector does not answer, repeated warnings `OpenTelemetry`.
- **Traces and metrics:** over OTLP to the cluster's OpenTelemetry Collector (`telemetry.endpoint`; empty: none). They hold numbers and fixed words, never a page or its reader. While the collector does not answer, they are dropped and pages are served as before.
- **Outgoing calls:** the realm's signing keys at Keycloak, the model gateway, and the OpenTelemetry Collector. `chart/templates/networkpolicy.yaml` opens these three, DNS, and the backend itself for the function test. A fence around the Organization's namespace is stronger than this policy: where it closes the way to the collector, there are no traces and metrics, and pages are served all the same.

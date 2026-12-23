# Publishing an application on OpenOva: the Blueprint guide

This guide takes an application you already have as a container image and makes it an item of the
OpenOva catalog. You need to know Kubernetes and Helm. You do not need to know this repository.

It describes what the code does today. What does not work yet is in
[part 13](#13-what-is-not-possible-yet) and is not described elsewhere as if it did.
Terms are explained at first use; the full list is the [glossary](GLOSSARY.md).

**Contents**

1. [What you get](#1-what-you-get)
2. [What the catalog already gives your application](#2-what-the-catalog-already-gives-your-application)
3. [The folder of a Blueprint](#3-the-folder-of-a-blueprint)
4. [The card, field by field](#4-the-card-field-by-field)
5. [Declaring dependencies](#5-declaring-dependencies)
6. [The chart](#6-the-chart)
7. [The order form](#7-the-order-form)
8. [Tests](#8-tests)
9. [Publishing](#9-publishing)
10. [Life after publishing](#10-life-after-publishing)
11. [A complete worked example](#11-a-complete-worked-example)
12. [The checklist, and what gets refused](#12-the-checklist-and-what-gets-refused)
13. [What is not possible yet](#13-what-is-not-possible-yet)

---

## 1. What you get

- A **Sovereign** is one deployed OpenOva platform. It hosts **Organizations**, and an Organization
  runs **Applications**.
- A **Blueprint** is what an Application is installed from: one folder with a **card**
  (`blueprint.yaml`, what the catalog knows about it) and a **Helm chart** (what is installed).
- Your card declares what the application needs: a database, a bucket. The platform creates each one,
  or reuses one the Organization has, and mounts its address and password into your pods as files.
- You bring no database chart, no password, no certificate and no Ingress.
- The same Blueprint installs on every Sovereign, also after a Sovereign has cut itself off from the
  public registries.

The path has five steps:

1. Create the files of the [worked example](#11-a-complete-worked-example) in `products/<name>/` and make
   them yours.
2. Declare what you need in the card ([part 5](#5-declaring-dependencies)).
3. Run the checks in your clone ([part 12](#12-the-checklist-and-what-gets-refused)).
4. Open the pull request ([part 9](#9-publishing)).
5. A maintainer merges it and cuts a release. Sovereigns that take the release have your item in their
   catalog.

**Tools.** `git`, `bash`, `python3` with PyYAML and `jsonschema` (`pip install pyyaml jsonschema`),
`helm` 3, `yq` version 4 (the Go one) and Go. Every command in this guide runs from the root of a clone:

```bash
git clone https://github.com/openova-io/openova.git
cd openova
```

You need no cluster for anything up to the pull request.

**Not a member of the project?** Fork the repository on GitHub and keep the clone above. `origin` must stay
the main repository, because the checks compare your change with `origin/main`. Push to your fork:

```bash
git remote add fork https://github.com/<you>/openova.git
git push fork <branch>
```

What you can do yourself and what a maintainer does stands in [who can do what today](#who-can-do-what-today).

---

## 2. What the catalog already gives your application

`<alias>` is the name you choose in your card. `<ns>` is the namespace of the Organization, which is
where your pods run.

| You need | Catalog item | How you ask | What your pod receives | A Blueprint that does it |
|---|---|---|---|---|
| PostgreSQL | [`bp-postgres`](../platform/postgres/blueprint.yaml), or the cloud's managed one where it is offered | card: `requires` with `capability: postgres` | files in `/bindings/<alias>/`: `host`, `port`, `database`, `username`, `password`, `sslmode`, `ca.crt`, `type`, `provider` | [cortex](../products/cortex/blueprint.yaml) |
| Files and objects (S3) | [`bp-object-bucket`](../platform/object-bucket/blueprint.yaml), or the cloud's managed one | card: `requires` with `capability: object-storage` | files in `/bindings/<alias>/`: `endpoint`, `region`, `bucket`, `path-style`, `access-key-id`, `secret-access-key`, `ca.crt`, `type`, `provider` | [cortex](../products/cortex/blueprint.yaml) |
| Sign-in (OpenID Connect) | the Keycloak realm the platform names ([it may name none](#sign-in)) | chart: one labelled ConfigMap | issuer address in `.Values.openova.identity.issuerURL`; the client ID is the one you chose | [the example](#11-a-complete-worked-example); with a client secret: [langfuse](../platform/langfuse/chart/templates/sso-externalsecret.yaml) |
| Sign-in for an application that has none | the same realm, behind an `oauth2-proxy` you carry in your chart | chart: gate Deployment plus route | the user in request headers | [agenity](../products/agenity/chart/templates/oidc-gate.yaml) (set for the realm `sovereign`) |
| Language models | [the model gateway](../platform/model-gateway/README.md) | a sovereign-admin issues a key; your chart mounts it | a file with the key; the OpenAI-compatible address `http://model-gateway.model-gateway.svc.cluster.local:8080/v1` | [cortex](../products/cortex/chart/values.yaml) |
| A password only your application knows | [secrets-lib](../platform/secrets-lib) and OpenBao, the platform's secret store | chart: `generatedSecrets` | a mounted file | [part 5](#a-secret-that-only-your-application-needs) |
| A key of an outside service | OpenBao | a sovereign-admin stores it; your chart mounts it | a mounted file | [cortex](../products/cortex/chart/templates/workload.yaml) |
| An address with TLS | Cilium Gateway | card: `endpoints`; chart: `HTTPRoute` | the host name in `.Values.openova.endpoints` | [the example](#11-a-complete-worked-example) |
| Logs | the platform's collector | nothing: write JSON lines to standard output | | |
| Traces and metrics | [OpenTelemetry Collector](../platform/opentelemetry) | chart: OTLP over gRPC to `opentelemetry-opentelemetry-collector.opentelemetry.svc.cluster.local:4317`, plus an egress rule | | [part 5](#calls-that-leave-the-organization) |
| Scheduled jobs | Kubernetes | chart: a `CronJob` (name at most 52 characters; times are UTC) | | [cortex](../products/cortex/chart/templates/cronjob-sync.yaml) |
| Horizontal scaling | Kubernetes | chart: a `HorizontalPodAutoscaler` | | [part 6](#scaling) |

**Listed, but ordered separately.** [`bp-temporal`](../platform/temporal/blueprint.yaml) (workflows)
and [`bp-livekit`](../platform/livekit/blueprint.yaml) (audio and video) are catalog items, but no
capability: the Organization installs them as Applications of their own, and you give their address to
your application as a setting.

**No catalog answer today.** A cache of your own (Valkey), a message broker account (NATS), Kafka, a
document database, a graph database, outgoing mail and payments cannot be declared.
[ARCHITECTURE.md](ARCHITECTURE.md) lists Valkey, FerretDB, Kafka and others as Application Blueprints: that
is the target. Today no Application can order one through `requires`. See
[part 13](#13-what-is-not-possible-yet) for what to do instead.

---

## 3. The folder of a Blueprint

An application goes to `products/<name>/`. (`platform/<name>/` holds one folder per upstream
component of the platform itself.) The Blueprint is named `bp-<name>`, and so is its chart.

```
products/acme-notes/
  blueprint.yaml                        the card
  README.md                             what it is and how it is operated
  chart/
    Chart.yaml                          name bp-acme-notes, the version, two annotations
    values.yaml                         every default
    ci/render-values.yaml               values of one bound install, for the tests
    templates/                          what is installed
    templates/tests/function-test.yaml  proves the installed application works
    tests/*.sh                          chart tests; CI runs every file
```

| File | Needed | Read by |
|---|---|---|
| `blueprint.yaml` | yes | catalog, install form, controller. Helm never reads it |
| `chart/Chart.yaml` | yes | Helm and the release. `name` and `version` equal the card's |
| `chart/values.yaml` | yes | Helm. The chart must render with these values alone |
| `chart/templates/tests/function-test.yaml` | yes for a new chart | `helm test`, [part 8](#8-tests) |
| `chart/tests/*.sh` | when the chart has a switch or a condition | the check round of the pull request |
| `README.md` | yes | people |

The README answers five questions: what it is, its role (Application or part of the platform), where
the model is described (a link), its settings, and how it is operated (data, backup, scaling, regions).

**Files outside the folder that change in the same pull request.** Three commands write most of them:

```bash
python3 scripts/generate-catalog.py
python3 scripts/generators/components.py
python3 scripts/check-service-model.py --write-baseline
```

| File | Who writes it |
|---|---|
| [`products/catalyst/chart/templates/catalog-seed/blueprints.yaml`](../products/catalyst/chart/templates/catalog-seed/blueprints.yaml) | `generate-catalog.py`, from your card |
| `products/catalyst/bootstrap/api/internal/catalog/blueprints.json` and `products/catalyst/bootstrap/ui/src/shared/constants/catalog.generated.ts` | `generate-catalog.py` |
| [`docs/generated/components.md`](generated/components.md) | `components.py` |
| [`scripts/service-model-baseline.yaml`](../scripts/service-model-baseline.yaml) | `check-service-model.py --write-baseline` |
| [`scripts/upstream-literals-baseline.txt`](../scripts/upstream-literals-baseline.txt) | you: `charts=` goes up by one for the new catalog entry |
| [`scripts/expected-unpublished-catalog-seed-pins.yaml`](../scripts/expected-unpublished-catalog-seed-pins.yaml) | you: the chart has no published version yet |
| [`scripts/network-guards-exceptions.tsv`](../scripts/network-guards-exceptions.tsv) | you, only if the chart has a `NetworkPolicy` |

---

## 4. The card, field by field

The schema is [`platform/_schemas/blueprint.schema.json`](../platform/_schemas/blueprint.schema.json).
Check your card with:

```bash
python3 scripts/check-blueprint-schema.py
python3 -c 'import json,sys,yaml,jsonschema; s=json.load(open("platform/_schemas/blueprint-topology.json")); d=yaml.safe_load(open(sys.argv[1])); e=[*jsonschema.Draft202012Validator(s).iter_errors(d)]; [print("/".join(map(str,x.absolute_path)), x.message) for x in e]; sys.exit(bool(e))' products/<name>/blueprint.yaml
```

**Two schemas read a card.** The second command checks it against
[`blueprint-topology.json`](../platform/_schemas/blueprint-topology.json), and prints nothing when all is
well. There the `endpoints` and `multiInstance` blocks are closed: a field that is not in the tables here
is refused.

A break reads `check-blueprint-schema: <file>: <path>: <message>`. Elsewhere in the card
a **misspelled key passes silently**, so compare your keys with the tables below. The fields `provides`,
`shareable` and `contextSchema` belong to Blueprints that offer something to others, such as a database;
an application leaves them out.

### Required fields

| Field | Value | Notes |
|---|---|---|
| `apiVersion` | `catalyst.openova.io/v1` | `v1alpha1` is refused |
| `kind` | `Blueprint` | |
| `metadata.name` | `bp-<folder name>` | lower case, digits and dashes |
| `spec.version` | exact semver, for example `0.1.0` | equal to `version` in `Chart.yaml`. You set it once; see [part 9](#who-sets-the-version) |
| `spec.class` | `application`, `ai-service`, `data-service`, `network-security-service`, `infrastructure`, `platform-component` | an end-user application is `application`. `platform-component` cannot be installed by an Organization |
| `spec.lifecycle` | `experimental`, `supported`, `deprecated` | start with `experimental`. `supported` needs a passing acceptance record ([`platform/_catalog/gate-record.yaml`](../platform/_catalog/gate-record.yaml)). A deprecated Blueprint cannot be installed anew |
| `spec.visibility` | `listed`, `unlisted`, `private` | `listed` shows it in the sovereign-admin catalog. Do not use `private`: nothing enforces it |
| `spec.card.title` | text | the name on the tile |
| `spec.topology.supported` | list of `singleton`, `active-active`, `active-hot-standby`, `active-passive` | what your application really can do. Start with `singleton` |
| `spec.topology.defaults.single-region`, `.multi-region` | one of the supported ones | both keys are needed |

### Optional fields

| Field | What it does |
|---|---|
| `card.summary`, `tagline`, `description`, `tags`, `license`, `documentation`, `docs`, `screenshots` | texts and links of the tile and the detail page |
| `card.icon` | a URL, a `data:` URI, or a path with a slash |
| `owner.team`, `owner.contact` | who answers questions |
| `requires[]` | needed capabilities, at most 8: `capability`, `contract`, `alias`, `optional`. [Part 5](#5-declaring-dependencies) |
| `endpoints[]` | addresses, at most 16. See below |
| `sso` | sign-in: `realm` (required inside `sso`; `'{{.OrgSlug}}'` for an Application), `protocolMapper`, `groupsClaim`. It describes; the client itself comes from [your chart](#sign-in) |
| `configSchema` | the order form. [Part 7](#7-the-order-form) |
| `manifests.chart` | the chart name; default is the Blueprint's name |
| `manifests.values` | fixed values for every install. A person's parameters win over them |
| `multiInstance` | `enabled: true` allows several Applications of this Blueprint in one Organization, `maxPerOrg` limits them (0 = no limit). Without it a second install is refused. With it, put `{{.AppName}}` in every host name |
| `placementSchema` | the placements a person may pick: `modes`, `default`, `minRegions`, `maxRegions`. Without `modes` only `singleton` can be ordered |
| `topology.perTopology` | per topology: clusters, roles, replication and switch-over. Copy from a Blueprint that has it, for example [postgres](../platform/postgres/blueprint.yaml) |
| `regionLocalVolumes[]` | one entry per volume that lives in one region only: `name`, `template`, `mountPath`, `contents`, `replication`. Required once you have such a volume |
| `storefront` | sells it in the marketplace; needs `lifecycle: supported` |
| `depends[]` | shown in the catalog only. Nothing is installed because of it. Use `requires` |

`rotation`, `observability`, `outputs` and `upgrades.from` are accepted, but nothing acts on them: leave
them out. `card.category`, `card.family`, `spec.source`, `backingServices`, `placementCapability` and
`producesInstances` are refused.

### An endpoint

| Field | Value |
|---|---|
| `name` | short name, unique in the card |
| `hostnameTemplate` | text with `{{.OrgDomain}}` (domain of the Organization), `{{.AppName}}`, `{{.OrgSlug}}` or `{{.SovereignFQDN}}`. No check reports an unknown token. It shows only after the install: the endpoint is `Unresolved`, reason `hostname-unresolved` |
| `port` | a number, not a string |
| `protocol` | `https`, `http`, `grpc`, `tcp`, `udp` |
| `tls` | `true` for a web address |
| `visibility` | `public`, `private`, `internal` |
| `launchDefault` | `true` on the one the console opens |
| `ssoEnabled`, `ssoInitPath` | whether a person signs in, and the path that starts it |

There is no field for a health path. The platform asks `/` to see whether the application can be reached, so
answer `/` with a 2xx also to someone who has not signed in: a start page, not a redirect loop or a 401

### One whole card, with comments

This is the card of the worked example. It passes both schemas.

```yaml
# The card of the Blueprint. The catalog, the install form and the controller
# read this file; Helm does not.
apiVersion: catalyst.openova.io/v1
kind: Blueprint
metadata:
  # bp-<folder name>. The chart in chart/Chart.yaml has the same name.
  name: bp-acme-notes
spec:
  # Exact semver, equal to `version` in chart/Chart.yaml. You set the first
  # version; every later one is written by the release.
  version: 0.1.0
  # What the Blueprint is. An end-user application is `application`.
  class: application
  # A new Blueprint starts as `experimental`.
  lifecycle: experimental
  # `listed` shows it in the catalog, `unlisted` hides it.
  visibility: listed

  # What a person sees on the tile.
  card:
    title: Acme Notes
    summary: Shared notes with attachments for one Organization.
    description: >-
      Acme Notes keeps short notes and their attachments. Notes live in a
      PostgreSQL database, attachments in an S3 bucket, and people sign in with
      the account they already have in their Organization.
    license: Apache-2.0
    tags: [notes, collaboration]

  # Who answers questions about it.
  owner:
    team: acme
    contact: notes@example.org

  # Where it may run. This one runs in one region, also on a Sovereign that
  # has several.
  topology:
    supported: [singleton]
    defaults:
      single-region: singleton
      multi-region: singleton

  # What it needs from the catalog. Each entry becomes one mounted folder,
  # /bindings/<alias>, in the pods.
  requires:
    - capability: postgres
      contract: v1
      alias: db
    - capability: object-storage
      contract: v1
      alias: files

  # The chart that installs it.
  manifests:
    chart: bp-acme-notes

  # The addresses it answers on. The platform fills in the host name.
  endpoints:
    - name: ui
      hostnameTemplate: 'notes.{{.OrgDomain}}'
      port: 443
      protocol: https
      tls: true
      visibility: public
      launchDefault: true
      ssoEnabled: true

  # Sign-in happens in the realm of the Organization.
  sso:
    realm: '{{.OrgSlug}}'
    protocolMapper: oidc

  # The order form, and the only values a person may set.
  configSchema:
    type: object
    additionalProperties: false
    properties:
      notes:
        type: object
        title: Notes
        additionalProperties: false
        properties:
          maxUploadMiB:
            type: integer
            title: Largest attachment (MiB)
            description: An upload above this size is refused.
            minimum: 1
            maximum: 512
            default: 25
      # Not for people: the controller writes this one. A closed schema must
      # name it, otherwise the install is refused.
      bindings:
        type: object
        description: Written by the application controller from the bound capabilities.
        x-catalyst-ui-hint: hidden
```

---

## 5. Declaring dependencies

### How it works

A **capability** is a kind of service with a fixed set of files, called its **contract**. There are two
today: [`postgres`](../platform/_capabilities/postgres.yaml) and
[`object-storage`](../platform/_capabilities/object-storage.yaml), both `v1`.

```yaml
spec:
  requires:
    - capability: postgres
      contract: v1
      alias: db              # you choose it; it names the folder /bindings/db
    - capability: object-storage
      contract: v1
      alias: files
      optional: true         # the application also runs without it
```

What happens when a person installs your Blueprint:

1. The install dialog of the sovereign-admin console shows one choice per alias: create a new one
   (default), or reuse one that this Organization already has.
2. One commit writes your Application and, for a new database, a second Application named
   `<your application>-<alias>`. A bucket is made in the one object store of the region and gets no
   Application of its own.
3. The platform creates the database or bucket with a user of its own and stores the access data in
   OpenBao.
4. The controller writes one entry per alias into your chart's values:

```yaml
bindings:
  db:
    capability: postgres
    contract: v1
    path: mounted/data/acme/shared/binding-db/e1   # where the entries lie in OpenBao
    mountPath: /bindings/db                         # where your pod expects them
```

5. Your chart turns that entry into a `SecretProviderClass` and a volume. No Kubernetes Secret is
   involved.

**Only one route binds.** Dependencies are created by the console dialog and by
`POST /catalyst/v1/apps/instances`. That request names each alias:

```json
{"blueprint": "bp-acme-notes", "org": "acme", "name": "notes", "topology": "singleton",
 "backing": [
   {"capability": "postgres", "alias": "db", "mode": "create"},
   {"capability": "object-storage", "alias": "files", "mode": "create"}
 ]}
```

If a required alias is missing there, the answer is `422 requirement-missing`. The older
`.../applications` routes install **without** bindings and without a warning. So your chart must
render without `bindings` too; the example then renders no workload.

### The files

| `postgres` | | `object-storage` | |
|---|---|---|---|
| `host`, `port` | address | `endpoint` | full address of the S3 service |
| `database` | database name | `bucket`, `region` | |
| `username`, `password` | | `access-key-id`, `secret-access-key` | |
| `sslmode` | as in a PostgreSQL address | `path-style` | whether the bucket goes in the path |
| `ca.crt` | certificate authority; may be empty | `ca.crt` | the same |
| `type`, `provider` | which kind, and who provides it | `type`, `provider` | the same |

There is no ready connection address. Your service builds it.

### Mounting them

The chart renders one `SecretProviderClass` per binding. This one template serves every alias; the
helper `notes.bindings` is in [part 11](#charttemplates_helperstpl).

```yaml
{{- /* One class per binding: which entries of OpenBao become which files. */}}
{{- range include "notes.bindings" . | fromJsonArray }}
---
apiVersion: secrets-store.csi.x-k8s.io/v1
kind: SecretProviderClass
metadata:
  name: {{ $.Release.Name }}-{{ .alias }}
  namespace: {{ $.Release.Namespace }}
  labels: {{- include "notes.labels" $ | nindent 4 }}
spec:
  provider: openbao
  parameters:
    openbaoAddress: {{ $.Values.openbao.addr | quote }}
    roleName: {{ $.Values.openbao.role | quote }}
    audience: openbao
    objects: |
      {{- $path := .path }}
      {{- range .keys }}
      - objectName: {{ . | quote }}
        secretPath: {{ $path | quote }}
        secretKey: {{ . | quote }}
      {{- end }}
{{- end }}
```

The pod mounts it with a CSI volume (`driver: secrets-store.csi.k8s.io`, `readOnly: true`,
`secretProviderClass: <release>-<alias>`).

### What your service must do itself

1. **Build the address from the files,** and escape the password: it may hold `@` or `/`.
2. **Wait.** The database may start after your pod. Until the files are there Kubernetes does not start
   the container; after that, the first connections may still fail.
3. **Retry with a growing, partly random pause.** Do not exit at the first failure.
4. **Be alive but not ready while waiting:** `/healthz` answers 200, `/readyz` answers 503.
5. **Create your own tables.** You receive an empty database.

You cannot choose the name of the database or of the bucket: read it from the file. In Go, with the standard
library only:

```go
// Package binding reads what the platform mounts under /bindings/<alias>.
package binding

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PostgresURL builds the connection address from the files of a postgres
// binding. url.UserPassword escapes characters such as @ and / in the password.
func PostgresURL(dir string) (string, error) {
	value := map[string]string{}
	for _, name := range []string{"host", "port", "database", "username", "password", "sslmode", "ca.crt"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return "", fmt.Errorf("binding %s: %w", dir, err)
		}
		value[name] = strings.TrimSpace(string(raw))
	}
	query := url.Values{"sslmode": {value["sslmode"]}}
	if value["ca.crt"] != "" { // the file may be empty
		query.Set("sslrootcert", filepath.Join(dir, "ca.crt"))
	}
	address := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(value["username"], value["password"]),
		Host:     net.JoinHostPort(value["host"], value["port"]),
		Path:     "/" + value["database"],
		RawQuery: query.Encode(),
	}
	return address.String(), nil
}

// Retry calls try until it succeeds or ctx ends. The wait doubles from 500 ms
// to 30 s, and half of it is random, so that replicas do not knock together.
func Retry(ctx context.Context, try func(context.Context) error) error {
	wait := 500 * time.Millisecond
	for {
		err := try(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w; last error: %w", ctx.Err(), err)
		case <-time.After(wait/2 + rand.N(wait/2)):
		}
		wait = min(2*wait, 30*time.Second)
	}
}
```

### Sign-in

Sign-in goes through Keycloak, in a **realm**: a closed set of users and clients.

| Organization | Realm |
|---|---|
| of the kind `internal` | `sovereign`, the realm of the whole Sovereign, shared by all of these |
| any other | a realm of its own, only where the sovereign-admin has switched that on (`controllers.organization.perOrgRealmEnabled`, off by default) |

The platform passes `openova.identity` to your chart with `realm`, `issuerURL` and, for an internal
Organization, `idpHint`. **When there is no realm it passes nothing, and no client is created.** The
condition `IdentityValues` in the status of the Application names the reason. Your chart must cope with
that: the example then renders no public route, so it is never open without sign-in.

Your chart asks for a client in the realm with a ConfigMap that carries the label
`sso.openova.io/app-registration`. The platform's
[sign-in bridge](../platform/sso-bridge) finds the label and creates the client.

```yaml
{{- /* Asks the platform for a sign-in client in the realm it named.
       The label is what the platform looks for. The client is public and uses
       PKCE, so there is no client secret anywhere. */}}
{{- $host := include "notes.host" . }}
{{- $realm := include "notes.realm" . }}
{{- $client := include "notes.clientID" . }}
{{- if and (include "notes.bindings" . | fromJsonArray) $realm $host }}
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-sso-registration
  namespace: {{ .Release.Namespace }}
  labels:
    {{- include "notes.labels" . | nindent 4 }}
    sso.openova.io/app-registration: acme-notes
data:
  realm: {{ $realm | quote }}
  client.json: |
    {{- dict "clientId" $client "name" (printf "Acme Notes (%s)" $realm)
      "enabled" true "publicClient" true "standardFlowEnabled" true
      "directAccessGrantsEnabled" false "implicitFlowEnabled" false "serviceAccountsEnabled" false
      "redirectUris" (list (printf "https://%s/auth/callback" $host))
      "webOrigins" (list (printf "https://%s" $host))
      "attributes" (dict "pkce.code.challenge.method" "S256")
      "defaultClientScopes" (list "basic" "web-origins" "profile" "email" "groups")
      "protocolMappers" (list (dict "name" "acme-notes-audience" "protocol" "openid-connect"
        "protocolMapper" "oidc-audience-mapper"
        "config" (dict "included.client.audience" $client "id.token.claim" "true" "access.token.claim" "true")))
    | toPrettyJson | nindent 4 }}
{{- end }}
```

Your service gets the issuer from `.Values.openova.identity.issuerURL` and uses the authorization code
flow with PKCE. This is a public client: there is no secret to store. Prefer it. Three rules:

- **One client ID per install.** Two installs in one realm with the same client ID overwrite each other's
  client. The example builds it from the namespace and the release name.
- **Read the user from the ID token.** The access token holds the user's ID (`sub`) only with the scope
  `basic`. Do not rely on `groups` in the realm of an Organization.
- **Signing in is not permission.** Everybody in the realm can get a token. Your application keeps its own list
  of who may do what.

If your software can only work with a client secret, set `"publicClient" false`. The bridge then stores
the secret in OpenBao, and this object fetches it. It produces a Kubernetes Secret, which is an
exception to the rule that secrets are files and needs an entry in the register that
`bash scripts/check-secret-object-register.sh` checks:

```yaml
{{- $realm := dig "openova" "identity" "realm" "" (.Values | toJson | fromJson) }}
{{- if $realm }}
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: {{ .Release.Name }}-sso-client
  namespace: {{ .Release.Namespace }}
spec:
  refreshInterval: 1h
  secretStoreRef:
    kind: ClusterSecretStore
    name: vault-region1
  target:
    name: {{ .Release.Name }}-sso-client
    creationPolicy: Owner
  data:
    - secretKey: client_secret
      remoteRef:
        key: sso/{{ $realm }}/{{ .Release.Namespace }}-{{ .Release.Name }}
        property: client_secret
{{- end }}
```

If your software has no sign-in at all, put `oauth2-proxy` in front of it, as
[agenity](../products/agenity/chart/templates/oidc-gate.yaml) does. (That chart is set for
the realm `sovereign`; take the realm from `openova.identity` instead.) The public route then points at the
proxy, never at the application.

### Language models

Call the model gateway, never a provider and never a model server directly:

- Address: `http://model-gateway.model-gateway.svc.cluster.local:8080/v1`, with
  `Authorization: Bearer <key>`.
- Calls: `/chat/completions`, `/embeddings`, `/rerank`, `/audio/transcriptions`, and `GET /models`.
  The form is OpenAI's. Anthropic's `/v1/messages` is not offered.
- The model name is an alias that the sovereign-admin set up. Make it a setting; do not hard-code it.
- The key is not part of the install. A sovereign-admin issues it
  (`POST /api/v1/organizations/{id}/model-keys` with `{"name": "notes"}`), and it lies at
  `mounted/data/<ns>/shared/model-key-notes/e1`, entry `key`.

A pod waits for a file that does not exist yet. So put this mount behind a value that is off by default,
and let the application run without models until it is switched on. The whole contract:
[model-contract.md](contracts/model-contract.md).

### A key of an outside service

For a mail provider or a payment provider, a sovereign-admin stores the value with
`PUT /api/v1/organizations/{org}/applications/{app}/credentials/{name}`. It lies at
`mounted/data/<org>/shared/user-<name>/e1`, entry `value`. Both kinds of key are mounted the same way:

```yaml
apiVersion: secrets-store.csi.x-k8s.io/v1
kind: SecretProviderClass
metadata:
  name: {{ .Release.Name }}-keys
  namespace: {{ .Release.Namespace }}
spec:
  provider: openbao
  parameters:
    openbaoAddress: {{ .Values.openbao.addr | quote }}
    roleName: {{ .Values.openbao.role | quote }}
    audience: openbao
    objects: |
      - objectName: "model-key"
        secretPath: {{ printf "mounted/data/%s/shared/model-key-notes/e1" .Release.Namespace | quote }}
        secretKey: "key"
      - objectName: "smtp-password"
        secretPath: {{ printf "mounted/data/%s/shared/user-smtp-password/e1" .Release.Namespace | quote }}
        secretKey: "value"
```

### A secret that only your application needs

A session key, for example. The platform makes it once on the Sovereign; it is never in the chart.
Add the library to `chart/Chart.yaml`:

```yaml
dependencies:
  - name: secrets-lib
    version: 0.1.0
    repository: file://../../../platform/secrets-lib/chart
```

Describe it in `values.yaml`:

```yaml
generatedSecrets:
  session-key:
    delivery: mounted         # a file, never a Kubernetes Secret
    epoch: 1                  # raise it to make a new value
    length: 43
    scope: sa                 # only the pods of this service account read it
    serviceAccount: acme-notes
    perRelease: true          # one value per release: <release>-session-key
```

And render it, with the class that mounts it. The entry is always called `password`:

```yaml
{{ include "openova.generatedSecrets" (dict "ctx" . "secrets" .Values.generatedSecrets "peers" (list)) }}
{{- $s := index .Values.generatedSecrets "session-key" }}
---
apiVersion: secrets-store.csi.x-k8s.io/v1
kind: SecretProviderClass
metadata:
  name: {{ .Release.Name }}-session-key
  namespace: {{ .Release.Namespace }}
spec:
  provider: openbao
  parameters:
    openbaoAddress: {{ .Values.openbao.addr | quote }}
    roleName: {{ .Values.openbao.role | quote }}
    audience: openbao
    objects: |
      - objectName: "session-key"
        secretPath: {{ printf "mounted/data/%s/sa/%s/%s-session-key/e%d" .Release.Namespace $s.serviceAccount .Release.Name (int $s.epoch) | quote }}
        secretKey: "password"
```

With a dependency in `Chart.yaml`, drop the `no-upstream` annotation and run
`bash scripts/helm-dep.sh build products/<name>/chart` before `helm template`.

### Calls that leave the Organization

An Organization's network is closed by default. Open already: your own namespace, DNS, the gateway to
your pods, OpenBao, the model gateway and the cluster API. For anything else, also the object store
and the sign-in service, your chart carries an egress rule. This one opens the collector and HTTPS on the internet:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: {{ .Release.Name }}-outside
  namespace: {{ .Release.Namespace }}
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: acme-notes
      app.kubernetes.io/instance: {{ .Release.Name }}
  policyTypes: [Egress]
  egress:
    # names
    - to:
        - namespaceSelector:
            matchLabels: {kubernetes.io/metadata.name: kube-system}
          podSelector:
            matchLabels: {k8s-app: kube-dns}
      ports:
        - {protocol: UDP, port: 53}
        - {protocol: TCP, port: 53}
    # traces and metrics
    - to:
        - namespaceSelector:
            matchLabels: {kubernetes.io/metadata.name: opentelemetry}
      ports:
        - {protocol: TCP, port: 4317}
    # HTTPS on the internet, and no private address
    - to:
        - ipBlock:
            cidr: 0.0.0.0/0
            except: [10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 169.254.0.0/16, 100.64.0.0/10, 127.0.0.0/8]
      ports:
        - {protocol: TCP, port: 443}
```

Name peers by namespace and label. The one address range allowed in practice is "the internet, without
the private ranges", as above. The object store is namespace `seaweedfs`, port 8333.

A chart with a `NetworkPolicy` needs one line in
[`scripts/network-guards-exceptions.tsv`](../scripts/network-guards-exceptions.tsv): the path, an owner
and the reason, separated by tabs. [Part 11](#the-lines-outside-the-folder) shows it.

---

## 6. The chart

It is an ordinary Helm chart. The rules below are what the platform checks. Set these once and use them
in every command:

```bash
NAME=acme-notes
CHART=products/$NAME/chart
```

**Most checks read tracked files only.** Run `git add products/$NAME` first, or a check is green because
it did not see your files.

Two kinds of enforcement appear below. A **check** runs in your clone and on the pull request. The
**cluster policy** (Kyverno) and the kubelet act at install time on the Sovereign, so nothing in your
clone reports a break.

### The chart itself

| Rule | Why | Check |
|---|---|---|
| Renders with `values.yaml` alone; no `required` on a value the platform fills | the release reads your images from that render | `helm template demo $CHART` |
| Without a chart dependency: annotation `catalyst.openova.io/no-upstream: "true"` | tells an own chart from a wrapper whose dependency was forgotten | `bash scripts/check-chart-annotations.sh $CHART/Chart.yaml` |
| Renders almost nothing by default: annotation `catalyst.openova.io/smoke-render-mode: "default-off"` | the same check refuses a render under 5 lines | the same |
| Holds only its own release's objects, and stays under 1 MiB | Helm stores the release in one object | `cd tools/guards && go run ./cmd/payload-sweep --base origin/main` |

Give the annotations check the **file**: with a folder it skips and still exits 0. Its message:

```
Hollow chart (GUARD 1)::Chart ... declares NO dependencies and is NOT annotated with catalyst.openova.io/no-upstream: "true"
```

**Wrapping an upstream chart?** Declare it under `dependencies:` in `Chart.yaml` with an exact version,
set its values under its name in `values.yaml`, add only what is missing as templates, and leave out the
`no-upstream` annotation. Example: [temporal](../platform/temporal).

```bash
bash scripts/helm-dep.sh build $CHART     # only with dependencies
helm lint $CHART
```

The pull request lints the charts under `platform/` only. For `products/`, run `helm lint` yourself.

### Images

| Rule | Why | Check |
|---|---|---|
| An exact tag or a digest, never `latest` | the same release must install the same bytes | `python3 scripts/check-chart-image-tags.py --base origin/main`; cluster policy |
| Host is `docker.io`, `quay.io`, `gcr.io`, `registry.k8s.io` or `ghcr.io` | only these are mirrored into a Sovereign | `RENDER_SWEEP=0 bash scripts/check-freshprov-image-registry.sh` |
| Every image goes through one helper that puts `global.imageRegistry` in front | an installation with its own registry sets this one value. The platform does not set it for an Application today: after the cut-over it redirects the nodes instead | none: test it, as the example does |
| `imagePullSecrets: [{name: ghcr-pull}]` on every pod | without it, `ImagePullBackOff` after the cut-over | none: test it |
| An image that is not in the default render stands in the `Chart.yaml` annotation `artifacthub.io/images` | the release mirrors only what it can find | none before the release |
| No `https://` or `oci://` address of a public registry in values | it would tie the Sovereign to the internet | `bash scripts/check-upstream-literals.sh` |
| The image exists and can be pulled without a login when the release is cut | the release turns each reference into a digest | the release: `<n> references cannot be resolved to a digest:` |

The policy's message for `latest`:

```
One or more containers reference an unpinned image (`:latest`, or no tag/digest which K8s resolves to `:latest`). Pin to an explicit non-`:latest` tag or a @sha256 digest.
```

### Secrets

| Rule | Why | Check |
|---|---|---|
| No `kind: Secret` in a template | a Secret object is readable by anyone who may list Secrets | `bash scripts/check-no-plain-secret-manifests.sh` |
| No `randAlphaNum` and the like | a new value at every render, and the value passes through Git tools | `bash scripts/check-no-chart-random-secrets.sh` |
| No `secretObjects` in a `SecretProviderClass` | it copies the file back into a Secret | `bash scripts/check-secret-delivery-lint.sh` |
| Secrets are read from mounted files, not environment variables | variables leak into logs and child processes | review |
| No `set -x` in scripts | it prints secrets into logs | `bash scripts/check-no-shell-trace.sh` |

Message: `FAIL no-chart-random-secrets: <path> has 1 finding(s) and is not in the allow-list`. The answer
is [a generated secret](#a-secret-that-only-your-application-needs). If a wrapped upstream chart makes
its own Secret, set its "existing secret" value.

### Network

| Rule | Why | Check |
|---|---|---|
| Everything is closed unless allowed; you add egress only for what you call | one broken application must not reach the others | on the cluster: a blocked call times out |
| A `NetworkPolicy` selects only your own release's pods, peers by label | addresses change | review |
| Each file with a `NetworkPolicy` has an exception line | platform-wide rules live in one policy chart | `python3 scripts/check-network-guards.py check` |

Message: `FAIL G2 <path>: 1 offences, and no baseline line`. Add the line to
`scripts/network-guards-exceptions.tsv`, not to the baseline. This also holds for a policy inside the
function test.

### Exposure

| Rule | Why | Check |
|---|---|---|
| `Service` of type `ClusterIP`. Never a NodePort, also not in a test | a node port opens a port on every node, past the gateway | `python3 scripts/check-lb-nodeport0.py`; cluster policy |
| The web address is an `HTTPRoute`, never an `Ingress` | the gateway is the one door | review |
| The route takes its host from `.Values.openova.endpoints` and its gateway from values | a fixed one gives `Accepted=False` and a 404 | your render test |
| No certificate in the chart | TLS ends at the gateway | review |

`bash scripts/check-no-nodeports.sh` renders every chart of the repository when `helm` is on the path
and takes long. Its message: `FAIL: a NodePort field/literal reappeared in repo sources (#4765):`.

### Security

The namespace enforces the Kubernetes level `baseline` and warns on `restricted`. Write for
`restricted`: no check in the clone reports a break of it.

| Set | On |
|---|---|
| `runAsNonRoot: true` and a **number** in `runAsUser` | pod. With a named user in the image and no number, the kubelet refuses to start it |
| `seccompProfile.type: RuntimeDefault` | pod |
| `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, `capabilities.drop: [ALL]` | each container |
| `emptyDir` for each path you write to | because the root file system is read-only |
| `automountServiceAccountToken: false` | unless you call the Kubernetes API |

### Sizes and probes

| Rule | Message at install |
|---|---|
| CPU and memory requests on every container, also init, side and test containers | `Every container must declare resources.requests.cpu and resources.requests.memory.` |
| `livenessProbe` and `readinessProbe` on every container of a Deployment, StatefulSet or DaemonSet | `Every container in <Kind>/<name> must declare both livenessProbe and readinessProbe.` |
| A memory limit | reported, not refused |

Both rules are cluster policy. The Organization's plan sets a quota on the namespace, so ask for what
you use. `/healthz` is for liveness and must not test the database; `/readyz` does.

### Persistence

Keep state in the database and the bucket. If you need a volume:

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: {{ .Release.Name }}-index
  namespace: {{ .Release.Namespace }}
  labels:
    openova.io/volume-scope: region-local
    openova.io/volume-name: index
  annotations:
    helm.sh/resource-policy: keep
    openova.io/volume-replication: none
spec:
  accessModes: [ReadWriteOnce]
  {{- with .Values.persistence.storageClassName }}
  storageClassName: {{ . | quote }}
  {{- end }}
  resources:
    requests:
      storage: {{ .Values.persistence.size }}
```

| Rule | Why | Check |
|---|---|---|
| `storageClassName` only when set; never `local-path` | the Sovereign's default class is the right one | `bash scripts/check-no-local-path.sh` |
| Annotation `helm.sh/resource-policy: keep` | without it the volume goes with the uninstall. It is no backup | review |
| Labels as above, and an entry of the same name under `spec.regionLocalVolumes` in the card | says what is lost when a region is lost | `bash scripts/check-region-local-volumes-declared.sh` |

### Observability

| Rule | Why | Check |
|---|---|---|
| Logs are JSON lines on standard output | the collector picks them up | review |
| Metrics and traces go out by OTLP | nothing scrapes an Application's `ServiceMonitor` today | review |
| A `ServiceMonitor` is behind a value that is `false` by default | the kind may not exist yet: `no matches for kind "ServiceMonitor" in version "monitoring.coreos.com/v1"` | `chart/tests/observability-toggle.sh`, [part 8](#a-chart-test) |
| Labels `app.kubernetes.io/name` and `app.kubernetes.io/instance` on every object | logs and policies find you by them | review |

### Scaling

| Rule | Why | Check |
|---|---|---|
| Two replicas where the software allows it, with a rollout strategy and spread constraints | a node can go away at any time | `python3 scripts/check-single-replica-rollout.py` |
| One replica only: state the strategy (`Recreate` if it holds a volume) | the default starts a second pod beside the first | the same |
| A `PodDisruptionBudget` below the replica count; none with one replica | otherwise a node can never be emptied | `python3 scripts/check-budgets-allow-drain.py --charts $CHART` |

The budget check looks at the default render only. If your budget appears only in a bound install, it
ends with exit code 2, `CANNOT JUDGE`; test the bound render yourself, as the example does.

An autoscaler belongs behind a value. When it is on, leave `replicas` out of the Deployment:

```yaml
{{- if .Values.autoscaling.enabled }}
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: {{ .Release.Name }}
  namespace: {{ .Release.Namespace }}
spec:
  scaleTargetRef:
    apiVersion: apps/v1
    kind: Deployment
    name: {{ .Release.Name }}
  minReplicas: {{ .Values.autoscaling.minReplicas }}
  maxReplicas: {{ .Values.autoscaling.maxReplicas }}
  metrics:
    - type: Resource
      resource:
        name: cpu
        target:
          type: Utilization
          averageUtilization: {{ .Values.autoscaling.cpuPercent }}
{{- end }}
```

---

## 7. The order form

`spec.configSchema` is a JSON Schema. The sovereign-admin console draws the install form from it, and the
platform validates every install against it. A wrong value is refused with
`parameters do not match Blueprint configSchema: #/<pointer>: <reason>`.

```yaml
configSchema:
  type: object
  additionalProperties: false
  properties:
    notes:
      type: object
      additionalProperties: false
      properties:
        maxUploadMiB:
          type: integer
          title: Largest upload (MiB)
          minimum: 1
          maximum: 512
          default: 25
    bindings:
      type: object
      x-catalyst-ui-hint: hidden
```

- **A property path is a value path.** `notes.maxUploadMiB` here is `.Values.notes.maxUploadMiB` there.
- **Write each default twice,** in the schema and in `values.yaml`. The form fills in defaults, an
  install through the API does not.
- **Close the schema** with `additionalProperties: false`, so that a typing error is reported. Then you
  must declare `bindings` as above, because the platform adds it.
- **Ask little.** Only what a person must decide. Replicas, resources and image names stay in
  `values.yaml`.
- `configSchema` is an object. A list passes the schema check and gives no form.
- Of the values of `x-catalyst-ui-hint`, use `hidden`. `password`, `machine-image` and
  `machine-flavor` work as well; `domain-picker`, `application-ref` and `secret-ref` are plain text
  boxes today. The hint works on nested objects, not inside lists.

**Never in values:** a password, a key or a token (parameters are stored in Git, in clear text); the
address of a database or bucket (it comes with the binding); the domain of a Sovereign; the name of a
storage class or a cloud.

---

## 8. Tests

### A chart test

A script `chart/tests/<name>.sh` renders the chart and looks at the result. CI runs every such file of a
changed chart. Exit 0 is a pass. Write one for each switch. This one proves that the `ServiceMonitor` is
off by default and can be switched on:

```bash
#!/usr/bin/env bash
# A ServiceMonitor appears only when it is asked for.
set -euo pipefail
chart="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
count() { helm template demo "$chart" "$@" | yq 'select(.kind == "ServiceMonitor") | .kind' | grep -c ServiceMonitor || true; }

[ "$(count)" = 0 ] || { echo "FAIL: a ServiceMonitor is rendered at defaults" >&2; exit 1; }
[ "$(count --set serviceMonitor.enabled=true)" = 1 ] || { echo "FAIL: the switch renders no ServiceMonitor" >&2; exit 1; }
echo "PASS: the ServiceMonitor is opt-in"
```

Do not write `helm template ... | grep -q ...` under `set -o pipefail`: `grep` ends early, `helm` fails
on the closed pipe, and the test is red by chance. Write the render to a variable or a file first.

### The function test

It is one pod that Helm runs **after** the install (`helm test`). It proves that the application does its
job, not only that a pod answers: write something and read it back, at the address a user would use.

```yaml
# Asks the service for one page through its Service and looks for known text.
apiVersion: v1
kind: Pod
metadata:
  name: {{ .Release.Name }}-function-test
  namespace: {{ .Release.Namespace }}
  annotations:
    helm.sh/hook: test
    helm.sh/hook-delete-policy: before-hook-creation,hook-succeeded
  labels:
    app.kubernetes.io/name: acme-notes
    app.kubernetes.io/instance: {{ .Release.Name }}
    app.kubernetes.io/component: function-test
    catalyst.openova.io/function-test: "true"
spec:
  restartPolicy: Never
  activeDeadlineSeconds: 300
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 65532
    seccompProfile: {type: RuntimeDefault}
  containers:
    - name: function-test
      image: docker.io/curlimages/curl:8.10.1
      command: [sh, -c]
      args:
        - |
          url=http://{{ .Release.Name }}.{{ .Release.Namespace }}.svc.cluster.local:8080/
          if ! page=$(curl --silent --show-error --fail --max-time 20 --retry 5 --retry-all-errors "$url"); then
            echo "FUNCTION-TEST fail {{ .Chart.Name }} no answer from $url"; exit 1
          fi
          case "$page" in
            *"Acme Notes"*) echo "FUNCTION-TEST pass {{ .Chart.Name }} the page has its title" ;;
            *) echo "FUNCTION-TEST fail {{ .Chart.Name }} the page has no title"; exit 1 ;;
          esac
      resources:
        requests: {cpu: 10m, memory: 32Mi}
        limits: {memory: 64Mi}
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities: {drop: [ALL]}
```

The image here is curl's own, to keep the piece short. Better is an image you ship anyway, through your image
helper, as the [worked example](#11-a-complete-worked-example) does: one image less to mirror.

This small one makes one request; the example in [part 11](#charttemplatestestsfunction-testyaml) writes
and reads back. Check the form, without a cluster:

```bash
helm template demo $CHART | python3 scripts/check-function-test.py --chart bp-$NAME --release demo
```

| Rule | What it asks |
|---|---|
| FT1 | the file renders at least one object |
| FT2, FT3 | each one has `helm.sh/hook: test` and `helm.sh/hook-delete-policy: before-hook-creation,hook-succeeded` |
| FT4 | exactly one Pod; besides it only a service account, roles, role bindings or a network policy |
| FT5, FT6 | the Pod is `<release>-function-test` with the label `catalyst.openova.io/function-test: "true"` |
| FT7, FT8 | `restartPolicy: Never`, `activeDeadlineSeconds: 300` |
| FT9, FT10 | CPU and memory requests; an exact image tag |
| FT11 | the commands hold `FUNCTION-TEST pass <chart> ` and `FUNCTION-TEST fail <chart> ` |
| FT12 | no object outside this file has the label |
| FT13 | with `--absent`: nothing is rendered when the application itself is not |

A break reads, for example, `spec.activeDeadlineSeconds is None, not 300`. If your chart renders the test
only when it is bound, pass the bound values to `helm template`, and check the default with `--absent`.
Further: use an image you ship anyway, stay inside the cluster, create no Secret, and never write `$$` in
the arguments (Kubernetes changes it). The whole contract is in the
[runbooks, section 4.5](RUNBOOKS.md#45-function-test-of-a-chart).

On a cluster: `helm test <release> --namespace <ns> --logs`. A failed test does not undo an install.

---

## 9. Publishing

### From your clone to a Sovereign

| Step | Who | What happens |
|---|---|---|
| 1. Pull request | you | the folder, the generated files and the lines outside the folder, in one change |
| 2. Check round | automatic, on branches of this repository | the checks of this guide and the wider ones |
| 3. Review and merge | a maintainer | squash merge through a queue. **A merge publishes no chart** |
| 4. Release | a maintainer | sets the versions of changed charts, publishes them to `ghcr.io/openova-io/`, signs them, writes the bill of materials, turns every image into a digest |
| 5. Update | each Sovereign | takes the release as a whole, after checking its signature |
| 6. Install | an Organization or a sovereign-admin | from the catalog |

### The pull request

- Title in the form `feat(<name>): ...`. Refer to an issue with `Refs #N`. `Closes #N` is refused:
  an issue closes when the result was seen working, not at the merge.
- The merge needs these results: `ci-gate`, `scope`, `acceptance`, `tree-guards`,
  `conformance-local`.
- **From a fork, or on a branch with another name, no check round starts.** The checks run on branches of
  this repository named `wp/...`, `fix/...` or `plan/update-...`, that are not drafts and that merge
  cleanly with `main`. A maintainer brings your commits onto such a branch. So run the checks of
  [part 12](#12-the-checklist-and-what-gets-refused) yourself and paste their results.

The reviewer reads what no check can: that the topology is true, that the default settings are safe,
that the function test proves something, and that the texts say what the product does.

### Who sets the version

You set it once, in a new folder: `0.1.0` in the card and in `Chart.yaml`. After the first merge the
release owns both lines. A change by hand is refused by:

```bash
python3 scripts/check-release-owned-lines.py pr --base origin/main --head HEAD
```

`appVersion` stays yours: it is the version of your program, and the image tag follows it.

A chart is published only when something asks for it. For your Blueprint that is the entry in
[`catalog-seed/blueprints.yaml`](../products/catalyst/chart/templates/catalog-seed/blueprints.yaml). Until
the first release the chart does not exist in the registry, and the line in
[`expected-unpublished-catalog-seed-pins.yaml`](../scripts/expected-unpublished-catalog-seed-pins.yaml)
says so. The release removes that line.

### Signatures and images

The release signs the charts; you hold no key. Images under `ghcr.io/openova-io/` must carry the
signature of the release. An image from another publisher must be public, because the release has no
login for a foreign registry.

### A private Blueprint of one Organization

The console of a sovereign-admin has a page for it (`/blueprints/publish`). It checks the name, the
version and the size (at most 1 MiB), and stores the card in the Organization's own Git repository
`shared-blueprints`. It does **not** check the card against the schema, and it does not store a chart: the
chart must already lie in a registry the Sovereign reaches. A stored card is not yet installable; a
sovereign-admin takes it into the Sovereign's catalog on `/blueprints/curate`, and from then on every
Organization there sees it.

This path is described from the code; it was not exercised for this guide. The proven way into the
catalog is the pull request.

### Who can do what today

| Step | Alone | Needs a maintainer |
|---|---|---|
| Write the Blueprint, run every check, render and test | yes | |
| Open a pull request from a fork | yes | |
| Start the check round, merge | | yes |
| Publish and sign the chart | | yes |
| Mark it `supported`, sell it in the storefront | | yes |
| Install the plain chart on your own cluster | yes, with a PostgreSQL and a bucket you mount yourself | |

---

## 10. Life after publishing

**Install.** A sovereign-admin installs from the catalog page: the form, then the choice per dependency.
The platform writes one commit into the Organization's Git repository, and Flux, which applies Git to the
cluster, does the rest. Helm gets 15 minutes and three retries. An `experimental` Blueprint is not in the
storefront. A person who signs in to the Organization console alone sees only storefront products.

**Upgrade.** A new release brings a new version. Upgrading an Application is a change of its version,
also a commit. Only the current version is in the catalog. If a Helm upgrade fails, Flux returns to the
last good one. Write for that:

- Change the database in small, additive steps, so that the old program still runs on the new tables.
- Never rename a value. Add the new one and read both for a while.
- Never change a selector label: Kubernetes refuses it.

**Rollback.** There is no rollback button. A healthy but unwanted version is repaired by a newer one.

**Uninstall and data.** Uninstalling removes everything the release made. A volume stays only with
`helm.sh/resource-policy: keep`. A database or bucket created for you is an item of its own; before you
promise anyone what happens to its data, read the
[postgres](../platform/postgres) and [object-bucket](../platform/object-bucket) Blueprints.

**Backups.** Your Blueprint gets no backup from the platform by being installed. State in the README what
must be saved: which database, which bucket, which volume. An export function in your application is
the best thing you can add.

**More than one region.** `singleton` means one region at a time. Declare another topology only if you
tested it. Keeping no state in the pod is the first condition; the second is a database and bucket that
exist in both regions. See [topology in the architecture](ARCHITECTURE.md).

**Cut-over.** A Sovereign can cut itself off from the public registries. From then on images and charts
come from its own registry, and its own Git is the only source. Your chart survives it if every image has an
exact tag and lies on a mirrored host, every pod has `ghcr-pull`, and it calls nothing at start that lies on the
internet. New versions then arrive only as part of a whole signed release. Background:
[ADR 0002](adr/0002-post-handover-sovereignty-cutover.md).

---

## 11. A complete worked example

**Acme Notes** is a small web service. People sign in and write notes with attachments. It needs a
PostgreSQL database, a bucket and sign-in. These are all its files, exactly as they were checked.

`ghcr.io/acme/notes` is an invented image: put your own there. The chart expects a program that does this:

| Call | What it does |
|---|---|
| `serve --listen --bindings --max-upload-mib --public-url --oidc-issuer --oidc-client-id` | serves; reads `/bindings/db` and `/bindings/files` |
| `GET /healthz`, `GET /readyz` | alive; database and bucket reachable |
| `self-test --url --bindings --pass-line --fail-line` | writes a note, reads it back, deletes it, prints one of the two lines |

If your program takes environment variables or a configuration file instead, change `deployment.yaml`.
Keep passwords in the files.

To follow along, create `products/acme-notes/` with the files below.

### blueprint.yaml

The card is printed whole in [part 4](#one-whole-card-with-comments).

### README.md

```markdown
# Acme Notes

Shared notes with attachments for one Organization.

- **Role:** Application Blueprint. It is not part of the control plane.
- **Model:** [the Blueprint guide](../../docs/BLUEPRINTS.md) and
  [the architecture](../../docs/ARCHITECTURE.md).

## Settings

| Setting | Default | Meaning |
|---|---|---|
| `notes.maxUploadMiB` | 25 | An upload above this size is refused |

## Operation

- **Data:** notes in the database bound as `db`, attachments in the bucket bound
  as `files`. The pod itself keeps nothing.
- **Backup:** the two bound services hold all the data. Back them up; the pods
  need no backup.
- **Scaling:** two replicas, `replicas` in `chart/values.yaml`.
- **Regions:** one region (`singleton`).

**Sign-in.** The application is published only where the platform names a sign-in service. Without one it
runs, but has no public address. It keeps its own list of who may read what.
```

### chart/Chart.yaml

```yaml
apiVersion: v2
name: bp-acme-notes
version: 0.1.0
appVersion: "1.0.0"
description: Acme Notes, shared notes with attachments for one Organization.
type: application
keywords: [notes, collaboration]
maintainers:
  - name: acme
    email: notes@example.org
annotations:
  # The chart wraps no upstream chart: its templates are all here.
  catalyst.openova.io/no-upstream: "true"
  # At the default values nothing is bound, so nearly nothing is rendered.
  catalyst.openova.io/smoke-render-mode: default-off
  # Images that the default render does not show.
  artifacthub.io/images: |
    - name: notes
      image: ghcr.io/acme/notes:1.0.0
```

### chart/values.yaml

```yaml
# Repeat here every default of configSchema: the form fills its defaults in, an
# install through the API does not.
notes:
  maxUploadMiB: 25

# Written by the application controller: one entry per alias of spec.requires.
# Empty means "nothing bound yet", and then no workload is rendered.
bindings: {}

global:
  # Set on a Sovereign that pulls from its own registry.
  imageRegistry: ""

image:
  repository: ghcr.io/acme/notes
  # Empty means appVersion of Chart.yaml.
  tag: ""
  pullPolicy: IfNotPresent

imagePullSecrets:
  - name: ghcr-pull

replicas: 2

resources:
  requests: {cpu: 50m, memory: 64Mi}
  limits: {memory: 256Mi}

# Where the mounted files come from. The same on every Sovereign.
openbao:
  addr: https://openbao.openbao.svc.cluster.local:8202
  role: workload

route:
  # Empty means the host name the platform wrote for the endpoint of the card.
  host: ""
  parentRef:
    name: cilium-gateway-console
    namespace: kube-system
    sectionName: ""

networkPolicy:
  enabled: true
  objectStorage: {namespace: seaweedfs, port: 8333}
```

### chart/ci/render-values.yaml

What the controller adds in a real install. The tests use it.

```yaml
# What the platform writes on a real install, for the chart tests.
bindings:
  db: {capability: postgres, contract: v1, path: mounted/data/default/shared/binding-db/e1, mountPath: /bindings/db}
  files: {capability: object-storage, contract: v1, path: mounted/data/default/shared/binding-files/e1, mountPath: /bindings/files}
openova:
  application: {name: notes, namespace: default}
  identity: {realm: acme, issuerURL: https://auth.example.org/realms/acme}
  endpoints:
    - {name: ui, hostname: notes.acme.example.org, port: 443, tls: true, launchDefault: true}
```

### chart/templates/_helpers.tpl

```gotemplate
{{/* The labels that select the web pods. */}}
{{- define "notes.selectorLabels" -}}
app.kubernetes.io/name: acme-notes
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: web
{{- end }}

{{/* The labels of every object. */}}
{{- define "notes.labels" -}}
app.kubernetes.io/name: acme-notes
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/* The image. With global.imageRegistry set, the first part of the repository
     (the public host) is replaced by it. */}}
{{- define "notes.image" -}}
{{- $repository := .Values.image.repository }}
{{- $tag := .Values.image.tag | default .Chart.AppVersion }}
{{- with .Values.global.imageRegistry }}
{{- $repository = printf "%s/%s" . (join "/" (rest (splitList "/" $repository))) }}
{{- end }}
{{- printf "%s:%s" $repository $tag }}
{{- end }}

{{/* The files of each contract this chart mounts: alias -> contract, keys. */}}
{{- define "notes.contracts" -}}
{{- dict
  "db" (dict "id" "postgres/v1" "keys" (list "type" "provider" "host" "port" "database" "username" "password" "sslmode" "ca.crt"))
  "files" (dict "id" "object-storage/v1" "keys" (list "type" "provider" "endpoint" "region" "bucket" "path-style" "access-key-id" "secret-access-key" "ca.crt"))
  | toJson }}
{{- end }}

{{/* The bindings as a JSON list of {alias, path, mountPath, keys}. Empty when
     nothing is bound; a half-written binding stops the render. */}}
{{- define "notes.bindings" -}}
{{- $contracts := include "notes.contracts" . | fromJson }}
{{- $bindings := .Values.bindings | default dict }}
{{- $out := list }}
{{- if $bindings }}
{{- range $alias := keys $contracts | sortAlpha }}
{{- $contract := get $contracts $alias }}
{{- $binding := get $bindings $alias }}
{{- if not (kindIs "map" $binding) }}{{ fail (printf "bindings.%s is missing" $alias) }}{{ end }}
{{- $id := printf "%s/%s" (toString $binding.capability) (toString $binding.contract) }}
{{- if ne $id $contract.id }}{{ fail (printf "bindings.%s is %s, want %s" $alias $id $contract.id) }}{{ end }}
{{- $out = append $out (dict "alias" $alias "path" (required (printf "bindings.%s.path is empty" $alias) $binding.path) "mountPath" (required (printf "bindings.%s.mountPath is empty" $alias) $binding.mountPath) "keys" $contract.keys) }}
{{- end }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{/* The realm of the Organization, or nothing. */}}
{{- define "notes.realm" -}}
{{- dig "openova" "identity" "realm" "" (.Values | toJson | fromJson) }}
{{- end }}

{{/* The public host name: route.host, else the launch endpoint of the card. */}}
{{- define "notes.host" -}}
{{- $host := .Values.route.host }}
{{- range dig "openova" "endpoints" list (.Values | toJson | fromJson) }}
{{- if and (not $host) .launchDefault .hostname }}{{ $host = .hostname }}{{ end }}
{{- end }}
{{- $host }}
{{- end }}

{{/* The security context of the pod and of the container. */}}
{{- define "notes.podSecurity" -}}
runAsNonRoot: true
runAsUser: 65532
runAsGroup: 65532
fsGroup: 65532
seccompProfile: {type: RuntimeDefault}
{{- end }}
{{- define "notes.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities: {drop: [ALL]}
{{- end }}

{{/* One mounted folder per binding, and a writable /tmp. */}}
{{- define "notes.mounts" -}}
{{- range include "notes.bindings" . | fromJsonArray }}
- {name: binding-{{ .alias }}, mountPath: {{ .mountPath }}, readOnly: true}
{{- end }}
- {name: tmp, mountPath: /tmp}
{{- end }}
{{- define "notes.volumes" -}}
{{- $release := .Release.Name }}
{{- range include "notes.bindings" . | fromJsonArray }}
- name: binding-{{ .alias }}
  csi:
    driver: secrets-store.csi.k8s.io
    readOnly: true
    volumeAttributes: {secretProviderClass: {{ $release }}-{{ .alias }}}
{{- end }}
- name: tmp
  emptyDir: {}
{{- end }}

{{/* The address of the sign-in service. Empty where the Organization has no realm. */}}
{{- define "notes.issuer" -}}
{{- dig "openova" "identity" "issuerURL" "" (.Values | toJson | fromJson) }}
{{- end }}

{{/* The sign-in client: one per install, since several Organizations can share a realm. */}}
{{- define "notes.clientID" -}}
{{- printf "%s-%s" .Release.Namespace .Release.Name }}
{{- end }}
```

### chart/templates/serviceaccount.yaml

```yaml
# The identity that reads the mounted files. It gets no Kubernetes token.
apiVersion: v1
kind: ServiceAccount
metadata:
  name: {{ .Release.Name }}
  namespace: {{ .Release.Namespace }}
  labels: {{- include "notes.labels" . | nindent 4 }}
automountServiceAccountToken: false
```

### chart/templates/secretproviderclass.yaml

```yaml
{{- /* One class per binding: which entries of OpenBao become which files. */}}
{{- range include "notes.bindings" . | fromJsonArray }}
---
apiVersion: secrets-store.csi.x-k8s.io/v1
kind: SecretProviderClass
metadata:
  name: {{ $.Release.Name }}-{{ .alias }}
  namespace: {{ $.Release.Namespace }}
  labels: {{- include "notes.labels" $ | nindent 4 }}
spec:
  provider: openbao
  parameters:
    openbaoAddress: {{ $.Values.openbao.addr | quote }}
    roleName: {{ $.Values.openbao.role | quote }}
    audience: openbao
    objects: |
      {{- $path := .path }}
      {{- range .keys }}
      - objectName: {{ . | quote }}
        secretPath: {{ $path | quote }}
        secretKey: {{ . | quote }}
      {{- end }}
{{- end }}
```

### chart/templates/deployment.yaml

```yaml
{{- if include "notes.bindings" . | fromJsonArray }}
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}
  namespace: {{ .Release.Namespace }}
  labels: {{- include "notes.labels" . | nindent 4 }}
spec:
  replicas: {{ .Values.replicas }}
  strategy:
    type: RollingUpdate
    rollingUpdate: {maxUnavailable: 0, maxSurge: 1}
  selector:
    matchLabels: {{- include "notes.selectorLabels" . | nindent 6 }}
  template:
    metadata:
      labels: {{- include "notes.selectorLabels" . | nindent 8 }}
    spec:
      serviceAccountName: {{ .Release.Name }}
      automountServiceAccountToken: false
      {{- with .Values.imagePullSecrets }}
      imagePullSecrets: {{- toYaml . | nindent 8 }}
      {{- end }}
      securityContext: {{- include "notes.podSecurity" . | nindent 8 }}
      topologySpreadConstraints:
        - maxSkew: 1
          topologyKey: kubernetes.io/hostname
          whenUnsatisfiable: ScheduleAnyway
          labelSelector:
            matchLabels: {{- include "notes.selectorLabels" . | nindent 14 }}
      containers:
        - name: notes
          image: {{ include "notes.image" . | quote }}
          imagePullPolicy: {{ .Values.image.pullPolicy }}
          args:
            - serve
            - --listen=:8080
            - --bindings=/bindings
            - --max-upload-mib={{ .Values.notes.maxUploadMiB }}
            - --public-url=https://{{ include "notes.host" . }}
            {{- with include "notes.issuer" . }}
            - --oidc-issuer={{ . }}
            - --oidc-client-id={{ include "notes.clientID" $ }}
            {{- end }}
          ports:
            - {name: http, containerPort: 8080}
          startupProbe:
            httpGet: {path: /healthz, port: http}
            periodSeconds: 5
            failureThreshold: 60
          livenessProbe:
            httpGet: {path: /healthz, port: http}
          readinessProbe:
            httpGet: {path: /readyz, port: http}
          resources: {{- toYaml .Values.resources | nindent 12 }}
          securityContext: {{- include "notes.containerSecurity" . | nindent 12 }}
          volumeMounts: {{- include "notes.mounts" . | nindent 12 }}
      volumes: {{- include "notes.volumes" . | nindent 8 }}
{{- end }}
```

### chart/templates/service.yaml

```yaml
{{- if include "notes.bindings" . | fromJsonArray }}
apiVersion: v1
kind: Service
metadata:
  name: {{ .Release.Name }}
  namespace: {{ .Release.Namespace }}
  labels: {{- include "notes.labels" . | nindent 4 }}
spec:
  type: ClusterIP
  selector: {{- include "notes.selectorLabels" . | nindent 4 }}
  ports:
    - {name: http, port: 8080, targetPort: http}
{{- if gt (int .Values.replicas) 1 }}
---
# A node that is drained takes one pod at a time.
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: {{ .Release.Name }}
  namespace: {{ .Release.Namespace }}
  labels: {{- include "notes.labels" . | nindent 4 }}
spec:
  minAvailable: 1
  selector:
    matchLabels: {{- include "notes.selectorLabels" . | nindent 6 }}
{{- end }}
{{- end }}
```

### chart/templates/httproute.yaml

```yaml
{{- /* No public address without a sign-in service: the application must never be open. */}}
{{- $host := include "notes.host" . }}
{{- if and (include "notes.bindings" . | fromJsonArray) $host (include "notes.issuer" .) }}
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: {{ .Release.Name }}
  namespace: {{ .Release.Namespace }}
  labels: {{- include "notes.labels" . | nindent 4 }}
spec:
  parentRefs:
    - name: {{ .Values.route.parentRef.name | quote }}
      namespace: {{ .Values.route.parentRef.namespace | quote }}
      {{- with .Values.route.parentRef.sectionName }}
      sectionName: {{ . | quote }}
      {{- end }}
  hostnames: [{{ $host | quote }}]
  rules:
    - matches:
        - path: {type: PathPrefix, value: /}
      backendRefs:
        - {name: {{ .Release.Name }}, port: 8080}
{{- end }}
```

### chart/templates/sso-registration.yaml

```yaml
{{- /* Asks the platform for a sign-in client in the realm it named.
       The label is what the platform looks for. The client is public and uses
       PKCE, so there is no client secret anywhere. */}}
{{- $host := include "notes.host" . }}
{{- $realm := include "notes.realm" . }}
{{- $client := include "notes.clientID" . }}
{{- if and (include "notes.bindings" . | fromJsonArray) $realm $host }}
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-sso-registration
  namespace: {{ .Release.Namespace }}
  labels:
    {{- include "notes.labels" . | nindent 4 }}
    sso.openova.io/app-registration: acme-notes
data:
  realm: {{ $realm | quote }}
  client.json: |
    {{- dict "clientId" $client "name" (printf "Acme Notes (%s)" $realm)
      "enabled" true "publicClient" true "standardFlowEnabled" true
      "directAccessGrantsEnabled" false "implicitFlowEnabled" false "serviceAccountsEnabled" false
      "redirectUris" (list (printf "https://%s/auth/callback" $host))
      "webOrigins" (list (printf "https://%s" $host))
      "attributes" (dict "pkce.code.challenge.method" "S256")
      "defaultClientScopes" (list "basic" "web-origins" "profile" "email" "groups")
      "protocolMappers" (list (dict "name" "acme-notes-audience" "protocol" "openid-connect"
        "protocolMapper" "oidc-audience-mapper"
        "config" (dict "included.client.audience" $client "id.token.claim" "true" "access.token.claim" "true")))
    | toPrettyJson | nindent 4 }}
{{- end }}
```

### chart/templates/networkpolicy.yaml

```yaml
{{- if .Values.networkPolicy.enabled }}
# The Organization is closed by default. Its own namespace (the database) and
# DNS are open already; the object store lives in another namespace, and the
# sign-in service is reached by its public address.
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: {{ .Release.Name }}-egress
  namespace: {{ .Release.Namespace }}
  labels: {{- include "notes.labels" . | nindent 4 }}
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: acme-notes
      app.kubernetes.io/instance: {{ .Release.Name }}
  policyTypes: [Egress]
  egress:
    - to:
        - namespaceSelector:
            matchLabels: {kubernetes.io/metadata.name: kube-system}
          podSelector:
            matchLabels: {k8s-app: kube-dns}
      ports:
        - {protocol: UDP, port: 53}
        - {protocol: TCP, port: 53}
    - to:
        - namespaceSelector:
            matchLabels: {kubernetes.io/metadata.name: {{ .Values.networkPolicy.objectStorage.namespace }}}
      ports:
        - {protocol: TCP, port: {{ .Values.networkPolicy.objectStorage.port }}}
    - to:
        - ipBlock:
            cidr: 0.0.0.0/0
            except: [10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 169.254.0.0/16, 100.64.0.0/10, 127.0.0.0/8]
      ports:
        - {protocol: TCP, port: 443}
{{- end }}
```

### chart/templates/tests/function-test.yaml

```yaml
{{- if include "notes.bindings" . | fromJsonArray }}
# Runs after an install or an upgrade: writes and reads back one note and one
# attachment through the address people use inside the cluster, then deletes them.
apiVersion: v1
kind: Pod
metadata:
  name: {{ .Release.Name }}-function-test
  namespace: {{ .Release.Namespace }}
  annotations:
    helm.sh/hook: test
    helm.sh/hook-delete-policy: before-hook-creation,hook-succeeded
  labels:
    {{- include "notes.labels" . | nindent 4 }}
    app.kubernetes.io/component: function-test
    catalyst.openova.io/function-test: "true"
spec:
  restartPolicy: Never
  activeDeadlineSeconds: 300
  serviceAccountName: {{ .Release.Name }}
  automountServiceAccountToken: false
  {{- with .Values.imagePullSecrets }}
  imagePullSecrets: {{- toYaml . | nindent 4 }}
  {{- end }}
  securityContext: {{- include "notes.podSecurity" . | nindent 4 }}
  containers:
    - name: function-test
      image: {{ include "notes.image" . | quote }}
      imagePullPolicy: {{ .Values.image.pullPolicy }}
      args:
        - self-test
        - --url=http://{{ .Release.Name }}.{{ .Release.Namespace }}.svc.cluster.local:8080
        - --bindings=/bindings
        - "--pass-line=FUNCTION-TEST pass {{ .Chart.Name }} "
        - "--fail-line=FUNCTION-TEST fail {{ .Chart.Name }} "
      resources:
        requests: {cpu: 10m, memory: 32Mi}
        limits: {memory: 128Mi}
      securityContext: {{- include "notes.containerSecurity" . | nindent 8 }}
      volumeMounts: {{- include "notes.mounts" . | nindent 8 }}
  volumes: {{- include "notes.volumes" . | nindent 4 }}
{{- end }}
```

### chart/tests/render.sh

```bash
#!/usr/bin/env bash
# What the chart renders, and what it refuses. Needs helm and yq (v4).
# CI calls this as: bash render.sh <chart folder>
set -euo pipefail
CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
FAILED=0

# check <what it proves> <expected> <found>
check() {
  if [ "$2" = "$3" ]; then echo "PASS $1"; else
    echo "FAIL $1: expected '$2', found '$3'"
    FAILED=1
  fi
}

# query <file> <yq expression>: the matches, on one line
query() { yq ea "[$2] | join(\" \")" "$1"; }

helm template notes "$CHART_DIR" > "$TMP/default.yaml"
check "nothing bound: only the identity and the egress rule" \
  "NetworkPolicy ServiceAccount" "$(query "$TMP/default.yaml" '.kind')"

helm template notes "$CHART_DIR" -f "$CHART_DIR/ci/render-values.yaml" > "$TMP/bound.yaml"
check "bound: two replicas" \
  "2" "$(query "$TMP/bound.yaml" 'select(.kind == "Deployment") | .spec.replicas')"
check "bound: one mounted folder per alias" \
  "/bindings/db /bindings/files /tmp" \
  "$(query "$TMP/bound.yaml" 'select(.kind == "Deployment") | .spec.template.spec.containers[0].volumeMounts[].mountPath')"
check "bound: one class per alias" \
  "notes-db notes-files" \
  "$(query "$TMP/bound.yaml" 'select(.kind == "SecretProviderClass") | .metadata.name')"
check "bound: the route answers on the host of the card" \
  "notes.acme.example.org" "$(query "$TMP/bound.yaml" 'select(.kind == "HTTPRoute") | .spec.hostnames[]')"
check "bound: the sign-in client goes to the realm of the Organization" \
  "acme" "$(query "$TMP/bound.yaml" 'select(.kind == "ConfigMap") | .data.realm')"
check "bound: no Secret object" \
  "" "$(query "$TMP/bound.yaml" 'select(.kind == "Secret") | .metadata.name')"

helm template notes "$CHART_DIR" -f "$CHART_DIR/ci/render-values.yaml" \
  --set openova.identity.issuerURL= --set openova.identity.realm= > "$TMP/no-realm.yaml"
check "no realm: the application runs, without a public address and without a client" \
  "Deployment" \
  "$(query "$TMP/no-realm.yaml" 'select(.kind == "Deployment" or .kind == "HTTPRoute" or .kind == "ConfigMap") | .kind')"

helm template notes "$CHART_DIR" -f "$CHART_DIR/ci/render-values.yaml" \
  --set global.imageRegistry=registry.example.org/proxy > "$TMP/mirror.yaml"
check "own registry: every image comes from it" \
  "registry.example.org/proxy/acme/notes:1.0.0 registry.example.org/proxy/acme/notes:1.0.0" \
  "$(query "$TMP/mirror.yaml" '(select(.kind == "Deployment") | .spec.template.spec.containers[].image), (select(.kind == "Pod") | .spec.containers[].image)')"

if helm template notes "$CHART_DIR" -f "$CHART_DIR/ci/render-values.yaml" \
  --set bindings.db.contract=v2 > "$TMP/refused.yaml" 2> "$TMP/refused.txt"; then
  check "a wrong contract is refused" "refused" "rendered"
else
  check "a wrong contract is refused" "1" "$(grep -c 'bindings.db is postgres/v2, want postgres/v1' "$TMP/refused.txt")"
fi

exit "$FAILED"
```

### chart/tests/function-test-render.sh

```bash
#!/usr/bin/env bash
# The function test hook has the shape the platform runs, and is absent when
# nothing is bound. CI calls this as: bash function-test-render.sh <chart folder>
set -euo pipefail
CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
CHECK="$(cd "$CHART_DIR/../../.." && pwd)/scripts/check-function-test.py"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

helm template notes "$CHART_DIR" -f "$CHART_DIR/ci/render-values.yaml" > "$TMP/bound.yaml"
python3 "$CHECK" --chart bp-acme-notes --release notes < "$TMP/bound.yaml"

helm template notes "$CHART_DIR" > "$TMP/default.yaml"
python3 "$CHECK" --chart bp-acme-notes --release notes --absent < "$TMP/default.yaml"
```

### The lines outside the folder

**1.** At the end of [`scripts/expected-unpublished-catalog-seed-pins.yaml`](../scripts/expected-unpublished-catalog-seed-pins.yaml),
with the number of your own issue:

```yaml
  - chart: bp-acme-notes
    version: "0.1.0"
    issue: 1234
    reason: "a new chart is published by the next cut of a release candidate; until that cut 0.1.0 has no tag on the registry"
```

**2.** At the end of [`scripts/network-guards-exceptions.tsv`](../scripts/network-guards-exceptions.tsv), one
line with **tabs** between path, owner and reason (`<TAB>` below stands for one tab). The owner is the
identifier of the work, which a maintainer gives you:

```
products/acme-notes/chart/templates/networkpolicy.yaml<TAB>PRD-000<TAB>The release fence of bp-acme-notes: it selects only the Pods of its own release and adds egress to cluster DNS, to the S3 port of the object store and to the public address of the sign-in service.
```

**3.** Then let the generators write the rest. The first one also puts your card into the catalog:

```bash
git add products/acme-notes
python3 scripts/generate-catalog.py
python3 scripts/generators/components.py
python3 scripts/check-service-model.py --write-baseline
```

**4.** The new catalog entry holds one more registry address, and the repository counts those. In
[`scripts/upstream-literals-baseline.txt`](../scripts/upstream-literals-baseline.txt) raise the number after
`charts=` by one, by hand: the script's own `--write-baseline` only lowers it.

### Prove it

```bash
CHART=products/acme-notes/chart
helm lint $CHART
helm lint $CHART -f $CHART/ci/render-values.yaml
bash $CHART/tests/render.sh $CHART
bash $CHART/tests/function-test-render.sh $CHART
helm template notes $CHART -f $CHART/ci/render-values.yaml
```

`render.sh` ends with ten `PASS` lines. Then run the [checklist](#12-the-checklist-and-what-gets-refused).

---

## 12. The checklist, and what gets refused

### Copy this into your pull request

```
[ ] folder products/<name>/, Blueprint and chart both named bp-<name>
[ ] card: topology is what the software really does; lifecycle experimental
[ ] every database and bucket is in spec.requires, none is in the chart
[ ] renders with values.yaml alone, and with the bindings
[ ] every default stands in configSchema and in values.yaml; no secret in either
[ ] every image: exact tag, public, through global.imageRegistry, with ghcr-pull
[ ] every container: requests, probes, restricted security context, numeric user
[ ] no Secret, no NodePort, no Ingress, no certificate
[ ] egress only for what is called; exception line for the NetworkPolicy
[ ] logs are JSON; ServiceMonitor off by default
[ ] a volume, if any: keep annotation, labels, regionLocalVolumes entry
[ ] function test writes and reads back; chart test for every switch
[ ] README: what, role, model, settings, operation with data and backup
[ ] sign-in: one client ID per install; no public route without an issuer
[ ] unpublished pin, generated files, the two baselines
[ ] new files are git-added; the commands below are green
```

### The commands

Save this outside the repository, or paste it. Every line must end with exit code 0.

```bash
NAME=acme-notes
CHART=products/$NAME/chart
git fetch origin main
git add products/$NAME

python3 scripts/check-blueprint-schema.py
python3 -c 'import json,sys,yaml,jsonschema; s=json.load(open("platform/_schemas/blueprint-topology.json")); d=yaml.safe_load(open(sys.argv[1])); e=[*jsonschema.Draft202012Validator(s).iter_errors(d)]; [print("/".join(map(str,x.absolute_path)), x.message) for x in e]; sys.exit(bool(e))' products/$NAME/blueprint.yaml
helm lint $CHART
bash scripts/check-chart-annotations.sh $CHART/Chart.yaml
bash $CHART/tests/render.sh $CHART
bash $CHART/tests/function-test-render.sh $CHART

python3 scripts/generate-catalog.py --check
python3 scripts/generators/components.py --check
(cd tools/guards && go run ./cmd/storefront-list --check)
python3 scripts/check-service-model.py
bash scripts/check-catalog-seed-lockstep.sh

python3 scripts/check-network-guards.py check
python3 scripts/check-lb-nodeport0.py
python3 scripts/check-single-replica-rollout.py
bash scripts/check-no-chart-random-secrets.sh
bash scripts/check-no-plain-secret-manifests.sh
bash scripts/check-secret-delivery-lint.sh
python3 scripts/check-chart-image-tags.py --base origin/main
python3 scripts/check-pins.py --base origin/main
RENDER_SWEEP=0 bash scripts/check-freshprov-image-registry.sh
bash scripts/check-upstream-literals.sh
bash scripts/check-no-local-path.sh
bash scripts/check-region-local-volumes-declared.sh
bash scripts/check-no-banned-object-names.sh
python3 scripts/check-provider-leaks.py --check
bash scripts/check-no-shell-trace.sh
(cd tools/guards && go run ./cmd/installation-literals --base origin/main)
(cd tools/guards && go run ./cmd/payload-sweep --base origin/main)
(cd tools/guards && go run ./cmd/pipe-cannot-break)
```

The pull request runs further checks over the whole repository. `payload-sweep` renders every chart
of the repository and takes more than fifteen minutes; the image check does the same without `RENDER_SWEEP=0`.

### Refused because ... do this

The cluster policies of a Sovereign mostly only record a break until the Sovereign is handed over to its
owner, and refuse it afterwards. So an install that works on a young Sovereign proves little.

| Refused, or broken later, because | Do this |
|---|---|
| `spec.topology is REQUIRED` | declare `supported` and both `defaults` |
| `Additional properties are not allowed ('...' was unexpected)` | the field is not in `blueprint-topology.json`: take it out |
| `apiVersion` is `v1alpha1` | `catalyst.openova.io/v1` |
| `spec.class must be one of` | take a class from [part 4](#required-fields) |
| `Hollow chart (GUARD 1)` | add the `no-upstream` annotation, or the forgotten dependency |
| the chart renders only with a value given | give it a default; render less while unbound |
| `FAIL G2 ... no baseline line` | an exception line for the `NetworkPolicy`, also for one in the function test |
| `G6.function-test-charts ... raise the baseline` | `check-service-model.py --write-baseline`, and commit the file |
| `check-upstream-literals: FAIL charts: N lines, the baseline allows ...` | raise `charts=` by one for the catalog entry; any other new address has to go |
| the catalog files are stale | run the generators, commit what they wrote |
| the seed names a chart version that is not published | add the unpublished pin |
| `no-chart-random-secrets` | `generatedSecrets`; for an upstream chart its "existing secret" value |
| `kind: Secret` in a template | a `SecretProviderClass` and a mount |
| an image is `latest`, has no tag, or is on another host | exact tag; copy it to a mirrored host |
| `ImagePullBackOff` after the cut-over | `ghcr-pull` on the pod, and the image helper on every image |
| an optional image is missing after the cut-over | list it in `artifacthub.io/images` |
| the pod does not start: the user is not numeric | `runAsUser: <number>` |
| a side container is refused at install | requests and both probes for it too |
| a node cannot be emptied | budget below the replica count, or no budget |
| the application cannot reach an outside service | an egress rule: the internet is closed |
| 404 on the address, route `Accepted=False` | host from `openova.endpoints`, gateway from values |
| a second install in the same Organization is refused | `multiInstance.enabled` and `{{.AppName}}` in the host name |
| `parameters do not match ... #/bindings` | declare `bindings` in the closed `configSchema` |
| installed, but no database came | it went through the older route; use the console dialog or `/catalyst/v1/apps/instances` |
| the version line was changed by hand | take the change back; the release sets it |
| `Closes #N`, `Fixes #N` or `Resolves #N` | `Refs #N` |
| `FT...` from the function test check | the [table in part 8](#the-function-test) |
| green in the clone, red on the pull request | the new files were not `git add`-ed |

---

## 13. What is not possible yet

- **Only two capabilities can be declared:** PostgreSQL and object storage. There is none for a cache, a
  message broker, Kafka, a document or graph database, or outgoing mail. Until there is one: do without it
  (PostgreSQL can hold sessions and a job queue), or call an outside service with a stored key. **Do not carry
  your own copy of a data store.** If you cannot do without one, open an issue and name what you need. The
  supported technologies stand in [ARCHITECTURE.md](ARCHITECTURE.md), section 3: Valkey, never Redis;
  FerretDB, never MongoDB; NATS JetStream; SeaweedFS, never MinIO. Anything outside that list needs a
  decision record first.
- **Sign-in for an Organization that is not internal** is off unless the sovereign-admin switched its realms on.
- **Payments** are not a catalog item.
- **Bindings come only through one route,** the console dialog and `/catalyst/v1/apps/instances`. An install
  through the marketplace sends none, so an item with a required dependency cannot be sold there today.
- **Model keys and keys of outside services are issued by hand** by a sovereign-admin; an install does not
  ask for them.
- **`depends` installs nothing.** Another Blueprint that is not a capability is ordered separately.
- **No backup** of an Application's data by the platform, and **no rollback** button.
- **Metrics of an Application are not scraped.** Send them by OTLP.
- **Public UDP and plain TCP ports** for an Application have no described path. Only web addresses do.
- **A fork gets no check round,** and an outside publisher cannot publish or sign a chart alone.
- **A private image** of an outside publisher cannot enter a release.
- **No contribution terms.** The repository holds no `LICENSE` file and no contributor agreement today. Settle
  the terms with a maintainer before you contribute code of your company.
- **The private Blueprint of one Organization** carries only the card, not the chart, and is not checked
  against the schema.
- **Not proven by this guide:** the example was checked, rendered and tested as a chart. Its image is
  invented, so it was not installed on a Sovereign. Also not proven: that a pod reaches the public address of
  the sign-in service of its own Sovereign on every cloud. Test it on yours before you promise sign-in.

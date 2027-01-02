# bp-wordpress-tenant

Catalyst Blueprint scratch chart that installs a turnkey,
SSO-pre-wired WordPress instance per Organization inside the Org's
vcluster.

This is a **scratch chart** — there is no first-party Helm chart
published by the WordPress project (the upstream ships only a Docker
image at `wordpress:6-php8.3-apache`). The `common` library subchart is
declared as a Helm dependency so the BLUEPRINT-AUTHORING.md hollow-
chart guard (issue #181) is satisfied; bp-newapi follows the same
pattern.

## What it provisions

| Resource | Purpose |
|---|---|
| `Deployment` (single replica) | The WordPress Pod. initContainers rebuild `wp-content/` from the image on every start (core themes, `openid-connect-generic`, `pg4wp`, the `openova-media-store` mu-plugin — all baked into the runtime image, no install-time egress). |
| `Service` (ClusterIP, :80) | In-vcluster service for the ingress to target. |
| `Ingress` (Traefik, host `wordpress.<orgDomain>`) | Customer-facing entry point. cert-manager issues TLS via the operator-supplied `ClusterIssuer`. |
| `Secret <release>-media-s3` (reflected) | `media.store=s3` (default): the key of the media bucket, reflected by bp-reflector from `seaweedfs/object-storage-replicated`, mounted as files. Uploads go to the replicated bucket `replicated` under `<org>/<app>/uploads/` (ADR-0015 D6, see §Media store). |
| `PersistentVolumeClaim` (10Gi default, RWO) | LEGACY `media.store=pvc` only (single region): backs `/var/www/html/wp-content` including uploads. `helm.sh/resource-policy: keep`. |
| `Job <release>-media-migrate` (post-install/upgrade) | Only when a legacy wp-content PVC still exists: copies its `uploads/` into the bucket (idempotent). |
| `Cluster.postgresql.cnpg.io` (1 instance, 10Gi) | Tenant-isolated Postgres provisioned by bp-cnpg. `bootstrap.initdb.secret` (a replica: `pg_basebackup.secret`) names `<cnpgClusterName>-app-credentials`, the owner password Secret of the database operator: the one Secret of this value, register entry `wordpress-db-owner` (class U, removal SEC-291). In one region (SEC-290) `managed.roles` declares the owner `login: false`, so that Secret opens no session, and `<owner>_app` with login, member of the owner and no `passwordSecret`; superuser access is off. |
| `ExternalSecret` / `Job <release>-secrets-seed-<hash>` / `Job <release>-secrets-birth-<hash>` (`templates/generated-secrets.yaml`, SEC-213) | The owner password is one value of the secret store through `platform/secrets-lib`: the seed Job writes it once (from the Secret that holds it today; a new random value on a fresh install), the ExternalSecret writes `<cnpgClusterName>-app-credentials`, in several regions the birth Job copies it below `mounted/<ns>/sa/<service account>/` (one region needs no copy: no pod logs in as the owner). In the primary of several regions a PushSecret writes it into each peer's store. |
| `ConfigMap <cluster>-openbao-db-roles` / `Job openbao-db-bind-<hash>` / `NetworkPolicy <cluster>-allow-openbao-db-engine` (`templates/db-credentials.yaml`, SEC-290, one region) | The database engine of OpenBao through `platform/secrets-lib` `openova.dbBinder`: the static role `<owner>_app`, whose password OpenBao sets, whose sessions take the owner's role and which takes turns with a second login `<owner>_app_b` when the password changes (every 30 days, and for each new word in `database.passwordChange`), so that no login is refused, and the dynamic roles of `databaseCredentials.dynamic`; OpenBao's server pods reach the instances on 5432. |
| `SecretProviderClass <fullname>-db-password` + `ConfigMap <fullname>-db-password-file` | The WordPress pod and the two Jobs mount their database user name (one region: file `db-username`) and password (one region: that of `<owner>_app`, at `db/static-creds/<ns>.<service account>.<database>`; several regions: the owner's copy, logging in as the owner) as `/var/run/secrets/openova/db-password` (CSI driver, no `secretObjects`). WordPress reads it through `WORDPRESS_DB_PASSWORD_FILE` (the ConfigMap, envFrom); the Jobs' scripts read the file. No pod names a Secret for it. |
| `Job <release>-oidc-config` (post-install/upgrade) | Runs the canonical `wordpress:cli` image: `wp core install` (idempotent), `wp plugin install openid-connect-generic --activate` (idempotent), `wp option update openid_connect_generic_settings <json>` with the per-tenant Keycloak realm + client + secret, `wp option update default_role`, `wp theme activate`, `wp option update siteurl/home`. Idempotent — re-running on `helm upgrade` is safe. |
| `Job <release>-admin-user` (post-install/upgrade, hook weight 15) | Pre-seeds the Org admin into `wp_users` + `wp_usermeta` with the `administrator` role + the SSO email mapping. The user can log in via Keycloak only. Not rendered when people sign in at the Organization's own realm (`openova.identity` without `idpHint`): there the realm sets the role, `administrator` for its group `org-admins` (owners and admins of the Organization) and never for anyone else, at every sign-in and again at every renewal of the open session. Each browser's session is renewed at the realm by itself, at its first page and then every 15 minutes at the latest; it ends when the realm refuses that, and also when the realm does not answer, so a longer outage of the realm signs people out. A person the Organization removed, or whose role changed, loses the administration at that renewal at the latest. A site user belongs to one account of the realm and is found by the account's id, never by its mail address: when a new account arrives with a proven address that an earlier site user has, it gets a site user of its own and the address; the earlier one keeps its name, content and role, without the address. The realm is the only sign-in there: passwords of the site and application passwords are refused. Every setting of the sign-in plugin comes from this chart; its settings page is not there, and only the `oidc-config` hook writes the client secret. |
| `NetworkPolicy` | Restricts egress to: bp-cnpg :5432, Keycloak :8443/:8080, kube-dns, and HTTPS to public IPs (for plugin/theme fetches at first install). Ingress allowed only from the configured ingress namespace (default `traefik`). |
| `ServiceAccount` | Default SA for the WordPress Pod. The post-install Jobs use a dedicated SA + Role + RoleBinding scoped to the tenant namespace. |

## Boot sequence (per docs/PRINCIPLES.md #2)

```
helm install
  ├─ pre-install: namespace, ServiceAccount, Role/RoleBinding hooks (weight 0)
  ├─ install:     Deployment, Service, Ingress, PVC, NetworkPolicy,
  │               Cluster.postgresql.cnpg.io, wordpress-database-secret (empty)
  ├─ post-install hook weight 5:  db-secret-sync Job
  │     └─ waits for CNPG <cluster>-app, PATCHes wordpress-database-secret
  ├─ post-install hook weight 10: oidc-config Job (wp-cli)
  │     └─ wp core install, wp plugin install openid-connect-generic
  │        --activate, wp option update openid_connect_generic_settings,
  │        wp theme activate, wp option update siteurl/home
  └─ post-install hook weight 15: admin-user Job
        └─ INSERT/UPDATE wp_users row for the Org admin's email
           (not with the Organization's own realm: the sign-in sets the role)
```

After all hooks complete, the Org admin browses to
`https://wordpress.<orgDomain>` → openid-connect-generic redirects to
Keycloak → returns to `/wp-admin` authenticated as administrator. No
WP install wizard, no manual config.

## Required values

| Value | Description |
|---|---|
| `orgDomain` | The Organization's domain (e.g. `acme.<otech-fqdn>` or BYO `acme.com`). Used to derive the default ingress host as `wordpress.<orgDomain>`. |
| `oidc.issuerURL` | Discovery URL of the per-tenant Keycloak realm. Example: `https://keycloak.acme.<otech-fqdn>/realms/org-acme`. The wp-cli Job derives the OIDC `endpoint_*` URLs from this. |
| `oidc.clientSecretName` | K8s Secret carrying the OIDC client secret (key `client-secret`). Provisioned by `bp-keycloak`'s tenant-realm ConfigMap (PR #918) at the same time as the realm import. |
| `adminUser.email` | Email of the Org admin (must match the `email` claim Keycloak issues for that user). The admin-user Job pre-seeds a wp_user with this email and the administrator role; unused with the Organization's own realm. |

> **Back-compat (chart 0.1.x):** `keycloak.{realmURL,clientID,clientSecretName}` is still accepted as an alias when the modern `oidc.*` block is at its values.yaml defaults. New overlays MUST emit `oidc.*` — the legacy block is removed in chart `0.3.0`.

## Override surface

All other values have sensible defaults; common overrides include:

| Value | Default | Notes |
|---|---|---|
| `global.imageRegistry` | `""` | Set to the Sovereign's Harbor proxy-cache hostname post-handover. |
| `wordpress.image.tag` | `6-php8.3-apache` | The chart pins the manifest-list digest alongside; change `tag`+`digest` together. |
| `database.cnpgClusterName` | `wordpress-db` | Per-tenant unique within the Org namespace. |
| `database.cluster.storageSize` | `10Gi` | Postgres storage size. |
| `media.store` | `s3` | `s3` = replicated SeaweedFS bucket; `pvc` = legacy single-region PVC (refused multi-region). |
| `media.s3.bucket` | `replicated` | Must be `replicated[-<suffix>]` (the buckets bp-seaweedfs syncs). |
| `media.migrateLegacyPvc` | `auto` | Copy a still-present legacy PVC's uploads into the bucket. |
| `persistence.wpContent.size` | `10Gi` | wp-content PVC size (`media.store=pvc` only). |
| `persistence.wpContent.storageClass` | `local-path` | Set to a RWX class if you want to scale `replicas > 1`. |
| `defaultTheme` | `twentytwentyfive` | Any wordpress.org theme slug bundled with the official image. |
| `ingress.tls.issuer` | `letsencrypt-prod` | cert-manager `ClusterIssuer`. |

See `values.yaml` for the full schema, including NetworkPolicy egress
peers, OIDC role mapping, and probe tuning.

## Why Postgres (and not MySQL)?

Issue #800 specifies "bp-cnpg Postgres in tenant namespace". The
official `wordpress` image targets MySQL/MariaDB; we run it against
Postgres via the `pg4wp` mu-plugin (a `wp-content/db.php` drop-in that
intercepts `wpdb` at the PHP level and translates queries). This keeps
the per-Org footprint to one database operator (bp-cnpg) instead
of sprouting a separate MySQL operator per Organization — see the upstream
project at
https://github.com/PostgreSQL-For-Wordpress/postgresql-for-wordpress.

The `pg4wp` install is performed by the same `wp-plugin-install`
initContainer that installs `openid-connect-generic`, so the chart
needs no special image build.

## Capabilities gate

`Cluster.postgresql.cnpg.io` is rendered behind a Capabilities check on
`postgresql.cnpg.io/v1`, so a cold install before bp-cnpg is
reconciling skips the Cluster CR (and the Pod waits in
`Pending`/`CrashLoopBackOff` until bp-cnpg lands and the Cluster is
re-rendered on the next reconcile). The Sovereign's bootstrap order
MUST land bp-cnpg before bp-wordpress-tenant.

## Multi-region topology (0.5.0, ADR-0015 D2)

Placement is expressed ONLY through the shared contract, one HelmRelease of
this chart **per region**, identical except for `self`:

```yaml
openova:
  topology:
    mode: active-passive            # singleton | active-passive | active-hot-standby
    self: hw-me-east-215-a-rtz-prod # the region this release is applied in
    primary: hw-me-east-215-a-rtz-prod
    peers: [hw-me-east-215-b-rtz-prod]
database:
  topology:
    promotion: {mechanism: continuum}  # #5623 — REQUIRED for a multi-region contract: continuum (ADR-0015 D8) | manual
```

Helpers come from the library chart `platform/topology-lib` (vendored at
build). Each release renders **only its own half**:

| Region role | CNPG Cluster | WordPress | Hook Jobs | Service |
|---|---|---|---|---|
| primary (`self == primary`) | `wordpress-db-<h(self)>`, `bootstrap.initdb`, synchronous standbys = the peer and one local instance (ADR-0054, `dataDurability: required`) | `replicas: N` against the local `-rw` | rendered | mesh-global, local backends |
| replica | `wordpress-db-<h(self)>`, `bootstrap.pg_basebackup` from the primary, no sync fence | `replicas: 0` | not rendered | mesh-global, zero local backends ⇒ proxies to the primary |

- **Naming scheme**: `<database.cnpgClusterName>-<first 8 hex of sha256(region-id)>`
  (`printf %s <region-id> | sha256sum | cut -c1-8`). Stable, DNS-safe, ≤ 50
  chars, computable without the chart. `database.topology.clusterNames`
  (region-id → name) overrides it per region.
- Every member declares `spec.replica.{self,primary,source}` and
  `externalClusters` for every member over `<member>-mesh` (ClusterMesh
  global; its own via CNPG `managed.services.additional`, `selectorType: rw`;
  the peers' as zero-backend stubs). A `CiliumNetworkPolicy` admits 5432 to /
  from the peer members only.
- **Sign-on client secret** — the Organization's Keycloak runs in its home
  region only. It publishes the secret of the client `wordpress` to the store of
  every region at `openova/apps/<namespace>/oidc/wordpress`
  (`platform/keycloak/chart/templates/configmap-tenant-realm.yaml`), and each
  region's release reads it there into `<fullname>-oidc`
  (`templates/sso-client-secret.yaml`) when `oidc.issuerURL` is that Keycloak,
  `https://keycloak.<namespace>.<pool>/realms/org-<namespace>`. A release with
  another issuer takes the secret from the identity contract
  (`openova.identity`); with neither, a multi-region install is refused. The
  registration for the Sovereign's shared Keycloak
  (`templates/sso-app-registration.yaml`) is not rendered when the issuer is the
  Organization's own Keycloak: its realm holds the client already.
- **Shared Secrets** — identical bytes in every region, must exist before the
  Cluster can start: `<cnpgClusterName>-replication-ca` (`ca.crt`, `ca.key`:
  every member's `clientCASecret`) and `<cnpgClusterName>-app-credentials`
  (basic-auth: the DB owner). The CA is pulled from
  `database.topology.sharedSecrets.externalSecret.storeRef` (default
  the namespace's SecretStore `openbao`) at `<prefix>/replication-ca`; the owner credentials are the
  store value of `templates/generated-secrets.yaml` since SEC-213 (above); see
  §Shared secrets for who writes the CA.
- **Traffic follows the primary**: WordPress cannot serve against a read-only
  replica (sessions, options, wp-cron, login all write), and pointing a
  passive region's Pods at the primary's DB over the mesh would pay the
  inter-region RTT on every query and write uploads to the wrong region's
  PVC. So only the primary runs Pods; any other region's gateway reaches them
  through the global Service.
- **Media follow the primary (ADR-0015 D6).** Uploads live in the
  Sovereign's SeaweedFS bucket `replicated` (each region writes to its own
  SeaweedFS; bp-seaweedfs >= 1.3.0 `filer.sync` keeps the bucket identical in
  every region). wp-content is rebuilt from the image, so nothing in the Pod
  is region-local. `blueprint.yaml` `spec.regionLocalVolumes` declares
  `wp-content: none-needed` and `uploads: s3-replicated`; the catalyst-api /
  application-controller D6 gate refuses multi-region placement for any
  Blueprint with an unreplicated entry, and
  `scripts/check-region-local-volumes-declared.sh` fails CI on a PVC the
  blueprint does not declare.

## Media store (ADR-0015 D6)

- Plugin: [humanmade/S3-Uploads](https://github.com/humanmade/S3-Uploads)
  3.0.10 (`manual-install.zip`, sha256-pinned), baked into the runtime image
  and loaded by the `openova-media-store` **mu-plugin**
  (`image/openova-media-store.php`) — no wp-admin step, cannot be deactivated.
  Custom endpoint + path-style addressing via the plugin's documented
  `s3_uploads_s3_client_params` filter; objects are private.
- URLs: `S3_UPLOADS_BUCKET_URL` is the site's own `WP_CONTENT_URL`, so media
  URLs stay `https://<host>/wp-content/uploads/...` — existing posts keep
  working. Such a URL matches no local file; WordPress's `.htaccess` routes it
  to `index.php`, and the mu-plugin streams the object from S3 at
  `muplugins_loaded` (Range, ETag/304; a missing key falls through to the
  WordPress 404).
- Credentials: never in values. `templates/media-s3-secret.yaml` asks
  bp-reflector to copy `seaweedfs/object-storage-<bucket>`, the key that
  bp-seaweedfs makes for that bucket alone (README of bp-seaweedfs, "One key and
  one bucket for each purpose"). An Application that is upgraded keeps the pair
  it has until the copy is there. It is mounted at `/etc/openova/media-s3/` and read
  per request, so a credential filled or rotated after start is picked up.
- Code is immutable: `DISALLOW_FILE_MODS` (themes/plugins come from the image).
- Migration from a chart <= 0.5.0 install: the legacy `<release>-wp-content`
  PVC is kept (`resource-policy: keep`); the `media-migrate` hook Job copies
  its `uploads/` into the bucket (HeadObject-skip, idempotent, PVC mounted
  read-only). Delete the PVC by hand once the copy is verified.

### Shared secrets (0.5.1, fan-out 0.6.1)

Who creates the two shared Secrets:

- **Every region** renders the ExternalSecret that reads the CA from
  `externalSecret.storeRef` (default the namespace's own store, the
  SecretStore `openbao`) at `<prefix>/replication-ca` (the owner password: SEC-213, above).
  `<prefix>` defaults to `openova/apps/<namespace>/<cnpgClusterName>`, the pair
  identity. It is the same in every region; the release name is not, because
  each region's HelmRelease is named `<app>-<cluster>`.
- **Only the primary** renders the seed (`templates/shared-secrets-seed.yaml`):
  a cert-manager self-signed CA, pushed by a
  PushSecret with `updatePolicy: IfNotExists` and `deletionPolicy: None`. The
  material is written once. A re-render, a refresh, a renewed seed CA or a
  primary move never overwrites or deletes it. The new primary's seed finds
  every property present and does nothing.
- **Reaching every region (0.6.1).** Each region runs its own OpenBao and
  each region's ExternalSecret reads its own `storeRef`. So the seed pushes
  into `storeRef` AND into `vault-<peer>` for every peer in
  `openova.topology.peers`. bp-external-secrets-stores renders one
  `vault-<peer-region-id>` ClusterSecretStore per peer region; it writes into
  that peer's OpenBao over ClusterMesh (bp-openbao §peerTrust: jwt auth
  against the pushing region's OpenBao issuer, write-only on
  `secret/openova/apps/*`). No operator values are needed. A non-empty
  `seed.secretStoreRefs` replaces the default list.

### Moving the primary (Git-level, lossless)

1. Commit `openova.topology.primary: <new>` to the **current primary's**
   region file. CNPG demotes that Cluster in place and publishes
   `status.demotionToken`; its WordPress scales to 0.
2. Read that Cluster's `status.demotionToken`; commit
   `openova.topology.primary: <new>` **and**
   `database.topology.promotionToken: <token>` to the **new primary's** region
   file. CNPG promotes after replaying up to the token (RPO 0); WordPress
   scales up there and the hook Jobs run there.
3. Commit `openova.topology.primary: <new>` to every remaining peer.

Never commit step 2 before step 1 is reconciled: without a token CNPG
promotes immediately while the old primary is still writable. An unplanned
region loss has no token: commit `primary: <survivor>` to the survivor only.

### Migration from 0.4.x

`database.mode` and `pg.activeHotStandby.*` are **removed**; setting either
fails the render with the migration text (no silent downgrade).

- **Single-region installs**: nothing to do — no contract ⇒ the 0.4.x
  singleton render (one Cluster `wordpress-db`, WordPress serving).
- **Former `active-hot-standby` installs** (one release rendering
  `wordpress-db` + `wordpress-db-replica` into region A): give region A's
  release the contract with `self` = region A and pin its existing Cluster
  name — `database.topology.clusterNames: {<region-A-id>: wordpress-db}` — so
  Helm keeps the primary and its data (only the never-scheduled
  `wordpress-db-replica` is pruned). Seed the two shared Secrets in both
  regions FROM THE EXISTING CLUSTER: `wordpress-db-app-credentials` =
  `username`/`password` of the live `wordpress-db-app` Secret (bootstrap
  secrets are only read at creation, so the role keeps its current password
  and WordPress must be given that one), and `wordpress-db-replication-ca` =
  `ca.crt`/`ca.key` of `wordpress-db-ca` (or a new shared CA — CNPG then
  re-issues the replication leaf). Then add region B's release with
  `self` = region B: its Cluster `wordpress-db-<h(B)>` clones the primary over
  the mesh. With promotion `continuum` writes need region B only after
  Continuum has seen it follow; with `manual` they wait until region B streams
  (ADR-0054).

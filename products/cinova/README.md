# Cinova

The install package of Cinova, the service behind a mobile app for discovering films and series. The code lives in its own repository, `dynolabs-io/cinova`; this folder holds the card and the chart.

## Role in Catalyst

An Application Blueprint, `bp-cinova`: experimental, not sold, one instance in one region. It is unlisted until the platform has built its two images. Its place in the model is described in [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md), section 7.

| Part | What it is |
|---|---|
| API | one Deployment on port 8080; `/api/v1` and `/healthz` are public, everything else (`/internal/v1`, `/readyz`) stays inside |
| Ingestion | five CronJobs (`delta`, `full`, `enrich`, `vertical-trailers`, `notify`), each one run of the ingestion program, times in UTC |
| PostgreSQL | holds all data. Not in the chart: the capability `postgres` v1, bound at the install and read from `/bindings/db` |
| Cache | Not in the chart: an Application of [`bp-valkey-instance`](../../platform/valkey-instance/README.md), profile `cache`, in the same namespace; everything in it may be lost |

Model calls: through Axon (`bp-axon`), by the model gateway.

## Configuration

Order the cache first, then Cinova, then switch on what needs a key from outside:

| Step | Setting | What it starts |
|---|---|---|
| 1, before Cinova | an Application of `bp-valkey-instance` with the profile `cache` | the cache. `status.perCluster[].hr` of that Application shows its release name: the name of the Application with the region letter |
| 2, with the install | `cache.instance`: that release name. PostgreSQL is bound by the same order | the API. The install is refused without a cache |
| 3, once the credential `tmdb-api-key` is stored | `credentials.tmdb.enabled` | the jobs `delta` and `full`, which load the titles, and `notify`, which sends push messages to devices that allow them. The first full load runs on the next Sunday; for one at once set the schedule of `full` or start the job by hand |
| 4, once the Organization's key `cinova` of the model gateway is stored | `modelKey.enabled` | chat, search in plain language and the job `enrich` |
| 5, once `youtube-api-key` is stored | `credentials.youtube.enabled` | the job `vertical-trailers`, which fills Reels: 25 to 100 films a day, the most popular first |
| Only if the Expo account asks for a token ("enhanced push security"), once `expo-access-token` is stored | `credentials.expo.enabled` | nothing: `notify` sends with that token |

A sovereign-admin stores a credential with `PUT /api/v1/organizations/{org}/applications/{app}/credentials/{name}` and issues the key of the model gateway with `POST /api/v1/organizations/{id}/model-keys`. Store first, then switch on: a pod waits for a file that does not exist. A job that lacks a key is suspended.

The install writes the cache into `spec.dependsOn` of the Application, because the card names `bp-valkey-instance` under `depends`. That entry opens the network fence between the two releases. An Organization with several Valkey instances names the one it means in the order (`backing` with the mode `reuse`); otherwise the order is refused. When the cache is ordered after Cinova, the entry is missing and the API does not become ready.

| Setting | Meaning |
|---|---|
| `models.chat`, `models.search`, `models.enrichment` | aliases of the model gateway |
| `models.maxConcurrent` | how many calls of a model the API runs at once, 1 to 4 |
| `ingestion.jobs.<name>.schedule` | when a job starts: minute, hour, day, month and day of the week in UTC, each a number or `*` |

The form of the card takes no image, registry or host, because an Organization may set what it takes. These stay values of the chart: `global.imageRegistry`, a registry that takes the place of `ghcr.io` (empty: none); `route.host`, the public host when it is not the one of the endpoint; and `telemetry.endpoint`, the collector for traces and metrics (empty: none).

A job reads the keys at each run, the API only when it starts: restart the API after the key of the model gateway was replaced.

## Operations

- **Data:** everything that matters is in the bound database: accounts, chats, tokens, titles, ratings and watchlists. Nothing that matters is in the cache, and the chart has no volume. The programs make their tables themselves. A fresh database has no titles until the first run of `full`, which takes hours.
- **Backup:** the backup of the bound database is the only one. `bp-postgres` makes one only when its `backup` values name a bucket; without them there is none. A dump holds no statistics: after a restore run `VACUUM (ANALYZE);` in the database before people come back, or Home and a search with several filters take far too long.
- **Plan:** XL is the smallest that holds everything. In requests, with PostgreSQL and the cache at their defaults: 500m + 50m (API) + 100m (cache) = 650m and 512Mi + 128Mi + 128Mi = 768Mi, and 50m and 256Mi for each running job. L gives 667m and 2731Mi, which leaves no room for a job: a job waits. XL gives 1334m and 5462Mi, room for all five.
- **Size of the database:** Cinova starts with the default of `bp-postgres` (500m, 512Mi, `shared_buffers` 64MB), and the install of Cinova cannot ask for another. Recommended for a full catalogue: 1 core, 1Gi and `shared_buffers` 256MB, together 1150m and 1280Mi, so plan XL with room for three jobs at the same time. For that, install `bp-postgres` first as an Application of its own with the values `{"instance": {"name": "<name>", "resources": {"requests": {"cpu": "1", "memory": "1Gi"}, "limits": {"cpu": "1", "memory": "1Gi"}}, "parameters": {"shared_buffers": "256MB", "effective_cache_size": "768MB"}}}`, the name unique in the namespace; then install Cinova with the backing element `{"capability": "postgres", "alias": "db", "mode": "reuse", "instance": "<Application>"}`. A database that runs already takes the same values through its own Application: `PUT /api/v1/sovereigns/{id}/applications/{name}` replaces all `parameters`, so send those it has as well.
- **Scaling:** one replica of everything. The limit of the API on model calls counts in one process.
- **Passwords:** to change the token secret, raise `generatedSecrets.jwt-secret.epoch`, a value of the chart and not of the form, by one: the new value gets a new path and its class (`SecretProviderClass`) a new name, both together. The API starts again, and each new pod waits until the new value is there. Helm keeps the old class. The password of the cache is changed at its own Application; restart the API after that.
- **Going back to an older version:** only with Helm 4.2 or newer and server-side apply, because Helm keeps the classes: `upgrade.serverSideApply` and `rollback.serverSideApply` of the HelmRelease are `enabled`, or by hand `helm rollback <release> <revision> --server-side=true --force-conflicts`. Another way fails at a class that is there already; the next upgrade repairs that.
- **Uninstall:** it leaves every class (`SecretProviderClass`) behind, because Helm keeps them; they hold paths and no value.
- **Regions:** one (`singleton`). Two have not been tried.
- **Jobs:** a run that is cut, for example by a restart of its machine, starts again. `full` goes on where it stopped when it is started again within six days of its beginning; a later run begins anew. `kubectl create job <name> --from=cronjob/<release>-<job>` starts one by hand. A Job that ends with exit code 3 is not repeated; only `enrich` ends so, when the model does not answer. `vertical-trailers` ends well when YouTube's quota of the day is used up and goes on the next day; it fails when three searches fail, for example with a wrong key.
- **Network:** the API and the job `enrich` carry the client label of the cache (`<cache>-valkey-client`). The policy of the Organization already opens to every pod its whole namespace, DNS, OpenBao, the API server and the model gateway. The policies of this chart decide about the hosts outside: each job reaches only those in its `hosts`, the API none. The bound PostgreSQL has to run in the Organization's namespace (pods with the label `cnpg.io/cluster`); a managed one outside is not reachable.
- **Observability:** the API and the jobs push traces and metrics over OTLP to the collector of `bp-opentelemetry`; there is nothing to scrape. The collector admits them by the label `openova.io/tier` of their namespace. Without a collector they go on and lose those. The log is JSON on standard output. The names of the metrics and an alarm for a job that did not run are in `docs/ARCHITECTURE.md` and `docs/RUNBOOKS.md` of Cinova.
- **Tests:** `bash products/cinova/chart/tests/render.sh` and `function-test-render.sh`. `helm test` waits for `/readyz`, asks `/healthz`, signs in as an anonymous device, sees that an unknown token is refused, and renews its own sign-in.

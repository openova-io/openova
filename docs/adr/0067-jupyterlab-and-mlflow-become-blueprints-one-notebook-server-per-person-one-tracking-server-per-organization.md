# ADR-0067 — JupyterLab and MLflow become Blueprints: one notebook server per person, one tracking server per Organization

Status: Accepted
Date: 2026-12-31

How to read the marks: **READ** = read in this repository on `origin/main` 83af68110f, or at the upstream source named at the end, on 31 December 2026. **RAN** = seen in the trial run described below. **INFERRED** = a conclusion nobody has measured yet.

## Context

A team that trains models needs a place to write and run code beside its data, and a place that keeps what each run was given and what came out. The catalog has neither (READ): no folder of `platform/` or `products/` holds a notebook server or an experiment tracker, and `docs/ROADMAP.md` l.135 only lists MLflow as a component to watch. Langfuse is in the catalog, but it traces the calls of language models. It does not keep training runs.

Four rules decided earlier limit the choice (READ):

- **No product writes a cluster object from a Pod** (ADR-0034, X15). The right to create Pods in a namespace reaches every service account, Secret and volume claim of that namespace (ADR-0051, context). ADR-0051 admits one spawner, for agent Pods only, under five conditions.
- **The stores are the five of `docs/ARCHITECTURE.md` section 3.2**: PostgreSQL on CNPG, FerretDB, Valkey, NATS JetStream, SeaweedFS.
- **The licence must allow redistribution** (section 3.4).
- **An Application of an Organization runs in that Organization's vCluster**, and its people sign in at the Organization's own Keycloak realm.

## Decision

| # | Question | Decision |
|---|---|---|
| N1 | Notebooks: Blueprint or not? | **Yes**, `bp-jupyterlab`: the upstream single-user server, JupyterLab 4.7.0 with Jupyter Server 2.21.3, both BSD-3-Clause |
| N2 | Shape | **One Application is the notebook server of one person**: one Pod, one volume. A second person installs a second Application. No hub, no spawner, no controller |
| N3 | Data stores | None of the five. Notebooks are files on the Application's volume. Data comes through bindings the Application declares |
| N4 | Sign-in | A gate (oauth2-proxy v7.15.6, MIT) in the same Pod, against the Organization's realm. It admits the Organization's group **and** only the one owner named at the install. JupyterLab listens on `127.0.0.1` and its own token is off |
| N5 | Apart from other Organizations | The vCluster, the Organization fence and the rules under "How a notebook is kept apart" |
| E1 | Tracking of experiments: Blueprint or not? | **Yes**, `bp-mlflow`: MLflow 3.19.0, Apache-2.0 |
| E2 | Shape | **One tracking server per Organization** |
| E3 | Data stores | Runs, parameters, metrics and the model registry in PostgreSQL, by the capability `postgres` v1, on an instance of the Organization and never on one of the platform's own. Files of a run in SeaweedFS, by `object-storage` v1. The server hands the files through (`--serve-artifacts`), so no client holds the key of the bucket |
| E4 | Sign-in | The same gate in the same Pod, admitting the Organization's group. MLflow listens on `127.0.0.1`. Its own user list (`basic-auth`, a second database of users with a password for its administrator) stays off |
| E5 | How a program signs in | With a short-lived token of the Organization's realm, issued to a client of that program and made out to the tracking server (audience). The gate checks it. No static key |
| E6 | How a notebook reaches the tracking server | A small proxy container in the notebook's Pod fetches that token and adds it. Code in the notebook calls `127.0.0.1` and holds no secret |

Both are upstream programs in upstream images. The platform writes charts, no service in Python (ADR-0034, P18).

### What each candidate is

All READ at the source at the version named, but the results, which are this record's.

| Candidate | Version | Licence | Data stores | Result |
|---|---|---|---|---|
| JupyterLab | 4.7.0 | BSD-3-Clause | files on its volume; the kernel keeps its input history there in a small SQLite file (RAN) | **chosen** |
| JupyterHub, with its Kubernetes chart | 6.3.0 | BSD-3-Clause | SQLite, PostgreSQL or MySQL | no: its hub creates Pods and reads Secrets |
| Kubeflow Notebooks | 2.0.0 | Apache-2.0 | objects of the Kubernetes API; no database library in its controller or backend | no: a beta that must come as part of a whole Kubeflow, with a controller that may act in every namespace |
| code-server | 4.151.0 | MIT | files in its home folder | no: an editor, not a notebook |
| marimo | 0.26.1 | Apache-2.0 | files: each notebook is a `.py` file | no: a notebook format of its own |
| MLflow | 3.19.0 | Apache-2.0 | PostgreSQL, MySQL, SQLite or SQL Server; files in S3 | **chosen** |
| Aim | 3.29.1 | Apache-2.0 | its own embedded RocksDB, and SQL | no: its runs lie in a store that is not one of the five |
| ClearML server | 2.4.0 | SSPL v1 | Elasticsearch, MongoDB, Redis | no: licence and all three stores |
| Weights & Biases server | 0.86.0 | repository MIT; the server asks for a licence key of the vendor | MySQL and a cloud's object store in production | no: it does not run without the vendor's key, and MySQL is not supported |

### How a notebook is kept apart

A notebook runs any code its owner types or copies from somewhere. The chart therefore treats that code as untrusted.

| Toward | What holds | State |
|---|---|---|
| Another Organization | Its own vCluster. On the host, the Organization fence denies traffic from and to other namespaces, with named exceptions for name resolution, sign-in and the agent services | READ, `core/controllers/organization/internal/gitops/manifests.go` |
| The cluster | No service-account token in the Pod; the fence `org-fence-api` denies the API server; no privilege, no root, no host path; no Service that opens a port of a node | the fence READ, the rest for the chart |
| A colleague in the same Organization | Only the owner passes the gate. JupyterLab does not listen outside the Pod. A network policy of the chart admits the web gateway, on the gate's port only | the gate RAN, the policy for the chart |
| The keys of the gate and of the proxy | Mounted as files into those two containers only. The Pod does not share its process list | for the chart |
| The other work of the Organization | The Pod counts in the customer's plan and has its own limits | for the chart |

Three things it does **not** do:

- **The fence denies no traffic to the internet** (READ, `manifests.go` l.1913). A notebook can load packages, and it can also send out data its owner may read. A closed notebook needs an egress rule in the chart, switched on at the install.
- **The containers of one Pod share its network.** Notebook code can reach the proxy and can therefore write to the Organization's tracking server under the notebook's name. That is the purpose, and it is also the limit: the token opens nothing else.
- **Inside one tracking server everybody admitted has the same rights.** A member can change or delete a colleague's run. A team that needs a wall installs a second tracking server.

### What the platform does not give

- **No training service.** There is no scheduler for training jobs and no training across several machines: `platform/` holds no such component. A notebook trains inside the limits of its own Pod.
- **No graphics card by itself.** A notebook can ask for one only where the Sovereign has nodes that carry them.
- **No shared editing** of one notebook by two people. They share files through Git.
- **No path from the registry to serving.** A model registered in MLflow is not put behind the model gateway by this record.

## The trial run

RAN on 31 December 2026, once, on a Linux build machine, as separate processes: Keycloak 26.3.3 with a throwaway realm, PostgreSQL 16.16, SeaweedFS 4.22, MLflow 3.19.0, JupyterLab 4.7.0, two gates oauth2-proxy v7.15.6, and Envoy 1.40.2 as the proxy of E6. The realm had an owner, a second member of the group, and a person outside the group.

| Tried | Seen |
|---|---|
| Notebook without a sign-in | 401 |
| The owner signs in on Keycloak's page | JupyterLab opens |
| A member who is not the owner; a person outside the group | 403 for both, after a correct password |
| The owner starts a kernel through the gate and runs code over its web socket | the code runs |
| That code writes a run to MLflow with a parameter, a metric and a file, and reads all three back | read back; no secret, token or cloud key in the kernel's environment |
| Where it lies | the run and its parameter as rows in PostgreSQL, the file as an object in the bucket; no file on MLflow's own disk |
| Tracking server without a sign-in; with a token made out to another service | 401 for both |
| Tracking server with a token made out to it | 200 |
| A member on the tracking page; a person outside the group | the page opens and the owner's experiment is there; 403 |
| MLflow called directly, past the gate, with the public host name | 200: **it asks nobody who he is** |

The last row is why both programs must listen on `127.0.0.1` in the gate's own Pod, and why neither gets a Service of its own.

A scripted HTTP client stood in for the people: "opens" means that the page was served after the sign-in, not that somebody looked at it.

Not tried: a browser, containers, a vCluster, the Organization fence, TLS, bindings, an image of the platform's registry. The run shows that the products and the sign-in fit together. It does not show the separation of Organizations; an installation must.

## What the rows that build it must settle

1. **The way to the bucket.** The object store admits the namespaces of Organizations on port 8333 (READ, `platform/network-policies/chart/templates/allow/seaweedfs.yaml`). The fence on the Organization's side names only `kube-system`, `keycloak` and the agent services, and a deny wins. So a Pod in a vCluster does not reach the bucket today (INFERRED). The fence needs a narrow exception: the Pods of the S3 gateway, port 8333, nothing else of that namespace. Without it `bp-mlflow` cannot keep files.
2. **The image of MLflow.** The plain upstream image has neither a PostgreSQL driver nor the S3 library. The upstream image with the suffix `-full` installs both (READ, `docker/Dockerfile.full` and `pyproject.release.toml`). It is taken through the platform's registry, by digest.
3. **The proxy of E6.** Envoy's client-credentials injector worked in the run, but Envoy itself marks that interface as work in progress. The building row takes it pinned by digest. If it does not hold, the replacement keeps E5 and E6 as written: a realm token, never in reach of the notebook's code.
4. **MLflow's settings.** The public host in its list of allowed hosts, or every page answers 403. Telemetry off. Its job runner, which is on by default, off: it would run work inside the tracking server.
5. **Clients of the realm.** One for each gate and one for each notebook's programs, registered as the platform's other Applications do it, with the audience of the tracking server on the last.
6. **Data.** The volume, the database and the bucket are in the backup. Taking an Application away says what happens to them before it does it.
7. **Acceptance on an installation.** Two Organizations, each with a notebook: neither reaches the other's notebook, tracking server, database or bucket, and neither notebook reaches the API server.

## Patterns

- **Zero trust, least privilege per workload:** each program has a gate of its own, and a token is good for one audience.
- **Sidecar** for the sign-in and for the outgoing token, because neither program carries the platform's sign-in and neither is changed.
- **Smallest blast radius:** one server per person for code that is not trusted, one server per Organization for records that are shared.
- **Bounded context:** MLflow owns runs and models; the notebook knows it only by its published interface.
- **Capability contracts** (ADR-0020) for both stores, so the implementation can change without the Blueprint.

## Alternatives rejected

**JupyterHub.** It is the usual answer for many people, and its database could be PostgreSQL. Its Kubernetes chart gives the hub the right to create and delete Pods, volume claims, Services and **Secrets** in its namespace, and to read them (READ, `hub/rbac.yaml`). X15 refuses that. ADR-0051 shows what it takes to admit one spawner, and here the platform already has what a hub adds: the catalog installs, Keycloak signs in, the plan counts. The price of the decision is one install per person. If an Organization with many notebook users makes that a burden, a later record can weigh a hub under the conditions of ADR-0051.

**One JupyterLab shared by a team.** All would share one file tree, one process list and one limit, and every kernel could read every other person's data.

**Kubeflow Notebooks.** Its own page calls it a beta and says it must be deployed as part of a Kubeflow platform, with Kubeflow's own access control. Its controller holds a ClusterRole that creates and deletes StatefulSets, Services and service accounts and opens a shell in Pods (READ). That is a second platform inside the platform.

**code-server and marimo.** Both licences fit. The first is an editor and can be a Blueprint for another reason. The second keeps each notebook as a Python file of its own form; `.ipynb` files, the form JupyterLab writes, must be converted first.

**Aim, ClearML, Weights & Biases.** The table gives the reason for each: a store of its own, a licence that does not fit with three stores that are not supported, a key of the vendor.

**Langfuse as the tracker.** It keeps traces of language-model calls. It has no registry of trained models, and using it for both would mix two contexts.

**MLflow's own user list.** It would be a second place where people are admitted and, worse, not removed when they leave the realm.

**No notebook, only a tracking server.** Teams would then run notebooks on their laptops and carry the Organization's data out to them.

## Consequences

- Two Blueprints join the catalog when their rows are built. Until then the catalog has neither, and no document may say otherwise.
- The Organization fence gets one more narrow exception, for the object store. Other Applications with a bucket gain by it too.
- Two more upstream projects to follow. Both release often; the versions here are those of the trial, and the building rows take the newest stable ones.
- It can be reversed: notebooks are plain files, and runs are rows in PostgreSQL and objects in a bucket, read back through MLflow's published interface.

## Shipped via

This record only. Nothing is installed by it. The rows that build `bp-jupyterlab`, `bp-mlflow` and the fence's exception follow in `docs/ledger/plan.yaml`.

## Sources

| Subject | Source, at the tag of the version named |
|---|---|
| Licences | the licence file of `jupyterlab/jupyterlab`, `jupyter-server/jupyter_server`, `jupyterhub/jupyterhub`, `jupyterhub/zero-to-jupyterhub-k8s`, `kubeflow/notebooks`, `coder/code-server`, `marimo-team/marimo`, `mlflow/mlflow`, `aimhubio/aim`, `clearml/clearml-server`, `wandb/server`, `oauth2-proxy/oauth2-proxy` |
| JupyterHub: databases | `docs/source/explanation/database.md` |
| JupyterHub on Kubernetes: rights of the hub | `zero-to-jupyterhub-k8s`, `jupyterhub/templates/hub/rbac.yaml` on its main branch, which carries JupyterHub 6.3.0 |
| Kubeflow Notebooks: beta, part of a platform, access control, rights, stores | `README.md`, `workspaces/controller/manifests/kustomize/base/manager/role.yaml`, both `go.mod` files |
| code-server, marimo: where their files lie | `docs/FAQ.md`; `README.md` |
| MLflow: databases, images, own user list, host check, job runner, telemetry | `mlflow/store/db/db_types.py`, `docker/Dockerfile`, `docker/Dockerfile.full`, `pyproject.release.toml`, `mlflow/server/auth/`, `mlflow/server/fastapi_security.py`, `mlflow/environment_variables.py` |
| Aim: its stores | `setup.py` |
| ClearML server: its stores | `docker/docker-compose.yml` |
| Weights & Biases server: the licence key, its stores | `README.md` and `LICENSE` on its main branch; 0.86.0 is its newest release |
| Envoy: the client-credentials injector | `api/envoy/extensions/http/injected_credentials/oauth2/v3/oauth2.proto` |

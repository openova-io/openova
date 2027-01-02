#!/usr/bin/env bash
# local-pack.sh - bring the local provider pack up on this host, prove a claim, take it down.
#
# The local pack (infra/providers/local) starts the machines of a Sovereign as privileged
# containers on one host with Docker, and boots each control-plane machine with the shared
# template infra/providers/_shared/cloudinit-control-plane.tftpl. This script is how CI (the
# workflow .github/workflows/conformance-local.yaml) and later suites use it:
#
#   bash scripts/local-pack.sh image
#   bash scripts/local-pack.sh charts [--changed <file>]
#   bash scripts/local-pack.sh up --regions <1|2> --branch <name> --commit <sha> [--changed <file>] [--kit <folder>] [--kit-key <file>] [--variables <file>] [--mirror <file>] [--after-apply <command>]
#   bash scripts/local-pack.sh discovery
#   bash scripts/local-pack.sh claim
#   bash scripts/local-pack.sh restart <gates.json>
#   bash scripts/local-pack.sh collect
#   bash scripts/local-pack.sh down
#   bash scripts/local-pack.sh --self-test
#
# image      The machine image of every machine, built once per host and content of the
#            module's folder image/: named catalyst-local-machine:<the first 16 hex digits of
#            the module's own digest of that folder, local.image_digest>; an image of that name
#            that is already there is used as it is. Otherwise docker build (BuildKit) builds it
#            with every step and its time in the log, at most IMAGE_ATTEMPTS attempts, each
#            stopped after IMAGE_ATTEMPT_LIMIT seconds, so that a download that stalls ends the
#            attempt and is tried again instead of holding the apply until the provider gives up
#            (it builds without any output and fails only when its 20 minutes are over). A failed
#            attempt prints the last build step it reached. Prints the name as its only line of
#            standard output and writes it to LOCAL_PACK_DIR/machine-image. Every apply of the
#            module passes the name as machine_image, so the module itself builds nothing.
# charts     Prints, from the source, which charts the pack installs and from where. Flux
#            applies the Kustomization bootstrap-kit, whose path the local module sets to the
#            kit KIT_PATH (written by scripts/generators/local-kit.py: the slot files of
#            clusters/_template/bootstrap-kit of the releases the pack runs and of their
#            dependencies, and the pack's own files). Each slot's HelmRelease takes its chart from
#            a HelmRepository at PUBLISHED_URL, at the version the slot pins: the chart that
#            blueprint-release.yaml published from main, not the chart of the change under test.
#            The kit writes that URL as oci://${REGISTRY_HOST:=ghcr.io}/${REGISTRY_PATH_CHARTS:=
#            openova-io}; the plan reads each such variable as its default (flux_defaults), and up
#            sets the pack's variables to the same registry (PUBLISHED_VARIABLES).
#            The release local-path takes the upstream chart from the GitRepository of
#            rancher/local-path-provisioner. With --changed <file> (one changed path per line,
#            relative to the tree) a release whose chart is published from a folder of this tree
#            (platform/<name>/chart, products/<name>/chart) is marked TREE when a changed path lies
#            in that folder or in the folder of one of its file:// dependencies (kit_plan). Its
#            last line says which catalyst-api image the console runs (api_plan): TREE when a
#            changed path is a path the image is built from (api_sources: the Containerfile
#            API_CONTAINERFILE and every source it copies from the build context, the root of the
#            tree, as catalyst-build.yaml builds it); otherwise the image that the chart of the
#            console release names (images.catalystApi.tag), the one main published. When it is
#            TREE, the console release CONSOLE_RELEASE is marked TREE too (api_chart): the image of
#            a commit runs under the chart of that commit, which wires the environment it reads.
# up         First checks that every tool it runs is on PATH (up_tools: docker, git, jq, yq,
#            python3, curl, tofu, kubectl, go, oras, cosign; helm when a chart comes from the
#            tree) and refuses, naming the missing one, before it starts anything.
#            Writes the module inputs from the contract fixture of 1 or 2 regions (one
#            control-plane machine per region; one worker machine in the primary region, none
#            elsewhere) and the machine image of image above (built there when it is not yet
#            on this host), builds the kit artifact of <commit> (kit_build, below), runs tofu
#            init and apply, connects the kit's registry to the pack's network (kit_attach),
#            then on each control-plane machine puts the pull credential of GHCR_USER and
#            GHCR_TOKEN into the Secret flux-system/ghcr-pull once Flux has rendered it (within
#            PULL_SECRET_LIMIT seconds, see pull_secret); waits for the template's marker
#            cloud-init-complete; waits until every HelmRelease of the kit core is Ready (CORE
#            below in every region, and the console release CONSOLE_RELEASE in the primary
#            region) and the Deployment catalyst-system/catalyst-api of the primary region is
#            available. For a kit that holds the DNS front with its host port 53 (resolver_plan:
#            the hand-over kit; not the pack's own kit), the machines get the host's upstream name
#            servers in place of Docker's resolver before any machine is created, or up stops
#            there when the host has none; after the kit core it waits for the front on every
#            node and for an answer of every machine's resolver (resolve_judge).
#            With two regions it then connects their mesh the way the parent does
#            after phase 1 (AutoEstablishClusterMesh in
#            products/catalyst/bootstrap/api/internal/handler/clustermesh.go), which never runs
#            here because the pack has no parent. The mesh API server of each region runs
#            because the pack's mesh layer (local.mesh_self_patch of infra/providers/local/main.tf,
#            NET-131) reaches bp-cilium through the Kustomization sovereign-tls, which builds once
#            kit slot 12a has written the ConfigMap sovereign-tls-vars (mesh_layer_inputs). In each
#            region the Secret
#            kube-system/cilium-clustermesh gets one entry per peer (the peer's endpoint, the CA
#            of its Secret cilium-ca and the client certificate of its Secret
#            clustermesh-apiserver-remote-cert), the DaemonSet cilium gets a host alias
#            <peer cluster name>.mesh.cilium.io for the peer's mesh endpoint, and cilium,
#            cilium-operator and clustermesh-apiserver restart. Cluster names, endpoint
#            addresses and the dial port come from the module output network_registry. It waits
#            until every Cilium agent of every region reports every peer cluster ready, within
#            10 minutes. It then writes, under LOCAL_PACK_DIR:
#              <region code>.kubeconfig   one per region, the API server at the machine address
#              session                    the raw catalyst_session cookie value of an owner,
#                                         minted with the console's own signer (mode 600)
#              env                        CONSOLE_URL, DEPLOYMENT_ID, REGION_A, REGION_B (region
#                                         codes) and SESSION_TOKEN_FILE
#            CONSOLE_URL is http://127.0.0.1:CONSOLE_PORT, a port forward of this host to the
#            Service catalyst-system/catalyst-api of the primary region; every console path the
#            suite calls (/api/ and /catalyst/) is served by that Service. Exit 0 only when all
#            of this holds and the console answers /readyz there. Time limits: 15 minutes from
#            the apply to the marker, 40 minutes from the apply to the kit core and the console.
#            While it waits it prints, every 2 minutes and per region, the kit core releases
#            that are not Ready and every other HelmRelease that is not Ready. When a time
#            limit ends the wait, it first prints the state of every region: every HelmRelease
#            and Flux Kustomization with its Ready status, reason and message, every pod
#            that does not run with the reason, and the last log lines of such pods.
#            The kit artifact (SOV-510): every machine installs the tree the way a Sovereign
#            installs a release, from no Git source. kit_build builds the kit of <commit> with
#            the release builder (sovereign-ops release-build --kit-only, the kit only), signs it
#            by digest with a key pair made for the run (or up --kit-key) and pushes it to the
#            registry of the run (tests/hermetic/lib/kit-registry.sh), which joins the pack's
#            network at host KIT_HOST; the module inputs name it (CATALOG_URL, RELEASE_VERSION
#            and the public key RELEASE_PUBLIC_KEY_B64), and the first boot verifies it before
#            Flux applies anything. The kit charts of the change: first, with the plan of charts
#            for --changed <file> (without it, every chart is the published one), up writes
#            LOCAL_PACK_DIR/kit-charts.txt and LOCAL_PACK_DIR/tree-charts.tsv (the TREE releases).
#            Those are packaged from <commit>, with the image pins that wait for the next cut
#            when the caller wrote them onto this tree (tree_object), into the registry of the run
#            (tree_push), and the
#            kit artifact gives each its chart from there (kit_source, tree_patch); the wait
#            above also waits until chart_judge finds each of them installed from the tree
#            (Ready where the region's core needs it). The verdict of each, per region, is
#            appended to kit-charts.txt. A file named that does not exist stops up.
#            The plan and the image are read from this tree, and the pack installs <commit>: when
#            anything comes from the tree, up stops before the apply unless this tree is checked
#            out at <commit> (tree_commit), and it stops when the image comes from the tree and
#            the console release does not (api_console).
#            The catalyst-api image of the change: when api_plan says TREE, up builds the image
#            from this tree with API_CONTAINERFILE before the apply (api_build), named
#            API_REPO:tree-<the first 12 hex digits of the commit of the tree> and never pushed;
#            once the boot template is complete it loads it into the containerd of k3s on every
#            machine of the pack, each of which must hold it under one digest (api_load_pack); and
#            the kit artifact gives the console release the value images.catalystApi.tag of that name.
#            After the console's API is available, up waits until every pod of the Deployment
#            catalyst-system/catalyst-api of the primary region reports that digest as its
#            imageID (api_judge); without TREE it waits until they run and names the image and
#            imageID they run. A secondary region holds no catalyst-api (slot 13 suspends the
#            console release there): that is said, not judged. Each line goes to the log and to
#            LOCAL_PACK_DIR/api-image.txt. Both overrides (charts and image of the tree) are
#            written into the kit artifact before it is signed (kit_source).
#            The inputs of a scenario (tests/hermetic/handover, SOV-210); without them up runs as
#            above. --kit <folder>: a kit folder of the tree (with a kustomization.yaml whose
#            resources lie in clusters/_template) whose resources the kit artifact's LOCAL_KIT
#            lists instead of its own (kit_rebase); the chart plan reads it. --kit-key <file>:
#            the cosign key that signs the kit artifact instead of a key of the run; its public
#            half must be RELEASE_PUBLIC_KEY_B64 of the variables. --variables <file>:
#            lines KEY=VALUE set into the module input variables (vars_override), after
#            PUBLISHED_VARIABLES; a key the fixture's variables do not hold stops up. --mirror <file>: the body of
#            registries.yaml instead of MIRROR and of LOCAL_PACK_REGISTRY_MIRROR (mirror_file).
#            --after-apply <command>: run once right after the
#            apply as one command line of bash (after_apply; a path in it that holds a space is
#            quoted), with the pack's network and every machine container as its arguments
#            (machines); a failure stops up.
# discovery  Runs the suite tests/acceptance/sovereign against the pack, with the env file, as a
#            run that requests no journey and no gate check (run --run-in local --journeys ''),
#            so that its discovery leaves out the steps that only the journeys need. It passes
#            when the discovery steps D0.1 (the session is an owner of this deployment), D0.2
#            (each kubeconfig is the region it claims; the console lists both regions) and
#            D0.10 (every Cilium agent of each region holds the gateway addresses of the other
#            region's nodes as reserved:ingress, which needs the mesh that up connects) pass,
#            within 10 minutes. The other discovery steps are not judged here.
# claim      In each region, creates a claim of 1 GiB that names no storage class and a pod
#            that mounts it, and passes when the claim is Bound within 5 minutes on the
#            cluster's default storage class. Removes both after.
# restart    <gates.json>: restarts the first worker of region A and then catalyst-api, and judges
#            what comes back: the Go tool tests/acceptance/sovereign/cmd/pack-restart (its doc).
# collect    Writes evidence of every machine under LOCAL_PACK_DIR/evidence (cloud-init status
#            and log, k3s journal, nodes, pods, jobs, HelmReleases, Flux objects, the state
#            report of the region, warning events, the console's pods and log, and what each
#            Cilium agent reports of its peer clusters). For every container that restarted it
#            writes restarts.txt (the container, its restart count and its last termination:
#            exit code, reason, signal, start, end and the end of the termination message) and
#            restarts-previous-logs.txt (the last lines of the log of its previous run), so that
#            a restart names its container and its cause. Of the image-signature policy
#            cosign-verified it writes the log of Kyverno's admission controller (every
#            container, 400 lines each), the events and report results naming the policy, the
#            policy itself, and the type and registry hosts of the pull Secret it names in the
#            namespace kyverno (never the credential). It never fails. It copies the kit
#            chart plan of up and, for the charts of the tree, the last verdicts and the
#            HelmRelease and HelmChart they were read from (with the error of a failed read), and
#            the catalyst-api image of up: api-image.txt, the build log and, per region, its last
#            verdict and the Deployment and pods it was read from. Of restart it copies every file
#            restart-*: when the region did not come back, restart-databases.txt says why each
#            database cluster that is not whole is not.
#            The kubeconfigs, the session and the module inputs are not copied there.
# down       Stops the port forward, then removes what up started: tofu destroy of the machines,
#            docker volume rm of each volume of the pack (each within VOLUME_LIMIT seconds; the
#            provider allows a volume only 30), tofu destroy of the rest. Exit 0 when nothing was
#            started, or when after that no container, volume or network of the pack is left;
#            otherwise exit 1 naming what is left.
#
# LOCAL_PACK_REGISTRY_MIRROR, when set and not empty, is the body of the machines' registry file
# instead of MIRROR below (write_tfvars): the repository's own runner passes MIRROR's mirrors with
# its pull-through caches before the same upstreams, and adds entries for ghcr.io, quay.io and
# registry.k8s.io, which MIRROR does not have, for the images the kit pulls by those names; every
# image keeps its name and digest and only its bytes come from a cache that lasts between runs. The runner gives it to act as an
# environment variable, so it reaches the pack in any checkout of the tree, also in the fresh one
# the step Checkout of conformance-local.yaml makes since it names a ref. Unset or empty (act's
# --env NAME without a value), the file is MIRROR. up --mirror <file> replaces both (mirror_file).
# up logs which file the machines got.
# LOCAL_PACK_UPSTREAM_DNS, when set and not empty, names the host's upstream name servers
# (addresses separated by spaces or commas) instead of /run/systemd/resolve/resolv.conf or
# /etc/resolv.conf of the host (host_upstreams). up reads them only for a kit that holds the DNS
# front with its host port 53 (resolver_plan): every machine then resolves through them, not
# through Docker's 127.0.0.11, whose port 53 the front takes.
# LOCAL_PACK_DIR defaults to $RUNNER_TEMP/local-pack (CI) or /tmp/local-pack. Requires bash,
# python3 with PyYAML, docker with BuildKit (buildx), timeout, tofu, kubectl, yq (v4), curl, go,
# git, jq, oras and cosign (the kit artifact), and helm when a chart of the tree is installed;
# charts needs kubectl and yq; --self-test needs bash, timeout, python3, kubectl (its kustomize),
# yq, jq, git and go. The machines expose no node port: the gateway binds host ports on the machine
# addresses, and the console address is a port forward through the API server.
# Exit codes: 0 pass; 1 fail; 2 wrong usage.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# SOV-510: build, sign, serve and verify the kit artifact (shared with the hand-over scenario).
# shellcheck source=tests/hermetic/lib/kit-registry.sh
. "$ROOT/tests/hermetic/lib/kit-registry.sh"
MODULE="$ROOT/infra/providers/local"
FIXTURES="$ROOT/infra/providers/_contract/fixtures"
SUITE="$ROOT/tests/acceptance/sovereign"
DIR="${LOCAL_PACK_DIR:-${RUNNER_TEMP:-/tmp}/local-pack}"
BIN="$DIR/bin/sovereign-acceptance"
REPO_URL="https://github.com/openova-io/openova"
STORAGE_CLASS="local-path"
# The pack's profile: write_tfvars writes its spec.storage.driver as the module input storage_driver.
PROFILE="$MODULE/profile.yaml"
# The kit core: the HelmReleases that must be Ready in every region before up exits 0. They
# carry the network, the certificates, Flux itself, the default storage class and the policy
# library, whose NodePort ban gate check FND-G05 requires in every region.
CORE="bp-gateway-api bp-cilium bp-cert-manager bp-flux storage-ready local-path bp-kyverno-policies"
# The console release. The primary region must have it Ready too; a secondary region holds it
# suspended (slot 13 of the kit), so it is not judged there.
CONSOLE_RELEASE="bp-catalyst-platform"
# The kit of the pack (charts in the header) and the registry its own charts are published to.
KIT_PATH="clusters/_template/providers/local/kit"
PUBLISHED_URL="oci://ghcr.io/openova-io"
# The registry keys of the pack's variables (contract C5), set by up before --variables: the kit's
# chart sources read oci://${REGISTRY_HOST}/${REGISTRY_PATH_CHARTS}, which these make
# PUBLISHED_URL, as the parent serves them to a child (origin and consumed registry alike). The
# contract fixture names a parent registry that does not exist.
PUBLISHED_VARIABLES="REGISTRY_HOST=ghcr.io
REGISTRY_SCHEME=https
ORIGIN_REGISTRY_HOST=ghcr.io
ORIGIN_REGISTRY_SCHEME=https
REGISTRY_PATH_CHARTS=openova-io"
# The pack's kit folder in the kit artifact (the folder the module names; up --kit lists another
# folder's resources there), the host of the run's kit registry in the machine network, and the
# folder of that registry that holds the packaged charts of the tree (kit_build).
LOCAL_KIT="clusters/_template/providers/local/kit"
KIT_HOST=250
TREE_CHARTS="tree-charts"
# The image of catalyst-api, the console's API (the Deployment catalyst-system/catalyst-api of the
# console release): catalyst-build.yaml builds it with this Containerfile, the root of the tree as
# its build context, and pushes it to API_REPO; the chart of the console release names its tag
# (images.catalystApi.tag; the pack sets no global.imageRegistry). A build from the tree (up) has
# at most API_IMAGE_ATTEMPTS attempts of at most API_IMAGE_ATTEMPT_LIMIT seconds: the same build
# took 159 seconds in the job build-api of catalyst-build.yaml on 27 November (a download in it may
# stall, as in image). A machine's k3s has API_LOAD_LIMIT seconds to answer ctr before the load.
API_CONTAINERFILE="products/catalyst/bootstrap/api/Containerfile"
API_REPO="ghcr.io/openova-io/openova/catalyst-api"
API_IMAGE_ATTEMPTS=2
API_IMAGE_ATTEMPT_LIMIT=600
API_LOAD_LIMIT=300
CONSOLE_PORT=18080
SIGNER_DEFAULT="/var/lib/catalyst/handover-jwt-private.pem"
# The machine image (image): the build took 34 to 108 seconds on the CI runner until 19 November
# 06:10 UTC, then 280 seconds, 714 seconds and more than 20 minutes for the same input while a
# download inside it was slow. An attempt that has not finished in 300 seconds is stopped and
# the build starts again; the steps it finished stay in the build cache.
IMAGE_NAME="catalyst-local-machine"
IMAGE_ATTEMPTS=3
IMAGE_ATTEMPT_LIMIT=300
# down: the most seconds docker volume rm may take for one volume of the pack (the slowest
# measured took more than 50, see cmd_down).
VOLUME_LIMIT=300
MARKER_LIMIT=900
PULL_SECRET_LIMIT=600
CORE_LIMIT=2400
DISCOVERY_LIMIT=600
CLAIM_LIMIT=300
MESH_LIMIT=600
# collect: at most RESTART_MAX restarted containers per region, PREVIOUS_TAIL log lines each.
# The cause comes before the shutdown: kvstoremesh logs about 45 lines between its lease
# expiring and its last line, so 40 lines held the exit but not why.
RESTART_MAX=40
PREVIOUS_TAIL=150
# What a Cilium agent says of its peer clusters: "<cluster name>=<true|false>;" per peer. The
# same read as Command of products/catalyst/bootstrap/api/internal/meshagents/meshagents.go.
MESH_STATUS='jsonpath={range .cluster-mesh.clusters[*]}{.name}={.ready};{end}'
# up: the DNS front of the kit. When the kit holds FRONT_RELEASE and the pack sets
# FRONT_HOSTPORT_KEY to "true" (local.pack_substitutes of infra/providers/local/main.tf), its
# DaemonSet FRONT_DAEMONSET binds host port 53 on every node, and Cilium then sends a machine's
# query to any loopback address on port 53 to it: Docker's resolver 127.0.0.11 too, the one every
# machine has (local.machine_resolver_step of the module says why). For such a kit, and only for
# it, up gives the machines the host's own upstream name servers (resolver_plan, the module input
# machine_nameservers), stops before any machine is created when the host has none, and once the
# kit core is Ready and the front has a Ready Pod on every node (it is Ready before its Pods are,
# install.disableWait of slot 11; at most FRONT_LIMIT seconds later: bp-powerdns took 4 minutes
# more than the core in region-b of the hand-over scenario) asks every machine to resolve a name
# (resolve_lines, at most RESOLVE_ATTEMPTS times; resolve_judge). For any other kit none of this
# happens and the machines' first boot is unchanged.
FRONT_RELEASE=bp-powerdns
FRONT_HOSTPORT_KEY=POWERDNS_DNSDIST_HOSTPORT
FRONT_DAEMONSET=powerdns/dnsdist
FRONT_LIMIT=900
RESOLVE_ATTEMPTS=3
# The host's name servers (host_upstreams): systemd-resolved's list of its upstream servers where
# it runs, otherwise the host's resolver file. LOCAL_PACK_UPSTREAM_DNS overrides both.
RESOLVED_CONF=/run/systemd/resolve/resolv.conf
HOST_RESOLV_CONF=/etc/resolv.conf
# Body of /etc/rancher/k3s/registries.yaml on every machine. docker.io goes through the
# public mirror.gcr.io. The kit's charts pin images to harbor.openova.io/proxy-*; those go to
# the upstream registries, and to harbor.openova.io itself only when every endpoint fails
# (lab test CLD-055, docs/ledger/plan/spikes/CLD-055.md). The $2 is the registry's, not bash's.
# shellcheck disable=SC2016
MIRROR='mirrors:
  docker.io:
    endpoint:
      - "https://mirror.gcr.io"
  harbor.openova.io:
    endpoint:
      - "https://ghcr.io"
      - "https://quay.io"
      - "https://registry.k8s.io"
      - "https://mirror.gcr.io"
      - "https://registry-1.docker.io"
    rewrite:
      "^proxy-(ghcr|quay|k8s|dockerhub|docker)/(.*)": "$2"'

log() { echo "[local-pack $(date -u +%H:%M:%S)] $*"; }
die() { echo "local-pack: $*" >&2; exit 1; }
usage() { sed -n '9,17p' "${BASH_SOURCE[0]}" | sed 's/^# //' >&2; exit 2; }

# --- pure parts (covered by --self-test) -------------------------------------------------

# write_tfvars <fixture> <out> <deployment id> <branch> [<machine image>]: the fixture with the
# values of this script; every region keeps its code and role. The primary region gets one
# worker, the others none: catalyst-api must not run on a control-plane node
# (catalystApi.avoidControlPlane in slot 13 of the kit), and the console runs only in the
# primary region. A machine image given is the module input machine_image. The machines'
# registry file is LOCAL_PACK_REGISTRY_MIRROR when it is set and not empty, MIRROR otherwise.
# The input storage_driver is spec.storage.driver of PROFILE; a profile without it is refused.
write_tfvars() {
  local driver
  driver="$(yq '.spec.storage.driver' "$PROFILE")" || return 1
  case "$driver" in "" | null) echo "local-pack: $PROFILE gives no spec.storage.driver" >&2; return 1 ;; esac
  MIRROR="${LOCAL_PACK_REGISTRY_MIRROR:-$MIRROR}" python3 - "$1" "$2" "$3" "$4" "$REPO_URL" "$STORAGE_CLASS" "$driver" "${5:-}" <<'PY'
import json, os, sys
fixture, out, dep, branch, repo, sc, driver, image = sys.argv[1:9]
v = json.load(open(fixture))
v.update({"deployment_id": dep, "gitops_repo_url": repo, "gitops_branch": branch,
          "default_storage_class": sc, "storage_driver": driver, "registry_mirror_yaml": os.environ["MIRROR"]})
if image:
    v["machine_image"] = image
for r in v["regions"]:
    r["worker_count"] = 1 if r.get("role") == "primary" else 0
fd = os.open(out, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
with os.fdopen(fd, "w") as f:
    json.dump(v, f, indent=2)
    f.write("\n")
PY
}

# image_tag <folder>: IMAGE_NAME:<the first 16 hex digits of the sha256 of the sha256 hex
# digests of the folder's files, in name order, joined>. The rule of local.image_digest in the
# module (sha256 of the joined filesha256 of sort(fileset(image, "*"))), so the name changes
# exactly when a file of the folder does.
image_tag() {
  local f sums=""
  while IFS= read -r f; do
    sums+=$(sha256sum < "$1/$f" | cut -d' ' -f1)
  done < <(cd "$1" && for f in *; do [ -f "$f" ] && printf '%s\n' "$f"; done | LC_ALL=C sort)
  [ -n "$sums" ] || return 1
  printf '%s:%s\n' "$IMAGE_NAME" "$(printf '%s' "$sums" | sha256sum | cut -c1-16)"
}

# region_codes <file>: the region codes, in order, one per line.
region_codes() { python3 -c 'import json,sys; [print(r["code"]) for r in json.load(open(sys.argv[1]))["regions"]]' "$1"; }

# primary_code <file>: the code of the one region whose role is primary. Exit 1 when there is
# not exactly one.
primary_code() {
  python3 -c '
import json, sys
p = [r["code"] for r in json.load(open(sys.argv[1]))["regions"] if r.get("role") == "primary"]
if len(p) != 1:
    sys.exit("regions: %d primary region(s), need exactly one" % len(p))
print(p[0])' "$1"
}

# tfvar <file> <key>: one string value of the module inputs.
tfvar() { python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))[sys.argv[2]])' "$1" "$2"; }

# machine <file> <region code>: the container name of the region's control-plane machine,
# by the naming rule of infra/providers/local/main.tf.
machine() {
  local p
  p=$(pack_prefix "$1") || return 1
  echo "$p-$2-cp1"
}

# machines <module inputs>: the container of every machine of the pack, one per line, region by
# region: its control-plane machine, then its workers (the keys of local.control_planes and
# local.workers in infra/providers/local/main.tf). Exit 1 when the inputs cannot be read.
machines() {
  local p rows code n i
  p=$(pack_prefix "$1") || return 1
  rows=$(yq -p json -o tsv '.regions[] | [.code, .worker_count]' "$1") && [ -n "$rows" ] || return 1
  while IFS=$'\t' read -r code n; do
    [[ "$code" =~ ^[a-z0-9-]+$ ]] && [[ "$n" =~ ^[0-9]+$ ]] || return 1
    echo "$p-$code-cp1"
    for (( i = 1; i <= n; i++ )); do echo "$p-$code-w$i"; done
  done <<< "$rows"
}

# pack_prefix <file>: the start of the name of every container, volume and network of the pack,
# local.name_prefix of infra/providers/local/main.tf.
pack_prefix() {
  local fqdn id
  fqdn=$(tfvar "$1" sovereign_fqdn) && id=$(tfvar "$1" deployment_id) || return 1
  echo "catalyst-${fqdn//./-}-${id:0:8}"
}

# core_for <region code> <primary code>: the releases that must be Ready in that region.
core_for() {
  if [ "$1" = "$2" ]; then echo "$CORE $CONSOLE_RELEASE"; else echo "$CORE"; fi
}

# servers_filter: reads addresses, separated by newlines, spaces, tabs or commas, and prints the
# ones a machine can use as its name servers, one per line, in order: IPv4 (the pack's network
# has no IPv6), not on loopback (127.0.0.0/8, where the DNS front takes port 53) and not
# 0.0.0.0, each once, at most three (the resolver reads no more).
servers_filter() {
  tr ', \t' '\n' | awk '/^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$/ && !/^127\./ && $0 != "0.0.0.0" && !seen[$0]++ && n < 3 {print; n++}'
}

# host_upstreams <systemd-resolved's file> <the host's resolver file>: the host's own upstream
# name servers (servers_filter): LOCAL_PACK_UPSTREAM_DNS when it is set and not empty; else, where
# systemd-resolved runs (its file exists), the nameserver lines of that file, never its stub; else
# those of the host's resolver file. Never a machine's file: Docker's resolver in a machine
# forwards to what the host's resolver file names, which on a host with systemd-resolved is the
# stub 127.0.0.53 again ("# ExtServers: [host(127.0.0.53)]" on the runner, Docker 29).
host_upstreams() {
  if [ -n "${LOCAL_PACK_UPSTREAM_DNS:-}" ]; then
    printf '%s\n' "$LOCAL_PACK_UPSTREAM_DNS" | servers_filter
  elif [ -f "$1" ]; then
    awk '$1 == "nameserver" {print $2}' "$1" | servers_filter
  else
    awk '$1 == "nameserver" {print $2}' "$2" 2> /dev/null | servers_filter
  fi
}

# front_held <kit plan> <main.tf of the module>: exit 0 when the kit holds the DNS front with its
# host port: the plan (kit-plan.tsv, one line per release of the kit) has a line of FRONT_RELEASE,
# and the module sets FRONT_HOSTPORT_KEY to "true" among the pack's substitutes.
front_held() {
  awk -F'\t' -v r="$FRONT_RELEASE" '$1 == r {f = 1} END {exit !f}' "$1" || return 1
  [ "$(awk -v k="$FRONT_HOSTPORT_KEY" '$1 == k && $2 == "=" {gsub(/"/, "", $3); print $3; exit}' "$2")" = true ]
}

# resolver_plan <kit plan> <main.tf of the module> <systemd-resolved's file> <the host's resolver
# file>: the name servers up gives the machines. For a kit without the DNS front and its host
# port (front_held): nothing, exit 0; the machines keep Docker's resolver and their first boot is
# unchanged. For a kit with it: the host's upstream name servers on one line, separated by
# spaces (host_upstreams), exit 0; or, when the host has none outside loopback, one sentence and
# exit 1, and up stops before any machine is created.
resolver_plan() {
  local s
  front_held "$1" "$2" || return 0
  s=$(host_upstreams "$3" "$4" | tr '\n' ' ')
  s=${s% }
  if [ -z "$s" ]; then
    echo "the kit holds the DNS front $FRONT_RELEASE, which takes port 53 of every loopback address on each machine, and this host names no upstream name server outside loopback (in $3, or in $4 where systemd-resolved does not run): set LOCAL_PACK_UPSTREAM_DNS to the addresses of the name servers the machines are to use"
    return 1
  fi
  echo "$s"
}

# resolver_inputs <module inputs> <servers>: sets the module input machine_nameservers to the
# servers (one line, separated by spaces), in place, keeping the file's mode.
resolver_inputs() {
  ( umask 077; NS="$2" yq -p json -o json '.machine_nameservers = (strenv(NS) | split(" "))' "$1" > "$1.next" ) || return 1
  cat "$1.next" > "$1" && rm -f "$1.next"
}

# ptr_name <IPv4 address>: the reverse name of the address.
ptr_name() { awk -F. '{print $4 "." $3 "." $2 "." $1 ".in-addr.arpa"}' <<< "$1"; }

# dig_answer: reads what dig printed and prints "<status>\t<server>": the status of the first
# answer (";; ->>HEADER<<- opcode: QUERY, status: NOERROR, id: ...") and the server that gave
# it (";; SERVER: 8.8.4.4#53(8.8.4.4) (UDP)"); "-" for each that is not there (no answer came).
dig_answer() {
  awk '/^;; ->>HEADER<<- / && s == "" && match($0, /status: [A-Z]+/) {s = substr($0, RSTART + 8, RLENGTH - 8)}
       /^;; SERVER: / && v == "" {v = $3; sub(/#.*/, "", v)}
       END {printf "%s\t%s\n", (s == "" ? "-" : s), (v == "" ? "-" : v)}'
}

# resolve_judge <name> <number of machines>: reads lines "<machine>\t<the status of the answer
# its resolver gave for the name, or ->\t<the server that answered, or ->" (resolve_lines) and
# prints one sentence for each machine whose resolver did not answer: no status, or one other
# than NOERROR and NXDOMAIN (a name without a record is an answer); and one when the lines are
# not one per machine of the pack. It judges what the resolver did, never its address. Exit 1
# when it prints.
resolve_judge() {
  local name=$1 want=$2 m st sv got=0 bad=0
  while IFS=$'\t' read -r m st sv; do
    [ -n "$m" ] || continue
    got=$((got + 1))
    case "$st" in
      NOERROR | NXDOMAIN) ;;
      *)
        echo "$m did not resolve $name through its resolver while the DNS front holds port 53 (answer ${st:--} from ${sv:--}): every pull, download and call by name from that machine fails"
        bad=1 ;;
    esac
  done
  if ! [[ "$want" =~ ^[1-9][0-9]*$ ]] || [ "$got" != "$want" ]; then
    echo "the resolver of $got machine(s) was judged, of the ${want:-unknown number of} machine(s) of the pack"
    bad=1
  fi
  return "$bad"
}

# front_judge "<desiredNumberScheduled> <numberReady>": exit 0 when the DaemonSet of the DNS front
# is to run on at least one node and has a Ready Pod on each.
front_judge() {
  local d r
  read -r d r <<< "$1"
  [[ "$d" =~ ^[1-9][0-9]*$ ]] && [ "$r" = "$d" ]
}

# core_judge <releases>: reads `kubectl get helmrelease -A -o json` on stdin; prints one line
# per named release that is not Ready; exit 0 when every named release exists, is not
# suspended and has the condition Ready=True.
core_judge() {
  python3 -c '
import json, sys
core = sys.argv[1].split()
items = {i["metadata"]["name"]: i for i in json.load(sys.stdin).get("items", [])}
bad = []
for n in core:
    i = items.get(n)
    if i is None:
        bad.append("%s absent" % n); continue
    if i.get("spec", {}).get("suspend") is True:
        bad.append("%s suspended" % n); continue
    c = {x.get("type"): x for x in i.get("status", {}).get("conditions", [])}.get("Ready", {})
    if c.get("status") != "True":
        bad.append("%s %s %s" % (n, c.get("status", "Unknown"), c.get("reason", "-")))
for b in bad:
    print(b)
sys.exit(1 if bad else 0)' "$1"
}

# state_lines <all|failing|not-ready>: reads `kubectl get helmrelease,kustomization -A -o json`
# on stdin. With all: one line per HelmRelease and Flux Kustomization, sorted, as
#   <Kind> <namespace>/<name> Ready=<status> reason=<reason> <message>
# (Ready=suspended for a suspended object; the message on one line, at most 300 characters).
# With failing: the same lines, only of the objects that are neither Ready nor suspended.
# With not-ready: one line, the HelmReleases that are neither Ready nor suspended, each as
# <name> <status> <reason> and joined by "; "; an empty line when there is none. Exit 0.
state_lines() {
  python3 -c '
import json, sys
mode = sys.argv[1]
try:
    items = json.load(sys.stdin).get("items", [])
except ValueError:
    items = []
rows = []
for i in items:
    kind = i.get("kind", "?")
    if kind not in ("HelmRelease", "Kustomization"):
        continue
    md = i.get("metadata", {})
    c = {x.get("type"): x for x in i.get("status", {}).get("conditions", [])}.get("Ready", {})
    status = "suspended" if i.get("spec", {}).get("suspend") is True else c.get("status", "Unknown")
    message = " ".join(str(c.get("message", "")).split())[:300]
    rows.append((kind, md.get("namespace", ""), md.get("name", ""), status, c.get("reason", "-"), message))
rows.sort()
if mode == "not-ready":
    print("; ".join("%s %s %s" % (r[2], r[3], r[4]) for r in rows if r[0] == "HelmRelease" and r[3] not in ("True", "suspended")))
else:
    for r in rows:
        if mode == "all" or r[3] not in ("True", "suspended"):
            print("%s %s/%s Ready=%s reason=%s %s" % r)' "$1"
}

# pod_lines: reads `kubectl get pods -A -o json` on stdin; prints one line per pod that does
# not run: a pod whose phase is neither Running nor Succeeded, or a Running pod with a
# container that is not ready. The line holds the phase, the node, the message of the
# scheduler when the pod has no node, and per container that is not ready its waiting or
# terminated reason. At most 60 lines; exit 0.
pod_lines() {
  python3 -c '
import json, sys
try:
    items = json.load(sys.stdin).get("items", [])
except ValueError:
    items = []
out = []
for p in items:
    md, st = p.get("metadata", {}), p.get("status", {})
    phase = st.get("phase", "Unknown")
    cs = (st.get("initContainerStatuses") or []) + (st.get("containerStatuses") or [])
    notes = []
    for c in cs:
        state = c.get("state") or {}
        w, t = state.get("waiting"), state.get("terminated")
        if w:
            notes.append("%s:%s %s" % (c.get("name"), w.get("reason", "Waiting"), " ".join(str(w.get("message", "")).split())[:160]))
        elif t and t.get("exitCode", 0) != 0:
            notes.append("%s:%s exit %s" % (c.get("name"), t.get("reason", "Terminated"), t.get("exitCode")))
        elif not c.get("ready") and not t:
            notes.append("%s:not ready, restarts %s" % (c.get("name"), c.get("restartCount", 0)))
    if phase == "Succeeded" or (phase == "Running" and not notes):
        continue
    sched = [x for x in st.get("conditions", []) if x.get("type") == "PodScheduled" and x.get("status") != "True"]
    if sched:
        notes.insert(0, "not scheduled: " + " ".join(str(sched[0].get("message", "")).split())[:200])
    out.append("%s/%s phase=%s node=%s %s" % (md.get("namespace", ""), md.get("name", ""), phase,
                                             p.get("spec", {}).get("nodeName", "-"), "; ".join(notes).strip()))
out.sort()
for line in out[:60]:
    print(line.rstrip())
if len(out) > 60:
    print("... %d more pods that do not run" % (len(out) - 60))'
}

# restart_lines: reads `kubectl get pods -A -o json` on stdin; prints one line per container
# (init or regular) whose restart count is at least 1, sorted, with its last termination:
#   <namespace>/<pod> <container> restarts=<n> exit=<code> reason=<reason> signal=<signal>
#   started=<time> finished=<time> message=<the last 300 characters of the message, on one line>
# "-" stands for what the last termination does not hold. A container whose policy is
# FallbackToLogsOnError carries the end of its log as that message. At most RESTART_MAX lines
# and a count of the rest; exit 0.
restart_lines() {
  python3 -c '
import json, sys
limit = int(sys.argv[1])
try:
    items = json.load(sys.stdin).get("items", [])
except ValueError:
    items = []
out = []
for p in items:
    md, st = p.get("metadata", {}), p.get("status", {})
    for c in (st.get("initContainerStatuses") or []) + (st.get("containerStatuses") or []):
        n = int(c.get("restartCount") or 0)
        if n < 1:
            continue
        t = (c.get("lastState") or {}).get("terminated") or {}
        f = lambda k: "-" if t.get(k) in (None, "") else str(t[k])
        msg = " ".join(str(t.get("message") or "").split())[-300:] or "-"
        out.append("%s/%s %s restarts=%d exit=%s reason=%s signal=%s started=%s finished=%s message=%s" % (
            md.get("namespace", ""), md.get("name", ""), c.get("name", "?"), n, f("exitCode"), f("reason"),
            f("signal"), f("startedAt"), f("finishedAt"), msg))
out.sort()
for line in out[:limit]:
    print(line)
if len(out) > limit:
    print("... %d more containers that restarted" % (len(out) - limit))' "$RESTART_MAX"
}

# rewrite_kubeconfig <ip>: stdin is the k3s kubeconfig of a machine; stdout has its API
# server at https://<ip>:6443. Exit 1 when the server line of k3s is not there.
rewrite_kubeconfig() {
  python3 -c '
import sys
t = sys.stdin.read()
old = "server: https://127.0.0.1:6443"
if t.count(old) != 1:
    sys.exit("kubeconfig: expected one line %r" % old)
sys.stdout.write(t.replace(old, "server: https://%s:6443" % sys.argv[1]))' "$1"
}

# console_issuer <value of CATALYST_PIN_ISSUER> <sovereign fqdn>: the issuer of the console's
# sessions. The console uses that variable when it is set, else https://console.<fqdn>.
console_issuer() {
  if [ -n "$1" ]; then echo "$1"; else echo "https://console.$2"; fi
}

# discovery_judge: reads the output of the suite's discovery on stdin; exit 0 when the steps
# D0.1, D0.2 and D0.10 are printed as PASS. Prints the verdict of each.
discovery_judge() {
  python3 -c '
import re, sys
text = sys.stdin.read()
bad = 0
for step in ("D0.1", "D0.2", "D0.10"):
    if re.search(r"^  D0 %s +PASS " % re.escape(step), text, re.M):
        print("%s PASS" % step)
    elif re.search(r"^  D0 %s +FAIL " % re.escape(step), text, re.M):
        print("%s FAIL" % step); bad = 1
    else:
        print("%s not run" % step); bad = 1
sys.exit(bad)'
}

# claim_judge: reads `kubectl get storageclass,pvc -o json` (the claim local-pack-claim and
# every storage class) on stdin; exit 0 when the claim is Bound and its class is the one
# default storage class of the cluster.
claim_judge() {
  python3 -c '
import json, sys
items = json.load(sys.stdin).get("items", [])
key = "storageclass.kubernetes.io/is-default-class"
default = [i["metadata"]["name"] for i in items if i.get("kind") == "StorageClass"
           and (i["metadata"].get("annotations") or {}).get(key) == "true"]
pvc = [i for i in items if i.get("kind") == "PersistentVolumeClaim" and i["metadata"]["name"] == "local-pack-claim"]
phase = pvc[0].get("status", {}).get("phase") if pvc else "absent"
sc = pvc[0].get("spec", {}).get("storageClassName") if pvc else None
print("claim phase=%s class=%s default classes=%s" % (phase, sc, ",".join(default) or "none"))
sys.exit(0 if phase == "Bound" and len(default) == 1 and sc == default[0] else 1)'
}

# write_env <file> <console url> <deployment id> <session file> <region code>...: the env
# file of the pack.
write_env() {
  local f=$1 url=$2 dep=$3 session=$4
  shift 4
  printf 'CONSOLE_URL=%s\nDEPLOYMENT_ID=%s\nREGION_A=%s\nREGION_B=%s\nSESSION_TOKEN_FILE=%s\n' \
    "$url" "$dep" "${1:-}" "${2:-}" "$session" > "$f"
}

# mesh_add <region code>: stdin is the mesh document {"regions": [...]}, stdout the same with
# this region added: its cluster name, mesh endpoint address and dial port from the module
# output network_registry (environment MESH_REGISTRY), and the base64 values of its CA
# certificate and of its client certificate and key (MESH_CA, MESH_CRT, MESH_KEY). The key
# material comes in the environment, never as an argument. Exit 1 when the registry does not
# hold the region with a cluster name and a mesh endpoint, or a value is empty.
mesh_add() {
  python3 -c '
import json, os, sys
code = sys.argv[1]
doc = json.load(sys.stdin)
reg = [r for r in json.loads(os.environ["MESH_REGISTRY"])["regions"] if r.get("code") == code]
if len(reg) != 1:
    sys.exit("mesh: the network registry has %d region(s) %s" % (len(reg), code))
r, ep = reg[0], reg[0].get("meshEndpoint") or {}
vals = {"code": code, "name": r.get("clusterName", ""), "ip": (ep.get("ips") or [""])[0], "port": ep.get("port") or 0,
        "ca": os.environ.get("MESH_CA", ""), "crt": os.environ.get("MESH_CRT", ""), "key": os.environ.get("MESH_KEY", "")}
empty = [k for k, v in vals.items() if not v]
if empty:
    sys.exit("mesh: region %s has no %s" % (code, ", ".join(empty)))
doc["regions"].append(vals)
print(json.dumps(doc))' "$1"
}

# mesh_secret <region code>: stdin is the mesh document; stdout the Secret
# kube-system/cilium-clustermesh of that region, with the four entries per peer that the
# parent writes (handler/clustermesh.go, step 3): <peer> is the endpoint configuration, byte
# for byte what buildPeerConfigBlob writes, and <peer>-ca.crt, <peer>.crt and <peer>.key are the
# peer's CA and the client certificate and key of its clustermesh-apiserver-remote-cert. Exit 1
# when the region is not in the document or has no peer.
mesh_secret() {
  python3 -c '
import base64, json, sys
code = sys.argv[1]
regions = json.load(sys.stdin)["regions"]
if code not in [r["code"] for r in regions] or len(regions) < 2:
    sys.exit("mesh: region %s has no peer in the mesh document" % code)
data = {}
for p in regions:
    if p["code"] == code:
        continue
    n = p["name"]
    blob = ("endpoints:\n- https://%s.mesh.cilium.io:%d\n"
            "trusted-ca-file: /var/lib/cilium/clustermesh/%s-ca.crt\n"
            "cert-file:       /var/lib/cilium/clustermesh/%s.crt\n"
            "key-file:        /var/lib/cilium/clustermesh/%s.key\n") % (n, int(p["port"]), n, n, n)
    data[n] = base64.b64encode(blob.encode()).decode()
    data[n + "-ca.crt"], data[n + ".crt"], data[n + ".key"] = p["ca"], p["crt"], p["key"]
print(json.dumps({"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
                  "metadata": {"name": "cilium-clustermesh", "namespace": "kube-system",
                               "labels": {"app.kubernetes.io/name": "cilium-clustermesh", "app.kubernetes.io/managed-by": "local-pack"}},
                  "data": data}, sort_keys=True))' "$1"
}

# mesh_aliases <region code>: stdin is the mesh document; stdout the strategic merge patch of
# the DaemonSet kube-system/cilium of that region: one host alias per peer,
# <peer>.mesh.cilium.io at the peer's mesh endpoint address (patchCiliumHostAliases of the
# parent). The server certificate of every clustermesh-apiserver covers *.mesh.cilium.io.
mesh_aliases() {
  python3 -c '
import json, sys
code = sys.argv[1]
regions = json.load(sys.stdin)["regions"]
peers = [{"ip": p["ip"], "hostnames": [p["name"] + ".mesh.cilium.io"]} for p in regions if p["code"] != code]
if code not in [r["code"] for r in regions] or not peers:
    sys.exit("mesh: region %s has no peer in the mesh document" % code)
print(json.dumps({"spec": {"template": {"spec": {"hostAliases": peers}}}}))' "$1"
}

# mesh_peers <region code>: stdin is the mesh document; stdout the cluster names of the
# region's peers, separated by spaces.
mesh_peers() {
  python3 -c 'import json,sys; print(" ".join(p["name"] for p in json.load(sys.stdin)["regions"] if p["code"] != sys.argv[1]))' "$1"
}

# mesh_judge <peer cluster name>...: stdin has one line per Cilium agent of a region,
# "<pod> <what MESH_STATUS printed>". Prints one line per agent that does not report every
# named peer ready; exit 0 when there is at least one agent and every agent reports every
# named peer ready.
mesh_judge() {
  python3 -c '
import sys
peers, lines, bad = sys.argv[1:], [l.split(None, 1) for l in sys.stdin.read().splitlines() if l.strip()], 0
for f in lines:
    pod, seen = f[0], dict(x.split("=", 1) for x in (f[1] if len(f) > 1 else "").split(";") if "=" in x)
    missing = [p for p in peers if seen.get(p) != "true"]
    if missing:
        bad += 1
        print("%s: not ready %s (reports %s)" % (pod, ",".join(missing), ";".join("%s=%s" % kv for kv in sorted(seen.items())) or "no peer"))
sys.exit(0 if lines and peers and not bad else 1)' "$@"
}

# mesh_layer_inputs <tree>: the pack lays its mesh layer, ConfigMap cilium-mesh-values, through
# the Kustomization sovereign-tls (local.mesh_self_patch of infra/providers/local/main.tf, NET-131),
# which builds only once every ConfigMap it substitutes from without optional: true exists. Each
# such ConfigMap must resolve to what writes it in the pack; it prints one line per ConfigMap:
#   "<ConfigMap> kit <slot file>"  a chart template under platform/<x>/chart/templates holds a
#       document of kind ConfigMap with that metadata.name, and the reduced kit holds a slot file
#       of the shared kit that installs the chart (one is enough);
#   "<ConfigMap> boot <path>"  no chart template renders it, and the boot template that
#       infra/providers/local/main.tf boots holds a document of kind ConfigMap with that name;
#   "<ConfigMap> missing <slot file>..."  a chart renders it and the kit holds none of its slots.
# Exit 0 only when every ConfigMap resolves to a slot of the kit or to the boot template; 1 when
# one is missing; 2, with the sentence on stderr, when its evidence is absent or cannot be read:
# nothing renders the ConfigMap, a template names it but the kind of that document cannot be read,
# no slot of the shared kit installs the chart that renders it, a Chart.yaml has no name, or a
# file it reads cannot be read. Absent evidence is never a pass.
mesh_layer_inputs() {
  local tree=$1 IFS=$'\n' kit boot cms cm tpls tpl docs chart charts slots slot held names miss=0
  kit=$tree/clusters/_template/providers/local/kit/kustomization.yaml
  boot=infra/providers/_shared/cloudinit-control-plane.tftpl
  cms=$(tls_configmaps "$tree/clusters/_template/root/base-primary/sovereign-tls.yaml") || return 2
  [ -r "$kit" ] || { echo "mesh_layer_inputs: $kit cannot be read" >&2; return 2; }
  for cm in $cms; do
    tpls=$(grep -r -l -F --include='*.yaml' -e "$cm" "$tree"/platform/*/chart/templates) || [ "$?" = 1 ] \
      || { echo "mesh_layer_inputs: the chart templates under $tree/platform cannot be read" >&2; return 2; }
    charts=''
    for tpl in $tpls; do
      docs=$(yaml_docs "$tpl") || { echo "mesh_layer_inputs: $tpl cannot be read" >&2; return 2; }
      if printf '%s\n' "$docs" | grep -q -x -F "? $cm"; then
        echo "mesh_layer_inputs: $tpl: a document named $cm whose kind cannot be read" >&2; return 2
      fi
      printf '%s\n' "$docs" | grep -q -x -F "ConfigMap $cm" || continue
      chart=$(awk '/^name:/ {print $2; exit}' "${tpl%/templates/*}/Chart.yaml") || chart=''
      [ -n "$chart" ] || { echo "mesh_layer_inputs: ${tpl%/templates/*}/Chart.yaml: no chart name" >&2; return 2; }
      charts="$charts$chart"$'\n'
    done
    if [ -z "$charts" ]; then
      if grep -q -E "templatefile\(.*/_shared/${boot##*/}\"" "$tree/infra/providers/local/main.tf" 2> /dev/null \
        && { yaml_docs "$tree/$boot" 2> /dev/null | grep -q -x -F "ConfigMap $cm"; }; then
        echo "$cm boot $boot"
        continue
      fi
      echo "mesh_layer_inputs: nothing renders the ConfigMap $cm: no chart template under platform/*/chart/templates holds a document of kind ConfigMap with that name, and $boot, which infra/providers/local/main.tf boots, writes none" >&2
      return 2
    fi
    held='' names=''
    for chart in $(printf '%s' "$charts" | sort -u); do
      slots=$(grep -l -x -E " +chart: [\"']?${chart}[\"']?" "$tree"/clusters/_template/bootstrap-kit/*.yaml) || [ "$?" = 1 ] \
        || { echo "mesh_layer_inputs: the slot files under $tree/clusters/_template/bootstrap-kit cannot be read" >&2; return 2; }
      [ -n "$slots" ] || { echo "mesh_layer_inputs: no slot of clusters/_template/bootstrap-kit installs the chart $chart, which renders the ConfigMap $cm" >&2; return 2; }
      for slot in $slots; do
        if grep -q -x -F "  - ../../../bootstrap-kit/${slot##*/}" "$kit"; then held=${held:-${slot##*/}}; else names="$names ${slot##*/}"; fi
      done
    done
    if [ -n "$held" ]; then echo "$cm kit $held"; else echo "$cm missing$names"; miss=1; fi
  done
  return "$miss"
}

# yaml_docs <file>: one line "<kind> <name>" for each YAML document of <file> that has a
# metadata.name, at whatever indentation the document starts (the boot template indents its
# documents); <kind> is ? when the document has no kind or its kind is not a plain word (a template
# expression). metadata is read as a block and as a flow mapping on its line (metadata: {name: x},
# the form of the boot template); of a flow mapping only its own name counts, never the name of a
# mapping inside it, and one that does not close on its line gives the kind ?. Quotes and trailing
# comments of a value are dropped; Helm template comments ({{/* */}}), lines that start with a
# template action ({{ or %{) and YAML comments are skipped. Exit 2 when the file cannot be read.
yaml_docs() {
  [ -r "$1" ] || return 2
  awk -v q="'" '
      function val(v) { v = $0; sub(/^[^:]*:[ \t]*/, "", v); sub(/[ \t]+#.*$/, "", v); gsub(/"/, "", v); gsub(q, "", v); sub(/[ \t]+$/, "", v); return v }
      function flush() { if (n != "") print (!u && k ~ /^[A-Za-z0-9]+$/ ? k : "?") " " n; b = -1; k = n = ""; m = u = 0 }
      function entry(e) { if (sub(/^[ \t]*name[ \t]*:[ \t]+/, "", e)) { sub(/[ \t]+$/, "", e); n = e } }
      function flow(s,  j, ch, d, e, o) {
        for (j = index(s, "{"); j <= length(s); j++) {
          ch = substr(s, j, 1)
          if (o != "") { if (ch == o) o = ""; else e = e ch; continue }
          if (ch == "\"" || ch == q) { o = ch; continue }
          if (ch ~ /[{[]/ && ++d == 1) continue
          if (ch ~ /[]}]/ && --d == 0) { entry(e); return }
          if (ch == "," && d == 1) { entry(e); e = ""; continue }
          e = e ch
        }
        entry(e); u = 1
      }
      BEGIN { b = -1 }
      c { if ($0 ~ /[*]\/[ \t]*-?[}][}]/) c = 0; next }
      /^[ \t]*[{][{]-?[ \t]*\/[*]/ { if ($0 !~ /[*]\/[ \t]*-?[}][}]/) c = 1; next }
      /^[ \t]*(#|$)/ || /^[ \t]*([{][{]|%[{])/ { next }
      /^[ \t]*---/ { flush(); next }
      { match($0, /^ */); i = RLENGTH }
      b >= 0 && i < b { flush() }
      b < 0 && /^ *(apiVersion|kind):/ { b = i }
      b < 0 { next }
      m && i <= b { m = 0 }
      m { if (mi < 0) mi = i; if (i == mi && /^ *name:/) n = val(); next }
      i == b && /^ *kind:/ { k = val() }
      i == b && /^ *metadata:[ \t]*[{]/ { flow($0); next }
      i == b && /^ *metadata:/ { m = 1; mi = -1 }
      END { flush() }' "$1"
}

# tls_configmaps <file>: the ConfigMaps that the Kustomization of <file> (sovereign-tls.yaml)
# substitutes from without optional: true, one per line, whatever the order of an entry's keys.
# Exit 2 when the file cannot be read, when an entry under substituteFrom has no kind or no name,
# or when it yields no such ConfigMap.
tls_configmaps() {
  local list
  list=$(awk -v q="'" '
      function val(v) { v = $0; sub(/^[^:]*:[ \t]*/, "", v); sub(/[ \t]+#.*$/, "", v); gsub(/"/, "", v); gsub(q, "", v); return v }
      function flush() { if (e && (k == "" || n == "")) bad = 1
        if (k == "ConfigMap" && n != "" && tolower(o) != "true") print n
        e = 0; k = n = o = "" }
      /^[ \t]*(#|$)/ { next }
      { match($0, /^ */); ind = RLENGTH }
      s && (ind < base || (ind == base && $0 !~ /^ *-( |$)/)) { flush(); s = 0 }
      s && /^ *-( |$)/ { flush(); e = 1; sub(/^ *-( |$) */, "") }
      s && /^ *kind:/ { k = val() } s && /^ *name:/ { n = val() } s && /^ *optional:/ { o = val() }
      /^ *substituteFrom:/ { flush(); s = 1; base = ind }
      END { flush(); exit (bad ? 2 : 0) }' "$1") || list=''
  [ -n "$list" ] || { echo "tls_configmaps: $1: no ConfigMap read from its substituteFrom" >&2; return 2; }
  printf '%s\n' "$list"
}

# --- the kit charts of a run (see charts in the header) -------------------------------------

# kit_releases <kit folder>: one line per HelmRelease of the folder as kustomize-controller builds
# it (kubectl kustomize, no load restrictions), its fields separated by tabs:
#   <release> <namespace> <chart> <version> <source kind> <source name> <source url>
# The source is the object of the same build that spec.chart.spec.sourceRef names (in the
# release's namespace when the reference names none). A field the build does not hold is "-".
# Exit 1 when the build fails or holds no HelmRelease.
kit_releases() {
  local render src rel
  render=$(kubectl kustomize --load-restrictor LoadRestrictionsNone "$1") || return 1
  src=$(printf '%s\n' "$render" | yq -N 'select(.kind == "HelmRepository" or .kind == "GitRepository") | [[.kind, .metadata.namespace, .metadata.name, .spec.url] | join("|")] | @tsv') || return 1
  rel=$(printf '%s\n' "$render" | yq -N 'select(.kind == "HelmRelease") | [[.metadata.name, .metadata.namespace, .spec.chart.spec.chart, .spec.chart.spec.version, .spec.chart.spec.sourceRef.kind, .spec.chart.spec.sourceRef.namespace, .spec.chart.spec.sourceRef.name] | join("|")] | @tsv') || return 1
  awk -F'|' -v OFS='\t' '
    NR == FNR { if (NF == 4) url[$1 "|" $2 "|" $3] = $4; next }
    NF == 7 {
      u = url[$5 "|" ($6 == "" ? $2 : $6) "|" $7]
      for (i = 1; i <= 7; i++) if ($i == "") $i = "-"
      print $1, $2, $3, $4, $5, $7, (u == "" ? "-" : u); n++
    }
    END { exit n ? 0 : 1 }' <(printf '%s\n' "$src") <(printf '%s\n' "$rel")
}

# chart_folders <tree>: one line per chart folder that blueprint-release.yaml publishes from,
# platform/<name>/chart and products/<name>/chart: "<chart name><tab><folder>", the name by the
# release's own rule (the first line name: of Chart.yaml). Exit 1 when two folders hold a chart
# of one name.
chart_folders() {
  local out f
  out=$(cd "$1" && for f in platform/*/chart/Chart.yaml products/*/chart/Chart.yaml; do
    if [ -f "$f" ]; then printf '%s\t%s\n' "$(awk '/^name:/{print $2; exit}' "$f" | tr -d '"')" "${f%/Chart.yaml}"; fi
  done) || return 1
  f=$(printf '%s\n' "$out" | cut -f1 | sort | uniq -d)
  [ -z "$f" ] || { echo "chart_folders: more than one folder holds the chart $f" >&2; return 1; }
  printf '%s\n' "$out"
}

# chart_deps <tree> <folder>: the folders of the chart's file:// dependencies and of theirs, one
# per line, relative to the tree. Such a dependency (a library chart) is packaged into the chart.
chart_deps() {
  local root=$1 f rel d seen=" $2 "
  local -a queue=("$2")
  while [ "${#queue[@]}" -gt 0 ]; do
    f=${queue[0]}
    queue=("${queue[@]:1}")
    while IFS= read -r rel; do
      d=$(realpath -m --relative-to="$root" "$root/$f/$rel")
      case "$seen" in *" $d "*) continue ;; esac
      seen+="$d "
      queue+=("$d")
      echo "$d"
    done < <(sed -n "s|^ *repository: *[\"']\{0,1\}file://\([^\"' ]*\).*|\1|p" "$root/$f/Chart.yaml" 2> /dev/null)
  done
}

# flux_defaults <text>: the text with each ${NAME:=default} of Flux's post-build substitution
# replaced by its default. The pack's variables give the registry keys of the kit's sources their
# defaults (PUBLISHED_VARIABLES), so this is the source URL the pack's Flux reads.
flux_defaults() {
  printf '%s\n' "$1" | sed -E 's/\$\{[A-Za-z_][A-Za-z0-9_]*:=([^}]*)\}/\1/g'
}

# kit_plan <tree> [<file of changed paths>]: one line per HelmRelease of the kit KIT_PATH of the
# tree, the seven fields of kit_releases (the source URL with flux_defaults) and three more:
#   <origin>   tree       its source is a HelmRepository at PUBLISHED_URL (blueprint-release.yaml
#                         publishes there from main), a folder of the tree holds a chart of its
#                         name, and a changed path lies in that folder or in the folder of a
#                         file:// dependency of it: the run installs it from the tree
#              published  the same source, and no changed path selects it (or no file is given)
#              source     another source (the upstream GitRepository of local-path): never from
#                         the tree
#   <folder>   the folder of the chart in the tree, or -
#   <because>  the first changed path (in the order of the file) that selected it, or -
# The file holds one path per line, relative to the tree. Exit 1 when the file is named and does
# not exist, or the kit or the chart folders cannot be read.
kit_plan() {
  local root=$1 list=${2:-} rels folders rel ns chart ver kind name url origin folder because
  local -a paths=() deps=()
  local -A folder_of=()
  if [ -n "$list" ]; then
    [ -f "$list" ] || { echo "kit_plan: the file of changed paths $list does not exist" >&2; return 1; }
    mapfile -t paths < "$list"
  fi
  rels=$(kit_releases "$root/$KIT_PATH") || { echo "kit_plan: the kit $KIT_PATH cannot be built" >&2; return 1; }
  folders=$(chart_folders "$root") || return 1
  while IFS=$'\t' read -r chart folder; do folder_of[$chart]=$folder; done <<< "$folders"
  # first_changed <folder>...: the first changed path that lies in one of the folders.
  first_changed() {
    local p f
    for p in "${paths[@]}"; do
      for f in "$@"; do case "$p" in "$f"/*) echo "$p"; return 0 ;; esac; done
    done
    return 1
  }
  while IFS=$'\t' read -r rel ns chart ver kind name url; do
    origin=source folder=- because=-
    url=$(flux_defaults "$url")
    if [ "$kind" = HelmRepository ] && [ "$url" = "$PUBLISHED_URL" ]; then
      origin=published
      folder=${folder_of[$chart]:--}
      [ "$folder" = - ] || mapfile -t deps < <(chart_deps "$root" "$folder")
      if [ "$folder" != - ] && because=$(first_changed "$folder" "${deps[@]}"); then
        origin=tree
      else
        because=-
      fi
    fi
    printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$rel" "$ns" "$chart" "$ver" "$kind" "$name" "$url" "$origin" "$folder" "$because"
  done <<< "$rels"
}

# plan_report <file of changed paths or ''>: stdin has the lines of kit_plan; stdout says, one line
# per release, where the run takes its chart from.
plan_report() {
  awk -F'\t' -v list="$1" -v kit="$KIT_PATH" '
    { n++; if ($8 == "tree") t++
      if ($8 == "tree") run = "TREE ./" $9 " at the commit under test (changed: " $10 ")"
      else if ($8 == "published") run = "published " $7 "/" $3 ":" $4 (($9 == "-") ? " (no folder of the tree holds it)" : "")
      else run = "source " $5 " " $6 " " $7
      line[n] = sprintf("%-22s %-38s %s", $1, $3, run) }
    END {
      printf "The kit %s holds %d HelmReleases; %d take their chart from the tree of this change", kit, n, t
      print (list == "" ? " (no list of changed paths: every chart is the published one)." : ".")
      for (i = 1; i <= n; i++) print line[i] }'
}

# tree_version <folder>: the version of the chart of that folder of the tree (its Chart.yaml).
tree_version() { awk '/^version:/{print $2; exit}' "$ROOT/$1/Chart.yaml" | tr -d "\"'"; }

# tree_repo <registry>: the HelmRepository flux-system/tree-charts of the charts of the tree that
# the run packaged into <registry>/TREE_CHARTS (tree_push), read over plain HTTP.
tree_repo() {
  printf 'apiVersion: source.toolkit.fluxcd.io/v1\nkind: HelmRepository\nmetadata:\n  name: tree-charts\n  namespace: flux-system\nspec:\n  type: oci\n  interval: 1m\n  insecure: true\n  url: oci://%s/%s\n' "$1" "$TREE_CHARTS"
}

# tree_patch: stdin has the lines of kit_plan; stdout the entries of patches of the kit folder of
# the run's kit artifact (kit_source), one per line whose origin is tree: the release takes the
# chart of the tree, packaged by tree_push,
#   spec.chart.spec: {chart: <chart>, version: <tree_version>, sourceRef: HelmRepository flux-system/tree-charts}
# (SOV-510: the catalogue is the kit artifact; no Git source holds the tree any more). Exit 1 when
# no line is tree, or a name, folder or version holds a character outside [a-z0-9./_-] (the flow
# mappings do not quote it; a version may also hold A-Z and +).
# tree_patch <tag> <namespace>: the same, and one more patch gives the console release
# CONSOLE_RELEASE in <namespace> the value images.catalystApi.tag: <tag>, so that its Deployment
# catalyst-api runs API_REPO:<tag>, the image of the tree that up loads into every machine. Exit 1
# when the tag is not tree-<12 hex digits> (the only tag up makes; YAML reads it as a string) or
# the namespace is not a name; with a tag, a plan with no line of the tree is not refused.
tree_patch() {
  local tag=${1:-} tns=${2:-} rel ns chart ver kind name url origin folder because v cv entries=""
  while IFS=$'\t' read -r rel ns chart ver kind name url origin folder because; do
    [ "$origin" = tree ] || continue
    for v in "$rel" "$ns" "$folder" "$chart"; do [[ "$v" =~ ^[a-z0-9][a-z0-9./_-]*$ ]] || return 1; done
    cv=$(tree_version "$folder") && [[ "$cv" =~ ^[0-9A-Za-z][0-9A-Za-z.+_-]*$ ]] || return 1
    entries+="  - patch: '{apiVersion: helm.toolkit.fluxcd.io/v2, kind: HelmRelease, metadata: {name: $rel, namespace: $ns}, spec: {chart: {spec: {chart: $chart, version: ''$cv'', sourceRef: {kind: HelmRepository, name: tree-charts, namespace: flux-system}}}}}'"$'\n'
  done
  if [ -n "$tag" ]; then
    [[ "$tag" =~ ^tree-[0-9a-f]{12}$ ]] && [[ "$tns" =~ ^[a-z0-9][a-z0-9-]*$ ]] || return 1
    entries+="  - patch: '{apiVersion: helm.toolkit.fluxcd.io/v2, kind: HelmRelease, metadata: {name: $CONSOLE_RELEASE, namespace: $tns}, spec: {values: {images: {catalystApi: {tag: $tag}}}}}'"$'\n'
  fi
  [ -n "$entries" ] || return 1
  printf '%s' "$entries"
}

# kit_rebase <kit folder of the tree>: the resources of the folder's kustomization.yaml as entries
# of the pack's kit folder LOCAL_KIT, one per line (up --kit: the kit artifact holds
# clusters/_template only, and its LOCAL_KIT is the folder the module names). Exit 1 when the
# folder is not a plain relative path of the tree, or a resource lies outside clusters/_template.
kit_rebase() {
  local r p
  [[ "$1" =~ ^[a-z0-9][a-z0-9./_-]*$ ]] && [[ "$1" != *..* ]] && [ -f "$ROOT/$1/kustomization.yaml" ] || return 1
  while IFS= read -r r; do
    p=$(realpath -m --relative-to="$ROOT" "$ROOT/$1/$r")
    case "$p" in clusters/_template/*) realpath -m --relative-to="$ROOT/$LOCAL_KIT" "$ROOT/$p" ;; *) echo "kit_rebase: $r of $1 lies outside clusters/_template" >&2; return 1 ;; esac
  done < <(yq '.resources[]' "$ROOT/$1/kustomization.yaml")
}

# vars_override <module inputs> <file>: sets each line KEY=VALUE of the file (the value is the
# rest of the line; blank lines and lines starting with # are skipped) into the module input
# variables of the inputs file, in place, keeping its mode. Exit 1 when a line is not KEY=VALUE
# or names a key the inputs do not hold: a misspelt key never adds a key the contract does not
# know.
vars_override() {
  local f=$1 line k
  while IFS= read -r line || [ -n "$line" ]; do
    case "$line" in '' | '#'*) continue ;; esac
    k=${line%%=*}
    [[ "$line" == *=* ]] && [[ "$k" =~ ^[A-Z][A-Z0-9_]{0,57}$ ]] || return 1
    K="$k" yq -e -p json '.variables | has(strenv(K))' "$f" > /dev/null || return 1
    ( umask 077; K="$k" V="${line#*=}" yq -p json -o json '.variables[strenv(K)] = strenv(V)' "$f" > "$f.next" ) || return 1
    cat "$f.next" > "$f" && rm -f "$f.next"
  done < "$2"
}

# published_vars <module inputs>: sets PUBLISHED_VARIABLES into the module input variables
# (vars_override). Exit 1 when it cannot.
published_vars() {
  vars_override "$1" <(printf '%s\n' "$PUBLISHED_VARIABLES")
}

# up_vars <fixture> <module inputs> <deployment> <branch> <image> [<file of --variables>]: the
# module input variables of up, in this order: the fixture's with the pack's values
# (write_tfvars), the registry keys of PUBLISHED_VARIABLES (published_vars), then the lines of
# the file of --variables (vars_override), so a key of that file wins. Exit 1, naming the part,
# when one fails. Each part is checked here: a function called in a test of || runs without -e.
up_vars() {
  write_tfvars "$1" "$2" "$3" "$4" "$5" || { echo "local-pack: the module inputs $2 could not be written from $1" >&2; return 1; }
  published_vars "$2" || { echo "local-pack: the registry keys of PUBLISHED_VARIABLES could not be set into $2" >&2; return 1; }
  if [ -n "${6:-}" ]; then
    vars_override "$2" "$6" || { echo "local-pack: --variables $6: a line is not KEY=VALUE of a key the fixture's variables hold" >&2; return 1; }
  fi
}

# mirror_file <file>: the file of up --mirror becomes the machines' registry file. It replaces
# MIRROR and also LOCAL_PACK_REGISTRY_MIRROR, which the repository's own runner gives every step
# (its caches before the upstreams): write_tfvars reads that variable first, and a scenario that
# names the only registries its machines may pull from must not get the runner's file instead.
# Exit 1 when the file does not exist or is empty.
mirror_file() {
  [ -s "$1" ] || return 1
  LOCAL_PACK_REGISTRY_MIRROR=$(cat "$1") || return 1
  MIRROR=$LOCAL_PACK_REGISTRY_MIRROR
}

# after_apply <command> <network> <machine>...: runs the command of up --after-apply once, as one
# command line of bash (its words are quoted as bash quotes them, so the caller quotes a path that
# holds a space, as printf %q does), with the network and every machine as its arguments.
after_apply() {
  local c=$1
  shift
  bash -c "$c \"\$@\"" after-apply "$@"
}

# jfields <json file> <expression>...: the values of the expressions in one JSON document,
# joined by "|"; a value the document does not hold is empty.
jfields() {
  local f=$1 e expr=""
  shift
  for e in "$@"; do expr+="${expr:+, }$e"; done
  yq -p json -o tsv "[[$expr] | join(\"|\")]" "$f"
}

# chart_judge <HelmRelease json> <chart> <version> <required: yes|no>: whether a release that the
# kit artifact of the run gives the chart of the tree (tree_patch) installed it. Prints one line;
# exit 0 when it is suspended (not judged), installed (the newest release is <chart> <version>,
# deployed, Ready at the current generation), or, when not required, named but not installed or
# not Ready yet; else 1, waiting (a release that does not take its chart from tree-charts waits
# too: the kit artifact gave it that source).
chart_judge() {
  local chart=$2 version=$3 required=$4 suspend gen ogen src ready reason hname hver hstatus
  IFS='|' read -r suspend gen ogen src ready reason hname hver hstatus < <(jfields "$1" .spec.suspend .metadata.generation \
    .status.observedGeneration .spec.chart.spec.sourceRef.name '([.status.conditions[] | select(.type == "Ready")][0].status)' \
    '([.status.conditions[] | select(.type == "Ready")][0].reason)' .status.history[0].chartName .status.history[0].chartVersion .status.history[0].status)
  if [ "$suspend" = true ]; then echo "suspended, not judged"; return 0; fi
  if [ "$src" != tree-charts ]; then echo "waiting: the HelmRelease takes its chart from ${src:-?}, not tree-charts"; return 1; fi
  if [ "$hname" = "$chart" ] && [ "$hver" = "$version" ] && [ "$hstatus" = deployed ] && [ "$ready" = True ] && [ "$ogen" = "$gen" ]; then
    echo "installed from the tree: $chart $version, Ready"; return 0
  fi
  if [ "$required" = yes ]; then echo "waiting: $chart $version of the tree is ${hstatus:-not installed}, Ready=${ready:-?} ${reason:-}"; return 1; fi
  echo "named from the tree, not judged Ready: $chart $version is ${hstatus:-not installed}, Ready=${ready:-?} ${reason:-}"
}

# --- the catalyst-api image of a run (see charts and up in the header) ----------------------------

# api_sources <tree>: the paths the image of catalyst-api is built from, one per line, sorted:
# API_CONTAINERFILE and the source of every COPY of it from the build context (not --from another
# stage), relative to the root of the tree, the build context of catalyst-build.yaml; a folder
# without its trailing slash. Exit 1 when the Containerfile does not exist, copies nothing from
# the build context, or holds a COPY or ADD that this rule does not read (an ADD, the JSON form, a
# continued line, a pattern, the whole context, a path outside the tree): then which paths build
# the image is not known.
api_sources() {
  local f="$1/$API_CONTAINERFILE" line s i from out=$API_CONTAINERFILE n=0
  local -a w
  [ -f "$f" ] || { echo "api_sources: $API_CONTAINERFILE does not exist" >&2; return 1; }
  while IFS= read -r line; do
    read -r -a w <<< "$line"
    if [ "${w[0]^^}" != COPY ] || [[ "$line" == *\\ ]]; then
      echo "api_sources: $API_CONTAINERFILE: a line this rule does not read: $line" >&2; return 1
    fi
    i=1 from=no
    while [ "$i" -lt "${#w[@]}" ] && [[ "${w[$i]}" == --* ]]; do
      [[ "${w[$i]}" != --from=* ]] || from=yes
      i=$((i + 1))
    done
    [ "$from" = no ] || continue
    [ $(( ${#w[@]} - i )) -ge 2 ] || { echo "api_sources: $API_CONTAINERFILE: a COPY without a source: $line" >&2; return 1; }
    for (( ; i < ${#w[@]} - 1; i++ )); do
      s=${w[$i]#./}
      s=${s%/}
      if ! [[ "$s" =~ ^[A-Za-z0-9_][A-Za-z0-9._/-]*$ ]] || [[ "/$s/" == */../* ]]; then
        echo "api_sources: $API_CONTAINERFILE: a source this rule does not read: ${w[$i]} in: $line" >&2; return 1
      fi
      out+=$'\n'"$s" n=$((n + 1))
    done
  done < <(grep -i -E '^[[:space:]]*(COPY|ADD)[[:space:]]' "$f")
  [ "$n" -gt 0 ] || { echo "api_sources: $API_CONTAINERFILE copies nothing from the build context" >&2; return 1; }
  printf '%s\n' "$out" | LC_ALL=C sort -u
}

# api_plan <tree> [<file of changed paths>]: where the console's catalyst-api image comes from, one
# line "<origin><tab><because>":
#   tree    and the first changed path (in the order of the file) that is a path of api_sources or
#           lies in one of its folders: up builds the image from the tree and the console runs it
#   pinned  and -: no changed path is one, or no file is given: the console runs the image that
#           the chart of the console release names
# The file holds one path per line, relative to the tree. Exit 1 when the file is named and does
# not exist, or api_sources fails.
api_plan() {
  local root=$1 list=${2:-} srcs p s
  srcs=$(api_sources "$root") || return 1
  if [ -n "$list" ]; then
    [ -f "$list" ] || { echo "api_plan: the file of changed paths $list does not exist" >&2; return 1; }
    while IFS= read -r p || [ -n "$p" ]; do
      while IFS= read -r s; do
        case "$p" in "$s" | "$s"/*) printf 'tree\t%s\n' "$p"; return 0 ;; esac
      done <<< "$srcs"
    done < "$list"
  fi
  printf 'pinned\t-\n'
}

# api_report <line of api_plan> <file of changed paths or ''>: one line, where the console's
# catalyst-api image comes from.
api_report() {
  local origin because
  IFS=$'\t' read -r origin because <<< "$1"
  if [ "$origin" = tree ]; then
    echo "catalyst-api: TREE, the image built with $API_CONTAINERFILE from the tree of this change (changed: $because)"
  elif [ -n "$2" ]; then
    echo "catalyst-api: pinned, the image the chart of $CONSOLE_RELEASE names (no changed path is a path the image is built from)"
  else
    echo "catalyst-api: pinned, the image the chart of $CONSOLE_RELEASE names (no list of changed paths)"
  fi
}

# api_chart <line of api_plan>: stdin has the lines of kit_plan; stdout the same lines, except that
# when the image comes from the tree the console release CONSOLE_RELEASE takes its chart from the
# tree too (origin tree, because: the path that took the image from the tree). The image of a
# commit runs under the chart of the same commit, as main ships them: the chart wires the
# environment the image reads, and the published chart the kit pins lags main until the release
# bot bumps the pin. On 2 December the image of a tree that exits without GITEA_ADMIN_USERNAME
# (CTL-801) ran under bp-catalyst-platform 1.4.2537, published before the change that wires it,
# and crash-looped for the 2400s of up (pull request 9461).
api_chart() {
  local origin because
  IFS=$'\t' read -r origin because <<< "$1"
  awk -F'\t' -v OFS='\t' -v r="$CONSOLE_RELEASE" -v o="$origin" -v b="$because" '
    o == "tree" && $1 == r && $8 == "published" && $9 != "-" { $8 = "tree"; $10 = b }
    { print }'
}

# api_console: stdin has the lines of kit_plan after api_chart; stdout says where the console release
# CONSOLE_RELEASE takes its chart from (tree ./<folder>, published <url>/<chart>:<version>, source
# <kind> <name> <url>, or nowhere); exit 0 when from the tree, else 1. api_chart leaves a console
# release that is not published with a folder of the tree as it is, and the image of the tree would
# again run under a chart that is not of its commit: up stops on it.
api_console() {
  awk -F'\t' -v r="$CONSOLE_RELEASE" '
    $1 == r { n++
      if ($8 == "tree") { print "tree ./" $9; t = 1 }
      else if ($8 == "published") print "published " $7 "/" $3 ":" $4 (($9 == "-") ? " (no folder of the tree holds it)" : "")
      else print "source " $5 " " $6 " " $7 }
    END { if (!n) print "nowhere (the kit holds no release " r ")"; exit (t && n == 1) ? 0 : 1 }'
}

# tree_commit <commit>: exit 0 when the tree ROOT is checked out at <commit>, the commit the pack
# installs (kit_build); else 1, saying both. A chart plan and an image of the tree are read from
# ROOT, so they must be that commit: on 2 December a pull request whose head predates CTL-801
# installed its head while the image was built from the merge of it with main, which exits without
# the credential that head's chart does not wire (pull request 9459).
tree_commit() {
  local head
  head=$(git -C "$ROOT" rev-parse HEAD 2> /dev/null) || { echo "tree_commit: the commit of the tree $ROOT cannot be read" >&2; return 1; }
  [ "$head" = "$1" ] || { echo "tree_commit: the tree $ROOT is at $head, not at the commit under test $1" >&2; return 1; }
}

# api_judge <Deployment json> <pods json> <ref or -> <digest or -> <required: yes|no>: whether the
# Deployment catalyst-system/catalyst-api of a region runs the image it must. The pods are those of
# its ReplicaSets (owner catalyst-api-<hash>) that are not being deleted. Prints one line; exit
#   0  there is no Deployment ({}) and it is not required: a secondary region, where slot 13
#      suspends the console release; or it runs: it names <ref> (with -, any image: the pinned
#      one), has handled its generation, every replica is updated and available, it has exactly
#      that many pods, and the container catalyst-api of each is Ready with the imageID
#      <repository of ref>@<digest> (with -, any imageID, which is named)
#   1  waiting: anything else
api_judge() {
  local ref=$3 digest=$4 required=$5 name gen ogen rep upd avail image rows pod ready id n=0 names="" ids=""
  IFS='|' read -r name gen ogen rep upd avail image < <(jfields "$1" .metadata.name .metadata.generation \
    .status.observedGeneration .spec.replicas .status.updatedReplicas .status.availableReplicas \
    '([.spec.template.spec.containers[] | select(.name == "catalyst-api")][0].image)')
  if [ -z "$name" ]; then
    if [ "$required" = yes ]; then echo "waiting: no Deployment catalyst-system/catalyst-api"; return 1; fi
    echo "no Deployment catalyst-system/catalyst-api in this region (the console release runs in the primary region), not judged"; return 0
  fi
  if [ "$ref" != - ] && [ "$image" != "$ref" ]; then
    echo "waiting: the Deployment names ${image:-no container catalyst-api}, not $ref"; return 1
  fi
  if ! [[ "$rep" =~ ^[1-9][0-9]*$ ]] || [ "$ogen" != "$gen" ] || [ "$upd" != "$rep" ] || [ "$avail" != "$rep" ]; then
    echo "waiting: the Deployment of $image has handled generation ${ogen:-?} of ${gen:-?}; ${upd:-0} updated and ${avail:-0} available of ${rep:-?}"; return 1
  fi
  rows=$(yq -p json -o tsv '.items[] | select(.metadata.deletionTimestamp == null and (.metadata.ownerReferences[0].name // "" | test("^catalyst-api-[a-z0-9]+$")))
      | [[.metadata.name, ([.status.containerStatuses[] | select(.name == "catalyst-api")][0].ready | tostring),
          ([.status.containerStatuses[] | select(.name == "catalyst-api")][0].imageID // "")] | join("|")]' "$2") \
    || { echo "waiting: the pods of the Deployment cannot be read"; return 1; }
  while IFS='|' read -r pod ready id; do
    [ -n "$pod" ] || continue
    n=$((n + 1)) names+="${names:+ }$pod"
    if [ "$ready" != true ] || [ -z "$id" ] || { [ "$digest" != - ] && [ "$id" != "${ref%:*}@$digest" ]; }; then
      echo "waiting: the pod $pod runs ${id:-no image yet} (Ready=$ready)$([ "$digest" = - ] || echo ", not ${ref%:*}@$digest")"; return 1
    fi
    case " $ids " in *" $id "*) ;; *) ids+="${ids:+ }$id" ;; esac
  done <<< "$rows"
  if [ "$n" != "$rep" ]; then echo "waiting: the Deployment has $n pod(s) of $rep replica(s): ${names:-none}"; return 1; fi
  if [ "$ref" = - ]; then echo "runs the pinned image $image as $ids: $n pod(s) ($names), Ready"; return 0; fi
  echo "runs $ref of the tree as ${ref%:*}@$digest: $n pod(s) ($names), Ready"
}

# --- commands -------------------------------------------------------------------------------

kin() { local m=$1; shift; docker exec -i "$m" kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml --request-timeout=20s "$@"; }

# resolve_lines <address> <machine>...: on every machine named, the reverse name of the address
# asked with dig through the machine's own resolver, the servers of its /etc/resolv.conf, as every
# process of the machine asks them (dig never reads /etc/hosts; at most RESOLVE_ATTEMPTS tries, 20
# seconds each), as the lines resolve_judge reads (dig_answer).
resolve_lines() {
  local ip=$1 m n st sv
  shift
  for m in "$@"; do
    for (( n = 1; n <= RESOLVE_ATTEMPTS; n++ )); do
      IFS=$'\t' read -r st sv < <(docker exec "$m" timeout 20 dig +time=5 +tries=1 -x "$ip" 2> /dev/null | dig_answer)
      case "$st" in NOERROR | NXDOMAIN) break ;; esac
      [ "$n" = "$RESOLVE_ATTEMPTS" ] || sleep 5
    done
    printf '%s\t%s\t%s\n' "$m" "$st" "$sv"
  done
}

# front_wait <module inputs> <region code>...: waits until the DaemonSet FRONT_DAEMONSET has a
# Ready Pod on every node of every region (front_judge); dies after FRONT_LIMIT seconds.
front_wait() {
  local vars=$1 code m s t0 all waiting
  shift
  local -A ready=()
  t0=$(date +%s)
  while :; do
    all=yes waiting=
    for code in "$@"; do
      [ -z "${ready[$code]:-}" ] || continue
      m=$(machine "$vars" "$code")
      s=$(kin "$m" -n "${FRONT_DAEMONSET%/*}" get daemonset "${FRONT_DAEMONSET#*/}" -o jsonpath='{.status.desiredNumberScheduled} {.status.numberReady}' 2> /dev/null || true)
      if front_judge "$s"; then
        ready[$code]=1
        log "$code: the DNS front $FRONT_DAEMONSET has a Ready Pod on each of its $(cut -d ' ' -f 1 <<< "$s") node(s) after $(( $(date +%s) - t0 ))s"
      else
        all=no waiting="$waiting $code (desired and Ready: ${s:-no DaemonSet})"
      fi
    done
    [ "$all" = yes ] && return 0
    [ $(( $(date +%s) - t0 )) -lt "$FRONT_LIMIT" ] || die "the DNS front $FRONT_DAEMONSET of the kit's $FRONT_RELEASE was not Ready on every node within ${FRONT_LIMIT}s of the kit core:$waiting"
    sleep 15
  done
}

# tofu_run <command> <argument>...: tofu in the module, its working data under LOCAL_PACK_DIR.
tofu_run() {
  local sub=$1
  shift
  TF_DATA_DIR="$DIR/tofu-data" tofu -chdir="$MODULE" "$sub" -no-color "$@"
}

# pull_secret <region> <machine>: the pull credential. Returns 1 while the template has not
# applied the Flux objects yet. Then it waits for the Secret flux-system/ghcr-pull: first boot
# does not write it, the Kustomization bootstrap-secrets renders it from the seed (SEC-154), once
# (kustomize.toolkit.fluxcd.io/ssa: IfNotPresent), so the credential patched here stays. A Secret
# that is not there PULL_SECRET_LIMIT seconds after the Flux objects, or a patch that fails, stops
# the run naming it; the log line is printed only after the patch succeeded. (Until SOV-510 this
# was pin_flux, which also pinned the Git source of the catalogue to the commit under test.)
pull_secret() {
  local code=$1 m=$2 auth cfg t
  kin "$m" -n flux-system get kustomization bootstrap-kit > /dev/null 2>&1 || return 1
  t=$(date +%s)
  until kin "$m" -n flux-system get secret ghcr-pull > /dev/null 2>&1; do
    [ $(( $(date +%s) - t )) -lt "$PULL_SECRET_LIMIT" ] \
      || die "$code: the Secret flux-system/ghcr-pull does not exist ${PULL_SECRET_LIMIT}s after the Flux objects (the Kustomization bootstrap-secrets renders it from the seed)"
    sleep 2
  done
  auth=$(printf '%s:%s' "$GHCR_USER" "$GHCR_TOKEN" | base64 -w0)
  cfg=$(printf '{"auths":{"ghcr.io":{"username":"%s","password":"%s","auth":"%s"}}}' "$GHCR_USER" "$GHCR_TOKEN" "$auth" | base64 -w0)
  printf '{"data":{".dockerconfigjson":"%s"}}' "$cfg" \
    | kin "$m" -n flux-system patch secret ghcr-pull --type merge --patch-file /dev/stdin > /dev/null \
    || die "$code: the patch of the Secret flux-system/ghcr-pull failed"
  log "$code: pull credential set"
}

# --- the kit artifact of a run (SOV-510, see up in the header) ---------------------------------

# kit_source <commit> <dir> <kit folder or ''> <registry of the charts of the tree>: the source
# of the run's kit artifact in <dir>: the files of <commit> the build reads (kr_source); with a kit
# folder (up --kit) LOCAL_KIT lists that folder's resources instead of its own (kit_rebase); with
# charts of the tree (LOCAL_PACK_DIR/tree-charts.tsv) LOCAL_KIT gains tree-charts.yaml (tree_repo)
# and, with them or the catalyst-api image of the tree (LOCAL_PACK_DIR/api-tag), the entries of
# tree_patch as its patches. LOCAL_KIT may hold no patches of its own. Exit 1 when a step fails.
kit_source() {
  local commit=$1 dir=$2 kit=$3 k="$2/$LOCAL_KIT/kustomization.yaml" res tag="" tns=""
  kr_source "$ROOT" "$commit" "$dir" && [ -f "$k" ] || return 1
  if [ -n "$kit" ]; then
    res=$(kit_rebase "$kit") && R="$res" yq -i '.resources = (strenv(R) | split("\n"))' "$k" || return 1
  fi
  [ "$(yq '.patches // [] | length' "$k")" = 0 ] || { echo "kit_source: $LOCAL_KIT/kustomization.yaml has patches of its own" >&2; return 1; }
  if [ -s "$DIR/api-tag" ]; then read -r tag tns < "$DIR/api-tag"; fi
  if [ -s "$DIR/tree-charts.tsv" ]; then
    tree_repo "$4" > "$dir/$LOCAL_KIT/tree-charts.yaml" && yq -i '.resources += ["tree-charts.yaml"]' "$k" || return 1
  fi
  if [ -s "$DIR/tree-charts.tsv" ] || [ -n "$tag" ]; then
    { echo "patches:"; tree_patch ${tag:+"$tag" "$tns"} < "$DIR/tree-charts.tsv"; } >> "$k" || return 1
  fi
}

# tree_object <commit> <folder>...: prints the Git tree of <commit> with the edits this checkout holds
# in the files Git tracks in those folders; no untracked file (a built charts/) is in it. The edits
# are the image pins that wait for the next cut, which conformance-local.yaml and
# test-mesh-hermetic.yaml write onto the checkout (release-cut pending-pins, FND-143 C4):
# `git archive <commit>` alone left them out and the pack ran images older than its charts. The
# index is a file of LOCAL_PACK_DIR, so the checkout's own index does not change.
tree_object() {
  local commit=$1
  local -x GIT_INDEX_FILE="$DIR/tree-index"
  shift
  rm -f "$GIT_INDEX_FILE"
  git -C "$ROOT" read-tree "$commit" && git -C "$ROOT" add -u -- "$@" && git -C "$ROOT" write-tree
}

# tree_push <commit> <registry>: packages the chart of every line of LOCAL_PACK_DIR/tree-charts.tsv
# as tree_object gives it (its folder and the folders of its file:// dependencies, built with
# scripts/helm-dep.sh build) and pushes it to <registry>/TREE_CHARTS over plain HTTP. Exit 1
# naming the chart that did not get there; its log is LOCAL_PACK_DIR/tree-pkg/<release>.log.
tree_push() {
  local rel ns chart ver kind name url origin folder because src="$DIR/tree-src" tgz log tree
  local -a folders
  rm -rf "$src" "$DIR/tree-pkg" && mkdir -p "$src" "$DIR/tree-pkg" || return 1
  while IFS=$'\t' read -r rel ns chart ver kind name url origin folder because; do
    log="$DIR/tree-pkg/$rel.log"
    mapfile -t folders < <(echo "$folder"; chart_deps "$ROOT" "$folder")
    tree=$(tree_object "$1" "${folders[@]}") \
      && git -C "$ROOT" archive --format=tar "$tree" "${folders[@]}" | tar -x -C "$src" \
      && bash "$ROOT/scripts/helm-dep.sh" build "$src/$folder" > "$log" 2>&1 \
      && tgz=$(helm package "$src/$folder" -d "$DIR/tree-pkg" 2>> "$log" | sed -n 's/^Successfully packaged chart and saved it to: //p') && [ -n "$tgz" ] \
      && helm push "$tgz" "oci://$2/$TREE_CHARTS" --plain-http >> "$log" 2>&1 \
      || { tail -n 20 "$log" >&2; echo "tree_push: the chart $chart of $folder was not packaged and pushed to $2/$TREE_CHARTS" >&2; return 1; }
  done < "$DIR/tree-charts.tsv"
}

# kit_keys <folder> <key or ''>: the key pairs of this up, made fresh in <folder>, which it clears
# first: cosign asks before it overwrites a key file, so a pair left by an earlier up in the same
# LOCAL_PACK_DIR would stop the next one (kr_keys also gives cosign no standard input). It makes
# the pair "run" when no key is given, and always the pair "other", whose public half the
# signature must refuse; it prints the private key that signs. Exit 1 naming what failed; a key
# given inside <folder> is refused (the clearing would remove it).
kit_keys() {
  local d=$1 key=$2
  case "$(realpath -m -- "${key:-/}")/" in
    "$(realpath -m -- "$d")"/*) echo "kit_keys: the key $key lies in $d, which every up clears: keep it elsewhere" >&2; return 1 ;;
  esac
  { rm -rf "$d" && mkdir -p "$d"; } || { echo "kit_keys: the folder $d could not be cleared" >&2; return 1; }
  if [ -z "$key" ]; then
    key="$d/run.key"
    kr_keys "$d" run || { echo "kit_keys: the key pair of the run could not be made" >&2; return 1; }
  fi
  kr_keys "$d" other || { echo "kit_keys: a second key pair could not be made" >&2; return 1; }
  echo "$key"
}

# kit_build <module inputs> <commit> <kit folder or ''> <key or ''>: the kit artifact of the run
# (up). Its source is kit_source; it is built with the release builder, sovereign-ops
# release-build --kit-only, built from this tree, at RELEASE_VERSION of the inputs, else
# 0.0.0-pack.<12 hex of the commit>; it is pushed to the registry of the run, <pack_prefix>-kit
# (kr_registry, on the default bridge until kit_attach); and it is signed by digest with up
# --kit-key, whose public half must be RELEASE_PUBLIC_KEY_B64 of the inputs, else with a key pair
# made for this run in LOCAL_PACK_DIR/kit-keys (kit_keys; never the release key). It must verify
# with that key and be refused with another, as the machines judge it. The inputs then name it:
# CATALOG_URL http://<host KIT_HOST of the machine network>:KR_PORT/<REGISTRY_PATH_RELEASE>/catalyst-kit,
# RELEASE_VERSION and RELEASE_PUBLIC_KEY_B64. The tools it runs were checked when up started
# (up_tools). A step that fails stops up naming it; the log names the seconds the whole took.
kit_build() {
  local vars=$1 commit=$2 kit=$3 key=$4 t0 ver rpath cidr host c reg sc built ref digest pub want src="$DIR/kit-src" out="$DIR/kit-out"
  t0=$(date +%s)
  ver=$(yq -p json '.variables.RELEASE_VERSION // ""' "$vars") && rpath=$(yq -p json '.variables.REGISTRY_PATH_RELEASE' "$vars") || die "kit: $vars cannot be read"
  [ -n "$ver" ] || ver="0.0.0-pack.${commit:0:12}"
  cidr=$(yq -p json '.machine_cidr // ""' "$vars")
  [ -n "$cidr" ] || cidr=$(sed -n '/^variable "machine_cidr"/,/^}/s/.*default *= *"\(.*\)".*/\1/p' "$MODULE/variables.tf")
  host=$(kr_host "$cidr" "$KIT_HOST") && [[ "$host" =~ ^[0-9]+(\.[0-9]+){3}$ ]] || die "kit: no host $KIT_HOST in the machine network '$cidr'"
  c="$(pack_prefix "$vars")-kit"
  reg=$(kr_registry "$c" "$c") || die "kit: the registry $c did not start"
  if [ -s "$DIR/tree-charts.tsv" ]; then
    tree_push "$commit" "$reg" || die "kit: the charts of the tree did not reach $reg"
  fi
  rm -rf "$src" "$out"
  kit_source "$commit" "$src" "$kit" "$host:$KR_PORT" || die "kit: the source of the kit artifact could not be made from $commit"
  ( cd "$ROOT/core/cmd/sovereign-ops" && GOTOOLCHAIN=auto CGO_ENABLED=0 go build -o "$DIR/bin/sovereign-ops" . ) > "$DIR/kit-ops-build.log" 2>&1 \
    || { tail -n 20 "$DIR/kit-ops-build.log"; die "kit: sovereign-ops did not build"; }
  sc=$(kr_commit "$src" "kit of $commit") && built=$(kr_build "$DIR/bin/sovereign-ops" "$src" "$sc" "$ver" "$out") || die "kit: release-build --kit-only failed (above)"
  IFS=$'\t' read -r ref digest <<< "$built"
  [ "$ref" = "$rpath/catalyst-kit:$ver" ] || die "kit: the build wrote $ref, not $rpath/catalyst-kit:$ver"
  kr_push "$out" "$reg" "$ref" "$digest" || die "kit: $ref did not reach $reg at $digest"
  key=$(kit_keys "$DIR/kit-keys" "$key") || die "kit: the key pairs of the run could not be made (above)"
  COSIGN_PASSWORD="" cosign public-key --key "$key" > "$DIR/kit-keys/kit.pub" 2> /dev/null && pub=$(base64 -w0 < "$DIR/kit-keys/kit.pub") \
    || die "kit: the public half of $key cannot be read"
  want=$(yq -p json '.variables.RELEASE_PUBLIC_KEY_B64 // ""' "$vars")
  if [ -n "$4" ] && [ "$(printf '%s' "$want" | base64 -d 2> /dev/null)" != "$(cat "$DIR/kit-keys/kit.pub")" ]; then
    die "kit: the public half of --kit-key $4 is not RELEASE_PUBLIC_KEY_B64 of the variables: the machines would refuse the kit"
  fi
  kr_sign "$reg/${ref%:*}@$digest" "$key" && kr_verify "$reg/${ref%:*}@$digest" "$DIR/kit-keys/kit.pub" "$DIR/kit-keys/other.pub" \
    || die "kit: ${ref%:*}@$digest was not signed, does not verify with the key of the run, or verifies with another key"
  ( umask 077; U="http://$host:$KR_PORT/$rpath/catalyst-kit" V="$ver" P="$pub" \
      yq -p json -o json '.variables.CATALOG_URL = strenv(U) | .variables.RELEASE_VERSION = strenv(V) | .variables.RELEASE_PUBLIC_KEY_B64 = strenv(P)' "$vars" > "$vars.next" ) \
    && cat "$vars.next" > "$vars" && rm -f "$vars.next" || die "kit: the variables of $vars could not name the kit"
  echo "$c $host" > "$DIR/kit-registry"
  log "kit: $ref@$digest of $commit, signed with ${4:-a key of this run}, served by $c at http://$host:$KR_PORT once kit_attach ran; $(( $(date +%s) - t0 ))s"
}

# kit_attach <module inputs>: right after the apply, the registry of kit_build joins the pack's
# network at its host KIT_HOST, the address CATALOG_URL names (once: a joined one is kept).
kit_attach() {
  local net c host
  net=$(pack_prefix "$1") && read -r c host < "$DIR/kit-registry" || die "kit: the registry of the run is not known"
  if ! docker inspect -f '{{json .NetworkSettings.Networks}}' "$c" | jq -e --arg n "$net" 'has($n)' > /dev/null; then
    docker network connect --ip "$host" "$net" "$c" || die "kit: the registry $c could not join the network $net at $host"
  fi
  log "kit: $c serves the kit at http://$host:$KR_PORT on $net"
}

# tree_states <region> <machine> <releases required Ready>: judges each release of
# LOCAL_PACK_DIR/tree-charts.tsv in the region with chart_judge (required: it is one of the named
# releases), writes "<release>: <verdict>" per release to LOCAL_PACK_DIR/tree/<region>.txt and
# prints the verdicts that are not done. Exit 0 when every release is done.
tree_states() {
  local code=$1 m=$2 required=" $3 " rel ns chart ver kind name url origin folder because hr req v st rc=0
  : > "$DIR/tree/$code.txt"
  while IFS=$'\t' read -r rel ns chart ver kind name url origin folder because; do
    hr="$DIR/tree/$code-$rel-helmrelease.json"
    # kubectl reads no stdin here: docker exec -i would otherwise take the rest of the list.
    kin "$m" -n "$ns" get helmrelease "$rel" -o json < /dev/null > "$hr" 2> /dev/null || echo '{}' > "$hr"
    req=no
    case "$required" in *" $rel "*) req=yes ;; esac
    st=0
    v=$(chart_judge "$hr" "$chart" "$(tree_version "$folder")" "$req") || st=$?
    echo "$rel: $v" >> "$DIR/tree/$code.txt"
    if [ "$st" != 0 ]; then rc=1; echo "$rel: $v"; fi
  done < "$DIR/tree-charts.tsv"
  return "$rc"
}

# tree_summary <region code>...: appends the verdicts of each region to LOCAL_PACK_DIR/kit-charts.txt.
tree_summary() {
  local code
  [ -s "$DIR/tree-charts.tsv" ] || return 0
  for code in "$@"; do
    { echo "$code:"; sed 's/^/  /' "$DIR/tree/$code.txt" 2> /dev/null || echo "  not judged"; } >> "$DIR/kit-charts.txt"
  done
}

# api_build <ref> <commit>: builds the image of catalyst-api from the tree ROOT as catalyst-build.yaml
# builds it (the root as the build context, API_CONTAINERFILE, BUILD_SHA the short commit of the
# tree, BUILD_TIME now), tagged <ref>, never pushed; without provenance and SBOM attestations, as
# the suite image of the run in self of conformance-local.yaml is built for ctr import. An image of
# that name already on this host is used as it is. Every build step and its time go to the log and
# LOCAL_PACK_DIR/api-build.log.
# Exit 1 when none of the API_IMAGE_ATTEMPTS attempts (each stopped after API_IMAGE_ATTEMPT_LIMIT
# seconds) built it.
api_build() {
  local ref=$1 commit=$2 a t0 rc=1
  if docker image inspect "$ref" > /dev/null 2>&1; then log "api image: $ref is on this host already, not built again"; return 0; fi
  for a in $(seq 1 "$API_IMAGE_ATTEMPTS"); do
    log "api image: build $ref with $API_CONTAINERFILE from the tree at $commit, attempt $a of $API_IMAGE_ATTEMPTS, stopped after ${API_IMAGE_ATTEMPT_LIMIT}s"
    t0=$(date +%s)
    rc=0
    DOCKER_BUILDKIT=1 timeout --kill-after=20 "$API_IMAGE_ATTEMPT_LIMIT" docker build --progress=plain --provenance=false --sbom=false --file "$ROOT/$API_CONTAINERFILE" \
      --build-arg "BUILD_SHA=${commit:0:7}" --build-arg "BUILD_TIME=$(date -u +%Y-%m-%dT%H:%M:%SZ)" --tag "$ref" "$ROOT" \
      2>&1 | tee "$DIR/api-build.log" || rc=$?
    if [ "$rc" = 0 ]; then log "api image: $ref built in $(($(date +%s) - t0))s, attempt $a"; return 0; fi
    log "api image: attempt $a ended with exit code $rc after $(($(date +%s) - t0))s (124: stopped at the limit);" \
      "the last step it reached: $(grep -E '^#[0-9]+ \[' "$DIR/api-build.log" | tail -1 || true)"
  done
  return 1
}

# api_load <machine> <ref> <archive>: imports the image <ref> (the docker save of it in <archive>)
# into the containerd of k3s on the machine and makes its reference by digest <repository>@<digest>
# with ctr images tag, as the run in self of conformance-local.yaml does (the import's own
# --digests makes none for a named image in the containerd of k3s v1.31.8), so that a pod that runs
# it reports that reference as its imageID. Prints the digest. Exit 1, naming the step, when the
# import fails or the machine then holds no digest or no reference by digest for it.
api_load() {
  local m=$1 ref=$2 repo=${2%:*} got refs
  docker exec -i "$m" /usr/local/bin/k3s ctr -n k8s.io images import --all-platforms --base-name "$repo" - < "$3" > /dev/null \
    || { echo "api_load: $m did not import $ref" >&2; return 1; }
  got=$(docker exec "$m" /usr/local/bin/k3s ctr -n k8s.io images ls "name==$ref" < /dev/null | awk -v ref="$ref" '$1 == ref {print $3}')
  [[ "$got" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "api_load: $m holds no digest for $ref: '$got'" >&2; return 1; }
  docker exec "$m" /usr/local/bin/k3s ctr -n k8s.io images tag --force "$ref" "$repo@$got" < /dev/null > /dev/null \
    || { echo "api_load: $m could not tag $ref as $repo@$got" >&2; return 1; }
  refs=$(docker exec "$m" /usr/local/bin/k3s ctr -n k8s.io images ls -q < /dev/null | grep -c -x -F -- "$repo@$got" || true)
  [ "$refs" = 1 ] || { echo "api_load: $m has no reference $repo@$got" >&2; return 1; }
  echo "$got"
}

# api_load_pack <module inputs> <ref>: loads the image <ref> into every machine of the pack
# (machines): waits until the machine's k3s answers ctr (within API_LOAD_LIMIT seconds), then
# api_load. Every machine must hold it under one digest, which goes to LOCAL_PACK_DIR/api-digest;
# one line per machine goes to the log and to api-image.txt. A machine that does not answer, does
# not load it or holds another digest stops the run, naming it.
api_load_pack() {
  local ref=$2 all m t got digest="" tar="$DIR/api-image.tar"
  all=$(machines "$1") || die "api image: the machines of the pack cannot be named from $1"
  docker save "$ref" > "$tar" || die "api image: docker save of $ref failed"
  while IFS= read -r m; do
    t=$(date +%s)
    until docker exec "$m" /usr/local/bin/k3s ctr -n k8s.io images ls -q < /dev/null > /dev/null 2>&1; do
      [ $(( $(date +%s) - t )) -lt "$API_LOAD_LIMIT" ] || die "api image: the k3s of $m does not answer ctr within ${API_LOAD_LIMIT}s"
      sleep 5
    done
    got=$(api_load "$m" "$ref" "$tar") || die "api image: $m did not load $ref"
    [ -z "$digest" ] || [ "$got" = "$digest" ] || die "api image: $m holds $ref as $got, another machine as $digest"
    digest=$got
    log "api image: $m holds $ref as ${ref%:*}@$digest"
    echo "  $m holds it as ${ref%:*}@$digest" >> "$DIR/api-image.txt"
  done <<< "$all"
  rm -f "$tar"
  echo "$digest" > "$DIR/api-digest"
}

# api_states <region> <machine> <ref or -> <digest or -> <required: yes|no>: reads the Deployment
# catalyst-system/catalyst-api and its pods in the region, judges them with api_judge, writes the
# verdict to LOCAL_PACK_DIR/api/<region>-api.txt and prints it; exit as api_judge. A Deployment the
# API server says is NotFound is {}; any other failed read waits, its error kept in the .err file
# beside the JSON.
api_states() {
  local code=$1 m=$2 d="$DIR/api/$1-api-deployment.json" p="$DIR/api/$1-api-pods.json" v st=0
  if ! kin "$m" -n catalyst-system get deployment catalyst-api -o json < /dev/null > "$d" 2> "${d%.json}.err"; then
    if grep -q -F '(NotFound)' "${d%.json}.err"; then echo '{}' > "$d"; else
      v="waiting: the Deployment catalyst-system/catalyst-api cannot be read: $(tr '\n' ' ' < "${d%.json}.err")"
      echo "$v" | tee "$DIR/api/$code-api.txt"; return 1
    fi
  fi
  kin "$m" -n catalyst-system get pods -l app.kubernetes.io/name=catalyst-api -o json < /dev/null > "$p" 2> "${p%.json}.err" \
    || echo '{"items": []}' > "$p"
  v=$(api_judge "$d" "$p" "$3" "$4" "$5") || st=$?
  echo "$v" | tee "$DIR/api/$code-api.txt"
  return "$st"
}

# cmd_charts [--changed <file>]: see charts in the header.
cmd_charts() {
  local changed=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --changed) changed="${2:-}"; [ -n "$changed" ] || usage; shift 2 ;;
      *) usage ;;
    esac
  done
  local plan api
  plan=$(kit_plan "$ROOT" "$changed") || die "charts: the kit chart plan could not be made"
  api=$(api_plan "$ROOT" "$changed") || die "charts: the catalyst-api image plan could not be made"
  plan=$(api_chart "$api" <<< "$plan")
  plan_report "$changed" <<< "$plan"
  api_report "$api" "$changed"
}

# report_state <module inputs> <region code>...: prints the state of every named region for
# the job log. Per region: every HelmRelease and Flux Kustomization, every pod that does not
# run, and the last 12 log lines of the first 8 of those pods. Then a summary, the regions in
# the order given: the HelmReleases and Flux Kustomizations that are neither Ready nor
# suspended, and the first 8 pods that do not run. The caller names the primary region last,
# so the lines directly above the error of a failed run are the summary of that region. It is
# called when a time limit ends a wait, so that the log names what was not Ready and why. It
# never fails.
report_state() {
  local vars=$1 code m pod rest
  local -A flux=() pods=()
  shift
  for code in "$@"; do
    m=$(machine "$vars" "$code")
    flux[$code]=$(kin "$m" get helmrelease,kustomization -A -o json 2> /dev/null || true)
    pods[$code]=$(kin "$m" get pods -A -o json 2> /dev/null | pod_lines || true)
    echo "---- $code: every HelmRelease and Flux Kustomization ----"
    printf '%s' "${flux[$code]}" | state_lines all || true
    echo "---- $code: pods that do not run ----"
    [ -z "${pods[$code]}" ] || echo "${pods[$code]}"
    echo "---- $code: last log lines of at most 8 of these pods ----"
    while read -r pod rest; do
      case "$pod" in */*) ;; *) continue ;; esac
      echo "-- $pod"
      kin "$m" -n "${pod%%/*}" logs "${pod#*/}" --all-containers --tail=12 < /dev/null 2>&1 | cut -c1-300 || true
    done < <(echo "${pods[$code]}" | head -8)
  done
  echo "---- summary: what is not Ready, and the first pods that do not run ----"
  for code in "$@"; do
    { printf '%s' "${flux[$code]}" | state_lines failing || true; echo "${pods[$code]}" | head -8; }       | sed -e '/^$/d' -e "s/^/$code: /"
  done
  echo "---- end of the state report ----"
}

# forward_start <kubeconfig>: the port forward of this host's 127.0.0.1:CONSOLE_PORT to the
# Service catalyst-system/catalyst-api, started once and left running for later steps.
forward_start() {
  local pid
  pid=$(cat "$DIR/console-forward.pid" 2> /dev/null || true)
  if [ -n "$pid" ] && kill -0 "$pid" 2> /dev/null; then return 0; fi
  setsid nohup kubectl --kubeconfig "$1" -n catalyst-system port-forward --address 127.0.0.1 \
    svc/catalyst-api "$CONSOLE_PORT:8080" < /dev/null >> "$DIR/console-forward.log" 2>&1 &
  echo $! > "$DIR/console-forward.pid"
}

forward_stop() {
  local pid
  pid=$(cat "$DIR/console-forward.pid" 2> /dev/null || true)
  if [ -n "$pid" ] && kill -0 "$pid" 2> /dev/null; then kill "$pid" 2> /dev/null || true; fi
  rm -f "$DIR/console-forward.pid"
}

# mesh_status <machine>: one line per Cilium agent of the machine's region, "<pod> <what
# MESH_STATUS printed>". It never fails.
mesh_status() {
  local m=$1 pod
  for pod in $(kin "$m" -n kube-system get pods -l k8s-app=cilium -o name 2> /dev/null); do
    echo "${pod#pod/} $(kin "$m" -n kube-system exec "${pod#pod/}" -c cilium-agent -- cilium-dbg status -o "$MESH_STATUS" < /dev/null 2> /dev/null || true)"
  done
}

# previous_logs <machine>: stdin is what restart_lines printed for the machine's region. Per
# container a header line, the line of restart_lines, then the last PREVIOUS_TAIL lines of the
# log of its previous run (kubectl logs --previous), each cut at 500 characters. kubectl reads
# no stdin here: docker exec -i would otherwise take the rest of the list. It never fails.
previous_logs() {
  local m=$1 pod container rest
  while read -r pod container rest; do
    case "$pod" in */*) ;; *) continue ;; esac
    echo "---- $pod $container $rest"
    kin "$m" -n "${pod%%/*}" logs "${pod#*/}" -c "$container" --previous --tail="$PREVIOUS_TAIL" < /dev/null 2>&1 | cut -c1-500 || true
  done
}

# mesh_connect <module inputs> <region code>...: connects the mesh of the regions as the parent
# does (see up above) and waits until every agent reports every peer ready. The CA, the client
# certificates and their keys pass through shell variables and pipes only, never a file.
mesh_connect() {
  local vars=$1 code m t doc ca crt key peers
  shift
  local reg
  reg=$(tofu_run output -state="$DIR/terraform.tfstate" -raw network_registry)
  doc='{"regions": []}'
  t=$(date +%s)
  for code in "$@"; do
    m=$(machine "$vars" "$code")
    until ca=$(kin "$m" -n kube-system get secret cilium-ca -o 'jsonpath={.data.ca\.crt}' 2> /dev/null) && [ -n "$ca" ] \
      && crt=$(kin "$m" -n kube-system get secret clustermesh-apiserver-remote-cert -o 'jsonpath={.data.tls\.crt}' 2> /dev/null) && [ -n "$crt" ] \
      && key=$(kin "$m" -n kube-system get secret clustermesh-apiserver-remote-cert -o 'jsonpath={.data.tls\.key}' 2> /dev/null) && [ -n "$key" ]; do
      [ $(( $(date +%s) - t )) -lt "$MESH_LIMIT" ] \
        || die "$code: the Secrets kube-system/cilium-ca and clustermesh-apiserver-remote-cert did not appear within ${MESH_LIMIT}s"
      sleep 10
    done
    doc=$(MESH_REGISTRY="$reg" MESH_CA="$ca" MESH_CRT="$crt" MESH_KEY="$key" mesh_add "$code" <<< "$doc") || die "$code: no mesh entry"
  done
  for code in "$@"; do
    m=$(machine "$vars" "$code")
    mesh_secret "$code" <<< "$doc" | kin "$m" apply --server-side --field-manager=local-pack -f - > /dev/null \
      || die "$code: the Secret kube-system/cilium-clustermesh was not written"
    mesh_aliases "$code" <<< "$doc" | kin "$m" -n kube-system patch daemonset cilium --type strategic --patch-file /dev/stdin > /dev/null \
      || die "$code: the host aliases of the DaemonSet kube-system/cilium were not written"
    kin "$m" -n kube-system rollout restart daemonset/cilium deployment/cilium-operator deployment/clustermesh-apiserver > /dev/null \
      || die "$code: cilium, cilium-operator and clustermesh-apiserver did not restart"
    log "$code: mesh peers $(mesh_peers "$code" <<< "$doc") written, cilium restarted"
  done
  local all
  while :; do
    all=yes
    for code in "$@"; do
      m=$(machine "$vars" "$code")
      peers=$(mesh_peers "$code" <<< "$doc")
      # shellcheck disable=SC2086
      if ! mesh_status "$m" | mesh_judge $peers > "$DIR/mesh-$code.txt"; then all=no; fi
    done
    [ "$all" = yes ] && break
    if [ $(( $(date +%s) - t )) -ge "$MESH_LIMIT" ]; then
      for code in "$@"; do log "$code: $(tr '\n' ';' < "$DIR/mesh-$code.txt")"; done
      die "the mesh was not ready in every region within ${MESH_LIMIT}s"
    fi
    sleep 15
  done
  log "mesh: every agent reports every peer cluster ready after $(( $(date +%s) - t ))s"
}

# cmd_image: see image in the header. Log lines and the build go to standard error; standard
# output holds the name only.
cmd_image() {
  local tag a t0 rc=1
  mkdir -p "$DIR"
  tag=$(image_tag "$MODULE/image") || die "image: the folder $MODULE/image holds no file"
  if docker image inspect "$tag" > /dev/null 2>&1; then
    log "image: $tag is on this host already, not built again" >&2
  else
    for a in $(seq 1 "$IMAGE_ATTEMPTS"); do
      log "image: build $tag, attempt $a of $IMAGE_ATTEMPTS, stopped after ${IMAGE_ATTEMPT_LIMIT}s" >&2
      t0=$(date +%s)
      rc=0
      DOCKER_BUILDKIT=1 timeout --kill-after=20 "$IMAGE_ATTEMPT_LIMIT" \
        docker build --progress=plain --tag "$tag" --file "$MODULE/image/Containerfile" "$MODULE/image" \
        2>&1 | tee "$DIR/image-build.log" >&2 || rc=$?
      if [ "$rc" = 0 ]; then
        log "image: $tag built in $(($(date +%s) - t0))s, attempt $a" >&2
        break
      fi
      log "image: attempt $a ended with exit code $rc after $(($(date +%s) - t0))s (124: stopped at the limit);" \
        "the last step it reached: $(grep -E '^#[0-9]+ \[' "$DIR/image-build.log" | tail -1 || true)" >&2
    done
    [ "$rc" = 0 ] || die "image: $tag did not build in $IMAGE_ATTEMPTS attempts of at most ${IMAGE_ATTEMPT_LIMIT}s"
  fi
  echo "$tag" > "$DIR/machine-image"
  echo "$tag"
}

# up_tools: every tool up runs, checked before up starts anything, so that a host without one is
# refused in up's first seconds with one sentence naming it, not minutes later in the middle (the
# mesh test of SOV-510's pull request stopped at "kit: oras is not on PATH" after the plans and
# the machine image). helm is checked once the chart plan names a chart of the tree (cmd_up).
up_tools() {
  local tool why
  for tool in docker git jq yq python3 curl tofu kubectl go oras cosign; do
    command -v "$tool" > /dev/null && continue
    case "$tool" in
      docker) why="it runs the machines and the registry of the kit" ;;
      git) why="it reads the commit under test" ;;
      jq | yq) why="it reads the inputs, the kit and the release builder's output" ;;
      python3) why="it writes the module inputs" ;;
      curl) why="it waits for the registry of the kit" ;;
      tofu) why="it applies the module of the pack" ;;
      kubectl) why="it checks that this host reaches the API server of each region" ;;
      go) why="it builds the release builder and the session minter of $SUITE" ;;
      oras) why="it pushes the kit artifact of the tree to the registry of the run" ;;
      cosign) why="it makes the key pairs of the run and signs and verifies the kit artifact" ;;
    esac
    die "up: $tool is not on PATH: $why (install it as .github/workflows/conformance-local.yaml does)"
  done
}

cmd_up() {
  local regions="" branch="" commit="" changed="" changed_set=no kit="" kitkey="" varsfile="" mirror="" after=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --regions) regions="${2:-}"; shift 2 ;;
      --branch) branch="${2:-}"; shift 2 ;;
      --commit) commit="${2:-}"; shift 2 ;;
      --changed) changed="${2:-}"; changed_set=yes; shift 2 ;;
      --kit) kit="${2:-}"; [ -n "$kit" ] || usage; shift 2 ;;
      --kit-key) kitkey="${2:-}"; [ -n "$kitkey" ] || usage; shift 2 ;;
      --variables) varsfile="${2:-}"; [ -n "$varsfile" ] || usage; shift 2 ;;
      --mirror) mirror="${2:-}"; [ -n "$mirror" ] || usage; shift 2 ;;
      --after-apply) after="${2:-}"; [ -n "$after" ] || usage; shift 2 ;;
      *) usage ;;
    esac
  done
  [ "$changed_set" = no ] || [ -n "$changed" ] || usage
  if [ -n "$kit" ]; then
    kit="${kit%/}"
    kit_rebase "$kit" > /dev/null || die "--kit $kit is not a kit folder of the tree whose resources lie in clusters/_template"
    KIT_PATH=$kit
  fi
  if [ -n "$kitkey" ] && [ ! -s "$kitkey" ]; then
    die "--kit-key $kitkey does not exist"
  fi
  [ -z "$varsfile" ] || [ -f "$varsfile" ] || die "--variables $varsfile does not exist"
  if [ -n "$mirror" ]; then
    mirror_file "$mirror" || die "--mirror $mirror does not exist or is empty"
  fi
  case "$regions" in
    1) fixture="$FIXTURES/single-region.tfvars.json" ;;
    2) fixture="$FIXTURES/two-region.tfvars.json" ;;
    *) usage ;;
  esac
  [[ "$commit" =~ ^[0-9a-f]{40}$ ]] || usage
  [ -n "$branch" ] || usage
  if [ -z "${GHCR_USER:-}" ] || [ -z "${GHCR_TOKEN:-}" ]; then
    die "GHCR_USER and GHCR_TOKEN must be set: the kit pulls private charts and images from ghcr.io"
  fi
  up_tools
  mkdir -p "$DIR/tree"
  # The catalyst-api image of this run: from the tree when the change touches a path it is built
  # from (charts above), otherwise the pinned one.
  local api api_origin api_commit="" api_ref=- api_digest=- api_ns
  mkdir -p "$DIR/api"
  : > "$DIR/api-tag"
  api=$(api_plan "$ROOT" "$changed") || die "the catalyst-api image plan could not be made"
  IFS=$'\t' read -r api_origin _ <<< "$api"
  # The kit charts of this run: the ones the change touches come from the tree (charts above), and
  # the console release too when its image does (api_chart).
  local plan
  plan=$(kit_plan "$ROOT" "$changed") || die "the kit chart plan could not be made"
  api_chart "$api" <<< "$plan" > "$DIR/kit-plan.tsv"
  awk -F'\t' '$8 == "tree"' "$DIR/kit-plan.tsv" > "$DIR/tree-charts.tsv"
  if [ -s "$DIR/tree-charts.tsv" ] && ! command -v helm > /dev/null; then
    die "up: helm is not on PATH: it packages the charts of the tree that this change touches into the registry of the run"
  fi
  plan_report "$changed" < "$DIR/kit-plan.tsv" > "$DIR/kit-charts.txt"
  cat "$DIR/kit-charts.txt"
  # The machines' resolver (resolver_plan): for a kit with the DNS front and its host port, the
  # host's own upstream name servers; a host without one stops up here, before any machine exists.
  local upstream
  upstream=$(resolver_plan "$DIR/kit-plan.tsv" "$MODULE/main.tf" "$RESOLVED_CONF" "$HOST_RESOLV_CONF") || die "$upstream"
  # The image of the tree runs only under the console chart of the tree (api_console).
  local console
  if [ "$api_origin" = tree ] && ! console=$(api_console < "$DIR/kit-plan.tsv"); then
    die "the catalyst-api image comes from the tree and the console release $CONSOLE_RELEASE takes its chart from $console: the image of a commit runs only under the console chart of that commit"
  fi
  # What comes from the tree is read from ROOT and installed from the commit under test: one commit.
  if [ "$api_origin" = tree ] || [ -s "$DIR/tree-charts.tsv" ] || [ -n "$kit" ]; then
    tree_commit "$commit" || die "the tree is not the commit under test: check out $commit, the commit the pack installs, so that the charts and the catalyst-api image of the tree are that commit"
  fi
  api_report "$api" "$changed" > "$DIR/api-image.txt"
  if [ "$api_origin" = tree ]; then
    api_commit=$commit
    api_ref="$API_REPO:tree-${api_commit:0:12}"
    api_ns=$(awk -F'\t' -v r="$CONSOLE_RELEASE" '$1 == r {print $2}' "$DIR/kit-plan.tsv")
    [ -n "$api_ns" ] || die "the kit holds no release $CONSOLE_RELEASE: nothing would run the catalyst-api image of the tree"
    echo "tree-${api_commit:0:12} $api_ns" > "$DIR/api-tag"
  fi
  cat "$DIR/api-image.txt"
  local vars="$DIR/pack.tfvars.json" dep="${commit:0:16}" t0 code m pcode pm image
  image=$(cmd_image)
  if [ "$api_origin" = tree ]; then
    t0=$(date +%s)
    api_build "$api_ref" "$api_commit" \
      || die "api image: $api_ref did not build in $API_IMAGE_ATTEMPTS attempts of at most ${API_IMAGE_ATTEMPT_LIMIT}s"
    echo "  image $api_ref of the tree at $api_commit, docker image id $(docker image inspect --format '{{.Id}}' "$api_ref"), ready after $(( $(date +%s) - t0 ))s, never pushed" >> "$DIR/api-image.txt"
  fi
  up_vars "$fixture" "$vars" "$dep" "$branch" "$image" "$varsfile" || die "up: the module inputs $vars are not written (above)"
  # The kit's images are pulled within CORE_LIMIT: say where from, so a run without the caches shows.
  if [ -n "$mirror" ]; then
    log "machines: their registry file is the one --mirror $mirror gives (it replaces MIRROR and LOCAL_PACK_REGISTRY_MIRROR)"
  elif [ -n "${LOCAL_PACK_REGISTRY_MIRROR:-}" ]; then
    log "machines: their registry file is the one LOCAL_PACK_REGISTRY_MIRROR gives (set by the caller; not whether its endpoints answer)"
  else
    log "machines: their registry file is the pack's own (MIRROR: the upstream registries, no cache)"
  fi
  log "variables: the kit's chart sources read $PUBLISHED_URL (PUBLISHED_VARIABLES)"
  if [ -n "$varsfile" ]; then
    log "variables: $(grep -c '^[A-Z]' "$varsfile") keys set from $varsfile"
  fi
  if [ -n "$upstream" ]; then
    resolver_inputs "$vars" "$upstream" || die "the host's name servers could not be written into the module inputs $vars"
    log "machines: the kit holds the DNS front $FRONT_RELEASE with host port 53, so each resolves through the host's upstream name servers $upstream, written into its /etc/resolv.conf before k3s starts"
  else
    log "machines: the kit holds no DNS front with host port 53 ($FRONT_RELEASE): they keep Docker's resolver"
  fi
  kit_build "$vars" "$commit" "$kit" "$kitkey"
  local codes
  mapfile -t codes < <(region_codes "$vars")
  pcode=$(primary_code "$vars")

  log "host: kernel modules and inotify limits for the machines"
  for mod in overlay br_netfilter nf_conntrack ip_tables iptable_nat iptable_filter iptable_mangle iptable_raw \
             ip6_tables ip6table_filter ip6table_nat ip6table_mangle xt_socket xt_mark xt_conntrack xt_comment \
             xt_MASQUERADE xt_TPROXY xt_CT ip_set wireguard vxlan sch_ingress cls_bpf; do
    sudo modprobe "$mod" 2> /dev/null || log "module $mod: not loaded"
  done
  sudo sysctl -w net.netfilter.nf_conntrack_max=1048576 fs.inotify.max_user_instances=8192 \
    fs.inotify.max_user_watches=1048576 fs.inotify.max_queued_events=16384 > /dev/null || log "sysctl: limits not raised"

  log "build the session minter of the suite"
  mkdir -p "$DIR/bin"
  (cd "$SUITE" && go build -o "$BIN" ./cmd/sovereign-acceptance) > "$DIR/minter-build.log" 2>&1 \
    || { tail -40 "$DIR/minter-build.log"; die "the suite did not build"; }

  log "tofu init and apply: ${#codes[@]} region(s), deployment $dep, $branch at $commit, machine image $image"
  tofu_run init -input=false > "$DIR/tofu-init.log" 2>&1 || { tail -40 "$DIR/tofu-init.log"; die "tofu init failed"; }
  if ! tofu_run apply -input=false -auto-approve -var-file="$vars" -state="$DIR/terraform.tfstate" > "$DIR/tofu-apply.log" 2>&1; then
    tail -60 "$DIR/tofu-apply.log"
    die "tofu apply failed"
  fi
  t0=$(date +%s)
  kit_attach "$vars"
  if [ -n "$after" ]; then
    local net ms
    net=$(pack_prefix "$vars") || die "the network of the pack cannot be named"
    mapfile -t ms < <(machines "$vars")
    [ "${#ms[@]}" -gt 0 ] || die "the machines of the pack cannot be named"
    log "after the apply: $after $net ${ms[*]}"
    after_apply "$after" "$net" "${ms[@]}" || die "the command after the apply failed: $after"
  fi

  declare -A pinned=() done_=()
  while :; do
    local all=yes
    for code in "${codes[@]}"; do
      m=$(machine "$vars" "$code")
      if docker exec "$m" sh -c 'ls /var/lib/catalyst/*-FAILED' > /dev/null 2>&1; then
        docker exec "$m" sh -c 'ls /var/lib/catalyst/*-FAILED; tail -60 /var/log/cloud-init-output.log' || true
        die "$code: the boot template failed"
      fi
      if [ -z "${pinned[$code]:-}" ]; then
        if pull_secret "$code" "$m"; then pinned[$code]=1; fi
      fi
      if [ -z "${done_[$code]:-}" ] && docker exec "$m" test -f /var/lib/catalyst/cloud-init-complete 2> /dev/null; then
        done_[$code]=1
        log "$code: boot template complete after $(( $(date +%s) - t0 ))s"
      fi
      [ -n "${pinned[$code]:-}" ] && [ -n "${done_[$code]:-}" ] || all=no
    done
    [ "$all" = yes ] && break
    [ $(( $(date +%s) - t0 )) -lt "$MARKER_LIMIT" ] || die "the boot template did not complete within ${MARKER_LIMIT}s"
    sleep 5
  done
  # The catalyst-api image of the tree goes into every machine before the console release installs.
  if [ "$api_origin" = tree ]; then
    api_load_pack "$vars" "$api_ref"
    api_digest=$(cat "$DIR/api-digest")
  fi

  # The regions for the state report: the primary region last.
  local others=()
  for code in "${codes[@]}"; do
    if [ "$code" != "$pcode" ]; then others+=("$code"); fi
  done
  local last=0 notready hrs
  while :; do
    local all=yes
    for code in "${codes[@]}"; do
      m=$(machine "$vars" "$code")
      hrs=$(kin "$m" get helmrelease -A -o json 2> /dev/null || true)
      [ -n "$hrs" ] || hrs='{"items": []}'
      if ! notready=$(printf '%s' "$hrs" | core_judge "$(core_for "$code" "$pcode")"); then
        all=no
        if [ $(( $(date +%s) - last )) -ge 120 ]; then
          log "$code: not Ready: $(echo "$notready" | tr '\n' ';')"
          log "$code: every HelmRelease that is not Ready: $(printf '%s' "$hrs" | state_lines not-ready)"
        fi
      fi
      # The kit charts of the tree: installed from it, Ready where the core needs them.
      if [ -s "$DIR/tree-charts.tsv" ] && ! tree_states "$code" "$m" "$(core_for "$code" "$pcode")" > "$DIR/tree/$code-waiting.txt"; then
        all=no
        if [ $(( $(date +%s) - last )) -ge 120 ]; then log "$code: kit charts of the tree: $(tr '\n' ';' < "$DIR/tree/$code-waiting.txt")"; fi
      fi
    done
    [ $(( $(date +%s) - last )) -ge 120 ] && last=$(date +%s)
    [ "$all" = yes ] && break
    if [ $(( $(date +%s) - t0 )) -ge "$CORE_LIMIT" ]; then
      report_state "$vars" "${others[@]}" "$pcode"
      [ -s "$DIR/tree-charts.tsv" ] || die "the kit core was not Ready within ${CORE_LIMIT}s"
      tree_summary "${codes[@]}"
      for code in "${codes[@]}"; do log "$code: kit charts of the tree: $(tr '\n' ';' < "$DIR/tree/$code.txt")"; done
      die "the kit core, or a kit chart of the tree, was not Ready within ${CORE_LIMIT}s"
    fi
    sleep 15
  done
  log "kit core Ready in every region after $(( $(date +%s) - t0 ))s"
  # A kit with the DNS front and its host port: once the front runs on every node, every machine
  # resolves a name through its own resolver (resolve_judge). The name is the reverse name of the
  # first of the host's name servers the machines were given: only that server has to answer it,
  # and an answer that the name has no record counts, so it holds in a run whose machines reach
  # nothing on the internet but those servers.
  if [ -n "$upstream" ]; then
    front_wait "$vars" "${codes[@]}"
    local mlist resolved ptr
    local -a mach
    if ! mlist=$(machines "$vars") || [ -z "$mlist" ]; then die "the machines of the pack cannot be named"; fi
    mapfile -t mach <<< "$mlist"
    ptr=$(ptr_name "${upstream%% *}")
    if ! resolved=$(resolve_lines "${upstream%% *}" "${mach[@]}" | resolve_judge "$ptr" "${#mach[@]}"); then
      printf '%s\n' "$resolved" >&2
      die "$(head -n 1 <<< "$resolved")"
    fi
    log "each of the ${#mach[@]} machines resolves $ptr through its own resolver while the DNS front holds port 53"
  fi
  if [ -s "$DIR/tree-charts.tsv" ]; then
    tree_summary "${codes[@]}"
    for code in "${codes[@]}"; do log "$code: kit charts of the tree: $(tr '\n' ';' < "$DIR/tree/$code.txt")"; done
  fi
  if [ "${#codes[@]}" -ge 2 ]; then mesh_connect "$vars" "${codes[@]}"; fi

  pm=$(machine "$vars" "$pcode")
  local avail=""
  until [ "${avail:-0}" -ge 1 ] 2> /dev/null; do
    if [ $(( $(date +%s) - t0 )) -ge "$CORE_LIMIT" ]; then
      report_state "$vars" "$pcode"
      die "$pcode: catalyst-system/catalyst-api was not available within ${CORE_LIMIT}s"
    fi
    sleep 10
    avail=$(kin "$pm" -n catalyst-system get deployment catalyst-api -o jsonpath='{.status.availableReplicas}' 2> /dev/null || true)
  done
  log "$pcode: the console's API is available after $(( $(date +%s) - t0 ))s"
  # The image the console's API runs, in every region (api_judge; required in the primary region).
  local req aok alast=0
  while :; do
    aok=yes
    for code in "${codes[@]}"; do
      req=no
      [ "$code" != "$pcode" ] || req=yes
      api_states "$code" "$(machine "$vars" "$code")" "$api_ref" "$api_digest" "$req" > /dev/null || aok=no
    done
    [ "$aok" = yes ] && break
    if [ $(( $(date +%s) - t0 )) -ge "$CORE_LIMIT" ]; then
      for code in "${codes[@]}"; do log "$code: catalyst-api: $(cat "$DIR/api/$code-api.txt")"; done
      report_state "$vars" "$pcode"
      die "$pcode: catalyst-system/catalyst-api did not run $([ "$api_ref" = - ] && echo "its pinned image" || echo "$api_ref of the tree") within ${CORE_LIMIT}s"
    fi
    if [ $(( $(date +%s) - alast )) -ge 120 ]; then
      for code in "${codes[@]}"; do log "$code: catalyst-api: $(cat "$DIR/api/$code-api.txt")"; done
      alast=$(date +%s)
    fi
    sleep 10
  done
  for code in "${codes[@]}"; do
    log "$code: catalyst-api: $(cat "$DIR/api/$code-api.txt")"
    echo "$code: $(cat "$DIR/api/$code-api.txt")" >> "$DIR/api-image.txt"
  done

  local ip
  for code in "${codes[@]}"; do
    m=$(machine "$vars" "$code")
    ip=$(tofu_run output -state="$DIR/terraform.tfstate" -json control_plane_ips_per_region \
      | python3 -c 'import json,sys; print(json.load(sys.stdin)[sys.argv[1]])' "$code")
    docker exec "$m" cat /etc/rancher/k3s/k3s.yaml | rewrite_kubeconfig "$ip" > "$DIR/$code.kubeconfig"
    chmod 600 "$DIR/$code.kubeconfig"
    kubectl --kubeconfig "$DIR/$code.kubeconfig" --request-timeout=20s get --raw /readyz > /dev/null \
      || die "$code: this host does not reach the API server at $ip:6443"
  done

  local issuer signer jp='{.spec.template.spec.containers[0].env[?(@.name=="%s")].value}' n
  # shellcheck disable=SC2059
  issuer=$(console_issuer "$(kin "$pm" -n catalyst-system get deployment catalyst-api -o jsonpath="$(printf "$jp" CATALYST_PIN_ISSUER)" 2> /dev/null || true)" "$(tfvar "$vars" sovereign_fqdn)")
  # shellcheck disable=SC2059
  signer=$(kin "$pm" -n catalyst-system get deployment catalyst-api -o jsonpath="$(printf "$jp" CATALYST_HANDOVER_SIGNER_PATH)" 2> /dev/null || true)
  signer="${signer:-$SIGNER_DEFAULT}"
  rm -f "$DIR/session"
  for n in 1 2 3 4 5 6; do
    # The signer goes through the pipe only; it is never written to a file here.
    ( umask 077; kin "$pm" -n catalyst-system exec deploy/catalyst-api -- cat "$signer" \
        | "$BIN" mint-session --key - --issuer "$issuer" --email "$(tfvar "$vars" org_email)" > "$DIR/session.new" ) 2> "$DIR/mint.log" \
      && [ -s "$DIR/session.new" ] && { mv "$DIR/session.new" "$DIR/session"; break; }
    rm -f "$DIR/session.new"
    [ "$n" = 6 ] && { cat "$DIR/mint.log"; die "$pcode: the owner session could not be minted with the console's signer"; }
    sleep 10
  done
  chmod 600 "$DIR/session"
  log "$pcode: owner session minted, issuer $issuer"

  local url="http://127.0.0.1:$CONSOLE_PORT" t
  forward_start "$DIR/$pcode.kubeconfig"
  t=$(date +%s)
  until curl -fsS -o /dev/null --max-time 10 "$url/readyz" 2> /dev/null; do
    [ $(( $(date +%s) - t )) -lt 120 ] || { cat "$DIR/console-forward.log"; die "the console does not answer $url/readyz"; }
    sleep 5
    forward_start "$DIR/$pcode.kubeconfig"
  done
  write_env "$DIR/env" "$url" "$dep" "$DIR/session" "${codes[@]}"
  log "up: done; console at $url; kubeconfigs, session and env under $DIR"
}

cmd_discovery() {
  [ -f "$DIR/env" ] || die "no $DIR/env: run up first"
  # shellcheck disable=SC1091
  . "$DIR/env"
  local a="${REGION_A:-}" b="${REGION_B:-}" t
  [ -n "$b" ] || die "discovery needs two regions: run up --regions 2"
  [ -x "$BIN" ] || die "no $BIN: run up first"
  t=$(date +%s)
  while :; do
    forward_start "$DIR/$a.kubeconfig"
    CATALYST_SESSION="$(cat "$SESSION_TOKEN_FILE")" "$BIN" run --env local-pack --run-in local --journeys '' \
      --manifest '' --console "$CONSOLE_URL" \
      --deployment "$DEPLOYMENT_ID" --kubeconfig-a "$DIR/$a.kubeconfig" --kubeconfig-b "$DIR/$b.kubeconfig" \
      > "$DIR/discovery.txt" 2>&1 || true
    if discovery_judge < "$DIR/discovery.txt" > "$DIR/discovery-verdict.txt"; then break; fi
    if [ $(( $(date +%s) - t )) -ge "$DISCOVERY_LIMIT" ]; then
      cat "$DIR/discovery.txt" "$DIR/discovery-verdict.txt"
      die "the suite's discovery steps D0.1, D0.2 and D0.10 did not pass within ${DISCOVERY_LIMIT}s"
    fi
    log "discovery: $(tr '\n' ';' < "$DIR/discovery-verdict.txt") trying again"
    sleep 30
  done
  cat "$DIR/discovery.txt"
  log "discovery: D0.1, D0.2 and D0.10 of the suite pass on the pack"
}

cmd_claim() {
  [ -f "$DIR/env" ] || die "no $DIR/env: run up first"
  local code kc ok=yes t
  # shellcheck disable=SC1091
  . "$DIR/env"
  for code in "$REGION_A" "$REGION_B"; do
    [ -n "$code" ] || continue
    kc="$DIR/$code.kubeconfig"
    kubectl --kubeconfig "$kc" apply -f - > /dev/null <<'YAML'
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: local-pack-claim
  namespace: default
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: local-pack-claim
  namespace: default
spec:
  restartPolicy: Never
  containers:
    - name: claim
      image: busybox:1.36
      command: [sh, -c, "echo bound > /data/claim && cat /data/claim"]
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: local-pack-claim
YAML
    t=$(date +%s)
    until kubectl --kubeconfig "$kc" get storageclass,pvc -n default -o json | claim_judge > "$DIR/claim-$code.txt"; do
      if [ $(( $(date +%s) - t )) -ge "$CLAIM_LIMIT" ]; then ok=no; break; fi
      sleep 5
    done
    log "$code: $(cat "$DIR/claim-$code.txt")"
    kubectl --kubeconfig "$kc" -n default delete pod/local-pack-claim pvc/local-pack-claim --wait=false > /dev/null || true
  done
  [ "$ok" = yes ] || die "a claim did not bind on the default storage class within ${CLAIM_LIMIT}s"
  log "claim: bound in every region"
}

# restart: the Go tool cmd/pack-restart does the whole restart; up's port forward makes way for its own.
cmd_restart() {
  # shellcheck disable=SC1091
  [ ! -f "$DIR/env" ] || . "$DIR/env"
  ( mkdir -p "$DIR/bin" && cd "$SUITE" && go build -o "$DIR/bin/pack-restart" ./cmd/pack-restart ) || die "pack-restart does not build"
  forward_stop
  "$DIR/bin/pack-restart" restart --dir "$DIR" --gates "${1:-}" --region-a "${REGION_A:-}" \
    --region-b "${REGION_B:-}" --suite "$BIN" --session-file "${SESSION_TOKEN_FILE:-}" \
    --console "${CONSOLE_URL:-}" --deployment "${DEPLOYMENT_ID:-}"
}

# kyverno_evidence <machine> <dir>: what the engine of the image-signature policy cosign-verified
# (Audit on the pack until release-key-resign.yaml has run, kit/policy-values.yaml) says of a
# refusal or a failed check, written under <dir>: kyverno-admission.log (every
# container of Kyverno's admission controller, the last 400 lines of each), kyverno-events.txt
# (every event) and kyverno-cosign-events.txt (those naming the policy), kyverno-cosign-policy.yaml
# (the policy and its status), kyverno-cosign-reports.txt (its policy-report results, of the
# wgpolicyk8s.io and openreports.io reports) and kyverno-pull-secret.txt (of the pull Secret the
# policy names in the namespace kyverno: type, creation, reflection source and registry hosts,
# never a credential). A read that finds nothing says so; the errors of the reads go to
# kyverno-errors.txt. It never fails.
kyverno_evidence() {
  local m=$1 d=$2 r
  : > "$d/kyverno-errors.txt"
  kin "$m" -n kyverno logs -l app.kubernetes.io/component=admission-controller --all-containers --prefix --tail=400 --max-log-requests=20 > "$d/kyverno-admission.log" 2>&1 || true
  kin "$m" get events -A --sort-by=.lastTimestamp -o wide > "$d/kyverno-events.txt" 2>&1 || true
  grep -F cosign-verified "$d/kyverno-events.txt" > "$d/kyverno-cosign-events.txt" 2> /dev/null \
    || echo "no event names cosign-verified (every event in kyverno-events.txt)" > "$d/kyverno-cosign-events.txt"
  kin "$m" get imagevalidatingpolicies.policies.kyverno.io cosign-verified -o yaml > "$d/kyverno-cosign-policy.yaml" 2>&1 || true
  : > "$d/kyverno-cosign-reports.txt"
  for r in policyreports.wgpolicyk8s.io clusterpolicyreports.wgpolicyk8s.io reports.openreports.io clusterreports.openreports.io; do
    kin "$m" get "$r" -A -o json 2>> "$d/kyverno-errors.txt" \
      | jq -c --arg r "$r" '.items[]? | . as $i | (.results // [])[] | select((.policy // "") | contains("cosign-verified"))
          | {kind: $r, report: (($i.metadata.namespace // "") + "/" + $i.metadata.name), scope: $i.scope, result, rule, message, timestamp}' \
      >> "$d/kyverno-cosign-reports.txt" 2>> "$d/kyverno-errors.txt" || true
  done
  [ -s "$d/kyverno-cosign-reports.txt" ] \
    || echo "no report result names cosign-verified (the errors of the reads in kyverno-errors.txt)" > "$d/kyverno-cosign-reports.txt"
  kin "$m" -n kyverno get secret ghcr-pull -o json 2>> "$d/kyverno-errors.txt" \
    | jq -c '{type, created: .metadata.creationTimestamp, reflects: .metadata.annotations["reflector.v1.k8s.emberstack.com/reflects"],
        hosts: [(.data[".dockerconfigjson"] // "") | @base64d | fromjson? | .auths // {} | keys[]]}' \
    > "$d/kyverno-pull-secret.txt" 2>> "$d/kyverno-errors.txt" || true
  [ -s "$d/kyverno-pull-secret.txt" ] \
    || echo "the Secret kyverno/ghcr-pull could not be read (the error in kyverno-errors.txt)" > "$d/kyverno-pull-secret.txt"
}

cmd_collect() {
  local vars="$DIR/pack.tfvars.json" code m d f
  [ -f "$vars" ] || { log "collect: nothing was started"; return 0; }
  for code in $(region_codes "$vars"); do
    m=$(machine "$vars" "$code")
    d="$DIR/evidence/$code"
    mkdir -p "$d"
    docker exec "$m" cloud-init status --long > "$d/cloud-init-status.txt" 2>&1 || true
    docker exec "$m" cat /var/log/cloud-init-output.log > "$d/cloud-init-output.log" 2>&1 || true
    docker exec "$m" ls -la /var/lib/catalyst > "$d/markers.txt" 2>&1 || true
    docker exec "$m" journalctl -u k3s --no-pager -n 400 > "$d/k3s-journal.txt" 2>&1 || true
    kin "$m" get nodes -o wide > "$d/nodes.txt" 2>&1 || true
    kin "$m" get pods -A -o wide > "$d/pods.txt" 2>&1 || true
    { kin "$m" get pods -A -o json 2> /dev/null || true; } | restart_lines > "$d/restarts.txt" 2>&1 || true
    previous_logs "$m" < "$d/restarts.txt" > "$d/restarts-previous-logs.txt" 2>&1 || true
    kin "$m" get jobs -A -o wide > "$d/jobs.txt" 2>&1 || true
    report_state "$vars" "$code" > "$d/state.txt" 2>&1 || true
    kin "$m" get helmrelease -A > "$d/helmreleases.txt" 2>&1 || true
    kin "$m" get kustomization,gitrepository,helmrepository,helmcharts.source.toolkit.fluxcd.io -A > "$d/flux.txt" 2>&1 || true
    kin "$m" get storageclass,pvc -A > "$d/storage.txt" 2>&1 || true
    kin "$m" get events -A --field-selector type=Warning --sort-by=.lastTimestamp > "$d/warnings.txt" 2>&1 || true
    kin "$m" describe nodes > "$d/nodes-describe.txt" 2>&1 || true
    kin "$m" -n catalyst-system get pods -o wide > "$d/console-pods.txt" 2>&1 || true
    kin "$m" -n catalyst-system logs deployment/catalyst-api --tail=400 > "$d/catalyst-api.log" 2>&1 || true
    kyverno_evidence "$m" "$d" || true
    mesh_status "$m" > "$d/mesh.txt" 2>&1 || true
  done
  for f in "$DIR"/tofu-*.log "$DIR"/minter-build.log "$DIR"/mint.log "$DIR"/console-forward.log "$DIR"/discovery.txt "$DIR"/discovery-verdict.txt "$DIR"/mesh-*.txt \
           "$DIR"/api-image.txt "$DIR"/api-build.log "$DIR"/api/* \
           "$DIR"/kit-charts.txt "$DIR"/kit-plan.tsv "$DIR"/tree/* "$DIR"/restart-*; do
    if [ -f "$f" ]; then cp "$f" "$DIR/evidence/" 2> /dev/null || true; fi
  done
  log "collect: evidence under $DIR/evidence"
}

# remove_volumes <name prefix>: docker volume rm of every volume of the pack, each within
# VOLUME_LIMIT seconds, logging how long each took. Exit 1 naming the first volume not removed.
remove_volumes() {
  local p=$1 v start rc all
  all=$(docker volume ls --format '{{.Name}}') || { echo "local-pack: docker cannot list the volumes" >&2; return 1; }
  while IFS= read -r v; do
    case $v in "$p"-*) ;; *) continue ;; esac
    start=$SECONDS
    rc=0
    timeout "$VOLUME_LIMIT" docker volume rm "$v" > /dev/null < /dev/null || rc=$?
    if [ "$rc" != 0 ]; then
      echo "local-pack: volume $v is not removed (docker volume rm exit $rc; 124 is the limit of ${VOLUME_LIMIT}s)" >&2
      return 1
    fi
    log "down: volume $v removed in $((SECONDS - start))s"
  done <<< "$all"
}

# pack_left <name prefix>: "<kind> <name>" for every container, volume and network of the pack
# still on this host. Exit 1 when docker cannot list them: then nothing is known.
pack_left() {
  local p=$1 kind all name
  for kind in container volume network; do
    if [ "$kind" = container ]; then all=$(docker container ls -a --format '{{.Names}}') || return 1
    else all=$(docker "$kind" ls --format '{{.Name}}') || return 1; fi
    while IFS= read -r name; do
      case $name in "$p" | "$p"-*) echo "$kind $name" ;; esac
    done <<< "$all"
  done
}

# down, in three parts. The provider (kreuzwerker/docker 3.9.0) gives the removal of a volume a
# fixed 30 seconds (plus the SDK's 30 seconds of grace) that no setting changes, and the volume
# rancher of a machine holds every image its k3s pulled: on the CI runner on 19 November the three
# took 22 s, 47 s and more than 50 s, so the destroy failed after a suite that passed. So the
# machines are destroyed first, then docker volume rm removes each volume of the pack with the
# time it needs (VOLUME_LIMIT), then the destroy of the rest finds the volumes gone. down passes
# only when no container, volume or network of the pack is left after that.
cmd_down() {
  local vars="$DIR/pack.tfvars.json" state="$DIR/terraform.tfstate" p left start=$SECONDS
  forward_stop
  [ -f "$state" ] || { log "down: nothing was started"; return 0; }
  p=$(pack_prefix "$vars") || die "down: the module inputs $vars cannot be read"
  # The kit's registry (kit_build) holds the pack's network and its volume the prefix: first.
  if docker inspect "$p-kit" > /dev/null 2>&1; then docker rm -f "$p-kit" > /dev/null || die "down: the kit registry $p-kit is not removed"; fi
  tofu_run destroy -input=false -auto-approve -var-file="$vars" -state="$state" \
    -target=docker_container.control_plane -target=docker_container.worker > "$DIR/tofu-destroy-machines.log" 2>&1 \
    || { tail -40 "$DIR/tofu-destroy-machines.log"; die "tofu destroy of the machines failed"; }
  log "down: the machines are removed ($((SECONDS - start))s)"
  remove_volumes "$p" || die "down: a volume of the pack is not removed"
  tofu_run destroy -input=false -auto-approve -var-file="$vars" -state="$state" > "$DIR/tofu-destroy.log" 2>&1 \
    || { tail -40 "$DIR/tofu-destroy.log"; die "tofu destroy failed"; }
  left=$(pack_left "$p") || die "down: docker cannot list what is left of the pack"
  [ -z "$left" ] || { echo "$left" >&2; die "down: the lines above are left of the pack after the destroy"; }
  log "down: every machine, volume and network of the pack is removed ($((SECONDS - start))s)"
}

# --- self-test ------------------------------------------------------------------------------

self_test() {
  local t n=0 fail=0
  t=$(mktemp -d)
  # shellcheck disable=SC2064
  trap "rm -rf '$t'" EXIT
  ok() { n=$((n + 1)); echo "ok   $1"; }
  bad() { n=$((n + 1)); fail=$((fail + 1)); echo "FAIL $1"; }
  # expect <exit code> <name> <command>...: the command must exit with exactly that code.
  expect() { local want=$1 name=$2 got; shift 2; if "$@" > "$t/out" 2>&1; then got=0; else got=$?; fi
    if [ "$got" = "$want" ]; then ok "$name"; else bad "$name (exit $got, want $want)"; cat "$t/out"; fi; }
  # The runner gives every step of the job its registry file; the cases judge the pack's own one
  # and set LOCAL_PACK_REGISTRY_MIRROR themselves where they need it.
  unset LOCAL_PACK_REGISTRY_MIRROR
  unset LOCAL_PACK_UPSTREAM_DNS

  write_tfvars "$FIXTURES/two-region.tfvars.json" "$t/v2.json" 0123456789abcdef wp/X
  expect 0 "tfvars: two regions, one worker in the primary only, the pack's values" python3 -c '
import json, sys
v = json.load(open(sys.argv[1]))
assert [r["code"] for r in v["regions"]] == ["region-a", "region-b"], v["regions"]
assert [(r["role"], r["worker_count"]) for r in v["regions"]] == [("primary", 1), ("secondary", 0)], v["regions"]
assert (v["deployment_id"], v["gitops_branch"], v["default_storage_class"], v["storage_driver"]) == ("0123456789abcdef", "wp/X", "local-path", "rancher.io/local-path")
assert v["gitops_repo_url"] == "https://github.com/openova-io/openova"
assert "harbor.openova.io:" in v["registry_mirror_yaml"] and "rewrite:" in v["registry_mirror_yaml"]
assert "ghcr_pull_token" not in v' "$t/v2.json"
  expect 1 "tfvars: an empty fixture is refused" write_tfvars /dev/null "$t/bad.json" 0123456789abcdef b
  PROFILE=/dev/null expect 1 "tfvars: a profile without a storage driver is refused" write_tfvars "$FIXTURES/two-region.tfvars.json" "$t/nod.json" 0123456789abcdef b
  expect 0 "tfvars: the file is readable by its owner only" test "$(stat -c %a "$t/v2.json")" = 600
  write_tfvars "$FIXTURES/single-region.tfvars.json" "$t/v1.json" 0123456789abcdef main
  expect 0 "tfvars: one region" test "$(region_codes "$t/v1.json" | tr '\n' ' ')" = "region-a "
  expect 0 "tfvars: the one region is primary and has a worker" python3 -c '
import json, sys
assert [(r["role"], r["worker_count"]) for r in json.load(open(sys.argv[1]))["regions"]] == [("primary", 1)]' "$t/v1.json"
  expect 0 "machine: the module's naming rule" test "$(machine "$t/v2.json" region-b)" = "catalyst-sov-example-test-01234567-region-b-cp1"
  expect 0 "primary: the region whose role is primary" test "$(primary_code "$t/v2.json")" = "region-a"
  python3 -c 'import json,sys; v=json.load(open(sys.argv[1])); v["regions"][1]["role"]="primary"; json.dump(v, open(sys.argv[2], "w"))' "$t/v2.json" "$t/two-primary.json"
  expect 1 "primary: two primary regions are refused" primary_code "$t/two-primary.json"
  expect 0 "tfvar: one value of the inputs" test "$(tfvar "$t/v2.json" org_email)" = "admin@example.test"
  write_tfvars "$FIXTURES/two-region.tfvars.json" "$t/v2i.json" 0123456789abcdef wp/X catalyst-local-machine:0123456789abcdef
  expect 0 "tfvars: a machine image given is the module input machine_image, none given sets none" python3 -c '
import json, sys
assert json.load(open(sys.argv[1]))["machine_image"] == "catalyst-local-machine:0123456789abcdef"
assert "machine_image" not in json.load(open(sys.argv[2]))' "$t/v2i.json" "$t/v2.json"
  # The runner's registry file (LOCAL_PACK_REGISTRY_MIRROR) replaces MIRROR byte for byte; empty
  # (act's --env NAME without a value) or unset (v2.json above), the file is MIRROR as the source
  # writes it: the literal the Go check reads, not $MIRROR, which an assignment from the variable
  # when the script loads would make the runner's file on both sides.
  local own_mirror
  own_mirror=$(sed -n "/^MIRROR='/,/'\$/{s/^MIRROR='//;s/'\$//;p;}" "${BASH_SOURCE[0]}")
  expect 0 "tfvars: unset, the file is the source's MIRROR, byte for byte" \
    test "$(tfvar "$t/v2.json" registry_mirror_yaml)" = "${own_mirror:-the source has no line MIRROR=}"
  local rm_body=$'mirrors:\n  quay.io:\n    endpoint:\n      - http://cache.test:5002\n      - https://quay.io'
  LOCAL_PACK_REGISTRY_MIRROR="$rm_body" write_tfvars "$FIXTURES/two-region.tfvars.json" "$t/v2m.json" 0123456789abcdef wp/X
  expect 0 "tfvars: a set LOCAL_PACK_REGISTRY_MIRROR is the machines' registry file, byte for byte" \
    grep -q -F '"registry_mirror_yaml": "mirrors:\n  quay.io:\n    endpoint:\n      - http://cache.test:5002\n      - https://quay.io"' "$t/v2m.json"
  expect 1 "tfvars: ... and nothing of MIRROR is left in it" grep -q -F harbor.openova.io "$t/v2m.json"
  LOCAL_PACK_REGISTRY_MIRROR="" write_tfvars "$FIXTURES/two-region.tfvars.json" "$t/v2e.json" 0123456789abcdef wp/X
  expect 0 "tfvars: an empty LOCAL_PACK_REGISTRY_MIRROR leaves the pack's own file" cmp "$t/v2e.json" "$t/v2.json"

  # image, against a stand-in docker on PATH: image inspect answers whether $t/img/present
  # exists; each build logs a call and takes the next word of $t/img/plan: hang (never ends),
  # fail (exit 1) or ok (the image is there after it).
  mkdir -p "$t/img/bin" "$t/img/module/image" "$t/img/empty"
  printf 'FROM scratch\n' > "$t/img/module/image/Containerfile"
  printf 'b\n' > "$t/img/module/image/b.cfg"
  printf 'a\n' > "$t/img/module/image/a.service"
  cat > "$t/img/bin/docker" << 'SH'
#!/usr/bin/env bash
d="$(dirname "$0")/.."
case "$1 ${2:-}" in
  "image inspect") [ -f "$d/present" ] ;;
  build\ *)
    echo build >> "$d/calls"
    read -r step rest < "$d/plan" || true
    printf '%s\n' "$rest" > "$d/plan"
    echo "#5 [2/4] RUN apt-get update"
    case "$step" in
      hang) exec sleep 60 ;;
      ok) : > "$d/present"; echo "#5 DONE 1.0s" ;;
      *) exit 1 ;;
    esac ;;
  *) exit 3 ;;
esac
SH
  chmod +x "$t/img/bin/docker"
  local img_tag
  img_tag=$(python3 -c '
import hashlib, os, sys
d = sys.argv[1]
s = "".join(hashlib.sha256(open(os.path.join(d, f), "rb").read()).hexdigest() for f in sorted(os.listdir(d)))
print("catalyst-local-machine:" + hashlib.sha256(s.encode()).hexdigest()[:16])' "$t/img/module/image")
  img_case() { rm -f "$t/img/present" "$t/img/calls" "$t/img/dir/machine-image"; printf '%s\n' "$1" > "$t/img/plan"; [ -z "${2:-}" ] || : > "$t/img/present"; }
  img_run() { (PATH="$t/img/bin:$PATH" DIR="$t/img/dir" MODULE="$t/img/module" IMAGE_ATTEMPT_LIMIT=2 cmd_image) 2> "$t/img/err"; }
  img_named_last_step() { [ "$(grep -c . "$t/img/calls")" = 3 ] && grep -q 'the last step it reached: #5 \[2/4\] RUN apt-get update' "$t/img/err"; }
  # img_check <builds>: the run passes, prints the name only, records it, and built that often.
  img_check() { local out; out=$(img_run) || return 1; [ "$out" = "$img_tag" ] && [ "$(cat "$t/img/dir/machine-image")" = "$img_tag" ] \
    && [ "$( (grep -c . "$t/img/calls" 2> /dev/null) || echo 0)" = "$1" ]; }
  expect 0 "image: the name follows the module's digest of the folder (local.image_digest)" test "$(image_tag "$t/img/module/image")" = "$img_tag"
  expect 1 "image: a folder without a file has no name" image_tag "$t/img/empty"
  img_case "" present
  expect 0 "image: an image of the name on this host is used and nothing is built" img_check 0
  img_case "ok"
  expect 0 "image: an image not on this host is built once" img_check 1
  img_case "hang ok"
  expect 0 "image: an attempt that hangs is stopped at the limit and the next attempt builds" img_check 2
  img_case "fail fail ok"
  expect 0 "image: the last of the attempts may build" img_check 3
  img_case "fail hang fail"
  expect 1 "image: when every attempt fails or hangs, image fails" img_run
  expect 0 "image: ... after exactly the allowed attempts, naming the last build step it reached" img_named_last_step

  # apt-mirrors.sh of the image (the mirror list of the Containerfile), against stand-ins for
  # apt-helper and apt-get on PATH: the probe of a mirror answers when the mirror is a line of
  # $t/apt/answers, and apt-get update succeeds when the mirror of the source list it wrote is a
  # line of $t/apt/updates. Each call is a line of $t/apt/calls.
  local am="$MODULE/image/apt-mirrors.sh" am_a=http://a.test/ubuntu am_b=http://b.test/ubuntu am_opts am_list
  am_opts=" Acquire::Retries=0 Acquire::http::Timeout=5 Acquire::https::Timeout=5 APT::Sandbox::User=root"
  mkdir -p "$t/apt/bin"
  cat > "$t/apt/bin/apt-helper" << 'SH'
#!/bin/sh
d="$(dirname "$0")/.."
url="" opts=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) opts="$opts $2"; shift 2 ;;
    download-file) url=$2; shift 3 ;;
    *) exit 3 ;;
  esac
done
echo "probe $url$opts" >> "$d/calls"
grep -q -x -F -e "${url%/dists/*}" "$d/answers" || { echo "E: Failed to fetch $url  Could not connect" >&2; exit 100; }
SH
  cat > "$t/apt/bin/apt-get" << 'SH'
#!/bin/sh
d="$(dirname "$0")/.."
[ "$*" = "update --error-on=any" ] || exit 3
m=$(awk 'NR == 1 {print $2}' "$APT_SOURCES_LIST")
echo "update $m" >> "$d/calls"
grep -q -x -F -e "$m" "$d/updates"
SH
  chmod +x "$t/apt/bin/apt-helper" "$t/apt/bin/apt-get"
  # am_case "<mirrors that answer the probe>" "<mirrors whose update succeeds>": words.
  am_case() { rm -f "$t/apt/calls" "$t/apt/sources.list"; printf '%s\n' "$1" | tr ' ' '\n' > "$t/apt/answers"
    printf '%s\n' "$2" | tr ' ' '\n' > "$t/apt/updates"; }
  am_run() { PATH="$t/apt/bin:$PATH" APT_SOURCES_LIST="$t/apt/sources.list" APT_CODENAME=jammy sh "$am" "$@" > "$t/apt/out" 2> "$t/apt/err"; }
  # am_used <mirror> <call>...: these calls were made, in order, and the source list names the
  # mirror for the four pockets.
  am_used() { local m=$1; shift; [ "$(cat "$t/apt/calls")" = "$(printf '%s\n' "$@")" ] \
    && [ "$(cat "$t/apt/sources.list")" = "$(printf 'deb %s %s main restricted universe multiverse\n' "$m" jammy "$m" jammy-updates \
      "$m" jammy-backports "$m" jammy-security)" ]; }
  am_second() { am_run "$am_a" "$am_b" && am_used "$am_b" "probe $am_a/dists/jammy-security/InRelease$am_opts" \
    "probe $am_b/dists/jammy-security/InRelease$am_opts" "update $am_b"; }
  am_case "$am_b" "$am_b"
  expect 0 "apt-mirrors: the first mirror does not answer the probe (5s, no retry), the second does: the build goes on with the second" am_second
  am_update() { am_run "$am_a" "$am_b" && am_used "$am_b" "probe $am_a/dists/jammy-security/InRelease$am_opts" "update $am_a" \
    "probe $am_b/dists/jammy-security/InRelease$am_opts" "update $am_b"; }
  am_case "$am_a $am_b" "$am_b"
  expect 0 "apt-mirrors: a mirror that answers the probe and fails apt-get update --error-on=any is left for the next" am_update
  am_case "" ""
  expect 1 "apt-mirrors: no mirror answers: the build fails" am_run "$am_a" "$am_b"
  # am_last <line>: the last line on standard error of the run is that line.
  am_last() { [ "$(tail -n 1 "$t/apt/err")" = "$1" ]; }
  am_named() { am_last "apt-mirrors: no mirror answered; tried in order: $am_a (no answer to the probe), $am_b (no answer to the probe)" \
    && [ "$(grep -c '^update' "$t/apt/calls")" = 0 ]; }
  expect 0 "apt-mirrors: ... naming every mirror it tried, and runs no apt-get update" am_named
  am_case "$am_a" ""
  am_failed() { ! am_run "$am_a" && am_last "apt-mirrors: no mirror answered; tried in order: $am_a (apt-get update failed)"; }
  expect 0 "apt-mirrors: ... or naming the update that failed" am_failed
  am_none() { local rc=0; am_run || rc=$?; [ "$rc" = 2 ] && am_last "apt-mirrors: no mirror given (the build argument APT_MIRRORS is empty)"; }
  expect 0 "apt-mirrors: no mirror given is refused (exit 2)" am_none
  # The real Containerfile: its build argument APT_MIRRORS holds more than one mirror, its first
  # command that runs apt is apt-mirrors.sh with that list, nothing else runs apt-get update, and
  # with no mirror answering the build names each mirror of the list in its order.
  am_list=$(sed -n 's/^ARG APT_MIRRORS="\(.*\)"$/\1/p' "$MODULE/image/Containerfile")
  am_real() { local first want="" m
    first=$(sed -n -E '/^ *(RUN|&&) .*(apt-get|apt-mirrors\.sh)/{p;q}' "$MODULE/image/Containerfile")
    # shellcheck disable=SC2016,SC1003
    [ "$first" = ' && sh /usr/local/sbin/apt-mirrors.sh $APT_MIRRORS \' ] || return 1
    [ "$(grep -c -E '^[^#]*apt-get update' "$MODULE/image/Containerfile")" = 0 ] || return 1
    [ "$(printf '%s\n' "$am_list" | wc -w)" -ge 2 ] || return 1
    for m in $am_list; do want+="${want:+, }$m (no answer to the probe)"; done
    am_case "" ""
    # shellcheck disable=SC2086
    ! am_run $am_list && am_last "apt-mirrors: no mirror answered; tried in order: $want"; }
  expect 0 "apt-mirrors: the Containerfile gives apt-mirrors.sh its list of mirrors (more than one) before any other apt command" am_real

  expect 0 "core: the primary region also needs the console" test "$(core_for region-a region-a)" = "$CORE $CONSOLE_RELEASE"
  expect 0 "core: a secondary region does not" test "$(core_for region-b region-a)" = "$CORE"

  hr() { python3 -c '
import json, sys
items = []
for a in sys.argv[1:]:
    name, state = a.split("=")
    i = {"metadata": {"name": name}, "spec": {}, "status": {"conditions": [{"type": "Ready", "status": state, "reason": "R"}]}}
    if state == "suspended":
        i["spec"]["suspend"] = True; i["status"]["conditions"][0]["status"] = "True"
    items.append(i)
print(json.dumps({"items": items}))' "$@"; }
  local all=() c
  for c in $CORE; do all+=("$c=True"); done
  expect 0 "core: every core release Ready" core_judge "$CORE" < <(hr "${all[@]}" bp-harbor=False)
  expect 1 "core: a core release absent" core_judge "$CORE" < <(hr "${all[@]:1}")
  expect 1 "core: a core release not Ready" core_judge "$CORE" < <(hr "${all[@]:1}" bp-gateway-api=False)
  expect 1 "core: a core release suspended" core_judge "$CORE" < <(hr "${all[@]:1}" bp-gateway-api=suspended)
  expect 1 "core: no release at all" core_judge "$CORE" <<< '{"items": []}'
  expect 0 "core: the console Ready in the primary region" core_judge "$(core_for region-a region-a)" < <(hr "${all[@]}" "$CONSOLE_RELEASE=True")
  expect 1 "core: the console absent in the primary region" core_judge "$(core_for region-a region-a)" < <(hr "${all[@]}")
  expect 1 "core: the console not Ready in the primary region" core_judge "$(core_for region-a region-a)" < <(hr "${all[@]}" "$CONSOLE_RELEASE=False")
  expect 1 "core: the console suspended in the primary region" core_judge "$(core_for region-a region-a)" < <(hr "${all[@]}" "$CONSOLE_RELEASE=suspended")
  expect 0 "core: the console suspended in a secondary region is not judged" core_judge "$(core_for region-b region-a)" < <(hr "${all[@]}" "$CONSOLE_RELEASE=suspended")

  fx() { python3 -c '
import json, sys
items = []
for a in sys.argv[1:]:
    kind, name, state, message = a.split("=", 3)
    i = {"kind": kind, "metadata": {"namespace": "flux-system", "name": name}, "spec": {},
         "status": {"conditions": [{"type": "Ready", "status": state, "reason": "R", "message": message}]}}
    if state == "suspended":
        i["spec"]["suspend"] = True
    if state == "none":
        i["status"] = {}
    items.append(i)
print(json.dumps({"items": items}))' "$@"; }
  fx "HelmRelease=bp-b=False=dependency flux-system/bp-a
 is not ready" HelmRelease=bp-a=True=ok Kustomization=kit=False=health-check-failed HelmRelease=bp-c=suspended=x HelmRelease=bp-d=none=x > "$t/flux.json"
  expect 0 "state: every release and Kustomization, sorted, with the message on one line" test "$(state_lines all < "$t/flux.json")" = "$(printf '%s\n' \
    'HelmRelease flux-system/bp-a Ready=True reason=R ok' \
    'HelmRelease flux-system/bp-b Ready=False reason=R dependency flux-system/bp-a is not ready' \
    'HelmRelease flux-system/bp-c Ready=suspended reason=R x' \
    'HelmRelease flux-system/bp-d Ready=Unknown reason=- ' \
    'Kustomization flux-system/kit Ready=False reason=R health-check-failed')"
  expect 0 "state: only what is neither Ready nor suspended" test "$(state_lines failing < "$t/flux.json")" = "$(printf '%s\n' \
    'HelmRelease flux-system/bp-b Ready=False reason=R dependency flux-system/bp-a is not ready' \
    'HelmRelease flux-system/bp-d Ready=Unknown reason=- ' \
    'Kustomization flux-system/kit Ready=False reason=R health-check-failed')"
  expect 0 "state: the releases that are not Ready, without a suspended one and without a Kustomization" test "$(state_lines not-ready < "$t/flux.json")" = "bp-b False R; bp-d Unknown -"
  expect 0 "state: none not Ready is an empty line" test "$(fx HelmRelease=bp-a=True=ok | state_lines not-ready)" = ""
  expect 0 "state: a long message is cut at 300 characters" test "$(fx "HelmRelease=bp-a=False=$(printf 'm%.0s' $(seq 400))" | state_lines all | cut -d' ' -f5 | tr -d '\n' | wc -c)" = 300
  expect 0 "state: no answer from the cluster prints nothing and does not fail" test "$(state_lines all < /dev/null; state_lines failing < /dev/null; state_lines not-ready < /dev/null)" = ""

  python3 -c '
import json
def pod(name, phase, node=None, cs=(), init=(), sched=None):
    p = {"metadata": {"namespace": "ns", "name": name}, "spec": {}, "status": {"phase": phase, "containerStatuses": list(cs), "initContainerStatuses": list(init)}}
    if node:
        p["spec"]["nodeName"] = node
    if sched:
        p["status"]["conditions"] = [{"type": "PodScheduled", "status": "False", "message": sched}]
    return p
ok = {"name": "c", "ready": True, "state": {"running": {}}}
print(json.dumps({"items": [
    pod("runs", "Running", "n1", [ok]),
    pod("done", "Succeeded", "n1", [{"name": "c", "ready": False, "state": {"terminated": {"exitCode": 0, "reason": "Completed"}}}]),
    pod("pending", "Pending", None, [], [], "0/1 nodes are available: 1 Insufficient cpu."),
    pod("pull", "Pending", "n1", [{"name": "c", "ready": False, "state": {"waiting": {"reason": "ImagePullBackOff", "message": "Back-off pulling\nimage x"}}}]),
    pod("config", "Pending", "n1", [{"name": "c", "ready": False, "state": {"waiting": {"reason": "CreateContainerConfigError", "message": "secret \"s\" not found"}}}]),
    pod("crash", "Running", "n2", [{"name": "c", "ready": False, "restartCount": 4, "state": {"running": {}}}]),
    pod("failed", "Failed", "n2", [{"name": "c", "ready": False, "state": {"terminated": {"exitCode": 1, "reason": "Error"}}}]),
    pod("init", "Pending", "n2", [{"name": "c", "ready": False, "state": {"waiting": {"reason": "PodInitializing"}}}], [{"name": "i", "ready": False, "state": {"terminated": {"exitCode": 2, "reason": "Error"}}}]),
]}))' > "$t/pods.json"
  expect 0 "pods: only the pods that do not run, each with its reason" test "$(pod_lines < "$t/pods.json")" = "$(printf '%s\n' \
    'ns/config phase=Pending node=n1 c:CreateContainerConfigError secret "s" not found' \
    'ns/crash phase=Running node=n2 c:not ready, restarts 4' \
    'ns/failed phase=Failed node=n2 c:Error exit 1' \
    'ns/init phase=Pending node=n2 i:Error exit 2; c:PodInitializing' \
    'ns/pending phase=Pending node=- not scheduled: 0/1 nodes are available: 1 Insufficient cpu.' \
    'ns/pull phase=Pending node=n1 c:ImagePullBackOff Back-off pulling image x')"
  expect 0 "pods: every pod runs prints nothing" test "$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); d["items"]=d["items"][:2]; print(json.dumps(d))' "$t/pods.json" | pod_lines)" = ""
  python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); d["items"]=[dict(d["items"][2], metadata={"namespace": "ns", "name": "p%03d" % n}) for n in range(75)]; print(json.dumps(d))' "$t/pods.json" | pod_lines > "$t/cap.txt"
  expect 0 "pods: at most 60 lines and a count of the rest" test "$(wc -l < "$t/cap.txt") $(tail -1 "$t/cap.txt")" = "61 ... 15 more pods that do not run"
  expect 0 "pods: no answer from the cluster prints nothing and does not fail" test "$(pod_lines < /dev/null)" = ""

  # The pod of the mesh API server as it was after the pause of its region: kvstoremesh ran
  # again once, after it left on its own with the end of its log as the termination message.
  python3 -c '
import json
def pod(ns, name, cs=(), init=()):
    return {"metadata": {"namespace": ns, "name": name}, "spec": {}, "status": {"phase": "Running", "containerStatuses": list(cs), "initContainerStatuses": list(init)}}
def c(name, n, term=None):
    return {"name": name, "ready": True, "restartCount": n, "state": {"running": {}}, "lastState": {"terminated": term} if term else {}}
log = "time=a level=warn msg=\"Lease expired\"\ntime=b level=fatal msg=\"Leader election lost\"\n"
print(json.dumps({"items": [
    pod("kube-system", "clustermesh-apiserver-x", [c("etcd", 0), c("apiserver", 0), c("kvstoremesh", 1, {"exitCode": 255, "reason": "Error",
        "startedAt": "2026-11-19T00:10:50Z", "finishedAt": "2026-11-19T00:17:40Z", "message": log})]),
    pod("ns", "job", [c("c", 0)], [c("i", 2, {"exitCode": 1, "reason": "Error"})]),
    pod("ns", "killed", [c("c", 3)]),
    pod("ns", "oom", [c("c", 1, {"exitCode": 137, "reason": "OOMKilled", "signal": 9})]),
    pod("ns", "fine", [c("c", 0)]),
]}))' > "$t/restarts.json"
  expect 0 "restarts: every restarted container with its last termination, sorted" test "$(restart_lines < "$t/restarts.json")" = "$(printf '%s\n' \
    'kube-system/clustermesh-apiserver-x kvstoremesh restarts=1 exit=255 reason=Error signal=- started=2026-11-19T00:10:50Z finished=2026-11-19T00:17:40Z message=time=a level=warn msg="Lease expired" time=b level=fatal msg="Leader election lost"' \
    'ns/job i restarts=2 exit=1 reason=Error signal=- started=- finished=- message=-' \
    'ns/killed c restarts=3 exit=- reason=- signal=- started=- finished=- message=-' \
    'ns/oom c restarts=1 exit=137 reason=OOMKilled signal=9 started=- finished=- message=-')"
  python3 -c '
import json
print(json.dumps({"items": [{"metadata": {"namespace": "ns", "name": "p"}, "status": {"containerStatuses": [
    {"name": "c", "restartCount": 1, "lastState": {"terminated": {"exitCode": 2, "message": "x" * 400 + "\nEND"}}}]}}]}))' \
    | restart_lines | sed 's/.* message=//' > "$t/rlong.txt"
  expect 0 "restarts: a long message keeps its last 300 characters" test "$(tr -d '\n' < "$t/rlong.txt" | wc -c) $(grep -o 'x END$' "$t/rlong.txt")" = "300 x END"
  expect 0 "restarts: no container restarted prints nothing" test "$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); d["items"]=d["items"][4:]; print(json.dumps(d))' "$t/restarts.json" | restart_lines)" = ""
  python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); d["items"]=[dict(d["items"][2], metadata={"namespace": "ns", "name": "p%03d" % n}) for n in range(45)]; print(json.dumps(d))' "$t/restarts.json" | restart_lines > "$t/rcap.txt"
  expect 0 "restarts: at most 40 lines and a count of the rest" test "$(wc -l < "$t/rcap.txt") $(tail -1 "$t/rcap.txt")" = "41 ... 5 more containers that restarted"
  expect 0 "restarts: no answer from the cluster prints nothing and does not fail" test "$(restart_lines < /dev/null)" = ""
  # collect against a stand-in for docker: it answers the pod list with the pods above and each
  # kubectl logs --previous with a line naming the pod and the container, and it reads its stdin
  # whenever it is called with -i, as docker exec -i does.
  mkdir -p "$t/col/bin"
  write_tfvars "$FIXTURES/single-region.tfvars.json" "$t/col/pack.tfvars.json" 0123456789abcdef main
  cat > "$t/col/bin/docker" <<'SH'
#!/usr/bin/env bash
[ "${2:-}" = -i ] && cat > /dev/null
case " $* " in
  *" get pods -A -o json "*) cat "$FAKE_PODS" ;;
  *" --previous "*)
    p="" c=""
    while [ $# -gt 0 ]; do
      case "$1" in logs) p=$2 ;; -c) c=$2 ;; esac
      shift
    done
    echo "previous run of $p/$c: the last line" ;;
  *" -n kyverno logs -l app.kubernetes.io/component=admission-controller --all-containers --prefix --tail=400 "*)
    echo "[pod/kyverno-admission-controller-0/kyverno] image verification failed" ;;
  *" get events -A --sort-by=.lastTimestamp -o wide "*)
    printf 'kyverno 1m Warning PolicyViolation imagevalidatingpolicy/cosign-verified fail (blocked)\nns 1m Normal Pulled pod/p pulled\n' ;;
  *" get policyreports.wgpolicyk8s.io -A -o json "*)
    echo '{"items":[{"metadata":{"namespace":"ns","name":"r"},"scope":{"kind":"Pod","name":"p"},"results":[{"policy":"cosign-verified","result":"fail","message":"m"},{"policy":"other","result":"pass"}]}]}' ;;
  *" get reports.openreports.io "*) echo 'error: the server does not have a resource type "reports"' >&2; exit 1 ;;
  *" -n kyverno get secret ghcr-pull -o json "*)
    printf '{"type":"kubernetes.io/dockerconfigjson","metadata":{"creationTimestamp":"t"},"data":{".dockerconfigjson":"%s"}}\n' \
      "$(printf '{"auths":{"ghcr.io":{"auth":"c2VjcmV0"}}}' | base64 -w0)" ;;
esac
exit 0
SH
  chmod +x "$t/col/bin/docker"
  printf 'node back\n' > "$t/col/restart-node.txt"
  env LOCAL_PACK_DIR="$t/col" FAKE_PODS="$t/restarts.json" PATH="$t/col/bin:$PATH" bash "${BASH_SOURCE[0]}" collect < /dev/null > "$t/col/out" 2>&1 || true
  expect 0 "collect: restarts.txt names every restarted container with its last termination" \
    test "$(cat "$t/col/evidence/region-a/restarts.txt" 2> /dev/null)" = "$(restart_lines < "$t/restarts.json")"
  expect 0 "collect: the previous log of every restarted container, each under its own header" \
    test "$(cat "$t/col/evidence/region-a/restarts-previous-logs.txt" 2> /dev/null)" = "$(restart_lines < "$t/restarts.json" | while read -r p c r; do echo "---- $p $c $r"; echo "previous run of ${p#*/}/$c: the last line"; done)"
  expect 0 "collect: the log of every container of Kyverno's admission controller, 400 lines each" \
    test "$(cat "$t/col/evidence/region-a/kyverno-admission.log" 2> /dev/null)" = "[pod/kyverno-admission-controller-0/kyverno] image verification failed"
  expect 0 "collect: the events that name cosign-verified, and only those" \
    test "$(cat "$t/col/evidence/region-a/kyverno-cosign-events.txt" 2> /dev/null)" = "kyverno 1m Warning PolicyViolation imagevalidatingpolicy/cosign-verified fail (blocked)"
  expect 0 "collect: the report results of cosign-verified, and only those" \
    test "$(cat "$t/col/evidence/region-a/kyverno-cosign-reports.txt" 2> /dev/null)" \
    = '{"kind":"policyreports.wgpolicyk8s.io","report":"ns/r","scope":{"kind":"Pod","name":"p"},"result":"fail","rule":null,"message":"m","timestamp":null}'
  expect 0 "collect: a report kind the cluster lacks writes its error and fails nothing" \
    grep -q -F 'the server does not have a resource type "reports"' "$t/col/evidence/region-a/kyverno-errors.txt"
  expect 0 "collect: the pull Secret of cosign-verified by type and registry hosts" \
    test "$(cat "$t/col/evidence/region-a/kyverno-pull-secret.txt" 2> /dev/null)" \
    = '{"type":"kubernetes.io/dockerconfigjson","created":"t","reflects":null,"hosts":["ghcr.io"]}'
  expect 1 "collect: no credential of the pull Secret in the evidence" grep -r -q -F c2VjcmV0 "$t/col/evidence"
  expect 0 "collect: what restart wrote is in the evidence" test "$(cat "$t/col/evidence/restart-node.txt" 2> /dev/null)" = "node back"

  printf 'clusters:\n- cluster:\n    server: https://127.0.0.1:6443\n' > "$t/k3s.yaml"
  expect 0 "kubeconfig: the API server at the machine address" bash -c "$(declare -f rewrite_kubeconfig); rewrite_kubeconfig 172.30.1.10 < '$t/k3s.yaml' | grep -qx '    server: https://172.30.1.10:6443'"
  expect 1 "kubeconfig: no k3s server line" bash -c "$(declare -f rewrite_kubeconfig); rewrite_kubeconfig 172.30.1.10 <<< 'server: https://10.0.0.1:6443'"

  expect 0 "issuer: the console's variable when it is set" test "$(console_issuer https://console.other.test sov.example.test)" = "https://console.other.test"
  expect 0 "issuer: else the console of the Sovereign" test "$(console_issuer "" sov.example.test)" = "https://console.sov.example.test"

  local d01='  D0 D0.1   PASS tier=owner' d02='  D0 D0.2   PASS regionA=local-region-a-rtz-prod' d010='  D0 D0.10  PASS checked=3'
  expect 0 "discovery: D0.1, D0.2 and D0.10 pass" discovery_judge <<< "$(printf '%s\n%s\n  D0 D0.3   not requested: the run requests no journey\n%s\n' "$d01" "$d02" "$d010")"
  expect 1 "discovery: D0.2 fails" discovery_judge <<< "$(printf '%s\n  D0 D0.2   FAIL one region\n%s\n' "$d01" "$d010")"
  expect 1 "discovery: D0.1 fails and D0.2 does not run" discovery_judge <<< '  D0 D0.1   FAIL session tier="viewer"'
  expect 1 "discovery: D0.10 is not D0.1" discovery_judge <<< "$(printf '%s\n%s\n' "$d010" "$d02")"
  expect 1 "discovery: D0.10 fails" discovery_judge <<< "$(printf '%s\n%s\n  D0 D0.10  FAIL 3 agent(s) lack peer gateway identities\n' "$d01" "$d02")"
  expect 1 "discovery: D0.10 does not run" discovery_judge <<< "$(printf '%s\n%s\n' "$d01" "$d02")"
  expect 1 "discovery: no output" discovery_judge < /dev/null
  # The command discovery runs the suite as a run that requests no journey and no gate check:
  # a stand-in for the suite prints the three steps as PASS only when it is called that way.
  mkdir -p "$t/disc/bin" "$t/fake"
  printf '#!/bin/sh\nexit 0\n' > "$t/fake/kubectl"
  cat > "$t/disc/bin/sovereign-acceptance" <<'SH'
#!/usr/bin/env bash
[ "$1" = run ] && [ -n "${CATALYST_SESSION:-}" ] || exit 3
shift
declare -A f=()
while [ $# -gt 1 ]; do f[$1]=$2; shift 2; done
[ $# = 0 ] && [ "${f[--run-in]-x}" = local ] && [ "${f[--journeys]-x}" = "" ] && [ "${f[--manifest]-x}" = "" ] || exit 3
printf '  D0 D0.1   PASS tier=owner\n  D0 D0.2   PASS r\n  D0 D0.10  PASS checked=3\n'
SH
  chmod +x "$t/fake/kubectl" "$t/disc/bin/sovereign-acceptance"
  echo token > "$t/disc/session"
  write_env "$t/disc/env" http://127.0.0.1:18080 0123456789abcdef "$t/disc/session" region-a region-b
  # A stand-in that refuses the call makes discovery try again for 10 minutes; 30 seconds end it.
  expect 0 "discovery: the suite runs with no journey and no gate check" env LOCAL_PACK_DIR="$t/disc" PATH="$t/fake:$PATH" timeout 30 bash "${BASH_SOURCE[0]}" discovery

  cj() { python3 -c '
import json, sys
phase, sc, defaults = sys.argv[1], sys.argv[2], sys.argv[3].split(",") if sys.argv[3] else []
items = [{"kind": "StorageClass", "metadata": {"name": d, "annotations": {"storageclass.kubernetes.io/is-default-class": "true"}}} for d in defaults]
items.append({"kind": "StorageClass", "metadata": {"name": "other"}})
if phase != "absent":
    items.append({"kind": "PersistentVolumeClaim", "metadata": {"name": "local-pack-claim"}, "spec": {"storageClassName": sc}, "status": {"phase": phase}})
print(json.dumps({"items": items}))' "$@"; }
  expect 0 "claim: Bound on the default class" claim_judge < <(cj Bound local-path local-path)
  expect 1 "claim: Pending" claim_judge < <(cj Pending local-path local-path)
  expect 1 "claim: absent" claim_judge < <(cj absent "" local-path)
  expect 1 "claim: Bound on a class that is not the default" claim_judge < <(cj Bound other local-path)
  expect 1 "claim: no default class" claim_judge < <(cj Bound local-path "")
  expect 1 "claim: two default classes" claim_judge < <(cj Bound local-path local-path,other)

  write_env "$t/env" http://127.0.0.1:18080 0123456789abcdef /p/session region-a region-b
  expect 0 "env: the five keys" test "$(cat "$t/env")" = "$(printf 'CONSOLE_URL=http://127.0.0.1:18080\nDEPLOYMENT_ID=0123456789abcdef\nREGION_A=region-a\nREGION_B=region-b\nSESSION_TOKEN_FILE=/p/session')"

  # The network registry in the shape of infra/providers/local/main.tf (local.network_registry).
  local reg1 reg2 md
  reg2='{"regions": [{"code": "region-a", "clusterName": "sov-region-a", "meshEndpoint": {"ips": ["172.30.1.10"], "port": 12379}},
                     {"code": "region-b", "clusterName": "sov-region-b", "meshEndpoint": {"ips": ["172.30.2.10"], "port": 12379}}]}'
  reg1='{"regions": [{"code": "region-a", "clusterName": "sov-region-a"}]}'
  md=$(MESH_REGISTRY="$reg2" MESH_CA=Q0EtYQ== MESH_CRT=Q1JULWE= MESH_KEY=S0VZLWE= mesh_add region-a <<< '{"regions": []}')
  md=$(MESH_REGISTRY="$reg2" MESH_CA=Q0EtYg== MESH_CRT=Q1JULWI= MESH_KEY=S0VZLWI= mesh_add region-b <<< "$md")
  expect 0 "mesh: each region takes its name, endpoint and port from the registry" test "$md" = "$(printf '%s' '{"regions": [' \
    '{"code": "region-a", "name": "sov-region-a", "ip": "172.30.1.10", "port": 12379, "ca": "Q0EtYQ==", "crt": "Q1JULWE=", "key": "S0VZLWE="}, ' \
    '{"code": "region-b", "name": "sov-region-b", "ip": "172.30.2.10", "port": 12379, "ca": "Q0EtYg==", "crt": "Q1JULWI=", "key": "S0VZLWI="}]}')"
  expect 1 "mesh: a region the registry does not hold is refused" env MESH_REGISTRY="$reg2" MESH_CA=a MESH_CRT=b MESH_KEY=c bash -c "$(declare -f mesh_add); mesh_add region-c <<< '{\"regions\": []}'"
  expect 1 "mesh: a region without a mesh endpoint is refused" env MESH_REGISTRY="$reg1" MESH_CA=a MESH_CRT=b MESH_KEY=c bash -c "$(declare -f mesh_add); mesh_add region-a <<< '{\"regions\": []}'"
  expect 1 "mesh: an empty key is refused" env MESH_REGISTRY="$reg2" MESH_CA=a MESH_CRT=b MESH_KEY= bash -c "$(declare -f mesh_add); mesh_add region-a <<< '{\"regions\": []}'"
  expect 0 "mesh: region A holds the endpoint, the CA and the client certificate of B, and nothing of A" python3 -c '
import base64, json, sys
s = json.loads(sys.argv[1])
assert (s["kind"], s["metadata"]["namespace"], s["metadata"]["name"], s["type"]) == ("Secret", "kube-system", "cilium-clustermesh", "Opaque"), s
d = s["data"]
assert sorted(d) == ["sov-region-b", "sov-region-b-ca.crt", "sov-region-b.crt", "sov-region-b.key"], sorted(d)
assert (d["sov-region-b-ca.crt"], d["sov-region-b.crt"], d["sov-region-b.key"]) == ("Q0EtYg==", "Q1JULWI=", "S0VZLWI="), d
assert base64.b64decode(d["sov-region-b"]).decode() == ("endpoints:\n- https://sov-region-b.mesh.cilium.io:12379\n"
    "trusted-ca-file: /var/lib/cilium/clustermesh/sov-region-b-ca.crt\ncert-file:       /var/lib/cilium/clustermesh/sov-region-b.crt\n"
    "key-file:        /var/lib/cilium/clustermesh/sov-region-b.key\n"), base64.b64decode(d["sov-region-b"])' "$(mesh_secret region-a <<< "$md")"
  expect 0 "mesh: region B holds the CA and the client certificate of A" python3 -c '
import json, sys
d = json.loads(sys.argv[1])["data"]
assert sorted(d) == ["sov-region-a", "sov-region-a-ca.crt", "sov-region-a.crt", "sov-region-a.key"] and d["sov-region-a.key"] == "S0VZLWE=", d' "$(mesh_secret region-b <<< "$md")"
  expect 1 "mesh: a region without a peer has no Secret" bash -c "$(declare -f mesh_secret); mesh_secret region-a <<< '$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); d["regions"]=d["regions"][:1]; print(json.dumps(d))' "$md")'"
  expect 1 "mesh: a region not in the document has no Secret" bash -c "$(declare -f mesh_secret); mesh_secret region-c <<< '$md'"
  expect 0 "mesh: the host alias of region A names B at B's endpoint" test "$(mesh_aliases region-a <<< "$md")" = '{"spec": {"template": {"spec": {"hostAliases": [{"ip": "172.30.2.10", "hostnames": ["sov-region-b.mesh.cilium.io"]}]}}}}'
  expect 1 "mesh: a region not in the document has no host alias" bash -c "$(declare -f mesh_aliases); mesh_aliases region-c <<< '$md'"
  expect 0 "mesh: the peers of region B" test "$(mesh_peers region-b <<< "$md")" = "sov-region-a"
  expect 0 "mesh: every agent reports every peer ready" mesh_judge sov-region-b <<< "$(printf 'cilium-1 sov-region-b=true;\ncilium-2 sov-region-b=true;\n')"
  expect 1 "mesh: one agent reports the peer not ready" mesh_judge sov-region-b <<< "$(printf 'cilium-1 sov-region-b=true;\ncilium-2 sov-region-b=false;\n')"
  expect 1 "mesh: an agent that knows no peer" mesh_judge sov-region-b <<< "$(printf 'cilium-1 sov-region-b=true;\ncilium-2\n')"
  expect 1 "mesh: an agent that knows another peer only" mesh_judge sov-region-b <<< 'cilium-1 sov-region-c=true;'
  expect 1 "mesh: no agent" mesh_judge sov-region-b < /dev/null
  expect 1 "mesh: no peer named" mesh_judge <<< 'cilium-1 sov-region-b=true;'
  # On main 2e6765b77b the reduced kit had no slot 12a: sovereign-tls never built, the pack's mesh
  # layer never reached bp-cilium, and up waited 600s for Secrets no mesh API server wrote.
  expect 0 "mesh, the real kit: each ConfigMap that sovereign-tls, the carrier of the pack's mesh layer, needs comes from a slot the kit holds or from the boot template" mesh_layer_inputs "$ROOT"
  cp "$t/out" "$t/mli"
  expect 0 "mesh, the real kit: sovereign-tls-vars comes from slot 12a, which the kit holds" grep -q -x -F 'sovereign-tls-vars kit 12a-bp-sovereign-tls-vars.yaml' "$t/mli"
  expect 0 "mesh, the real kit: sovereign-variables comes from the boot template, which writes it" grep -q -x -F 'sovereign-variables boot infra/providers/_shared/cloudinit-control-plane.tftpl' "$t/mli"
  # The real tree with the reduced kit of main 2e6765b77b (no line of slot 12a).
  local rk="$t/rk" rd
  mkdir -p "$rk/clusters/_template/providers/local/kit"
  for rd in platform infra clusters/_template/root clusters/_template/bootstrap-kit; do ln -s "$ROOT/$rd" "$rk/$rd"; done
  grep -v -x -F '  - ../../../bootstrap-kit/12a-bp-sovereign-tls-vars.yaml' "$ROOT/clusters/_template/providers/local/kit/kustomization.yaml" > "$rk/clusters/_template/providers/local/kit/kustomization.yaml"
  expect 1 "mesh, the real tree with the kit of main 2e6765b77b (no slot 12a) is refused" mesh_layer_inputs "$rk"
  cp "$t/out" "$t/mli"; expect 0 "mesh, ... naming sovereign-tls-vars and slot 12a" grep -q -x -F 'sovereign-tls-vars missing 12a-bp-sovereign-tls-vars.yaml' "$t/mli"
  tls_configmaps "$ROOT/clusters/_template/root/base-primary/sovereign-tls.yaml" > "$t/cms" || true
  expect 0 "mesh, the real kit: the ConfigMaps sovereign-tls needs include sovereign-tls-vars" grep -q -x sovereign-tls-vars "$t/cms"
  expect 2 "mesh_layer_inputs: a tree that cannot be read is an error, not a pass" mesh_layer_inputs "$t/no-tree"
  local mt="$t/mt" k=clusters/_template
  mkdir -p "$mt/$k/root/base-primary" "$mt/$k/bootstrap-kit" "$mt/$k/providers/local/kit" "$mt/platform/a/chart/templates" "$mt/platform/o/chart/templates" "$mt/infra/providers/_shared" "$mt/infra/providers/local"
  printf '    substituteFrom:\n      - name: a-vars\n        kind: ConfigMap\n        optional: false\n      # comment\n      - kind: ConfigMap\n        name: o-vars\n        optional: true\n      - kind: "ConfigMap"\n        name: boot-vars\n      - kind: Secret\n        name: a-vars\n  wait: false\n' > "$mt/$k/root/base-primary/sovereign-tls.yaml"
  expect 0 "tls_configmaps: each ConfigMap without optional: true, whatever the order of an entry's keys" test "$(tls_configmaps "$mt/$k/root/base-primary/sovereign-tls.yaml" | tr '\n' ' ')" = "a-vars boot-vars "
  printf '    substituteFrom:\n    - kind: ConfigMap\n      name: c-vars\n    substitute:\n      name: x\n' > "$t/tls-indentless.yaml"
  expect 0 "tls_configmaps: a list written at the indentation of its key is read" test "$(tls_configmaps "$t/tls-indentless.yaml")" = c-vars
  printf '    substituteFrom:\n      - kind: Secret\n        name: s-vars\n' > "$t/tls-none.yaml"
  expect 2 "tls_configmaps: no ConfigMap under substituteFrom is an error" tls_configmaps "$t/tls-none.yaml"
  printf '    substituteFrom:\n      - kind: ConfigMap\n        name: c-vars\n      - {kind: ConfigMap, name: d-vars}\n' > "$t/tls-flow.yaml"
  expect 2 "tls_configmaps: an entry it cannot read is an error" tls_configmaps "$t/tls-flow.yaml"
  expect 2 "tls_configmaps: a file that cannot be read is an error" tls_configmaps "$t/no-such.yaml"
  mkdir -p "$t/mt0/$k/root/base-primary" "$t/mt0/$k/providers/local/kit"
  cp "$mt/$k/root/base-primary/sovereign-tls.yaml" "$t/mt0/$k/root/base-primary/"
  printf 'resources: []\n' > "$t/mt0/$k/providers/local/kit/kustomization.yaml"
  expect 2 "mesh_layer_inputs: a tree without chart templates is an error, not a pass" mesh_layer_inputs "$t/mt0"
  printf 'name: bp-a\n' > "$mt/platform/a/chart/Chart.yaml"; printf 'kind: ConfigMap\nmetadata:\n  name: a-vars\n' > "$mt/platform/a/chart/templates/cm.yaml"
  printf 'name: bp-o\n' > "$mt/platform/o/chart/Chart.yaml"; printf 'kind: ConfigMap\nmetadata:\n  name: o-vars\n' > "$mt/platform/o/chart/templates/cm.yaml"
  printf '      chart: bp-a\n' > "$mt/$k/bootstrap-kit/12a-a.yaml"; printf '      chart: bp-o\n' > "$mt/$k/bootstrap-kit/50-o.yaml"
  printf 'resources:\n  - ../../../bootstrap-kit/01-x.yaml\n' > "$mt/$k/providers/local/kit/kustomization.yaml"
  # The boot template of the fixture writes boot-vars, as the real one writes sovereign-variables;
  # its module names it the way infra/providers/local/main.tf does (a literal ${path.module}).
  # shellcheck disable=SC2016
  printf 'locals {\n  r = templatefile("${path.module}/../_shared/cloudinit-control-plane.tftpl", {})\n}\n' > "$mt/infra/providers/local/main.tf"
  printf 'write_files:\n  - content: |\n      apiVersion: v1\n      kind: ConfigMap\n      metadata:\n        name: boot-vars\n      data:\n%%{ if x ~}\n        A: b\n%%{ endif ~}\nruncmd:\n  - true\n' > "$mt/infra/providers/_shared/cloudinit-control-plane.tftpl"
  expect 1 "mesh_layer_inputs: a kit without the release of a ConfigMap that sovereign-tls needs is refused" mesh_layer_inputs "$mt"
  expect 0 "mesh_layer_inputs: it names that ConfigMap and its slot, and no optional one" test "$(mesh_layer_inputs "$mt")" = $'a-vars missing 12a-a.yaml\nboot-vars boot infra/providers/_shared/cloudinit-control-plane.tftpl'
  printf '  - ../../../bootstrap-kit/12a-a.yaml\n' >> "$mt/$k/providers/local/kit/kustomization.yaml"
  expect 0 "mesh_layer_inputs: the kit holds it" mesh_layer_inputs "$mt"
  cp "$t/out" "$t/mli"; expect 0 "mesh_layer_inputs: ... and says so, with the slot" grep -q -x -F 'a-vars kit 12a-a.yaml' "$t/mli"
  printf '      chart: bp-a\n' > "$mt/$k/bootstrap-kit/60-a.yaml"
  expect 0 "mesh_layer_inputs: of two slots that install the chart, the one the kit holds is enough" mesh_layer_inputs "$mt"
  # Absent evidence fails: each way of finding nothing exits 2 and says what it did not find.
  printf 'kind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}\n' > "$mt/platform/a/chart/templates/cm.yaml"
  expect 2 "mesh_layer_inputs: no template it can find renders a ConfigMap that sovereign-tls needs: an error, not a pass" mesh_layer_inputs "$mt"
  cp "$t/out" "$t/mli"; expect 0 "mesh_layer_inputs: ... saying nothing renders it" grep -q 'nothing renders the ConfigMap a-vars' "$t/mli"
  printf '{{- /* a\nkind: ConfigMap */}}\nkind: {{ .Values.kind }}\nmetadata:\n  name: a-vars\n' > "$mt/platform/a/chart/templates/cm.yaml"
  expect 2 "mesh_layer_inputs: a template it cannot read (the kind of the document named so is no plain word): an error, not a pass" mesh_layer_inputs "$mt"
  cp "$t/out" "$t/mli"; expect 0 "mesh_layer_inputs: ... saying the kind cannot be read" grep -q 'a document named a-vars whose kind cannot be read' "$t/mli"
  printf 'apiVersion: v1\nkind: "ConfigMap"\nmetadata:\n  labels:\n    name: x\n  name: '"'"'a-vars'"'"'  # quoted\n' > "$mt/platform/a/chart/templates/cm.yaml"
  expect 0 "mesh_layer_inputs: a quoted kind and name are read" mesh_layer_inputs "$mt"
  printf 'name: bp-z\n' > "$mt/platform/a/chart/Chart.yaml"
  expect 2 "mesh_layer_inputs: no slot of the shared kit names the chart that renders it: an error, not a pass" mesh_layer_inputs "$mt"
  cp "$t/out" "$t/mli"; expect 0 "mesh_layer_inputs: ... saying no slot installs the chart" grep -q 'no slot of clusters/_template/bootstrap-kit installs the chart bp-z' "$t/mli"
  printf 'name: bp-a\n' > "$mt/platform/a/chart/Chart.yaml"
  mv "$mt/infra/providers/_shared/cloudinit-control-plane.tftpl" "$t/boot.tftpl"
  expect 2 "mesh_layer_inputs: no boot template, a ConfigMap no chart renders comes from nowhere: an error, not a pass" mesh_layer_inputs "$mt"
  cp "$t/out" "$t/mli"; expect 0 "mesh_layer_inputs: ... saying nothing renders boot-vars" grep -q 'nothing renders the ConfigMap boot-vars' "$t/mli"
  sed 's/kind: ConfigMap/kind: Secret/' "$t/boot.tftpl" > "$mt/infra/providers/_shared/cloudinit-control-plane.tftpl"
  expect 2 "mesh_layer_inputs: a boot template that writes boot-vars as a Secret only: an error, not a pass" mesh_layer_inputs "$mt"
  # The boot template may write metadata as a flow mapping; it is found in that form too, and a flow
  # form that does not write the ConfigMap boot-vars still fails. boot_flow <metadata> [<kind>]
  # writes the fixture's document with that metadata.
  boot_flow() {
    sed -e "s/kind: ConfigMap/kind: ${2:-ConfigMap}/" -e "s/metadata:\$/metadata: $1/" -e '/^        name: boot-vars$/d' \
      "$t/boot.tftpl" > "$mt/infra/providers/_shared/cloudinit-control-plane.tftpl"
  }
  boot_flow '{name: boot-vars,namespace: n}'
  expect 0 "mesh_layer_inputs: a boot template that writes boot-vars with flow metadata" mesh_layer_inputs "$mt"
  cp "$t/out" "$t/mli"; expect 0 "mesh_layer_inputs: ... and says the boot template writes it" grep -q -x -F 'boot-vars boot infra/providers/_shared/cloudinit-control-plane.tftpl' "$t/mli"
  boot_flow '{ labels: {name: x, l: [a, b]}, "name": "boot-vars" }  # quoted'
  expect 0 "mesh_layer_inputs: flow metadata with labels before a quoted name is read" mesh_layer_inputs "$mt"
  boot_flow '{name: other-vars,namespace: n}'
  expect 2 "mesh_layer_inputs: flow metadata of another name only: an error, not a pass" mesh_layer_inputs "$mt"
  cp "$t/out" "$t/mli"; expect 0 "mesh_layer_inputs: ... saying nothing renders boot-vars (flow form)" grep -q 'nothing renders the ConfigMap boot-vars' "$t/mli"
  boot_flow '{name: other-vars,labels: {name: boot-vars}}'
  expect 2 "mesh_layer_inputs: flow metadata that names boot-vars in a label only: an error, not a pass" mesh_layer_inputs "$mt"
  boot_flow '{name: boot-vars,namespace: n}' Secret
  expect 2 "mesh_layer_inputs: flow metadata of a Secret boot-vars only: an error, not a pass" mesh_layer_inputs "$mt"
  boot_flow '{name: boot-vars,'
  expect 2 "mesh_layer_inputs: flow metadata that does not close on its line is not read as a ConfigMap: an error, not a pass" mesh_layer_inputs "$mt"
  cp "$t/boot.tftpl" "$mt/infra/providers/_shared/cloudinit-control-plane.tftpl"
  printf 'locals {}\n' > "$mt/infra/providers/local/main.tf"
  expect 2 "mesh_layer_inputs: a boot template the module of the pack does not boot: an error, not a pass" mesh_layer_inputs "$mt"

  expect 2 "usage: --regions 3 is refused" bash "${BASH_SOURCE[0]}" up --regions 3 --branch b --commit "$(printf 'a%.0s' $(seq 40))"
  expect 2 "usage: a short commit is refused" bash "${BASH_SOURCE[0]}" up --regions 2 --branch b --commit abc
  expect 2 "usage: a missing branch is refused" bash "${BASH_SOURCE[0]}" up --regions 2 --commit "$(printf 'a%.0s' $(seq 40))"
  expect 2 "usage: an unknown command is refused" bash "${BASH_SOURCE[0]}" console
  expect 1 "up: no pull credential is refused" env -u GHCR_TOKEN GHCR_USER=x LOCAL_PACK_DIR="$t/pack" bash "${BASH_SOURCE[0]}" up --regions 2 --branch b --commit "$(printf 'a%.0s' $(seq 40))"

  # up_tools: a host without a tool up runs is refused in up's first seconds with one sentence
  # naming it (SOV-510: the mesh test stopped at "kit: oras is not on PATH" only after its plans
  # and its machine image). PATH holds stand-ins for every other tool (stand_tools <tool or ''>).
  local tool up_list="docker git jq yq python3 curl tofu kubectl go oras cosign"
  stand_tools() { local x; rm -rf "$t/tools" && mkdir -p "$t/tools"
    for x in $up_list; do [ "$x" = "$1" ] || { printf '#!/bin/sh\nexit 0\n' > "$t/tools/$x" && chmod +x "$t/tools/$x"; }; done; }
  # tools_refuse <tool>: up_tools exits 1 and prints one line, the sentence that names <tool>.
  tools_refuse() { stand_tools "$1"; ( PATH="$t/tools" up_tools ) > "$t/tools.out" 2>&1 && return 1
    [ "$(grep -c . "$t/tools.out")" = 1 ] \
      && [[ "$(cat "$t/tools.out")" == "local-pack: up: $1 is not on PATH: it "*" (install it as .github/workflows/conformance-local.yaml does)" ]]; }
  for tool in $up_list; do
    expect 0 "up_tools: a host without $tool is refused with one sentence naming it" tools_refuse "$tool"
  done
  tools_pass() { stand_tools ""; ( PATH="$t/tools" up_tools ); }
  expect 0 "up_tools: a host with every tool passes" tools_pass
  # The whole up: refused before it makes anything (LOCAL_PACK_DIR stays absent), on a host
  # without cosign, the pull credential set.
  stand_tools cosign
  ln -s "$(command -v dirname)" "$t/tools/dirname"
  expect 1 "up: a host without cosign is refused before up makes anything" env PATH="$t/tools" GHCR_USER=x GHCR_TOKEN=y LOCAL_PACK_DIR="$t/pack-tools" \
    "$BASH" "${BASH_SOURCE[0]}" up --regions 2 --branch b --commit "$(printf 'a%.0s' $(seq 40))"
  cp "$t/out" "$t/up-tools.out"
  expect 0 "up: ... in one line that names cosign, and LOCAL_PACK_DIR was not made" \
    test "$(grep -c . "$t/up-tools.out"):$(grep -c -F 'local-pack: up: cosign is not on PATH: ' "$t/up-tools.out"):$([ -e "$t/pack-tools" ] && echo made || echo absent)" = "1:1:absent"

  # kit_keys and kr_keys, against a stand-in cosign on PATH: generate-key-pair writes <prefix>.key
  # and .pub, logs the file its standard input is and, as cosign does, asks (reads one line) when
  # <prefix>.key is there already; with no answer it fails, with "y" it overwrites. kk runs each
  # call with the answer "y" on its standard input, so only the /dev/null of kr_keys keeps it away.
  mkdir -p "$t/kk/bin" "$t/kk/keys"
  printf 'y\n' > "$t/kk/answer"
  cat > "$t/kk/bin/cosign" << 'SH'
#!/bin/sh
[ "$1" = generate-key-pair ] && [ "$2" = --output-key-prefix ] || exit 9
readlink /proc/self/fd/0 >> "$KK_LOG"
if [ -e "$3.key" ]; then read -r answer || exit 3; [ "$answer" = y ] || exit 4; fi
echo "new $3" > "$3.key"; echo "new $3" > "$3.pub"
SH
  chmod +x "$t/kk/bin/cosign"
  kk() { PATH="$t/kk/bin:$PATH" KK_LOG="$t/kk/log" "$@" < "$t/kk/answer"; }
  echo old > "$t/kk/keys/run.key"; echo old > "$t/kk/keys/other.key"; echo old > "$t/kk/keys/stale"
  expect 0 "kit_keys: the folder an earlier up left is cleared and both pairs are made anew" kk kit_keys "$t/kk/keys" ""
  expect 0 "kit_keys: ... it prints the key of the run, and nothing of the earlier up stays" \
    test "$(cat "$t/out")|$(cat "$t/kk/keys/run.key")|$(cat "$t/kk/keys/other.key")|$(ls "$t/kk/keys" | tr '\n' ' ')" = "$t/kk/keys/run.key|new run|new other|other.key other.pub run.key run.pub "
  expect 0 "kr_keys: cosign's standard input is /dev/null, so it can never wait for an answer" test "$(sort -u "$t/kk/log")" = /dev/null
  kk_answered() { kk kr_keys "$t/kk/keys" run || return 1; }
  expect 1 "kr_keys: a key file there already fails at once, even with an answer on its own standard input" kk_answered
  expect 0 "kr_keys: ... and the key file is not overwritten" test "$(cat "$t/kk/keys/run.key")" = "new run"
  expect 1 "kit_keys: a key given inside the folder it clears is refused" kk kit_keys "$t/kk/keys" "$t/kk/keys/run.key"
  expect 0 "kit_keys: ... and the key stays" test "$(cat "$t/kk/keys/run.key")" = "new run"
  expect 0 "kit_keys: a key given elsewhere: only the pair other is made, and that key is printed" kk kit_keys "$t/kk/keys" "$t/kk/given.key"
  expect 0 "kit_keys: ... (the folder holds other.key and other.pub alone)" test "$(cat "$t/out")|$(ls "$t/kk/keys" | tr '\n' ' ')" = "$t/kk/given.key|other.key other.pub "
  expect 0 "down: nothing started is a pass" env LOCAL_PACK_DIR="$t/none" bash "${BASH_SOURCE[0]}" down

  # down, against a stand-in tofu and docker on PATH. The host is one file per kind under
  # $t/dn/host, one name per line, beside one container, volume and network of something else.
  # tofu destroy -target removes the machines of the pack; tofu destroy removes its network and,
  # like the provider with a volume that needs more than its 30 seconds, fails while a volume of
  # the pack is still there. docker volume rm hangs while $t/dn/host/hang exists; docker
  # container ls fails while $t/dn/host/nolist exists.
  local dn_p="catalyst-sov-example-test-01234567"
  mkdir -p "$t/dn/bin"
  cat > "$t/dn/bin/docker" << 'SH'
#!/usr/bin/env bash
h="$(dirname "$0")/../host"
[ ! -f "$h/nolist" ] || [ "$1 $2" != "container ls" ] || exit 1
case "$1 $2" in
  "container ls") cat "$h/container" ;;
  "volume ls") cat "$h/volume" ;;
  "network ls") cat "$h/network" ;;
  "volume rm")
    echo "volume rm $3" >> "$h/calls"
    [ ! -f "$h/hang" ] || exec sleep 60
    grep -qx -- "$3" "$h/volume" || exit 1
    grep -vx -- "$3" "$h/volume" > "$h/rest"
    mv "$h/rest" "$h/volume" ;;
  *) exit 3 ;;
esac
SH
  cat > "$t/dn/bin/tofu" << 'SH'
#!/usr/bin/env bash
h="$(dirname "$0")/../host"
p="catalyst-sov-example-test-01234567"
case " $* " in
  *" -target="*)
    echo "destroy machines" >> "$h/calls"
    grep -v "^$p-" "$h/container" > "$h/rest"
    mv "$h/rest" "$h/container" ;;
  *)
    echo "destroy" >> "$h/calls"
    if grep -q "^$p-" "$h/volume"; then echo "Error: timeout while waiting for state to become 'removed' (timeout: 30s)"; exit 1; fi
    [ -f "$h/keep-network" ] || { grep -vx "$p" "$h/network" > "$h/rest"; mv "$h/rest" "$h/network"; } ;;
esac
SH
  chmod +x "$t/dn/bin/docker" "$t/dn/bin/tofu"
  dn_case() { rm -rf "$t/dn/host" "$t/dn/dir"; mkdir -p "$t/dn/host" "$t/dn/dir"
    cp "$t/v2.json" "$t/dn/dir/pack.tfvars.json"; : > "$t/dn/dir/terraform.tfstate"; : > "$t/dn/host/calls"
    printf '%s\n' "$dn_p-region-a-cp1" "$dn_p-region-a-w1" "$dn_p-region-b-cp1" other > "$t/dn/host/container"
    printf '%s\n' "$dn_p-region-a-cp1-rancher" "$dn_p-region-a-cp1-kubelet" "$dn_p-region-b-cp1-rancher" other > "$t/dn/host/volume"
    printf '%s\n' bridge "$dn_p" > "$t/dn/host/network"
    for f in "$@"; do : > "$t/dn/host/$f"; done; }
  dn_run() { (PATH="$t/dn/bin:$PATH" DIR="$t/dn/dir" VOLUME_LIMIT=2 cmd_down) 2> "$t/dn/err"; }
  # dn_passed: down passed; the machines went first, then each volume of the pack, then the rest;
  # only what is not the pack's is left.
  dn_passed() { dn_run && [ "$(cat "$t/dn/host/calls")" = "$(printf '%s\n' "destroy machines" "volume rm $dn_p-region-a-cp1-rancher" \
      "volume rm $dn_p-region-a-cp1-kubelet" "volume rm $dn_p-region-b-cp1-rancher" destroy)" ] \
    && [ "$(cat "$t/dn/host/container" "$t/dn/host/volume" "$t/dn/host/network" | tr '\n' ' ')" = "other other bridge " ]; }
  dn_case
  expect 0 "down: a volume the provider cannot remove in its 30 s is removed by docker volume rm before the destroy, nothing of the pack is left" dn_passed
  dn_case hang
  expect 1 "down: a volume not removed within VOLUME_LIMIT fails down" dn_run
  expect 0 "down: ... naming the volume, and the destroy of the rest does not run" bash -c "grep -q 'volume $dn_p-region-a-cp1-rancher is not removed' '$t/dn/err' && ! grep -qx destroy '$t/dn/host/calls'"
  dn_case keep-network
  expect 1 "down: a network of the pack left after the destroy fails down" dn_run
  expect 0 "down: ... naming it" grep -qx "network $dn_p" "$t/dn/err"
  dn_case nolist
  expect 1 "down: when docker cannot list what is left, down fails" dn_run
  expect 0 "down: ... saying so" grep -q "docker cannot list what is left of the pack" "$t/dn/err"
  expect 1 "claim: no env file is a failure" env LOCAL_PACK_DIR="$t/none" bash "${BASH_SOURCE[0]}" claim
  expect 1 "discovery: no env file is a failure" env LOCAL_PACK_DIR="$t/none" bash "${BASH_SOURCE[0]}" discovery
  mkdir -p "$t/one"
  write_env "$t/one/env" http://127.0.0.1:18080 0123456789abcdef "$t/one/session" region-a
  expect 1 "discovery: one region is a failure" env LOCAL_PACK_DIR="$t/one" bash "${BASH_SOURCE[0]}" discovery

  # pull_secret, against a stand-in docker on PATH: the Flux objects are there; the Secret
  # flux-system/ghcr-pull is absent for the number of looks in $t/pin/host/absent, then there
  # (SEC-154: Flux renders it from the seed after first boot); a patch fails when
  # $t/pin/host/fail-secret exists. The calls and pull_secret's log go to one journal, in order.
  mkdir -p "$t/pin/bin"
  cat > "$t/pin/bin/docker" << 'SH'
#!/usr/bin/env bash
h="$(dirname "$0")/../host"
case "$*" in
  *" get kustomization bootstrap-kit") exit 0 ;;
  *" get secret ghcr-pull")
    n=$(( $(cat "$h/gets") + 1 )); echo "$n" > "$h/gets"
    if [ "$n" -gt "$(cat "$h/absent")" ]; then echo "get secret ghcr-pull: there" >> "$h/journal"; exit 0; fi
    echo "get secret ghcr-pull: absent" >> "$h/journal"; exit 1 ;;
  *" patch secret ghcr-pull "*) echo "patch secret ghcr-pull $(cat)" >> "$h/journal"; [ ! -f "$h/fail-secret" ] ;;
  *) exit 3 ;;
esac
SH
  chmod +x "$t/pin/bin/docker"
  pin_case() { rm -rf "$t/pin/host"; mkdir -p "$t/pin/host"; echo 0 > "$t/pin/host/gets"; : > "$t/pin/host/journal"
    echo "$1" > "$t/pin/host/absent"; shift; for f in "$@"; do : > "$t/pin/host/$f"; done; }
  pin_run() { (PATH="$t/pin/bin:$PATH" GHCR_USER=u GHCR_TOKEN=p PULL_SECRET_LIMIT="${1:-600}" pull_secret region-a m1) \
      >> "$t/pin/host/journal" 2> "$t/pin/err"; }
  # pin_at <text>: the number of the last journal line that holds the text, 0 for none.
  pin_at() { grep -n -F -- "$1" "$t/pin/host/journal" | tail -n 1 | cut -d: -f1 | grep . || echo 0; }
  # The Secret is absent twice: pull_secret waits, then patches it with the credential, and logs
  # once, after the patch; it patches no GitRepository (SOV-510).
  pin_late() { pin_case 2; pin_run || return 1
    local j="$t/pin/host/journal"
    [ "$(grep -c -x 'get secret ghcr-pull: absent' "$j")" = 2 ] && [ "$(grep -c -F 'patch secret ghcr-pull' "$j")" = 1 ] || return 1
    ! grep -q -i gitrepository "$j" || return 1
    [ "$(pin_at 'patch secret ghcr-pull')" -gt "$(pin_at 'get secret ghcr-pull: there')" ] || return 1
    [ "$(grep -c -F 'pull credential set' "$j")" = 1 ] && grep -q -F "region-a: pull credential set" "$j" || return 1
    [ "$(pin_at 'pull credential set')" -gt "$(pin_at 'patch secret ghcr-pull')" ] || return 1
    [ "$(sed -n 's/^patch secret ghcr-pull {"data":{".dockerconfigjson":"\([A-Za-z0-9+\/=]*\)"}}$/\1/p' "$j" | base64 -d)" \
      = '{"auths":{"ghcr.io":{"username":"u","password":"p","auth":"dTpw"}}}' ]; }
  # The Secret never appears: within PULL_SECRET_LIMIT the run stops naming the region and the
  # Secret; nothing is patched into it and nothing is logged as set.
  pin_never() { pin_case 1000000; ! pin_run 2 || return 1
    grep -q -F 'region-a: the Secret flux-system/ghcr-pull does not exist 2s after' "$t/pin/err" \
      && ! grep -q -e 'patch secret' -e 'pull credential set' "$t/pin/host/journal"; }
  # The patch fails: the run stops naming the Secret and logs no "pull credential set".
  pin_failed() { pin_case 0 fail-secret; ! pin_run || return 1
    grep -q -F 'region-a: the patch of the Secret flux-system/ghcr-pull failed' "$t/pin/err" \
      && ! grep -q 'pull credential set' "$t/pin/host/journal"; }
  expect 0 "pull_secret: the pull Secret appears late and is patched" pin_late
  expect 0 "pull_secret: the pull Secret never appears and the failure names flux-system/ghcr-pull" pin_never
  expect 0 "pull_secret: a failed patch fails and prints no pull credential set" pin_failed

  # The kit charts of a run, on a throw-away tree: rel-a and rel-c are published charts of
  # folders of the tree; rel-b's chart depends on the library lib, which depends on lib2, and its
  # source names the registry by the variables of Flux, as the kit does; rel-gone's chart has no
  # folder; rel-other is a chart of the name bp-a from another repository, rel-up an upstream
  # chart from a GitRepository.
  local kt="$t/kt" kk="$t/kt/$KIT_PATH"
  mkdir -p "$kt/platform/a/chart" "$kt/platform/b/chart" "$kt/platform/lib/chart" "$kt/platform/lib2/chart" "$kt/products/c/chart" "$kk"
  printf 'apiVersion: v2\nname: bp-a\nversion: 1.0.0\n' > "$kt/platform/a/chart/Chart.yaml"
  printf 'apiVersion: v2\nname: "bp-b"\nversion: 3.0.0\ndependencies:\n  - name: lib\n    version: 0.1.0\n    repository: "file://../../lib/chart"\n' > "$kt/platform/b/chart/Chart.yaml"
  printf 'apiVersion: v2\nname: lib\ntype: library\nversion: 0.1.0\ndependencies:\n  - name: lib2\n    version: 0.1.0\n    repository: file://../../lib2/chart\n' > "$kt/platform/lib/chart/Chart.yaml"
  printf 'apiVersion: v2\nname: lib2\ntype: library\nversion: 0.1.0\n' > "$kt/platform/lib2/chart/Chart.yaml"
  printf 'apiVersion: v2\nname: bp-c\nversion: 2.0.0\n' > "$kt/products/c/chart/Chart.yaml"
  printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - a.yaml\n  - b.yaml\n  - up.yaml\n' > "$kk/kustomization.yaml"
  kit_hr() { printf -- '---\napiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: %s\n  namespace: flux-system\nspec:\n  interval: 15m\n  chart:\n    spec:\n      chart: %s\n%b      sourceRef:\n        kind: %s\n        name: %s\n' "$@"; }
  kit_src() { printf -- '---\napiVersion: source.toolkit.fluxcd.io/v1\nkind: %s\nmetadata:\n  name: %s\n  namespace: flux-system\nspec:\n  interval: 1h\n  url: %s\n' "$@"; }
  { kit_src HelmRepository repo oci://ghcr.io/openova-io
    kit_hr rel-a bp-a '      version: 1.0.0\n' HelmRepository repo
    kit_hr rel-c bp-c '      version: 2.0.0\n' HelmRepository repo
    kit_hr rel-gone bp-gone '      version: 1.0.0\n' HelmRepository repo; } > "$kk/a.yaml"
  # shellcheck disable=SC2016 # the variables are Flux's, not the shell's
  local vurl='oci://${REGISTRY_HOST:=ghcr.io}/${REGISTRY_PATH_CHARTS:=openova-io}'
  { kit_src HelmRepository repo-v "$vurl"
    kit_hr rel-b bp-b '      version: 3.0.0\n' HelmRepository repo-v; } > "$kk/b.yaml"
  { kit_src HelmRepository other https://charts.example.test
    kit_hr rel-other bp-a '      version: 9.9.9\n' HelmRepository other
    kit_src GitRepository upstream https://github.com/example/upstream
    kit_hr rel-up ./deploy/chart '' GitRepository upstream; } > "$kk/up.yaml"
  local tab=$'\t' fl="$t/kt-changed"
  kit_rel_want() { printf '%s\n' \
    "rel-a${tab}flux-system${tab}bp-a${tab}1.0.0${tab}HelmRepository${tab}repo${tab}oci://ghcr.io/openova-io" \
    "rel-b${tab}flux-system${tab}bp-b${tab}3.0.0${tab}HelmRepository${tab}repo-v${tab}$vurl" \
    "rel-c${tab}flux-system${tab}bp-c${tab}2.0.0${tab}HelmRepository${tab}repo${tab}oci://ghcr.io/openova-io" \
    "rel-gone${tab}flux-system${tab}bp-gone${tab}1.0.0${tab}HelmRepository${tab}repo${tab}oci://ghcr.io/openova-io" \
    "rel-other${tab}flux-system${tab}bp-a${tab}9.9.9${tab}HelmRepository${tab}other${tab}https://charts.example.test" \
    "rel-up${tab}flux-system${tab}./deploy/chart${tab}-${tab}GitRepository${tab}upstream${tab}https://github.com/example/upstream"; }
  kit_rel_case() { local got; got=$(kit_releases "$kk") || return 1; [ "$(printf '%s\n' "$got" | LC_ALL=C sort)" = "$(kit_rel_want)" ]; }
  expect 0 "kit_releases: each release of the kit with its chart, version and the URL of the source it names" kit_rel_case
  # plan_of <release>: the origin, folder and changed path of the release in "$t/kt-plan".
  plan_of() { awk -F'\t' -v r="$1" '$1 == r {print $8 "|" $9 "|" $10}' "$t/kt-plan"; }
  # plan_case <want for rel-a> <want for rel-b> <changed path>...: the plan of the throw-away tree
  # for those changed paths; rel-c is published, rel-gone has no folder, the other two are other
  # sources, whatever changed.
  plan_case() { local a=$1 b=$2; shift 2; printf '%s\n' "$@" > "$fl"; kit_plan "$kt" "$fl" > "$t/kt-plan" || return 1
    [ "$(plan_of rel-a)" = "$a" ] && [ "$(plan_of rel-b)" = "$b" ] && [ "$(plan_of rel-c)" = "published|products/c/chart|-" ] \
      && [ "$(plan_of rel-gone)" = "published|-|-" ] && [ "$(plan_of rel-other)" = "source|-|-" ] && [ "$(plan_of rel-up)" = "source|-|-" ] \
      && [ "$(wc -l < "$t/kt-plan")" = 6 ]; }
  expect 0 "kit_plan: a changed file of a chart's folder takes that chart from the tree, and only it" \
    plan_case "tree|platform/a/chart|platform/a/chart/values.yaml" "published|platform/b/chart|-" docs/x.md platform/a/chart/values.yaml
  expect 0 "kit_plan: a change of a file:// dependency of a dependency takes the chart that packages it from the tree" \
    plan_case "published|platform/a/chart|-" "tree|platform/b/chart|platform/lib2/chart/templates/_h.tpl" platform/lib2/chart/templates/_h.tpl
  expect 0 "kit_plan: a path beside a chart's folder, or of a folder whose name starts like it, takes nothing from the tree" \
    plan_case "published|platform/a/chart|-" "published|platform/b/chart|-" platform/a/README.md platform/a/chart-old/values.yaml platform/lib2/Chart.yaml ""
  plan_none() { kit_plan "$kt" > "$t/kt-plan" && [ "$(plan_of rel-a)" = "published|platform/a/chart|-" ] && [ "$(plan_of rel-b)" = "published|platform/b/chart|-" ] \
      && [ "$(awk -F'\t' '$1 == "rel-b" {print $7}' "$t/kt-plan")" = "$PUBLISHED_URL" ]; }
  expect 0 "kit_plan: without a file of changed paths every chart is the published one; a source in the variables of Flux reads their defaults" plan_none
  expect 1 "kit_plan: a file of changed paths that does not exist is refused" kit_plan "$kt" "$t/no-such-file"
  mkdir -p "$t/kt2/platform/a/chart" "$t/kt2/products/a/chart"
  cp "$kt/platform/a/chart/Chart.yaml" "$t/kt2/platform/a/chart/Chart.yaml"
  cp "$kt/platform/a/chart/Chart.yaml" "$t/kt2/products/a/chart/Chart.yaml"
  expect 1 "chart_folders: two folders that hold a chart of one name are refused" chart_folders "$t/kt2"
  plan_case "tree|platform/a/chart|platform/a/chart/values.yaml" "published|platform/b/chart|-" platform/a/chart/values.yaml || true
  awk -F'\t' -v OFS='\t' '$1 == "rel-a" {$9 = "platform/a b/chart"} {print}' "$t/kt-plan" > "$t/kt-plan-bad"
  # patch_of <plan file>: tree_patch of that plan.
  patch_of() { tree_patch < "$1"; }
  expect 1 "tree_patch: a folder with a character the flow mapping does not quote is refused" patch_of "$t/kt-plan-bad"
  kit_plan "$kt" > "$t/kt-plan-none"
  expect 1 "tree_patch: a plan with no chart from the tree has no patch" patch_of "$t/kt-plan-none"

  # The real kit and tree. The change of CMP-065 (pull request 8862) was in the chart folder of
  # bp-kyverno-policies; its run installed the published chart and the defect reached main.
  printf '%s\n' platform/kyverno-policies/chart/templates/baseline/24-forbid-nodeport-service.yaml docs/ledger/plan.yaml > "$t/cmp065"
  real_tree() { kit_plan "$ROOT" "$t/cmp065" > "$t/real-plan" || return 1
    [ "$(awk -F'\t' '$8 == "tree" {print $1 "|" $3 "|" $9 "|" $10}' "$t/real-plan")" \
      = "bp-kyverno-policies|bp-kyverno-policies|platform/kyverno-policies/chart|platform/kyverno-policies/chart/templates/baseline/24-forbid-nodeport-service.yaml" ] \
      && [ "$(awk -F'\t' '$1 == "local-path" {print $8}' "$t/real-plan")" = source ] \
      && [ "$(awk -F'\t' '$8 != "tree" && $1 != "local-path" && $8 != "published"' "$t/real-plan")" = "" ]; }
  expect 0 "kit_plan, the real kit: the change of CMP-065 takes bp-kyverno-policies, and only it, from the tree" real_tree
  printf '%s\n' platform/topology-lib/chart/templates/_placement.tpl > "$t/toplib"
  real_lib() { kit_plan "$ROOT" "$t/toplib" > "$t/real-plan-lib" || return 1
    [ "$(awk -F'\t' '$8 == "tree" {print $1 "|" $9}' "$t/real-plan-lib" | tr '\n' ' ')" = "bp-postgres-shared|platform/postgres/chart bp-postgres-shared-c|platform/postgres/chart " ]; }
  expect 0 "kit_plan, the real kit: a change of the library topology-lib takes both releases of bp-postgres from the tree" real_lib
  # The kit of a run as its artifact holds it (SOV-510): kit_source of the commit of this tree with
  # the plan of CMP-065 and the catalyst-api image of the tree, rendered by kubectl kustomize, the
  # kustomize of kustomize-controller. bp-kyverno-policies takes the chart of the tree from
  # tree-charts at the version of its Chart.yaml, the console release the image's tag, and every
  # other release of the pack's kit keeps its own. With --kit the scenario's kit takes the place of
  # the pack's, unpatched. Then the release builder makes the kit artifact of that source.
  local ks="$t/ks" head
  head=$(git -C "$ROOT" rev-parse HEAD)
  real_kit() { rm -rf "$ks" && mkdir -p "$ks/dir/tree"
    awk -F'\t' '$8 == "tree"' "$t/real-plan" > "$ks/dir/tree-charts.tsv"; echo "tree-0123456789ab flux-system" > "$ks/dir/api-tag"
    DIR="$ks/dir" kit_source "$head" "$ks/src" "" 10.0.0.250:5000 || return 1
    kit_releases "$ks/src/$LOCAL_KIT" > "$ks/kit.rel" && kit_releases "$ROOT/$LOCAL_KIT" > "$ks/plain.rel" || return 1
    [ "$(grep "^bp-kyverno-policies$tab" "$ks/kit.rel")" = "bp-kyverno-policies${tab}flux-system${tab}bp-kyverno-policies${tab}$(tree_version platform/kyverno-policies/chart)${tab}HelmRepository${tab}tree-charts${tab}oci://10.0.0.250:5000/$TREE_CHARTS" ] \
      && [ "$(grep -v "^bp-kyverno-policies$tab" "$ks/kit.rel")" = "$(grep -v "^bp-kyverno-policies$tab" "$ks/plain.rel")" ] || return 1
    kubectl kustomize --load-restrictor LoadRestrictionsNone "$ks/src/$LOCAL_KIT" > "$ks/kit.out" || return 1
    [ "$(yq -N 'select(.kind == "HelmRelease" and .metadata.name == "bp-catalyst-platform") | .spec.values.images.catalystApi.tag' "$ks/kit.out" | sed '/^$/d')" = tree-0123456789ab ]; }
  expect 0 "kit_source, rendered as Flux applies it: the chart of the tree comes from tree-charts, the console release runs the image of the tree, every other release keeps its own" real_kit
  ho_kit() { rm -rf "$ks" && mkdir -p "$ks/dir/tree"
    DIR="$ks/dir" kit_source "$head" "$ks/src" tests/hermetic/handover/fixtures/kit x:5000 || return 1
    [ "$(kit_releases "$ks/src/$LOCAL_KIT")" = "$(kit_releases "$ROOT/tests/hermetic/handover/fixtures/kit")" ] && ! grep -q '^patches:' "$ks/src/$LOCAL_KIT/kustomization.yaml"; }
  expect 0 "kit_source with --kit: the pack's kit folder in the artifact holds the releases of the scenario's kit, unpatched" ho_kit
  # The release builder of the tree, as up builds it (the self-test also runs under the Go of
  # tools/guards, where setup-go sets GOTOOLCHAIN=local: auto builds with the Go its go.mod names).
  ( cd "$ROOT/core/cmd/sovereign-ops" && GOTOOLCHAIN=auto CGO_ENABLED=0 go build -o "$t/sovereign-ops" . ) > "$t/ops-build.log" 2>&1 || cat "$t/ops-build.log"
  kit_artifact() { local sc built ref digest layer
    sc=$(kr_commit "$ks/src" "kit") && built=$(kr_build "$t/sovereign-ops" "$ks/src" "$sc" 0.0.0-pack.0123456789ab "$ks/out") || return 1
    IFS=$'\t' read -r ref digest <<< "$built"
    layer=$(jq -r '.layers[0].digest' "$ks/out/oci/blobs/sha256/${digest#sha256:}") || return 1
    tar -tzf "$ks/out/oci/blobs/sha256/${layer#sha256:}" > "$ks/files" || return 1
    [ "$ref" = openova-io/release/catalyst-kit:0.0.0-pack.0123456789ab ] && grep -q -x -F "$LOCAL_KIT/kustomization.yaml" "$ks/files"; }
  expect 0 "kr_build: that source is a kit artifact of the release builder that holds the pack's kit folder at its path in the tree" kit_artifact

  # chart_judge on a HelmRelease of a chart of the tree (tree_patch gives it the source tree-charts).
  local c=0123456789abcdef0123456789abcdef01234567 cj="$t/cj"
  mkdir -p "$cj"
  # cj_hr <source> <generation> <observed> <Ready> <chart version or ""> <status> [suspend]: the HelmRelease.
  cj_hr() { printf '{"metadata":{"generation":%s},"spec":{"suspend":%s,"chart":{"spec":{"sourceRef":{"name":"%s"}}}},"status":{"observedGeneration":%s,"conditions":[{"type":"Ready","status":"%s","reason":"r"}],"history":[%s]}}\n' \
      "$2" "${7:-false}" "$1" "$3" "$4" "$([ -n "$5" ] && printf '{"chartName":"bp-x","chartVersion":"%s","status":"%s"}' "$5" "$6")" > "$cj/hr.json"; }
  # cj_case <exit code> <start of the line> <required>: chart_judge exits so and prints that.
  cj_case() { local out st=0; out=$(chart_judge "$cj/hr.json" bp-x 1.0.72 "$3") || st=$?; [ "$st" = "$1" ] && [ "${out#"$2"}" != "$out" ]; }
  cj_hr tree-charts 2 2 True 1.0.72 deployed
  expect 0 "chart_judge: the newest release is the chart of the tree, deployed, Ready at its generation: installed" cj_case 0 "installed from the tree: bp-x 1.0.72, Ready" yes
  cj_hr bp-x 2 2 True 1.0.72 deployed
  expect 0 "chart_judge: a release that takes its chart from another source waits" cj_case 1 "waiting: the HelmRelease takes its chart from bp-x" no
  cj_hr tree-charts 2 2 True 1.0.71 deployed
  expect 0 "chart_judge: a release of another version, required, waits" cj_case 1 "waiting: bp-x 1.0.72 of the tree is deployed" yes
  cj_hr tree-charts 3 2 True 1.0.72 deployed
  expect 0 "chart_judge: Ready at an older generation, required, waits" cj_case 1 "waiting: bp-x 1.0.72 of the tree is deployed" yes
  cj_hr tree-charts 2 2 False 1.0.72 failed
  expect 0 "chart_judge: a failed release, not required, is done and says so" cj_case 0 "named from the tree, not judged Ready: bp-x 1.0.72 is failed" no
  cj_hr tree-charts 2 2 False "" ""
  expect 0 "chart_judge: not installed, required, waits" cj_case 1 "waiting: bp-x 1.0.72 of the tree is not installed" yes
  cj_hr bp-x 2 2 False "" "" true
  expect 0 "chart_judge: a suspended release is not judged" cj_case 0 "suspended, not judged" yes

  # tree_states against a stand-in docker that answers the HelmRelease of bp-x from $t/ts/host;
  # the version judged is the one of the chart's folder in ROOT.
  mkdir -p "$t/ts/bin" "$t/ts/host" "$t/ts/dir/tree" "$t/ts/root/platform/x/chart"
  # shellcheck disable=SC2016
  printf '#!/usr/bin/env bash\ncase "$*" in\n  *" get helmrelease bp-x -o json") cat "$(dirname "$0")/../host/hr.json" ;;\n  *) exit 3 ;;\nesac\n' > "$t/ts/bin/docker"
  chmod +x "$t/ts/bin/docker"
  printf 'bp-x\tflux-system\tbp-x\t1.0.0\tHelmRepository\tbp-x\toci://ghcr.io/openova-io\ttree\tplatform/x/chart\tplatform/x/chart/values.yaml\n' > "$t/ts/dir/tree-charts.tsv"
  printf 'apiVersion: v2\nname: bp-x\nversion: "1.0.72"\n' > "$t/ts/root/platform/x/chart/Chart.yaml"
  ts_run() { (PATH="$t/ts/bin:$PATH" DIR="$t/ts/dir" ROOT="$t/ts/root" tree_states region-a m1 "bp-x") > "$t/ts/out"; }
  ts_cases() { cj_hr tree-charts 2 2 True 1.0.72 deployed; cp "$cj/hr.json" "$t/ts/host/hr.json"
    ts_run && [ ! -s "$t/ts/out" ] && grep -q -x 'bp-x: installed from the tree: bp-x 1.0.72, Ready' "$t/ts/dir/tree/region-a.txt" || return 1
    cj_hr tree-charts 2 2 False 1.0.72 failed; cp "$cj/hr.json" "$t/ts/host/hr.json"
    ! ts_run && grep -q '^bp-x: waiting: bp-x 1.0.72 of the tree is failed' "$t/ts/out" || return 1
    rm "$t/ts/host/hr.json"; ! ts_run && grep -q '^bp-x: waiting: the HelmRelease takes its chart from ?' "$t/ts/out"; }
  expect 0 "tree_states: an installed release of the tree is done, a failed required one waits, one that cannot be read waits" ts_cases

  # The catalyst-api image of a run. The real Containerfile names the paths it is built from.
  api_real() { [ "$(api_sources "$ROOT")" = "$(printf '%s\n' core/controllers core/services/shared infra/providers \
      platform/cluster-classes products/catalyst/bootstrap/api "$API_CONTAINERFILE" products/catalyst/bootstrap/api/go.mod products/catalyst/bootstrap/api/go.sum \
      products/catalyst/bootstrap/api/opentofu/docker-credential-catalyst-ghcr products/catalyst/bootstrap/api/opentofu/tofurc)" ]; }
  expect 0 "api_sources, the real Containerfile: itself, core/controllers, core/services/shared, the API's folder (its go.mod, its go.sum and the two files of its OpenTofu configuration), infra/providers and platform/cluster-classes" api_real
  local at="$t/api" af="$t/api/$API_CONTAINERFILE" bad
  mkdir -p "${af%/*}"
  # af_case <line>...: the Containerfile of the throw-away tree $t/api holds these lines.
  af_case() { printf '%s\n' 'FROM scratch AS build' "$@" > "$af"; }
  af_case 'COPY --from=build /out/x /usr/local/bin/x' 'copy --chown=65534:65534 ./lib/a/ b.txt /dst/' '# COPY not/this /x' '  COPY --link d /d'
  expect 0 "api_sources: each source of a COPY from the build context, after its flags, and no COPY --from another stage" \
    test "$(api_sources "$at" | tr '\n' ' ')" = "b.txt d lib/a $API_CONTAINERFILE "
  for bad in 'COPY ["a", "/b"]' 'COPY a/*.go /x/' 'COPY ../x /x' 'COPY a/../../x /x' 'COPY . /app' 'COPY /etc/x /x' \
             'ADD https://example.test/x /x' "COPY a \\" 'COPY a' 'COPY <<EOF /x'; do
    af_case 'COPY d /d' "$bad"
    expect 1 "api_sources: a line it does not read is refused: $bad" api_sources "$at"
  done
  af_case 'COPY --from=build /out/x /x' 'RUN true'
  expect 1 "api_sources: a Containerfile that copies nothing from the build context is refused" api_sources "$at"
  rm -f "$af"
  expect 1 "api_sources: no Containerfile is refused" api_sources "$at"
  # ap_case <want> <changed path>...: api_plan of the real tree for those changed paths.
  ap_case() { local want=$1; shift; printf '%s\n' "$@" > "$t/ap-changed"; [ "$(api_plan "$ROOT" "$t/ap-changed")" = "$want" ]; }
  expect 0 "api_plan: a changed file of the API's folder takes the image from the tree" \
    ap_case "tree${tab}products/catalyst/bootstrap/api/internal/handler/version.go" docs/ledger/plan.yaml products/catalyst/bootstrap/api/internal/handler/version.go
  expect 0 "api_plan: ... naming the first such path of the file (here a library the image copies)" \
    ap_case "tree${tab}core/services/shared/auth/token.go" core/services/shared/auth/token.go products/catalyst/bootstrap/api/go.mod
  expect 0 "api_plan: a changed file of infra/providers, which the image bundles, takes it from the tree" \
    ap_case "tree${tab}infra/providers/local/main.tf" infra/providers/local/main.tf
  expect 0 "api_plan: the probe path of the workflow, the Containerfile, takes it from the tree" ap_case "tree${tab}$API_CONTAINERFILE" "$API_CONTAINERFILE"
  expect 0 "api_plan: a path beside those paths, or of a folder whose name starts like one, keeps the pinned image" \
    ap_case "pinned${tab}-" products/catalyst/bootstrap/ui/src/x.ts products/catalyst/bootstrap/api-old/x.go core/controllers-old/x.go \
      infra/providers.md products/catalyst/chart/values.yaml ""
  expect 0 "api_plan: without a file of changed paths the image is the pinned one" test "$(api_plan "$ROOT")" = "pinned${tab}-"
  expect 1 "api_plan: a file of changed paths that does not exist is refused" api_plan "$ROOT" "$t/no-such-file"
  printf '%s\n' docs/ledger/plan.yaml products/catalyst/bootstrap/api/internal/handler/version.go > "$t/charts-api"
  expect 0 "charts: the last line says that the console runs the catalyst-api image of the tree, and why" \
    test "$(bash "${BASH_SOURCE[0]}" charts --changed "$t/charts-api" | tail -n 1)" \
    = "catalyst-api: TREE, the image built with $API_CONTAINERFILE from the tree of this change (changed: products/catalyst/bootstrap/api/internal/handler/version.go)"
  printf '%s\n' docs/ledger/plan.yaml > "$t/charts-docs"
  expect 0 "charts: ... and otherwise that it runs the pinned image" test "$(bash "${BASH_SOURCE[0]}" charts --changed "$t/charts-docs" | tail -n 1)" \
    = "catalyst-api: pinned, the image the chart of $CONSOLE_RELEASE names (no changed path is a path the image is built from)"

  # The image of a commit runs under the console chart of that commit and is built from the commit
  # the pack installs (api_chart, tree_commit; pull requests 9461 and 9459 of 2 December).
  # ac_tree: on the real plan, the image of the tree takes the console release, and only it, from the
  # tree, naming the path that took the image; the pinned image changes no line.
  ac_tree() { api_chart "tree${tab}x/y.go" < "$t/real-plan" > "$t/ac-plan" || return 1
    [ "$(awk -F'\t' -v r="$CONSOLE_RELEASE" '$1 == r {print $8 "|" $9 "|" $10}' "$t/ac-plan")" = "tree|products/catalyst/chart|x/y.go" ] \
      && [ "$(awk -F'\t' -v r="$CONSOLE_RELEASE" '$1 != r' "$t/ac-plan")" = "$(awk -F'\t' -v r="$CONSOLE_RELEASE" '$1 != r' "$t/real-plan")" ] \
      && [ "$(api_chart "pinned${tab}-" < "$t/real-plan")" = "$(cat "$t/real-plan")" ]; }
  expect 0 "api_chart: the image of the tree takes the console release from the tree too, naming why; the pinned image changes nothing" ac_tree
  ac_charts() { bash "${BASH_SOURCE[0]}" charts --changed "$t/charts-api" > "$t/ac-charts" || return 1
    grep -q -x -F "$(printf '%-22s %-38s %s' "$CONSOLE_RELEASE" "$CONSOLE_RELEASE" "TREE ./products/catalyst/chart at the commit under test (changed: products/catalyst/bootstrap/api/internal/handler/version.go)")" "$t/ac-charts" \
      && [ "$(grep -c ' TREE \./' "$t/ac-charts")" = 1 ] \
      && bash "${BASH_SOURCE[0]}" charts --changed "$t/charts-docs" > "$t/ac-charts-docs" \
      && grep -q "^$CONSOLE_RELEASE .* published $PUBLISHED_URL/$CONSOLE_RELEASE:" "$t/ac-charts-docs"; }
  expect 0 "charts: a change of the image's paths installs the console release from the tree, and nothing else; a change of none keeps it published" ac_charts
  expect 0 "tree_commit: the commit the tree is checked out at" tree_commit "$(git -C "$ROOT" rev-parse HEAD)"
  expect 1 "tree_commit: any other commit is refused" tree_commit "$(printf 'a%.0s' $(seq 40))"
  # to_case: on a checkout with one image pin rewritten in its work tree and one untracked file, the
  # tree of tree_object holds the rewritten pin, not the untracked file, nor an edit of a folder it
  # was not asked for; the checkout's own index stays as it was; without an edit it is the commit's tree.
  to_case() { local r="$t/to-tree" c o i
    mkdir -p "$r/platform/a/chart/charts" "$r/platform/b/chart" "$t/to-dir" && git init -q "$r" || return 1
    printf 'tag: "aaaaaaa"\n' | tee "$r/platform/a/chart/values.yaml" > "$r/platform/b/chart/values.yaml"
    git -C "$r" add -A && git -C "$r" -c user.name=t -c user.email=t@example.test -c commit.gpgsign=false commit -q -m t || return 1
    c=$(git -C "$r" rev-parse HEAD)
    o=$(DIR="$t/to-dir" ROOT="$r" tree_object "$c" platform/a/chart) && [ "$o" = "$(git -C "$r" rev-parse "$c^{tree}")" ] || return 1
    printf 'tag: "bbbbbbb"\n' | tee "$r/platform/a/chart/values.yaml" > "$r/platform/b/chart/values.yaml"
    echo x > "$r/platform/a/chart/charts/x.tgz"
    i=$(git -C "$r" status --porcelain)
    o=$(DIR="$t/to-dir" ROOT="$r" tree_object "$c" platform/a/chart) || return 1
    [ "$(git -C "$r" show "$o:platform/a/chart/values.yaml")" = 'tag: "bbbbbbb"' ] \
      && [ "$(git -C "$r" show "$o:platform/b/chart/values.yaml")" = 'tag: "aaaaaaa"' ] \
      && ! git -C "$r" cat-file -e "$o:platform/a/chart/charts/x.tgz" 2> /dev/null \
      && [ "$(git -C "$r" status --porcelain)" = "$i" ]; }
  expect 0 "tree_object: a chart of the tree is packaged with the image pins written onto the checkout, and with nothing untracked" to_case
  # ac_console: the console release with its chart from the tree passes; published or missing is
  # refused, saying where its chart comes from.
  ac_console() { [ "$(api_console < "$t/ac-plan")" = "tree ./products/catalyst/chart" ] \
      && ! api_console < "$t/real-plan" > "$t/ac-console" && grep -q "^published $PUBLISHED_URL/$CONSOLE_RELEASE:" "$t/ac-console" \
      && ! api_console < /dev/null > "$t/ac-console" && grep -q -x -F "nowhere (the kit holds no release $CONSOLE_RELEASE)" "$t/ac-console"; }
  expect 0 "api_console: the console chart of the tree passes; a published or a missing one is refused and named" ac_console
  # up below runs at a commit that is not the tree's, against a stand-in docker, sudo and tofu on
  # PATH that fail and note the call, and within a timeout: a guard that regressed stops at the
  # build of the machine image, never at a real build, modprobe or apply. The tools up checks that
  # no step before those guards runs (helm, oras, cosign) are such stand-ins too, so that up passes
  # its check of them on a host without them (the self-test job of infra-local-tofu.yaml installs
  # no helm, oras or cosign).
  mkdir -p "$t/tc/bin"
  cat > "$t/tc/bin/docker" << 'SH'
#!/usr/bin/env bash
echo "$(basename "$0") $*" >> "$(dirname "$0")/../calls"
exit 1
SH
  chmod +x "$t/tc/bin/docker"
  for tool in sudo tofu helm oras cosign; do cp "$t/tc/bin/docker" "$t/tc/bin/$tool"; done
  # tc_run <name> <file of changed paths>: exit 0 when up failed before it wrote the image plan and
  # called no stand-in; its output is in $t/tc-<name>.out, its folder $t/pack-<name>.
  tc_run() { rm -f "$t/tc/calls"
    ! timeout 300 env PATH="$t/tc/bin:$PATH" GHCR_USER=x GHCR_TOKEN=x LOCAL_PACK_DIR="$t/pack-$1" bash "${BASH_SOURCE[0]}" up \
      --regions 2 --branch b --commit "$(printf 'a%.0s' $(seq 40))" --changed "$2" > "$t/tc-$1.out" 2>&1 \
      && [ ! -e "$t/tc/calls" ] && [ ! -e "$t/pack-$1/api-image.txt" ]; }
  # tc_up: an image of the tree stops up on tree_commit, and up's own plan has the console release
  # from the tree (the api_chart of cmd_up).
  tc_up() { tc_run up "$t/charts-api" && grep -q -F "local-pack: the tree is not the commit under test" "$t/tc-up.out" \
      && [ "$(api_console < "$t/pack-up/kit-plan.tsv")" = "tree ./products/catalyst/chart" ]; }
  expect 0 "up: an image of the tree read from a tree that is not the commit under test stops up before any build; the console chart is the tree's" tc_up
  # tc_chart: a chart of the tree with the pinned image stops up on tree_commit too.
  tc_chart() { [ "$(api_plan "$ROOT" "$t/cmp065" | cut -f 1)" = pinned ] && tc_run chart "$t/cmp065" \
      && grep -q -F "local-pack: the tree is not the commit under test" "$t/tc-chart.out" \
      && [ "$(awk -F'\t' '$8 == "tree" {print $1}' "$t/pack-chart/kit-plan.tsv")" = bp-kyverno-policies ]; }
  expect 0 "up: a chart of the tree with the pinned image, read from a tree that is not the commit under test, stops up before any build" tc_chart
  # tc_console: when the console release keeps a published chart beside the image of the tree
  # (api_chart a no-op here), up stops on api_console, naming both, before tree_commit.
  tc_console() { rm -f "$t/tc/calls"
    ( export PATH="$t/tc/bin:$PATH" GHCR_USER=x GHCR_TOKEN=x; DIR="$t/pack-cs"
      api_chart() { cat; }
      cmd_up --regions 2 --branch b --commit "$(printf 'a%.0s' $(seq 40))" --changed "$t/charts-api" ) > "$t/tc-console.out" 2>&1 && return 1
    grep -q -F "local-pack: the catalyst-api image comes from the tree and the console release $CONSOLE_RELEASE takes its chart from published $PUBLISHED_URL/$CONSOLE_RELEASE:" "$t/tc-console.out" \
      && [ ! -e "$t/tc/calls" ] && [ ! -e "$t/pack-cs/api-image.txt" ]; }
  expect 0 "up: the image of the tree beside a published console chart stops up before any build, naming both" tc_console

  # tree_patch with the tag of the image of the tree (kit_source renders it: real_kit above).
  local atag=tree-0123456789ab
  tp_none() { tree_patch "$@" < /dev/null; }
  expect 1 "tree_patch: a tag up does not make is refused" tp_none tree-0123456789AB flux-system
  expect 1 "tree_patch: a namespace that is not a name is refused" tp_none "$atag" 'flux system'
  # tp_alone: with no chart from the tree, the one entry patches the HelmRelease of the console
  # release in flux-system with the tag and nothing else.
  tp_alone() { tree_patch "$atag" flux-system < "$t/kt-plan-none" > "$t/apatch1.txt" || return 1
    [ "$(grep -c '^  - patch: ' "$t/apatch1.txt")" = 1 ] || return 1
    { echo "patches:"; cat "$t/apatch1.txt"; } | yq '.patches[0].patch' > "$t/apatch1-hr.yaml"
    [ "$(yq -o tsv '[[.kind, .metadata.name, .metadata.namespace, .spec.values.images.catalystApi.tag, (.spec | keys | join(",")), (.spec.values | keys | join(","))] | join("|")]' "$t/apatch1-hr.yaml")" \
      = "HelmRelease|bp-catalyst-platform|flux-system|$atag|values|images" ]; }
  expect 0 "tree_patch: a tag alone, with no chart from the tree, is one patch: the console release's images.catalystApi.tag" tp_alone

  expect 0 "machines: per region its control-plane machine, then its workers" test "$(machines "$t/v2.json" | tr '\n' ' ')" \
    = "catalyst-sov-example-test-01234567-region-a-cp1 catalyst-sov-example-test-01234567-region-a-w1 catalyst-sov-example-test-01234567-region-b-cp1 "
  expect 1 "machines: inputs that cannot be read are refused" machines /dev/null

  # api_judge on a Deployment and its pods.
  local aref="$API_REPO:$atag" arepo="$API_REPO" pref="$API_REPO:3f899a9" adig pdig aj="$t/aj"
  adig="sha256:$(printf 'a%.0s' $(seq 64))" pdig="sha256:$(printf 'b%.0s' $(seq 64))"
  mkdir -p "$aj"
  # aj_dep <generation> <observed> <replicas> <updated> <available> <image>: the Deployment.
  aj_dep() { printf '{"metadata":{"name":"catalyst-api","generation":%s},"spec":{"replicas":%s,"template":{"spec":{"containers":[{"name":"catalyst-api","image":"%s"}]}}},"status":{"observedGeneration":%s,"replicas":%s,"updatedReplicas":%s,"availableReplicas":%s}}\n' \
      "$1" "$3" "$6" "$2" "$3" "$4" "$5" > "$aj/dep.json"; }
  # aj_pod <name> <owner> <ready> <imageID> [deleting]: one pod (a ReplicaSet's when the owner is
  # catalyst-api-<hash>, else a Job's) with a sidecar beside catalyst-api.
  aj_pod() { local del="" kind=Job
    [ -z "${5:-}" ] || del='"deletionTimestamp":"2026-11-27T10:00:00Z",'
    [ "${2#catalyst-api-}" = "$2" ] || kind=ReplicaSet
    printf '{"metadata":{"name":"%s",%s"ownerReferences":[{"kind":"%s","name":"%s"}]},"status":{"containerStatuses":[{"name":"sidecar","ready":true,"imageID":"x@sha256:c"},{"name":"catalyst-api","ready":%s,"imageID":"%s"}]}}' \
      "$1" "$del" "$kind" "$2" "$3" "$4"; }
  aj_pods() { local IFS=,; printf '{"items":[%s]}\n' "$*" > "$aj/pods.json"; }
  # aj_case <exit code> <start of the line> <ref> <digest> <required>: api_judge exits so and prints that.
  aj_case() { local out st=0; out=$(api_judge "$aj/dep.json" "$aj/pods.json" "$3" "$4" "$5") || st=$?; [ "$st" = "$1" ] && [ "${out#"$2"}" != "$out" ]; }
  aj_dep 2 2 1 1 1 "$aref"
  aj_pods "$(aj_pod catalyst-api-abc-x1 catalyst-api-abc true "$arepo@$adig")"
  expect 0 "api_judge: every pod of the Deployment runs the digest of the image of the tree: runs, naming the image, the digest and the pods" \
    aj_case 0 "runs $aref of the tree as $arepo@$adig: 1 pod(s) (catalyst-api-abc-x1), Ready" "$aref" "$adig" yes
  aj_pods "$(aj_pod catalyst-api-abc-x1 catalyst-api-abc true "$arepo@$pdig")"
  expect 0 "api_judge: a pod that runs another digest waits, naming both" \
    aj_case 1 "waiting: the pod catalyst-api-abc-x1 runs $arepo@$pdig (Ready=true), not $arepo@$adig" "$aref" "$adig" yes
  aj_pods "$(aj_pod catalyst-api-abc-x1 catalyst-api-abc false "$arepo@$adig")"
  expect 0 "api_judge: a pod that is not Ready waits" aj_case 1 "waiting: the pod catalyst-api-abc-x1 runs $arepo@$adig (Ready=false)" "$aref" "$adig" yes
  aj_pods "$(aj_pod catalyst-api-abc-x1 catalyst-api-abc true "$arepo@$adig")" "$(aj_pod catalyst-api-old-x2 catalyst-api-old true "$arepo@$pdig")"
  expect 0 "api_judge: a pod of another ReplicaSet that still runs the pinned image waits" \
    aj_case 1 "waiting: the pod catalyst-api-old-x2 runs $arepo@$pdig (Ready=true), not $arepo@$adig" "$aref" "$adig" yes
  aj_pods "$(aj_pod catalyst-api-abc-x1 catalyst-api-abc true "$arepo@$adig")" "$(aj_pod catalyst-api-old-x2 catalyst-api-old true "$arepo@$pdig" deleting)" \
    "$(aj_pod check-x3 check true "$arepo@$pdig")"
  expect 0 "api_judge: a pod being deleted and the pod of a Job are not pods of the Deployment" aj_case 0 "runs $aref of the tree" "$aref" "$adig" yes
  aj_pods
  expect 0 "api_judge: a Deployment without a pod waits" aj_case 1 "waiting: the Deployment has 0 pod(s) of 1 replica(s): none" "$aref" "$adig" yes
  aj_pods "$(aj_pod catalyst-api-abc-x1 catalyst-api-abc true "$arepo@$adig")"
  aj_dep 2 2 1 1 1 "$pref"
  expect 0 "api_judge: a Deployment that names the pinned image waits" aj_case 1 "waiting: the Deployment names $pref, not $aref" "$aref" "$adig" yes
  expect 0 "api_judge: ... in a secondary region too, when it has one" aj_case 1 "waiting: the Deployment names $pref, not $aref" "$aref" "$adig" no
  aj_dep 3 2 1 1 1 "$aref"
  expect 0 "api_judge: a generation the Deployment has not handled waits" aj_case 1 "waiting: the Deployment of $aref has handled generation 2 of 3" "$aref" "$adig" yes
  aj_dep 2 2 1 1 0 "$aref"
  expect 0 "api_judge: a replica that is not available waits" \
    aj_case 1 "waiting: the Deployment of $aref has handled generation 2 of 2; 1 updated and 0 available of 1" "$aref" "$adig" yes
  echo '{}' > "$aj/dep.json"
  expect 0 "api_judge: no Deployment in the primary region waits" aj_case 1 "waiting: no Deployment catalyst-system/catalyst-api" "$aref" "$adig" yes
  expect 0 "api_judge: no Deployment in a secondary region is said and not judged" aj_case 0 "no Deployment catalyst-system/catalyst-api in this region" "$aref" "$adig" no
  aj_dep 2 2 1 1 1 "$pref"
  aj_pods "$(aj_pod catalyst-api-def-y1 catalyst-api-def true "$arepo@$pdig")"
  expect 0 "api_judge: the pinned image is named with the imageID its pod runs" \
    aj_case 0 "runs the pinned image $pref as $arepo@$pdig: 1 pod(s) (catalyst-api-def-y1), Ready" - - yes
  aj_pods "$(aj_pod catalyst-api-def-y1 catalyst-api-def true "")"
  expect 0 "api_judge: the pinned image, a pod that reports no imageID yet waits" aj_case 1 "waiting: the pod catalyst-api-def-y1 runs no image yet (Ready=true)" - - yes

  # api_build against a stand-in docker: image inspect answers whether $t/ab/host/present exists;
  # each build logs its arguments and takes the next word of $t/ab/host/plan: ok, or it fails.
  mkdir -p "$t/ab/bin" "$t/ab/host" "$t/ab/dir"
  cat > "$t/ab/bin/docker" << 'SH'
#!/usr/bin/env bash
h="$(dirname "$0")/../host"
case "$1 ${2:-}" in
  "image inspect") [ -f "$h/present" ] ;;
  build\ *)
    shift
    echo "build $*" >> "$h/calls"
    read -r step rest < "$h/plan" || true
    printf '%s\n' "$rest" > "$h/plan"
    echo "#7 [build 9/12] RUN CGO_ENABLED=0 GOOS=linux go build"
    [ "$step" = ok ] && : > "$h/present" ;;
  *) exit 3 ;;
esac
SH
  chmod +x "$t/ab/bin/docker"
  ab_case() { rm -f "$t/ab/host/present"; : > "$t/ab/host/calls"; printf '%s\n' "$1" > "$t/ab/host/plan"; [ -z "${2:-}" ] || : > "$t/ab/host/present"; }
  ab_run() { (PATH="$t/ab/bin:$PATH" DIR="$t/ab/dir" api_build "$aref" "$c") > "$t/ab/out" 2>&1; }
  # ab_built <builds>: the run passed after that many builds, each with the Containerfile and the
  # context of catalyst-build.yaml, the short commit, a build time and the name.
  ab_built() { ab_run && [ "$(grep -c . "$t/ab/host/calls")" = "$1" ] \
    && [ "$(sed -E 's/BUILD_TIME=[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z /BUILD_TIME=T /' "$t/ab/host/calls" | sort -u)" \
      = "build --progress=plain --provenance=false --sbom=false --file $ROOT/$API_CONTAINERFILE --build-arg BUILD_SHA=${c:0:7} --build-arg BUILD_TIME=T --tag $aref $ROOT" ]; }
  ab_none() { ab_run && [ ! -s "$t/ab/host/calls" ]; }
  ab_named() { [ "$(grep -c . "$t/ab/host/calls")" = "$API_IMAGE_ATTEMPTS" ] && grep -q -F 'the last step it reached: #7 [build 9/12] RUN' "$t/ab/out"; }
  ab_case "" present
  expect 0 "api_build: an image of the name on this host is used and nothing is built" ab_none
  ab_case ok
  expect 0 "api_build: an image not on this host is built once, as catalyst-build.yaml builds it" ab_built 1
  ab_case "fail ok"
  expect 0 "api_build: a failed attempt is followed by the next" ab_built 2
  ab_case "fail fail ok"
  expect 1 "api_build: when every attempt fails, api_build fails" ab_run
  expect 0 "api_build: ... after exactly the allowed attempts, naming the last build step it reached" ab_named

  # api_load and api_load_pack against a stand-in docker: each machine is a folder of $t/al/host
  # with its digest; import keeps the archive it reads and logs the base name, images ls name==
  # answers with the digest, tag adds a reference and images ls -q lists them. A machine with the
  # file noctr does not answer ctr, noimport fails the import, notag fails the tag.
  mkdir -p "$t/al/bin" "$t/al/dir"
  cat > "$t/al/bin/docker" << 'SH'
#!/usr/bin/env bash
h="$(dirname "$0")/../host"
case "$*" in
  "save "*) echo "archive of $2" ;;
  "exec -i "*" ctr -n k8s.io images import --all-platforms --base-name "*" -")
    [ ! -f "$h/$3/noimport" ] || exit 1
    cat > "$h/$3/image"; echo "import $3 ${12}" >> "$h/calls" ;;
  "exec "*" ctr -n k8s.io images ls name=="*)
    [ ! -f "$h/$2/noctr" ] || exit 1
    echo "REF TYPE DIGEST SIZE PLATFORMS LABELS"
    if [ -f "$h/$2/image" ]; then echo "${9#name==} application/vnd.oci.image.index.v1+json $(cat "$h/$2/digest") 90.1 MiB linux/amd64 -"; fi ;;
  "exec "*" ctr -n k8s.io images tag --force "*)
    [ ! -f "$h/$2/notag" ] || exit 1
    echo "${11}" >> "$h/$2/refs"; echo "tag $2 ${10} ${11}" >> "$h/calls" ;;
  "exec "*" ctr -n k8s.io images ls -q")
    [ ! -f "$h/$2/noctr" ] || exit 1
    cat "$h/$2/refs" 2> /dev/null || true ;;
  *) exit 3 ;;
esac
SH
  chmod +x "$t/al/bin/docker"
  local al_m
  mapfile -t al_m < <(machines "$t/v2.json")
  # al_case [<machine index> <file> [<content>]]: every machine holds the digest adig; then the
  # file of the machine is written (empty without a content).
  al_case() { local m; rm -rf "$t/al/host" "$t/al/dir"; mkdir -p "$t/al/host" "$t/al/dir"; : > "$t/al/host/calls"
    for m in "${al_m[@]}"; do mkdir -p "$t/al/host/$m"; echo "$adig" > "$t/al/host/$m/digest"; done
    [ $# = 0 ] || echo "${3:-}" > "$t/al/host/${al_m[$1]}/$2"; }
  al_one() { echo "archive of $aref" > "$t/al/dir/a.tar"; (PATH="$t/al/bin:$PATH" api_load "${al_m[0]}" "$aref" "$t/al/dir/a.tar") > "$t/al/out" 2> "$t/al/err"; }
  al_one_ok() { al_case; al_one && [ "$(cat "$t/al/out")" = "$adig" ] && [ "$(cat "$t/al/host/${al_m[0]}/image")" = "archive of $aref" ] \
    && [ "$(cat "$t/al/host/calls")" = "$(printf 'import %s %s\ntag %s %s %s' "${al_m[0]}" "$arepo" "${al_m[0]}" "$aref" "$arepo@$adig")" ]; }
  expect 0 "api_load: imports the archive under the repository's base name, tags it by digest and prints the digest" al_one_ok
  al_case 0 noimport
  expect 1 "api_load: a failed import fails" al_one
  expect 0 "api_load: ... naming the machine" grep -q -F "api_load: ${al_m[0]} did not import $aref" "$t/al/err"
  al_case 0 digest
  expect 1 "api_load: a machine that holds no digest for the image fails" al_one
  al_case 0 notag
  expect 1 "api_load: a machine that cannot tag it by digest fails" al_one
  al_pack() { (PATH="$t/al/bin:$PATH" DIR="$t/al/dir" API_LOAD_LIMIT=0 api_load_pack "$t/v2.json" "$aref") > "$t/al/out" 2> "$t/al/err"; }
  al_pack_ok() { al_case; : > "$t/al/dir/api-image.txt"; al_pack || return 1
    local m want=""
    for m in "${al_m[@]}"; do
      [ "$(cat "$t/al/host/$m/image")" = "archive of $aref" ] || return 1
      want+="  $m holds it as $arepo@$adig"$'\n'
    done
    [ "$(cat "$t/al/dir/api-digest")" = "$adig" ] && [ "$(cat "$t/al/dir/api-image.txt")" = "${want%$'\n'}" ] && [ ! -e "$t/al/dir/api-image.tar" ]; }
  expect 0 "api_load_pack: every machine of both regions holds the image under one digest, each named in api-image.txt" al_pack_ok
  al_case 2 digest "$pdig"
  expect 1 "api_load_pack: a machine that holds the image under another digest stops the run" al_pack
  expect 0 "api_load_pack: ... naming it and both digests" grep -q -F "api image: ${al_m[2]} holds $aref as $pdig, another machine as $adig" "$t/al/err"
  al_case 1 noctr
  expect 1 "api_load_pack: a machine whose k3s does not answer ctr stops the run" al_pack
  expect 0 "api_load_pack: ... naming it" grep -q -F "api image: the k3s of ${al_m[1]} does not answer ctr within 0s" "$t/al/err"

  # api_states against a stand-in docker: the Deployment and its pods come from $t/as/host; a
  # Deployment that is not there answers with the error in $t/as/host/dep.err.
  mkdir -p "$t/as/bin" "$t/as/host" "$t/as/dir/api"
  cat > "$t/as/bin/docker" << 'SH'
#!/usr/bin/env bash
h="$(dirname "$0")/../host"
case "$*" in
  *" -n catalyst-system get deployment catalyst-api -o json")
    if [ -f "$h/dep.json" ]; then cat "$h/dep.json"; else cat "$h/dep.err" >&2; exit 1; fi ;;
  *" -n catalyst-system get pods -l app.kubernetes.io/name=catalyst-api -o json") cat "$h/pods.json" ;;
  *) exit 3 ;;
esac
SH
  chmod +x "$t/as/bin/docker"
  as_run() { (PATH="$t/as/bin:$PATH" DIR="$t/as/dir" api_states region-b m1 "$aref" "$adig" "$1") > "$t/as/out" 2> "$t/as/err"; }
  as_absent() { rm -f "$t/as/host/dep.json"; echo "$1" > "$t/as/host/dep.err"; }
  # as_said <required> <start of the line>: api_states passes and its verdict file starts so.
  as_said() { local v; as_run "$1" && v=$(cat "$t/as/dir/api/region-b-api.txt") && [ "${v#"$2"}" != "$v" ]; }
  as_absent 'Error from server (NotFound): deployments.apps "catalyst-api" not found'
  expect 0 "api_states: a Deployment the API server says is NotFound, in a secondary region, is said and not judged" \
    as_said no 'no Deployment catalyst-system/catalyst-api in this region'
  expect 1 "api_states: ... in the primary region it waits" as_run yes
  as_absent 'Unable to connect to the server: dial tcp 172.30.2.10:6443: i/o timeout'
  expect 1 "api_states: a Deployment that cannot be read waits, also in a secondary region" as_run no
  expect 0 "api_states: ... with the error of the read in its verdict" grep -q -F 'waiting: the Deployment catalyst-system/catalyst-api cannot be read: Unable to connect' "$t/as/dir/api/region-b-api.txt"
  aj_dep 2 2 1 1 1 "$aref"
  aj_pods "$(aj_pod catalyst-api-abc-x1 catalyst-api-abc true "$arepo@$adig")"
  cp "$aj/dep.json" "$aj/pods.json" "$t/as/host/"
  as_runs() { as_said yes "runs $aref of the tree as $arepo@$adig" && cmp -s "$t/as/host/pods.json" "$t/as/dir/api/region-b-api-pods.json" \
    && cmp -s "$t/as/host/dep.json" "$t/as/dir/api/region-b-api-deployment.json"; }
  expect 0 "api_states: a Deployment that runs the image of the tree passes, its verdict and the objects it was read from kept" as_runs

  # The inputs of a scenario (up --kit, --kit-key, --variables, --mirror).
  kb_case() { local r; r=$(kit_rebase tests/hermetic/handover/fixtures/kit) || return 1
    [ "$(head -n 1 <<< "$r")" = ../../../bootstrap-kit/01-cilium.yaml ] && [ "$(tail -n 1 <<< "$r")" = policy-values.yaml ] \
      && [ "$(grep -c . <<< "$r")" = "$(yq '.resources | length' "$ROOT/tests/hermetic/handover/fixtures/kit/kustomization.yaml")" ]; }
  expect 0 "kit_rebase: the scenario's kit folder lists its resources as entries of the pack's kit folder" kb_case
  expect 1 "kit_rebase: a path that leaves the tree is refused" kit_rebase ../outside
  expect 1 "kit_rebase: a folder without a kustomization.yaml is refused" kit_rebase docs
  mkdir -p "$t/kr/k"
  printf 'resources:\n  - ../platform/x.yaml\n' > "$t/kr/k/kustomization.yaml"
  kb_out() { ROOT="$t/kr" kit_rebase k > /dev/null; }
  expect 1 "kit_rebase: a resource outside clusters/_template is refused" kb_out
  expect 0 "kr_host: the host of the kit's registry in the module's default machine network" test "$(kr_host 172.30.0.0/16 "$KIT_HOST")" = 172.30.0.250
  write_tfvars "$FIXTURES/two-region.tfvars.json" "$t/vo.json" 0123456789abcdef wp/X
  printf '# a comment\n\nREGISTRY_HOST=registry.parent.test\nORIGIN_PARENT_API_URL=https://console.parent.test/a=b\n' > "$t/vo.env"
  expect 0 "vars_override: the lines of the file are set" vars_override "$t/vo.json" "$t/vo.env"
  expect 0 "vars_override: each key holds its value, the rest of the line" \
    test "$(yq -p json '.variables.REGISTRY_HOST + "|" + .variables.ORIGIN_PARENT_API_URL + "|" + .variables.SOVEREIGN_MODE' "$t/vo.json")" = "registry.parent.test|https://console.parent.test/a=b|sovereign"
  expect 0 "vars_override: the inputs keep mode 600" test "$(stat -c %a "$t/vo.json")" = 600
  printf 'REGISTRY_HOTS=x\n' > "$t/vo-typo.env"
  expect 1 "vars_override: a key the fixture's variables do not hold is refused" vars_override "$t/vo.json" "$t/vo-typo.env"
  expect 0 "vars_override: and the inputs are unchanged" test "$(yq -p json '.variables | has("REGISTRY_HOTS")' "$t/vo.json")" = false
  printf 'not a line\n' > "$t/vo-bad.env"
  expect 1 "vars_override: a line that is not KEY=VALUE is refused" vars_override "$t/vo.json" "$t/vo-bad.env"
  # The pack's variables as up writes them (up_vars, the function cmd_up calls): the fixture, which
  # names a parent registry that does not exist, then the published registry, then the file of
  # --variables (the hand-over scenario names its fixture parent).
  printf 'REGISTRY_HOST=registry.parent.test\nORIGIN_REGISTRY_HOST=registry.parent.test\n' > "$t/vp.env"
  printf 'REGISTRY_HOTS=registry.parent.test\n' > "$t/vp-bad.env"
  pv_keys() { yq -p json '[.variables.REGISTRY_HOST, .variables.ORIGIN_REGISTRY_HOST, .variables.REGISTRY_SCHEME, .variables.ORIGIN_REGISTRY_SCHEME, .deployment_id] | join("|")' "$1"; }
  pv_case() { up_vars "$FIXTURES/two-region.tfvars.json" "$t/vp.json" 0123456789abcdef wp/X "" || return 1
    [ "$(pv_keys "$t/vp.json")" = "ghcr.io|ghcr.io|https|https|0123456789abcdef" ] \
      && [ "oci://$(yq -p json '.variables.REGISTRY_HOST + "/" + .variables.REGISTRY_PATH_CHARTS' "$t/vp.json")" = "$PUBLISHED_URL" ]; }
  expect 0 "up_vars: the registry keys make the kit's chart sources PUBLISHED_URL, origin and consumed alike, over the fixture's parent" pv_case
  pv_file() { up_vars "$FIXTURES/two-region.tfvars.json" "$t/vp2.json" 0123456789abcdef wp/X "" "$t/vp.env" || return 1
    [ "$(pv_keys "$t/vp2.json")" = "registry.parent.test|registry.parent.test|https|https|0123456789abcdef" ]; }
  expect 0 "up_vars: --variables sets its keys after the published registry, so they win" pv_file
  expect 1 "up_vars: a --variables key the fixture does not hold is refused" \
    up_vars "$FIXTURES/two-region.tfvars.json" "$t/vp3.json" 0123456789abcdef wp/X "" "$t/vp-bad.env"
  pv_up() { local body; body=$(declare -f cmd_up)
    [ "$(grep -c -E '(^|[^_a-z])up_vars ' <<< "$body")" = 1 ] && ! grep -q -E '(^|[^_a-z])(write_tfvars|published_vars|vars_override) ' <<< "$body"; }
  expect 0 "up: cmd_up writes the variables of its module inputs through up_vars alone" pv_up
  # The file of --mirror against the runner's file (LOCAL_PACK_REGISTRY_MIRROR set, as on the runner).
  printf 'mirrors:\n  "*":\n    endpoint:\n      - "https://registry.parent.test"\n' > "$t/mf.yaml"
  : > "$t/mf-empty.yaml"
  mf_run() { ( LOCAL_PACK_REGISTRY_MIRROR=$'mirrors:\n  quay.io:\n    endpoint:\n      - http://cache.test:5002'
    mirror_file "$t/mf.yaml" && write_tfvars "$FIXTURES/two-region.tfvars.json" "$t/vmf.json" 0123456789abcdef wp/X ) \
    && test "$(tfvar "$t/vmf.json" registry_mirror_yaml)" = "$(cat "$t/mf.yaml")"; }
  expect 0 "mirror_file: the file of --mirror is the machines' registry file, also when LOCAL_PACK_REGISTRY_MIRROR is set" mf_run
  expect 1 "mirror_file: an empty file is refused" mirror_file "$t/mf-empty.yaml"
  # The kit of the hand-over scenario plans like the pack's own kit (KIT_PATH from --kit).
  ho_plan() { local KIT_PATH="tests/hermetic/handover/fixtures/kit"; kit_plan "$ROOT" > "$t/ho-plan" \
    && cut -f1 "$t/ho-plan" | grep -q -x bp-self-sovereign-cutover && cut -f1 "$t/ho-plan" | grep -q -x bp-harbor; }
  expect 0 "kit_plan: the kit of --kit is the one planned (the hand-over kit holds the cutover and Harbor)" ho_plan
  pack_plan() { kit_plan "$ROOT" > "$t/pk-plan" && ! cut -f1 "$t/pk-plan" | grep -q -x bp-harbor; }
  expect 0 "kit_plan: without --kit the pack's own kit is planned (no Harbor)" pack_plan
  # The command of up --after-apply, from a folder whose path holds a space (handover.sh quotes it).
  mkdir -p "$t/a b"
  # shellcheck disable=SC2016
  printf '#!/usr/bin/env bash\nprintf "%%s|" "$@" > "$(dirname "$0")/args"\n' > "$t/a b/hook.sh"
  aa_run() { after_apply "bash $(printf '%q' "$t/a b/hook.sh") attach" net0 "m 1" m2 && [ "$(cat "$t/a b/args")" = "attach|net0|m 1|m2|" ]; }
  expect 0 "after_apply: the command runs from a path that holds a space, with the network and every machine as its arguments" aa_run
  expect 1 "after_apply: a command that fails fails" after_apply false net0 m1
  # The machines' resolver for a kit with the DNS front (resolver_plan), on the files read on the
  # repository's runner (Docker 29.10.1, no daemon.json, systemd-resolved running): the host's
  # resolver file is the stub, systemd-resolved's own file lists the upstream servers, and a machine
  # on the pack's network gets Docker's embedded resolver, which forwards to the stub again.
  local rs="$t/rs"
  mkdir -p "$rs"
  printf '%s\n' '# This is /run/systemd/resolve/stub-resolv.conf managed by man:systemd-resolved(8).' '# Do not edit.' \
    'nameserver 127.0.0.53' 'options edns0 trust-ad' 'search openstacklocal' > "$rs/host-stub"
  printf '%s\n' '# This is /run/systemd/resolve/resolv.conf managed by man:systemd-resolved(8).' '# Do not edit.' '' \
    'nameserver 8.8.4.4' 'nameserver 1.1.1.1' 'nameserver 8.8.8.8' \
    '# Too many DNS servers configured, the following entries may be ignored.' \
    'nameserver 8.8.8.8' 'nameserver 114.114.114.114' 'search openstacklocal' > "$rs/host-resolved"
  printf '%s\n' '# Generated by Docker Engine.' '# This file can be edited; Docker Engine will not make further changes once it' \
    '# has been modified.' '' 'nameserver 127.0.0.11' 'search openstacklocal' 'options edns0 trust-ad ndots:0' '' \
    "# Based on host file: '/etc/resolv.conf' (internal resolver)" '# ExtServers: [host(127.0.0.53)]' '# Overrides: []' \
    '# Option ndots from: internal' > "$rs/machine-docker"
  sed 's/host(127\.0\.0\.53)/host(8.8.4.4)/' "$rs/machine-docker" > "$rs/docker-ext"
  printf 'nameserver 10.0.0.2\nnameserver 127.0.0.1\n' > "$rs/host-plain"
  expect 0 "servers_filter: IPv4 outside loopback and 0.0.0.0, in order, each once, at most three" \
    test "$(printf '8.8.4.4 1.1.1.1,127.0.0.53\n::1\t8.8.4.4 0.0.0.0 10.0.0.2 9.9.9.9\n' | servers_filter | tr '\n' ' ')" = "8.8.4.4 1.1.1.1 10.0.0.2 "
  expect 0 "host_upstreams: where systemd-resolved runs, its upstream servers, not the stub of the host's resolver file" \
    test "$(host_upstreams "$rs/host-resolved" "$rs/host-stub" | tr '\n' ' ')" = "8.8.4.4 1.1.1.1 8.8.8.8 "
  expect 0 "host_upstreams: a host whose only server is the stub, without systemd-resolved's file, has none" \
    test -z "$(host_upstreams "$rs/none" "$rs/host-stub")"
  expect 0 "host_upstreams: Docker's file of a machine gives none (127.0.0.11, and its ExtServers forward to the stub)" \
    test -z "$(host_upstreams "$rs/none" "$rs/machine-docker")"
  expect 0 "host_upstreams: the comment ExtServers is never a source, also when it names a server outside loopback" \
    test -z "$(host_upstreams "$rs/none" "$rs/docker-ext")"
  expect 0 "host_upstreams: without systemd-resolved, the servers of the host's resolver file outside loopback" \
    test "$(host_upstreams "$rs/none" "$rs/host-plain")" = 10.0.0.2
  expect 0 "host_upstreams: LOCAL_PACK_UPSTREAM_DNS overrides both files" \
    test "$(LOCAL_PACK_UPSTREAM_DNS="10.1.2.3,10.1.2.4" host_upstreams "$rs/host-resolved" "$rs/host-stub" | tr '\n' ' ')" = "10.1.2.3 10.1.2.4 "
  printf 'bp-cilium\tkube-system\nbp-powerdns\tpowerdns\n' > "$rs/plan-front"
  printf 'bp-cilium\tkube-system\nbp-powerdns-extra\tpowerdns\n' > "$rs/plan-none"
  sed 's/^\( *POWERDNS_DNSDIST_HOSTPORT *= *\)"true"/\1"false"/' "$MODULE/main.tf" > "$rs/main-off.tf"
  expect 0 "front_held: the module sets the host port of the DNS front (POWERDNS_DNSDIST_HOSTPORT true)" front_held "$rs/plan-front" "$MODULE/main.tf"
  expect 1 "front_held: a kit without bp-powerdns holds no front" front_held "$rs/plan-none" "$MODULE/main.tf"
  expect 1 "front_held: a front without its host port is no front that takes port 53" front_held "$rs/plan-front" "$rs/main-off.tf"
  rp_none() { local o; o=$(resolver_plan "$rs/plan-none" "$MODULE/main.tf" "$1" "$2") && [ -z "$o" ]; }
  expect 0 "resolver_plan: a kit without the DNS front changes nothing, on a host with only loopback (no refusal)" rp_none "$rs/none" "$rs/host-stub"
  expect 0 "resolver_plan: a kit without the DNS front changes nothing, on a host with upstream servers (no rewrite)" rp_none "$rs/host-resolved" "$rs/host-stub"
  rp_off() { local o; o=$(resolver_plan "$rs/plan-front" "$rs/main-off.tf" "$rs/none" "$rs/host-stub") && [ -z "$o" ]; }
  expect 0 "resolver_plan: bp-powerdns without its host port changes nothing" rp_off
  expect 0 "resolver_plan: a kit with the DNS front gives the machines the host's upstream servers" \
    test "$(resolver_plan "$rs/plan-front" "$MODULE/main.tf" "$rs/host-resolved" "$rs/host-stub")" = "8.8.4.4 1.1.1.1 8.8.8.8"
  rp_refused() { local o; ! o=$(resolver_plan "$rs/plan-front" "$MODULE/main.tf" "$rs/none" "$rs/host-stub") \
    && [ "$(grep -c . <<< "$o")" = 1 ] && grep -q -F 'the kit holds the DNS front bp-powerdns, which takes port 53 of every loopback address on each machine, and this host names no upstream name server outside loopback' <<< "$o"; }
  expect 0 "resolver_plan: a kit with the DNS front on a host with only loopback is refused with one sentence" rp_refused
  rp_pack() { local o; o=$(resolver_plan "$t/pk-plan" "$MODULE/main.tf" "$rs/none" "$rs/host-stub") && [ -z "$o" ]; }
  expect 0 "resolver_plan: the pack's own kit (the ordinary install and the mesh test) holds no DNS front: nothing changes" rp_pack
  expect 0 "resolver_plan: the hand-over kit holds the DNS front: the host's upstream servers" \
    test "$(resolver_plan "$t/ho-plan" "$MODULE/main.tf" "$rs/host-resolved" "$rs/host-stub")" = "8.8.4.4 1.1.1.1 8.8.8.8"
  write_tfvars "$FIXTURES/two-region.tfvars.json" "$rs/v.json" 0123456789abcdef wp/X
  expect 0 "resolver_inputs: without it the module inputs hold no machine_nameservers (the first boot of a kit without the front)" \
    test "$(yq -p json 'has("machine_nameservers")' "$rs/v.json")" = false
  expect 0 "resolver_inputs: the servers become the module input machine_nameservers" resolver_inputs "$rs/v.json" "8.8.4.4 1.1.1.1"
  expect 0 "resolver_inputs: ... as a list, the file keeping mode 600" \
    test "$(yq -p json -o json -I 0 '.machine_nameservers' "$rs/v.json")|$(stat -c %a "$rs/v.json")" = '["8.8.4.4","1.1.1.1"]|600'
  # The readiness of up for such a kit: every machine's resolver answers a name (dig_answer, resolve_judge).
  printf '%s\n' '' '; <<>> DiG 9.18.39-0ubuntu0.24.04.2-Ubuntu <<>> +time +tries -x 8.8.4.4' ';; global options: +cmd' ';; Got answer:' \
    ';; ->>HEADER<<- opcode: QUERY, status: NOERROR, id: 54147' ';; flags: qr rd ra; QUERY: 1, ANSWER: 1, AUTHORITY: 0, ADDITIONAL: 1' '' \
    ';; ANSWER SECTION:' '4.4.8.8.in-addr.arpa.	77931	IN	PTR	dns.google.' '' ';; Query time: 8 msec' \
    ';; SERVER: 8.8.4.4#53(8.8.4.4) (UDP)' ';; MSG SIZE  rcvd: 73' > "$rs/dig-ok"
  printf '%s\n' ';; communications error to 127.0.0.11#53: timed out' '' '; <<>> DiG 9.18.39 <<>> +time +tries -x 8.8.4.4' \
    ';; global options: +cmd' ';; no servers could be reached' > "$rs/dig-none"
  expect 0 "dig_answer: an answer gives its status and the server that gave it" test "$(dig_answer < "$rs/dig-ok")" = $'NOERROR\t8.8.4.4'
  expect 0 "dig_answer: no answer gives - and -" test "$(dig_answer < "$rs/dig-none")" = $'-\t-'
  expect 0 "ptr_name: the reverse name of an address" test "$(ptr_name 8.8.4.4)" = 4.4.8.8.in-addr.arpa
  printf 'm-cp1\tNOERROR\t8.8.4.4\nm-w1\tNXDOMAIN\t10.0.0.2\n' > "$rs/rj-ok"
  expect 0 "resolve_judge: every machine's resolver answers (a name without a record is an answer)" resolve_judge n.arpa 2 < "$rs/rj-ok"
  printf 'm-cp1\tNOERROR\t8.8.4.4\nm-w1\tNOERROR\t127.0.0.11\n' > "$rs/rj-loop"
  expect 0 "resolve_judge: it judges the answer, never the resolver's address (an answer from 127.0.0.11 passes)" resolve_judge n.arpa 2 < "$rs/rj-loop"
  printf 'm-cp1\tNOERROR\t8.8.4.4\nm-w1\t-\t-\n' > "$rs/rj-none"
  rj_none() { ! resolve_judge 4.4.8.8.in-addr.arpa 2 < "$rs/rj-none" > "$rs/rj-out" \
    && [ "$(cat "$rs/rj-out")" = "m-w1 did not resolve 4.4.8.8.in-addr.arpa through its resolver while the DNS front holds port 53 (answer - from -): every pull, download and call by name from that machine fails" ]; }
  expect 0 "resolve_judge: a machine whose resolver gives no answer fails up with one sentence that names it, whatever its address" rj_none
  printf 'm-cp1\tREFUSED\t127.0.0.11\n' > "$rs/rj-refused"
  expect 1 "resolve_judge: an answer that refuses the query is no answer" resolve_judge n.arpa 1 < "$rs/rj-refused"
  printf 'm-cp1\tSERVFAIL\t8.8.4.4\n' > "$rs/rj-servfail"
  expect 1 "resolve_judge: a failed answer is no answer" resolve_judge n.arpa 1 < "$rs/rj-servfail"
  expect 1 "resolve_judge: fewer lines than machines fails" resolve_judge n.arpa 3 < "$rs/rj-ok"
  expect 1 "resolve_judge: no line at all fails" resolve_judge n.arpa 2 < /dev/null
  expect 1 "resolve_judge: an unknown number of machines fails" resolve_judge n.arpa "" < "$rs/rj-ok"
  expect 0 "front_judge: a Ready Pod on each of 2 nodes" front_judge "2 2"
  expect 1 "front_judge: one of 2 Pods not Ready" front_judge "2 1"
  expect 1 "front_judge: a DaemonSet scheduled on no node" front_judge "0 0"
  expect 1 "front_judge: no DaemonSet" front_judge ""

  echo "self-test: $n cases, $fail failed"
  [ "$fail" = 0 ]
}

case "${1:-}" in
  image) cmd_image ;;
  charts) shift; cmd_charts "$@" ;;
  up) shift; cmd_up "$@" ;;
  discovery) cmd_discovery ;;
  claim) cmd_claim ;;
  restart) shift; cmd_restart "$@" ;;
  collect) cmd_collect ;;
  down) cmd_down ;;
  --self-test) self_test ;;
  *) usage ;;
esac

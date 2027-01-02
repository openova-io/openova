#!/usr/bin/env bash
# gate-parent-job.sh - the gate's cluster work as a short-lived Job on the parent (FND-078).
#
# The gate workflows (.github/workflows/foundation-gate.yaml, foundation-gate-standing.yaml) run on
# machines hosted by GitHub. In parent execution, everything that dials a Sovereign's API port runs
# in a Job on the parent, created through the scoped access of FND-079: namespace acceptance-gate,
# ServiceAccount gate (jobs and pods: create, get, list, watch, delete; pods/log: get; secrets:
# create, delete, never read; networkpolicies: create, get, delete), Pod Security restricted, a quota
# of 4 pods. The namespace's standing NetworkPolicy denies everything but DNS; each run creates its own
# NetworkPolicy, named as its Job, that lets the Job's Pods reach TCP 6443 and 443, port 53 over UDP
# and TCP (the name servers, check NET-G19), and TCP 80, 8080 to 8082 and 8443 to 8445 (the ports checks NET-G13 and
# NET-G15 prove closed: without them the probe would time out on this policy and read as closed), of the
# addresses of the install under test only (/32 each, given with --targets), and it goes with the Job's Pod.
# The suite's test TestGatePolicyAdmitsEveryProbedPort holds these ports equal to the ones its checks probe. The manifest of the access is
# scripts/gate-parent-access.yaml. The node's container runtime pulls the images, outside the Pod's
# network, so every image is named by its digest.
#
#   gate-parent-job.sh execution <value>     prints hosted or parent; empty means hosted; else exit 2
#   gate-parent-job.sh preflight <value>     prints the input preflight without the prefix PREFLIGHT=
#                                            that the flight checklist prints before it
#   gate-parent-job.sh targets --env <label>
#        On the hosted machine, before any Job: prints the addresses of the install, joined by commas:
#        the API servers named by GATE_KUBECONFIG_A and _B (read from the files; a name is resolved),
#        and the IPv4 addresses the DNS gives for console.<label>.omani.works (required) and the other
#        hosts of GATEWAY_HOSTS that the suite and the probe dial. Nothing is dialed.
#   gate-parent-job.sh region-addresses <region>.json...
#        Prints a line {"region": <name>, "addresses": [...]} for each file: the outside addresses of the
#        region's control plane, as gate-outside-dial.py addresses takes them (region_addresses; no cluster).
#   gate-parent-job.sh outside-addresses <region>.json...
#        Prints list=<addresses, joined by commas> and way=<how they were found>: the addresses the program
#        sovereign-acceptance on the PATH finds, or region-addresses when that program is older (outside_addresses).
#   gate-parent-job.sh policy <name> <addresses>   prints the NetworkPolicy a run creates (no cluster)
#   gate-parent-job.sh image --candidate <dir> --commit <sha> --output <file>
#        Builds or reuses, and pushes with docker buildx: the suite image of the commit under test,
#        built with tests/acceptance/sovereign/Containerfile as build-conformance.yaml builds it;
#        the Job image, that suite image by digest plus the commit's files at /opt/candidate (the
#        repository root a run in cloud reads); the probe image, the Playwright image by digest
#        plus the playwright package. Writes job=<ref@digest>, probe=<ref@digest> and, when it
#        built it, suite=<ref@digest> into <file>. Needs GH_TOKEN and GITHUB_ACTOR.
#        When the commit has a browser harness it also builds the browser image (the Job image's files
#        plus the Playwright release the harness pins) and writes browser=<ref@digest>. A browser image
#        that cannot be built is a warning: the line is missing and the browser checks are not run.
#        Both images carry the part of the commit's history that the check FND-G21 reads (history_of).
#        An image is reused for IMAGE_REUSE_DAYS after it was built and is built again after that (young_digest).
#   gate-parent-job.sh prune-images <commit>
#        Deletes the image tags that runs of the gate made more than IMAGE_PRUNE_DAYS ago (stale_images says which).
#        No run uses an image that old, so none loses an image to another run. Needs GH_TOKEN. What cannot be deleted
#        is a warning and never fails the gate: exit 0.
#   gate-parent-job.sh run --mode addresses|live|regions|update|browser --out <dir> --targets <addresses>
#                         --job-image <ref@digest> [--probe-image <ref@digest>] [--browser-image <ref@digest>]
#        Creates the pull credential in a Secret, then the Job with the run's inputs, then the run's NetworkPolicy
#        for <addresses> (as targets prints them; none, or one that is not the IPv4 address of a host, ends the
#        run with exit code 2 before anything is created), and last the region kubeconfigs and the tool scripts
#        in a Secret of the run (never in the Job object). No container of the gate starts before that Secret:
#        the Pod's init container waits for it, INPUT_SECONDS at most, and then the Pod ends. The Job owns the
#        Secret of the run and its Pod the NetworkPolicy; the pull Secret belongs to a Job without a Pod that ends
#        after LEASE_SECONDS. So a runner that is killed at any moment leaves no Pod waiting for it, and nothing at
#        all behind an hour after the Job ended. Streams the Job's log, fetches the files the Job printed and deletes both
#        Jobs, both Secrets and the NetworkPolicy whatever happened. Into <dir>: name, outputs (key=value),
#        summary.md, errors, files/<path>, gate.log. Exit 0 when the Job did its work and every file
#        arrived whole.
#        Mode update (FND-076) runs scripts/standing-update.sh in the Job: it needs CANDIDATE_ID,
#        GATE_PULL_USER and GATE_PULL_TOKEN (else exit 2, nothing created), and the Secret of the
#        run also carries that pull credential as the key pull, from which the update builds the
#        credential of its delivery requests (the run makes no pull Secret in a region; the route does).
#        Mode browser runs the browser checks GATE_BROWSER_CHECKS (their ids, one space between) against
#        the Sovereign GATE_ENV of run GATE_RUN, in a Job of its own with two containers. The container
#        gate makes the three users of the run, gives the container browser their sessions, waits for
#        it for a bounded time, prints the result files and deletes the users in every case. The container
#        browser runs the commit's own harness (e2e/gate/run.sh) headless. When it dies, does not start or
#        does not end, the output not_run=<reason> says so and no result file is printed.
#   gate-parent-job.sh not-run --record <file> --result <file> --check <id> --reason <text>
#        Adds a check that nobody measured to the record as SKIP with the reason (record_not_run).
#        Exit 0 added, 3 not such a case (use acceptance-gate.py merge-check), 2 cannot run.
#   gate-parent-job.sh cleanup --out <dir>   deletes the Job, the Secrets and the NetworkPolicy named in <dir>
#   gate-parent-job.sh wait --out <dir>
#        In hosted execution, on the job's machine: the wait of the job live for the hand-over chain and
#        the creation time, the same function as in the Job (live_wait), with the region kubeconfigs
#        GATE_KUBECONFIG_A and _B. Writes outputs (born, chain, chain_state), summary.md and errors
#        into <dir> as run does. Exit 0 when it ran to its end (the outcome is the output chain:
#        complete, halted, failed, not-ended or unreachable; live_wait says what each is).
#   gate-parent-job.sh plan <chain> [<record>]
#        THE decision of the job live for a run whose wait ended with chain=<chain> (chain_plan):
#        prints state=, suite= (whether the suite runs: in every state but unreachable), commit=
#        (whether the record is committed to docs/ledger/acceptance/: only when the chain is complete)
#        and result= (the run's result: with <record>, the record's own result when complete;
#        NOT-MEASURED for halted, failed and not-ended; FAIL for unreachable). The workflow uses
#        these lines verbatim; chain_plan says why a halted or failed chain's record never counts.
#   The two parts of the judgment of an installation with a pause before the release (ACCEPT_PART, the input part of
#        the workflows; empty: today's whole run). In part one the wait ends in the state held: the cutover stands in
#        its pause. Part two runs on the check machine and never in a Job on the parent.
#   gate-parent-job.sh seal --record <partial record> --until <time> --store <flight store> --run <flight run>
#        The last step of part one, after every row is in the record: keeps it, compressed, with the SHA-256 of its
#        bytes, the end of the pause and the time from which part two may start (part_two_from: when the installation has
#        the age that a check of part two needs; none when no check needs one) in the flight store. That digest is the one
#        seal: the file carries none itself. Before that it writes the commit of this checkout into the record (judged_by):
#        the program that judges whether the one record is complete. Exit 0 sealed; 3 part one ended later than
#        PART_ONE_MARGIN_MINUTES before the end of the pause: nothing is kept; 1 the file is not one partial record of part one, or cannot be kept.
#   gate-parent-job.sh unseal --out <dir> --deployment <id> --candidate <id> --store <flight store> --run <flight run>
#        The start of part two: writes that record into <dir>, its digest beside it (partial_sha256, which the suite
#        compares with the bytes it reads: --partial-sha256), and prints the record's path; refused (exit 1) when it is
#        not there, not the bytes that were sealed, of another deployment or candidate, or names no judging program. Before
#        part_two_from it is refused and nothing is noted. The fact part_two_began in the store says that part two came
#        this far: before it, the end of a dispatch keeps the store.
#   gate-parent-job.sh judge --partial <partial record> --candidate <checkout with its history> --out <dir>
#        Builds the program of the commit that the sealed record names into <dir>/program and prints which one it is.
#        Refused (exit 1) when that commit is not there or not in the history of this checkout's commit. A candidate
#        that is older than the rule of that program (JUDGE_RULE) is said to be that, here and with the verdict.
#   gate-parent-job.sh complete --judge <dir> --manifest <gates.json> <record>
#        The verdict of that program: exit 0 the record names every check it owes; 1 it does not, or it could not
#        be judged, each with its own sentence.
#   gate-parent-job.sh joined <partial record> <record>
#        Refuses (exit 1, each reason on a line) a record that is not the partial record carried on: any field of the
#        run that differs (its installation, candidate, release, capabilities, provision, ...), a step of part
#        one that is missing or has another result, a check or journey of part one that is missing or has a better one
#        (PASS before SKIP before FAIL: it may only get worse), a FAIL of part one that became another result, or no
#        step of a check beyond those of part one: then part two judged nothing.
#   gate-parent-job.sh blank <mailbox file>
#        Standard input to standard output with the password of the gate's mailbox blanked, as it is and as JSON
#        writes it: the log of part two is uploaded and shown in the summary. Refused when the file names no password.
#   gate-parent-job.sh cloud-key-list --out <file> [--store <flight store> --run <flight run>] [--standing <file>]
#        The list of the cloud's keys that SOV-G20 and SOV-G21 compare (tests/acceptance/sovereign/README.md): in a flight
#        the fact cloud_key_list of the flight and nothing else, for a flight installs another installation than the one that
#        stands. Without a flight the file that --standing names, or, where there is none, GATE_CLOUD_KEY_LIST_BASE64 (the
#        secret ACCEPTANCE_CLOUD_KEY_LIST, which a machine hosted by GitHub gets). Writes it to <file>
#        and prints file=<file>. No list: a warning that names both checks, file= and exit 0. A list that holds anything
#        but the id of its installation, key ids, times and states: refused (exit 1), never printed. It may have any length.
#   GATE_PARENT_KUBECONFIG=<f> gate-parent-job.sh cloud-key-first --id <deployment> --store <flight store> --run <flight run>
#        The first reading of a new installation, before its cutover, as the fact cloud_key_list of the flight. The parent's
#        engine still holds the key the installation was created with, finds it by the deployment's id and asks the cloud
#        with it; the key does not leave the engine's Pod, and another key than that one is not asked with. A list of this
#        installation that the flight already holds stays. A cloud whose pack cannot read its own keys: said, exit 0.
#        No reading after three tries: said, exit 1, and the flight goes on.
#   gate-parent-job.sh cloud-key-run --out <folder> -- <command...>
#        Runs the suite outside the parent's Job with the readings that the Job takes too: into a copy of the list
#        ACCEPT_CLOUD_KEY_LIST, <folder>/cloud-keys.json, one right before the command and one every half hour while it
#        runs, with the key that the installation of ACCEPT_KUBECONFIG_A uses now. Exit code of the command.
#   gate-parent-job.sh cloud-key-keep --from <file> [--store <flight store> --run <flight run>] [--standing <file>]
#        Puts that copy back where cloud-key-list took the list from. Only a list that carries on the one that is there is
#        taken: the same installation, the same first key, every earlier reading as it was. Otherwise: said, exit 1.
#   A discovery run (GATE_DISCOVERY=true: the input discovery of foundation-gate.yaml) does not wait:
#        live_wait reads the chain's state once, the suite runs at once in every state but unreachable,
#        and plan prints commit=false, result=NOT-MEASURED (FAIL for unreachable) and the line
#        discovery=true in every state, a complete chain's too. Any value of GATE_DISCOVERY but empty
#        or false is a discovery run.
#   gate-parent-job.sh redact [json|stream]  stdin to stdout without the session and credential values that the browser
#                                            harness may print (redact); json: a result file, which stays valid JSON;
#                                            stream: a log that is still being written, line by line
#   gate-parent-job.sh stale-users browser|sso <fqdn>
#        Reads the realm's users as JSON on stdin and prints the ids that the run GATE_RUN may delete: its own and those
#        older than 4 hours (stale_users).
#   gate-parent-job.sh recipe job <base>|probe|browser <job image>   prints a generated Containerfile
#   gate-parent-job.sh inner addresses|live|regions|update|browser   in the Job, container gate
#   gate-parent-job.sh probe                 in the Job, container probe (live only)
#   gate-parent-job.sh browser               in the Job, container browser (browser only)
#   gate-parent-job.sh --self-test           no cluster, no network, no docker
#
# Environment of run and cleanup (files are never printed):
#   GATE_PARENT_KUBECONFIG   the kubeconfig of the access (secret ACCEPTANCE_PARENT_KUBECONFIG)
#   GATE_LOGIN_DIR           the folder of the logins (in a flight in memory): the Secrets of the run are written there
#                            until they are created. Default: the folder of --out
#   GATE_KUBECONFIG_A, _B    the kubeconfigs of the regions that start as Primary and as Standby
#   GATE_SESSION_FILE        optional: an owner session (secret ACCEPTANCE_CATALYST_SESSION)
#   GATE_PULL_USER, GATE_PULL_TOKEN   the credential the node pulls the images with
#   GATE_TOOLS               the checkout of the gate tools (default: the folder above this one)
#   GATE_RESOURCES           optional: requests and limits of the Job's containers that differ from
#                            RESOURCES_DEFAULT below, as <gate|probe|browser>.<requests|limits>.<cpu|memory>=<quantity>
#                            separated by commas (a CPU in m or cores, a memory in Ki, Mi or Gi); the
#                            workflows pass the variable GATE_PARENT_RESOURCES of the environment gate.
#                            A value that is not valid ends the run with exit code 2 before anything is created.
#   The run's inputs, copied into the Job's environment: ENV_LABEL, GATE_RUN, CANDIDATE_COMMIT, CANDIDATE_ID,
#   GITHUB_ACTIONS, GITHUB_WORKFLOW_REF, GITHUB_RUN_ID, GITHUB_RUN_ATTEMPT, GATE_DISCOVERY, GATE_BROWSER_CHECKS and every ACCEPT_*
#   except the paths ACCEPT_KUBECONFIG_A, _B, ACCEPT_MANIFEST, ACCEPT_REPO_ROOT, ACCEPT_RECORD_DIR, ACCEPT_CLOUD_KEY_LIST.
#   ACCEPT_CLOUD_KEY_LIST    optional, live only: the file of cloud-key-list; the container gate alone gets it (live_manifests)
# Every call to the parent retries a failure that looks like a lost connection, at most
# GATE_PARENT_TRIES times (default 6, waiting GATE_PARENT_BACKOFF x attempt seconds, default 5).
# The Pod's containers are read on every pass: every container must start within GATE_START_MINUTES
# (default 30); a container that can never start fails the run at once, an image the node cannot
# pull after GATE_PULL_MINUTES of back-off (default 5); a Pod the scheduler has not placed is
# reported with its phase and the scheduler's reason; once the container gate has ended, its log
# is read whether the probe has ended or not, and the wait ends GATE_FOLLOW_GRACE_SECONDS (default
# 300) after the Job's own deadline at the latest.
# In the Job no wait is silent: every wait is bounded and prints what it waits for at least once a
# minute. Each reading of a region is bounded by GATE_READ_SECONDS (default 20); the first reading of
# each region is logged; a region that cannot be read for GATE_UNREAD_MINUTES (default 5) in a row ends
# the run at once with a line that names the region, its API address and the error.
#
# Exit codes: 0 done, 1 failed, 2 wrong usage.
set -uo pipefail

VERSION=1
NS=acceptance-gate
IMAGE_REPO="${GATE_IMAGE_REPO:-ghcr.io/openova-io/openova/conformance}"
PLAYWRIGHT_BASE="mcr.microsoft.com/playwright:v1.46.0-jammy@sha256:860c541d62e212fa2d857afca98730dad12b641f941b9b5ed892e379e9e121bb"
PLAYWRIGHT_VERSION=1.46.0
# The browser harness: the release products/catalyst/bootstrap/ui/package-lock.json pins; the self-test compares them.
BROWSER_VERSION=1.59.1
BROWSER_BASE=mcr.microsoft.com/playwright:v1.59.1-jammy@sha256:8a0360d39d1973be506dd59002904a774f6d697d4946c94063b3fd006461c8ff
HARNESS_DIR=products/catalyst/bootstrap/ui
SECRET_DIR=/run/gate-secret
SHARED=/shared
SCRATCH=/scratch
CANDIDATE_ROOT=/opt/candidate # the commit under test in the Job image (recipe_job)
DIGEST_RE='^[a-z0-9][a-z0-9.:_/-]*@sha256:[0-9a-f]{64}$'
TRANSIENT_RE='connection (lost|refused|reset)|reset by peer|i/o timeout|TLS handshake timeout|unexpected EOF|EOF$|http2:|Unable to connect to the server|ServiceUnavailable|InternalError|Too Many Requests|context deadline exceeded|Client.Timeout|timed out|the server is currently unable|net/http'
# The resources of the Job's containers, the one place they are set. A request is what the scheduler
# reserves on the parent's node, so it is sized from what the container needs to START, not from its
# peak: the parent's node is 89% requested (run 44443420236 waited 30 minutes for 1 CPU and 1.5 GiB),
# and the live Pod must fit in about 1 GiB and half a CPU. Measured with podman on the images of the
# recipes: the container gate starts in 8 MiB (bash, kubectl, python3, the suite) and reads an 11 MiB
# list in 101 MiB; the container probe waits in 3 MiB and peaks at 575 MiB while Chromium loads four
# pages in two contexts, as FND-G07 does for about a minute. A limit is the ceiling of that peak. A
# container above its request is the first one evicted when the node runs short, so the parent's own
# services stay. A larger parent raises any value with GATE_RESOURCES.
RESOURCES_DEFAULT='gate.requests.cpu=250m,gate.requests.memory=256Mi,gate.limits.cpu=1,gate.limits.memory=1Gi,probe.requests.cpu=100m,probe.requests.memory=128Mi,probe.limits.cpu=1,probe.limits.memory=2Gi,browser.requests.cpu=100m,browser.requests.memory=256Mi,browser.limits.cpu=2,browser.limits.memory=3Gi'
SELF="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/$(basename "${BASH_SOURCE[0]}")"
TOOLS="${GATE_TOOLS:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"

die() { echo "gate-parent-job: $*" >&2; exit 1; }
usage() { sed -n '2,/^# Exit codes/p' "$SELF" >&2; exit 2; }

# ---------------------------------------------------------------- the access, with a bounded retry
# pk ARGS...: kubectl on the parent, namespace acceptance-gate. A failure whose message looks like a
# lost connection is tried again; any other failure ends at once. A create that answers AlreadyExists
# after a lost connection was done by the attempt before, so it counts as done.
pk() {
  local tries="${GATE_PARENT_TRIES:-6}" backoff="${GATE_PARENT_BACKOFF:-5}" i rc o e
  o="$(mktemp)"; e="$(mktemp)"
  for ((i = 1; i <= tries; i++)); do
    kubectl --kubeconfig "$GATE_PARENT_KUBECONFIG" --request-timeout=60s -n "$NS" "$@" > "$o" 2> "$e"
    rc=$?
    if [ "$rc" = 0 ]; then cat "$o"; rm -f "$o" "$e"; return 0; fi
    if [ "$i" -gt 1 ] && [ "${1:-}" = create ] && grep -q 'AlreadyExists' "$e"; then
      rm -f "$o" "$e"; return 0
    fi
    if ! grep -Eq "$TRANSIENT_RE" "$e"; then
      echo "gate-parent-job: the parent refused kubectl ${1:-}: $(head -c 400 "$e")" >&2
      rm -f "$o" "$e"; return 1
    fi
    echo "gate-parent-job: the parent did not answer kubectl ${1:-} (attempt $i of $tries): $(head -c 200 "$e")" >&2
    [ "$i" -lt "$tries" ] && sleep $((backoff * i))
  done
  echo "gate-parent-job: the parent did not answer kubectl ${1:-} after $tries attempts" >&2
  rm -f "$o" "$e"; return 1
}

# ---------------------------------------------------------------- execution
cmd_execution() {
  case "${1:-}" in
    '' | hosted) echo hosted ;;
    parent) echo parent ;;
    *) echo "gate-parent-job: the input execution must be hosted or parent, not '${1:-}'" >&2; exit 2 ;;
  esac
}

# ---------------------------------------------------------------- preflight
cmd_preflight() { # the one place the prefix is taken off: the flight checklist prints PREFLIGHT=<value>
  local v="${1:-}"
  printf '%s\n' "${v#PREFLIGHT=}"
}

# ---------------------------------------------------------------- the addresses a run may reach
# The hosts under <label>.omani.works that the suite and the probe dial on TCP 443 (console, the sign-in
# and the applications behind the gateway); console must resolve, the others when they exist.
GATEWAY_HOSTS="console auth bao chargeback gitea grafana guacamole hubble marketplace newapi pdns-admin registry"

is_ipv4() { # $1 is the IPv4 address of a host: four numbers up to 255, the first 1 to 223 and not 127
  [[ "$1" =~ ^([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})$ ]] || return 1
  local a=$((10#${BASH_REMATCH[1]})) b=$((10#${BASH_REMATCH[2]})) c=$((10#${BASH_REMATCH[3]})) d=$((10#${BASH_REMATCH[4]}))
  [ "$a" -ge 1 ] && [ "$a" -le 223 ] && [ "$a" != 127 ] && [ "$b" -le 255 ] && [ "$c" -le 255 ] && [ "$d" -le 255 ]
}

norm_targets() { # $1 addresses separated by commas or blanks: prints them sorted, each once, joined by commas
  local x out="" list
  read -ra list <<< "$(printf '%s' "${1:-}" | tr ',\n\t' '   ')"
  for x in "${list[@]}"; do
    is_ipv4 "$x" || { echo "gate-parent-job: '$x' is not the IPv4 address of a host" >&2; return 1; }
    out="$out$x"$'\n'
  done
  [ -n "$out" ] || { echo "gate-parent-job: no address of the install under test was given" >&2; return 1; }
  printf '%s' "$out" | sort -u -t. -k1,1n -k2,2n -k3,3n -k4,4n | paste -sd, -
}

kube_server() { # $1 a kubeconfig: the host of the API server of its current context, read from the file only
  local u
  u="$(kubectl config view --kubeconfig "$1" --minify --raw -o 'jsonpath={.clusters[0].cluster.server}' 2>/dev/null)" || return 1
  u="${u#*://}"; u="${u%%/*}"
  case "$u" in \[*) u="${u%%]*}"; u="${u#[}" ;; *) u="${u%:*}" ;; esac
  [ -n "$u" ] && printf '%s\n' "$u"
}

resolve4() { # $1 a host name or an IPv4 address: its IPv4 addresses, one a line; nothing when it does not resolve
  if is_ipv4 "$1"; then echo "$1"; return 0; fi
  getent ahostsv4 "$1" 2>/dev/null | awk '{print $1}' | sort -u
}

cmd_targets() {
  [ "${1:-}" = --env ] && [ -n "${2:-}" ] && [ $# = 2 ] || usage
  local label="$2" r v h a all=""
  [[ "$label" =~ ^[a-z0-9][a-z0-9-]*$ ]] || { echo "gate-parent-job: --env must be an environment label such as hw307, not '$label'" >&2; exit 2; }
  for r in a b; do
    v="GATE_KUBECONFIG_${r^}"
    [ -r "${!v:-}" ] || die "$v is not a readable file"
    h="$(kube_server "${!v}")" || die "the kubeconfig of region $r names no API server"
    a="$(resolve4 "$h")"
    [ -n "$a" ] || die "the API server $h of region $r has no IPv4 address"
    echo "gate-parent-job: the API server of region $r: $h -> $(printf '%s ' $a)" >&2
    all="$all $a"
  done
  for h in $GATEWAY_HOSTS; do
    a="$(resolve4 "$h.$label.omani.works")"
    echo "gate-parent-job: $h.$label.omani.works -> ${a:+$(printf '%s ' $a)}${a:-no IPv4 address}" >&2
    if [ -z "$a" ]; then [ "$h" != console ] || die "console.$label.omani.works has no IPv4 address"; continue; fi
    all="$all $a"
  done
  norm_targets "$all" || exit 1
}

policy_json() { # $1 the run's name, $2 its addresses (as norm_targets prints them): the run's NetworkPolicy
  local a to="" run="${GATE_RUN:-}"
  run="${run//[^0-9A-Za-z._-]/}"
  for a in ${2//,/ }; do to="$to${to:+, }{\"ipBlock\": {\"cidr\": \"$a/32\"}}"; done
  printf '{"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",\n'
  printf ' "metadata": {"name": "%s", "namespace": "%s", "labels": {"app.kubernetes.io/managed-by": "gate-parent-job", "openova.io/gate-run": "%s"}},\n' "$1" "$NS" "${run:-none}"
  printf ' "spec": {"podSelector": {"matchLabels": {"batch.kubernetes.io/job-name": "%s"}}, "policyTypes": ["Egress"],\n' "$1"
  printf '  "egress": [{"to": [%s], "ports": [{"protocol": "TCP", "port": 6443}, {"protocol": "TCP", "port": 443}, {"protocol": "UDP", "port": 53}, {"protocol": "TCP", "port": 53}, {"protocol": "TCP", "port": 80}, {"protocol": "TCP", "port": 8080}, {"protocol": "TCP", "port": 8081}, {"protocol": "TCP", "port": 8082}, {"protocol": "TCP", "port": 8443}, {"protocol": "TCP", "port": 8444}, {"protocol": "TCP", "port": 8445}]}]}}\n' "$to"
}

cmd_policy() {
  [ $# = 2 ] && [[ "$1" =~ ^gate-[a-z0-9-]{1,58}$ ]] || usage
  local t
  t="$(norm_targets "$2")" || exit 2
  policy_json "$1" "$t"
}

# ---------------------------------------------------------------- recipes
HISTORY_COMMITS=4000 HISTORY_DEPLOYS=30 # what R20 of e2e/gate/operations/delivery.spec.ts (FND-G21) reads

recipe_job() { # $1 the suite image by digest
  cat <<EOF
# The Job image of the gate (generated by scripts/gate-parent-job.sh, recipe $VERSION): the suite
# image of the commit under test, by digest, and that commit's files at /opt/candidate, the
# repository root that a run in cloud reads (the scripts and tables its checks run and read).
# /opt/candidate/.git names that commit in HEAD and holds its newest commits (history_of), no whole tree.
FROM $1
USER 0:0
RUN apk add --no-cache git py3-yaml jq curl openssl
COPY --chown=65534:65534 candidate /opt/candidate
USER 65534:65534
WORKDIR /opt/candidate
RUN test "\$(git rev-parse HEAD)" = "\$SUITE_GIT_SHA" && git log -n $HISTORY_COMMITS --format=%H > /dev/null && test -x /usr/local/bin/sovereign-acceptance && kubectl version --client >/dev/null && python3 -c 'import yaml'
EOF
}

recipe_probe() {
  cat <<EOF
# The probe image of the gate (generated by scripts/gate-parent-job.sh, recipe $VERSION): the
# Playwright image by digest and the playwright package of the same release, for the browser probe
# of gate check FND-G07 (scripts/sso-zero-click-probe.mjs, delivered in the Secret of the run).
FROM $PLAYWRIGHT_BASE
ENV PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1
RUN mkdir -p /opt/probe && cd /opt/probe && printf '{"private": true}\n' > package.json \\
 && npm install --no-audit --no-fund playwright@$PLAYWRIGHT_VERSION \\
 && node -e 'const fs = require("fs"); const p = require("playwright").chromium.executablePath(); if (!fs.existsSync(p)) { console.error("no Chromium at " + p); process.exit(1); } console.log(p)' \\
 && chmod -R a+rX /opt/probe
USER 65534:65534
EOF
}

recipe_browser() { # $1 the Job image by digest
  cat <<EOF
# The browser image of the gate (generated by scripts/gate-parent-job.sh, recipe $VERSION): the Playwright image by
# digest of the release the console's lock file pins, with kubectl, the manifest and the commit's files of the Job
# image, and the harness's packages.
FROM $1 AS job
FROM $BROWSER_BASE
COPY --from=job /usr/local/bin/kubectl /usr/local/bin/kubectl
COPY --from=job /opt/conformance/gates.json /opt/conformance/gates.json
COPY --from=job --chown=65534:65534 /opt/candidate /opt/candidate
ENV PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1
WORKDIR /opt/candidate/$HARNESS_DIR
RUN npm ci --no-audit --no-fund \\
 && node -e 'process.exit(require("fs").existsSync(require("@playwright/test").chromium.executablePath()) ? 0 : 1)' \\
 && GATE_FQDN=gate.invalid GATE_RUN_IN=cloud GATE_MANIFEST=/opt/conformance/gates.json GATE_RESULTS=/var/tmp/r GATE_OUTPUT=/var/tmp/o npx playwright test -c e2e/gate/playwright.config.ts --list > /dev/null
USER 65534:65534
RUN git log -n $HISTORY_COMMITS --format=%H > /dev/null
EOF
}

recipe_hash() { # $1 job, probe or browser: the first 12 hex of the recipe's SHA-256
  case "$1" in job) recipe_job BASE ;; browser) recipe_browser BASE ;; *) recipe_probe ;; esac | sha256sum | cut -c1-12
}

cmd_recipe() {
  case "${1:-}" in
    job) [ -n "${2:-}" ] || usage; recipe_job "$2" ;;
    probe) recipe_probe ;;
    browser) [ -n "${2:-}" ] || usage; recipe_browser "$2" ;;
    *) usage ;;
  esac
}

# ---------------------------------------------------------------- images
registry_json() { # $1 tag, $2 Manifest or Image: what the registry holds of it, as JSON; the one place that asks it
  docker buildx imagetools inspect "$1" --format "{{json .$2}}" 2> /dev/null
}
existing_digest() { # $1 tag: prints sha256:<hex> when the tag exists as one manifest
  registry_json "$1" Manifest | python3 -c '
import json, sys
try:
    m = json.load(sys.stdin)
except ValueError:
    sys.exit(1)
d, t = m.get("digest", ""), m.get("mediaType", "")
ok = t.endswith("manifest.v2+json") or t.endswith("image.manifest.v1+json")
sys.exit(0 if ok and print(d) is None and d.startswith("sha256:") else 1)'
}

# A run may hold an image for as long as it lasts, and prune-images of another run knows nothing of it. So the two ages are
# apart: a run takes no image older than the first, and none is deleted before the second. The days between them are longer
# than any run. build_push writes the time into the image; an image without it is as an old one.
IMAGE_REUSE_DAYS=20 IMAGE_PRUNE_DAYS=30
young_digest() { # $1 tag: prints its digest when the image was built in the last $IMAGE_REUSE_DAYS days
  registry_json "$1" Image | jq -e --argjson days "$IMAGE_REUSE_DAYS" \
    '.config.Labels["org.opencontainers.image.created"] | fromdateiso8601 > now - $days * 86400' > /dev/null 2>&1 && existing_digest "$1"
}

build_push() { # $1 tag, $2 Containerfile, $3 context, more: extra flags; prints the digest
  local tag="$1" file="$2" ctx="$3" meta
  shift 3
  meta="$(mktemp)"
  docker buildx build --builder gate-parent-job --platform linux/amd64 --provenance=false --sbom=false \
    --label org.opencontainers.image.source=https://github.com/openova-io/openova \
    --label "org.opencontainers.image.created=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    -f "$file" -t "$tag" --push --metadata-file "$meta" "$@" "$ctx" >&2 || { rm -f "$meta"; return 1; }
  python3 -c 'import json, sys; d = json.load(open(sys.argv[1])).get("containerimage.digest", ""); print(d); sys.exit(0 if d.startswith("sha256:") else 1)' "$meta"
  local rc=$?; rm -f "$meta"; return $rc
}

# history_of <repository> <commit> <git folder>: writes the history that FND-G21 reads into the git folder
# of the images: the newest $HISTORY_COMMITS commits, and of the newest $HISTORY_DEPLOYS deploy commits among
# them the files and folders each one changed, before and after. A shallow history: the parents that lie
# outside the commits are its edge, present and named in the file shallow, so git walks it without an error.
history_of() {
  local repo="$1" commit="$2" to="$3" t c parents
  [ "$(git -C "$repo" rev-parse --is-shallow-repository)" = false ] || { echo "gate-parent-job: $repo holds no whole history" >&2; return 1; }
  t="$(mktemp -d)" && mkdir -p "$to/objects/pack" || return 1
  git -C "$repo" log --format='%H %P' -n "$HISTORY_COMMITS" "$commit" > "$t/commits" \
    && git -C "$repo" log --format='%H %s' -n "$HISTORY_COMMITS" "$commit" > "$t/subjects" || return 1
  awk '{in_set[$1] = 1; for (i = 2; i <= NF; i++) parent[$i] = 1} END {for (p in parent) if (!(p in in_set)) print p}' "$t/commits" > "$t/edge"
  { cut -d' ' -f1 "$t/commits"; cat "$t/edge"; } > "$t/objects"
  for c in $(awk -v most="$HISTORY_DEPLOYS" '/ deploy(\(|:)/ && n++ < most {print $1}' "$t/subjects"); do
    parents="$(git -C "$repo" rev-parse "$c^@")" || return 1
    # shellcheck disable=SC2086 # one word a parent
    git -C "$repo" show -s --format=%T "$c" $parents >> "$t/objects" && git -C "$repo" diff-tree -r -t -m --root "$c" > "$t/diff" || return 1
    awk '/^:/ {if ($1 != ":160000" && $3 !~ /^0+$/) print $3; if ($2 != "160000" && $4 !~ /^0+$/) print $4}' "$t/diff" >> "$t/objects"
  done
  sort -u "$t/objects" | git -C "$repo" pack-objects -q "$(cd "$to" && pwd)/objects/pack/pack" > /dev/null || return 1
  [ ! -s "$t/edge" ] || cp "$t/edge" "$to/shallow"
  rm -rf "$t"
}

# stale_images <commit>: stdin the versions of the image repository (gh api; one or more JSON lists), prints the
# ids of those to delete, the oldest first and at most 100. The repository also holds images that are not the
# gate's: a version goes only when it has tags, every one of them is a tag cmd_image gives, none belongs to
# <commit> or is the present probe image, and it is older than $IMAGE_PRUNE_DAYS days. A deleted image that a later
# run needs is built again.
stale_images() {
  jq -rs --argjson days "$IMAGE_PRUNE_DAYS" --arg commit "$1" --arg probe "gate-probe-$(recipe_hash probe)" '
    [.[][] | (.metadata.container.tags // []) as $tags
      | select(($tags | length) > 0 and ($tags | all(test("^gate-((suite|job|browser)-[0-9a-f]{40}(-[0-9a-f]{12})?|probe-[0-9a-f]{12})$"))))
      | select($tags | all(. != $probe and (contains($commit) | not)))
      | select((.created_at | fromdateiso8601) < now - $days * 86400)]
    | sort_by(.created_at) | .[:100][] | .id'
}

cmd_prune_images() {
  [ $# = 1 ] && [[ "$1" =~ ^[0-9a-f]{40}$ ]] || usage
  local path="${IMAGE_REPO#*/}" api list ids id n=0 left=0
  api="orgs/${path%%/*}/packages/container/$(printf '%s' "${path#*/}" | jq -sRr @uri)/versions"
  if ! list="$(gh api --paginate "$api?per_page=100")" || ! ids="$(stale_images "$1" <<< "$list")"; then
    echo "::warning::gate-parent-job: the old images of the gate could not be listed; none was deleted"
    return 0
  fi
  for id in $ids; do
    if gh api -X DELETE "$api/$id" > /dev/null; then n=$((n + 1)); else left=$((left + 1)); fi
  done
  echo "gate-parent-job: deleted $n old images of the gate"
  [ "$left" = 0 ] || echo "::warning::gate-parent-job: $left old images of the gate could not be deleted"
}

cmd_image() {
  local cand="" commit="" output=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --candidate) cand="$2"; shift 2 ;;
      --commit) commit="$2"; shift 2 ;;
      --output) output="$2"; shift 2 ;;
      *) usage ;;
    esac
  done
  [ -n "$cand" ] && [ -n "$output" ] && [[ "$commit" =~ ^[0-9a-f]{40}$ ]] || usage
  [ "$(git -C "$cand" rev-parse HEAD)" = "$commit" ] || die "the checkout $cand is not at the commit $commit"
  [ -n "${GH_TOKEN:-}" ] && [ -n "${GITHUB_ACTOR:-}" ] || die "GH_TOKEN and GITHUB_ACTOR are needed to push the images"
  printf '%s' "$GH_TOKEN" | docker login "${IMAGE_REPO%%/*}" -u "$GITHUB_ACTOR" --password-stdin >&2 || die "docker login failed"
  docker buildx inspect gate-parent-job >/dev/null 2>&1 || docker buildx create --name gate-parent-job --driver docker-container >&2 \
    || die "the builder could not be created"
  local work probe job suite="" browser="" jtag ptag btag d
  work="$(mktemp -d)"
  ptag="$IMAGE_REPO:gate-probe-$(recipe_hash probe)"
  if d="$(young_digest "$ptag")"; then
    echo "gate-parent-job: the probe image exists: $ptag" >&2
  else
    recipe_probe > "$work/probe.Containerfile"
    mkdir -p "$work/probe"
    d="$(build_push "$ptag" "$work/probe.Containerfile" "$work/probe")" || die "the probe image could not be built and pushed"
  fi
  probe="$IMAGE_REPO@$d"
  jtag="$IMAGE_REPO:gate-job-$commit-$(recipe_hash job)"
  if d="$(young_digest "$jtag")"; then
    echo "gate-parent-job: the Job image of $commit exists: $jtag" >&2
  else
    # The suite image, as .github/workflows/build-conformance.yaml builds it.
    local ctx="$work/suite"
    mkdir -p "$ctx/scripts"
    (cd "$cand/tests/acceptance/sovereign" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' \
      -o "$ctx/sovereign-acceptance" ./cmd/sovereign-acceptance) || die "the suite could not be built"
    cp "$cand/scripts/check-live-nodeports.sh" "$ctx/scripts/check-live-nodeports.sh"
    (cd "$cand" && python3 scripts/acceptance-gate.py export) > "$ctx/gates.json" || die "the manifest could not be exported"
    d="$(build_push "$IMAGE_REPO:gate-suite-$commit" "$cand/tests/acceptance/sovereign/Containerfile" "$ctx" \
      --build-arg "SUITE_GIT_SHA=$commit" --label "org.opencontainers.image.revision=$commit" \
      --label org.opencontainers.image.title=conformance)" || die "the suite image could not be built and pushed"
    suite="$IMAGE_REPO@$d"
    # The Job image: the suite image by digest and the commit's files without media files.
    mkdir -p "$work/job/candidate/.git/refs"
    history_of "$cand" "$commit" "$work/job/candidate/.git" || die "the history of $commit could not be written"
    git -C "$cand" archive --format=tar "$commit" -- . \
      ':(exclude,glob)**/*.png' ':(exclude,glob)**/*.jpg' ':(exclude,glob)**/*.jpeg' ':(exclude,glob)**/*.gif' \
      ':(exclude,glob)**/*.webp' ':(exclude,glob)**/*.mp4' ':(exclude,glob)**/*.webm' ':(exclude,glob)**/*.mov' \
      ':(exclude,glob)**/*.pdf' ':(exclude,glob)**/*.pptx' ':(exclude,glob)**/*.docx' ':(exclude,glob)**/*.xlsx' \
      ':(exclude,glob)**/*.zip' | tar -x -C "$work/job/candidate" || die "the files of $commit could not be written"
    printf '%s\n' "$commit" > "$work/job/candidate/.git/HEAD"
    recipe_job "$suite" > "$work/job/Containerfile"
    d="$(build_push "$jtag" "$work/job/Containerfile" "$work/job" --label "org.opencontainers.image.revision=$commit")" \
      || die "the Job image could not be built and pushed"
  fi
  job="$IMAGE_REPO@$d"
  if [ -f "$cand/$HARNESS_DIR/e2e/gate/checks.ts" ]; then
    btag="$IMAGE_REPO:gate-browser-$commit-$(recipe_hash browser)"
    if d="$(young_digest "$btag")"; then
      echo "gate-parent-job: the browser image of this commit exists: $d" >&2
      browser="$IMAGE_REPO@$d"
    else
      recipe_browser "$job" > "$work/browser.Containerfile"
      mkdir -p "$work/browser"
      if d="$(build_push "$btag" "$work/browser.Containerfile" "$work/browser" --label "org.opencontainers.image.revision=$commit")"; then
        browser="$IMAGE_REPO@$d"
      else
        echo "::warning::gate-parent-job: the browser image could not be built; the browser checks of this run are recorded as not run" >&2
      fi
    fi
  fi
  rm -rf "$work"
  { echo "job=$job"; echo "probe=$probe"; [ -z "$suite" ] || echo "suite=$suite"; [ -z "$browser" ] || echo "browser=$browser"; } > "$output"
  cat "$output"
}

# ---------------------------------------------------------------- resources
# resources_json: RESOURCES_DEFAULT with GATE_RESOURCES over it, as JSON {container: {requests|limits:
# {cpu, memory}}} and, under "amount", the same in millicores and bytes. Exit 2 when a value is not
# valid: an unknown key, a key named twice, a quantity not of its resource's form or not above 0, a
# request above its limit.
resources_json() {
  python3 - "$RESOURCES_DEFAULT" "${GATE_RESOURCES:-}" <<'PY'
import json, re, sys
def bad(msg):
    print("gate-parent-job: GATE_RESOURCES: " + msg, file=sys.stderr); sys.exit(2)
def parse(text):
    out = {}
    for item in (x for x in re.split(r"[\s,]+", text) if x):
        key, eq, value = item.partition("=")
        p = key.split(".")
        if not eq or len(p) != 3 or p[0] not in ("gate", "probe", "browser") or p[1] not in ("requests", "limits") or p[2] not in ("cpu", "memory"):
            bad("'%s' is not <gate|probe|browser>.<requests|limits>.<cpu|memory>=<quantity>" % item)
        if key in out:
            bad("%s is named twice" % key)
        out[key] = value
    return out
def amount(key, value):  # millicores or bytes, or None when the quantity is not of the resource's form
    if key.endswith(".cpu"):
        m = re.fullmatch(r"([0-9]{1,6})m|([0-9]{1,3})(?:\.([0-9]{1,3}))?", value)
        if not m:
            return None
        return int(m.group(1)) if m.group(1) else int(m.group(2)) * 1000 + int((m.group(3) or "").ljust(3, "0"))
    m = re.fullmatch(r"([0-9]{1,7})(Ki|Mi|Gi)", value)
    return int(m.group(1)) << {"Ki": 10, "Mi": 20, "Gi": 30}[m.group(2)] if m else None
values = parse(sys.argv[1])
values.update(parse(sys.argv[2]))
res, amt = {}, {}
for key, value in sorted(values.items()):
    a = amount(key, value)
    if not a:
        bad("%s=%s is not a %s above 0" % (key, value, "CPU in m or cores" if key.endswith(".cpu") else "memory in Ki, Mi or Gi"))
    c, kind, r = key.split(".")
    res.setdefault(c, {}).setdefault(kind, {})[r] = value
    amt.setdefault(c, {}).setdefault(kind, {})[r] = a
for c in sorted(amt):
    for r in ("cpu", "memory"):
        if amt[c]["requests"][r] > amt[c]["limits"][r]:
            bad("%s.requests.%s=%s is above its limit %s" % (c, r, res[c]["requests"][r], res[c]["limits"][r]))
res["amount"] = amt
print(json.dumps(res, sort_keys=True))
PY
}

# ---------------------------------------------------------------- manifests
# browser_manifests OUTDIR: the files of a browser Job, narrowed. Its harness runs the code of the commit under test, so the
# container browser gets the values the harness reads and no other input of the run, and the Secret holds no tool and no
# owner session: the Job makes its own users. The deadline: 30 minutes to start, 5 to make the users, 150 for the harness, 10
# to delete the users and print the files. A Job that is stopped still deletes its users: the default grace of 30 s cuts that.
browser_manifests() {
  local job="$1/job.json" secret="${GATE_LOGIN_DIR:-$1}/secret.json" life=11700
  jq '.data |= with_entries(select(.key | IN("gate-parent-job.sh", "ka", "kb")))' "$secret" > "$secret.new" && mv "$secret.new" "$secret" \
    && jq --argjson life "$life" '.spec.activeDeadlineSeconds = $life | .spec.template.spec |= (.terminationGracePeriodSeconds = 600
      | (.containers[] | select(.name == "browser").env) |= map(select(.name | IN("ENV_LABEL", "GATE_BROWSER_CHECKS", "GITHUB_ACTIONS",
        "GITHUB_RUN_ID", "HOME", "TMPDIR"))))' "$job" > "$job.new" && mv "$job.new" "$job" && printf '%s\n' "$life" > "$1/deadline"
}

# A runner that is stopped between two creates must leave nothing that waits for it, and the gate may only create and
# delete on the parent. So every object has its end from the start:
#   the Pod   holds its network back until the NetworkPolicy stands, and that one belongs to the Pod: the containers of the
#             gate may start only after the last object, the Secret of the run. A Secret that is not there keeps a Pod waiting
#             until the Job's deadline (almost 18 hours in the mode live), so it is optional and an init container waits for it instead,
#             INPUT_SECONDS at most, and copies it into the memory of the Pod. A copy: the files of an optional Secret
#             vanish with the Secret, and the gate still deletes its users when the Secret is gone.
#   the pull Secret   must be there before the Pod, or its images are never pulled. It belongs to a Job of the same name
#             that starts no Pod and ends after LEASE_SECONDS: by then every image is pulled or the run has given up.
INPUT_SECONDS=600 LEASE_SECONDS=3600
WAIT_FOR_INPUTS='trap "exit 143" TERM
until [ -e "$1/..data/gate-parent-job.sh" ]; do
  [ "$SECONDS" -lt "$3" ] || { echo "the Secret of the run did not come within $3 seconds: its runner was stopped"; exit 1; }
  sleep 2 & wait "$!"
done
umask 077
for f in "$1"/..data/*; do
  if [ "${f##*/}" = "${5:-}" ]; then gzip -dc < "$f" > "$4/${5%.gz}" || exit 1; continue; fi
  cp -L "$f" "$2/" || exit 1
done'
bounded_manifests() { # OUTDIR
  local job="$1/job.json"
  jq --arg wait "$WAIT_FOR_INPUTS" --arg seconds "$INPUT_SECONDS" '.spec.template.spec |= (.containers[0] as $gate
      | .volumes |= map(if .name == "run" then {name: "inputs", secret: (.secret + {optional: true})}, {name: "run", emptyDir: {medium: "Memory", sizeLimit: "4Mi"}} else . end)
      | .initContainers = [($gate | {image, imagePullPolicy, securityContext, resources}) + {name: "inputs",
          command: ["/bin/bash", "-c", $wait, "inputs", "/run/gate-inputs", "/run/gate-secret", $seconds],
          volumeMounts: [{name: "inputs", mountPath: "/run/gate-inputs", readOnly: true}, {name: "run", mountPath: "/run/gate-secret"}]}])' \
    "$job" > "$job.new" && mv "$job.new" "$job" || return 1
  [ ! -s "${GATE_LOGIN_DIR:-$1}/pull.json" ] || jq --argjson life "$LEASE_SECONDS" '.metadata.name += "-pull" | .spec = {parallelism: 0, backoffLimit: 0,
      activeDeadlineSeconds: $life, ttlSecondsAfterFinished: 60, template: {metadata: .spec.template.metadata, spec: (.spec.template.spec
        | {restartPolicy, automountServiceAccountToken, enableServiceLinks, securityContext, containers: [.initContainers[0] | del(.volumeMounts) | .command = ["/bin/true"]]})}}' \
    "$job" > "$1/pull-job.json"
}

# live_manifests OUTDIR LIST, after bounded_manifests: hands the list of the cloud keys to the container gate of a live Job,
# where the suite reads it, and to no other. The list is one key of the Secret of the run, which the init container alone
# mounts: it unpacks that key to a folder of its own in the memory of the Pod, which the container gate alone mounts beside
# it, and copies every other key to the one that all share. Without a list the files stay as they are. The list travels
# packed and in files only, for it grows with every reading: an argument and a variable end at 128 KiB, and a Secret at 1 MiB
# with everything in it. A list that does not fit even so stops the run here, with a sentence.
SECRET_BYTES=1048576
live_manifests() {
  local job="$1/job.json" secret="${GATE_LOGIN_DIR:-$1}/secret.json" room
  [ -n "$2" ] || return 0
  [ -s "$2" ] || { echo "gate-parent-job: ACCEPT_CLOUD_KEY_LIST names no file with a list" >&2; return 1; }
  room="$(( $(stat -c %s "$2") / 1048576 + 2 ))Mi"
  gzip -nc < "$2" > "$secret.list" && base64 -w0 < "$secret.list" > "$secret.b64" \
    && jq --rawfile l "$secret.b64" --arg k "$CLOUD_KEYS_FILE.gz" '.data[$k] = $l' "$secret" > "$secret.new" && mv "$secret.new" "$secret" || return 1
  rm -f "$secret.list" "$secret.b64"
  jq -e --argjson most "$SECRET_BYTES" '[.data[] | length * 3 / 4] | add <= $most' "$secret" > /dev/null \
    || { echo "gate-parent-job: the list of the cloud keys is too long for the Secret of the run, which holds 1 MiB" >&2; return 1; }
  jq --arg k "$CLOUD_KEYS_FILE.gz" --arg d "$CLOUD_KEYS_MOUNT" --arg room "$room" '.spec.template.spec |= ({name: "cloud-keys", mountPath: $d} as $mount
        | .volumes += [{name: "cloud-keys", emptyDir: {medium: "Memory", sizeLimit: $room}}]
        | .initContainers[0] |= (.command += [$d, $k] | .volumeMounts += [$mount])
        | (.containers[] | select(.name == "gate").volumeMounts) += [$mount + {readOnly: true}])' \
      "$job" > "$job.new" && mv "$job.new" "$job"
}

# manifests MODE NAME JOB_IMAGE PROBE_IMAGE OUTDIR: writes secret.json, pull.json and pull-job.json (when a pull
# credential is set), job.json and resources (one line: what the Pod requests and its limits). Only
# secret.json and pull.json hold a credential; they are written to GATE_LOGIN_DIR (default OUTDIR)
# with mode 600 and removed by the caller once created. Exit 2 when GATE_RESOURCES is not valid. The
# deadline of a live Job is 320 minutes as before plus 750 for the worst case of the child walk
# (SOV-G15), 10 minutes under the timeout of the job live of foundation-gate.yaml.
manifests() {
  local res keys="${ACCEPT_CLOUD_KEY_LIST:-}"
  res="$(resources_json)" || return 2
  ( umask 077
    unset ACCEPT_CLOUD_KEY_LIST # a path of this machine: no container gets it by its name
    python3 - "$@" "$SELF" "$TOOLS" "$res" <<'PY'
import base64, json, os, re, sys
mode, name, job_image, probe_image, out, self_path, tools, res = sys.argv[1:9]
res = json.loads(res)
labels = {"app.kubernetes.io/managed-by": "gate-parent-job",
          "openova.io/gate-run": re.sub(r"[^0-9A-Za-z._-]", "", os.environ.get("GATE_RUN", "")) or "none",
          "openova.io/gate-mode": mode}
def b64(data):
    return base64.b64encode(data).decode()
def read(path):
    with open(path, "rb") as f:
        return f.read()
data = {"ka": b64(read(os.environ["GATE_KUBECONFIG_A"])), "kb": b64(read(os.environ["GATE_KUBECONFIG_B"])),
        "gate-parent-job.sh": b64(read(self_path))}
for tool in ("gate-outside-dial.py", "standing-gate.py", "standing-update.sh", "sso-zero-click-probe.mjs"):
    data[tool] = b64(read(os.path.join(tools, "scripts", tool)))
sess = os.environ.get("GATE_SESSION_FILE", "")
data["session"] = b64(read(sess).strip()) if sess and os.path.isfile(sess) else ""
secret = {"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
          "metadata": {"name": name, "namespace": "acceptance-gate", "labels": labels}, "data": data}
logins, pull_name = os.environ.get("GATE_LOGIN_DIR") or out, ""
json.dump(secret, open(os.path.join(logins, "secret.json"), "w"))
user, token = os.environ.get("GATE_PULL_USER", ""), os.environ.get("GATE_PULL_TOKEN", "")
if user and token:
    pull_name = name + "-pull"
    host = job_image.split("/")[0]
    cfg = {"auths": {host: {"username": user, "password": token, "auth": b64((user + ":" + token).encode())}}}
    pull = {"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/dockerconfigjson",
            "metadata": {"name": pull_name, "namespace": "acceptance-gate", "labels": labels},
            "data": {".dockerconfigjson": b64(json.dumps(cfg).encode())}}
    json.dump(pull, open(os.path.join(logins, "pull.json"), "w"))
paths = {"ACCEPT_KUBECONFIG_A", "ACCEPT_KUBECONFIG_B", "ACCEPT_MANIFEST", "ACCEPT_REPO_ROOT", "ACCEPT_RECORD_DIR"}
fixed = ["ENV_LABEL", "GATE_RUN", "CANDIDATE_COMMIT", "CANDIDATE_ID", "GITHUB_ACTIONS", "GITHUB_WORKFLOW_REF", "GITHUB_RUN_ID",
         "GITHUB_RUN_ATTEMPT", "GATE_DISCOVERY", "GATE_BROWSER_CHECKS"]
names = fixed + sorted(k for k in os.environ if k.startswith("ACCEPT_") and k not in paths)
env = [{"name": k, "value": os.environ[k]} for k in names if k in os.environ]
env += [{"name": "HOME", "value": "/scratch/home"}, {"name": "TMPDIR", "value": "/scratch/tmp"}]
restricted = {"allowPrivilegeEscalation": False, "capabilities": {"drop": ["ALL"]}, "runAsNonRoot": True}
mounts = [{"name": "run", "mountPath": "/run/gate-secret", "readOnly": True},
          {"name": "shared", "mountPath": "/shared"}, {"name": "scratch", "mountPath": "/scratch"}]
containers = [{"name": "gate", "image": job_image, "imagePullPolicy": "IfNotPresent",
               "command": ["/bin/bash", "/run/gate-secret/gate-parent-job.sh", "inner", mode],
               "env": env, "securityContext": restricted, "volumeMounts": mounts,
               "resources": {k: dict(res["gate"][k]) for k in ("requests", "limits")}}]
volumes = [{"name": "run", "secret": {"secretName": name, "defaultMode": 0o440}},
           {"name": "shared", "emptyDir": {"medium": "Memory", "sizeLimit": "16Mi"}},
           {"name": "scratch", "emptyDir": {"sizeLimit": "4Gi"}}]
if second := {"live": "probe", "browser": "browser"}.get(mode):
    containers.append({"name": second, "image": probe_image, "imagePullPolicy": "IfNotPresent",
                       "command": ["/bin/bash", "/run/gate-secret/gate-parent-job.sh", second],
                       "env": env, "securityContext": restricted,
                       "volumeMounts": mounts + [{"name": "shm", "mountPath": "/dev/shm"}],
                       "resources": {k: dict(res[second][k]) for k in ("requests", "limits")}})
    volumes.append({"name": "shm", "emptyDir": {"medium": "Memory", "sizeLimit": {"probe": "256Mi", "browser": "1Gi"}[second]}})
def total(kind):
    names = [c["name"] for c in containers]
    cpu = sum(res["amount"][n][kind]["cpu"] for n in names)
    mem = sum(res["amount"][n][kind]["memory"] for n in names)
    each = ", ".join("%s %s CPU %s" % (n, res[n][kind]["cpu"], res[n][kind]["memory"]) for n in names)
    return "%dm CPU and %dMi (%s)" % (cpu, mem >> 20, each)
open(os.path.join(out, "resources"), "w").write("its Pod requests %s; limits %s\n" % (total("requests"), total("limits")))
deadline ={"addresses": 900, "regions": 9000, "live": 64200, "update": 19200, "browser": 10200}[mode]
pod = {"restartPolicy": "Never", "automountServiceAccountToken": False, "enableServiceLinks": False,
       "securityContext": {"runAsNonRoot": True, "runAsUser": 65534, "runAsGroup": 65534, "fsGroup": 65534,
                           "seccompProfile": {"type": "RuntimeDefault"}},
       "containers": containers, "volumes": volumes}
if pull_name:
    pod["imagePullSecrets"] = [{"name": pull_name}]
job = {"apiVersion": "batch/v1", "kind": "Job",
       "metadata": {"name": name, "namespace": "acceptance-gate", "labels": labels},
       "spec": {"backoffLimit": 0, "activeDeadlineSeconds": deadline, "ttlSecondsAfterFinished": 3600,
                "template": {"metadata": {"labels": labels}, "spec": pod}}}
json.dump(job, open(os.path.join(out, "job.json"), "w"), indent=1)
open(os.path.join(out, "secrets"), "w").write(name + ("\n" + pull_name if pull_name else "") + "\n")
open(os.path.join(out, "deadline"), "w").write("%d\n" % deadline)
PY
    [ "$?" = 0 ] && { [ "$1" != browser ] || browser_manifests "$5"; } && bounded_manifests "$5" \
      && { [ "$1" != live ] || live_manifests "$5" "$keys"; }
  )
}

# ---------------------------------------------------------------- reading the Job
job_state() { # prints running, succeeded or failed
  pk get job "$1" -o json | python3 -c '
import json, sys
s = json.load(sys.stdin).get("status", {})
failed = s.get("failed", 0) or any(c.get("type") == "Failed" and c.get("status") == "True" for c in s.get("conditions", []))
print("succeeded" if s.get("succeeded", 0) else "failed" if failed else "running")'
}

pod_view() { # the containers of the Job's Pod, read from their statuses, as one line:
  #   none                    no Pod yet
  #   ended [<name>:<state>]  the container gate has terminated (the others that have not, with their state)
  #   started                 every container runs or has ended
  #   stuck <why>             a container can never start (its configuration or image name is wrong)
  #   backoff <why>           the node cannot pull an image and is backing off
  #   waiting <why>           a container is still being created; when no container has a status and
  #                           the Pod is not scheduled, <why> ends with its phase and the reason of
  #                           its condition PodScheduled
  pk get pods -l "job-name=$1" -o json | python3 -c '
import json, sys
items = json.load(sys.stdin).get("items", [])
if not items:
    print("none"); sys.exit(0)
pod = items[0]
status = pod.get("status", {})
cs = {c.get("name"): c for k in ("initContainerStatuses", "containerStatuses") for c in status.get(k, []) or []}
names = [c.get("name") for k in ("initContainers", "containers") for c in pod.get("spec", {}).get(k, []) or []] or list(cs)
def state(n):
    return (cs.get(n) or {}).get("state", {}) or {}
def reason(n):
    s = state(n)
    return "running" if "running" in s else (s.get("waiting") or {}).get("reason") or "not created"
def why(n):
    m = " ".join(str((state(n).get("waiting") or {}).get("message", "")).split())[:300]
    return "%s:%s%s" % (n, reason(n), " (%s)" % m if m else "")
if "terminated" in state("gate") or status.get("phase") in ("Succeeded", "Failed"):
    print(" ".join(["ended"] + ["%s:%s" % (n, reason(n)) for n in names if "terminated" not in state(n)])); sys.exit(0)
waiting = [n for n in names if not ("running" in state(n) or "terminated" in state(n))]
if not waiting:
    print("started"); sys.exit(0)
rs = {reason(n) for n in waiting}
kind = ("stuck" if rs & {"CreateContainerConfigError", "CreateContainerError", "InvalidImageName", "ErrImageNeverPull"}
        else "backoff" if rs & {"ErrImagePull", "ImagePullBackOff"} else "waiting")
sched = next((c for c in status.get("conditions", []) or [] if c.get("type") == "PodScheduled"), {})
note = ""
if not cs and sched.get("status") != "True":
    m =" ".join(str(sched.get("message", "")).split())[:300]
    note = " (%s; not scheduled%s%s)" % (status.get("phase") or "no phase", ": " + str(sched["reason"]) if sched.get("reason") else "",
                                         ", " + m if m else "")
print(kind + " " + ",".join(why(n) for n in waiting) + note)'
}

view_filter() { # hides the file blocks from the streamed log
  awk '/^GATE-FILE-BEGIN /{h=1; print "[the Job prints the file " $2 "]"; fflush(); next} /^GATE-FILE-END /{h=0; next} !h {print; fflush()}'
}

parse_log() { # $1 the log of container gate, $2 the folder: files/, outputs, summary.md, errors
  python3 - "$1" "$2" <<'PY'
import base64, hashlib, os, re, sys
log, out = sys.argv[1], sys.argv[2]
os.makedirs(os.path.join(out, "files"), exist_ok=True)
outputs, summary, errors, bad, done = [], [], [], [], False
block = None
for raw in open(log, encoding="utf-8", errors="replace"):
    line = raw.rstrip("\n")
    if block is not None:
        if line == "GATE-FILE-END " + block[0]:
            name, want, parts = block
            block = None
            try:
                data = base64.b64decode("".join(parts), validate=True)
            except ValueError:
                bad.append("%s: not base64" % name); continue
            if hashlib.sha256(data).hexdigest() != want:
                bad.append("%s: the content differs from its SHA-256" % name); continue
            path = os.path.normpath(os.path.join(out, "files", name))
            if not path.startswith(os.path.join(out, "files") + os.sep):
                bad.append("%s: not a path inside the folder" % name); continue
            os.makedirs(os.path.dirname(path), exist_ok=True)
            open(path, "wb").write(data)
        else:
            block[2].append(line.strip())
        continue
    m = re.match(r"^GATE-FILE-BEGIN (\S+) ([0-9a-f]{64})$", line)
    if m:
        block = (m.group(1), m.group(2), []); continue
    if line.startswith("GATE-OUTPUT ") and "=" in line:
        outputs.append(line[len("GATE-OUTPUT "):])
    elif line.startswith("GATE-SUMMARY "):
        summary.append(line[len("GATE-SUMMARY "):])
    elif line.startswith("GATE-ERROR "):
        errors.append(line[len("GATE-ERROR "):])
    elif line == "GATE-DONE":
        done = True
if block is not None:
    bad.append("%s: the block has no end" % block[0])
open(os.path.join(out, "outputs"), "w").write("".join(o + "\n" for o in outputs))
open(os.path.join(out, "summary.md"), "w").write("".join(s + "\n" for s in summary))
open(os.path.join(out, "errors"), "w").write("".join(e + "\n" for e in errors))
for b in bad:
    print("gate-parent-job: a file of the Job did not arrive whole: " + b, file=sys.stderr)
if not done:
    print("gate-parent-job: the Job did not finish its work (no GATE-DONE line in its log)", file=sys.stderr)
sys.exit(0 if done and not bad else 1)
PY
}

cleanup_names() { # $1 the folder of the run
  local f="$1/name" name s rc=0 view policy="deleted its NetworkPolicy"
  [ -s "$f" ] || return 0
  name="$(cat "$f")"
  # A container gate that works, or may still start, needs its network to delete its users, whatever the other container
  # does. The NetworkPolicy belongs to that Pod (cmd_run), so Kubernetes removes it once the Pod is gone. Only without a
  # Pod, or once the container gate has ended, is it deleted here.
  view="$(pod_view "$name" 2> /dev/null)" || view=unread
  pk delete job "$name" --ignore-not-found --wait=false --cascade=background > /dev/null || rc=1
  [ ! -e "$1/pull-job.json" ] || pk delete job "$name-pull" --ignore-not-found --wait=false --cascade=background > /dev/null || rc=1
  if [ -s "$1/secrets" ]; then
    while read -r s; do
      [ -n "$s" ] || continue
      pk delete secret "$s" --ignore-not-found --wait=false > /dev/null || rc=1
    done < "$1/secrets"
  fi
  case "$view" in
    none | ended*) [ ! -e "$1/policy.json" ] || pk delete networkpolicy "$name" --ignore-not-found --wait=false > /dev/null || rc=1 ;;
    *) policy="its NetworkPolicy goes with its Pod" ;;
  esac
  [ "$rc" = 0 ] && echo "gate-parent-job: deleted the Job $name and its Secrets; $policy" >&2
  return $rc
}

cmd_cleanup() {
  [ "${1:-}" = --out ] && [ -n "${2:-}" ] || usage
  [ -r "${GATE_PARENT_KUBECONFIG:-}" ] || die "GATE_PARENT_KUBECONFIG is not a readable file"
  cleanup_names "$2"
}

cmd_run() {
  local mode="" jimg="" pimg="" bimg="" targets=""
  RUN_OUT=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --mode) mode="$2"; shift 2 ;;
      --out) RUN_OUT="$2"; shift 2 ;;
      --targets) targets="$2"; shift 2 ;;
      --job-image) jimg="$2"; shift 2 ;;
      --probe-image) pimg="$2"; shift 2 ;;
      --browser-image) bimg="$2"; shift 2 ;;
      *) usage ;;
    esac
  done
  case "$mode" in addresses | live | regions | update | browser) ;; *) echo "gate-parent-job: --mode must be addresses, live, regions, update or browser" >&2; exit 2 ;; esac
  [ -n "$RUN_OUT" ] || usage
  [[ "$jimg" =~ $DIGEST_RE ]] || { echo "gate-parent-job: --job-image must name a digest: <repository>@sha256:<64 hex>, not '$jimg'" >&2; exit 2; }
  if [ "$mode" = live ] && ! [[ "$pimg" =~ $DIGEST_RE ]]; then
    echo "gate-parent-job: --probe-image must name a digest: <repository>@sha256:<64 hex>, not '$pimg'" >&2; exit 2
  fi
  if [ "$mode" = browser ]; then
    if ! [[ "$bimg" =~ ^[^@[:space:]]+@sha256:[0-9a-f]{64}$ ]]; then echo "gate-parent-job: --mode browser needs --browser-image by digest" >&2; exit 2; fi
    if ! [[ "${GATE_BROWSER_CHECKS:-}" =~ ^[A-Z]{3}-G[0-9]+(\ [A-Z]{3}-G[0-9]+)*$ ]]; then echo "gate-parent-job: --mode browser needs GATE_BROWSER_CHECKS: check ids with one space between" >&2; exit 2; fi
    if ! [[ "${GATE_RUN:-}" =~ ^[0-9]+$ ]]; then echo "gate-parent-job: --mode browser needs the run id GATE_RUN" >&2; exit 2; fi
    pimg="$bimg"
  fi
  if [ "$mode" = update ] && { [ -z "${GATE_PULL_USER:-}" ] || [ -z "${GATE_PULL_TOKEN:-}" ] || ! [[ "${CANDIDATE_ID:-}" =~ ^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{7}$ ]]; }; then
    echo "gate-parent-job: --mode update needs CANDIDATE_ID (the id of rc/<id>), GATE_PULL_USER and GATE_PULL_TOKEN" >&2; exit 2
  fi
  targets="$(norm_targets "$targets")" || {
    echo "gate-parent-job: --targets must list the IPv4 addresses of the install under test (gate-parent-job.sh targets); the run does not start" >&2; exit 2; }
  resources_json > /dev/null || exit 2
  local v
  for v in GATE_PARENT_KUBECONFIG GATE_KUBECONFIG_A GATE_KUBECONFIG_B; do
    [ -r "${!v:-}" ] || die "$v is not a readable file"
  done
  mkdir -p "$RUN_OUT"
  RUN_LOGINS="${GATE_LOGIN_DIR:-$RUN_OUT}"
  local name
  name="gate-${GITHUB_RUN_ID:-0}-${GITHUB_RUN_ATTEMPT:-1}-$mode-$(od -An -N3 -tx1 /dev/urandom | tr -d ' \n')"
  printf '%s\n' "$name" > "$RUN_OUT/name"
  trap 'rm -f "$RUN_LOGINS/secret.json" "$RUN_LOGINS/secret.json.new" "$RUN_LOGINS/pull.json" "$RUN_LOGINS/pull.json.new"; cleanup_names "$RUN_OUT"' EXIT
  manifests "$mode" "$name" "$jimg" "${pimg:-none}" "$RUN_OUT" || die "the manifests could not be written"
  if [ "$mode" = update ]; then # the run's pull credential, as the key pull of the Secret of the run (FND-076)
    ( umask 077; jq --slurpfile p "$RUN_LOGINS/pull.json" '.data.pull = $p[0].data[".dockerconfigjson"]' "$RUN_LOGINS/secret.json" > "$RUN_LOGINS/secret.json.new" ) \
      && mv "$RUN_LOGINS/secret.json.new" "$RUN_LOGINS/secret.json" || die "the pull credential could not be added to the Secret of the run"
  fi
  own() { # $1 the file of an object, $2 the object it belongs to
    ( umask 077; jq --argjson o "$2" '.metadata.ownerReferences = [$o]' "$1" > "$1.new" ) && mv "$1.new" "$1" \
      || die "the owner of $(basename "$1" .json) could not be written"
  }
  job_owner() { pk get job "$1" -o json | jq -ce '{apiVersion: "batch/v1", kind: "Job", name: .metadata.name, uid: (.metadata.uid // error("no uid"))}'; }
  # Every object belongs to a Job that ends by itself (bounded_manifests), so a runner that is killed at any moment leaves
  # nothing: Kubernetes deletes a Job after it ended, and what it owns with it. The Pod starts no container of the gate
  # before the last object, its Secret, exists. The NetworkPolicy belongs to the Pod: it must outlive the Job while a
  # stopped Pod deletes its users.
  local created owner pod_owner="" i
  if [ -s "$RUN_LOGINS/pull.json" ]; then
    pk create -f "$RUN_OUT/pull-job.json" > /dev/null || die "the Job that owns the pull Secret could not be created"
    owner="$(job_owner "$name-pull")" || die "the Job that owns the pull Secret could not be read"
    own "$RUN_LOGINS/pull.json" "$owner"
    pk create -f "$RUN_LOGINS/pull.json" > /dev/null || die "the pull Secret of the run could not be created"
    rm -f "$RUN_LOGINS/pull.json"
  fi
  pk create -f "$RUN_OUT/job.json" > /dev/null || die "the Job could not be created"
  created="$(date +%s)"
  echo "gate-parent-job: created the Job $name in $NS on the parent; $(cat "$RUN_OUT/resources")" >&2
  owner="$(job_owner "$name")" || die "the Job could not be read"
  for ((i = 0; i < 30; i++)); do
    pod_owner="$(pk get pods -l "job-name=$name" -o json \
      | jq -ce '.items[0].metadata | {apiVersion: "v1", kind: "Pod", name: .name, uid: (.uid // error("no uid"))}' 2> /dev/null)" && break
    pod_owner=""
    sleep "${GATE_OWNER_SECONDS:-2}"
  done
  policy_json "$name" "$targets" > "$RUN_OUT/policy.json"
  own "$RUN_OUT/policy.json" "${pod_owner:-$owner}"
  own "$RUN_LOGINS/secret.json" "$owner"
  pk create -f "$RUN_OUT/policy.json" > /dev/null \
    || die "the NetworkPolicy of the run could not be created: the Role of the gate needs create, get and delete on networkpolicies (scripts/gate-parent-access.yaml)"
  echo "gate-parent-job: created the NetworkPolicy $name: the Pods of the Job may reach TCP 6443, 443, 80, 8080 to 8082 and 8443 to 8445 and UDP and TCP 53 of $targets and nothing else but DNS" >&2
  pk create -f "$RUN_LOGINS/secret.json" > /dev/null || die "the Secret of the run could not be created"
  rm -f "$RUN_LOGINS/secret.json"
  # 1. Every container starts: the node pulls the images. A container that can never start ends the run at
  #    once; an image the node cannot pull ends it after GATE_PULL_MINUTES of back-off; the container gate
  #    ending first goes straight to its log.
  local start_deadline=$(( created + ${GATE_START_MINUTES:-30} * 60 )) st last="" pull_since="" said=0
  while :; do
    st="$(pod_view "$name")" || die "the Pod of the Job could not be read"
    case "$st" in
      "ended gate:PodInitializing"*) die "the Pod of the Job ended before its container gate started: the Secret of the run did not reach it within $INPUT_SECONDS seconds, or the node ended it" ;;
      started | ended*) break ;;
      stuck*) die "the Pod of the Job cannot start: ${st#stuck }" ;;
      backoff*)
        [ -n "$pull_since" ] || pull_since="$(date +%s)"
        [ "$(( $(date +%s) - pull_since ))" -ge "$(( ${GATE_PULL_MINUTES:-5} * 60 ))" ] \
          && die "the node could not pull an image of the Job for ${GATE_PULL_MINUTES:-5} minutes: ${st#backoff }" ;;
      *) pull_since="" ;;
    esac
    if [ "$st" != "$last" ] || [ $(( $(date +%s) - said )) -ge 50 ]; then
      echo "gate-parent-job: the Pod of the Job: $st" >&2; said="$(date +%s)"
    fi
    last="$st"
    [ "$(date +%s)" -ge "$start_deadline" ] && die "the Pod of the Job did not start within ${GATE_START_MINUTES:-30} minutes; last: $st"
    sleep "${GATE_POLL_SECONDS:-10}"
  done
  # 2. Stream the log until the Job has ended. A dropped stream is followed again from shortly before. After
  #    each pass the containers are read: once the container gate has ended its log holds everything, so a
  #    probe that hangs or never started does not hold the run. The wait ends at the latest
  #    GATE_FOLLOW_GRACE_SECONDS (default 300) after the Job's own deadline.
  local tok="" state since="" t_end n=0 view follow_end
  follow_end=$(( created + $(cat "$RUN_OUT/deadline") + ${GATE_FOLLOW_GRACE_SECONDS:-300} ))
  if [ "${GITHUB_ACTIONS:-}" = true ]; then tok="$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"; echo "::stop-commands::$tok"; fi
  while :; do
    state="$(job_state "$name")" || state=unknown
    [ "$state" = succeeded ] || [ "$state" = failed ] && break
    n=$((n + 1))
    [ "$n" -gt "${GATE_FOLLOW_MAX:-500}" ] && { state="not ended after ${GATE_FOLLOW_MAX:-500} follows of its log"; break; }
    kubectl --kubeconfig "$GATE_PARENT_KUBECONFIG" -n "$NS" logs -f "job/$name" -c gate ${since:+--since=${since}s} 2>/dev/null | view_filter | redact stream
    view="$(pod_view "$name")" || view="unread"
    case "$view" in
      ended*)
        state="$(job_state "$name")" || state=unknown
        if [ "$state" != succeeded ] && [ "$state" != failed ]; then
          view="${view#ended}"
          state="not ended: its container gate has ended${view:+ (still: ${view# })}"
        fi
        break ;;
      stuck* | backoff*) state="not ended: a container cannot run: ${view#* }"; break ;;
    esac
    [ "$(date +%s)" -ge "$follow_end" ] && { state="not ended $(( (follow_end - created) / 60 )) minutes after it was created"; break; }
    t_end="$(date +%s)"
    sleep "${GATE_POLL_SECONDS:-10}"
    since=$(( $(date +%s) - t_end + 5 ))
  done
  [ -n "$tok" ] && echo "::$tok::"
  case "$state" in
    succeeded | failed) echo "gate-parent-job: the Job ended: $state" >&2 ;;
    *) echo "gate-parent-job: the Job has $state; its log is read now and the Job is deleted" >&2 ;;
  esac
  # 3. The whole log, and the files the Job printed in it.
  pk logs "job/$name" -c gate > "$RUN_OUT/gate.log" || die "the log of the Job could not be read"
  [ "$mode" = live ] && { pk logs "job/$name" -c probe | redact > "$RUN_OUT/probe-container.log" || true; }
  [ "$mode" = browser ] && { pk logs "job/$name" -c browser | redact > "$RUN_OUT/browser-container.log" || true; }
  local parsed=0
  parse_log "$RUN_OUT/gate.log" "$RUN_OUT" || parsed=1
  # The raw log was needed for the check sums of the files in it; what stays on the machine is filtered.
  redact < "$RUN_OUT/gate.log" > "$RUN_OUT/gate.log.new" && mv "$RUN_OUT/gate.log.new" "$RUN_OUT/gate.log" || die "the log of the Job could not be filtered"
  [ "$parsed" = 0 ] || return 1
  [ -n "${GITHUB_STEP_SUMMARY:-}" ] && cat "$RUN_OUT/summary.md" >> "$GITHUB_STEP_SUMMARY"
  local e
  while IFS= read -r e; do [ -n "$e" ] && echo "::error::$e"; done < "$RUN_OUT/errors"
  return 0
}

# ---------------------------------------------------------------- in the Job: container gate
out() { echo "GATE-OUTPUT $*"; }
summ() { echo "GATE-SUMMARY $*"; }
emit_file() { # $1 the name in the folder of the run, $2 the file
  [ -f "$2" ] || return 0
  echo "GATE-FILE-BEGIN $1 $(sha256sum < "$2" | cut -c1-64)"
  base64 -w 76 < "$2"
  echo "GATE-FILE-END $1"
}

redact() { # stdin to stdout, the values of a session and of a credential blanked; $1 = json: valid JSON stays valid; stream: line by line
  # The one filter of everything that the browser harness writes and that leaves its Job or its machine: on a refused
  # request Playwright prints the request's headers, the console session among them, into its output and its files.
  # Blanked: the rest of a line after cookie:, set-cookie: and authorization:, the value of catalyst_session=, a bearer
  # token and anything shaped like a JWT. In JSON a value ends where its string ends. LC_ALL=C: a byte that is no
  # UTF-8 must not end a match early.
  local quote="\\\\*[\"']" rest='.*'
  local now=()
  [ "${1:-}" != stream ] || now=(-u)
  [ "${1:-}" != json ] || { quote="\\\\[\"']|'"; rest='([^"\\]|\\.)*'; }
  LC_ALL=C sed "${now[@]}" -E \
    -e "s#((set-)?cookie|(proxy-)?authorization)($quote)?[[:space:]]*:$rest#\\1: [blanked]#Ig" \
    -e "s#(catalyst_session(=|%3D))($quote)?[^;&[:space:]\"'\\,]*#\\1[blanked]#Ig" \
    -e 's#(bearer[[:space:]]+)[A-Za-z0-9._~+/=-]{16,}#\1[blanked]#Ig' \
    -e 's#eyJ[A-Za-z0-9_-]{8,}(\.[A-Za-z0-9_-]*)*#[blanked]#g'
}

inner_setup() {
  mkdir -p "$SCRATCH/home" "$SCRATCH/tmp"
  KA="$SECRET_DIR/ka"; KB="$SECRET_DIR/kb"
}

# ---------------------------------------------------------------- in the Job: reading a region
# rk REGION ARGS...: kubectl against region a or b, bounded by GATE_READ_SECONDS (default 20); the output is
# left in RK_OUT, the error in RK_ERR. Returns 0 when it read, 2 when the region's API server answered with
# an error (Error from server: the region can be read), 1 when the region was not reached, and 3 when it has
# not been reached for GATE_UNREAD_MINUTES (default 5) in a row: then it prints a GATE-ERROR line that names
# the region, its API address and the error. The first reading of each region is logged.
declare -A RK_SEEN=() RK_DOWN=()
RK_OUT="" RK_ERR=""
region_addr() { kube_server "$SECRET_DIR/k$1" || echo "address not read"; }
rk() {
  local r="$1" rc now s="${GATE_READ_SECONDS:-20}"
  shift
  RK_OUT="$(timeout "$s" kubectl --kubeconfig "$SECRET_DIR/k$r" --request-timeout="${s}s" "$@" 2> "$SCRATCH/tmp/rk.err")"
  rc=$?
  RK_ERR="$(tr '\n' ' ' < "$SCRATCH/tmp/rk.err" | head -c 400 | sed 's/ *$//')"
  case "$rc" in 124 | 143) RK_ERR="no answer within $s seconds${RK_ERR:+: $RK_ERR}" ;; esac
  now="$(date +%s)"
  if [ "$rc" = 0 ] || [[ "$RK_ERR" == *"Error from server"* ]]; then
    [ -n "${RK_SEEN[$r]:-}" ] || echo "gate: region $r ($(region_addr "$r")) read for the first time at $(date -u +%H:%M:%SZ)"
    RK_SEEN[$r]=1; RK_DOWN[$r]=""
    [ "$rc" = 0 ] && return 0
    return 2
  fi
  [ -n "${RK_DOWN[$r]:-}" ] || RK_DOWN[$r]="$now"
  if [ $(( now - RK_DOWN[$r] )) -ge $(( ${GATE_UNREAD_MINUTES:-5} * 60 )) ]; then
    echo "GATE-ERROR region $r ($(region_addr "$r")) could not be read for ${GATE_UNREAD_MINUTES:-5} minutes: ${RK_ERR:-kubectl exit code $rc}"
    return 3
  fi
  return 1
}

rk_until() { # rk_until REGION WHAT ARGS...: rk until the region answers (rk's code) or gives up (3); says what it waits for at every try
  local r="$1" what="$2" rc
  shift 2
  while :; do
    rk "$r" "$@"; rc=$?
    [ "$rc" = 1 ] || return "$rc"
    echo "gate: waiting to read $what of region $r ($(region_addr "$r")): $RK_ERR"
    sleep "${GATE_WAIT_SECONDS:-15}"
  done
}

# region_addresses FILE...: what the installation states about the outside addresses of each region's control
# plane. FILE is <region>.json and holds the outputs of kubectl, one after another: `get nodes -o json`, and the
# ConfigMaps kube-system/cilium-config and flux-system/sovereign-network-registry (either may be absent). The
# addresses are the ExternalIP addresses of the nodes with the label catalyst.openova.io/role=control-plane; when
# no such node states one, the installation's own record: siteTunnel.endpoint of the region's entry in the
# registry, which is the outside address of the control-plane node of a region that has a peer on another cloud.
# The entry is the one whose clusterName and clusterID are the cluster-name and cluster-id of the region's
# cilium-config. The list is empty when neither names one: gate-outside-dial.py refuses that, naming the region.
# Exit 2, and no line at all, when a file cannot be read or the registry is not a JSON object.
region_addresses() {
  local f line lines=""
  [ "$#" -gt 0 ] || usage
  for f in "$@"; do
    line="$(jq -cs --arg region "$(basename "$f" .json)" '
      def config($name): first(.[] | select(.kind == "ConfigMap" and .metadata.name == $name) | .data // {});
      def stated: [.[] | select(.kind != "ConfigMap") | .items[]?
        | select(.metadata.labels["catalyst.openova.io/role"] == "control-plane")
        | .status.addresses[]? | select(.type == "ExternalIP") | .address // "" | select(. != "")];
      def recorded: [config("cilium-config") as $own | config("sovereign-network-registry")
        | [.NETWORK_REGISTRY_JSON // "" | try fromjson catch null][0]
        | if type == "object" then . else
            "gate-parent-job: region \($region): NETWORK_REGISTRY_JSON of the ConfigMap sovereign-network-registry is not a JSON object\n" | halt_error(2) end
        | first(.regions[]? | select(.clusterName == $own["cluster-name"] and (.clusterID | tostring) == $own["cluster-id"]))
        | .siteTunnel.endpoint // "" | select(. != "")];
      {region: $region, addresses: (if stated == [] then recorded else stated end)}' "$f")" || return 2
    lines+="$line"$'\n'
  done
  printf '%s' "$lines"
}

# outside_addresses DIAL FILE...: the outside addresses of the control planes, as list=<joined by commas> and
# way=<how they were found>. FILE as region_addresses takes it, with catalyst-infra/infrastructure-facts too. The
# program of the commit under test reads them (sovereign-acceptance outside-addresses, the function NET-G01 and
# NET-G02 use). Only when that program is older than its subcommand (exit 2, and a usage line that does not name it)
# region_addresses and DIAL, the tool gate-outside-dial.py, do, and way= says so; any other error is passed on, exit 2.
outside_addresses() {
  local dial="$1" e list rc=0 way="the program of the commit under test (sovereign-acceptance outside-addresses)"
  shift; [ "$#" -gt 0 ] || usage
  e="$(dirname "$1")/outside-addresses.err"
  list="$(sovereign-acceptance outside-addresses "$@" 2> "$e")" || rc=$?
  if [ "$rc" = 2 ] && grep -q '^usage: sovereign-acceptance ' "$e" && ! grep '^usage: sovereign-acceptance ' "$e" | grep -q outside-addresses; then
    list="$(region_addresses "$@" | python3 "$dial" addresses)" || return 2
    way="the ExternalIP of the control-plane nodes or else the network registry: the program of the commit under test is older than its subcommand outside-addresses"
  elif [ "$rc" != 0 ]; then
    cat "$e" >&2; echo "gate-parent-job: sovereign-acceptance outside-addresses ended with exit code $rc" >&2; return 2
  fi
  printf 'list=%s\nway=%s\n' "$list" "$way"
}

# The nodes of each region, and the three ConfigMaps from which outside_addresses takes the address of a region whose
# nodes state none: the facts of the infrastructure, which entry of the installation's network registry is the
# region's own, and the registry. A ConfigMap that is absent or refused is left out: the region is named when that
# leaves it without an address.
inner_addresses() {
  local r o found rc=0
  for r in a b; do
    rk_until "$r" "the nodes" get nodes -o json
    case "$?" in
      0) printf '%s\n' "$RK_OUT" > "$SCRATCH/$r.json" ;;
      3) rc=1; break ;;
      *) echo "GATE-ERROR the nodes of region $r ($(region_addr "$r")) could not be read: $RK_ERR"; rc=1; continue ;;
    esac
    for o in catalyst-infra/infrastructure-facts kube-system/cilium-config flux-system/sovereign-network-registry; do
      rk_until "$r" "the ConfigMap $o" -n "${o%/*}" get configmap "${o#*/}" --ignore-not-found -o json
      case "$?" in
        0) printf '%s\n' "$RK_OUT" >> "$SCRATCH/$r.json" ;;
        3) rc=1; break 2 ;;
        *) echo "gate: the ConfigMap $o of region $r ($(region_addr "$r")) could not be read: $RK_ERR" ;;
      esac
    done
  done
  if [ "$rc" = 0 ]; then
    found="$(outside_addresses "$SECRET_DIR/gate-outside-dial.py" "$SCRATCH/a.json" "$SCRATCH/b.json")" || rc=1
    out "list=$(sed -n 's/^list=//p' <<< "$found")"
    out "way=$(sed -n 's/^way=//p' <<< "$found")"
  fi
  out "rc=$rc"
}

inner_regions() {
  local r rc=0
  for r in b a; do
    python3 "$SECRET_DIR/standing-gate.py" source --kubeconfig "$SECRET_DIR/k$r" --region "$r" --candidate "$CANDIDATE_COMMIT" || { rc=1; break; }
  done
  if [ "$rc" = 0 ]; then
    for r in b a; do
      python3 "$SECRET_DIR/standing-gate.py" converge --kubeconfig "$SECRET_DIR/k$r" --region "$r" --minutes 60 --interval 30 || { rc=1; break; }
    done
  fi
  out "rc=$rc"
}

inner_update() { # the update of the standing environment through the release route (FND-076)
  local rc=0
  STANDING_KUBECONFIG_A="$KA" STANDING_KUBECONFIG_B="$KB" STANDING_PULL_FILE="$SECRET_DIR/pull" \
    STANDING_SUMMARY="$SCRATCH/update-summary.md" bash "$SECRET_DIR/standing-update.sh" run || rc=$?
  [ -f "$SCRATCH/update-summary.md" ] && sed 's/^/GATE-SUMMARY /' "$SCRATCH/update-summary.md"
  [ "$rc" = 0 ] || echo "GATE-ERROR The update of the standing environment to rc/${CANDIDATE_ID:-} failed (exit code $rc); the Job's log names the step"
  out "rc=$rc"
}

kc() { # kcadm.sh inside region A's identity provider; the password never leaves the Pod, whose own variable names its file
  kubectl --kubeconfig "$KA" -n keycloak exec keycloak-0 -c keycloak -- sh -c '
    c=/tmp/kcadm-gate.config; k=/opt/bitnami/keycloak/bin/kcadm.sh
    p="$(cat "$KC_BOOTSTRAP_ADMIN_PASSWORD_FILE")" || exit 1
    "$k" config credentials --config "$c" --server http://localhost:8080 --realm master --user admin \
      --password "$p" >/dev/null || exit 1
    exec "$k" "$@" --config "$c"' sh "$@"
}

stale_users() { # $1 sso or browser, $2 the domain, stdin the users as JSON (id, username, createdTimestamp): the ids to delete
  # A run deletes what an earlier attempt of itself left, and the users of another run only when no run can use them any
  # more: the browser Job lives at most 205 minutes, so one of the last 4 hours may belong to a run that is going on.
  # A user whose age is not known stays.
  local role
  case "${1:-}" in sso) role="" ;; browser) role="-(run|second|viewer)" ;; *) die "stale-users needs sso or browser" ;; esac
  [ -n "${2:-}" ] || die "stale-users needs the domain of the installation"
  jq -r --arg role "$role" --arg at "@$2" --arg run "${GATE_RUN:-}" '.[] | . as $u | (.username // "" | ascii_downcase)
    | select(endswith($at | ascii_downcase)) | .[:-($at | length)] | capture("^gate-(?<run>[0-9]+)" + $role + "$")
    | select(.run == $run or (($u.createdTimestamp | type) == "number" and now - $u.createdTimestamp / 1000 > 4 * 3600)) | $u.id'
}

mint() { # $1 the e-mail, or empty for the owner of the installation; $2 the life, $3 the tier
  local issuer signer owner
  issuer="$(kubectl --kubeconfig "$KA" -n catalyst-system get deploy catalyst-api \
    -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="CATALYST_PIN_ISSUER")].value}')"
  issuer="${issuer:-https://console.$ENV_LABEL.omani.works}"
  signer="$(kubectl --kubeconfig "$KA" -n catalyst-system get deploy catalyst-api \
    -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="CATALYST_HANDOVER_SIGNER_PATH")].value}')"
  signer="${signer:-/var/lib/catalyst/handover-jwt-private.pem}"
  if [ -n "${1:-}" ]; then
    kubectl --kubeconfig "$KA" -n catalyst-system exec deploy/catalyst-api -- cat "$signer" \
      | sovereign-acceptance mint-session --key - --issuer "$issuer" --email "$1" --ttl "${2:-1h}" ${3:+--tier "$3"}
  else
    # The owner the create request named, as the installation keeps it, and nobody else: without it there is no session.
    owner="$(kubectl --kubeconfig "$KA" -n catalyst-system get configmap sovereign-fqdn -o jsonpath='{.data.orgEmail}')" \
      || { echo "no owner session is made: the owner of the installation could not be read (ConfigMap catalyst-system/sovereign-fqdn, key orgEmail)" >&2; return 1; }
    [[ "$owner" =~ ^[^[:space:]@]+@[^[:space:]@]+$ ]] \
      || { echo "no owner session is made: the installation names no owner address (ConfigMap catalyst-system/sovereign-fqdn, key orgEmail)" >&2; return 1; }
    kubectl --kubeconfig "$KA" -n catalyst-system exec deploy/catalyst-api -- cat "$signer" \
      | sovereign-acceptance mint-session --key - --issuer "$issuer" --email "$owner"
  fi
}

sso_check() { # gate check FND-G07, as the hosted step does it; the session stays in the Pod's memory
  local d="$SCRATCH/sso" fqdn="$ENV_LABEL.omani.works" user ids id uid g gid rc
  user="gate-$GATE_RUN@$fqdn"
  mkdir -p "$d"
  stop() { echo "GATE-ERROR Sign-in check FND-G07: $1"; summ "Sign-in check FND-G07: not run, $1"; }
  kc get users -r sovereign -q search=gate- --limit 1000 --fields id,username,createdTimestamp > "$d/users.json" \
    || { stop "the users of the realm sovereign could not be listed"; return; }
  ids="$(stale_users sso "$fqdn" < "$d/users.json")" \
    || { stop "the list of users could not be read"; return; }
  for id in $ids; do
    kc delete "users/$id" -r sovereign || { stop "the user $id that an earlier run left could not be deleted"; return; }
  done
  uid="$(kc create users -r sovereign -s "username=$user" -s "email=$user" -s enabled=true -s emailVerified=true -i)" \
    || { stop "the user $user could not be created"; return; }
  [[ "$uid" =~ ^[0-9a-f-]{36}$ ]] || { stop "creating the user $user printed no id"; return; }
  kc get groups -r sovereign -q search=sovereign- --limit 1000 --fields id,name > "$d/groups.json" \
    || { stop "the groups of the realm sovereign could not be listed"; return; }
  for g in sovereign-admins sovereign-viewers; do
    gid="$(python3 -c 'import json, sys; print(next(x["id"] for x in json.load(open(sys.argv[1])) if x.get("name") == sys.argv[2]))' "$d/groups.json" "$g")" \
      || { stop "the group /$g is not in the realm sovereign"; return; }
    kc update "users/$uid/groups/$gid" -r sovereign -s realm=sovereign -s "userId=$uid" -s "groupId=$gid" -n \
      || { stop "the user $user could not join the group /$g"; return; }
  done
  kc get "users/$uid/groups" -r sovereign --fields name > "$d/member.json" \
    || { stop "the groups of the user $user could not be read"; return; }
  python3 -c 'import json, sys; n = {x.get("name") for x in json.load(open(sys.argv[1]))}; sys.exit(0 if {"sovereign-admins", "sovereign-viewers"} <= n else 1)' "$d/member.json" \
    || { stop "the user $user is not in both groups /sovereign-admins and /sovereign-viewers"; return; }
  ( umask 077; mint "$user" > "$SHARED/session" ) || { stop "the session of $user could not be minted"; return; }
  [ -s "$SHARED/session" ] || { stop "the session of $user is empty"; return; }
  touch "$SHARED/probe.go"
  local deadline=$(( $(date +%s) + ${GATE_PROBE_MINUTES:-20} * 60 )) said=0
  while [ ! -e "$SHARED/probe.done" ]; do
    [ "$(date +%s)" -ge "$deadline" ] && { stop "the browser probe did not end within ${GATE_PROBE_MINUTES:-20} minutes"; return; }
    if [ $(( $(date +%s) - said )) -ge 50 ]; then
      echo "gate: waiting for the browser probe of FND-G07 (container probe), at most $(( (deadline - $(date +%s) + 59) / 60 )) minutes more"
      said="$(date +%s)"
    fi
    sleep 5
  done
  rc="$(cat "$SHARED/probe.rc" 2>/dev/null || echo unknown)"
  summ "### Sign-in check FND-G07 as $user (probe exit code $rc)"
  summ ""
  summ '```'
  head -n 300 "$SHARED/probe.log" 2>/dev/null | sed 's/^/GATE-SUMMARY /'
  summ '```'
  [ -f "$SHARED/result.json" ] && cp "$SHARED/result.json" "$d/result.json"
}

sso_delete() { # the user of this run; a user it cannot delete is deleted by a run after 4 hours
  local d="$SCRATCH/sso" user="gate-$GATE_RUN@$ENV_LABEL.omani.works" ids id
  rm -f "$SHARED/session"
  mkdir -p "$d"
  if ! kc get users -r sovereign -q search=gate- --limit 1000 --fields id,username > "$d/left.json"; then
    summ "Sign-in check FND-G07: the users could not be listed; a run after 4 hours deletes $user."
    return
  fi
  ids="$(python3 -c 'import json, sys; print(" ".join(u["id"] for u in json.load(open(sys.argv[1])) if u.get("username", "").lower() == sys.argv[2].lower()))' "$d/left.json" "$user")"
  for id in $ids; do
    kc delete "users/$id" -r sovereign || summ "Sign-in check FND-G07: $user could not be deleted; a run after 4 hours deletes it."
  done
  summ "Sign-in check FND-G07: the user $user is deleted."
}

not_read() { # $1 the region rk gave up on (its GATE-ERROR line is printed): the run ends without the suite
  CHAIN=unreachable CHAIN_STATE=unreachable
  out "chain=unreachable"
  out "chain_state=unreachable"
  summ "Hand-over chain: not read; region $1 ($(region_addr "$1")) could not be read for ${GATE_UNREAD_MINUTES:-5} minutes: $RK_ERR. The suite was not run."
}

# The bound of a failed step that gets no repetition, the one place it is set. The engine's reconciler
# passes every ENGINE_TICK_MINUTES (defaultCutoverReconcileInterval in
# products/catalyst/bootstrap/api/internal/handler/cutover_reconciler.go; the self-test reads it there).
# An engine with SOV-242 opens the repetition record (autoRetryStep = failedStep) on the first pass that
# sees the failure, and a pass that cannot write it tries again on the next: two passes, and one minute
# for the pace of the wait's own readings. A failedStep without its record for longer gets no repetition.
ENGINE_TICK_MINUTES=2
NO_RECORD_MINUTES=$(( 2 * ENGINE_TICK_MINUTES + 1 ))
# Part one ends at least this long before the pause of the cutover does: no session the gate mints lives longer than
# 3 hours (mint-session --ttl 3h of the browser checks), so none is left when the parent's access ends.
PART_ONE_MARGIN_MINUTES=180
now() { date +%s; } # the clock of the wait; the self-test replaces it with a stub clock

# live_wait: the creation time, then the wait for the hand-over chain. It sets CHAIN (the state) and
# CHAIN_STATE (what was read, in words) and prints them as the outputs chain and chain_state. It reads
# region A's ConfigMap catalyst/self-sovereign-cutover-status, the engine's own facts; the repetition
# record of SOV-242 (products/catalyst/bootstrap/api/internal/cutoverreconcile) counts only where
# autoRetryStep equals failedStep, as the console reads it (ui/src/shared/types/cutover.ts parseAutoRetry),
# never autoRetryStep alone: the record stays after a repeated step passed. The wait ends in exactly:
#   complete     cutoverComplete is true
#   halted       failedStep is set, autoRetryStep equals it and autoRetryHalted is true: "failed at step
#                X after n attempts" (attempts count the first run: repetition k is attempt k+1)
#   failed       failedStep is set and autoRetryStep is not equal to it, the same for NO_RECORD_MINUTES:
#                "failed at step X, the engine recorded no repetition"
#   not-ended    GATE_CHAIN_MINUTES (180) passed: "not ended at step X after ... minutes"
#   unreachable  a region could not be read for GATE_UNREAD_MINUTES; returns 1, the only state without suite
# In part one (ACCEPT_PART=one) it ends in one state more, and complete is not one it can judge:
#   held         no failedStep, and the cutover recorded its pause before the release (releaseHold.startedAt and
#                releaseHold.until), whose end is more than PART_ONE_MARGIN_MINUTES ahead; printed as hold_until
#   halted       nothing is judged: the pause is over or ends too soon for part one, or the cutover is complete; or the
#                recorded pause is not the one of the create request (ACCEPT_HOLD_HOURS), cannot be read (the engine
#                then fails the step: said as the record's own fault, not as the step's), or was not recorded though
#                the step before the release has succeeded: an older release or parent does not know the request
#                and lets go at once, so part one must not start.
# It does not end while failedStep is set and autoRetryStep equals it without the halt: the engine pauses
# before a repetition (each pass prints "repeating step X, attempt n of m, next at T"). An engine older
# than SOV-242 has no record and clears failedStep at once when it fires the chain again, so for it a
# chain that keeps failing ends the wait at the deadline, as on main. chain_plan decides what the run
# does with each state.
# A discovery run (discovery_run) does not wait: it reads the status once, and both regions as a pass
# does, and ends in the state that reading shows, in the words of the wait: complete; halted; failed
# (failedStep set without its repetition record); not-ended with "repeating step X, attempt n of m,
# next at T" (the pause before a repetition), "not ended at step X" or "not ended (the status was never
# read)"; unreachable as above.
CHAIN="" CHAIN_STATE=""
discovery_run() { [ "${GATE_DISCOVERY:-false}" != false ]; }
part_one() { [ "${ACCEPT_PART:-}" = one ]; }
minutes_until() { # MINUTES from now until the RFC 3339 time $1, rounded down; fails when it is no such time
  local t
  [[ "$1" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]] && t="$(date -u -d "$1" +%s 2> /dev/null)" || return 1
  echo $(( (t - $(now)) / 60 ))
}
held_state() { # part one: sets CHAIN and CHAIN_STATE when the wait is over for it; $1 cutoverComplete, $2 failedStep, $3 currentStep
  local asked="${ACCEPT_HOLD_HOURS:-}" started until hours pivot release left
  if [[ ! "$asked" =~ ^([1-9]|1[0-9]|2[0-4])$ ]]; then
    CHAIN=halted CHAIN_STATE="the hours of the pause in the create request are not given ('$asked'): the recorded pause cannot be held against them"
    return 0
  fi
  if [ "$1" = true ]; then
    CHAIN=halted CHAIN_STATE="the cutover is complete: there is no pause left that part one could judge in"
    return 0
  fi
  rk a -n catalyst get configmap self-sovereign-cutover-status -o jsonpath='{.data.releaseHold\.startedAt}|{.data.releaseHold\.until}|{.data.releaseHold\.requestedHours}|{.data.step\.ownership-pivot\.result}|{.data.step\.parent-release\.result}' || return 1
  IFS='|' read -r started until hours pivot release <<< "$RK_OUT"
  if [ -z "$started$until$hours" ]; then
    [ -z "$2" ] || return 1
    if [ "$3" != parent-release ] && [ -z "$release" ]; then
      # The step's success and the record of the pause may be two writes: the record gets the bound of one.
      [ "$pivot" = success ] || { NO_HOLD_SINCE=""; return 1; }
      NO_HOLD_SINCE="${NO_HOLD_SINCE:-$(now)}"
      [ $(( $(now) - NO_HOLD_SINCE )) -ge $(( NO_RECORD_MINUTES * 60 )) ] || return 1
    fi
    CHAIN=halted CHAIN_STATE="the create request asked for a pause of $asked hours and the installation recorded none: the parent's access ends at once, and part one does not start"
  elif ! left="$(minutes_until "$until")" || ! minutes_until "$started" > /dev/null || [[ ! "$hours" =~ ^[0-9]{1,2}$ ]]; then
    CHAIN=halted CHAIN_STATE="the record of the pause cannot be read (startedAt '$started', until '$until', requestedHours '$hours')${2:+; the cutover failed at step $2}"
  elif [ -n "$2" ]; then
    return 1
  elif [ "$hours" != "$asked" ] || [ $(( $(date -u -d "$until" +%s) - $(date -u -d "$started" +%s) )) != $(( asked * 3600 )) ]; then
    CHAIN=halted CHAIN_STATE="the recorded pause from $started to $until (requestedHours $hours) is not the $asked hours of the create request"
  elif [ "$left" -le "$PART_ONE_MARGIN_MINUTES" ]; then
    CHAIN=halted CHAIN_STATE="the pause of the cutover ends at $until, too soon: part one ends $PART_ONE_MARGIN_MINUTES minutes before it"
  else
    CHAIN=held CHAIN_STATE="the cutover stands in its pause until $until"
    out "hold_until=$until"
  fi
}
NO_HOLD_SINCE=""
live_wait() {
  local r t rc born="" last="nothing was read" step="" step_since=0 norec="" norec_since=0 deadline mins="${GATE_CHAIN_MINUTES:-180}"
  local complete failed current halted again count limit next n once
  CHAIN="" CHAIN_STATE=""
  # When the environment was created: the earliest creation of kube-system in the two regions.
  for r in a b; do
    rk_until "$r" "the creation time of kube-system" get namespace kube-system -o jsonpath='{.metadata.creationTimestamp}'
    rc=$?
    [ "$rc" = 3 ] && { not_read "$r"; return 1; }
    t="$RK_OUT"; [ "$rc" = 0 ] || t=""
    if [[ ! "$t" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]]; then born=""; break; fi
    if [ -z "$born" ] || [[ "$t" < "$born" ]]; then born="$t"; fi
  done
  out "born=$born"
  summ "Environment created at: ${born:-not read}"
  # Every pass reads both regions and prints one line: a pass takes at most two readings and the pause.
  deadline=$(( $(now) + mins * 60 ))
  while :; do
    rk a -n catalyst get configmap self-sovereign-cutover-status -o jsonpath='{.data.cutoverComplete}|{.data.failedStep}|{.data.currentStep}|{.data.autoRetryHalted}|{.data.autoRetryStep}|{.data.autoRetryCount}|{.data.autoRetryLimit}|{.data.autoRetryNextAt}'
    case "$?" in
      0) IFS='|' read -r complete failed current halted again count limit next <<< "$RK_OUT"
         t="$(now)"
         # The step the chain is at (the failed one while one is set), and since when it is read there.
         if [ "${failed:-${current:-none}}" != "$step" ]; then step="${failed:-${current:-none}}"; step_since="$t"; fi
         if part_one && held_state "$complete" "$failed" "$current"; then break; fi
         if [ "$complete" = true ]; then CHAIN=complete CHAIN_STATE=complete; break; fi
         if [ -n "$failed" ] && [ "$again" = "$failed" ]; then
           norec=""
           # autoRetryCount is the repetitions fired; the first run is attempt 1.
           if [[ "$count" =~ ^[0-9]+$ ]]; then n=$((count + 1)); else n="?"; fi
           if [ "$halted" = true ]; then
             CHAIN=halted CHAIN_STATE="failed at step $failed after $n attempts"
             break
           fi
           # The pause before a repetition. autoRetryNextAt is empty only while repetition count is fired.
           if [ "$n" != "?" ] && [ -n "$next" ]; then n=$((n + 1)); fi
           if [[ "$limit" =~ ^[0-9]+$ ]]; then limit=$((limit + 1)); else limit="?"; fi
           last="repeating step $failed, attempt $n of $limit, next at ${next:-now}"
           once="not-ended|$last"
         elif [ -n "$failed" ]; then
           # No repetition record for this failure (autoRetryStep empty or another step's): the bound starts.
           [ "$norec" = "$failed|$again" ] || { norec="$failed|$again"; norec_since="$t"; }
           if [ $(( t - norec_since )) -ge $(( NO_RECORD_MINUTES * 60 )) ]; then
             CHAIN=failed CHAIN_STATE="failed at step $failed, the engine recorded no repetition"
             break
           fi
           last="failed at step $failed, no repetition recorded for $(( (t - norec_since) / 60 )) of $NO_RECORD_MINUTES minutes"
           once="failed|failed at step $failed, the engine recorded no repetition"
         else
           norec=""
           last="not ended, current step: ${current:-none}"
           once="not-ended|not ended at step ${current:-none}"
         fi ;;
      3) not_read a; return 1 ;;
      *) last="the status ConfigMap could not be read: $RK_ERR"
         once="not-ended|not ended (the status was never read)" ;;
    esac
    rk b get namespace kube-system -o name
    [ "$?" = 3 ] && { not_read b; return 1; }
    if discovery_run; then
      echo "gate: discovery run, the hand-over chain read once, in region a ($(region_addr a)): $last; region b ($(region_addr b)) $([ -z "${RK_DOWN[b]:-}" ] && echo answers || echo "not read for $(( $(date +%s) - RK_DOWN[b] )) seconds: $RK_ERR"); no wait"
      CHAIN="${once%%|*}" CHAIN_STATE="${once#*|}"
      break
    fi
    echo "gate: waiting for the hand-over chain, read in region a ($(region_addr a)): $last; region b ($(region_addr b)) $([ -z "${RK_DOWN[b]:-}" ] && echo answers || echo "not read for $(( $(date +%s) - RK_DOWN[b] )) seconds: $RK_ERR"); $(( (deadline - $(now) + 59) / 60 )) minutes left"
    if [ "$(now)" -ge "$deadline" ]; then
      CHAIN=not-ended
      if [ -n "$step" ]; then
        CHAIN_STATE="not ended at step $step after $mins minutes (read at that step for the last $(( ($(now) - step_since) / 60 )) minutes)"
      else
        CHAIN_STATE="not ended after $mins minutes (the status was never read)"
      fi
      summ "Hand-over chain: did not end within $mins minutes; last observed: $last"
      break
    fi
    sleep "${GATE_WAIT_SECONDS:-15}"
  done
  out "chain=$CHAIN"
  out "chain_state=$CHAIN_STATE"
  discovery_run && summ "Discovery run: the hand-over chain was read once, without waiting for it to end; the record of this run is never committed."
  summ "Hand-over chain: $CHAIN_STATE"
  if [ "$CHAIN" != complete ] && [ "$CHAIN" != held ]; then
    rk a -n catalyst get configmap self-sovereign-cutover-status -o jsonpath='{.data.lastError}'
    summ "Hand-over error: ${RK_OUT:-$RK_ERR}"
  fi
  return 0
}

# chain_plan: THE decision of the job live, from the state the wait ended in ($1, the output chain) and,
# once the suite wrote it, the record ($2). It prints state=, suite= (whether the suite runs), commit=
# (whether the record is committed to docs/ledger/acceptance/) and result= (the run's result). The Job
# and the hosted wait take suite= from it, and the workflow writes these lines verbatim into its step
# outputs and conditions its commit, its result and its NOT-MEASURED step on them, so this self-test
# covers the decision.
# Only the record of a COMPLETE chain is committed. A halted or failed chain's record is not, though the
# chain has ended: the verdict (scripts/acceptance-gate.py) counts a check's PASS in two records of one
# candidate and does not look at the install, so a PASS measured on an install whose cutover failed would
# count as proof of that candidate. Every state but unreachable runs the suite with the inputs it always
# had; the record of a state that is not complete is an artifact of the run, and the run is NOT-MEASURED.
# In part one the suite runs in the state held alone, and NOTHING is committed: its record is a partial one that is
# sealed for part two (result PARTIAL), and every other state is NOT-MEASURED without a suite. Part two is a whole
# run for this decision: only a complete chain's record is committed.
chain_plan() {
  local state="${1:-}" suite=true commit=false result=NOT-MEASURED
  case "$state" in
    complete) # the one state whose record counts, with its own result: a FAIL is evidence too
      commit=true result=FAIL
      if [ -n "${2:-}" ] && [ -f "$2" ]; then result="$(jq -r '.result // "FAIL"' "$2" 2>/dev/null)" || result=FAIL; fi ;;
    halted | failed | not-ended) ;;              # judged, never counted: the record is an artifact
    unreachable) suite=false result=FAIL ;;      # no suite, as before
    held) part_one || suite=false; result=PARTIAL ;; # the state of part one only
    *) state=unknown suite=false result=FAIL ;;  # the wait printed no state: as unreachable
  esac
  if part_one && [ "$state" != held ]; then
    suite=false commit=false
    [ "$result" = FAIL ] && [ "$state" != complete ] || result=NOT-MEASURED
  fi
  part_one || [ "$state" != held ] || result=NOT-MEASURED
  case "${ACCEPT_PART:-}" in '' | one | two) ;; *) state=unknown suite=false commit=false result=FAIL ;; esac
  # A discovery run (GATE_DISCOVERY, the input discovery of the workflow) read the chain once and did not
  # wait for it to end. Its record is NEVER committed, whatever the chain's state, a complete chain's too,
  # and the run is NOT-MEASURED (unreachable stays FAIL: no suite, no record): the verdict counts a check's
  # PASS in two records of one candidate and does not look at how the record was made, so a run that was
  # asked not to wait must never be able to count.
  if discovery_run; then
    commit=false
    [ "$suite" = false ] || result=NOT-MEASURED
  fi
  printf 'state=%s\nsuite=%s\ncommit=%s\nresult=%s\n' "$state" "$suite" "$commit" "${result:-FAIL}"
  if discovery_run; then echo discovery=true; fi
}

inner_live() {
  local rc f keys=""
  trap '[ -e "$SHARED/probe.go" ] || touch "$SHARED/probe.skip"' EXIT
  # The parent's access has ended when part two judges, so no Job of the parent may be what judges it.
  case "${ACCEPT_PART:-}" in '') unset ACCEPT_PART ;; one) ;; *) die "a Job on the parent judges part one or a whole run, not part '$ACCEPT_PART'" ;; esac
  [ -n "${ACCEPT_HOLD_HOURS:-}" ] || unset ACCEPT_HOLD_HOURS # as the part: a run without it is today's
  live_wait
  [ "$(chain_plan "$CHAIN" | sed -n 's/^suite=//p')" = true ] || return 0
  # The suite, as scripts/acceptance-sovereign.sh runs it, from the files of the commit under test, with
  # the same inputs in every state: the suite is built from the candidate's tree, which may be older than
  # this script, so the run gives it nothing new. The list of the cloud keys is there when the run was given one, and
  # gets its readings here. The wait for the last of them comes before the session, which would grow old in it.
  export ACCEPT_KUBECONFIG_A="$KA" ACCEPT_KUBECONFIG_B="$KB" ACCEPT_MANIFEST=/opt/conformance/gates.json \
    ACCEPT_RUN_IN=cloud ACCEPT_REPO_ROOT="$CANDIDATE_ROOT" ACCEPT_CONSOLE="${ACCEPT_CONSOLE:-https://console.$ENV_LABEL.omani.works}"
  if [ -s "$CLOUD_KEYS_MOUNT/$CLOUD_KEYS_FILE" ]; then keys="$CLOUD_KEYS_MOUNT/$CLOUD_KEYS_FILE"; key_settle; fi
  mkdir -p "$SCRATCH/record"
  CATALYST_SESSION="$(cat "$SECRET_DIR/session" 2>/dev/null || true)"
  : > "$SCRATCH/mint.err"
  if [ -z "$CATALYST_SESSION" ] && [ "${ACCEPT_MINT:-0}" = 1 ]; then CATALYST_SESSION="$(mint "" 2> "$SCRATCH/mint.err")"; fi
  export CATALYST_SESSION
  if [ -z "$CATALYST_SESSION" ]; then
    { echo "the session is empty: no owner session was given and none could be minted"; cat "$SCRATCH/mint.err"; } | tee "$SCRATCH/acceptance.log"
    rc=3
  else
    (cd "$CANDIDATE_ROOT" && with_key_readings "$keys" sovereign-acceptance run --env "$ENV_LABEL" --record --record-dir "$SCRATCH/record") | tee "$SCRATCH/acceptance.log"
    rc=${PIPESTATUS[0]}
  fi
  unset CATALYST_SESSION
  out "suite_rc=$rc"
  # Gate check FND-G07, unless the run was NOT MEASURED.
  if [ "$rc" != 4 ]; then
    sso_check
    sso_delete
  fi
  [ ! -f "$SCRATCH/acceptance.log" ] || redact < "$SCRATCH/acceptance.log" > "$SCRATCH/acceptance.redacted"
  emit_file acceptance.log "$SCRATCH/acceptance.redacted"
  for f in "$SCRATCH"/record/*.json; do
    [ -f "$f" ] && emit_file "record/$(basename "$f")" "$f"
  done
  emit_file sso/result.json "$SCRATCH/sso/result.json"
  emit_file "$CLOUD_KEYS_FILE" "$SCRATCH/$CLOUD_KEYS_FILE"
}

# record_not_run: adds to the record $1 the check $3 as not run (status SKIP, with the reason $4), when nothing measured
# it: its result file $2 is missing, or says itself that its tests did not all run (the words of the harness's
# reporter.ts). A result that also holds a test that failed is a measured FAIL, never a check that did not run.
# Not run is neither a PASS nor a FAIL of the platform. A SKIP is never green (pass rule 4), and a required
# check that did not run sets the result of the record to FAIL (pass rule 5).
# Exit 0 added; 3 not a case of this function, the record is unchanged and acceptance-gate.py merge-check has the
# answer (a measured result, a broken file, a check it refuses, a check whose needs the run does not declare); 2 cannot run.
NO_TEST_RAN="the tests of the check did not all run"
record_not_run() {
  local rec="$1" result="$2" id="$3" why="$4" manifest new
  [[ "$why" =~ [^[:space:]] ]] || { echo "gate-parent-job: not-run needs the reason why the check did not run" >&2; return 2; }
  if [ -e "$result" ]; then
    why="$(jq -er --arg w "$NO_TEST_RAN" 'select(.status != "PASS")
      | select(all(.steps[] | select(.status == "FAIL"); (.error // "") | startswith($w)))
      | [.steps[].error // "" | select(startswith($w))][0] // empty' "$result" 2> /dev/null)" || return 3
  fi
  manifest="$(mktemp)" new="$(mktemp)"
  if ! python3 "$TOOLS/scripts/acceptance-gate.py" export > "$manifest" \
    || ! jq --slurpfile m "$manifest" --arg id "$id" --arg why "not run: $why" --arg now "$(date -u +%Y-%m-%dT%H:%M:%SZ)" '
      . as $r | [$m[0].checks[] | select(.id == $id)][0] as $c
      | if $c == null or ($c.state != "required" and $c.state != "expected-fail") or ($c.runs_in | index([$r.run_in]) == null)
          or any(.checks[]; .id == $id) or (($c.needs - (.capabilities // [])) != []) then empty
        else .checks += [{id: $id, state_at_run: $c.state, status: "SKIP", reason: $why}]
          | .steps += [{journey: $id, id: "-", name: "check not run", status: "SKIP", started_at: $now, finished_at: $now,
                        duration_ms: 0, error: $why}]
          | if $c.state == "required" then .result = "FAIL" else . end
        end' "$rec" > "$new"; then
    rm -f "$manifest" "$new"
    echo "gate-parent-job: $rec: $id could not be added as not run" >&2
    return 2
  fi
  if [ ! -s "$new" ]; then rm -f "$manifest" "$new"; return 3; fi
  cat "$new" > "$rec" || return 2
  rm -f "$manifest" "$new"
  echo "$rec: $id SKIP added: not run: $why"
}

cmd_not_run() {
  local rec="" result="" id="" why=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --record) rec="$2"; shift 2 ;;
      --result) result="$2"; shift 2 ;;
      --check) id="$2"; shift 2 ;;
      --reason) why="$2"; shift 2 ;;
      *) usage ;;
    esac
  done
  [ -n "$rec" ] && [ -n "$result" ] && [ -n "$id" ] || usage
  record_not_run "$rec" "$result" "$id" "$why"
}

# mode browser, container gate. The signals to and from the container browser are files of the memory volume $SHARED:
# browser.go (start), browser.skip (do not start), browser.beat (touched while the container lives), browser.rc and
# browser.done (the harness ended). Its results lie in $SCRATCH/console.
BROWSER_WHY="" BROWSER_FQDN="" BROWSER_OPEN=0

browser_users() { # the gate's users of this Sovereign, id,username a line
  kc get users -r sovereign -q search=gate- --limit 1000 --fields id,username --format csv --noquotes < /dev/null
}

browser_cleanup() { # deletes the users and the sessions of this run; runs once, also when the Job is stopped
  local list role id
  [ "$BROWSER_OPEN" = 1 ] || return 0
  trap '' TERM INT # a stop during the deletion does not cut it
  BROWSER_OPEN=0
  touch "$SHARED/browser.skip"
  rm -rf "$SHARED/sessions"
  if ! list="$(browser_users)"; then
    echo "GATE-ERROR console regression: the users of this run could not be listed for their deletion; a run after 4 hours deletes them"
    return 0
  fi
  for role in run second viewer; do
    for id in $(awk -F, -v u="gate-$GATE_RUN-$role@$BROWSER_FQDN" 'tolower($2) == tolower(u) { print $1 }' <<< "$list"); do
      kc delete "users/$id" -r sovereign < /dev/null \
        || echo "GATE-ERROR console regression: the user gate-$GATE_RUN-$role could not be deleted; a run after 4 hours deletes it"
    done
  done
}

browser_prepare() { # the three users of the run and their sessions; on a failure the reason is in BROWSER_WHY
  local list groups id role user uid gid group want have
  BROWSER_WHY="the users of the realm could not be listed"
  list="$(kc get users -r sovereign -q search=gate- --limit 1000 --fields id,username,createdTimestamp < /dev/null)" || return 1
  list="$(stale_users browser "$BROWSER_FQDN" <<< "$list")" || return 1
  BROWSER_WHY="a user left over from an earlier run could not be deleted"
  for id in $list; do
    kc delete "users/$id" -r sovereign < /dev/null || return 1
  done
  BROWSER_WHY="the groups of the realm could not be listed"
  groups="$(kc get groups -r sovereign -q search=sovereign- --limit 1000 --fields id,name --format csv --noquotes < /dev/null)" || return 1
  for role in run second viewer; do
    # the realm puts every new user into its default group sovereign-viewers
    case "$role" in run) want="sovereign-admins sovereign-viewers" ;; second) want="sovereign-admins sovereign-viewers" ;; viewer) want="sovereign-viewers" ;; esac
    tier=owner; [ "$role" != viewer ] || tier=viewer
    user="gate-$GATE_RUN-$role@$BROWSER_FQDN"
    BROWSER_WHY="the user gate-$GATE_RUN-$role could not be created"
    uid="$(kc create users -r sovereign -s "username=$user" -s "email=$user" -s enabled=true -s emailVerified=true -i < /dev/null)" || return 1
    [[ "$uid" =~ ^[0-9a-f-]{36}$ ]] || return 1
    for group in $want; do
      BROWSER_WHY="the user gate-$GATE_RUN-$role could not be added to the group $group"
      gid="$(awk -F, -v g="$group" '$2 == g { print $1 }' <<< "$groups")"
      [[ "$gid" =~ ^[0-9a-f-]{36}$ ]] || return 1
      kc update "users/$uid/groups/$gid" -r sovereign -s realm=sovereign -s "userId=$uid" -s "groupId=$gid" -n < /dev/null || return 1
    done
    BROWSER_WHY="the user gate-$GATE_RUN-$role does not have exactly the groups $want"
    have="$(kc get "users/$uid/groups" -r sovereign --fields name --format csv --noquotes < /dev/null | sort | tr '\n' ' ')" || return 1
    [ "$have" = "$want " ] || return 1
    BROWSER_WHY="no session could be made for the user gate-$GATE_RUN-$role"
    # A session lives as long as browser_wait waits for the harness, and ten minutes for what lies before and after.
    ( umask 077; mint "$user" "$((${GATE_BROWSER_MINUTES:-150} + 10))m" "$tier" > "$SHARED/sessions/$role" ) < /dev/null || return 1
    [ -s "$SHARED/sessions/$role" ] || return 1
  done
  BROWSER_WHY=""
}

browser_wait() { # until the container browser says that the harness ended; a dead container ends the wait
  local limit="${GATE_BROWSER_MINUTES:-150}" start=$SECONDS k=0 at
  while [ ! -e "$SHARED/browser.done" ]; do
    if at="$(stat -c %Y "$SHARED/browser.beat" 2> /dev/null)"; then
      if [ $(($(date +%s) - at)) -gt 300 ]; then
        BROWSER_WHY="the browser container died before its harness ended"; return 1
      fi
    elif [ $((SECONDS - start)) -ge "${GATE_BROWSER_START_SECONDS:-1500}" ]; then
      BROWSER_WHY="the browser container did not start"; return 1
    fi
    if [ $((SECONDS - start)) -ge $((limit * 60)) ]; then
      BROWSER_WHY="the browser harness did not end within $limit minutes"; return 1
    fi
    [ $((k % 10)) != 0 ] || echo "Console regression: waiting for the browser container"
    k=$((k + 1))
    sleep 5
  done
}

inner_browser() {
  local d="$SCRATCH/console" id f k=0 rc
  BROWSER_FQDN="$ENV_LABEL.omani.works"
  mkdir -p "$d/results" "$d/test-results" "$SHARED/sessions"
  chmod 700 "$SHARED/sessions"
  BROWSER_OPEN=1
  trap browser_cleanup EXIT
  trap 'exit 143' TERM INT
  if browser_prepare; then
    touch "$SHARED/browser.go"
    if browser_wait; then
      rc="$(cat "$SHARED/browser.rc" 2> /dev/null)" || rc=""
      # The result files are valid at every moment (reporter.ts), so those of a harness that was cut are taken too.
      case "$rc" in
        0 | 1) ;;
        124 | 137 | 143) BROWSER_WHY="the browser harness was stopped by its time limit" ;;
        *) BROWSER_WHY="the browser harness ended with exit code ${rc:-unknown} before it reported" ;;
      esac
    fi
  fi
  browser_cleanup
  trap - EXIT TERM INT
  if [ -f "$d/harness.log" ]; then
    # emit_file takes a file, not a pipe.
    tail -n 2000 "$d/harness.log" | redact > "$SCRATCH/harness.log" && emit_file harness.log "$SCRATCH/harness.log"
  fi
  if [ -n "$BROWSER_WHY" ]; then
    echo "GATE-ERROR console regression: not run to its end, $BROWSER_WHY"
    summ "Console regression: not run to its end, $BROWSER_WHY"
    out "not_run=$BROWSER_WHY"
  fi
  for id in $GATE_BROWSER_CHECKS; do
    [ -f "$d/results/$id.json" ] || continue
    redact json < "$d/results/$id.json" > "$SCRATCH/result.json" && emit_file "results/$id.json" "$SCRATCH/result.json"
  done
  # The screenshots of failed tests, bounded because the log of the container carries them. Nothing else of
  # test-results leaves the Job: a trace and an error-context.md hold the requests of the test with its session cookie.
  while IFS= read -r -d '' f; do
    [ "$k" -lt 12 ] || break
    k=$((k + 1))
    emit_file "test-results/$k-$(basename "$(dirname "$f")" | tr -c 'A-Za-z0-9._\n-' _)/$(basename "$f" | tr -c 'A-Za-z0-9._\n-' _)" "$f"
  done < <(find "$d/test-results" -type f -name '*.png' -size -300k -print0 | sort -z)
  [ -n "$BROWSER_WHY" ] || summ "Console regression: the harness ran in the browser Job on the parent"
}

cmd_browser() { # container browser: waits for the sessions, runs the commit's harness, leaves its exit code
  local d="$SCRATCH/console" beat k=0 rc
  # The first process of a container ignores TERM without a trap, and would hold a stopped Pod for its whole grace period.
  trap 'exit 143' TERM
  mkdir -p "$SCRATCH/home" "$SCRATCH/tmp" "$d/results" "$d/test-results"
  touch "$SHARED/browser.beat"
  ( while sleep 20; do touch "$SHARED/browser.beat"; done ) &
  beat=$!
  while [ ! -e "$SHARED/browser.go" ]; do
    if [ -e "$SHARED/browser.skip" ] || [ "$k" -ge 360 ]; then
      echo "browser: the container gate asked for no browser check"
      kill "$beat" 2> /dev/null || true
      return 0
    fi
    [ $((k % 10)) != 0 ] || echo "browser: waiting for the users of this run"
    k=$((k + 1))
    sleep 5
  done
  rc=0
  # shellcheck disable=SC2086  # the check ids are one argument each
  ( cd "$CANDIDATE_ROOT/$HARNESS_DIR" && exec timeout -k 60 "${GATE_HARNESS_MINUTES:-140}m" env \
      GATE_FQDN="$ENV_LABEL.omani.works" GATE_RUN_IN=cloud GATE_MANIFEST="${GATE_BROWSER_MANIFEST:-/opt/conformance/gates.json}" \
      GATE_RESULTS="$d/results" GATE_OUTPUT="$d/test-results" \
      GATE_SESSION_RUN="$SHARED/sessions/run" GATE_SESSION_SECOND="$SHARED/sessions/second" GATE_SESSION_VIEWER="$SHARED/sessions/viewer" \
      GATE_KUBECONFIG_A="$SECRET_DIR/ka" GATE_KUBECONFIG_B="$SECRET_DIR/kb" \
      bash e2e/gate/run.sh $GATE_BROWSER_CHECKS ) > "$d/harness.log" 2>&1 &
  wait $! || rc=$? # in the background: a trap runs during wait, not during a command
  echo "$rc" > "$SHARED/browser.rc"
  touch "$SHARED/browser.done"
  tail -n 300 "$d/harness.log" | redact
  echo "browser: the harness ended with exit code $rc"
  kill "$beat" 2> /dev/null || true
}

cmd_inner() {
  case "${1:-}" in addresses | live | regions | update | browser) ;; *) usage ;; esac
  inner_setup
  "inner_$1"
  echo "GATE-DONE"
}

# ---------------------------------------------------------------- hosted execution: the same wait
cmd_wait() {
  if [ "$#" != 2 ] || [ "$1" != --out ] || [ -z "$2" ]; then usage; fi
  local o="$2" e
  if [ ! -r "${GATE_KUBECONFIG_A:-}" ] || [ ! -r "${GATE_KUBECONFIG_B:-}" ]; then die "GATE_KUBECONFIG_A and GATE_KUBECONFIG_B must name readable kubeconfigs"; fi
  mkdir -p "$o/kube" "$o/scratch" || die "the folder $o cannot be written"
  # live_wait reads the regions as in the Job: from k<region> of SECRET_DIR, its files in SCRATCH.
  ln -sfn "$(realpath "$GATE_KUBECONFIG_A")" "$o/kube/ka"
  ln -sfn "$(realpath "$GATE_KUBECONFIG_B")" "$o/kube/kb"
  SECRET_DIR="$o/kube" SCRATCH="$o/scratch"
  { inner_setup; live_wait; echo "GATE-DONE"; } 2>&1 | tee "$o/wait.log"
  parse_log "$o/wait.log" "$o" || return 1
  [ -n "${GITHUB_STEP_SUMMARY:-}" ] && cat "$o/summary.md" >> "$GITHUB_STEP_SUMMARY"
  while IFS= read -r e; do [ -n "$e" ] && echo "::error::$e"; done < "$o/errors"
  return 0
}

cmd_plan() {
  if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then usage; fi
  chain_plan "$@"
}

# ---------------------------------------------------------------- the list of the cloud keys (SOV-G20, SOV-G21)
CLOUD_KEYS_FILE=cloud-keys.json
CLOUD_KEYS_MOUNT=/run/gate-cloud-keys
# One document that is the list of tests/acceptance/sovereign/README.md and nothing more. A key id is 8 to 32 capital letters
# and digits, as the clouds with an own key write it: no secret half (40 characters, mixed letters) has that form. \A and \z,
# because $ also stands before a line break at the end.
CLOUD_KEYS_SHAPE='def id: type == "string" and test("\\A[A-Z0-9]{8,32}\\z");
  def only($names): type == "object" and (keys - $names) == [];
  length == 1 and (.[0] | only(["deploymentId", "firstKeyId", "readings"]) and (.deploymentId | type == "string" and test("\\A[0-9a-f]{16}\\z"))
    and (.firstKeyId | . == null or . == "" or id)
    and (.readings | type == "array" and length > 0 and all(.[]; only(["at", "signedWith", "keys"])
      and (.at | type == "string" and test("\\A[0-9]{4}(-[0-9]{2}){2}T[0-9]{2}(:[0-9]{2}){2}([.][0-9]{1,9})?(Z|[+-][0-9]{2}:[0-9]{2})\\z"))
      and (.signedWith | id)
      and (.keys | type == "array" and length > 0 and all(.[]; only(["keyId", "active"]) and (.keyId | id) and (.active | type == "boolean"))))))'

# cmd_cloud_key_list: see the head of this file. Nothing of the list is ever printed, not even when it is refused.
cmd_cloud_key_list() {
  local out="" store="" run="" standing="" rc=3 msg
  while [ $# -gt 1 ]; do
    case "$1" in --out) out="$2" ;; --store) store="$2" ;; --run) run="$2" ;; --standing) standing="$2" ;; *) usage ;; esac
    shift 2
  done
  [ $# = 0 ] && [ -n "$out" ] || usage
  umask 077
  mkdir -p "$(dirname "$out")" && rm -f "$out" "$out.raw" || die "the list of the cloud keys cannot be written"
  if [ -n "$run" ]; then
    rc=0; ownci flight get -store "$store" -run "$run" -name cloud_key_list -to "$out.raw" || rc=$?
    case "$rc" in 0 | 3) ;; *) rm -f "$out.raw"; die "the flight store does not give cloud_key_list (exit $rc)" ;; esac
  elif [ -n "$standing" ] && [ -e "$standing" ]; then
    rc=0; cat "$standing" > "$out.raw" || { rm -f "$out.raw"; die "the list of the standing installation cannot be read"; }
  elif [ -n "${GATE_CLOUD_KEY_LIST_BASE64:-}" ]; then
    rc=0; base64 -d <<< "$GATE_CLOUD_KEY_LIST_BASE64" > "$out.raw" 2> /dev/null || : > "$out.raw" # an empty file is refused below
  fi
  if [ "$rc" = 3 ]; then
    msg="This run got no list of the cloud keys: SOV-G20 and SOV-G21 have nothing to compare and are not counted as passed."
    [ -z "$run" ] || msg="This flight has no list of the cloud keys of its own, and the one of the standing installation is never used for it: SOV-G20 and SOV-G21 have nothing to compare and are not counted as passed."
    echo "::warning::$msg" >&2
    [ -z "${GITHUB_STEP_SUMMARY:-}" ] || printf '%s\n\n' "$msg" >> "$GITHUB_STEP_SUMMARY"
    echo "file="
    return 0
  fi
  if ! jq -se "$CLOUD_KEYS_SHAPE" "$out.raw" > /dev/null 2>&1 || ! jq -c . "$out.raw" > "$out"; then
    rm -f "$out.raw" "$out"
    die "the list of the cloud keys is refused: it must hold deploymentId (16 characters of 0-9 and a-f), firstKeyId and readings with at, signedWith and keys (keyId, active) and nothing else, each key id 8 to 32 capital letters and digits (tests/acceptance/sovereign/README.md). Its content is not printed"
  fi
  rm -f "$out.raw"
  echo "file=$out"
}

# ---------------------------------------------------------------- the readings of the cloud keys (SOV-G20, SOV-G21)
# A reading says which keys the cloud user of an installation has, and which key asked. The engine's own program
# provider-identity asks the cloud, in the engine's Pod; the gate hands it the key in use through a pipe and keeps ids,
# states and times. The key is held in one variable of this shell that no other program inherits: never in a file, an
# argument, an environment or a message. What kubectl, jq and that program print on an error is thrown away, for it can
# repeat what they were given: a person reads the sentence of the exit code instead.
# The first reading needs no key here at all: no file of the parent holds it (ADR-0080), so the engine's program
# creation-key-inspect gets the id of the deployment, finds the key in the Pod and lets it ask only when it is the one of
# the creation. The engine keeps a key it was given only until the installation is ready: the flight reads before that.
KEY_CALL_SECONDS=60     # the bound of one call to the cloud
KEY_RETRY_SECONDS=10    # the pause before a reading that failed is tried again, twice
KEY_EVERY_SECONDS=1800  # a suite runs for hours, and its checks refuse a reading older than one
KEY_SETTLE_SECONDS=7200 # SOV-G21 wants a reading at least two hours after the cutover (sharedKeySettle of the suite)
KEY_READING="" KEY_WHY="" KEY_ID_FIELD="" KEY_SECRET_FIELD=""

keys_say() { # a sentence for the people who read the run: its log, and its summary
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then echo "Cloud keys: $*" >&2; printf 'Cloud keys: %s\n\n' "$*" >> "$GITHUB_STEP_SUMMARY"; else summ "Cloud keys: $*" >&2; fi
}
key_read() { # key_read KUBECONFIG ARGS...: kubectl, bounded, without its messages
  local cfg="$1"
  shift
  timeout -k 5 "${GATE_READ_SECONDS:-20}" kubectl --kubeconfig "$cfg" "$@" 2> /dev/null
}

own_key_of() { # own_key_of CLOUD NAME: a value of ownKey in the profile of the cloud's pack, one flow map on one line
  local f="$CANDIDATE_ROOT/infra/providers/$1/profile.yaml" map v
  [ -r "$f" ] && map="$(sed -n 's/^[^#]*ownKey: {\([^{}]*\)}.*/\1/p' "$f")" && [ -n "$map" ] && [ "$(wc -l <<< "$map")" = 1 ] || return 1
  v="$(tr ',' '\n' <<< "$map" | sed -n "s/^ *$2: *//p" | tr -d '" ')"
  [[ "$v" =~ ^[a-z][a-z0-9_]*$ ]] && echo "$v"
}

# key_pack CLOUD: the two fields of the cloud's own key. 3: the pack of this cloud cannot read its own keys, said in KEY_WHY.
key_pack() {
  local api
  KEY_ID_FIELD="" KEY_SECRET_FIELD=""
  [[ "$1" =~ ^[a-z][a-z0-9-]{0,62}$ ]] || { KEY_WHY="the installation names no cloud"; return 1; }
  api="$(own_key_of "$1" api)" || { KEY_WHY="the pack of the cloud $1 does not say that it reads its own keys: they are not measured"; return 3; }
  [ "$api" != none ] || { KEY_WHY="the pack of the cloud $1 cannot read its own keys: they are not measured"; return 3; }
  KEY_ID_FIELD="$(own_key_of "$1" keyIdField)" && KEY_SECRET_FIELD="$(own_key_of "$1" keySecretField)" \
    || { KEY_WHY="the pack of the cloud $1 does not name the fields of its own key"; return 1; }
}

# key_reading CLOUD FIRST REPLACED_AT KUBECONFIG NAMESPACE, after key_pack, with the credential as a JSON object on
# standard input: one reading into KEY_READING. 3: the cloud's keys cannot be read; 1: no reading, and KEY_WHY says why.
# FIRST is never asked with once its replacement is recorded: a call is a use, and its quiet time would start again.
key_reading() {
  local cred id
  KEY_READING=""
  cred="$(jq -ce --arg i "$KEY_ID_FIELD" --arg s "$KEY_SECRET_FIELD" '{($i): .[$i], ($s): .[$s]} | select(all(.[]; type == "string" and length > 0))' 2> /dev/null)" \
    || { KEY_WHY="the key in use could not be read"; return 1; }
  id="$(printf '%s' "$cred" | jq -r --arg i "$KEY_ID_FIELD" '.[$i]' 2> /dev/null)"
  [[ "$id" =~ ^[A-Z0-9]{8,32}$ ]] || { KEY_WHY="the id of the key in use has not the form of a key id"; return 1; }
  if [ -n "$3" ] && [ "$id" = "$2" ]; then
    KEY_WHY="the key in use is still the first one although its replacement is recorded: the cloud is not asked with it, for that would be a use of it"; return 1
  fi
  key_ask "$1" "$4" "$5" "$id" provider-identity own-key-inspect < <(printf '%s' "$cred" | jq -c '{credentials: .}' 2> /dev/null)
}

# key_ask CLOUD KUBECONFIG NAMESPACE ID PROGRAM ARGS...: the answer of the engine's PROGRAM, which gets standard input, as
# a reading in KEY_READING; the exit codes of key_reading. ID asked; where it is empty the program says which key did.
key_ask() {
  local cloud="$1" cfg="$2" ns="$3" id="$4" at rc
  shift 4
  at="$(date -u -d "@$(now)" +%Y-%m-%dT%H:%M:%SZ)" # before the call: a reading is never younger than it says
  KEY_READING="$(timeout -k 5 "$KEY_CALL_SECONDS" kubectl --kubeconfig "$cfg" -n "$ns" exec -i deploy/catalyst-api -- "/usr/local/bin/$1" "${@:2}" --provider "$cloud" 2> /dev/null \
    | jq -ce --arg at "$at" --arg id "$id" '(if $id == "" then .signedWith else $id end) as $id | {at: $at, signedWith: $id, keys: [.keys[] | {keyId, active}]} | select(any(.keys[]; .keyId == $id))' 2> /dev/null
    p=("${PIPESTATUS[@]}"); [ "${p[0]}" = 0 ] || exit "${p[0]}"; [ "${p[1]}" = 0 ] || exit 90)"
  rc=$?
  [ "$rc" != 0 ] || return 0
  KEY_READING=""
  case "$rc" in
    4) KEY_WHY="the engine cannot read the keys of the cloud $cloud: they are not measured"; return 3 ;;
    5) KEY_WHY="the key in use has not the right to read the keys of its user" ;;
    6) KEY_WHY="the cloud answered that a limit is reached" ;;
    7) KEY_WHY="the cloud does not know the user of the key in use" ;;
    8) KEY_WHY="the cloud refused the key in use" ;;
    20) KEY_WHY="the engine holds the key of the creation no longer (it keeps one it was given until the installation is ready)" ;;
    21) KEY_WHY="the key that the engine holds now is not the one of the creation: the cloud is not asked with it" ;;
    22) KEY_WHY="the engine kept no print of the key of the creation, so none can be told to be it" ;;
    23) KEY_WHY="the engine's secret store did not answer, and no other place has the key of the creation" ;;
    90) KEY_WHY="the answer is no list of keys that holds the key that asked" ;;
    124 | 137) KEY_WHY="no answer within $KEY_CALL_SECONDS seconds" ;;
    126 | 127) KEY_WHY="the engine is older than the program that reads the keys" ;;
    *) KEY_WHY="the program that reads the keys ended with exit code $rc" ;;
  esac
  return 1
}

key_add() { # key_add LIST: KEY_READING behind the readings of LIST, in one move: whoever reads the list meanwhile sees a whole one
  ( umask 077; printf '%s' "$KEY_READING" | jq -c --slurpfile l "$1" '. as $r | $l[0] | .readings += [$r]' > "$1.new" 2> /dev/null ) \
    && jq -se "$CLOUD_KEYS_SHAPE" "$1.new" > /dev/null 2>&1 && mv -f "$1.new" "$1" && return 0
  rm -f "$1.new"
  KEY_WHY="the reading is not one of ids, times and states alone"
  return 1
}

# key_region LIST: one reading of the installation itself, with the key its first region uses now (Secret
# flux-system/cloud-credentials; the cutover recorded which of its keys holds which field), added to LIST.
key_region() {
  local status cloud map
  KEY_WHY="the installation does not say which cloud it runs on"
  cloud="$(key_read "$KA" -n flux-system get configmap sovereign-variables -o json | jq -er '.data.PROVIDER' 2> /dev/null)" || return 1
  key_pack "$cloud" || return
  KEY_WHY="the installation's record of its cloud key could not be read"
  status="$(key_read "$KA" -n catalyst get configmap self-sovereign-cutover-status -o json | jq -ce '.data' 2> /dev/null)" || return 1
  KEY_WHY="the cutover has not recorded where the key in use lies"
  map="$(jq -ce '.["pivot.bootstrapSecretKeys"] | fromjson | select(type == "object" and length > 0 and all(.[]; type == "string"))' 2> /dev/null <<< "$status")" || return 1
  key_reading "$cloud" "$(jq -r '.firstKeyId' "$1")" "$(jq -r '.["cloudKey.replacedAt"] // ""' <<< "$status")" "$KA" catalyst-system \
    < <(key_read "$KA" -n flux-system get secret cloud-credentials -o json | jq -c --argjson map "$map" '.data as $d | $map | map_values($d[.] // "" | @base64d)' 2> /dev/null) || return
  key_add "$1"
}

key_tried() { # key_tried COMMAND...: a reading, tried three times; its exit code. 3 (not measured) is an answer
  local i rc
  for i in 1 2 3; do
    "$@"; rc=$?
    [ "$rc" = 1 ] && [ "$i" != 3 ] || return "$rc"
    sleep "$KEY_RETRY_SECONDS"
  done
}

# key_settle: SOV-G21 wants a reading of two hours after the cutover, so a run that comes earlier waits for the rest of
# them, before it reads, and says so once a minute. Only where that check is judged here: a whole run that waits at all, a
# manifest that holds the row with its needs met, and a key that is not this installation's alone (SOV-G20 judges that one).
key_settle() {
  local done left
  if part_one || discovery_run; then return 0; fi
  jq -e --arg c ",${ACCEPT_CAPABILITIES:-}," 'any(.checks[]; .id == "SOV-G21" and (.state == "required" or .state == "expected-fail")
    and (.runs_in | index("cloud")) and all(.needs[]?; . as $n | $c | contains(",\($n),")))' "${ACCEPT_MANIFEST:-/dev/null}" > /dev/null 2>&1 || return 0
  done="$(key_read "$KA" -n catalyst get configmap self-sovereign-cutover-status -o json \
    | jq -er '.data | select(.["cloudKey.shared"] != "false") | .cutoverFinishedAt // empty | sub("[.][0-9]+Z$"; "Z") | fromdate' 2> /dev/null)" || return 0
  left=$(( done + KEY_SETTLE_SECONDS + 60 - $(now) ))
  [ "$left" -le "$KEY_SETTLE_SECONDS" ] || left="$KEY_SETTLE_SECONDS"
  done=$(( $(now) + left ))
  while left=$(( done - $(now) )); [ "$left" -gt 0 ]; do
    echo "gate: waiting until the cutover ended two hours ago, when SOV-G21 wants the cloud keys read again; $(( (left + 59) / 60 )) minutes left" >&2
    sleep "$(( left < 50 ? left : 50 ))"
  done
}

key_refresh() { # key_refresh LIST: a reading every KEY_EVERY_SECONDS until it is stopped, and then its pause ends with it
  local s=""
  trap '[ -z "$s" ] || kill "$s" 2> /dev/null; exit 0' TERM
  while :; do
    sleep "$KEY_EVERY_SECONDS" & s=$!
    wait "$s"; s=""
    # In the background too, so that the end of the suite does not wait for a slow cloud.
    { key_tried key_region "$1" || echo "cloud keys: no reading at $(date -u +%H:%MZ): $KEY_WHY"; } & s=$!
    wait "$s"; s=""
  done
}

# with_key_readings LIST COMMAND...: the suite with a reading taken right before it and every half hour while it runs.
# They go into a copy of LIST that the suite reads and the run keeps ($SCRATCH/cloud-keys.json). Without a list nothing is read and the
# command runs as it is. A reading that fails never stops the run and is never replaced by anything: the list stays as it
# was handed over, and the suite itself refuses one whose last reading is older than an hour. Returns the command's exit code.
with_key_readings() {
  local list="$1" copy="$SCRATCH/$CLOUD_KEYS_FILE" log="$SCRATCH/cloud-keys.log" rc pid=""
  shift
  if [ -z "$list" ] || [ ! -s "$list" ]; then "$@"; return; fi
  ( umask 077; cat "$list" > "$copy.new" && mv -f "$copy.new" "$copy" ) || { keys_say "the list could not be copied, so no reading is taken"; "$@"; return; }
  export ACCEPT_CLOUD_KEY_LIST="$copy"
  key_settle
  key_tried key_region "$copy"; rc=$?
  case "$rc" in
    0) keys_say "read right before the suite; the list holds $(jq '.readings | length' "$copy") readings" ;;
    3) keys_say "$KEY_WHY. The list stays as it was handed over" ;;
    *) keys_say "no reading before the suite: $KEY_WHY. The list stays as it was handed over, and one older than an hour is refused" ;;
  esac
  # Its output goes to a file: a child that outlives it must not hold the pipe the suite writes into.
  if [ "$rc" != 3 ]; then key_refresh "$copy" > "$log" 2>&1 < /dev/null & pid=$!; fi
  "$@"; rc=$?
  if [ -n "$pid" ]; then kill -TERM "$pid" 2> /dev/null; wait "$pid" 2> /dev/null; cat "$log" >&2; fi
  return "$rc"
}

# cmd_cloud_key_run: see the head of this file; inner_live does the same in the Job.
cmd_cloud_key_run() {
  [ "${1:-}" = --out ] && [ -n "${2:-}" ] && [ "${3:-}" = -- ] && [ $# -gt 3 ] || usage
  SCRATCH="$2" KA="${ACCEPT_KUBECONFIG_A:-}" CANDIDATE_ROOT="${ACCEPT_REPO_ROOT:-$PWD}"
  shift 3
  mkdir -p "$SCRATCH" || die "the folder $SCRATCH cannot be written"
  rm -f "$SCRATCH/$CLOUD_KEYS_FILE"
  with_key_readings "${ACCEPT_CLOUD_KEY_LIST:-}" "$@"
}

key_flags() { # the flags of cloud-key-first and cloud-key-keep
  KEYS_FROM="" KEYS_STANDING="" DEPLOYMENT="" STORE="" RUN_OF_FLIGHT=""
  while [ $# -gt 1 ]; do
    case "$1" in --from) KEYS_FROM="$2" ;; --id) DEPLOYMENT="$2" ;; --store) STORE="$2" ;; --run) RUN_OF_FLIGHT="$2" ;; --standing) KEYS_STANDING="$2" ;; *) usage ;; esac
    shift 2
  done
  [ $# = 0 ] || usage
}

key_parent() { # key_parent LIST: the first reading of the installation DEPLOYMENT, as a new list in LIST
  local cfg="$GATE_PARENT_KUBECONFIG" cloud
  KEY_WHY="the parent's record of the installation could not be read"
  cloud="$(key_read "$cfg" -n catalyst exec deploy/catalyst-api -- sh -c 'cat "${CATALYST_DEPLOYMENTS_DIR:-/var/lib/catalyst/deployments}/$1.json"' sh "$DEPLOYMENT" \
    | jq -er '.request | [.regions[0].provider, .provider] | map(select(. != null and . != "")) | first' 2> /dev/null)" || return 1
  key_pack "$cloud" || return
  key_ask "$cloud" "$cfg" catalyst "" creation-key-inspect < <(printf '{"deploymentId":"%s"}\n' "$DEPLOYMENT") || return
  printf '%s' "$KEY_READING" | jq -c --arg d "$DEPLOYMENT" '{deploymentId: $d, firstKeyId: .signedWith, readings: []}' > "$1" 2> /dev/null && key_add "$1"
}

# cmd_cloud_key_first: see the head of this file.
cmd_cloud_key_first() {
  local d rc=0
  key_flags "$@"
  [[ "$DEPLOYMENT" =~ ^[0-9a-f]{16}$ ]] && [ -n "$STORE" ] && [ -n "$RUN_OF_FLIGHT" ] && [ -r "${GATE_PARENT_KUBECONFIG:-}" ] || usage
  umask 077
  d="$(mktemp -d)"
  ownci flight get -store "$STORE" -run "$RUN_OF_FLIGHT" -name cloud_key_list -to "$d/was" 2> /dev/null || rc=$?
  case "$rc" in 0 | 3) ;; *) rm -rf "$d"; keys_say "the flight store gives no answer (exit $rc), so no first reading is taken"; return 1 ;; esac
  # A flight that is played again keeps its first reading, for the one that is taken later is not from the beginning.
  if [ "$rc" = 0 ] && jq -se "$CLOUD_KEYS_SHAPE and .[0].deploymentId == \"$DEPLOYMENT\"" "$d/was" > /dev/null 2>&1; then
    rm -rf "$d"; echo "gate: the flight holds the list of this installation already" >&2; return 0
  fi
  key_tried key_parent "$d/list"; rc=$?
  if [ "$rc" = 0 ]; then
    if ownci flight put -store "$STORE" -run "$RUN_OF_FLIGHT" -name cloud_key_list -from "$d/list" > /dev/null; then
      keys_say "the first reading is taken, before the cutover"
    else
      KEY_WHY="the flight store did not take it" rc=1
    fi
  fi
  rm -rf "$d"
  case "$rc" in
    0) return 0 ;;
    3) keys_say "$KEY_WHY, and SOV-G20 and SOV-G21 are not proven for this installation"; return 0 ;;
    *) keys_say "no first reading: $KEY_WHY. Without one SOV-G20 and SOV-G21 cannot pass for this installation"; return 1 ;;
  esac
}

# cmd_cloud_key_keep: see the head of this file.
cmd_cloud_key_keep() {
  local d rc=0
  key_flags "$@"
  [ -n "$KEYS_FROM" ] || usage
  [ -s "$KEYS_FROM" ] || { echo "gate: this run added no reading of the cloud keys" >&2; return 0; }
  umask 077
  d="$(mktemp -d)"
  if [ -n "$RUN_OF_FLIGHT" ]; then
    ownci flight get -store "$STORE" -run "$RUN_OF_FLIGHT" -name cloud_key_list -to "$d/was" 2> /dev/null || rc=$?
  elif [ -n "$KEYS_STANDING" ]; then
    if [ -e "$KEYS_STANDING" ]; then cat "$KEYS_STANDING" > "$d/was" || rc=1; else rc=3; fi
  else
    rm -rf "$d"; keys_say "the readings of this run are kept nowhere: it has no flight and judges no installation that stands on this machine"; return 0
  fi
  KEY_WHY=""
  case "$rc" in
    0) # Only more readings: a list of another installation, or one that lost a reading, never takes the place of what is there.
      jq -se "$CLOUD_KEYS_SHAPE" "$KEYS_FROM" > /dev/null 2>&1 && jq -ne --slurpfile was "$d/was" --slurpfile new "$KEYS_FROM" \
        '$was[0] as $w | $new[0] as $n | $n.deploymentId == $w.deploymentId and $n.firstKeyId == $w.firstKeyId and $n.readings[:($w.readings | length)] == $w.readings' > /dev/null 2>&1 \
        || KEY_WHY="they do not carry on the list that is there" ;;
    3) [ -z "$RUN_OF_FLIGHT" ] && jq -se "$CLOUD_KEYS_SHAPE" "$KEYS_FROM" > /dev/null 2>&1 || KEY_WHY="there is no list that they carry on" ;;
    *) KEY_WHY="the list that is there cannot be read" ;;
  esac
  if [ -n "$KEY_WHY" ]; then :
  elif [ -n "$RUN_OF_FLIGHT" ]; then
    ownci flight put -store "$STORE" -run "$RUN_OF_FLIGHT" -name cloud_key_list -from "$KEYS_FROM" > /dev/null || KEY_WHY="the flight store did not take them"
  else
    cat "$KEYS_FROM" > "$KEYS_STANDING.new" && mv -f "$KEYS_STANDING.new" "$KEYS_STANDING" || KEY_WHY="the file of the standing installation could not be written"
  fi
  rm -rf "$d"
  [ -z "$KEY_WHY" ] || { keys_say "the readings of this run are not kept: $KEY_WHY"; return 1; }
  echo "gate: the list of the cloud keys is kept with $(jq '.readings | length' "$KEYS_FROM") readings" >&2
}

# ---------------------------------------------------------------- the record of part one, between the parts
store_put() { ownci flight put -store "$STORE" -run "$RUN_OF_FLIGHT" -name "$1" -from - > /dev/null; }
part_flags() { # the flags of seal and unseal
  RECORD="" UNTIL="" STORE="" RUN_OF_FLIGHT="" OUT_DIR="" DEPLOYMENT="" CANDIDATE=""
  while [ $# -gt 1 ]; do
    case "$1" in
      --record) RECORD="$2" ;; --until) UNTIL="$2" ;; --store) STORE="$2" ;; --run) RUN_OF_FLIGHT="$2" ;;
      --out) OUT_DIR="$2" ;; --deployment) DEPLOYMENT="$2" ;; --candidate) CANDIDATE="$2" ;; *) usage ;;
    esac
    shift 2
  done
  [ $# = 0 ] && [ -n "$STORE" ] && [ -n "$RUN_OF_FLIGHT" ] || usage
}
PARTIAL_SHAPE='.part == "one" and ([.env, .run_id, .deployment_id] | all(type == "string" and length > 0)) and (.checks | type == "array" and length > 0)
  and (.part_two_from | type == "string" and test("^([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z)?$"))'

cmd_seal() {
  local left by
  part_flags "$@"
  [ -n "$RECORD" ] && [ -n "$UNTIL" ] || usage
  if ! part_one || discovery_run; then die "only a run of part one that waited for the pause seals a record"; fi
  [[ "$RECORD" == *.partial.json ]] && jq -e "$PARTIAL_SHAPE" "$RECORD" > /dev/null 2>&1 || die "$RECORD is not the partial record of part one"
  left="$(minutes_until "$UNTIL")" || die "the end of the pause ('$UNTIL') cannot be read"
  if [ "$left" -lt "$PART_ONE_MARGIN_MINUTES" ]; then
    echo "gate-parent-job: part one ended $left minutes before the end of the pause ($UNTIL), and it must end $PART_ONE_MARGIN_MINUTES minutes before it: the run is halted and its partial record is not kept" >&2
    return 3
  fi
  # The program that judges a whole run is the one of this checkout, so it judges the run in two parts as well: part two
  # may start from a later checkout, or from a candidate that was cut before the rule. Named here, under the seal.
  by="$(git -C "$TOOLS" rev-parse HEAD 2> /dev/null)" && [[ "$by" =~ ^[0-9a-f]{40}$ ]] || die "the commit of this checkout cannot be read: the record would name no program that judges it"
  jq --arg by "$by" '.judged_by = $by' "$RECORD" > "$RECORD.new" && mv "$RECORD.new" "$RECORD" || die "the judging program could not be written into $RECORD"
  # The record goes in last: a store that holds it holds its digest and both times too.
  printf '%s' "$UNTIL" | store_put hold_until && jq -j 'if .part_two_from == "" then "none" else .part_two_from end' "$RECORD" | store_put part_two_from \
    && sha256sum < "$RECORD" | cut -d' ' -f1 | store_put partial_sha256 \
    && gzip -nc "$RECORD" | store_put partial_record || die "the partial record could not be kept in the flight store"
  echo "part one is sealed, $left minutes before the end of the pause ($UNTIL)"
}

cmd_unseal() {
  local f name from t
  part_flags "$@"
  [ -n "$OUT_DIR" ] || usage
  mkdir -p "$OUT_DIR" || die "the folder $OUT_DIR cannot be written"
  # Too early is refused before anything is noted: the end of this dispatch then keeps the store for the next one.
  ownci flight get -store "$STORE" -run "$RUN_OF_FLIGHT" -name part_two_from -to "$OUT_DIR/part_two_from" || die "no sealed record of part one: part_two_from is not in the flight store of $RUN_OF_FLIGHT"
  from="$(cat "$OUT_DIR/part_two_from")"
  if [ "$from" != none ]; then
    minutes_until "$from" > /dev/null || die "the time from which part two may start ('$from') cannot be read"
    t="$(date -u -d "$from" +%s)"
    [ "$(now)" -ge "$t" ] || die "part two may start from $from on: a check of it needs an installation of that age. Nothing is judged and the store stays"
  fi
  now | store_put part_two_began || die "the start of part two could not be noted in the flight store of $RUN_OF_FLIGHT"
  for f in partial_record partial_sha256; do
    ownci flight get -store "$STORE" -run "$RUN_OF_FLIGHT" -name "$f" -to "$OUT_DIR/$f" || die "no sealed record of part one: $f is not in the flight store of $RUN_OF_FLIGHT"
  done
  gzip -dc < "$OUT_DIR/partial_record" > "$OUT_DIR/partial.json" && [ "$(sha256sum < "$OUT_DIR/partial.json" | cut -d' ' -f1)" = "$(cat "$OUT_DIR/partial_sha256")" ] \
    || die "the sealed record of part one is not the one part one wrote (its SHA-256 differs)"
  jq -e "$PARTIAL_SHAPE" "$OUT_DIR/partial.json" > /dev/null 2>&1 || die "the sealed file is not a partial record of part one"
  jq -e --arg f "$from" '.part_two_from == (if $f == "none" then "" else $f end)' "$OUT_DIR/partial.json" > /dev/null || die "the sealed record names another time for part two than the flight store"
  jq -e --arg d "$DEPLOYMENT" --arg c "$CANDIDATE" '.deployment_id == $d and (.candidate.id // "") == $c' "$OUT_DIR/partial.json" > /dev/null \
    || die "the sealed record of part one is of another deployment or candidate than this run names"
  judge_of "$OUT_DIR/partial.json" > /dev/null
  name="$(jq -r '"\(.env)-\(.run_id)"' "$OUT_DIR/partial.json")"
  [[ "$name" =~ ^[A-Za-z0-9][A-Za-z0-9.-]*$ ]] || die "the sealed record names no run"
  mv "$OUT_DIR/partial.json" "$OUT_DIR/$name.partial.json" && rm -f "$OUT_DIR/partial_record" "$OUT_DIR/part_two_from"
  echo "$OUT_DIR/$name.partial.json"
}

# The rule by which one record is complete, and the module of the program that holds it.
JUDGE_MODULE=tests/acceptance/sovereign
JUDGE_RULE="$JUDGE_MODULE/internal/suite/record_complete.go"
judge_of() { # $1 a partial record: prints the commit of the program that judges it
  jq -er '.judged_by | strings | select(test("\\A[0-9a-f]{40}\\z"))' "$1" 2> /dev/null \
    || die "the record of part one names no program that judges it (judged_by, the commit of its workflow): nothing is judged; start a new installation with this workflow"
}

cmd_judge() {
  local partial="" cand="" to="" by commit rule about
  while [ $# -gt 1 ]; do
    case "$1" in --partial) partial="$2" ;; --candidate) cand="$2" ;; --out) to="$2" ;; *) usage ;; esac
    shift 2
  done
  [ $# = 0 ] && [ -n "$partial" ] && [ -n "$cand" ] && [ -n "$to" ] || usage
  by="$(judge_of "$partial")" || exit 1
  [ "$(git -C "$TOOLS" rev-parse --is-shallow-repository 2> /dev/null)" = false ] || die "this checkout holds no whole history: the program $by cannot be looked up in it"
  git -C "$TOOLS" cat-file -e "$by^{commit}" 2> /dev/null || die "the program that judges the record of part one, commit $by, is not in the repository"
  # Only what was merged before this run may judge: a commit of a branch could hold any rule.
  git -C "$TOOLS" merge-base --is-ancestor "$by" HEAD || die "the program that judges the record of part one, commit $by, is not in the history of this workflow's commit"
  rule="$(git -C "$TOOLS" log -1 --format=%H "$by" -- "$JUDGE_RULE")"
  [ -n "$rule" ] && git -C "$TOOLS" cat-file -e "$by:$JUDGE_RULE" 2> /dev/null || die "the program of commit $by has no rule for a complete record ($JUDGE_RULE)"
  commit="$(git -C "$cand" rev-parse HEAD)" || die "the commit of the candidate cannot be read"
  about="The record is judged by the program of commit $by, the one of part one's workflow."
  git -C "$cand" merge-base --is-ancestor "$rule" "$commit" 2> /dev/null \
    || about="$about The candidate $commit is older than the rule of that program (last changed in $rule): the candidate's own program is not asked."
  rm -rf "$to"; mkdir -p "$to/src" && to="$(cd "$to" && pwd)" || die "the folder $to cannot be written"
  git -C "$TOOLS" archive --format=tar "$by" -- "$JUDGE_MODULE" | tar -x -C "$to/src" \
    && ( cd "$to/src/$JUDGE_MODULE" && go build -o "$to/program" ./cmd/sovereign-acceptance ) || die "the program of commit $by could not be built"
  rm -rf "$to/src"
  printf '%s\n' "$about" | tee "$to/about"
}

cmd_complete() {
  local judge="" manifest="" rc
  while [ $# -gt 1 ]; do
    case "$1" in --judge) judge="$2" ;; --manifest) manifest="$2" ;; *) usage ;; esac
    shift 2
  done
  [ $# = 1 ] && [ -n "$judge" ] && [ -n "$manifest" ] || usage
  [ -x "$judge/program" ] && [ -s "$judge/about" ] || die "there is no program to judge the record with: the step judge did not run"
  "$judge/program" record-complete --manifest "$manifest" "$1"; rc=$?
  cat "$judge/about"
  case "$rc" in
    0) ;;
    1) die "the record does not name every check it owes" ;;
    *) die "the record could not be judged (exit code $rc of the program): this says nothing about its checks" ;;
  esac
}

# The suite joins the two parts; this reads its result beside the partial record once more, so that a fault of the join
# cannot turn what part one saw into a PASS.
cmd_joined() {
  local bad
  [ $# = 2 ] || usage
  bad="$(jq -rn --slurpfile p "$1" --slurpfile r "$2" '
    def rank: {"PASS": 0, "SKIP": 1, "FAIL": 2}[tostring] // -1;       # an unknown word is better than no result
    def counted: group_by([.journey, .id, .name, .status]) | map({key: (.[0] | [.journey, .id, .name, .status] | map(tostring) | join(" ")), value: length}) | from_entries;
    # What part two adds to: every other field of the run is one of part one. The first nine are the partial record alone.
    ["part", "judged_by", "part_two_from", "regions", "region_ips", "logins", "organization_namespaces", "peer_logins", "unmet_needs", "checks", "steps", "journeys", "result", "finished_at"] as $grows
    | $p[0] as $p | $r[0] as $r | [$r.checks[]?] as $checks | ([$r.steps[]?] | counted) as $steps
    | (if $p.part != "one" then "the first file is not a partial record of part one" else empty end),
      (if $r | has("part") then "the record is a partial one" else empty end),
      (([$p, $r] | map(keys) | add | unique)[] as $k | select(($grows | index([$k])) == null and $p[$k] != $r[$k]) | "\($k) is not the one of part one"),
      ($p.checks[] as $c | [$checks[] | select(.id == $c.id)] as $now
        | if ($now | length) != 1 then "\($c.id) of part one is missing or there more than once"
          elif $now[0].state_at_run != $c.state_at_run then "\($c.id) was \($c.state_at_run) in part one and is \($now[0].state_at_run) in the record"
          elif ($now[0].status | rank) < ($c.status | rank) then "\($c.id) was \($c.status) in part one and is \($now[0].status) in the record"
          else empty end),
      ([$p.steps[]?] | counted | to_entries[] | select(($steps[.key] // 0) < .value) | "the step \(.key) of part one is missing or has another result"),
      (($p.journeys // {}) | to_entries[] | select(($r.journeys[.key] | rank) < (.value | rank)) | "the journey \(.key) was \(.value) in part one and is \($r.journeys[.key] // "missing") in the record"),
      # A step of a check has the check as its journey; a check that could not be judged has one too, of status SKIP.
      (def judged: [.steps[]? | select(.journey as $j | any($checks[]; .id == $j))] | length;
        select(($r | judged) <= ($p | judged)) | "part two judged no check: the record holds no step of a check beyond those of part one"),
      (select($p.result != "PASS" and $r.result != "FAIL") | "part one was \($p.result) and the record is \($r.result)")')" \
    || die "the two records could not be compared"
  [ -z "$bad" ] || { sed 's/^/gate-parent-job: joined: /' <<< "$bad" >&2; return 1; }
  echo "the record carries part one on"
}

cmd_blank() { # stdin to stdout without the password of the mailbox file $1
  local pw quoted l
  [ $# = 1 ] || usage
  pw="$(jq -er '.password | strings | select(length > 0)' "$1" 2> /dev/null)" || die "the mailbox file names no password: nothing is printed"
  quoted="$(jq -r '.password | tojson | .[1:-1]' "$1")"
  while IFS= read -r l || [ -n "$l" ]; do l="${l//"$pw"/[blanked]}"; printf '%s\n' "${l//"$quoted"/[blanked]}"; done
}

# ---------------------------------------------------------------- in the Job: container probe
cmd_probe() {
  local deadline=$(( $(date +%s) + ${GATE_PROBE_WAIT_MINUTES:-1080} * 60 )) d="$SCRATCH/probe" rc said=0
  mkdir -p "$SCRATCH/home" "$SCRATCH/tmp"
  while [ ! -e "$SHARED/probe.go" ] && [ ! -e "$SHARED/probe.skip" ]; do
    [ "$(date +%s)" -ge "$deadline" ] && { echo "no sign of the container gate; the probe did not run"; exit 0; }
    if [ $(( $(date +%s) - said )) -ge 50 ]; then
      echo "probe: waiting for the container gate to start the browser probe, at most $(( (deadline - $(date +%s) + 59) / 60 )) minutes more"
      said="$(date +%s)"
    fi
    sleep 5
  done
  [ -e "$SHARED/probe.go" ] || { echo "the container gate skipped the probe"; exit 0; }
  mkdir -p "$d"
  cp "$SECRET_DIR/sso-zero-click-probe.mjs" "$d/probe.mjs"
  ln -sfn /opt/probe/node_modules "$d/node_modules"
  (cd "$d" && node "$d/probe.mjs" --fqdn "$ENV_LABEL.omani.works" --session-file "$SHARED/session" \
    --result-file "$SHARED/result.json") > "$SHARED/probe.log" 2>&1
  rc=$?
  echo "$rc" > "$SHARED/probe.rc"
  touch "$SHARED/probe.done"
  cat "$SHARED/probe.log"
  echo "probe exit code $rc"
}

# ---------------------------------------------------------------- self-test
self_test() {
  local T fails=0 n=0 o
  T="$(mktemp -d)"
  trap 'rm -rf "$T"' RETURN
  # The cases state the run's environment themselves: a GitHub runner sets GITHUB_ACTIONS, the
  # step summary and the attempt of a re-run (2 and more), and a job may set GATE_*, ACCEPT_* or
  # a session. None of them may change what a case sees, so every variable the script or the
  # stand-in reads is cleared here, and the attempt is 1 unless a case sets it.
  local v
  for v in $(compgen -e); do
    case "$v" in
      GITHUB_* | GATE_* | ACCEPT_* | STUB_* | ENV_LABEL | CANDIDATE_COMMIT | CANDIDATE_ID | CATALYST_SESSION) unset "$v" ;;
    esac
  done
  export GITHUB_RUN_ATTEMPT=1
  ok() { n=$((n + 1)); if [ "$1" = 0 ]; then echo "ok   $2"; else echo "FAIL $2"; fails=$((fails + 1)); fi; }
  # A stand-in kubectl, the only one the cases reach (first on PATH; the parent kubeconfig is a
  # file of the test). STUB_FAIL_TIMES lost connections first, then STUB_FINAL (ok, forbidden,
  # exists). It writes every call into calls, the Job state from job.state, the log from log.txt;
  # the Pod's container gate is in the state STUB_GATE, the container probe (when STUB_PROBE is
  # set) in the state STUB_PROBE, a JSON object; STUB_HANG: following the log never ends the Job;
  # STUB_UNSCHEDULED: the Pod is Pending, not scheduled, with that message and no container status; STUB_POD: the whole answer.
  # The regions (kubeconfigs $T/sec/ka and kb): `config view` prints the server of the file; STUB_DOWN
  # (a or b) cannot be reached; STUB_CHAIN is the status ConfigMap (down: not reached, missing: NotFound,
  # seq: one line of chain.seq per reading, then its last line); while the file clock exists (the stub
  # clock of a case), every reading of it moves that clock one minute on.
  # A stand-in getent answers the names of the file dns ("<name> <address>...").
  mkdir -p "$T/bin"
  cat > "$T/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
S="$STUB_DIR"
k=""; p=""; for x in "$@"; do [ "$p" = --kubeconfig ] && k="$x"; p="$x"; done
if [ "${1:-}" = config ]; then sed -n 's/^ *server: *//p' "$k" | head -n 1; exit 0; fi
echo "$*" >> "$S/calls"
c=$(cat "$S/count" 2>/dev/null || echo 0); c=$((c + 1)); echo "$c" > "$S/count"
if [ "$c" -le "${STUB_FAIL_TIMES:-0}" ]; then echo 'Unable to connect to the server: http2: client connection lost' >&2; exit 1; fi
case "${STUB_FINAL:-ok}" in
  forbidden) echo 'Error from server (Forbidden): jobs.batch is forbidden' >&2; exit 1 ;;
  exists) echo 'Error from server (AlreadyExists): jobs.batch "x" already exists' >&2; exit 1 ;;
esac
if [ -n "${STUB_DOWN:-}" ] && [ "$k" = "$S/sec/k$STUB_DOWN" ]; then
  echo "Unable to connect to the server: dial tcp $(sed -n 's#^ *server: *https://##p' "$k"): i/o timeout" >&2; exit 1
fi
a=" $* "
case "$a" in
  *" get namespace kube-system -o jsonpath="*) echo 2026-11-19T20:00:00Z ;;
  *" get namespace kube-system -o name "*) echo namespace/kube-system ;;
  *" get configmap self-sovereign-cutover-status -o json "*) cat "$S/ckeys/status" 2>/dev/null || exit 1 ;;
  *" get configmap sovereign-variables -o json "*) cat "$S/ckeys/variables" 2>/dev/null || exit 1 ;;
  *" get secret cloud-credentials -o json "*) cat "$S/ckeys/secret" 2>/dev/null || exit 1 ;;
  *" exec deploy/catalyst-api -- sh -c "*CATALYST_DEPLOYMENTS_DIR*" sh 0123456789abcdef ") cat "$S/ckeys/record" ;;
  *" exec deploy/catalyst-api -- sh -c "*CATALYST_TOFU_WORKDIR*" sh 0123456789abcdef ") cat "$S/ckeys/tfvars" ;;
  *" exec -i deploy/catalyst-api -- /usr/local/bin/provider-identity own-key-inspect --provider "*) exec "$S/ckeys/cloud" "${!#}" ;;
  *" exec -i deploy/catalyst-api -- /usr/local/bin/creation-key-inspect --provider "*) exec "$S/ckeys/finder" "${!#}" ;;
  *" get configmap self-sovereign-cutover-status "*releaseHold*) cat "$S/hold" 2>/dev/null ;;
  *" get configmap self-sovereign-cutover-status "*)
    [ ! -f "$S/clock" ] || echo $(( $(cat "$S/clock") + 60 )) > "$S/clock"
    case "${STUB_CHAIN:-true||}" in
      down) echo 'Unable to connect to the server: dial tcp 203.0.113.1:6443: i/o timeout' >&2; exit 1 ;;
      missing) echo 'Error from server (NotFound): configmaps "self-sovereign-cutover-status" not found' >&2; exit 1 ;;
      seq) i=$(( $(cat "$S/chain.n" 2>/dev/null || echo 0) + 1 )); echo "$i" > "$S/chain.n"
           l="$(sed -n "${i}p" "$S/chain.seq")"; printf '%s' "${l:-$(tail -n 1 "$S/chain.seq")}" ;;
      *) printf '%s' "${STUB_CHAIN:-true||}" ;;
    esac ;;
  *" get nodes "*) r="$(basename "$k" .yaml)"; f="$S/nodes${r#k}.json"; if [ -f "$f" ]; then cat "$f"; else echo '{"items": []}'; fi ;;
  *" get configmap infrastructure-facts "* | *" get configmap cilium-config "* | *" get configmap sovereign-network-registry "*)
    if [ -n "${STUB_NO_RECORD:-}" ]; then echo 'Error from server (Forbidden): configmaps is forbidden' >&2; exit 1; fi
    r="$(basename "$k" .yaml)"; f="${a#* get configmap }"; f="$S/${f%% *}${r#k}.json"; [ ! -f "$f" ] || cat "$f" ;;
  *" create -f "*) f="${a#* create -f }"; f="${f%% *}"; cp "$f" "$S/created-$(basename "$f")"; echo created ;;
  *" get job "*"-pull "*) printf '{"metadata": {"name": "j-pull", "uid": "uid-pull-job"}}\n' ;;
  *" get job "*) printf '{"metadata": {"name": "j", "uid": "uid-job"}, "status": {%s}}\n' "$(cat "$S/job.state" 2>/dev/null)" ;;
  *" get pods "*) [ "$(grep -c ' get pods ' "$S/calls")" -gt "${STUB_NO_POD:-0}" ] || { echo '{"items": []}'; exit 0; }
    if [ -n "${STUB_POD:-}" ]; then echo "$STUB_POD"; exit 0; fi
    g="${STUB_GATE:-running}"; [ ! -s "$S/job.state" ] || g=terminated
    p=""; [ -z "${STUB_PROBE:-}" ] || p=', {"name": "probe", "state": '"$STUB_PROBE"'}'
    if [ -n "${STUB_UNSCHEDULED:-}" ]; then
      echo '{"items": [{"metadata": {"name": "p", "uid": "uid-pod"}, "spec": {"containers": [{"name": "gate"}, {"name": "probe"}]}, "status": {"phase": "Pending", "conditions": [{"type": "PodScheduled", "status": "False", "reason": "Unschedulable", "message": "'"$STUB_UNSCHEDULED"'"}]}}]}'
    else
      echo '{"items": [{"metadata": {"name": "p", "uid": "uid-pod"}, "status": {"phase": "Running", "containerStatuses": [{"name": "gate", "state": {"'"$g"'": {}}}'"$p"']}}]}'
    fi ;;
  *" logs -f "*) cat "$S/log.txt"; [ -n "${STUB_HANG:-}" ] || echo '"succeeded": 1' > "$S/job.state" ;;
  *" logs "*) cat "$S/log.txt" ;;
  *" delete "*) echo deleted ;;
  *) echo "stub: $*" >&2; exit 3 ;;
esac
STUB
  cat > "$T/bin/getent" <<'STUB'
#!/usr/bin/env bash
[ "$1" = ahostsv4 ] || exit 2
v="$(awk -v n="$2" '$1 == n {for (i = 2; i <= NF; i++) print $i}' "$STUB_DIR/dns" 2>/dev/null)"
[ -n "$v" ] || exit 2
for x in $v; do printf '%s STREAM %s\n%s DGRAM\n%s RAW\n' "$x" "$2" "$x" "$x"; done
STUB
  chmod +x "$T/bin/kubectl" "$T/bin/getent"
  reset_stub() { rm -f "$T/calls" "$T/count" "$T/created-"* "$T/job.state"; : > "$T/calls"; }
  export STUB_DIR="$T" GATE_PARENT_BACKOFF=0 GATE_POLL_SECONDS=0 GATE_OWNER_SECONDS=0 GATE_PARENT_TRIES=6
  export PATH="$T/bin:$PATH" GATE_PARENT_KUBECONFIG="$T/parent.yaml"
  echo "parent-credential-xyz" > "$T/parent.yaml"
  calls() { wc -l < "$T/calls" | tr -d ' '; }
  calls_of() { grep -c -F -e "$1" "$T/calls"; } # how many calls hold $1
  [ "$(command -v kubectl)" = "$T/bin/kubectl" ]; ok $? "the cases reach only the stand-in kubectl"

  # execution
  [ "$(cmd_execution '')" = hosted ]; ok $? "execution: empty means hosted"
  [ "$(cmd_execution hosted)" = hosted ]; ok $? "execution: hosted"
  [ "$(cmd_execution parent)" = parent ]; ok $? "execution: parent"
  ( cmd_execution runner-label ) 2>/dev/null; [ $? = 2 ]; ok $? "execution: another value is refused with exit code 2"

  # the bounded retry
  reset_stub; STUB_FAIL_TIMES=2 STUB_FINAL=ok pk get job x >/dev/null 2>&1; [ $? = 0 ] && [ "$(calls)" = 3 ]
  ok $? "retry: two lost connections, then the answer: 3 calls, done"
  reset_stub; STUB_FAIL_TIMES=99 pk get job x >/dev/null 2>&1; [ $? = 1 ] && [ "$(calls)" = 6 ]
  ok $? "retry: the bound: 6 calls, then failed"
  reset_stub; STUB_FAIL_TIMES=0 STUB_FINAL=forbidden pk get job x >/dev/null 2>&1; [ $? = 1 ] && [ "$(calls)" = 1 ]
  ok $? "retry: a refusal is not tried again"
  reset_stub; STUB_FAIL_TIMES=1 STUB_FINAL=exists pk create -f "$T/parent.yaml" >/dev/null 2>&1; [ $? = 0 ] && [ "$(calls)" = 2 ]
  ok $? "retry: AlreadyExists after a lost connection is the create of the attempt before"
  reset_stub; STUB_FAIL_TIMES=0 STUB_FINAL=exists pk create -f "$T/parent.yaml" >/dev/null 2>&1; [ $? = 1 ]
  ok $? "retry: AlreadyExists at the first attempt is a conflict"

  # the input preflight, with or without the prefix the flight checklist prints
  [ "$(cmd_preflight 'PREFLIGHT=2026-11-19T20:41:00Z;servers=3/20/17,volumes=12/50/38')" = '2026-11-19T20:41:00Z;servers=3/20/17,volumes=12/50/38' ]
  ok $? "preflight: the prefix PREFLIGHT= is taken off"
  [ "$(cmd_preflight '2026-11-19T20:41:00Z;servers=3/20/17,volumes=12/50/38')" = '2026-11-19T20:41:00Z;servers=3/20/17,volumes=12/50/38' ] && [ -z "$(cmd_preflight '')" ]
  ok $? "preflight: a value without the prefix and an empty one stay as they are"

  # the addresses of the install: the API servers of the kubeconfigs and the gateway hosts in the DNS, nothing dialed
  mkdir -p "$T/sec" "$T/scr" "$T/sh"
  cp "$TOOLS/scripts/gate-outside-dial.py" "$T/sec/"
  printf 'apiVersion: v1\nclusters:\n- cluster:\n    server: https://203.0.113.1:6443\n  name: a\n' > "$T/sec/ka"
  printf 'apiVersion: v1\nclusters:\n- cluster:\n    server: https://203.0.113.24:6443\n  name: b\n' > "$T/sec/kb"
  sed 's#https://203.0.113.24:6443#https://api-b.example.org:6443#' "$T/sec/kb" > "$T/kb-name"
  printf '%s\n' 'console.hw399.omani.works 203.0.113.35' 'auth.hw399.omani.works 203.0.113.35' \
    'marketplace.hw399.omani.works 203.0.113.36' 'api-b.example.org 203.0.113.25' 'console.hw400.omani.works' > "$T/dns"
  [ "$(GATE_KUBECONFIG_A="$T/sec/ka" GATE_KUBECONFIG_B="$T/sec/kb" cmd_targets --env hw399 2>/dev/null)" = 203.0.113.1,203.0.113.24,203.0.113.35,203.0.113.36 ]
  ok $? "targets: the API servers of both kubeconfigs and the gateway addresses in the DNS, sorted, each once"
  [ "$(GATE_KUBECONFIG_A="$T/sec/ka" GATE_KUBECONFIG_B="$T/kb-name" cmd_targets --env hw399 2>/dev/null)" = 203.0.113.1,203.0.113.25,203.0.113.35,203.0.113.36 ]
  ok $? "targets: an API server named by a host name is resolved"
  ( GATE_KUBECONFIG_A="$T/sec/ka" GATE_KUBECONFIG_B="$T/sec/kb" cmd_targets --env hw400 ) > "$T/t3.out" 2>&1
  [ $? = 1 ] && grep -q 'console.hw400.omani.works has no IPv4 address' "$T/t3.out"
  ok $? "targets: a console the DNS does not resolve stops before any Job"

  # the run's NetworkPolicy: the addresses in, one exact /32 each out, TCP 6443, 443, 80, 8080 to 8082 and 8443 to 8445 and UDP and TCP 53 only, the Pods of the run's Job only
  cmd_policy gate-9-1-live-abcdef ' 203.0.113.35, 203.0.113.1,203.0.113.1' > "$T/pol.json"
  jq -e '.kind == "NetworkPolicy" and .metadata.namespace == "acceptance-gate" and .metadata.name == "gate-9-1-live-abcdef"
    and .spec.podSelector == {"matchLabels": {"batch.kubernetes.io/job-name": "gate-9-1-live-abcdef"}} and .spec.policyTypes == ["Egress"]
    and .spec.egress == [{"to": [{"ipBlock": {"cidr": "203.0.113.1/32"}}, {"ipBlock": {"cidr": "203.0.113.35/32"}}],
                          "ports": [{"protocol": "TCP", "port": 6443}, {"protocol": "TCP", "port": 443}, {"protocol": "UDP", "port": 53}, {"protocol": "TCP", "port": 53}, {"protocol": "TCP", "port": 80}, {"protocol": "TCP", "port": 8080}, {"protocol": "TCP", "port": 8081}, {"protocol": "TCP", "port": 8082}, {"protocol": "TCP", "port": 8443}, {"protocol": "TCP", "port": 8444}, {"protocol": "TCP", "port": 8445}]}]' "$T/pol.json" > /dev/null
  ok $? "policy: each address once as an exact /32, TCP 6443, 443, 80, 8080 to 8082 and 8443 to 8445 and UDP and TCP 53 only, for the Pods of the run's Job only"
  local bad_t rc_t=0
  for bad_t in '' ' , ' '203.0.113.0/24' '0.0.0.0' '203.0.113.256' '127.0.0.1' '224.0.0.1' 'console.hw399.omani.works' '203.0.113.1,*'; do
    ( cmd_policy gate-9-1-live-abcdef "$bad_t" ) > /dev/null 2>&1; [ $? = 2 ] || { echo "not refused: '$bad_t'"; rc_t=1; }
  done
  ok "$rc_t" "policy: no address, a range, an address that is no host's or a name: exit code 2"

  # the waits of the Job: bounded, one line per pass, and a region that cannot be read ends the run with its address and error
  live() { ( export STUB_DOWN="$1" STUB_CHAIN="$2" GATE_UNREAD_MINUTES=0 GATE_CHAIN_MINUTES=0
             SECRET_DIR="$T/sec" SCRATCH="$T/scr" SHARED="$T/sh" GATE_WAIT_SECONDS=0 GATE_READ_SECONDS=5
             inner_setup; live_wait; echo "live_wait=$?" ) 2>&1; }
  live b 'true||' > "$T/w1.out"
  grep -q '^gate: region a (203.0.113.1) read for the first time at ' "$T/w1.out" \
    && grep -qx 'GATE-ERROR region b (203.0.113.24) could not be read for 0 minutes: Unable to connect to the server: dial tcp 203.0.113.24:6443: i/o timeout' "$T/w1.out" \
    && grep -qx 'GATE-OUTPUT chain=unreachable' "$T/w1.out" && grep -qx 'live_wait=1' "$T/w1.out" && ! grep -q 'born=' "$T/w1.out"
  ok $? "wait: a region not read ends the run at once with its name, its address and the error; the first reading is logged"
  live '' down > "$T/w2.out"
  grep -qx 'GATE-OUTPUT born=2026-11-19T20:00:00Z' "$T/w2.out" && grep -qx 'GATE-OUTPUT chain=unreachable' "$T/w2.out" \
    && grep -qx 'GATE-ERROR region a (203.0.113.1) could not be read for 0 minutes: Unable to connect to the server: dial tcp 203.0.113.1:6443: i/o timeout' "$T/w2.out" \
    && grep -qx 'live_wait=1' "$T/w2.out" && ! grep -q 'chain=timeout' "$T/w2.out"
  ok $? "wait: region a not read during the wait for the hand-over chain ends the wait at once, not after 180 minutes"
  live '' missing > "$T/w3.out"
  grep -q '^gate: waiting for the hand-over chain, read in region a (203.0.113.1): the status ConfigMap could not be read: Error from server (NotFound): .*; region b (203.0.113.24) answers; 0 minutes left$' "$T/w3.out" \
    && grep -qx 'GATE-OUTPUT chain=not-ended' "$T/w3.out" && ! grep -q 'unreachable' "$T/w3.out"
  ok $? "wait: a region whose server answers with an error is read, not unreachable; the wait ends at its bound"
  live '' '||5' > "$T/w4.out"
  [ "$(grep -c '^gate: waiting for the hand-over chain, read in region a (203.0.113.1): not ended, current step: 5; region b (203.0.113.24) answers; ' "$T/w4.out")" = 1 ] \
    && grep -q '^gate: region b (203.0.113.24) read for the first time at ' "$T/w4.out" && grep -qx 'GATE-OUTPUT chain=not-ended' "$T/w4.out"
  ok $? "wait: every pass prints what it waits for, with both regions"
  live '' 'true||' > "$T/w5.out"
  grep -qx 'GATE-OUTPUT chain=complete' "$T/w5.out" && grep -qx 'live_wait=0' "$T/w5.out"
  ok $? "wait: a completed hand-over chain lets the suite run"

  # The job live in each state the wait ends in, in the Job (inner_live), with a stub status read one
  # line of chain.seq a minute on a stub clock, and a stand-in suite that writes a record of result PASS
  # and the names of the ACCEPT_ inputs it was given; then chain_plan with that record, as the workflow
  # applies it. For each: whether the suite ran (with exactly its inputs of today), the state, the commit
  # decision and the result word. The status is the engine's (cutoverreconcile.Decide):
  # cutoverComplete|failedStep|currentStep|autoRetryHalted|autoRetryStep|autoRetryCount|autoRetryLimit|autoRetryNextAt
  # Its outside-addresses answers from the documents the job wrote: every region file must hold the nodes and the three
  # ConfigMaps. How an address is chosen is the suite's own, and tested there (outside_address_test.go).
  cat > "$T/bin/sovereign-acceptance" <<'STUB'
#!/usr/bin/env bash
if [ "${1:-}" = outside-addresses ]; then
  # the program of a release older than the subcommand
  [ -z "${STUB_OLD_PROGRAM:-}" ] || { echo "usage: sovereign-acceptance run|discover|mint-session|waf-proof [flags]  (see README.md)" >&2; exit 2; }
  # an error of the program: its exit code and its message
  [ -z "${STUB_OUTSIDE_RC:-}" ] || { echo "$STUB_OUTSIDE_ERR" >&2; exit "$STUB_OUTSIDE_RC"; }
  shift; [ "$#" = 2 ] || exit 2; list=""
  for f in "$@"; do
    r="$(basename "$f" .json)"
    [ "$(jq -s -c '[.[] | .metadata.name // "nodes"]' "$f")" = '["nodes","infrastructure-facts","cilium-config","sovereign-network-registry"]' ] \
      || { echo "outside-addresses: no control-plane node of region $r has an ExternalIP address" >&2; exit 2; }
    list="$list,$(jq -r -s --arg r "$r" '.[1].data["facts.auto.tfvars.json"] | fromjson | .control_plane_public_ips_json | fromjson | .[$r]' "$f")"
  done
  echo "${list#,}"; exit 0
fi
d=""; p=""; for x in "$@"; do [ "$p" = --record-dir ] && d="$x"; p="$x"; done
echo "$(env | sed -n 's/^\(ACCEPT_[A-Z0-9_]*\)=.*/\1/p' | sort | paste -sd' ') capabilities=${ACCEPT_CAPABILITIES:-}" > "$STUB_DIR/suite.env"
echo "ACCEPTANCE run env=$ENV_LABEL result=PASS"
printf '{"result": "PASS"}\n' > "$d/stub.json"
STUB
  chmod +x "$T/bin/sovereign-acceptance"
  mkdir -p "$T/cand"; echo "stand-in session" > "$T/sec/session"
  local inputs='ACCEPT_CAPABILITIES ACCEPT_CONSOLE ACCEPT_KUBECONFIG_A ACCEPT_KUBECONFIG_B ACCEPT_MANIFEST ACCEPT_REPO_ROOT ACCEPT_RUN_IN capabilities=multi-region'
  rep() { local i; for ((i = 0; i < $1; i++)); do echo "$2"; done; }
  state() { # state CASE STUB_DOWN GATE_CHAIN_MINUTES [GATE_DISCOVERY]: inner_live on chain.seq, then the plan of its record
    local f="$T/st-$1.out" chain
    rm -rf "$T/fl" "$T/suite.env" "$T/chain.n" "$T/slept"; reset_stub
    echo 1763600000 > "$T/clock"
    ( export STUB_DOWN="$2" STUB_CHAIN=seq GATE_UNREAD_MINUTES=0 GATE_CHAIN_MINUTES="$3" ACCEPT_CAPABILITIES=multi-region ENV_LABEL=hw399 GATE_RUN=7
      SECRET_DIR="$T/sec" SCRATCH="$T/fl" SHARED="$T/sh" CANDIDATE_ROOT="$T/cand" GATE_WAIT_SECONDS=0 GATE_READ_SECONDS=5
      now() { cat "$T/clock"; }
      # A discovery case also writes every pause of the run (a wait) into slept, with the function that paused.
      if [ -n "${4:-}" ]; then export GATE_DISCOVERY="$4"; sleep() { echo "${FUNCNAME[1]} $*" >> "$T/slept"; }; fi
      inner_setup; inner_live ) > "$f" 2>&1
    rm -f "$T/clock"
    chain="$(sed -n 's/^GATE-OUTPUT chain=//p' "$f" | tail -n 1)"
    ( [ -z "${4:-}" ] || export GATE_DISCOVERY="$4"; chain_plan "$chain" "$T/fl/record/stub.json" ) | sed 's/^/plan:/' >> "$f"
    [ ! -f "$T/suite.env" ] || sed 's/^/suite:/' "$T/suite.env" >> "$f"
  }
  ran() { # ran CASE SUITE(yes/no) STATE COMMIT RESULT CHAIN_STATE: the outcome of the case
    local f="$T/st-$1.out"
    if [ "$2" = yes ]; then grep -qx "suite:$inputs" "$f" || return 1; else ! grep -q '^suite:' "$f" || return 1; fi
    grep -qx "GATE-OUTPUT chain_state=$6" "$f" \
      && [ "$(sed -n 's/^plan://p' "$f" | tr '\n' ' ')" = "state=$3 suite=$([ "$2" = yes ] && echo true || echo false) commit=$4 result=$5 " ]
  }
  lines() { grep -c -F "read in region a (203.0.113.1): $2; " "$T/st-$1.out"; } # lines CASE TEXT: passes that read TEXT
  local pause='|harbor-prewarm|harbor-prewarm||harbor-prewarm|0|3|2026-11-20T10:05:00Z'
  { rep 2 '||harbor-prewarm|||||'; echo 'true||gitea-token-mint|||||'; } > "$T/chain.seq"
  state complete '' 30
  ran complete yes complete true PASS complete && [ "$(lines complete 'not ended, current step: harbor-prewarm')" = 2 ]
  ok $? "chain complete: the wait ends, the suite runs with its inputs of today, the record is committed with its own result"
  { echo '||harbor-prewarm|||||'; rep 30 "$pause"; } > "$T/chain.seq"
  state pause '' 12
  ran pause yes not-ended false NOT-MEASURED 'not ended at step harbor-prewarm after 12 minutes (read at that step for the last 11 minutes)' \
    && [ "$(lines pause 'repeating step harbor-prewarm, attempt 2 of 4, next at 2026-11-20T10:05:00Z')" = 11 ]
  ok $? "chain in the pause before a repetition (failedStep = autoRetryStep, not halted) for 11 minutes: the wait continues to its deadline"
  { rep 2 "$pause"; rep 2 '||harbor-prewarm||harbor-prewarm|1|3|'; rep 7 '||registry-pivot||harbor-prewarm|1|3|'
    echo 'true||gitea-token-mint||harbor-prewarm|1|3|'; } > "$T/chain.seq"
  state recovered '' 30
  ran recovered yes complete true PASS complete && [ "$(lines recovered 'not ended, current step: registry-pivot')" = 7 ] \
    && [ "$(lines recovered 'not ended, current step: harbor-prewarm')" = 2 ]
  ok $? "chain recovered (failedStep empty, autoRetryStep left set, a later step) for 7 minutes: the wait continues, complete ends it"
  { rep 2 "$pause"; echo '||harbor-prewarm||harbor-prewarm|1|3|'; echo '|harbor-prewarm|harbor-prewarm|true|harbor-prewarm|3|3|'; } > "$T/chain.seq"
  state halted '' 30
  ran halted yes halted false NOT-MEASURED 'failed at step harbor-prewarm after 4 attempts' && [ "$(lines halted 'repeating step harbor-prewarm, attempt 2 of 4, next at 2026-11-20T10:05:00Z')" = 2 ]
  ok $? "chain halted: the wait ends, the suite runs, the record is NOT committed (it never counts), NOT-MEASURED"
  { rep 4 '|harbor-prewarm|harbor-prewarm|||||'; rep 2 "$pause"; echo 'true||gitea-token-mint||harbor-prewarm|0|3|'; } > "$T/chain.seq"
  state norecord '' 30
  ran norecord yes complete true PASS complete && [ "$(lines norecord 'failed at step harbor-prewarm, no repetition recorded for 3 of 5 minutes')" = 1 ] \
    && [ "$(grep -c -F 'no repetition recorded for ' "$T/st-norecord.out")" = 4 ]
  ok $? "failed without a repetition record: before the bound of 5 minutes the wait continues (here the engine opens its record)"
  rep 30 '|harbor-prewarm|harbor-prewarm||gitea-mirror|1|3|' > "$T/chain.seq"
  state failed '' 30
  ran failed yes failed false NOT-MEASURED 'failed at step harbor-prewarm, the engine recorded no repetition' \
    && [ "$(grep -c -F 'no repetition recorded for ' "$T/st-failed.out")" = 5 ]
  ok $? "failed without a repetition record (another step's record left): after 5 minutes the wait ends, the record is not committed, NOT-MEASURED"
  rep 30 '||harbor-prewarm|||||' > "$T/chain.seq"
  state deadline '' 10
  ran deadline yes not-ended false NOT-MEASURED 'not ended at step harbor-prewarm after 10 minutes (read at that step for the last 9 minutes)' \
    && [ "$(lines deadline 'not ended, current step: harbor-prewarm')" = 10 ]
  ok $? "chain not ended at the deadline: the suite runs, the record is not committed, the run is NOT-MEASURED"
  state unreachable a 30
  ran unreachable no unreachable false FAIL unreachable
  ok $? "chain unreachable: the suite does not run and nothing is committed, as before"
  # Part one of an installation with a pause. The stub clock starts at 2025-11-20T00:53:20Z.
  held() { # held CASE STATE SUITE(yes/no) RESULT CHAIN_STATE: a case of part one on chain.seq and the pause in the file hold
    local f="$T/st-$1.out" inputs="${inputs/ACCEPT_REPO_ROOT/ACCEPT_PART ACCEPT_REPO_ROOT}"
    inputs="${inputs/ACCEPT_KUBECONFIG_A/ACCEPT_HOLD_HOURS ACCEPT_KUBECONFIG_A}"
    export ACCEPT_PART=one ACCEPT_HOLD_HOURS="${ASKED-15}"; state "$1" '' 30; unset ACCEPT_PART ACCEPT_HOLD_HOURS
    if [ "$3" = yes ]; then grep -qx "suite:$inputs" "$f" || return 1; else ! grep -q '^suite:' "$f" || return 1; fi
    grep -qx "GATE-OUTPUT chain_state=$5" "$f" \
      && [ "$(sed -n 's/^plan://p' "$f" | tr '\n' ' ')" = "state=$2 suite=$([ "$3" = yes ] && echo true || echo false) commit=false result=$4 " ]
  }
  { rep 3 '||upstream-flip|||||'; rep 30 '||ownership-pivot|||||'; } > "$T/chain.seq"
  printf '2025-11-20T01:00:00Z|2025-11-20T16:00:00Z|15|success|' > "$T/hold"
  held held held yes PARTIAL 'the cutover stands in its pause until 2025-11-20T16:00:00Z' && grep -qx 'GATE-OUTPUT hold_until=2025-11-20T16:00:00Z' "$T/st-held.out"
  ok $? "part one: the wait ends in the pause of the cutover, the suite runs, and nothing is committed"
  state wholeheld '' 5
  ran wholeheld yes not-ended false NOT-MEASURED 'not ended at step ownership-pivot after 5 minutes (read at that step for the last 1 minutes)' \
    && [ "$(calls_of releaseHold)" = 0 ]
  ok $? "without a part the pause is not read: the wait, the suite's inputs and the plan are those of a whole run"
  printf '2025-11-19T12:30:00Z|2025-11-20T03:30:00Z|15|success|' > "$T/hold"
  held late halted no NOT-MEASURED 'the pause of the cutover ends at 2025-11-20T03:30:00Z, too soon: part one ends 180 minutes before it'
  ok $? "part one: a pause that ends within three hours halts the run: no suite, nothing committed"
  printf '2025-11-20T01:00:00Z|soon|15|success|' > "$T/hold"
  held badhold halted no NOT-MEASURED "the record of the pause cannot be read (startedAt '2025-11-20T01:00:00Z', until 'soon', requestedHours '15')"
  ok $? "part one: a pause without a readable end halts the run"
  printf '|2025-11-20T16:00:00Z|15|success|' > "$T/hold"
  held nostart halted no NOT-MEASURED "the record of the pause cannot be read (startedAt '', until '2025-11-20T16:00:00Z', requestedHours '15')"
  ok $? "part one: a pause without its start halts the run"
  printf '2025-11-20T01:00:00Z|2025-11-20T15:00:00Z|14|success|' > "$T/hold"
  held shorter halted no NOT-MEASURED 'the recorded pause from 2025-11-20T01:00:00Z to 2025-11-20T15:00:00Z (requestedHours 14) is not the 15 hours of the create request'
  ok $? "part one: a pause whose record agrees with itself and not with the create request halts the run"
  printf '2025-11-20T01:00:00Z|2025-11-20T20:00:00Z|15|success|' > "$T/hold"
  held longer halted no NOT-MEASURED 'the recorded pause from 2025-11-20T01:00:00Z to 2025-11-20T20:00:00Z (requestedHours 15) is not the 15 hours of the create request'
  ok $? "part one: a pause that lasts longer than the create request asked for halts the run"
  ASKED="" held unasked halted no NOT-MEASURED "the hours of the pause in the create request are not given (''): the recorded pause cannot be held against them"
  ok $? "part one: without the hours of the create request nothing is judged"
  printf '||||' > "$T/hold"; echo '||parent-release|||||' > "$T/chain.seq"
  held ignored halted no NOT-MEASURED "the create request asked for a pause of 15 hours and the installation recorded none: the parent's access ends at once, and part one does not start"
  ok $? "part one: a cutover at the release without a recorded pause (the request was not known to it) is not judged"
  printf '|||success|' > "$T/hold"; rep 30 '||ownership-pivot|||||' > "$T/chain.seq"
  held forgotten halted no NOT-MEASURED "the create request asked for a pause of 15 hours and the installation recorded none: the parent's access ends at once, and part one does not start" \
    && [ "$(lines forgotten 'not ended, current step: ownership-pivot')" = 5 ]
  ok $? "part one: a pause not recorded for five minutes after the step before the release halts the run"
  : > "$T/hold"
  held nohold not-ended no NOT-MEASURED 'not ended at step ownership-pivot after 30 minutes (read at that step for the last 29 minutes)'
  ok $? "part one: a cutover that never reaches its pause is not judged"
  echo 'true||egress-block-test|||||' > "$T/chain.seq"
  printf '2025-11-20T01:00:00Z|2025-11-20T16:00:00Z|15|success|' > "$T/hold"
  held passed halted no NOT-MEASURED 'the cutover is complete: there is no pause left that part one could judge in'
  ok $? "part one: a complete cutover is not judged as part one, and its record would not be committed"
  echo '|ownership-pivot|ownership-pivot|true|ownership-pivot|3|3|' > "$T/chain.seq"
  held failedhold halted no NOT-MEASURED 'failed at step ownership-pivot after 4 attempts'
  ok $? "part one: a failed step wins over a recorded pause"
  echo '|parent-release|parent-release|||||' > "$T/chain.seq"; printf 'x|y|15|success|failed' > "$T/hold"
  held failedrecord halted no NOT-MEASURED "the record of the pause cannot be read (startedAt 'x', until 'y', requestedHours '15'); the cutover failed at step parent-release"
  ok $? "part one: a step that failed because the record of the pause cannot be read is said as that, and is no pause"
  rm -f "$T/hold"
  [ "$(cmd_plan held | tr '\n' ' ')" = "state=held suite=false commit=false result=NOT-MEASURED " ] \
    && [ "$(ACCEPT_PART=one GATE_DISCOVERY=true cmd_plan held | tr '\n' ' ')" = "state=held suite=true commit=false result=NOT-MEASURED discovery=true " ] \
    && [ "$(ACCEPT_PART=one cmd_plan complete "$T/fl/record/stub.json" | tr '\n' ' ')" = "state=complete suite=false commit=false result=NOT-MEASURED " ] \
    && [ "$(ACCEPT_PART=one cmd_plan unreachable | tr '\n' ' ')" = "state=unreachable suite=false commit=false result=FAIL " ] \
    && [ "$(ACCEPT_PART=two cmd_plan complete | tr '\n' ' ')" = "state=complete suite=true commit=true result=FAIL " ] \
    && [ "$(ACCEPT_PART=three cmd_plan complete | tr '\n' ' ')" = "state=unknown suite=false commit=false result=FAIL " ]
  ok $? "plan: held commits in no case, part one commits in no state, part two commits a complete chain only, another part never"
  for o in failed halted not-ended held '' unreachable; do ! ACCEPT_PART=two cmd_plan "$o" | grep -qx commit=true || break; o=none; done
  [ "$o" = none ]; ok $? "plan: part two of a cutover that failed, halted or did not end after its pause commits nothing"
  ( export ACCEPT_PART=two; SECRET_DIR="$T/sec" SCRATCH="$T/fl" SHARED="$T/sh"; reset_stub; inner_setup; inner_live ) > "$T/two.out" 2>&1
  [ $? = 1 ] && [ "$(calls)" = 0 ] && grep -q "judges part one or a whole run, not part 'two'" "$T/two.out"
  ok $? "part two never runs in a Job on the parent"
  # The record between the parts, with a stand-in ownci that keeps facts as files.
  cat > "$T/bin/ownci" <<'STUB'
#!/usr/bin/env bash
v="$2"; shift 2
while [ $# -gt 1 ]; do case "$1" in -store) s="$2" ;; -run) r="$2" ;; -name) n="$2" ;; -from | -to) f="$2" ;; esac; shift 2; done
[ "$v" != get ] || [ -d "$s" ] || exit 3 # as the runner's: no store holds no fact
[ "$(cat "$s/.run")" = "$r" ] || { echo "ownci flight: refused" >&2; exit 2; }
case "$v" in put) [ "$f" = - ] || exec < "$f"; cat > "$s/$n" ;; get) [ -e "$s/$n" ] || exit 3; cp "$s/$n" "$f" ;; esac
STUB
  sed -i 's/^\[ "\$(cat/[ "$v" != end ] || { : > "$s\/.ended"; exit; }\n&/' "$T/bin/ownci"
  chmod +x "$T/bin/ownci"
  local p="$T/part/envone-r1.partial.json" st="$T/part/store" u
  mkdir -p "$st"; echo flight-1 > "$st/.run"
  jq -n '{part: "one", part_two_from: "", env: "envone", run_id: "r1", deployment_id: "d1", candidate: {id: "c1", commit: "0a"}, suite_git_sha: "0a", artifacts: {release: "sha256:1"},
    capabilities: ["multi-region", "second-cloud"], provision: {fresh: false, created_at: "2025-11-20T00:00:00Z"}, finished_at: "a", result: "FAIL", journeys: {J1: "PASS", J2: "FAIL"},
    steps: [{journey: "J1", id: "J1.1", name: "opens", status: "PASS"}, {journey: "J2", id: "J2.1", name: "installs", status: "FAIL"}],
    checks: [{id: "SOV-G01", status: "PASS"}, {id: "SOV-G02", status: "FAIL"}, {id: "SOV-G03", status: "SKIP"}] | map(.state_at_run = "required")}' > "$p"
  # The program that judges the one record: a repository whose commits hold no rule, the first rule and the next one, a
  # branch with a rule that was never merged, and a stand-in go that takes the source of the program as the program.
  local J="$T/judge" jgit none first next branch
  jgit="git -c user.name=t -c user.email=t@t -c commit.gpgsign=false -C $J/main"
  mkdir -p "$J/bin" "$J/main/$JUDGE_MODULE/cmd" "$J/main/$JUDGE_MODULE/internal/suite"
  printf '%s\n' '#!/usr/bin/env bash' '[ "$1 $2" = "build -o" ] && [ ! -e broken ] && cp "$4" "$3" && chmod +x "$3"' > "$J/bin/go"; chmod +x "$J/bin/go"
  ruled() { # ruled TEXT: the program with that rule, committed; the record says itself whether it is complete
    printf '%s\n' '#!/usr/bin/env bash' "echo 'judged by $1'" '[ "$1 $2" = "record-complete --manifest" ] && [ -s "$3" ] || exit 2' 'exit "$(cat "$4")"' > "$J/main/$JUDGE_MODULE/cmd/sovereign-acceptance"
    [ "$1" = none ] || echo "$1" > "$J/main/$JUDGE_RULE"
    $jgit add . && $jgit commit -q -m "feat: $1" && $jgit rev-parse HEAD
  }
  git init -q -b main "$J/main"
  none="$(ruled none)" first="$(ruled first)"
  $jgit checkout -q -b branch && branch="$(ruled branch)" && $jgit checkout -q main
  next="$(ruled next)"
  sealed() { ( export ACCEPT_PART="${PART-one}"; TOOLS="${SEALER-$J/main}"; now() { date -u -d 2025-11-20T02:00:00Z +%s; }; cmd_seal --record "$1" --until "$2" --store "$st" --run "${3:-flight-1}" ) > "$T/part/out" 2>&1; }
  opened() { ( now() { date -u -d "${AT-2025-11-21T06:00:00Z}" +%s; }; cmd_unseal --out "$T/part/two" --deployment "$1" --candidate "$2" --store "$st" --run "${3:-flight-1}" ) > "$T/part/out" 2>&1; }
  sealed "$p" 2025-11-20T04:59:00Z; [ $? = 3 ] && [ ! -e "$st/partial_record" ] && grep -q 'the run is halted and its partial record is not kept' "$T/part/out"
  ok $? "seal: a part one that ended less than three hours before the end of the pause is halted and keeps nothing"
  u=0
  sealed "$p" soon && u=1
  PART='' sealed "$p" 2025-11-20T16:00:00Z && u=2
  GATE_DISCOVERY=true sealed "$p" 2025-11-20T16:00:00Z && u=3
  cp "$p" "$T/part/envone-r1.json"; sealed "$T/part/envone-r1.json" 2025-11-20T16:00:00Z && u=4
  jq 'del(.part)' "$p" > "$T/part/whole.partial.json"; sealed "$T/part/whole.partial.json" 2025-11-20T16:00:00Z && u=5
  sealed "$p" 2025-11-20T16:00:00Z flight-2 && u=6
  for o in 'del(.part_two_from)' '.part_two_from = "tomorrow"' '.part_two_from = 30'; do
    jq "$o" "$p" > "$T/part/when.partial.json"; sealed "$T/part/when.partial.json" 2025-11-20T16:00:00Z && u="7 $o"
  done
  [ "$u" = 0 ] && [ ! -e "$st/partial_record" ]
  ok $? "seal: an unreadable end, a whole run, a discovery run, a whole record, a record without its part or without a time for part two and another flight's store are refused (case $u)"
  ! opened d1 c1 && grep -q 'no sealed record of part one' "$T/part/out"; ok $? "unseal: without a sealed part one there is no part two"
  sealed "$p" 2025-11-20T05:00:00Z && opened d1 c1 && [ "$(cat "$T/part/out")" = "$T/part/two/envone-r1.partial.json" ] && cmp -s "$p" "$T/part/two/envone-r1.partial.json" \
    && [ "$(cat "$st/hold_until")" = 2025-11-20T05:00:00Z ] && [ "$(cat "$T/part/two/partial_sha256")" = "$(sha256sum < "$p" | cut -d ' ' -f 1)" ]
  [ $? = 0 ] && [ "$(jq -r .judged_by "$p")" = "$next" ]
  ok $? "seal and unseal: the record names the program of the checkout that sealed it; part two reads the bytes part one wrote, with their digest for the suite, sealed at the latest three hours before the end of the pause"
  # The age that a check of part two needs: before it part two is refused and the store stays as it was, at it the same
  # store opens. A store that names another time than the record, or none, opens nothing.
  u=''
  [ "$(cat "$st/part_two_from")" = none ] || u="$u none"
  jq '.part_two_from = "2025-11-21T06:00:00Z"' "$p" > "$T/part/aged.partial.json"; sealed "$T/part/aged.partial.json" 2025-11-20T05:00:00Z || u="$u seal"
  rm -f "$st/part_two_began"
  AT=2025-11-21T05:59:59Z opened d1 c1 && u="$u too-young"
  grep -q 'part two may start from 2025-11-21T06:00:00Z on' "$T/part/out" && [ ! -e "$st/part_two_began" ] && [ -e "$st/partial_record" ] || u="$u too-young-unsaid"
  AT=2025-11-21T06:00:00Z opened d1 c1 && cmp -s "$T/part/aged.partial.json" "$T/part/two/envone-r1.partial.json" && [ -e "$st/part_two_began" ] || u="$u old-enough"
  for o in none 2025-11-20T06:00:00Z soon ''; do printf '%s' "$o" > "$st/part_two_from"; opened d1 c1 && u="$u [$o]"; done
  rm "$st/part_two_from"; opened d1 c1 && u="$u no-time"
  [ -z "$u" ]; ok $? "unseal: part two opens nothing and notes nothing before the installation has the age its checks need, and opens the same store at that time; another time than the record's, or none, is refused$u"
  # The seal is the last step of part one: the workflow's own rows come in before it, and none after it.
  u="$(awk '/^  part_two:/ {exit} /merge-check/ {m = NR} /gate-parent-job.sh seal / {s = NR} END {print (m && s > m) ? "last" : "not last"}' "$TOOLS/.github/workflows/foundation-gate.yaml")"
  jq '.checks += [{id: "FND-G07", state_at_run: "required", status: "PASS"}]' "$p" > "$T/part/more" && cp "$p" "$T/part/kept" && cp "$T/part/more" "$p"
  sealed "$p" 2025-11-20T05:00:00Z && opened d1 c1 && cmp -s "$p" "$T/part/two/envone-r1.partial.json" && jq -e 'any(.checks[]; .id == "FND-G07")' "$p" > /dev/null && [ "$u" = last ]
  ok $? "seal: a record that got the workflow's rows after the suite wrote it is what part two opens; the seal comes after the last of them ($u)"
  cp "$T/part/kept" "$p"; sealed "$p" 2025-11-20T05:00:00Z
  u=0
  opened d2 c1 && u=1
  opened d1 c2 && u=2
  opened d1 '' && u=3
  opened d1 c1 flight-2 && u=4
  jq '.checks[1].status = "PASS"' "$p" | gzip -nc > "$st/partial_record"; opened d1 c1 && u=5
  jq --arg by "$first" '.judged_by = $by' "$p" | gzip -nc > "$st/partial_record"; opened d1 c1 && u=6
  [ "$u" = 0 ]; ok $? "unseal: another deployment, another candidate, none, another flight, changed bytes and another judging program written in by hand are refused (case $u)"
  # A record that names no program, sealed with the right digest: a seal of an older workflow, or a store written by hand.
  u=''
  for o in 'del(.judged_by)' '.judged_by = ""' '.judged_by = "main"' '.judged_by = [.judged_by]' '.judged_by += "\n"' '.judged_by |= .[:12]'; do
    jq "$o" "$p" > "$T/part/unnamed"
    sha256sum < "$T/part/unnamed" | cut -d ' ' -f 1 > "$st/partial_sha256"; gzip -nc "$T/part/unnamed" > "$st/partial_record"
    ! opened d1 c1 && grep -q 'names no program that judges it' "$T/part/out" || u="$u [$o]"
  done
  [ -z "$u" ]; ok $? "unseal: a sealed record that names no program by its whole commit is refused, and said as that$u"
  ( SEALER="$J" sealed "$p" 2025-11-20T05:00:00Z ); [ $? = 1 ] && grep -q 'would name no program that judges it' "$T/part/out"
  ok $? "seal: a checkout whose commit cannot be read seals nothing"

  # judge and complete: the program that the record names, whatever this checkout and the candidate hold by now.
  judges() { # judges COMMIT CANDIDATE-COMMIT [CHECKOUT]: builds the program that a record names COMMIT as
    jq -n --arg by "$1" '{judged_by: $by}' > "$J/partial.json"
    git -C "$J/cand" checkout -q "$2"
    ( export PATH="$J/bin:$PATH"; TOOLS="${3:-$J/main}"; cmd_judge --partial "$J/partial.json" --candidate "$J/cand" --out "$J/to" ) > "$T/part/out" 2>&1
  }
  completes() { echo "$1" > "$J/record"; echo '{}' > "$J/gates"; ( cmd_complete --judge "$J/to" --manifest "$J/gates" "$J/record" ) > "$T/part/out" 2>&1; }
  git clone -q "$J/main" "$J/cand"; u=''
  [ -n "$none" ] && [ -n "$first" ] && [ -n "$next" ] && [ -n "$branch" ] || u="$u no-history"
  judges "$first" "$first" && ! grep -q older "$T/part/out" && completes 0 && grep -q '^judged by first$' "$T/part/out" && grep -q "program of commit $first" "$T/part/out" || u="$u the-one-named"
  judges "$next" "$next" && completes 0 && grep -q '^judged by next$' "$T/part/out" || u="$u the-newest"
  # A tag that stood on part one's commit and was moved to the newer rule between the parts: the record holds the commit,
  # so the tag changes nothing, and a record that names a tag names no program.
  $jgit tag gate-program "$first"; judges "$first" "$next" && completes 0 && grep -q '^judged by first$' "$T/part/out" || u="$u tag"
  $jgit tag -f gate-program "$next" > /dev/null; judges "$first" "$next" && completes 0 && grep -q '^judged by first$' "$T/part/out" || u="$u tag-moved"
  judges gate-program "$next" && u="$u tag-as-name"
  grep -q 'names no program that judges it' "$T/part/out" || u="$u tag-unsaid"
  [ -z "$u" ]; ok $? "judge: a rule that changed or a tag that moved after part one does not judge its record: the program is the commit the record names$u"
  judges "$next" "$first" && grep -qF "The candidate $first is older than the rule of that program (last changed in $next)" "$T/part/out" \
    && ! completes 1 && grep -qF "The candidate $first is older than the rule" "$T/part/out" && grep -q 'judged by next' "$T/part/out"
  ok $? "judge: a candidate older than the rule is named as that, at the start and with the verdict, and its own program does not judge"
  u=''
  git clone -q --depth 1 "file://$J/main" "$J/shallow"
  refuses() { ! judges "$1" "$next" "${3:-}" && grep -q "$2" "$T/part/out" && [ ! -e "$J/to/program" ] || u="$u [$2]"; rm -rf "$J/to"; }
  rm -rf "$J/to"
  refuses '' 'names no program that judges it'
  refuses "$(printf '0%.0s' {1..40})" 'is not in the repository'
  refuses "$branch" "is not in the history of this workflow's commit"
  refuses "$none" 'has no rule for a complete record'
  refuses "$next" 'holds no whole history' "$J/shallow"
  touch "$J/main/$JUDGE_MODULE/broken"; $jgit add . && $jgit commit -q -m "feat: broken"; refuses "$($jgit rev-parse HEAD)" 'could not be built'
  [ -z "$u" ]; ok $? "judge: no program, one that is not there, one that was never merged, one without the rule, a checkout without its history and one that cannot be built are refused$u"
  u=''
  judges "$first" "$next" || u="$u build"
  completes 1; [ $? = 1 ] && grep -q 'does not name every check it owes' "$T/part/out" || u="$u lacks-a-check"
  completes 2; [ $? = 1 ] && grep -q 'could not be judged (exit code 2' "$T/part/out" && ! grep -q 'every check it owes' "$T/part/out" || u="$u not-judged"
  rm -f "$J/to/program"; completes 0; [ $? = 1 ] && grep -q 'there is no program to judge the record with' "$T/part/out" || u="$u no-program"
  [ -z "$u" ]; ok $? "complete: a record that lacks a check, one that could not be judged and a missing program are refused, each with its own sentence$u"
  joins() { jq "$1" "$p" > "$T/part/r.json"; ( cmd_joined "$p" "$T/part/r.json" ) > "$T/part/out" 2>&1; }
  # What part two adds: a check of its own with the step it judged it by.
  local judged=' | .checks += [{id: "SOV-G05", status: "PASS"}] | .steps += [{journey: "SOV-G05", id: "SOV-G05.P1", name: "ended", status: "PASS"}]'
  joins 'del(.part) | .finished_at = "b" | .checks[0].status = "FAIL" | .checks[2].status = "FAIL" | .steps += [.steps[0], {journey: "P2", id: "P2.1", name: "opens", status: "PASS"}] | .journeys.P2 = "PASS"'"$judged"
  ok $? "joined: the record with every check and step of part one, more of part two and two checks that got worse is accepted"
  jq '. + {regions: ["r-1"], region_ips: {}, logins: {}, organization_namespaces: {"r-1": []}, peer_logins: {}, unmet_needs: [], part_two_from: "2025-11-21T06:00:00Z"}' "$p" > "$T/part/alone.json"
  jq "del(.part, .judged_by, .part_two_from)$judged" "$p" > "$T/part/r.json"; ( cmd_joined "$T/part/alone.json" "$T/part/r.json" ) > "$T/part/out" 2>&1
  ok $? "joined: the fields that only the partial record holds are not missed in the one record"
  u=''
  for o in '.' 'del(.part) | .run_id = "r2"' 'del(.part) | .deployment_id = "d2"' 'del(.part) | .env = "envtwo"' 'del(.part) | .candidate.commit = "0b"' \
    'del(.part) | .suite_git_sha = "0b"' 'del(.part) | .artifacts.release = "sha256:2"' 'del(.part) | del(.checks[0])' \
    'del(.part) | .checks[1].status = "PASS"' 'del(.part) | .checks[2].status = "PASS"' 'del(.part) | del(.checks)' \
    'del(.part) | .checks[1].status = "SKIP"' 'del(.part) | .checks[1].status = "ABSENT"' 'del(.part) | .checks[1].state_at_run = "expected-fail"' 'del(.part) | .checks += [.checks[0]]' \
    'del(.part) | .capabilities = ["multi-region"]' 'del(.part) | del(.capabilities)' 'del(.part) | .provision.fresh = true' 'del(.part) | .anything = 1' \
    'del(.part) | del(.steps[0])' 'del(.part) | .steps[1].status = "PASS"' 'del(.part) | .journeys.J2 = "PASS"' 'del(.part) | del(.journeys.J1)' \
    'del(.part) | .result = "PASS"' 'del(.part) | del(.result)'; do
    ! joins "$o$judged" || u="$u [$o]"
  done
  joins "del(.part)$judged" || u="$u [the control is refused]"
  [ -z "$u" ]; ok $? "joined: a partial record, another run, installation, candidate, suite or release, fewer capabilities, an installation called fresh, a missing check, step or journey, a FAIL turned SKIP, any better result and another field are refused$u"
  u=''
  for o in 'del(.part)' 'del(.part) | .finished_at = "b" | .steps += [{journey: "P2", id: "P2.1", name: "opens", status: "PASS"}] | .journeys.P2 = "PASS"' \
    'del(.part) | .checks += [{id: "SOV-G05", status: "PASS"}]' 'del(.part) | .steps += [{journey: "SOV-G09", id: "SOV-G09.P1", name: "of no check", status: "PASS"}]'; do
    ! joins "$o" && grep -q 'part two judged no check' "$T/part/out" || u="$u [$o]"
  done
  joins 'del(.part) | .steps += [{journey: "SOV-G01", id: "SOV-G01.P1", name: "ended", status: "PASS"}]' || u="$u [a check of both parts that passed again is refused]"
  joins 'del(.part) | .checks[0].status = "SKIP" | .steps += [{journey: "SOV-G01", id: "SOV-G01.P1", name: "check not run", status: "SKIP"}]' || u="$u [a check said to be not judged is refused]"
  [ -z "$u" ]; ok $? "joined: the partial record without its field part, and any record in which part two judged no check, are refused; one step of a check is enough$u"
  # The log of part two leaves the machine: the password is blanked in the file, whatever signs it is made of.
  u=''
  jq -n '{password: "a*b\\c\"[d]&%"}' > "$T/part/box.json"
  printf '%s\n%s\n%s' 'LOGIN a*b\c"[d]&% refused' '{"e":"a*b\\c\"[d]&%"} axb  two  spaces' 'last a*b\c"[d]&%' | ( cmd_blank "$T/part/box.json" ) > "$T/part/out" 2>&1 || u="$u rc"
  [ "$(cat "$T/part/out")" = "$(printf '%s\n%s\n%s' 'LOGIN [blanked] refused' '{"e":"[blanked]"} axb  two  spaces' 'last [blanked]')" ] || u="$u text"
  for o in '{}' '{"password":""}' m; do
    printf '%s' "$o" > "$T/part/box.json"
    ! echo secret | ( cmd_blank "$T/part/box.json" ) > "$T/part/out" 2>&1 && ! grep -q secret "$T/part/out" || u="$u no-password [$o]"
  done
  [ "$(grep -c 'gate-parent-job.sh" blank "$PART_KEYS/mailbox" | tee "$PART/acceptance.log"$' "$TOOLS/.github/workflows/foundation-gate.yaml")" = 1 ] \
    && [ "$(grep -c 'tee "$PART/acceptance.log"' "$TOOLS/.github/workflows/foundation-gate.yaml")" = 1 ] || u="$u the-log-is-written-unblanked"
  [ -z "$u" ]; ok $? "blank: the mailbox's password leaves the log of part two before the file is written, also as JSON writes it, and nothing passes without a password to look for$u"
  # The pause and the checks of part two go in together: a pause that no check waits for or that the parent does
  # not know, loses the installation, and a check of part two without a pause is never judged.
  local asks parts
  asks="$(awk '/^  TRAIN_PROVISION_REQUEST: [|]$/ {f = 1; next} f && /^    / {print; next} f {exit}' "$TOOLS/.github/workflows/release-flight.yaml" | jq -r '.releaseAfterHours // 0')"
  parts="$(grep -cE '^  part: *"?(two|both)"? *$' "$TOOLS/docs/ledger/gates.yaml")"
  if [ "$parts" = 0 ]; then [ "$asks" = 0 ]; else [ "$asks" = 14 ]; fi
  ok $? "release-flight: the request asks for a pause of 14 hours when checks are marked for part two in the manifest, and for none while no check is (asks $asks, checks $parts)"
  # The store of release-gate.yaml between the parts: the texts of its steps, run as GitHub runs them.
  local rg="$TOOLS/.github/workflows/release-gate.yaml" gs="$T/part/gs" refuse keep gone logins began BOX
  unset BOX
  step_body() { awk -v n="      - name: $1" '$0 == n {f = 1; next} f && /^(      - |  [a-z])/ {exit} f && r {sub(/^          /, ""); print} f && $0 == "        run: |" {r = 1}' "$rg"; }
  refuse="$(step_body 'Refuse a store of another flight')" gone="$(step_body 'Shred the parent kubeconfig')" keep="$(step_body 'Shred the mailbox file and end the flight store')"
  facts() { rm -rf "$gs"; mkdir -p "$gs/held"; echo flight-1 > "$gs/.run"; touch "$gs/held/parent-kubeconfig" "$gs/held/owner-mailbox"; while [ $# -gt 1 ]; do printf '%s' "$2" > "$gs/$1"; shift 2; done; }
  gated() { # gated PART: the job store of a dispatch with it
    ( export PART="$1" FLIGHT_RUN=flight-1 ID=d1 CANDIDATE_ID=c1 LABEL=envone HOLD_HOURS="${HOURS-15}" CAPABILITIES="${CAPS-two-clouds}" PREVIOUS_ID="${PREV-}" PREVIOUS_ORPHANS="" PREFLIGHT="" NODES="${NODES-}" PROVIDERS="" DISCOVERY="${DISC-false}" KEYS="$gs/held" OWNCI_FLIGHT_STORE="$gs"; bash --noprofile --norc -eo pipefail -c "$refuse" ) > "$T/part/out" 2>&1
  }
  at() { date -u -d "@$(( $(date +%s) + $1 * 60 ))" +%Y-%m-%dT%H:%M:%SZ; }
  local flight=(deployment_id d1 candidate_id c1 env envone hold_hours 15 capabilities two-clouds)
  u=''
  [ -n "$refuse" ] && [ -n "$keep" ] && [ -n "$gone" ] || u="$u no-text"
  facts "${flight[@]}"; gated one && u="$u one-without-a-pause"; gated '' || u="$u whole"; gated two && u="$u two-without-one"
  facts "${flight[@]}" part one; gated '' && u="$u whole-of-two-parts"; gated one || u="$u one"; gated two && u="$u two-first"
  HOURS=14 gated one && u="$u other-hours"; HOURS='' gated one && u="$u no-hours"
  facts "${flight[@]}" part one partial_sha256 0a hold_until "$(at 200)" part_two_from none partial_record x; gated one && u="$u one-twice"; gated two || u="$u two"; gated three && u="$u three"
  # A run that was killed never reached the job end: the store still holds what it had noted.
  facts "${flight[@]}" part one part_one_began 2025-11-20T01:00:00Z; gated one && u="$u one-after-a-kill"
  grep -q 'began at 2025-11-20T01:00:00Z and its run was cut before it sealed' "$T/part/out" || u="$u one-after-a-kill-unsaid"; gated two && u="$u two-after-a-killed-one"
  facts "${flight[@]}" part one part_one_began x partial_sha256 0a hold_until "$(at 200)" part_two_from "$(at -1)" partial_record x part_two_began x; gated two || u="$u two-after-a-kill"
  facts "${flight[@]}" part one; DISC=true gated one && u="$u one-as-discovery"; grep -q 'discovery=true with part=one' "$T/part/out" || u="$u one-as-discovery-unsaid"
  rm -rf "$gs"; gated one && u="$u one-without-a-store"; grep -q 'part=one and there is no flight store' "$T/part/out" || u="$u one-without-a-store-unsaid"
  ID='' CANDIDATE_ID='' LABEL='' HOURS='' CAPS='' gated '' || u="$u whole-alone-without-a-store"
  facts "${flight[@]}" part one partial_sha256 0a hold_until "$(at -900)" part_two_from "$(at 5)" partial_record x; gated two && u="$u two-too-young"
  grep -q 'the installation has the age that a check of part two needs from ' "$T/part/out" || u="$u two-too-young-unsaid"
  facts "${flight[@]}" part one partial_sha256 0a hold_until "$(at -900)" part_two_from "$(at 0)" partial_record x; gated two || u="$u two-old-enough"
  facts "${flight[@]}" part one partial_sha256 0a hold_until "$(at -900)" part_two_from soon partial_record x; gated two && u="$u two-at-no-time"
  facts "${flight[@]}" part one partial_sha256 0a hold_until "$(at -900)" partial_record x; gated two && u="$u two-without-a-time"
  facts "${flight[@]}" part one partial_sha256 0a hold_until "$(at 200)" part_two_from none partial_record x
  DISC=true gated two && u="$u two-as-discovery"; grep -q 'discovery=true with part=two' "$T/part/out" || u="$u two-as-discovery-unsaid"; CAPS='' gated two && u="$u other-capabilities"
  facts "${flight[@]}" part one partial_sha256 0a hold_until "$(at 300)" part_two_from none partial_record x; gated two && u="$u two-too-early"
  facts "${flight[@]}" part one partial_sha256 0a hold_until soon part_two_from none partial_record x; gated two && u="$u two-without-end"
  facts deployment_id d2 candidate_id c1 env envone hold_hours 15 partial_sha256 0a hold_until "$(at 100)" part_two_from none; gated two && u="$u two-of-another"
  [ -z "$u" ]; ok $? "release-gate: a whole run of an installation in two parts, a second part one (also after a part one that was killed once it had begun), and a part two without part one, too early, before the age its checks need or without a word on it, of another installation or with other hours than the flight sent are refused, and so are part one without a pause or without a store, and either part as a discovery run; a second part two after one that was killed is accepted$u"
  u='' # every fact that the flight did not hand over and the dispatch names
  facts deployment_id d1 candidate_id c1 env envone hold_hours 15; gated '' && u="$u capabilities"; CAPS='' gated '' || u="$u none-named"
  facts deployment_id d1 env envone hold_hours 15 capabilities two-clouds; gated '' && u="$u candidate"
  facts deployment_id d1 candidate_id c1 hold_hours 15 capabilities two-clouds; gated '' && u="$u label"
  facts deployment_id d1 candidate_id c1 env envone capabilities two-clouds; gated '' && u="$u hours"
  facts "${flight[@]}"; PREV=d0 gated '' && u="$u previous"; NODES=3 gated '' && u="$u nodes"; grep -q 'names nodes_requested 3 and the flight handed over none' "$T/part/out" || u="$u unsaid"
  facts; gated '' || u="$u alone"
  [ -z "$u" ]; ok $? "release-gate: a fact that the dispatch names and the flight did not hand over is refused; only a store without a flight is a gate alone$u"
  # The parent's login: the first job shreds it, so whatever ends the run later (a failure, a cancelled job, a kill) finds it gone.
  accepted() { ( export KEYS="$gs/held"; bash --noprofile --norc -eo pipefail -c "$gone" ) > "$T/part/out" 2>&1; }
  u="$(awk '/^  store:/ {j = 1} /^  gate:/ {exit} j && /^      - name: / {print}' "$rg" | tail -n 1)"
  [ "$u" = "      - name: Shred the parent kubeconfig" ] && u='' || u=" [$u is the last step of store]"
  awk '/^  gate:/ {g = 1} /^  end:/ {exit} g' "$rg" | grep -q '^    needs: store$\|^    needs: \[store\]$' || u="$u the-gate-does-not-wait"
  for o in one two ''; do
    facts "${flight[@]}"; accepted && [ ! -e "$gs/held/parent-kubeconfig" ] && [ -e "$gs/held/owner-mailbox" ] && accepted || u="$u part-$o"
  done
  facts "${flight[@]}"; rm "$gs/held/parent-kubeconfig"; mkdir "$gs/held/parent-kubeconfig"; accepted && u="$u not-shredded"
  [ -z "$u" ]; ok $? "release-gate: the parent kubeconfig is gone before the gate starts, a second time is no fault, and a file that stays stops the run$u"
  ended() { ( export PART="$1" FLIGHT_RUN=flight-1 OWNCI_FLIGHT_STORE="$gs" KEYS="$gs/held" RUNNER_TEMP="$T/part"; bash --noprofile --norc -eo pipefail -c "$keep" ) > "$T/part/out" 2>&1 || return 2; [ -e "$gs/.ended" ] && [ ! -e "$gs/held/parent-kubeconfig" ] && [ ! -e "$gs/held/owner-mailbox" ] && [ -z "$(find "$gs/held" -type f)" ]; }
  stays() { ! ended "$1" && [ ! -e "$gs/.ended" ] && [ ! -e "$gs/held/parent-kubeconfig" ] && [ -e "$gs/held/owner-mailbox" ]; }
  u=''
  facts "${flight[@]}" part one; stays one || u="$u one-not-begun"; gated one || u="$u one-played-again"
  # The step of the job live that writes that fact stands after every step of its set-up, right before the suite.
  began="$(rg="$TOOLS/.github/workflows/foundation-gate.yaml" step_body '"Part one: it begins to judge (noted in the flight store)"')"
  [ "$(awk '/^  live:/ {j = 1} /^  part_two:/ {exit} j && /^      - name: / {if ($0 == "      - name: Run the suite") print last; last = $0}' "$TOOLS/.github/workflows/foundation-gate.yaml")" \
    = '      - name: "Part one: it begins to judge (noted in the flight store)"' ] || u="$u the-fact-is-not-right-before-the-suite"
  ( export STORE="$gs" FLIGHT_RUN=flight-1; bash --noprofile --norc -eo pipefail -c "$began" ) > "$T/part/out" 2>&1 && [ -s "$gs/part_one_began" ] || u="$u began"
  ended one || u="$u one-not-sealed"; rm -rf "$gs"; gated one && u="$u one-played-again-after-it-began"
  facts "${flight[@]}" part one partial_record x; stays one || u="$u one-sealed"; stays two || u="$u two-not-begun"
  printf 1 > "$gs/part_two_began"; mkdir -p "$gs/held/part-two/old" "$gs/held/run/gate"; touch "$gs/held/run/gate/a.yaml" "$gs/held/part-two/mailbox" "$gs/held/part-two/old/r.kubeconfig"; ended two || u="$u two"
  facts "${flight[@]}"; ended '' || u="$u whole"
  [ -z "$u" ]; ok $? "release-gate: only a sealed part one, a part one that did not begin to judge (it can be played again) and a part two that did not open it, keep the store and the mailbox file; the parent kubeconfig stays at no end, and every other end shreds everything$u"
  # The logins that the jobs addresses and live write: in a flight in memory, below a folder that expire and the job end empty.
  local fg="$TOOLS/.github/workflows/foundation-gate.yaml" folder j
  folder="$(rg="$fg" step_body 'Choose the folder of the logins')"
  chosen() { # chosen FLIGHT-RUN KEYS: that step; what it wrote for the steps after it
    rm -rf "$T/part/rt"; mkdir -p "$T/part/rt"
    ( export FLIGHT_RUN="$1" KEYS="$2" RUNNER_TEMP="$T/part/rt" GITHUB_OUTPUT="$T/part/rt/o" GITHUB_ENV="$T/part/rt/e"; bash --noprofile --norc -eo pipefail -c "$folder" ) > "$T/part/out" 2>&1 \
      && [ "$(sed -n 's/^dir=//p' "$T/part/rt/o")" = "$3" ] && [ "$(sed -n 's/^GATE_LOGIN_DIR=//p' "$T/part/rt/e")" = "$3" ] && [ "$(stat -c %a "$3")" = 700 ]
  }
  u=''
  [ -n "$folder" ] || u="$u no-text"
  mkdir -p "$T/part/shm/run/gate"; touch "$T/part/shm/run/gate/b.yaml"
  chosen flight-1 "$T/part/shm" "$T/part/shm/run/gate" && [ ! -e "$T/part/shm/run/gate/b.yaml" ] || u="$u flight"
  chosen flight-1 "$T/part/none" "$T/part/none/run/gate" && u="$u no-memory-folder"
  chosen '' "$T/part/none" "$T/part/rt/logins" || u="$u elsewhere"
  for j in addresses live; do
    awk -v j="  $j:" '$0 == j {f = 1; next} f && /^  [a-z_]+:$/ {exit} f' "$fg" > "$T/part/job"
    # Every line that writes a login, but the sessions of the hosted steps: none runs in a flight, which is in parent execution.
    grep -E 'base64 -d >|"\$CATALYST_SESSION" >' "$T/part/job" > "$T/part/writes"
    [ "$(grep -c . "$T/part/writes")" = "$([ "$j" = live ] && echo 6 || echo 3)" ] || u="$u $j-writes"
    ! grep -vE '> "\$(GATE_LOGIN_DIR|l)/[a-z]+(\.yaml)?"' "$T/part/writes" || u="$u $j-elsewhere"
    ! grep -nE '(RUNNER_TEMP|runner\.temp \}\})/(kube|parent)/' "$T/part/job" || u="$u $j-old-folder"
    [ "$(awk '/KEYS: / {print $2; exit}' "$T/part/job")" = /dev/shm/ownci-train ] && [ "$(grep -c '^      - name: Shred the logins of this job$' "$T/part/job")" = 1 ] || u="$u $j-shred"
  done
  [ -z "$u" ]; ok $? "foundation-gate: in a flight every login of the jobs addresses and live is written in memory, never on the disk of the check machine; what a killed run left there goes first$u"
  logins="$(rg="$TOOLS/.github/workflows/foundation-gate.yaml" step_body "\"Part two: the gate's mailbox and the logins that must be refused (never echoed)\"")"
  named() { # named PARTIAL-JSON: the step that lays the old logins down for part two
    rm -rf "$T/part/two"; mkdir -p "$T/part/two"; printf '%s' "$1" > "$T/part/logins.json"
    ( export PART_KEYS="$T/part/two/key" PARTIAL="$T/part/logins.json" KA KB MAILBOX
      KA="$(printf one | base64)" KB="$(printf two | base64)" MAILBOX="$(printf '%s' "${BOX-{\"password\":\"a%b\"\}}" | base64 -w0)"
      bash --noprofile --norc -eo pipefail -c "$logins" ) > "$T/part/out" 2>&1
  }
  local one two; one="sha256:$(printf one | sha256sum | cut -d ' ' -f 1)" two="sha256:$(printf two | sha256sum | cut -d ' ' -f 1)"
  u=''
  [ -n "$logins" ] || u="$u no-text"
  named "{\"logins\": {\"r-1\": \"$one\", \"r-2\": \"$two\"}}" && [ "$(cat "$T/part/two/key/old/r-1.kubeconfig")$(cat "$T/part/two/key/old/r-2.kubeconfig")" = onetwo ] || u="$u named"
  named "{\"logins\": {\"r-1\": \"$one\", \"r-2\": \"sha256:0\"}}" && u="$u another-login"
  named "{\"logins\": {\"r-1\": \"$one\", \"r-2\": \"$two\", \"r-3\": \"$two\"}}" && u="$u one-login-twice"
  named "{\"logins\": {\"../r\": \"$one\", \"r-2\": \"$two\"}}" && u="$u a-path"
  named '{}' && u="$u no-logins"
  o="{\"logins\": {\"r-1\": \"$one\", \"r-2\": \"$two\"}}"
  named "$o" && [ "$(cat "$T/part/out")" = '::add-mask::a%25b' ] || u="$u password-not-blanked"
  for BOX in '{}' '{"password":""}' '{"password":"a\nb"}' m; do named "$o" && u="$u no-password [$BOX]"; done; unset BOX
  [ -z "$u" ]; ok $? "foundation-gate: part two names each old login by the region part one read with it, refuses a login part one did not use, and has the log blank the mailbox's password$u"
  # The same states in a discovery run (GATE_DISCOVERY=true, the input discovery of the workflow), with the
  # deadline of 180 minutes and a status that reads complete from its second reading on: the status is read
  # once and nothing pauses, the suite runs at once with its inputs of today in every state but unreachable,
  # and the record is never committed, a complete chain's of result PASS too; the run is NOT-MEASURED and
  # its plan says discovery=true.
  dran() { # dran CASE SUITE(yes/no) STATE RESULT CHAIN_STATE READINGS: the outcome of a discovery case
    local f="$T/st-$1.out"
    if [ "$2" = yes ]; then grep -qx "suite:$inputs" "$f" || return 1; else ! grep -q '^suite:' "$f" || return 1; fi
    grep -qx "GATE-OUTPUT chain_state=$5" "$f" && [ ! -e "$T/slept" ] && [ "$(calls_of '{.data.cutoverComplete}')" = "$6" ] \
      && ! grep -q '^gate: waiting for the hand-over chain' "$f" \
      && [ "$(sed -n 's/^plan://p' "$f" | tr '\n' ' ')" = "state=$3 suite=$([ "$2" = yes ] && echo true || echo false) commit=false result=$4 discovery=true " ]
  }
  local later='true||gitea-token-mint|||||'
  echo "$later" > "$T/chain.seq"
  state dcomplete '' 180 true
  dran dcomplete yes complete NOT-MEASURED complete 1
  ok $? "discovery run, chain complete: read once, the suite runs at once, its record of PASS is NOT committed, NOT-MEASURED"
  { echo '|harbor-prewarm|harbor-prewarm|true|harbor-prewarm|3|3|'; echo "$later"; } > "$T/chain.seq"
  state dhalted '' 180 true
  dran dhalted yes halted NOT-MEASURED 'failed at step harbor-prewarm after 4 attempts' 1
  ok $? "discovery run, chain halted: read once, the suite runs at once, the record is not committed, NOT-MEASURED"
  { echo '|harbor-prewarm|harbor-prewarm||gitea-mirror|1|3|'; echo "$later"; } > "$T/chain.seq"
  state dfailed '' 180 true
  dran dfailed yes failed NOT-MEASURED 'failed at step harbor-prewarm, the engine recorded no repetition' 1
  ok $? "discovery run, failed without a repetition record: no wait for the bound of 5 minutes, the suite runs at once, NOT-MEASURED"
  { echo "$pause"; echo "$later"; } > "$T/chain.seq"
  state drepeating '' 180 true
  dran drepeating yes not-ended NOT-MEASURED 'repeating step harbor-prewarm, attempt 2 of 4, next at 2026-11-20T10:05:00Z' 1 \
    && [ "$(grep -c -x 'gate: discovery run, the hand-over chain read once, in region a (203.0.113.1): repeating step harbor-prewarm, attempt 2 of 4, next at 2026-11-20T10:05:00Z; region b (203.0.113.24) answers; no wait' "$T/st-drepeating.out")" = 1 ]
  ok $? "discovery run, in the pause before a repetition: read once and said so, the suite runs at once, NOT-MEASURED"
  { echo '||harbor-prewarm|||||'; echo "$later"; } > "$T/chain.seq"
  state dnotended '' 180 true
  dran dnotended yes not-ended NOT-MEASURED 'not ended at step harbor-prewarm' 1
  ok $? "discovery run, chain not ended: no wait for the deadline of 180 minutes, the suite runs at once, NOT-MEASURED"
  state dunreachable a 180 true
  dran dunreachable no unreachable FAIL unreachable 0
  ok $? "discovery run, chain unreachable: the suite does not run and nothing is committed, as without the input"
  # The constant stands alone or as a member of a block: both are forms Go allows for one and the same value.
  grep -Eq "^[[:space:]]*(const[[:space:]]+)?defaultCutoverReconcileInterval[[:space:]]*=[[:space:]]*$ENGINE_TICK_MINUTES \* time\.Minute\$" \
    "$TOOLS/products/catalyst/bootstrap/api/internal/handler/cutover_reconciler.go" && [ "$NO_RECORD_MINUTES" = $(( 2 * ENGINE_TICK_MINUTES + 1 )) ]
  ok $? "the bound of a failure without a repetition record comes from the engine's pass interval, read in its source"
  # The hosted path waits with the same function: the same status gives the same outputs.
  ( export STUB_CHAIN='|harbor-prewarm|harbor-prewarm|true|harbor-prewarm|3|3|' GATE_KUBECONFIG_A="$T/sec/ka" GATE_KUBECONFIG_B="$T/sec/kb" GATE_WAIT_SECONDS=0 GATE_READ_SECONDS=5
    export GATE_UNREAD_MINUTES=0 GATE_CHAIN_MINUTES=0
    cmd_wait --out "$T/hosted" ) > "$T/hosted.out" 2>&1
  o=$?
  [ "$o" = 0 ] && grep -qx 'chain=halted' "$T/hosted/outputs" && grep -qx 'chain_state=failed at step harbor-prewarm after 4 attempts' "$T/hosted/outputs" \
    && grep -qx 'born=2026-11-19T20:00:00Z' "$T/hosted/outputs" && grep -qx 'Hand-over chain: failed at step harbor-prewarm after 4 attempts' "$T/hosted/summary.md" \
    && [ "$(cmd_plan halted | tr '\n' ' ')" = "state=halted suite=true commit=false result=NOT-MEASURED " ] \
    && [ "$(cmd_plan complete | tr '\n' ' ')" = "state=complete suite=true commit=true result=FAIL " ] \
    && [ "$(cmd_plan '' | tr '\n' ' ')" = "state=unknown suite=false commit=false result=FAIL " ]
  ok $? "hosted: the wait on the job's machine is live_wait, and plan gives the same answer as in the Job"
  ( export STUB_CHAIN="$pause" GATE_DISCOVERY=true GATE_KUBECONFIG_A="$T/sec/ka" GATE_KUBECONFIG_B="$T/sec/kb" GATE_WAIT_SECONDS=0 GATE_READ_SECONDS=5
    export GATE_UNREAD_MINUTES=0 GATE_CHAIN_MINUTES=0
    cmd_wait --out "$T/hosted-d" ) > "$T/hosted-d.out" 2>&1
  o=$?
  [ "$o" = 0 ] && grep -qx 'chain=not-ended' "$T/hosted-d/outputs" \
    && grep -qx 'chain_state=repeating step harbor-prewarm, attempt 2 of 4, next at 2026-11-20T10:05:00Z' "$T/hosted-d/outputs" \
    && grep -qx 'Discovery run: the hand-over chain was read once, without waiting for it to end; the record of this run is never committed.' "$T/hosted-d/summary.md" \
    && [ "$(GATE_DISCOVERY=true cmd_plan complete | tr '\n' ' ')" = "state=complete suite=true commit=false result=NOT-MEASURED discovery=true " ] \
    && [ "$(GATE_DISCOVERY=true cmd_plan unreachable | tr '\n' ' ')" = "state=unreachable suite=false commit=false result=FAIL discovery=true " ]
  ok $? "hosted, discovery run: the wait on the job's machine reads the chain once, and plan never commits it"
  # The workflow commits a record on the decision alone: the commit step (and the push key and the judge
  # with it) reads the output commit, which the step "Validate the record" writes verbatim from plan once
  # the record is valid, and nothing else.
  local wf="$TOOLS/.github/workflows/foundation-gate.yaml" v want="always() && steps.record.outputs.commit == 'true'"
  step_if() { awk -v n="      - name: $1" '$0 == n {f = 1; next} f && /^      - / {exit} f && /^        if: / {sub(/^        if: /, ""); print; exit}' "$wf"; }
  v="$(awk -v n='      - name: Validate the record' '$0 == n {f = 1; next} f && /^      - / {exit} f' "$wf")"
  [ "$(step_if 'Commit the record (PASS or FAIL, a failure is evidence too)')" = "$want" ] \
    && [ "$(step_if '"Release writer: push with the release-writer key"')" = "$want" ] \
    && [ "$(step_if 'Judge the run on this environment')" = "$want" ] \
    && [ "$(head -n 1 <<< "$v")" = '        id: record' ] && ! grep -q -F 'commit=' <<< "$v" \
    && [ "$(grep -F '"$GITHUB_OUTPUT"' <<< "$v" | tail -n 1 | sed 's/^ *//')" = 'bash scripts/gate-parent-job.sh plan "$CHAIN" "$rec" >> "$GITHUB_OUTPUT"' ] \
    && [ "$(grep -n -F 'acceptance-gate.py validate-record' <<< "$v" | cut -d: -f1)" -lt "$(grep -n -F 'bash scripts/gate-parent-job.sh plan' <<< "$v" | cut -d: -f1)" ]
  ok $? "workflow: the record is committed on the output commit of plan alone, written after the record is valid"
  # The artifact uploads every record committed in the candidate's tree beside the run's own: the step
  # "Name the record of this run" names that one in own-record.txt. Its own text runs here as GitHub runs it
  # (bash -eo pipefail): no record, one, two, beside one committed record; it never fails the job.
  local own="$T/own" body
  body="$(awk -v n='      - name: Name the record of this run' '$0 == n {f = 1; next} f && /^      - / {exit} f && r {sub(/^          /, ""); print} f && $0 == "        run: |" {r = 1}' "$wf")"
  mkdir -p "$own/candidate/docs/ledger/acceptance" "$own/tmp" && echo '{}' > "$own/candidate/docs/ledger/acceptance/committed.json"
  git -C "$own/candidate" init -q && git -C "$own/candidate" add . \
    && git -C "$own/candidate" -c user.name=self-test -c user.email=self-test@example.invalid commit -q -m committed
  own_run() { (cd "$own" && RUNNER_TEMP="$own/tmp" GITHUB_STEP_SUMMARY="$own/summary" bash --noprofile --norc -eo pipefail -c "$body") > "$own/out" 2>&1; }
  [ -n "$body" ] && own_run && [ -f "$own/tmp/own-record.txt" ] && [ ! -s "$own/tmp/own-record.txt" ] && grep -q 'wrote 0 records' "$own/out" \
    && echo '{}' > "$own/candidate/docs/ledger/acceptance/run.json" && own_run \
    && [ "$(cat "$own/tmp/own-record.txt")" = docs/ledger/acceptance/run.json ] \
    && echo '{}' > "$own/candidate/docs/ledger/acceptance/other.json" && own_run && [ ! -s "$own/tmp/own-record.txt" ] && grep -q 'wrote 2 records' "$own/out"
  ok $? "workflow: own-record.txt of the artifact names the one record the run wrote, none else, and the step never fails"
  # A discovery run is the input discovery of both triggers (boolean, default false), set as GATE_DISCOVERY in
  # the environment of the whole job live, so every plan of the job and the Job on the parent see the same value.
  [ "$(awk '$0 == "      discovery:" {f = 1; n++; next} f && !/^        / {f = 0} f && ($0 == "        type: boolean" || $0 == "        default: false") {c++} END {print n + 0 "/" c + 0}' "$wf")" = 2/4 ] \
    && [ "$(awk '$0 == "  live:" {j = 1; next} j && /^  [^ ]/ {exit} j && $0 == "    env:" {e = 1; next} e && !/^      / {e = 0} e' "$wf")" = "      GATE_DISCOVERY: \${{ inputs.discovery == true }}
      ACCEPT_PART: \${{ inputs.part }} # empty (a whole run) or one: read by gate-parent-job.sh and the suite
      ACCEPT_HOLD_HOURS: \${{ inputs.hold_hours }} # the pause the create request asked for: the recorded one must be it" ] \
    && [ "$(grep -c -F 'ACCEPT_HOLD_HOURS: ${{ inputs.hold_hours }}' "$wf")" = 2 ]
  ok $? "workflow: the input discovery (boolean, default false) is GATE_DISCOVERY of the whole job live, the part its ACCEPT_PART, and both parts get the hours of the create request"
  # Part two commits on the plan of a complete cutover alone, after the record is valid and carries part one on;
  # part one never reaches the step that offers a record to the commit; no job of part one runs in part two.
  v="$(awk -v n='      - name: "Part two: the one record is valid and carries part one on"' '$0 == n {f = 1; next} f && /^      - / {exit} f' "$wf")"
  want="steps.one_record.outputs.commit == 'true'"
  [ "$(step_if '"Part two: commit the one record (PASS or FAIL)"')" = "$want" ] && [ "$(step_if '"Part two: push with the release-writer key"')" = "$want" ] \
    && [ "$(step_if 'Validate the record')" = "steps.run.outputs.not_measured != 'true' && inputs.part != 'one'" ] \
    && grep -q -F 'set -euo pipefail' <<< "$v" && ! grep -q -F 'commit=' <<< "$v" \
    && [ "$(grep -n -F -e 'acceptance-gate.py validate-record' -e 'gate-parent-job.sh complete --judge "$PART/judge"' -e 'gate-parent-job.sh joined' -e 'gate-parent-job.sh plan' <<< "$v" | grep -o -e validate-record -e 'sh complete' -e joined -e 'sh plan' | tr '\n' ' ')" = 'validate-record sh complete joined sh plan ' ] \
    && ! grep -q -F 'record-complete' <<< "$v" \
    && [ "$(grep -F 'plan "$CHAIN" "$rec"' <<< "$v" | sed 's/^ *//')" = 'bash scripts/gate-parent-job.sh plan "$CHAIN" "$rec" >> "$GITHUB_OUTPUT"' ] \
    && [ "$(grep -c -F "github.event_name != 'merge_group' && inputs.part != 'two' &&" "$wf")" = 2 ] && [ "$(grep -c -F "inputs.part == 'two' && needs.unit" "$wf")" = 1 ]
  ok $? "workflow: part one offers no record to the commit; part two commits a valid record that the named program calls complete and that carries part one on, for a complete cutover"
  # The step of the sealed record builds the program before anything waits; a second part two of an installation that has
  # its record is refused by the step's own text, before that record is touched.
  o="$(rg="$wf" step_body '"Part two: open the sealed record of part one"')" u=''
  [ "$(grep -o -e 'job.sh unseal' -e 'job.sh judge' -e 'GITHUB_OUTPUT' <<< "$o" | tr '\n' ' ')" = 'job.sh unseal job.sh judge GITHUB_OUTPUT ' ] || u="$u order"
  [ "$(awk '/^  part_two:/ {f = 1} f && /- uses: actions\/checkout/ {c = 1} c && /fetch-depth: 0/ {print "whole"; exit} c && /- name:/ {exit}' "$wf")" = whole ] || u="$u history"
  o="$(rg="$wf" step_body '"Part two: the one record is valid and carries part one on"')"
  mkdir -p "$T/part/again/record" "$T/part/again/docs/ledger/acceptance"; echo new > "$T/part/again/record/envone-r1.json"; echo first > "$T/part/again/docs/ledger/acceptance/envone-r1.json"
  ( cd "$T/part/again" && PART="$T/part/again" PARTIAL=x CHAIN=complete GITHUB_OUTPUT="$T/part/again/o" bash --noprofile --norc -eo pipefail -c "$o" ) > "$T/part/out" 2>&1 && u="$u second-run"
  grep -q 'is there already: one installation gives one record' "$T/part/out" && [ "$(cat "$T/part/again/docs/ledger/acceptance/envone-r1.json")" = first ] || u="$u first-record"
  [ -n "$o" ] && [ -z "$u" ]; ok $? "workflow: part two builds the named program before its wait, from a whole history, and a second part two leaves the first record as it is$u"
  reset_stub
  ( export STUB_FAIL_TIMES=2 GATE_UNREAD_MINUTES=5; SECRET_DIR="$T/sec" SCRATCH="$T/scr" SHARED="$T/sh" GATE_WAIT_SECONDS=0 GATE_READ_SECONDS=5
    inner_setup; inner_addresses ) > "$T/w6.out" 2>&1
  [ "$(grep -c '^gate: waiting to read the nodes of region a (203.0.113.1): Unable to connect to the server: http2: client connection lost$' "$T/w6.out")" = 2 ] \
    && grep -q '^gate: region a (203.0.113.1) read for the first time' "$T/w6.out" && grep -q '^gate: region b (203.0.113.24) read for the first time' "$T/w6.out"
  ok $? "wait: a region not reached yet is read again within its bound, saying so at every try"
  reset_stub
  ( export STUB_DOWN=a GATE_UNREAD_MINUTES=0; SECRET_DIR="$T/sec" SCRATCH="$T/scr" SHARED="$T/sh" GATE_WAIT_SECONDS=0 GATE_READ_SECONDS=5
    inner_setup; inner_addresses ) > "$T/w7.out" 2>&1
  grep -qx 'GATE-ERROR region a (203.0.113.1) could not be read for 0 minutes: Unable to connect to the server: dial tcp 203.0.113.1:6443: i/o timeout' "$T/w7.out" \
    && grep -qx 'GATE-OUTPUT rc=1' "$T/w7.out" && ! grep -q 'sec/kb' "$T/calls"
  ok $? "wait: the addresses end at once when a region cannot be read, naming it, without reading the other"
  # Two regions on two providers: the node of region a states its outside address, the node of region b does not,
  # and the installation's facts and its network registry hold it. The tool is this repository's own, as it is in the Job.
  reset_stub
  cp "$TOOLS/scripts/gate-outside-dial.py" "$T/sec/"
  # fx FILE ENTRIES PROGRAM ARGS...: the object PROGRAM makes; entries is the registry's list, own the entry of each region
  fx() { jq -n --argjson entries "$2" "${@:4}" '
      def node($role; $pairs): {metadata: {labels: {"catalyst.openova.io/role": $role}}, status: {addresses: [$pairs[] | {type: .[0], address: .[1]}]}};
      def cm($name; $data): {kind: "ConfigMap", metadata: {name: $name}, data: $data};
      def own($name; $id): cm("cilium-config"; {"cluster-name": $name, "cluster-id": $id});
      def registry: cm("sovereign-network-registry"; {NETWORK_REGISTRY_JSON: ({regions: $entries} | tojson)});
      '"$3" > "$1"; }
  reg='[{"clusterName": "mesh-a", "clusterID": 1, "siteTunnel": {"endpoint": "203.0.113.1"}, "egressAddresses": ["198.51.100.1", "203.0.113.1"]},
        {"clusterName": "mesh-b", "clusterID": 2, "siteTunnel": {"endpoint": "192.0.2.44"}, "egressAddresses": ["198.51.100.2", "192.0.2.44"]}]'
  fx "$T/nodesa.json" "$reg" '{items: [node("control-plane"; [["InternalIP", "10.0.0.5"], ["ExternalIP", "203.0.113.1"]]), node("worker"; [["ExternalIP", "198.51.100.9"]])]}'
  fx "$T/nodesb.json" "$reg" '{items: [node("control-plane"; [["InternalIP", "10.1.0.5"]]), node("worker"; [["ExternalIP", "198.51.100.8"]])]}'
  fx "$T/cilium-configa.json" "$reg" 'own("mesh-a"; "1")'; fx "$T/cilium-configb.json" "$reg" 'own("mesh-b"; "2")'
  fx "$T/sovereign-network-registrya.json" "$reg" registry; cp "$T/sovereign-network-registrya.json" "$T/sovereign-network-registryb.json"
  facts='cm("infrastructure-facts"; {"facts.auto.tfvars.json": ({region_code: $r, control_plane_public_ips_json: ({a: "203.0.113.1", b: "192.0.2.44"} | tojson)} | tojson)})'
  fx "$T/infrastructure-factsa.json" "$reg" "$facts" --arg r a; fx "$T/infrastructure-factsb.json" "$reg" "$facts" --arg r b
  # What region_addresses reads out of one region's file: ra NAME WANTED-ADDRESSES FILE...
  mkdir -p "$T/ra"
  ra() { local name="$1" want="$2"; shift 2; cat "$@" > "$T/ra/b.json"
    [ "$(region_addresses "$T/ra/b.json" 2>&1)" = "{\"region\":\"b\",\"addresses\":$want}" ]; ok $? "region-addresses: $name"; }
  nb="$T/nodesb.json"; cb="$T/cilium-configb.json"; rb="$T/sovereign-network-registryb.json"
  ra "a region whose node states no outside address has the one of its own registry entry" '["192.0.2.44"]' "$nb" "$cb" "$rb"
  fx "$T/ra/n" "$reg" '{items: [node("control-plane"; [["ExternalIP", "203.0.113.2"], ["ExternalIP", ""]]), node("control-plane"; [["ExternalIP", "203.0.113.10"]])]}'
  ra "the ExternalIP of every control-plane node, and the registry is not asked" '["203.0.113.2","203.0.113.10"]' "$T/ra/n" "$cb" "$rb"
  ra "none without the registry" '[]' "$nb" "$cb"
  ra "none without the cilium-config" '[]' "$nb" "$rb"
  ra "none from an empty file" '[]' /dev/null
  fx "$T/ra/c" "$reg" 'own("mesh-c"; "2")'; ra "none when the registry does not hold the cluster's name" '[]' "$nb" "$T/ra/c" "$rb"
  fx "$T/ra/c" "$reg" 'own("mesh-b"; "3")'; ra "none when the registry does not hold the cluster's number" '[]' "$nb" "$T/ra/c" "$rb"
  fx "$T/ra/r" '[{"clusterName": "mesh-b", "clusterID": 2, "egressAddresses": ["192.0.2.44"]}]' registry
  ra "none from an entry without a site tunnel" '[]' "$nb" "$cb" "$T/ra/r"
  for v in '{' '' '[]'; do
    fx "$T/ra/r" "$reg" 'cm("sovereign-network-registry"; {NETWORK_REGISTRY_JSON: $v})' --arg v "$v"
    cat "$nb" "$cb" "$T/ra/r" > "$T/ra/b.json"; cp "$T/nodesa.json" "$T/ra/a.json"
    o="$(region_addresses "$T/ra/a.json" "$T/ra/b.json" 2> "$T/ra/err")"
    [ "$?" = 2 ] && [ -z "$o" ] && [ "$(cat "$T/ra/err")" = "gate-parent-job: region b: NETWORK_REGISTRY_JSON of the ConfigMap sovereign-network-registry is not a JSON object" ]
    ok $? "region-addresses: the registry '$v' is not a JSON object: refused by the region's name, and no region is printed"
  done
  echo '{' > "$T/ra/b.json"; o="$(region_addresses "$T/ra/a.json" "$T/ra/b.json" 2> /dev/null)"; [ "$?" = 2 ] && [ -z "$o" ]
  ok $? "region-addresses: a file that cannot be read is refused, and no region is printed"
  ( SECRET_DIR="$T/sec" SCRATCH="$T/scr" SHARED="$T/sh" GATE_WAIT_SECONDS=0 GATE_READ_SECONDS=5; inner_setup; inner_addresses ) > "$T/w8.out" 2>&1
  grep -qx 'GATE-OUTPUT list=203.0.113.1,192.0.2.44' "$T/w8.out" && grep -qx 'GATE-OUTPUT rc=0' "$T/w8.out" \
    && grep -q '^GATE-OUTPUT way=the program of the commit under test' "$T/w8.out"
  ok $? "addresses: both regions of two providers, as the program of the commit under test finds them"
  ( export STUB_NO_RECORD=1; SECRET_DIR="$T/sec" SCRATCH="$T/scr" SHARED="$T/sh" GATE_WAIT_SECONDS=0 GATE_READ_SECONDS=5
    inner_setup; inner_addresses ) > "$T/w9.out" 2>&1
  grep -q '^gate: the ConfigMap flux-system/sovereign-network-registry of region b (203.0.113.24) could not be read: Error from server (Forbidden)' "$T/w9.out" \
    && grep -q '^outside-addresses: no control-plane node of region a has an ExternalIP address' "$T/w9.out" && grep -qx 'GATE-OUTPUT rc=1' "$T/w9.out"
  ok $? "addresses: a region without an outside address is an error that names it"
  # The session of the owner: minted for the address the installation keeps as its owner and for nobody else. When it keeps
  # none or cannot be read there is no session, and the reason is said; an address given by the caller stays that one.
  minted() { ( kubectl() { case "$*" in *orgEmail*) [ "$OWNED" != unreadable ] && printf '%s' "$OWNED" ;; *) printf x ;; esac; }
    sovereign-acceptance() { cat > /dev/null; echo "$*"; }; OWNED="$1" KA=ka ENV_LABEL=t1; mint "$2" ); }
  o="mint-session --key - --issuer x"
  refused() { minted "$1" '' > "$T/minted.out" 2> "$T/minted.err"; [ "$?" = 1 ] && [ ! -s "$T/minted.out" ] && grep -q "^no owner session is made: $2 (ConfigMap catalyst-system/sovereign-fqdn, key orgEmail)$" "$T/minted.err"; }
  [ "$(minted gate@mail.test '')" = "$o --email gate@mail.test" ] && [ "$(minted gate@mail.test user@t1.test)" = "$o --email user@t1.test --ttl 1h" ] \
    && refused unreadable "the owner of the installation could not be read" \
    && refused '' "the installation names no owner address" && refused 'no address' "the installation names no owner address"
  ok $? "the owner session of the gate is the installation's own owner's; when it names none or cannot be read, no session is made and the reason is said"
  # An installation created from an older release: its program answers with its usage line and exit 2.
  ( export STUB_OLD_PROGRAM=1 STUB_NO_RECORD=1; SECRET_DIR="$T/sec" SCRATCH="$T/scr" SHARED="$T/sh" GATE_WAIT_SECONDS=0 GATE_READ_SECONDS=5
    inner_setup; inner_addresses ) > "$T/w11.out" 2>&1
  grep -q '^gate-outside-dial: region b: no control-plane node has an ExternalIP address' "$T/w11.out" && grep -qx 'GATE-OUTPUT rc=1' "$T/w11.out"
  ok $? "addresses: an older program and a region without an outside address is an error that names it"
  ( export STUB_OLD_PROGRAM=1; SECRET_DIR="$T/sec" SCRATCH="$T/scr" SHARED="$T/sh" GATE_WAIT_SECONDS=0 GATE_READ_SECONDS=5
    inner_setup; inner_addresses ) > "$T/w12.out" 2>&1
  grep -qx 'GATE-OUTPUT list=192.0.2.44,203.0.113.1' "$T/w12.out" && grep -qx 'GATE-OUTPUT rc=0' "$T/w12.out" \
    && grep -q '^GATE-OUTPUT way=the ExternalIP of the control-plane nodes or else the network registry: ' "$T/w12.out"
  ok $? "addresses: an older program without the subcommand: from the nodes or else the registry, and the output says so"
  # Every other error is passed on and never covered by the older way: oa NAME EXIT-CODE MESSAGE
  cp "$T/nodesa.json" "$T/ra/a.json"; cat "$nb" "$cb" "$rb" > "$T/ra/b.json"
  oa() { o="$(STUB_OUTSIDE_RC="$2" STUB_OUTSIDE_ERR="$3" outside_addresses "$T/sec/gate-outside-dial.py" "$T/ra/a.json" "$T/ra/b.json" 2> "$T/ra/err")"
    [ "$?" = 2 ] && [ -z "$o" ] && [ "$(cat "$T/ra/err")" = "$3"$'\n'"gate-parent-job: sovereign-acceptance outside-addresses ended with exit code $2" ]
    ok $? "outside-addresses: $1 is passed on, the older way is not taken"; }
  oa "an error of the program's own" 2 'outside-addresses: no control-plane node of region b'
  oa "a usage line that names the subcommand" 2 'usage: sovereign-acceptance run|discover|mint-session|waf-proof|outside-addresses [flags]  (see README.md)'
  oa "another exit code beside an old usage line" 1 'usage: sovereign-acceptance run|discover|mint-session|waf-proof [flags]  (see README.md)'
  o="$(PATH=/usr/bin:/bin; outside_addresses "$T/sec/gate-outside-dial.py" "$T/ra/a.json" "$T/ra/b.json" 2> "$T/ra/err")"
  [ "$?" = 2 ] && [ -z "$o" ] && grep -qx 'gate-parent-job: sovereign-acceptance outside-addresses ended with exit code 127' "$T/ra/err"
  ok $? "outside-addresses: a program that is not there is an error, the older way is not taken"
  body="$(awk '/^ +for r in a b; do$/ {f = 1; b = ""} f {sub(/^            /, ""); b = b $0 "\n"} f && /gate-parent-job.sh outside-addresses/ {printf "%s", b; exit}' "$wf")"
  # wb OUT [NAME=VALUE]: that text, as GitHub runs it, with the outputs it wrote
  wb() { ( cd "$TOOLS" && d="$T/$1" && mkdir -p "$d" && cp "$T/sec/ka" "$d/a.yaml" && cp "$T/sec/kb" "$d/b.yaml" && export d l="$d" "${@:2}" \
    && bash --noprofile --norc -euo pipefail -c "$body"$'\n''cat "$o/outputs"' ) > "$T/$1.out" 2>&1; }
  wb w10; [ -n "$body" ] && grep -qx 'list=203.0.113.1,192.0.2.44' "$T/w10.out" && grep -q '^way=the program of the commit under test' "$T/w10.out"
  ok $? "workflow: a run on its own machine reads the same addresses"
  wb w13 STUB_OLD_PROGRAM=1; [ -n "$body" ] && grep -qx 'list=192.0.2.44,203.0.113.1' "$T/w13.out" && grep -q '^way=the ExternalIP of the control-plane nodes or else' "$T/w13.out"
  ok $? "workflow: a run on its own machine takes the older way for an older program too"
  rm -f "$T"/nodes*.json "$T"/cilium-config*.json "$T"/sovereign-network-registry*.json "$T"/infrastructure-facts*.json "$T/sec/gate-outside-dial.py"

  # the manifests
  mkdir -p "$T/tools/scripts" "$T/m"
  for f in gate-outside-dial.py standing-gate.py standing-update.sh sso-zero-click-probe.mjs; do echo "tool $f" > "$T/tools/scripts/$f"; done
  echo "region-a-credential-abc" > "$T/ka"; echo "region-b-credential-def" > "$T/kb"; echo "owner-session-ghi" > "$T/session"
  local JI PI TG=203.0.113.1,203.0.113.24
  JI="ghcr.io/openova-io/openova/conformance@sha256:$(printf 'a%.0s' {1..64})"
  PI="ghcr.io/openova-io/openova/conformance@sha256:$(printf 'b%.0s' {1..64})"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GATE_SESSION_FILE="$T/session" GATE_TOOLS="$T/tools" \
      GATE_PULL_USER=bot GATE_PULL_TOKEN=pull-token-jkl ENV_LABEL=hw307 GATE_RUN=42 ACCEPT_API_PORT_OUTSIDE=1.2.3.4=timeout \
      ACCEPT_PEER_PORTS_OUTSIDE=1.2.3.4:2379=timeout,1.2.3.4:12379=timeout \
      ACCEPT_MANIFEST=/runner/gates.json CATALYST_SESSION=env-session-mno
    TOOLS="$T/tools" manifests live gate-42-1-live-abc "$JI" "$PI" "$T/m" )
  ok $? "manifests: written"
  python3 - "$T/m/job.json" <<'PY'
import json, sys
j = json.load(open(sys.argv[1])); p = j["spec"]["template"]["spec"]; bad = []
if j["metadata"]["namespace"] != "acceptance-gate": bad.append("namespace")
if p.get("automountServiceAccountToken") is not False: bad.append("token mounted")
sc = p["securityContext"]
if not (sc.get("runAsNonRoot") and sc.get("seccompProfile", {}).get("type") == "RuntimeDefault"): bad.append("pod security")
for c in p["containers"]:
    s = c["securityContext"]
    if s.get("allowPrivilegeEscalation") is not False or s.get("capabilities") != {"drop": ["ALL"]}: bad.append(c["name"] + " security")
    for k in ("requests", "limits"):
        if set(c["resources"].get(k, {})) != {"cpu", "memory"}: bad.append(c["name"] + " " + k)
    if "@sha256:" not in c["image"]: bad.append(c["name"] + " image by tag")
    names = {e["name"] for e in c["env"]}
    if "CATALYST_SESSION" in names or "ACCEPT_MANIFEST" in names: bad.append(c["name"] + " env")
    if not {"ACCEPT_API_PORT_OUTSIDE", "ACCEPT_PEER_PORTS_OUTSIDE", "ENV_LABEL"} <= names: bad.append(c["name"] + " inputs")
if [c["name"] for c in p["containers"]] != ["gate", "probe"]: bad.append("containers")
if j["spec"]["backoffLimit"] != 0 or not j["spec"].get("activeDeadlineSeconds"): bad.append("job spec")
if p.get("imagePullSecrets") != [{"name": "gate-42-1-live-abc-pull"}]: bad.append("pull secret")
if any(k in p for k in ("hostNetwork", "hostPID", "hostIPC")): bad.append("host namespaces")
print(bad) if bad else None
sys.exit(1 if bad else 0)
PY
  ok $? "manifests: the Job is at Pod Security restricted, with requests and limits, images by digest, no token, the inputs"
  ! grep -q -e credential -e session -e pull-token "$T/m/job.json"; ok $? "manifests: no kubeconfig, session or pull credential in the Job object"
  python3 -c 'import base64, json, sys; d = json.load(open(sys.argv[1]))["data"]; sys.exit(0 if base64.b64decode(d["ka"]).startswith(b"region-a-credential") and base64.b64decode(d["session"]) == b"owner-session-ghi" and "gate-parent-job.sh" in d and "sso-zero-click-probe.mjs" in d else 1)' "$T/m/secret.json"
  ok $? "manifests: the Secret of the run holds the kubeconfigs, the session and the scripts"
  python3 -c 'import json, sys; s = json.load(open(sys.argv[1])); sys.exit(0 if s["type"] == "kubernetes.io/dockerconfigjson" else 1)' "$T/m/pull.json"
  ok $? "manifests: the pull Secret is of type dockerconfigjson"
  # What bounds a Pod whose runner was stopped between two creates: the wait for the inputs, and the Job of the pull Secret.
  jq -e --arg image "$JI" --arg s "$INPUT_SECONDS" '.spec.template.spec | . as $p | (.volumes | map({key: .name, value: .}) | from_entries) as $v
      | $v.inputs.secret == {secretName: "gate-42-1-live-abc", defaultMode: 288, optional: true} and $v.run.emptyDir.medium == "Memory"
      and ([.volumes[] | select(.secret)] | length == 1) and all(.containers[].volumeMounts[]; .name != "inputs")
      and (.initContainers | length == 1) and (.initContainers[0] | .image == $image and .resources == $p.containers[0].resources
        and .securityContext == $p.containers[0].securityContext and .command[-3:] == ["/run/gate-inputs", "/run/gate-secret", $s]
        and [.volumeMounts[] | .name, .mountPath] == ["inputs", "/run/gate-inputs", "run", "/run/gate-secret"])' "$T/m/job.json" > /dev/null \
    && [ "$INPUT_SECONDS" -le 900 ]
  ok $? "manifests: no container of the gate reads the Secret of the run itself; an init container waits a quarter of an hour at most and hands it over in memory"
  jq -e --arg image "$JI" '.kind == "Job" and .metadata.name == "gate-42-1-live-abc-pull" and .spec.parallelism == 0 and ([.spec | .activeDeadlineSeconds, .ttlSecondsAfterFinished | numbers] | length == 2 and .[0] <= 3600 and .[1] <= 60)
      and (.spec.template.spec | .restartPolicy == "Never" and .automountServiceAccountToken == false and .securityContext.runAsNonRoot
        and (has("volumes") or has("imagePullSecrets") | not) and [.containers[].image] == [$image])' "$T/m/pull-job.json" > /dev/null
  ok $? "manifests: the Job of the pull Secret starts no Pod and ends within the hour"
  waited() { # waited SECONDS: the init container's own command, on folders of the test
    local w; mapfile -d '' -t w < <(jq -j --arg from "$T/w/from" --arg to "$T/w/to" --arg s "$1" '.spec.template.spec.initContainers[0].command[:-3] + [$from, $to, $s] | .[] + "\u0000"' "$T/m/job.json")
    timeout -k 5 90 "${w[@]}" > "$T/w/out" 2>&1
  }
  mkdir -p "$T/w/from/..one" "$T/w/from/..two" "$T/w/to"; ln -s ..one "$T/w/from/..data"
  waited 0; o=$?
  [ "$o" = 1 ] && grep -q 'did not come within 0 seconds: its runner was stopped' "$T/w/out" && [ -z "$(ls "$T/w/to")" ]
  ok $? "run: a runner that is killed before the last object leaves a Pod that ends by itself, with the reason"
  # The kubelet swaps the folder ..data as one, then links the names: the copy takes the folder, so it is whole.
  echo script > "$T/w/from/..two/gate-parent-job.sh"; echo key > "$T/w/from/..two/ka"
  ( sleep 1; ln -sfn ..two "$T/w/from/..data" ) &
  waited 60; o=$?; wait "$!"
  [ "$o" = 0 ] && [ "$(cat "$T/w/to/gate-parent-job.sh" "$T/w/to/ka" | paste -sd' ' -)" = 'script key' ] && [ "$(stat -c %A "$T/w/to/ka" | cut -c 5-)" = '------' ]
  ok $? "run: the inputs that arrive while the Pod waits are handed over whole, readable by their owner alone"
  mkdir -p "$T/m2"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb"; TOOLS="$T/tools" manifests addresses gate-1-1-addresses-x "$JI" none "$T/m2" )
  python3 -c 'import json, sys; p = json.load(open(sys.argv[1]))["spec"]["template"]["spec"]; sys.exit(0 if [c["name"] for c in p["containers"]] == ["gate"] and "imagePullSecrets" not in p else 1)' "$T/m2/job.json"
  ok $? "manifests: addresses runs the container gate only"
  mkdir -p "$T/m4"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GATE_DISCOVERY=true; TOOLS="$T/tools" manifests live gate-3-1-live-x "$JI" "$PI" "$T/m4" )
  jq -e '[.spec.template.spec.containers[] | select(.name == "gate") | .env[] | select(.name == "GATE_DISCOVERY") | .value] == ["true"]' "$T/m4/job.json" > /dev/null \
    && jq -e '[.spec.template.spec.containers[].env[] | select(.name == "GATE_DISCOVERY")] == []' "$T/m/job.json" > /dev/null
  ok $? "manifests: a discovery run's GATE_DISCOVERY reaches the container gate of the Job, and a run without it gives the Job none"

  # the resources: requests the parent can schedule, limits as the ceiling, GATE_RESOURCES over the defaults
  python3 - "$T/m/job.json" <<'PY'
import json, re, sys
def q(v):  # millicores or bytes
    m = re.fullmatch(r"([0-9]+)m", v)
    if m: return int(m.group(1))
    m = re.fullmatch(r"([0-9]+)(Ki|Mi|Gi)", v)
    return int(m.group(1)) << {"Ki": 10, "Mi": 20, "Gi": 30}[m.group(2)] if m else int(float(v) * 1000)
cs = json.load(open(sys.argv[1]))["spec"]["template"]["spec"]["containers"]
req = lambda r: sum(q(c["resources"]["requests"][r]) for c in cs)
bad = []
if req("cpu") > 500: bad.append("the Pod requests %dm CPU" % req("cpu"))
if req("memory") > 1 << 30: bad.append("the Pod requests %dMi" % (req("memory") >> 20))
for c in cs:
    for r in ("cpu", "memory"):
        if q(c["resources"]["requests"][r]) > q(c["resources"]["limits"][r]): bad.append(c["name"] + " request above limit")
lim = {c["name"]: c["resources"]["limits"] for c in cs}
if lim != {"gate": {"cpu": "1", "memory": "1Gi"}, "probe": {"cpu": "1", "memory": "2Gi"}}: bad.append("limits %s" % lim)
print(bad) if bad else None
sys.exit(1 if bad else 0)
PY
  ok $? "resources: the live Pod requests at most 500m CPU and 1Gi in all, the limits stay 1 CPU 1Gi and 1 CPU 2Gi"
  grep -qx 'its Pod requests 350m CPU and 384Mi (gate 250m CPU 256Mi, probe 100m CPU 128Mi); limits 2000m CPU and 3072Mi (gate 1 CPU 1Gi, probe 1 CPU 2Gi)' "$T/m/resources"
  ok $? "resources: the line the run prints names what the Pod requests and its limits"
  mkdir -p "$T/m3"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GATE_RESOURCES='probe.requests.memory=1Gi, gate.limits.cpu=2500m'
    TOOLS="$T/tools" manifests live gate-2-1-live-x "$JI" "$PI" "$T/m3" )
  python3 -c '
import json, sys
c = {x["name"]: x["resources"] for x in json.load(open(sys.argv[1]))["spec"]["template"]["spec"]["containers"]}
sys.exit(0 if c == {"gate": {"requests": {"cpu": "250m", "memory": "256Mi"}, "limits": {"cpu": "2500m", "memory": "1Gi"}},
                    "probe": {"requests": {"cpu": "100m", "memory": "1Gi"}, "limits": {"cpu": "1", "memory": "2Gi"}}} else 1)' "$T/m3/job.json"
  ok $? "resources: GATE_RESOURCES raises the values it names, the others keep their defaults"
  local bad_res rc_all=0
  for bad_res in 'gate.requests.memory=lots' 'sidecar.requests.cpu=1' 'gate.request.cpu=1' 'gate.requests.cpu' 'gate.requests.cpu=0m' \
      'gate.requests.memory=512M' 'gate.requests.cpu=512Mi' 'probe.requests.memory=4Gi' 'gate.limits.cpu=100m' 'gate.requests.cpu=1,gate.requests.cpu=2'; do
    ( GATE_RESOURCES="$bad_res" resources_json ) > /dev/null 2>&1; [ $? = 2 ] || { echo "not refused: $bad_res"; rc_all=1; }
  done
  ok "$rc_all" "resources: an unknown key, a key named twice, a quantity of the wrong form or 0, a request above its limit: exit code 2"
  reset_stub
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=55 GATE_RESOURCES='probe.requests.memory=3Gi'
    TOOLS="$T/tools" cmd_run --mode live --out "$T/r13" --targets "$TG" --job-image "$JI" --probe-image "$PI" ) > "$T/r13.out" 2>&1
  o=$?
  [ "$o" = 2 ] && [ "$(calls)" = 0 ] && grep -q 'probe.requests.memory=3Gi is above its limit 2Gi' "$T/r13.out"
  ok $? "run: GATE_RESOURCES that is not valid ends the run with exit code 2 before anything is created on the parent"

  # images by digest only
  ( GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" cmd_run --mode live --out "$T/r0" --targets "$TG" --job-image ghcr.io/x/y:latest --probe-image "$PI" ) 2>/dev/null
  [ $? = 2 ]; ok $? "run: a Job image named by a tag is refused"
  ( GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" cmd_run --mode live --out "$T/r0" --targets "$TG" --job-image "$JI" ) 2>/dev/null
  [ $? = 2 ]; ok $? "run: live without a probe image is refused"
  ( cmd_run --mode sweep --out "$T/r0" --targets "$TG" --job-image "$JI" ) 2>/dev/null; [ $? = 2 ]; ok $? "run: an unknown mode is refused"

  # the files of the Job: emitted, streamed, parsed
  printf 'line one\n\x00\x01 binary\n' > "$T/payload"
  { echo "suite output"; echo "::warning::from the cluster"; emit_file record/hw307-1.json "$T/payload"; out "suite_rc=0"
    summ "Hand-over chain: completed"; echo "GATE-ERROR a message"; echo GATE-DONE; } > "$T/log.txt"
  parse_log "$T/log.txt" "$T/p1" 2>/dev/null && cmp -s "$T/payload" "$T/p1/files/record/hw307-1.json" \
    && grep -qx 'suite_rc=0' "$T/p1/outputs" && grep -qx 'Hand-over chain: completed' "$T/p1/summary.md" && grep -qx 'a message' "$T/p1/errors"
  ok $? "files: a file the Job prints arrives whole, with the outputs, the summary and the errors"
  view_filter < "$T/log.txt" | grep -q -e 'bGluZSBvbmUK' -e 'GATE-FILE'; [ $? = 1 ]; ok $? "files: the streamed log hides the file blocks"
  sed 's/^bGluZSBvbmUK/bGluZSB0d28K/' "$T/log.txt" > "$T/bad.txt"
  parse_log "$T/bad.txt" "$T/p2" 2>/dev/null; [ $? = 1 ]; ok $? "files: a changed file fails on its SHA-256"
  grep -v '^GATE-DONE$' "$T/log.txt" > "$T/nodone.txt"
  parse_log "$T/nodone.txt" "$T/p3" 2>/dev/null; [ $? = 1 ]; ok $? "files: a log without GATE-DONE fails"
  grep -v '^GATE-FILE-END' "$T/log.txt" > "$T/noend.txt"
  parse_log "$T/noend.txt" "$T/p4" 2>/dev/null; [ $? = 1 ]; ok $? "files: a block without its end fails"
  { echo "GATE-FILE-BEGIN ../escape $(sha256sum < "$T/payload" | cut -c1-64)"; base64 -w 76 < "$T/payload"; echo "GATE-FILE-END ../escape"; echo GATE-DONE; } > "$T/esc.txt"
  parse_log "$T/esc.txt" "$T/p5" 2>/dev/null; [ $? = 1 ] && [ ! -e "$T/escape" ]; ok $? "files: a path outside the folder is refused"

  # the Secrets of a run hold the logins: with GATE_LOGIN_DIR they are written there alone, also for a moment
  reset_stub; mkdir -p "$T/ld"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GATE_TOOLS="$T/tools" GITHUB_RUN_ID=42 ENV_LABEL=envone GATE_LOGIN_DIR="$T/ld" GATE_PULL_USER=bot GATE_PULL_TOKEN=pull-token-jkl
    TOOLS="$T/tools" cmd_run --mode live --out "$T/r0" --targets "$TG" --job-image "$JI" --probe-image "$PI" ) > "$T/r0.out" 2>&1 \
    && [ "$(grep -o 'create -f [^ ]*' "$T/calls" | paste -sd' ' -)" = "create -f $T/r0/pull-job.json create -f $T/ld/pull.json create -f $T/r0/job.json create -f $T/r0/policy.json create -f $T/ld/secret.json" ] \
    && [ -z "$(find "$T/ld" -type f)" ]
  ok $? "run: the Secrets are written to the folder of the logins, not beside the output, and are gone after it"
  OWNER() { jq -r '[.metadata.ownerReferences[] | .kind, .uid] | join(" ")' "$T/created-$1.json"; }
  [ "$(OWNER pull)" = "Job uid-pull-job" ] && [ "$(OWNER secret)" = "Job uid-job" ] && [ "$(OWNER policy)" = "Pod uid-pod" ] \
    && [ "$(grep -o 'delete job [^ ]*' "$T/calls" | sort -u | paste -sd' ' -)" = "delete job $(cat "$T/r0/name") delete job $(cat "$T/r0/name")-pull" ]
  ok $? "run: the pull Secret is there before the Pod that needs it and belongs to the Job that ends within the hour; both Jobs are deleted"

  # a whole run against the stand-in parent: created, streamed, read, deleted
  reset_stub
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GATE_TOOLS="$T/tools" GITHUB_RUN_ID=42 ENV_LABEL=hw307
    TOOLS="$T/tools" cmd_run --mode live --out "$T/r1" --targets "$TG" --job-image "$JI" --probe-image "$PI" ) > "$T/r1.out" 2>&1
  o=$?
  [ "$o" = 0 ] && cmp -s "$T/payload" "$T/r1/files/record/hw307-1.json" && [ -e "$T/created-job.json" ] && [ -e "$T/created-secret.json" ] \
    && grep -q "delete job gate-42-1-live-" "$T/calls" && grep -q "delete secret gate-42-1-live-" "$T/calls" && [ ! -e "$T/r1/secret.json" ]
  ok $? "run: the Secret and the Job are created, the record arrives, the Job and the Secret are deleted"
  [ "$(grep -o 'create -f [^ ]*' "$T/calls" | sed 's#.*/##' | paste -sd' ' -)" = "job.json policy.json secret.json" ] \
    && jq -e '.metadata.name == $n and .spec.podSelector.matchLabels["batch.kubernetes.io/job-name"] == $n
      and [.spec.egress[].to[].ipBlock.cidr] == ["203.0.113.1/32", "203.0.113.24/32"]' --arg n "$(cat "$T/r1/name")" "$T/created-policy.json" > /dev/null \
    && grep -q "delete networkpolicy gate-42-1-live-" "$T/calls"
  ok $? "run: the run's NetworkPolicy for its addresses is created before the Secret, without which no container starts, and deleted with it"
  [ "$(OWNER policy)" = "Pod uid-pod" ] && [ "$(OWNER secret)" = "Job uid-job" ] && jq -e '.spec.ttlSecondsAfterFinished > 0' "$T/created-job.json" > /dev/null
  ok $? "run: a runner that is killed leaves nothing: the Job deletes itself, the Secret goes with the Job and the NetworkPolicy with the Pod"
  reset_stub
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=44 STUB_NO_POD=30
    TOOLS="$T/tools" cmd_run --mode addresses --out "$T/r21" --targets "$TG" --job-image "$JI" ) > /dev/null 2>&1
  [ "$(OWNER policy)" = "Job uid-job" ]; ok $? "run: without a Pod in time the NetworkPolicy goes with the Job"
  reset_stub
  mkdir -p "$T/c1"; echo gate-45-1-live-x | tee "$T/c1/name" > "$T/c1/secrets"; echo '{}' > "$T/c1/policy.json"
  ( cmd_cleanup --out "$T/c1" ) > "$T/c1.out" 2>&1
  ! grep -q 'delete networkpolicy' "$T/calls" && grep -q 'delete job gate-45-1-live-x' "$T/calls" && grep -q 'delete secret gate-45-1-live-x' "$T/calls"
  ok $? "cleanup: while the container gate still runs its NetworkPolicy is left to its Pod, the Job and the Secret are deleted"
  POLICY_LEFT() { # the variables of the stub: whether a cleanup leaves the NetworkPolicy to the Pod
    reset_stub
    ( export "$@"; cmd_cleanup --out "$T/c1" ) > /dev/null 2>&1
    grep -q 'delete job gate-45-1-live-x' "$T/calls" && ! grep -q 'delete networkpolicy' "$T/calls"
  }
  local why_c rc_c=0
  for why_c in ImagePullBackOff ErrImagePull ContainerCreating CreateContainerConfigError InvalidImageName; do
    POLICY_LEFT "STUB_PROBE={\"waiting\": {\"reason\": \"$why_c\"}}" || { echo "deleted while the other container is in $why_c"; rc_c=1; }
  done
  ok "$rc_c" "cleanup: while the container gate still runs its NetworkPolicy is left to its Pod, whatever keeps the other container from starting"
  POLICY_LEFT STUB_GATE=waiting
  ok $? "cleanup: a container gate that may still start keeps its NetworkPolicy, which goes with its Pod"
  ! POLICY_LEFT STUB_GATE=terminated && ! POLICY_LEFT STUB_NO_POD=9 && ! POLICY_LEFT STUB_GATE=terminated 'STUB_PROBE={"running": {}}'
  ok $? "cleanup: without a Pod, or once the container gate has ended, the NetworkPolicy is deleted"
  local bad_r rc_r=0
  for bad_r in '' '203.0.113.0/24' 'console.hw307.omani.works'; do
    reset_stub
    ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=61
      TOOLS="$T/tools" cmd_run --mode addresses --out "$T/r15" --targets "$bad_r" --job-image "$JI" ) > "$T/r15.out" 2>&1
    [ $? = 2 ] && [ "$(calls)" = 0 ] && grep -q 'the run does not start' "$T/r15.out" || { echo "not refused: '$bad_r'"; rc_r=1; }
  done
  ok "$rc_r" "run: an empty address list, a range or a name refuses to start, before anything is created on the parent"
  grep -q '::warning::from the cluster' "$T/r1.out" && ! grep -q '::stop-commands::' "$T/r1.out"; ok $? "run: outside GitHub the log is streamed as it is"
  reset_stub
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_ACTIONS=true GITHUB_RUN_ID=43
    TOOLS="$T/tools" cmd_run --mode live --out "$T/r1b" --targets "$TG" --job-image "$JI" --probe-image "$PI" ) > "$T/r1b.out" 2>&1
  grep -q '^::stop-commands::' "$T/r1b.out" && grep -q '^::error::a message$' "$T/r1b.out"
  ok $? "run: on GitHub the streamed log cannot issue workflow commands; the Job's errors become annotations"
  reset_stub; cp "$T/nodone.txt" "$T/log.txt"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=44
    TOOLS="$T/tools" cmd_run --mode addresses --out "$T/r2" --targets "$TG" --job-image "$JI" ) > /dev/null 2>&1
  o=$?
  [ "$o" = 1 ] && grep -q "delete job gate-44-1-addresses-" "$T/calls" && grep -q "delete secret gate-44-1-addresses-" "$T/calls"
  ok $? "run: a Job that did not finish its work fails the run, and the Job and the Secret are still deleted"
  reset_stub
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=45 STUB_FAIL_TIMES=1 STUB_FINAL=forbidden
    TOOLS="$T/tools" cmd_run --mode regions --out "$T/r3" --targets "$TG" --job-image "$JI" ) > /dev/null 2>&1
  o=$?
  [ "$o" = 1 ] && grep -q "delete job gate-45-1-regions-" "$T/calls"
  ok $? "run: a refused create fails the run and still deletes by name"
  reset_stub; { echo "suite output"; echo GATE-DONE; } > "$T/log.txt"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=46 STUB_GATE=terminated STUB_HANG=1 GATE_FOLLOW_MAX=5
    TOOLS="$T/tools" cmd_run --mode addresses --out "$T/r4" --targets "$TG" --job-image "$JI" ) > /dev/null 2>&1
  o=$?
  [ "$o" = 0 ] && [ "$(grep -c ' logs -f ' "$T/calls")" = 1 ] && grep -q "delete job gate-46-1-addresses-" "$T/calls"
  ok $? "run: when the container gate has ended the log is read at once, though the Job has not ended"
  reset_stub; { echo "suite output"; echo GATE-DONE; } > "$T/log.txt"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=47 GITHUB_RUN_ATTEMPT=2
    TOOLS="$T/tools" cmd_run --mode addresses --out "$T/r5" --targets "$TG" --job-image "$JI" ) > /dev/null 2>&1
  o=$?
  [ "$o" = 0 ] && grep -Eqx 'gate-47-2-addresses-[0-9a-f]{6}' "$T/r5/name" && grep -q '"name": "gate-47-2-addresses-' "$T/created-job.json" \
    && grep -q "delete job gate-47-2-addresses-" "$T/calls" && grep -q "delete secret gate-47-2-addresses-" "$T/calls"
  ok $? "run: on a re-run (attempt 2) the Job and its Secret carry the attempt in their names and are deleted by them"
  local pull='{"waiting": {"reason": "ImagePullBackOff", "message": "Back-off pulling image \"x\": not found"}}'
  reset_stub
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=48 STUB_PROBE="$pull" GATE_PULL_MINUTES=0 GATE_START_MINUTES=0
    TOOLS="$T/tools" cmd_run --mode live --out "$T/r6" --targets "$TG" --job-image "$JI" --probe-image "$PI" ) > "$T/r6.out" 2>&1
  o=$?
  [ "$o" = 1 ] && grep -q 'could not pull an image of the Job for 0 minutes: probe:ImagePullBackOff (Back-off pulling image "x": not found)' "$T/r6.out" \
    && ! grep -q ' logs ' "$T/calls" && grep -q "delete job gate-48-1-live-" "$T/calls" && grep -q "delete secret gate-48-1-live-" "$T/calls"
  ok $? "run: a probe container in image pull back-off fails the run with its reason, without following the log, and deletes the Job"
  reset_stub
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=49 STUB_PROBE="$pull" GATE_START_MINUTES=0
    TOOLS="$T/tools" cmd_run --mode live --out "$T/r7" --targets "$TG" --job-image "$JI" --probe-image "$PI" ) > "$T/r7.out" 2>&1
  o=$?
  [ "$o" = 1 ] && grep -q 'did not start within 0 minutes; last: backoff probe:ImagePullBackOff' "$T/r7.out" && ! grep -q 'could not pull' "$T/r7.out"
  ok $? "run: a back-off shorter than GATE_PULL_MINUTES is waited on, within the bound GATE_START_MINUTES"
  reset_stub
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=54 GATE_START_MINUTES=0
    export STUB_UNSCHEDULED='0/1 nodes are available: 1 Insufficient memory. preemption: 0/1 nodes are available: 1 No preemption victims found for incoming pod.'
    TOOLS="$T/tools" cmd_run --mode live --out "$T/r12" --targets "$TG" --job-image "$JI" --probe-image "$PI" ) > "$T/r12.out" 2>&1
  o=$?
  [ "$o" = 1 ] && grep -q 'the Pod of the Job: waiting gate:not created,probe:not created (Pending; not scheduled: Unschedulable, 0/1 nodes are available: 1 Insufficient memory\.' "$T/r12.out" \
    && grep -q 'did not start within 0 minutes; last: waiting gate:not created,probe:not created (Pending; not scheduled: Unschedulable, 0/1 nodes' "$T/r12.out" \
    && ! grep -q ' logs ' "$T/calls" && grep -q "delete job gate-54-1-live-" "$T/calls" && grep -q "delete secret gate-54-1-live-" "$T/calls"
  ok $? "run: a Pod the scheduler has not placed is reported with its phase and the scheduler's reason, and the Job is deleted"
  reset_stub
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=50 STUB_PROBE='{"waiting": {"reason": "CreateContainerConfigError", "message": "no such key"}}'
    TOOLS="$T/tools" cmd_run --mode live --out "$T/r8" --targets "$TG" --job-image "$JI" --probe-image "$PI" ) > "$T/r8.out" 2>&1
  o=$?
  [ "$o" = 1 ] && grep -q 'cannot start: probe:CreateContainerConfigError (no such key)' "$T/r8.out" && [ "$(calls_of ' get pods ')" = 3 ] # its owner, the first reading, the cleanup
  ok $? "run: a container that can never start fails the run at the first reading"
  # The same Pod as the runner sees it when it is still there: its init container has ended, no container of the gate began.
  reset_stub
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=56 GATE_START_MINUTES=0
    export STUB_POD='{"items": [{"metadata": {"name": "p", "uid": "uid-pod"}, "spec": {"initContainers": [{"name": "inputs"}], "containers": [{"name": "gate"}]}, "status": {"phase": "Failed",
      "initContainerStatuses": [{"name": "inputs", "state": {"terminated": {"exitCode": 1}}}], "containerStatuses": [{"name": "gate", "state": {"waiting": {"reason": "PodInitializing"}}}]}}]}'
    TOOLS="$T/tools" cmd_run --mode addresses --out "$T/r23" --targets "$TG" --job-image "$JI" ) > "$T/r23.out" 2>&1
  o=$?
  [ "$o" = 1 ] && grep -q 'ended before its container gate started: the Secret of the run did not reach it' "$T/r23.out" && ! grep -q ' logs ' "$T/calls" && grep -q 'delete job gate-56-1-addresses-' "$T/calls"
  ok $? "run: a Pod that ended before its container gate started fails the run with that reason"
  reset_stub
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=57 GATE_PULL_MINUTES=0 GATE_START_MINUTES=0
    export STUB_POD='{"items": [{"metadata": {"name": "p", "uid": "uid-pod"}, "spec": {"initContainers": [{"name": "inputs"}], "containers": [{"name": "gate"}]}, "status": {"phase": "Pending",
      "initContainerStatuses": [{"name": "inputs", "state": {"waiting": {"reason": "ImagePullBackOff"}}}], "containerStatuses": [{"name": "gate", "state": {"waiting": {"reason": "PodInitializing"}}}]}}]}'
    TOOLS="$T/tools" cmd_run --mode addresses --out "$T/r24" --targets "$TG" --job-image "$JI" ) > "$T/r24.out" 2>&1
  o=$?
  [ "$o" = 1 ] && grep -q 'could not pull an image of the Job for 0 minutes: inputs:ImagePullBackOff' "$T/r24.out"
  ok $? "run: an init container whose image cannot be pulled fails the run with its reason"
  reset_stub; { echo "suite output"; echo GATE-DONE; } > "$T/log.txt"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=51 STUB_GATE=terminated STUB_PROBE='{"running": {}}' STUB_HANG=1 GATE_FOLLOW_MAX=5
    TOOLS="$T/tools" cmd_run --mode live --out "$T/r9" --targets "$TG" --job-image "$JI" --probe-image "$PI" ) > "$T/r9.out" 2>&1
  o=$?
  [ "$o" = 0 ] && [ "$(calls_of ' logs -f ')" = 1 ] && grep -q 'has not ended: its container gate has ended (still: probe:running); its log is read now' "$T/r9.out" \
    && grep -q "delete job gate-51-1-live-" "$T/calls"
  ok $? "run: a probe that hangs after the container gate has ended does not hold the run; it says so"
  reset_stub; { echo "suite output"; echo GATE-DONE; } > "$T/log.txt"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=52 STUB_GATE=terminated STUB_PROBE='{"waiting": {"reason": "ContainerCreating"}}' STUB_HANG=1 GATE_FOLLOW_MAX=5
    TOOLS="$T/tools" cmd_run --mode live --out "$T/r10" --targets "$TG" --job-image "$JI" --probe-image "$PI" ) > "$T/r10.out" 2>&1
  o=$?
  [ "$o" = 0 ] && grep -q '(still: probe:ContainerCreating)' "$T/r10.out"
  ok $? "run: a probe that never started does not hold the run once the container gate has ended"
  reset_stub; echo "suite output" > "$T/log.txt"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=53 STUB_HANG=1 GATE_FOLLOW_GRACE_SECONDS=-100000 GATE_FOLLOW_MAX=5
    TOOLS="$T/tools" cmd_run --mode regions --out "$T/r11" --targets "$TG" --job-image "$JI" ) > "$T/r11.out" 2>&1
  o=$?
  [ "$o" = 1 ] && [ "$(calls_of ' logs -f ')" = 1 ] && grep -q 'has not ended .* minutes after it was created' "$T/r11.out" && grep -q "delete job gate-53-1-regions-" "$T/calls"
  ok $? "run: the wait ends at the Job's deadline even when its log can be followed for ever"

  # the mode update (FND-076): the candidate in the Job's inputs, the update script and the pull credential
  # in the Secret of the run, and the Job, both Secrets and the NetworkPolicy deleted after a success and after a failure
  local CID=20261119T125842Z-774da0d CC=774da0d425000000000000000000000000000000
  mkdir -p "$T/mu"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GATE_PULL_USER=bot GATE_PULL_TOKEN=pull-token-jkl ENV_LABEL=hw307 \
      GATE_RUN=60 CANDIDATE_COMMIT="$CC" CANDIDATE_ID="$CID"
    TOOLS="$T/tools" manifests update gate-60-1-update-x "$JI" none "$T/mu" )
  jq -e --arg i "$CID" --arg c "$CC" '.spec.template.spec.containers | length == 1 and .[0].command[-2:] == ["inner", "update"]
      and ([.[0].env[] | select(.name == "CANDIDATE_ID") | .value] == [$i]) and ([.[0].env[] | select(.name == "CANDIDATE_COMMIT") | .value] == [$c])' \
    "$T/mu/job.json" > /dev/null
  ok $? "update: the Job runs the container gate in the mode update, and its inputs carry the candidate's id and commit"
  jq -e '.data["standing-update.sh"] | @base64d | startswith("tool standing-update.sh")' "$T/mu/secret.json" > /dev/null
  ok $? "update: the Secret of the run holds scripts/standing-update.sh"
  reset_stub
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=61 GATE_PULL_USER=bot CANDIDATE_ID="$CID"
    TOOLS="$T/tools" cmd_run --mode update --out "$T/r15" --targets "$TG" --job-image "$JI" ) > /dev/null 2>&1
  o=$?
  local o2 cid
  for cid in rc-latest 20261119T125842Z-774DA0D ""; do
    ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=61 GATE_PULL_USER=bot GATE_PULL_TOKEN=pull-token-jkl CANDIDATE_ID="$cid"
      TOOLS="$T/tools" cmd_run --mode update --out "$T/r15" --targets "$TG" --job-image "$JI" ) > /dev/null 2>&1
    o2=$?; [ "$o2" = 2 ] || o=1
  done
  [ "$o" = 2 ] && [ "$(calls)" = 0 ]
  ok $? "update: without the pull credential, or with a candidate id of another form, the run ends with exit code 2 before anything is created"
  reset_stub; { echo "standing-update: result: updated"; echo "GATE-OUTPUT rc=0"; echo GATE-DONE; } > "$T/log.txt"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=62 GATE_PULL_USER=bot GATE_PULL_TOKEN=pull-token-jkl \
      CANDIDATE_ID="$CID" CANDIDATE_COMMIT="$CC" ENV_LABEL=hw307
    TOOLS="$T/tools" cmd_run --mode update --out "$T/r16" --targets "$TG" --job-image "$JI" ) > /dev/null 2>&1
  o=$?
  [ "$o" = 0 ] && grep -qx 'rc=0' "$T/r16/outputs" && jq -e '(.data["standing-update.sh"] | @base64d | startswith("tool standing-update.sh"))
      and (.data.pull | @base64d | fromjson | .auths["ghcr.io"].auth | @base64d) == "bot:pull-token-jkl"' "$T/created-secret.json" > /dev/null \
    && grep -q 'delete job gate-62-1-update-[0-9a-f]* ' "$T/calls" && grep -q 'delete secret gate-62-1-update-[0-9a-f]* ' "$T/calls" \
    && grep -q 'delete secret gate-62-1-update-[0-9a-f]*-pull ' "$T/calls" && grep -q 'delete networkpolicy gate-62-1-update-[0-9a-f]* ' "$T/calls" \
    && [ ! -e "$T/r16/secret.json" ] && [ ! -e "$T/r16/secret.json.new" ]
  ok $? "update: a run that succeeds sends the script and the pull credential in the Secret of the run, and deletes the Job, both Secrets and its NetworkPolicy"
  reset_stub; echo "standing-update: FAILED" > "$T/log.txt"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=63 GATE_PULL_USER=bot GATE_PULL_TOKEN=pull-token-jkl CANDIDATE_ID="$CID"
    TOOLS="$T/tools" cmd_run --mode update --out "$T/r17" --targets "$TG" --job-image "$JI" ) > /dev/null 2>&1
  o=$?
  [ "$o" = 1 ] && grep -q 'delete job gate-63-1-update-[0-9a-f]* ' "$T/calls" && grep -q 'delete secret gate-63-1-update-[0-9a-f]* ' "$T/calls" \
    && grep -q 'delete secret gate-63-1-update-[0-9a-f]*-pull ' "$T/calls" && grep -q 'delete networkpolicy gate-63-1-update-[0-9a-f]* ' "$T/calls"
  ok $? "update: a run that fails deletes the Job, both Secrets and its NetworkPolicy"

  # not-run: a check that nobody measured is recorded as not run, never as a PASS or a FAIL
  local NR="$T/nr" AG="$TOOLS/scripts/acceptance-gate.py" DIED="the browser container ended with 137"
  mkdir -p "$NR"
  jq -n '{schema: "openova.io/acceptance-sovereign/v2", run_id: "20261102T100000Z-ab12", env: "envone", console: "c", deployment_id: "d", mode: "run",
    run_in: "cloud", capabilities: [], suite_git_sha: ("a" * 40), started_at: "2026-11-02T10:00:00Z", finished_at: "2026-11-02T10:00:01Z",
    result: "PASS", candidate: {id: "", commit: ("a" * 40)}, producer: {kind: "manual"}, provision: {provider: "p",
    created_at: "2026-11-02T09:00:00Z", ready_at: "2026-11-02T09:30:00Z", regions: [], fresh: true}, checks: [], journeys: {}, subject: {}, steps: []}' > "$NR/base.json"
  python3 "$AG" validate-record "$NR/base.json" > "$NR/out" 2>&1; ok $? "CONTROL: not-run: the record of these cases is valid"
  cp "$NR/base.json" "$NR/r.json"
  ( cmd_not_run --record "$NR/r.json" --result "$NR/none.json" --check ACC-G04 --reason "$DIED" ) > "$NR/out" 2>&1
  o=$?
  [ "$o" = 0 ] && jq -e --arg w "not run: $DIED" '.result == "FAIL" and .checks == [{id: "ACC-G04", state_at_run: "required", status: "SKIP", reason: $w}]
    and (.steps | length) == 1 and .steps[0].status == "SKIP" and .steps[0].error == $w' "$NR/r.json" > /dev/null
  ok $? "not-run: a required check that did not run is a SKIP with the reason, and the record is a FAIL"
  python3 "$AG" validate-record "$NR/r.json" > "$NR/out" 2>&1; ok $? "not-run: the record with it is valid"
  jq '.result = "PASS"' "$NR/r.json" > "$NR/hidden.json"
  ! python3 "$AG" validate-record "$NR/hidden.json" > "$NR/out" 2>&1 && grep -q "ACC-G04 has status SKIP" "$NR/out"
  ok $? "not-run: the same record with result PASS is refused: a required check that did not run cannot be hidden"
  cp "$NR/r.json" "$NR/twice.json"
  ( cmd_not_run --record "$NR/twice.json" --result "$NR/none.json" --check ACC-G04 --reason "$DIED" ) > "$NR/out" 2>&1
  [ $? = 3 ] && cmp -s "$NR/r.json" "$NR/twice.json"; ok $? "not-run: a check that is in the record already is left to merge-check"
  cp "$NR/base.json" "$NR/mixed.json"
  jq -n --arg w "$NO_TEST_RAN: 1 of 2" '{id: "ACC-G04", status: "FAIL", steps: [{name: "a", status: "FAIL", error: $w}, {name: "b", status: "FAIL", error: "the page is empty"}]}' > "$NR/mixed-result.json"
  ( cmd_not_run --record "$NR/mixed.json" --result "$NR/mixed-result.json" --check ACC-G04 --reason "$DIED" ) > "$NR/out" 2>&1
  [ $? = 3 ] && cmp -s "$NR/base.json" "$NR/mixed.json"; ok $? "not-run: a real failure beside a test that did not run stays a failure"
  cp "$NR/base.json" "$NR/e.json"
  ( cmd_not_run --record "$NR/e.json" --result "$NR/none.json" --check ACC-G02 --reason "$DIED" ) > "$NR/out" 2>&1
  o=$?
  [ "$o" = 0 ] && jq -e '.result == "PASS" and .checks[0].status == "SKIP"' "$NR/e.json" > /dev/null
  ok $? "not-run: an expected-fail check that did not run is a SKIP and leaves the result as it was"
  local step='{"journey": "ACC-G04", "id": "a", "name": "n", "status": "FAIL", "started_at": "2026-11-02T10:00:00Z", "finished_at": "2026-11-02T10:00:01Z", "duration_ms": 1}'
  jq -n --argjson s "$step" --arg e "$NO_TEST_RAN" '{id: "ACC-G04", status: "FAIL", steps: [$s + {status: "PASS"}, $s + {error: ($e + ": 1 of 2")}]}' > "$NR/empty.json"
  jq -n --argjson s "$step" '{id: "ACC-G04", status: "FAIL", steps: [$s + {error: "the button is missing"}]}' > "$NR/measured.json"
  cp "$NR/base.json" "$NR/n.json"
  ( cmd_not_run --record "$NR/n.json" --result "$NR/empty.json" --check ACC-G04 --reason "$DIED" ) > "$NR/out" 2>&1
  o=$?
  [ "$o" = 0 ] && jq -e --arg w "not run: $NO_TEST_RAN: 1 of 2" '.checks[0].status == "SKIP" and .checks[0].reason == $w' "$NR/n.json" > /dev/null
  ok $? "not-run: a check whose tests did not all run is not run, with the count as the reason"
  grep -qF "'$NO_TEST_RAN'" "$TOOLS/products/catalyst/bootstrap/ui/e2e/gate/reporter.ts"; ok $? "not-run: these are the words of the harness's reporter"
  cp "$NR/base.json" "$NR/m.json"
  ( cmd_not_run --record "$NR/m.json" --result "$NR/measured.json" --check ACC-G04 --reason "$DIED" ) > "$NR/out" 2>&1
  [ $? = 3 ] && cmp -s "$NR/base.json" "$NR/m.json"; ok $? "not-run: a measured failure stays with merge-check, also when the harness was cut later"
  echo '{"id": ' > "$NR/broken.json"
  ( cmd_not_run --record "$NR/m.json" --result "$NR/broken.json" --check ACC-G04 --reason "$DIED" ) > "$NR/out" 2>&1
  [ $? = 3 ]; ok $? "not-run: a broken result file stays with merge-check, which fails the check"
  ( cmd_not_run --record "$NR/m.json" --result "$NR/none.json" --check ACC-G04 --reason " " ) > "$NR/out" 2>&1
  [ $? = 2 ] && cmp -s "$NR/base.json" "$NR/m.json"; ok $? "not-run: without a reason nothing is recorded"

  # the recipes
  recipe_job "$JI" | grep -qx "FROM $JI"; ok $? "recipe: the Job image starts from the suite image by digest"
  recipe_probe | grep -Eq '^FROM mcr\.microsoft\.com/playwright:v1\.46\.0-jammy@sha256:[0-9a-f]{64}$' && recipe_probe | grep -q "playwright@1.46.0"
  ok $? "recipe: the probe image starts from the Playwright image by digest, with the same release of the package"
  [ "$(recipe_hash job)" != "$(recipe_hash probe)" ] && [[ "$(recipe_hash job)" =~ ^[0-9a-f]{12}$ ]]; ok $? "recipe: each recipe has its own hash for its tag"
  recipe_browser "$JI" > "$T/browser.Containerfile"
  grep -qx "FROM $JI AS job" "$T/browser.Containerfile" && grep -Eq "^FROM mcr\.microsoft\.com/playwright:v${BROWSER_VERSION//./\\.}-jammy@sha256:[0-9a-f]{64}$" "$T/browser.Containerfile" \
    && [ "$(recipe_hash browser)" != "$(recipe_hash job)" ]
  ok $? "recipe: the browser image takes the commit's files from the Job image and Playwright by digest"
  [ "$(jq -r '[.packages | to_entries[] | select(.key | endswith("@playwright/test")) | .value.version] | join(" ")' "$TOOLS/products/catalyst/bootstrap/ui/package-lock.json")" = "$BROWSER_VERSION" ]
  ok $? "recipe: the browser image has the Playwright release that the harness's lock file pins"

  # history_of: what R20 of the harness reads, from the git folder of the image
  local H="$T/history" G i
  G="git -c user.name=t -c user.email=t@t -c commit.gpgsign=false -C $H/src"
  mkdir -p "$H/src/charts/a" "$H/image/.git/refs"
  git init -q -b main "$H/src"
  for i in $(seq 8); do
    echo "unrelated $i" > "$H/src/file-$i"; $G add . && $G commit -q -m "feat: change $i"
    printf 'name: a\nversion: %s\n' "$i" > "$H/src/charts/a/Chart.yaml"; $G add . && $G commit -q -m "deploy(a): version $i"
  done
  $G checkout -q -b side HEAD~3 && echo side > "$H/src/side" && $G add . && $G commit -q -m "fix: side"
  $G checkout -q main && $G merge -q --no-ff -m "deploy: merge the side" side
  reads() { # $1 repository: the three commands of the check, in one text
    git -C "$1" log --format='%H %s' -n "$HISTORY_COMMITS" HEAD || return 1
    local c; for c in $(git -C "$1" log --format='%H %s' -n "$HISTORY_COMMITS" HEAD | awk -v most="$HISTORY_DEPLOYS" '/ deploy(\(|:)/ && n++ < most {print $1}'); do
      git -C "$1" show --format= --numstat "$c" && git -C "$1" show --format= --unified=0 "$c" || return 1
    done
  }
  ( HISTORY_COMMITS=9 HISTORY_DEPLOYS=4
    c="$($G rev-parse HEAD)"
    history_of "$H/src" "$c" "$H/image/.git" && printf '%s\n' "$c" > "$H/image/.git/HEAD" \
      && git -C "$H/src" log --format='%H %P' -n 9 HEAD | awk '{own[$1] = 1; for (i = 2; i <= NF; i++) up[$i] = 1} END {for (p in up) if (!(p in own)) print p}' > "$H/edge" \
      && reads "$H/src" > "$H/want" && reads "$H/image" > "$H/got" ) 2> "$H/err"
  [ $? = 0 ] && [ "$(grep -c ' deploy' "$H/want")" -ge 4 ] && grep -q '^+version: 8' "$H/want" && cmp -s "$H/want" "$H/got" \
    && ! git -C "$H/image" cat-file -e "$($G rev-parse HEAD:file-1)" 2> /dev/null
  ok $? "history: the images hold the history that FND-G21 reads, and no file that it does not read"
  [ "$(git -C "$H/image" rev-parse --is-shallow-repository)" = true ] && [ "$(sort "$H/image/.git/shallow")" = "$(sort -u "$H/edge")" ] && [ -s "$H/edge" ]
  ok $? "history: the images name the edge of their history, so git walks to it without an error"
  git clone -q --depth 2 "file://$H/src" "$H/shallow" && ! history_of "$H/shallow" HEAD "$H/none" 2> "$H/err" && grep -q 'holds no whole history' "$H/err" && [ ! -e "$H/none" ]
  ok $? "history: a checkout without its history is refused, never carried as if it were whole"

  # prune-images: only the gate's own old tags
  cat > "$T/bin/gh" <<'STUB'
#!/usr/bin/env bash
echo "$*" >> "$STUB_DIR/gh.calls"
case "$*" in *DELETE*/6) exit 1 ;; *DELETE*) exit 0 ;; *) [ -z "${STUB_GH_DOWN:-}" ] && cat "$STUB_DIR/versions" ;; esac
STUB
  chmod +x "$T/bin/gh"
  local own other
  own="$(printf 'a%.0s' {1..40})" other="$(printf 'b%.0s' {1..40})"
  jq -n --arg own "$own" --arg other "$other" --arg probe "gate-probe-$(recipe_hash probe)" '
    def v($id; $days; $tags): {id: $id, created_at: (now - $days * 86400 | floor | todateiso8601), metadata: {container: {tags: $tags}}};
    [v(1; 40; ["gate-suite-" + $other]), v(2; 50; ["gate-job-" + $other + "-0123456789ab"]), v(3; 20; ["gate-browser-" + $other + "-0123456789ab"]),
     v(4; 90; ["gate-job-" + $own + "-0123456789ab"]), v(5; 90; [$probe])],
    [v(6; 60; ["gate-probe-0123456789ab"]), v(7; 90; []), v(8; 90; ["bbbbbbb"]), v(9; 90; ["gate-suite-" + $other, "latest"]), v(10; 90; ["gate-notes"])]' > "$T/versions"
  : > "$T/gh.calls"
  o="$(bash "$SELF" prune-images "$own")"
  [ $? = 0 ] && [ "$(sed -n 's/^api -X DELETE orgs.*versions.//p' "$T/gh.calls" | paste -sd' ' -)" = "6 2 1" ] \
    && grep -q 'packages/container/openova%2Fconformance/versions?per_page=100' "$T/gh.calls" && grep -q '^::warning::.* 1 old images' <<< "$o" && grep -q 'deleted 2 old' <<< "$o"
  ok $? "prune-images: deletes the gate's tags older than 30 days, never another image, the present probe image or this commit's"
  : > "$T/gh.calls"
  o="$(STUB_GH_DOWN=1 bash "$SELF" prune-images "$own")"
  [ $? = 0 ] && grep -q '^::warning::' <<< "$o" && ! grep -q DELETE "$T/gh.calls"; ok $? "prune-images: a registry that does not answer is a warning and deletes nothing"

  # image: what is reused and what is built again. A stand-in docker knows each tag's time of building (file built: "<part of
  # the tag> <time or none>") and keeps the arguments of every build; the candidate is a commit without a browser harness, then with one.
  local I="$T/images" ic
  mkdir -p "$I/bin" "$I/cand/scripts" "$I/cand/$JUDGE_MODULE" "$I/cand/$HARNESS_DIR/e2e/gate"
  cat > "$I/bin/docker" <<'STUB'
#!/usr/bin/env bash
case "$*" in
  login*) cat > /dev/null ;;
  "buildx inspect"*) ;;
  "buildx imagetools inspect"*)
    t="$(awk -v tag="$4" 'index(tag, $1) {print $2; exit}' "$STUB_IMAGES/built")"
    [ -n "$t" ] || exit 1
    case "$*" in
      *.Manifest*) echo '{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:found"}' ;;
      *.Image*) jq -n --arg t "$t" '{config: {Labels: (if $t == "none" then null else {"org.opencontainers.image.created": $t} end)}}' ;;
    esac ;;
  "buildx build"*)
    echo "$*" >> "$STUB_IMAGES/builds"
    while [ $# -gt 1 ]; do [ "$1" != --metadata-file ] || echo '{"containerimage.digest": "sha256:made"}' > "$2"; shift; done ;;
  *) exit 9 ;;
esac
STUB
  printf '%s\n' '#!/usr/bin/env bash' 'touch "${@: -2:1}"' > "$I/bin/go"
  chmod +x "$I/bin/docker" "$I/bin/go"
  touch "$I/cand/scripts/check-live-nodeports.sh" "$I/cand/$HARNESS_DIR/e2e/gate/checks.ts"; echo 'print("{}")' > "$I/cand/scripts/acceptance-gate.py"; echo x > "$I/cand/$JUDGE_MODULE/go.mod"
  git init -q -b main "$I/cand"; git -C "$I/cand" add . && git -C "$I/cand" -c user.name=t -c user.email=t@t -c commit.gpgsign=false commit -q -m "feat: one"
  ic="$(git -C "$I/cand" rev-parse HEAD)"
  imaged() { # imaged AGE...: the ages in days (or none, or absent) of the images probe, job and browser; prints which were built
    local k v; : > "$I/built"; : > "$I/builds"
    for k in probe job browser; do
      case "$1" in absent) ;; none) echo "gate-$k- none" ;; *) echo "gate-$k- $(date -u -d "$1 days ago" +%Y-%m-%dT%H:%M:%SZ)" ;; esac >> "$I/built"; shift
    done
    ( export PATH="$I/bin:$PATH" STUB_IMAGES="$I" GH_TOKEN=x GITHUB_ACTOR=x; cmd_image --candidate "$I/cand" --commit "$ic" --output "$I/out" ) > "$I/log" 2>&1 || { echo failed; return; }
    v="$(grep -o ' -t [^ ]*:gate-[a-z]*' "$I/builds" | sed 's/.*gate-//' | paste -sd' ' -)"; echo "$v"
  }
  [ "$(imaged 1 1 1)" = '' ] && [ "$(grep -c 'sha256:found' "$I/out")" = 3 ]; ok $? "image: images that were built a day ago are reused"
  o="$(imaged $((IMAGE_REUSE_DAYS + 1)) $((IMAGE_REUSE_DAYS + 1)) $((IMAGE_REUSE_DAYS + 1)))"
  [ "$o" = 'probe suite job browser' ] && [ "$(grep -c 'sha256:made' "$I/out")" = 4 ] && ! grep -q 'sha256:found' "$I/out" \
    && [ "$(grep -cE 'label org.opencontainers.image.created=20[0-9]{2}-[0-9]{2}-[0-9]{2}T[0-9:]{8}Z ' "$I/builds")" = 4 ]
  ok $? "image: every image that another run may soon delete is built again, with the time in it ($o)"
  [ "$(imaged none none none)" = 'probe suite job browser' ] && [ "$(imaged absent 1 1)" = probe ] && [ "$(imaged 1 1 absent)" = browser ]
  ok $? "image: an image that does not say when it was built is as an old one, and only what is missing is built"
  # A run ends within days (its longest job is bounded at a day): that is how far the two ages must be apart.
  [ $((IMAGE_PRUNE_DAYS - IMAGE_REUSE_DAYS)) -ge 7 ]; ok $? "image, prune-images: an image that a run may take is at least a week away from being deleted"

  # the workflow
  local WF="$TOOLS/.github/workflows/foundation-gate.yaml"
  [ "$(grep -c 'gate-parent-job.sh"\? stale-users ' "$WF")" = 2 ] && [ "$(grep -c -- '--fields id,username,createdTimestamp' "$WF")" = 2 ]
  ok $? "workflow: the steps on the hosted machine choose the users to delete by the same rule"
  grep -q 'gate-parent-job.sh prune-images "$COMMIT"' "$WF"; ok $? "workflow: old images are removed"
  # The step runs in the tree of the commit under test, whose own copy of this script may be older and without the filter.
  grep -q -- '--record 2>&1 | bash "$GITHUB_WORKSPACE/scripts/gate-parent-job.sh" redact stream | tee' "$WF" && ! grep -q 'bash scripts/gate-parent-job.sh redact' "$WF"
  ok $? "workflow: all that the suite prints on the hosted machine is filtered, by the workflow's own copy of this script"
  local wf_i n_i=0 rc_i=0
  for wf_i in "$TOOLS"/.github/workflows/*.yaml; do
    grep -q 'gate-parent-job.sh"\? image ' "$wf_i" || continue
    n_i=$((n_i + 1))
    [ "$(grep -c '^          path: candidate$' "$wf_i")" -gt 0 ] \
      && [ "$(grep -c '^          path: candidate$' "$wf_i")" = "$(grep -A1 '^          path: candidate$' "$wf_i" | grep -c '^          fetch-depth: 0\( \|$\)')" ] \
      || { echo "a checkout of the candidate without its history: $(basename "$wf_i")"; rc_i=1; }
  done
  [ "$rc_i" = 0 ] && [ "$n_i" = 2 ]
  ok $? "workflow: every workflow that builds the images checks the candidate out with its history"

  # mode browser: the Job
  local BI="ghcr.io/openova-io/openova/x@sha256:$(printf 'b%.0s' {1..64})" CHECKS="ACC-G04 INF-G12"
  mkdir -p "$T/mb"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GATE_PULL_USER=bot GATE_PULL_TOKEN=pull-token-jkl ENV_LABEL=envone \
      GATE_RUN=70 GATE_BROWSER_CHECKS="$CHECKS"
    TOOLS="$T/tools" manifests browser gate-70-1-browser-x "$JI" "$BI" "$T/mb" )
  jq -e --arg j "$JI" --arg b "$BI" --arg c "$CHECKS" '.spec.activeDeadlineSeconds == 11700 and .spec.template.spec.terminationGracePeriodSeconds == 600 and (.spec.template.spec.containers | length == 2
      and .[0].name == "gate" and .[0].image == $j and .[0].command[-2:] == ["inner", "browser"]
      and .[1].name == "browser" and .[1].image == $b and .[1].command[-1:] == ["browser"] and .[1].resources.limits.memory == "3Gi"
      and all(.[]; [.env[] | select(.name == "GATE_BROWSER_CHECKS") | .value] == [$c]))' "$T/mb/job.json" > /dev/null
  ok $? "browser: the Job runs the container gate in the mode browser and beside it the container browser, both with the checks"
  jq -e 'all(.spec.template.spec.containers[]; .securityContext.allowPrivilegeEscalation == false and .securityContext.capabilities.drop == ["ALL"])' "$T/mb/job.json" > /dev/null \
    && ! grep -q 'pull-token-jkl' "$T/mb/job.json"
  ok $? "browser: both containers run without a capability, and the Job object holds no credential"
  jq -e '[.spec.template.spec.containers[1].env[].name] - ["ENV_LABEL", "GATE_BROWSER_CHECKS", "GITHUB_ACTIONS", "GITHUB_RUN_ID", "HOME", "TMPDIR"] == []' "$T/mb/job.json" > /dev/null \
    && [ "$(jq -r '.data | keys | join(" ")' "$T/mb/secret.json")" = "gate-parent-job.sh ka kb" ]
  ok $? "browser: the container browser gets what its harness reads and nothing else: no tool, no owner session, no other input of the run"

  # the list of the cloud keys (SOV-G20, SOV-G21): handed to the suite's container and to no other
  local run bad ck="$T/ck" CK='{"deploymentId":"0123456789abcdef","firstKeyId":"AKIAFIRSTKEY0001","readings":[{"at":"2025-11-20T01:00:00Z","signedWith":"AKIAFIRSTKEY0001","keys":[{"keyId":"AKIAFIRSTKEY0001","active":true}]}]}'
  mkdir -p "$ck/store" "$ck/m" "$ck/none"; echo flight-1 > "$ck/store/.run"
  listed() { # listed BASE64 RUN: the command, as the two jobs call it; its output, messages and summary
    rm -f "$ck/summary"
    ( export GATE_CLOUD_KEY_LIST_BASE64="$1" GITHUB_STEP_SUMMARY="$ck/summary"; cmd_cloud_key_list --out "$ck/list.json" --store "$ck/store" --run "$2" --standing "$ck/standing.json" ) > "$ck/out" 2> "$ck/err"
  }
  u=''
  listed "$(base64 -w0 <<< "$CK")" '' && [ "$(cat "$ck/out")" = "file=$ck/list.json" ] && [ "$(cat "$ck/list.json")" = "$CK" ] && [ "$(stat -c %a "$ck/list.json")" = 600 ] || u="$u standing"
  printf '%s' "${CK/FIRSTKEY0001\",\"readings/FLIGHTKEY001\",\"readings}" > "$ck/store/cloud_key_list"
  listed "$(base64 -w0 <<< "$CK")" flight-1 && [ "$(jq -r .firstKeyId "$ck/list.json")" = AKIAFLIGHTKEY001 ] || u="$u flight"
  listed '' flight-2 && u="$u another-flight"
  [ ! -e "$ck/list.json" ] || u="$u the-list-of-before-stays"
  rm "$ck/store/cloud_key_list"
  # The secret is the list of the installation that stands: a flight installs another one and must not be judged by it.
  listed "$(base64 -w0 <<< "$CK")" flight-1 && [ "$(cat "$ck/out")" = 'file=' ] && [ ! -e "$ck/list.json" ] || u="$u flight-without-the-fact"
  # The file of the standing installation goes before the secret, and a flight without a list takes neither and says so.
  printf '%s' "${CK//FIRSTKEY0001/STANDING0001}" > "$ck/standing.json"
  listed "$(base64 -w0 <<< "$CK")" '' && [ "$(jq -r .firstKeyId "$ck/list.json")" = AKIASTANDING0001 ] || u="$u standing-file"
  listed "$(base64 -w0 <<< "$CK")" flight-1 && [ "$(cat "$ck/out")" = 'file=' ] && [ ! -e "$ck/list.json" ] \
    && grep -q 'This flight has no list of the cloud keys of its own, and the one of the standing installation is never used' "$ck/err" || u="$u flight-and-standing-file"
  printf '{}' > "$ck/standing.json"; listed "$(base64 -w0 <<< "$CK")" '' && u="$u broken-file-for-the-secret"
  rm "$ck/standing.json"
  [ -z "$u" ]; ok $? "cloud keys: a flight takes the list from its store alone and says so when it has none, a run without a flight from the file of the standing installation or the secret, and a list of another flight is refused$u"
  u=''
  for run in '' flight-1; do
    listed '' "$run" && [ "$(cat "$ck/out")" = 'file=' ] && [ ! -e "$ck/list.json" ] && grep -q 'SOV-G20 and SOV-G21 .* not counted as passed' "$ck/err" \
      && grep -q 'SOV-G20 and SOV-G21' "$ck/summary" || u="$u [$run]"
  done
  [ -z "$u" ]; ok $? "cloud keys: a run without a list goes on, names both checks and hands no file over$u"
  u=''
  local half; half="$(printf 'aB3x%.0s' {1..10})" # the form of a secret half: 40 characters, mixed letters
  for bad in "$(jq -c --arg s "$half" '.firstKeyId = $s' <<< "$CK")" "$(jq -c --arg s "$half" '.readings[0].keys[0].keyId = $s' <<< "$CK")" \
    "$(jq -c --arg s "$half" '.readings[0].signedWith = $s' <<< "$CK")" "$(jq -c --arg s "$half" '.readings[0].at = $s' <<< "$CK")" \
    "$(jq -c --arg s "$half" '.readings[0].keys[0].secret_key = $s' <<< "$CK")" "$(jq -c --arg s "$half" '.readings[0].note = $s' <<< "$CK")" \
    "$(jq -c --arg s "$half" '.credentials = $s' <<< "$CK")" "$(jq -c --arg s "$half" '.deploymentId = $s' <<< "$CK")" "$(jq -c 'del(.deploymentId)' <<< "$CK")" \
    "$(jq -c '.deploymentId += "\n"' <<< "$CK")" "$(jq -c '.firstKeyId += "\n"' <<< "$CK")" "$(jq -c 'del(.readings[0].keys[0].active)' <<< "$CK")" \
    "$(jq -c '.readings = []' <<< "$CK")" "$CK $CK" "\"$half\"" "$half" '{}' ' '; do
    listed "$(base64 -w0 <<< "$bad")" '' && u="$u [$bad]"
    [ ! -s "$ck/out" ] && [ ! -e "$ck/list.json" ] && [ ! -e "$ck/list.json.raw" ] && grep -q 'list of the cloud keys is refused' "$ck/err" \
      && ! grep -q -e "$half" -e AKIA "$ck/err" || u="$u kept-or-printed [$bad]"
  done
  listed 'no base64 !' '' && u="$u no-base64"
  [ -z "$u" ]; ok $? "cloud keys: a list with anything but ids, times and states is refused, and nothing of it is kept or printed$u"
  # 3,000 readings: more than one argument or one variable may be (128 KiB), and more than the limit of 256 KiB that stood here.
  jq -c '.readings[0] as $r | .readings = [range(3000) as $i | $r | .at = (1763600400 + $i * 600 | todate)]' <<< "$CK" > "$ck/long.json"
  u=''
  [ "$(stat -c %s "$ck/long.json")" -gt 262144 ] || u="$u not-long"
  cp "$ck/long.json" "$ck/standing.json"; listed '' '' && cmp -s "$ck/list.json" "$ck/long.json" || u="$u standing"
  mv "$ck/standing.json" "$ck/store/cloud_key_list"; listed '' flight-1 && cmp -s "$ck/list.json" "$ck/long.json" || u="$u flight"
  rm "$ck/store/cloud_key_list"
  [ -z "$u" ]; ok $? "cloud keys: a list longer than one argument may be comes through whole, from a flight and from the standing installation$u"
  printf '%s' "$CK" > "$ck/list.json"
  mans() { # mans OUT MODE IMAGE [LIST]
    ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" ENV_LABEL=envone GATE_RUN=70 GATE_BROWSER_CHECKS=ACC-G04
      [ $# -lt 4 ] || export ACCEPT_CLOUD_KEY_LIST="$4"
      mkdir -p "$1"; TOOLS="$T/tools" manifests "$2" gate-70-1-x "$JI" "$3" "$1" )
  }
  # The Secret is mounted by the init container alone; its own command, run on folders of the test, says what goes where.
  handed() { # handed DIR: unpacks DIR/secret.json as the kubelet does and runs the init container's command of DIR/job.json on it
    local k w
    mkdir -p "$1/from/..one" "$1/run" "$1/keylist"; ln -sfn ..one "$1/from/..data"
    for k in $(jq -r '.data | keys[]' "$1/secret.json"); do jq -r --arg k "$k" '.data[$k]' "$1/secret.json" | base64 -d > "$1/from/..one/$k"; done
    mapfile -d '' -t w < <(jq -j --arg d "$1" '.spec.template.spec.initContainers[0].command | map({"/run/gate-inputs": "\($d)/from", "/run/gate-secret": "\($d)/run", "/run/gate-cloud-keys": "\($d)/keylist"}[.] // .) | .[] + "\u0000"' "$1/job.json")
    timeout -k 5 30 "${w[@]}"
  }
  local mounts='.spec.template.spec | . as $p | {secrets: [.volumes[] | select(.secret) | .name], inputs: [(.initContainers + .containers)[] | select(any(.volumeMounts[]; .name == "inputs")) | .name],
    keys: [(.initContainers + .containers)[] | select(any(.volumeMounts[]; .name == "cloud-keys")) | .name], memory: [.volumes[] | select(.name == "run" or .name == "cloud-keys") | .emptyDir.medium]}'
  u=''
  mans "$ck/m" live "$PI" "$ck/list.json" && jq -e "$mounts"' == {secrets: ["inputs"], inputs: ["inputs"], keys: ["inputs", "gate"], memory: ["Memory", "Memory"]}' "$ck/m/job.json" > /dev/null || u="$u mounts"
  jq -e '.spec.template.spec.containers[] | select(.name == "gate").volumeMounts[] | select(.name == "cloud-keys") == {name: "cloud-keys", mountPath: "/run/gate-cloud-keys", readOnly: true}' "$ck/m/job.json" > /dev/null || u="$u read-only"
  ! grep -q -e AKIA -e ACCEPT_CLOUD_KEY_LIST "$ck/m/job.json" || u="$u job-object"
  handed "$ck/m" && [ "$(ls -A "$ck/m/keylist")" = cloud-keys.json ] && [ "$(cat "$ck/m/keylist/cloud-keys.json")" = "$CK" ] && [ "$(stat -c %A "$ck/m/keylist/cloud-keys.json" | cut -c 5-)" = '------' ] || u="$u list"
  [ "$(ls -A "$ck/m/run" | LC_ALL=C sort | paste -sd' ' -)" = "$(jq -r '[.data | keys[] | select(. != "cloud-keys.json.gz")] | join(" ")' "$ck/m/secret.json")" ] && [ -s "$ck/m/run/ka" ] && [ -s "$ck/m/run/gate-parent-job.sh" ] || u="$u shared"
  [ -z "$u" ]; ok $? "cloud keys: in the Job the container gate can read the list and the container probe cannot; it lies in the memory of the Pod, and the Job object holds neither the list nor its name$u"
  u=''
  mans "$ck/long" live "$PI" "$ck/long.json" && handed "$ck/long" && cmp -s "$ck/long/keylist/cloud-keys.json" "$ck/long.json" || u="$u job"
  [ "$(ls -A "$ck/long" | grep -c -e '^secret\.json\.')" = 0 ] || u="$u left-over"
  jq -e '[.data[] | length * 3 / 4] | add < 1048576' "$ck/long/secret.json" > /dev/null || u="$u secret-size"
  ( SECRET_BYTES=1000; ! mans "$ck/much" live "$PI" "$ck/long.json" 2> "$ck/much.err" ) && grep -q 'too long for the Secret of the run' "$ck/much.err" || u="$u too-long"
  [ -z "$u" ]; ok $? "cloud keys: a list longer than one argument may be reaches the container gate whole, and one that the Secret cannot hold stops the run with a sentence$u"
  mans "$ck/none" live "$PI" '' && ! grep -q -e '"cloud-keys' -e ACCEPT_CLOUD_KEY_LIST "$ck/none/job.json" && jq -e '.data | has("cloud-keys.json.gz") | not' "$ck/none/secret.json" > /dev/null \
    && handed "$ck/none" && [ -z "$(ls -A "$ck/none/keylist")" ] && [ -s "$ck/none/run/ka" ] \
    && mans "$ck/b" browser "$BI" "$ck/list.json" && ! grep -q -e '"cloud-keys' -e ACCEPT_CLOUD_KEY_LIST -e "$(base64 -w0 < "$ck/list.json")" "$ck/b/job.json" "$ck/b/secret.json" \
    && ! mans "$ck/gone" live "$PI" "$ck/not-there" 2> /dev/null
  ok $? "cloud keys: a live Job without a list is as before, a browser Job never gets one, and a list that is not there stops the run"
  # The suite in the container gate: its inputs with the list, and the ones of today without it. This installation names
  # no cloud, so no reading is taken.
  local KEY_RETRY_SECONDS=0
  echo 'true||gitea-token-mint|||||' > "$T/chain.seq"
  u=''
  CLOUD_KEYS_MOUNT="$ck/none"; state nokeys '' 30; ran nokeys yes complete true PASS complete || u="$u without"
  CLOUD_KEYS_MOUNT="$ck/mount"; mkdir -p "$ck/mount"; cp "$ck/list.json" "$ck/mount/cloud-keys.json"; state keys '' 30
  ( inputs="ACCEPT_CAPABILITIES ACCEPT_CLOUD_KEY_LIST ${inputs#ACCEPT_CAPABILITIES }"; ran keys yes complete true PASS complete ) || u="$u with"
  ! grep -q AKIA "$T/st-keys.out" || u="$u printed"
  CLOUD_KEYS_MOUNT=/run/gate-cloud-keys
  [ -z "$u" ]; ok $? "cloud keys: the suite's inputs name the list when the run holds one, nothing of it is printed, and without one the inputs are those of today$u"
  # The two workflows: both parts and both kinds of installation.
  u=''
  local gw="$TOOLS/.github/workflows/foundation-gate.yaml" sw="$TOOLS/.github/workflows/foundation-gate-standing.yaml" step
  for j in live part_two; do
    awk -v j="  $j:" '$0 == j {f = 1; next} f && /^  [a-z_]+:$/ {exit} f' "$gw" > "$ck/job"
    step="$(awk '/^      - name: The list of the cloud keys/ {f = 1; print; next} f && /^      - / {exit} f' "$ck/job")"
    grep -q -F 'GATE_CLOUD_KEY_LIST_BASE64: ${{ secrets.ACCEPTANCE_CLOUD_KEY_LIST }}' <<< "$step" && grep -q -F 'gate-parent-job.sh cloud-key-list --out ' <<< "$step" \
      && grep -q -F -- '--store "$STORE" --run "$FLIGHT_RUN"' <<< "$step" || u="$u $j-step"
    [ "$(grep -c -F 'ACCEPTANCE_CLOUD_KEY_LIST' "$ck/job")" = 1 ] && [ "$(grep -c -F 'ACCEPT_CLOUD_KEY_LIST: ${{ steps.cloud_keys.outputs.file }}' "$ck/job")" = 1 ] || u="$u $j-suite"
    # Before anything that says "it began to judge": a list that is refused then costs no installation.
    [ "$(grep -n -m 1 'gate-parent-job.sh cloud-key-list' "$ck/job" | cut -d: -f1)" -lt "$(grep -n -m 1 -e 'name part_one_began' -e 'gate-parent-job.sh unseal' "$ck/job" | cut -d: -f1)" ] || u="$u $j-late"
  done
  grep -q '^      ACCEPTANCE_CLOUD_KEY_LIST:' "$gw" || u="$u not-declared"
  # A standing installation: its two runs say that they judge it, and only such a run names the file. Part two is a flight's.
  [ "$(grep -c '^    uses: ./.github/workflows/foundation-gate.yaml$' "$sw")" = 2 ] && [ "$(grep -c '^      standing_run: true ' "$sw")" = 2 ] \
    && [ "$(grep -c -F "[ \"\$STANDING_RUN\" != true ] || standing=\"/dev/shm/ownci-train/standing/cloud-keys-\$GATE_ENV.json\"" "$gw")" = 2 ] \
    && [ "$(grep -c -F -- '--run "$FLIGHT_RUN" --standing "$standing"' "$gw")" = 2 ] && ! grep -q STANDING_RUN "$ck/job" || u="$u standing"
  mkdir -p "$T/part/two/key"; touch "$T/part/two/key/cloud-keys.json" "$T/part/two/key/left"
  ( export PART_KEYS="$T/part/two/key" KA=a KB=b MAILBOX=c PARTIAL=/dev/null; bash --noprofile --norc -eo pipefail -c "$logins" ) > /dev/null 2>&1
  [ -e "$T/part/two/key/cloud-keys.json" ] && [ ! -e "$T/part/two/key/left" ] || u="$u shredded"
  [ -z "$u" ]; ok $? "cloud keys: part one, a whole run and part two get the list before they begin to judge, and a standing installation hands its own over$u"

  # The readings of the cloud keys (FND-719), with a stand-in for the cloud: its file live holds the user's keys and the
  # secret half that belongs to each, and it answers a call only for a pair that fits. It writes down who asked. The
  # file mode makes it fail as the engine's program can: an exit code, with the credential in its error and its output.
  local kd="$T/ckeys" kf kk kl HALF_1 HALF_2 PC="" PN="" F1 F2
  HALF_1="$(printf 'aB3x%.0s' {1..10})" HALF_2="$(printf 'Zq7/%.0s' {1..10})"
  # PC: a cloud whose pack reads its own keys, in the fields F1 and F2; PN: one whose pack cannot.
  for kf in "$TOOLS"/infra/providers/*/profile.yaml; do
    kk="$(basename "$(dirname "$kf")")"
    case "$(CANDIDATE_ROOT="$TOOLS" own_key_of "$kk" api)" in caller) PC="$kk" ;; none) PN="$kk" ;; esac
  done
  F1="$(CANDIDATE_ROOT="$TOOLS" own_key_of "$PC" keyIdField)" F2="$(CANDIDATE_ROOT="$TOOLS" own_key_of "$PC" keySecretField)"
  for kk in "$PC" "$PN"; do mkdir -p "$kd" "$T/kcand/infra/providers/$kk"; cp "$TOOLS/infra/providers/$kk/profile.yaml" "$T/kcand/infra/providers/$kk/"; done
  jq -nc --arg p "$PC" --arg i "$F1" --arg s "$F2" '{pack: $p, id: $i, half: $s}' > "$kd/pack"
  cat > "$kd/cloud" <<'STUB'
#!/usr/bin/env bash
k="$STUB_DIR/ckeys"; in="$(cat)"
id="$(jq -r --slurpfile p "$k/pack" '.credentials[$p[0].id]' <<< "$in")"; half="$(jq -r --slurpfile p "$k/pack" '.credentials[$p[0].half]' <<< "$in")"
echo "$id" >> "$k/asked"
jq -e --arg p "$1" --slurpfile w "$k/pack" '(.credentials | keys) == ([$w[0].id, $w[0].half] | sort) and $p == $w[0].pack' <<< "$in" > /dev/null || { echo more fields than the pack takes >> "$k/asked"; exit 2; }
if [ -s "$k/mode" ]; then echo "provider-identity: $in"; echo "provider-identity: refused $in" >&2; exit "$(cat "$k/mode")"; fi
jq -e --arg i "$id" --arg s "$half" '.halves[$i] == $s' "$k/live" > /dev/null || { echo "refused: $in" >&2; exit 8; }
jq -c --arg s "$half" '{user: "u", keys: [.keys[] | . + {createdAt: "2025-11-20T00:00:00Z", lastUsedAt: "2025-11-20T00:00:00Z", note: $s}]}' "$k/live"
STUB
  # The stand-in for creation-key-inspect, in the Pod of the engine: it gets the id of the deployment and nothing else, finds
  # the key in kept (the engine's secret store), compares it with its print, and asks the cloud with it. Its exit codes are the real ones.
  cat > "$kd/finder" <<'STUB'
#!/usr/bin/env bash
k="$STUB_DIR/ckeys"; in="$(cat)"; echo "$in" >> "$k/got"
[ ! -e "$k/old-engine" ] || exit 127
[ "$in" = '{"deploymentId":"0123456789abcdef"}' ] || { echo "not the id alone: $in" >> "$k/asked"; exit 1; }
[ -s "$k/print" ] || exit 22
[ ! -e "$k/sealed" ] || exit 23
[ -s "$k/kept" ] || exit 20
[ "$(sha256sum < "$k/kept")" = "$(cat "$k/print")" ] || { echo "another key: $(cat "$k/kept")" >&2; exit 21; }
out="$("$k/cloud" "$1" < "$k/kept")"; rc=$?
[ "$rc" = 0 ] || { echo "$out"; [ "$rc" -ge 4 ] && [ "$rc" -le 10 ] || rc=1; exit "$rc"; }
jq -c --slurpfile p "$k/pack" --slurpfile c "$k/kept" '{signedWith: $c[0].credentials[$p[0].id], keys: [.keys[] | {keyId, active}]}' <<< "$out"
STUB
  chmod +x "$kd/cloud" "$kd/finder"
  local K1=AKIAFIRSTKEY0001 K2=AKIASECONDKEY002 KID=0123456789abcdef
  keys_reset() { # an installation on the cloud PC with its first key, which something else uses too, before its cutover
    rm -rf "$kd/got" "$kd/old-engine" "$kd/sealed" "$kd/asked" "$kd/mode" "$kd/store" "$kd/run" "$kd/standing.json" "$kd/ran"; : > "$kd/asked"; : > "$kd/said"; : > "$kd/all"
    mkdir -p "$kd/store" "$kd/run"; echo flight-1 > "$kd/store/.run"; echo 1763600400 > "$kd/now"; reset_stub
    jq -nc --arg a "$K1" --arg s "$HALF_1" '{halves: {($a): $s}, keys: [{keyId: $a, active: true}]}' > "$kd/live"
    jq -nc --arg a "$K1" --arg s "$HALF_1" --arg i "$F1" --arg j "$F2" '{credentials: {($i): $a, ($j): $s}}' > "$kd/kept"; sha256sum < "$kd/kept" > "$kd/print"
    echo '{"region": "x", "org_name": "y"}' > "$kd/tfvars" # as the engine writes it: no key of the cloud is in it (ADR-0080)
    echo '{"request": {"regions": [{"provider": "'"$PC"'"}]}}' > "$kd/record"
    echo '{"data": {"PROVIDER": "'"$PC"'"}}' > "$kd/variables"
    jq -nc --arg a "$K1" --arg s "$HALF_1" '{data: {"access-key": ($a | @base64), "secret-key": ($s | @base64), more: ($s | @base64)}}' > "$kd/secret"
    status_is '{}'
  }
  status_is() { jq -nc --argjson more "$1" --arg i "$F1" --arg j "$F2" '{data: ({"pivot.bootstrapSecretKeys": ({($i): "access-key", ($j): "secret-key"} | tojson), "cloudKey.shared": "true"} + $more)}' > "$kd/status"; }
  second_key() { # the installation runs on a second key; the first one is still there
    jq -nc --arg a "$K1" --arg b "$K2" --arg s "$HALF_1" --arg t "$HALF_2" '{halves: {($a): $s, ($b): $t}, keys: [{keyId: $a, active: true}, {keyId: $b, active: true}]}' > "$kd/live"
    jq -nc --arg a "$K2" --arg s "$HALF_2" '{data: {"access-key": ($a | @base64), "secret-key": ($s | @base64)}}' > "$kd/secret"
  }
  keyed() { # keyed COMMAND...: a command of this file with the stub clock; its output in all
    ( export GITHUB_STEP_SUMMARY="$kd/said" ENV_LABEL=envone ACCEPT_KUBECONFIG_A="$T/sec/ka" ACCEPT_CAPABILITIES="${CAPS-multi-region}" ACCEPT_MANIFEST="$kd/gates.json"
      CANDIDATE_ROOT="$T/kcand"; export ACCEPT_REPO_ROOT="$T/kcand"
      now() { cat "$kd/now"; }
      "$@" ) >> "$kd/all" 2>&1
  }
  firsted() { keyed cmd_cloud_key_first --id "${1:-$KID}" --store "$kd/store" --run flight-1; }
  # What the stand-in suite sees: the readings in its list when it starts.
  printf '%s\n' '#!/usr/bin/env bash' '[ -z "${ACCEPT_CLOUD_KEY_LIST:-}" ] || jq -c ".readings | length" "$ACCEPT_CLOUD_KEY_LIST" >> "$STUB_DIR/ckeys/ran"' \
    'env | grep -e aB3x -e Zq7 && echo leaked >> "$STUB_DIR/ckeys/ran"' '[ -z "${WAIT_FOR:-}" ] || for i in $(seq 100); do [ "$(jq ".readings | length" "$ACCEPT_CLOUD_KEY_LIST")" -lt "$WAIT_FOR" ] || break; sleep 0.1; done' \
    'exit "${SUITE_RC:-0}"' > "$kd/suite"; chmod +x "$kd/suite"
  suited() { ( export ACCEPT_CLOUD_KEY_LIST="$1"; keyed cmd_cloud_key_run --out "$kd/run" -- "$kd/suite" ); }
  clean() { # no secret half anywhere: not in a file of the run, a message, the summary or an argument, packed or not
    ! grep -r -q -F -e "$HALF_1" -e "$HALF_2" -e "$(printf %s "$HALF_1" | base64 | cut -c1-48)" -e "$(printf %s "$HALF_2" | base64 | cut -c1-48)" \
      "$kd/all" "$kd/said" "$kd/store" "$kd/run" "$T/calls" "$kd/ran" "$kd/standing.json" 2> /dev/null && ! grep -q leaked "$kd/ran" 2> /dev/null
  }
  echo '{"checks": []}' > "$kd/gates.json"
  u=''
  ( CANDIDATE_ROOT="$TOOLS"; n_p=0
    for kf in "$TOOLS"/infra/providers/*/profile.yaml; do
      n_p=$((n_p + 1)); kk="$(basename "$(dirname "$kf")")"; key_pack "$kk"; kl=$?
      if [ "$(own_key_of "$kk" api)" = none ]; then [ "$kl" = 3 ] && [[ "$KEY_WHY" == *"the cloud $kk cannot read its own keys"*"not measured"* ]] || exit 1
      else [ "$kl" = 0 ] && grep -q "key: $KEY_ID_FIELD," "$kf" && grep -q "key: $KEY_SECRET_FIELD," "$kf" || exit 1; fi
    done
    [ "$n_p" -ge 5 ] && [ -n "$PC" ] && [ -n "$PN" ] && ! key_pack "../$PC" && ! key_pack '' ) || u=' packs'
  [ -z "$u" ]; ok $? "cloud keys: for every pack the gate reads from its profile whether the cloud reads its own keys, and which fields hold them$u"

  # The three readings, as a flight and the installation that stands after it take them.
  keys_reset; u=''
  firsted && jq -e --arg d "$KID" --arg k "$K1" '. == {deploymentId: $d, firstKeyId: $k, readings: [{at: "2025-11-20T01:00:00Z", signedWith: $k, keys: [{keyId: $k, active: true}]}]}' "$kd/store/cloud_key_list" > /dev/null || u="$u first"
  kf="$(cat "$kd/store/cloud_key_list")"; echo 1763604000 > "$kd/now"
  firsted && [ "$(cat "$kd/store/cloud_key_list")" = "$kf" ] && [ "$(wc -l < "$kd/asked")" = 1 ] || u="$u played-again"
  # the gate of the flight: the cutover ended at 05:00, and the run comes at 05:30
  status_is '{"cutoverFinishedAt": "2025-11-20T05:00:00Z"}'; echo 1763616600 > "$kd/now"
  ( cmd_cloud_key_list --out "$kd/run/list" --store "$kd/store" --run flight-1 ) > /dev/null 2>&1; suited "$kd/run/list" || u="$u flight"
  keyed cmd_cloud_key_keep --from "$kd/run/cloud-keys.json" --store "$kd/store" --run flight-1 || u="$u kept"
  cp "$kd/store/cloud_key_list" "$kd/standing.json"; rm -rf "$kd/run"; mkdir -p "$kd/run"
  # the gate of the installation that stands, two hours and a half after the cutover
  echo 1763623800 > "$kd/now"
  ( cmd_cloud_key_list --out "$kd/run/list" --standing "$kd/standing.json" ) > /dev/null 2>&1; suited "$kd/run/list" || u="$u standing"
  keyed cmd_cloud_key_keep --from "$kd/run/cloud-keys.json" --standing "$kd/standing.json" || u="$u standing-kept"
  [ "$(jq -c '[.readings[].at]' "$kd/standing.json")" = '["2025-11-20T01:00:00Z","2025-11-20T05:30:00Z","2025-11-20T07:30:00Z"]' ] && [ "$(stat -c %a "$kd/standing.json")" = 600 ] || u="$u three"
  [ "$(paste -sd' ' - < "$kd/ran")" = '2 3' ] && [ "$(sort -u "$kd/asked")" = "$K1" ] || u="$u before-the-suite"
  jq -se "$CLOUD_KEYS_SHAPE" "$kd/standing.json" > /dev/null && clean || u="$u secret"
  [ -z "$u" ]; ok $? "cloud keys: the program takes the three readings, before the cutover, after it and right before each suite; no person touches the list, and no secret half is in a list, a message or an argument$u"

  # The key of the creation is found in the engine's Pod by the deployment's id; each way in which it is not found has its sentence.
  u=''
  keys_reset; firsted && [ "$(cat "$kd/got")" = "{\"deploymentId\":\"$KID\"}" ] && [ "$(calls_of CATALYST_TOFU_WORKDIR)" = 0 ] && [ "$(calls_of creation-key-inspect)" = 1 ] && [ "$(calls_of provider-identity)" = 0 ] || u="$u id-alone"
  lost() { # lost NAME SENTENCE COMMAND...: no first reading, for this reason; the cloud is not asked, and it is not counted as a pass
    local name="$1" why="$2"; keys_reset; "${@:3}"; firsted && u="$u [$name passes]"
    grep -q -F "no first reading: $why" "$kd/said" && grep -q 'SOV-G20 and SOV-G21 cannot pass' "$kd/said" && [ ! -e "$kd/store/cloud_key_list" ] && [ ! -s "$kd/asked" ] && [ "$(wc -l < "$kd/got")" = 3 ] && clean || u="$u [$name]"
  }
  other_kept() { jq -c --arg i "$F1" --arg j "$F2" --arg a "$K2" --arg s "$HALF_2" '.credentials = {($i): $a, ($j): $s}' "$kd/kept" > "$kd/s" && mv "$kd/s" "$kd/kept"; }
  lost nowhere 'the engine holds the key of the creation no longer' rm "$kd/kept"
  lost another 'the key that the engine holds now is not the one of the creation' other_kept
  lost no-print 'the engine kept no print of the key of the creation' rm "$kd/print"
  lost sealed "the engine's secret store did not answer" touch "$kd/sealed"
  lost older 'the engine is older than the program that reads the keys' touch "$kd/old-engine"
  # an answer that names no key, a key of another user or a secret half as the one that asked makes no list
  for kk in '{keys}' '.signedWith = "AKIASECONDKEY002"' ".signedWith = \"$HALF_1\" | .keys[0].keyId = \"$HALF_1\""; do
    keys_reset; cp "$kd/finder" "$kd/finder.was"; printf '#!/usr/bin/env bash\n"$0.was" "$@" | jq -c %q\n' "$kk" > "$kd/finder"
    firsted && u="$u [$kk]"; [ ! -e "$kd/store/cloud_key_list" ] && clean || u="$u [$kk list]"
    mv "$kd/finder.was" "$kd/finder"
  done
  [ -z "$u" ]; ok $? "cloud keys: the first reading sends the engine the deployment's id and nothing else, no key leaves the Pod, and a key that is gone, is another one or cannot be told is named and makes no list$u"

  # Each way a reading can fail: the list stays as it was, the suite runs, and the sentence holds nothing of what was answered.
  u=''
  for kk in 1 2 4 5 6 7 8 10; do
    keys_reset; firsted || u="$u [$kk first]"; cp "$kd/store/cloud_key_list" "$kd/list"
    echo "$kk" > "$kd/mode"; : > "$kd/asked"; : > "$kd/said"
    suited "$kd/list" && cmp -s "$kd/run/cloud-keys.json" "$kd/list" && [ "$(cat "$kd/ran")" = 1 ] && grep -q '^Cloud keys: ' "$kd/said" && clean || u="$u [$kk suite]"
    # not measured is an answer, and is not asked again
    [ "$(wc -l < "$kd/asked")" = "$([ "$kk" = 4 ] && echo 1 || echo 3)" ] || u="$u [$kk asked $(wc -l < "$kd/asked")]"
    rm "$kd/store/cloud_key_list"; firsted; kl=$?
    [ "$kl" = "$([ "$kk" = 4 ] && echo 0 || echo 1)" ] && [ ! -e "$kd/store/cloud_key_list" ] && clean || u="$u [$kk first $kl]"
  done
  [ -z "$u" ]; ok $? "cloud keys: a reading that fails is tried three times and then said in a sentence of its own; the suite still runs on the list as it was, and nothing that the cloud's program printed is repeated$u"
  u=''
  keys_reset; firsted; cp "$kd/store/cloud_key_list" "$kd/list"; rm "$kd/store/cloud_key_list"; echo '{"request": {"provider": "'"$PN"'"}}' > "$kd/record"; echo '{"data": {"PROVIDER": "'"$PN"'"}}' > "$kd/variables"; : > "$kd/asked"; : > "$kd/said"; reset_stub
  firsted && [ ! -e "$kd/store/cloud_key_list" ] && grep -q "the cloud $PN cannot read its own keys: they are not measured" "$kd/said" && [ "$(calls_of tofu)" = 0 ] && [ "$(calls_of creation-key-inspect)" = 0 ] || u="$u first"
  : > "$kd/said"; suited "$kd/list" && cmp -s "$kd/run/cloud-keys.json" "$kd/list" && grep -q "the cloud $PN cannot read its own keys: they are not measured" "$kd/said" \
    && [ "$(calls_of 'secret cloud-credentials')" = 0 ] && [ ! -s "$kd/asked" ] || u="$u suite"
  [ -z "$u" ]; ok $? "cloud keys: a cloud whose pack cannot read its own keys is named as not measured, and its key is not even looked at$u"
  # The first key is never asked with after its replacement, for that is a use of it; the second one is.
  u=''
  keys_reset; firsted; cp "$kd/store/cloud_key_list" "$kd/list"; : > "$kd/asked"; status_is '{"cloudKey.shared": "false", "cloudKey.replacedAt": "2025-11-20T04:00:00Z"}'
  suited "$kd/list" && cmp -s "$kd/run/cloud-keys.json" "$kd/list" && [ ! -s "$kd/asked" ] && grep -q 'still the first one' "$kd/said" || u="$u first-key"
  second_key; suited "$kd/list" && jq -e --arg a "$K1" --arg b "$K2" '.firstKeyId == $a and .readings[1].signedWith == $b and [.readings[1].keys[].keyId] == [$a, $b]' "$kd/run/cloud-keys.json" > /dev/null && [ "$(cat "$kd/asked")" = "$K2" ] && clean || u="$u second-key"
  # An answer that does not hold the key that asked is of another user.
  jq -c '.keys |= .[:1]' "$kd/live" > "$kd/live.new" && mv "$kd/live.new" "$kd/live"; suited "$kd/list" && cmp -s "$kd/run/cloud-keys.json" "$kd/list" || u="$u another-user"
  # A key id in the form of a secret half, and a reading with one, go into no list.
  jq -c --arg s "$HALF_2" '.keys += [{keyId: $s, active: true}] | .keys[1].keyId = "AKIASECONDKEY002" | .keys += [{keyId: $s, active: true}]' "$kd/live" > "$kd/live.new" && mv "$kd/live.new" "$kd/live"
  suited "$kd/list" && cmp -s "$kd/run/cloud-keys.json" "$kd/list" && clean || u="$u half-as-id"
  keys_reset; firsted; cp "$kd/store/cloud_key_list" "$kd/list"; jq -c --arg s "$HALF_1" '.data["access-key"] = ($s | @base64)' "$kd/secret" > "$kd/s" && mv "$kd/s" "$kd/secret"; : > "$kd/asked"
  suited "$kd/list" && cmp -s "$kd/run/cloud-keys.json" "$kd/list" && [ ! -s "$kd/asked" ] && clean || u="$u swapped-fields"
  [ -z "$u" ]; ok $? "cloud keys: the first key is not asked with once its replacement is recorded, an answer without the key that asked is refused, and a secret half in the place of an id reaches no list$u"

  # While the suite runs for hours the list stays younger than an hour; the run ends the program that reads, and its exit code is the suite's.
  u=''
  keys_reset; firsted; cp "$kd/store/cloud_key_list" "$kd/list"
  ( KEY_EVERY_SECONDS=0.1; export WAIT_FOR=4 SUITE_RC=7; suited "$kd/list" ); [ $? = 7 ] && [ "$(jq '.readings | length' "$kd/run/cloud-keys.json")" -ge 4 ] || u="$u refreshed"
  sleep 1; kl="$(wc -l < "$kd/asked")"; sleep 1; [ "$(wc -l < "$kd/asked")" = "$kl" ] || u="$u goes-on"
  kk="$(date +%s)"; ( KEY_EVERY_SECONDS=30; suited "$kd/list" ) | cat; [ $(( $(date +%s) - kk )) -lt 15 ] || u="$u pause-holds-the-run"
  rm "$kd/run/cloud-keys.json"; : > "$kd/asked"; : > "$kd/ran"; ( export SUITE_RC=5; suited '' ); [ $? = 5 ] && [ ! -s "$kd/asked" ] && [ ! -s "$kd/ran" ] && [ ! -e "$kd/run/cloud-keys.json" ] || u="$u without-a-list"
  clean || u="$u secret"
  [ -z "$u" ]; ok $? "cloud keys: a suite of hours gets a reading again and again, the program that reads ends with it, and without a list nothing is read$u"

  # Two hours after the cutover: a run that judges SOV-G21 waits for the rest of them, and no other run does.
  u=''
  settled() { # settled WANT-MINUTES STATUS MANIFEST-ROW [VARIABLE=VALUE...]: how long the run waited, on the stub clock
    local want="$1" from; status_is "$2"; echo "{\"checks\": [$3]}" > "$kd/gates.json"; shift 3
    echo 1763616600 > "$kd/now"; from=1763616600
    ( [ $# = 0 ] || export "$@"; sleep() { echo $(( $(cat "$kd/now") + ${1%.*} )) > "$kd/now"; }; now() { cat "$kd/now"; }; KA="$T/sec/ka"; export ACCEPT_MANIFEST="$kd/gates.json" ACCEPT_CAPABILITIES=multi-region; key_settle ) >> "$kd/all" 2>&1
    [ "$(( ($(cat "$kd/now") - from) / 60 ))" = "$want" ] || u="$u [$want: $* $(( ($(cat "$kd/now") - from) / 60 ))]"
  }
  local fin='{"cutoverFinishedAt": "2025-11-20T05:00:00Z"}' row='{"id": "SOV-G21", "state": "expected-fail", "runs_in": ["cloud"], "needs": ["multi-region"]}'
  settled 91 "$fin" "$row"; grep -q 'SOV-G21 wants the cloud keys read again; 91 minutes left' "$kd/all" || u="$u said"
  settled 0 '{"cutoverFinishedAt": "2025-11-20T02:00:00Z"}' "$row"
  settled 120 '{"cutoverFinishedAt": "2025-11-27T02:00:00Z"}' "$row"
  settled 0 '{}' "$row"
  settled 0 '{"cutoverFinishedAt": "2025-11-20T05:00:00Z", "cloudKey.shared": "false"}' "$row"
  settled 0 "$fin" ''; settled 0 "$fin" "${row/multi-region/own-cloud-key}"; settled 0 "$fin" "${row/expected-fail/not-built}"
  settled 0 "$fin" "$row" ACCEPT_PART=one; settled 0 "$fin" "$row" GATE_DISCOVERY=true
  echo '{"checks": []}' > "$kd/gates.json"
  [ -z "$u" ]; ok $? "cloud keys: only a whole run that judges SOV-G21 waits until the cutover ended two hours ago, two hours at most, and says so$u"

  # Kept: only a list that carries on the one that is there.
  u=''
  keys_reset; firsted; cp "$kd/store/cloud_key_list" "$kd/list"
  jq -c '.readings += [.readings[0] | .at = "2025-11-20T02:00:00Z"]' "$kd/list" > "$kd/two"
  kept() { cp "$kd/two" "$kd/store/cloud_key_list"; cp "$kd/two" "$kd/standing.json"; jq -c "$1" "$kd/two" > "$kd/from"
    keyed cmd_cloud_key_keep --from "$kd/from" --store "$kd/store" --run flight-1 && return 1; keyed cmd_cloud_key_keep --from "$kd/from" --standing "$kd/standing.json" && return 1
    cmp -s "$kd/two" "$kd/store/cloud_key_list" && cmp -s "$kd/two" "$kd/standing.json"; }
  kept '.deploymentId = "fedcba9876543210" | .readings += [.readings[0]]' || u="$u another-installation"
  kept '.firstKeyId = "AKIASECONDKEY002" | .readings += [.readings[0]]' || u="$u another-first-key"
  kept '.readings |= .[1:]' || u="$u reading-taken-out"; kept '.readings[0].at = "2025-11-20T01:30:00Z" | .readings += [.readings[0]]' || u="$u reading-changed"
  kept '.readings += [.readings[0] | .note = "x"]' || u="$u shape"
  keyed cmd_cloud_key_keep --from "$kd/two" --store "$kd/store" --run flight-2 && u="$u another-flight"
  rm "$kd/store/cloud_key_list"; keyed cmd_cloud_key_keep --from "$kd/two" --store "$kd/store" --run flight-1 && u="$u flight-without-a-list"
  keyed cmd_cloud_key_keep --from "$kd/not-there" --store "$kd/store" --run flight-1 && : > "$kd/said" && keyed cmd_cloud_key_keep --from "$kd/two" --store '' --run '' --standing '' && grep -q 'kept nowhere' "$kd/said" || u="$u nowhere"
  # A flight never goes on with the list of another installation: it begins its own.
  jq -c '.deploymentId = "fedcba9876543210"' "$kd/two" > "$kd/store/cloud_key_list"; firsted && cmp -s "$kd/store/cloud_key_list" "$kd/list" || u="$u list-of-before"
  ( keyed cmd_cloud_key_first --id "$KID" --store "$kd/store" --run flight-2 ) && u="$u first-in-another-flight"
  ( keyed cmd_cloud_key_first --id '../x' --store "$kd/store" --run flight-1 ); [ $? = 2 ] || u="$u id"
  [ -z "$u" ]; ok $? "cloud keys: only a list that carries on the one that is there takes its place; one of another installation or with a reading less is refused$u"

  # In the Job: the reading right before the suite, and the list on its way back to the run.
  u=''
  keys_reset; firsted; mkdir -p "$kd/mount"; cp "$kd/store/cloud_key_list" "$kd/mount/cloud-keys.json"; cp -r "$T/kcand/infra" "$T/cand/"
  echo 'true||gitea-token-mint|||||' > "$T/chain.seq"; CLOUD_KEYS_MOUNT="$kd/mount"; cp "$T/calls" "$kd/calls"; state read '' 30; CLOUD_KEYS_MOUNT=/run/gate-cloud-keys
  ( inputs="ACCEPT_CAPABILITIES ACCEPT_CLOUD_KEY_LIST ${inputs#ACCEPT_CAPABILITIES }"; ran read yes complete true PASS complete ) || u="$u suite"
  echo GATE-DONE >> "$T/st-read.out"; rm -rf "$kd/parsed"; parse_log "$T/st-read.out" "$kd/parsed" && [ "$(jq '.readings | length' "$kd/parsed/files/cloud-keys.json")" = 2 ] \
    && grep -q '^Cloud keys: read right before the suite' "$kd/parsed/summary.md" || u="$u sent-back"
  ! grep -q -e "$HALF_1" -e AKIA "$T/st-read.out" && ! grep -r -q -e "$HALF_1" "$kd/parsed" "$T/fl" && clean || u="$u secret"
  [ -z "$u" ]; ok $? "cloud keys: in the Job the list gets its reading right before the suite and comes back to the run, without a secret half$u"

  # The workflows: the flight takes the first reading before it waits, each whole run or part one reads and keeps, and the end of a flight leaves the list to the gate of the installation that stands.
  u=''
  local fw="$TOOLS/.github/workflows/release-flight.yaml" rw="$TOOLS/.github/workflows/release-gate.yaml"
  awk '$0 == "  ready:" {f = 1; next} f && /^  [a-z_]+:$/ {exit} f' "$fw" > "$kd/job"
  [ "$(grep -n -m 1 'gate-parent-job.sh cloud-key-first --id "$ID"' "$kd/job" | cut -d: -f1)" -lt "$(grep -n -m 1 'wait-ready' "$kd/job" | cut -d: -f1)" ] || u="$u flight"
  awk '$0 == "  live:" {f = 1; next} f && /^  [a-z_]+:$/ {exit} f' "$gw" > "$kd/job"
  grep -q -F 'gate-parent-job.sh" cloud-key-run --out "$RUNNER_TEMP/hosted-keys" -- bash scripts/acceptance-sovereign.sh "$ENV_LABEL" --record 2>&1' "$kd/job" || u="$u hosted"
  [ "$(awk '/^      - name: / {if (last == "      - name: Run the suite") print; last = $0}' "$kd/job")" = '      - name: The list of the cloud keys keeps the readings of this run' ] || u="$u keep"
  # The two steps as the runner runs them.
  keys_reset; mkdir -p "$kd/run/key" "$kd/run/parent-live/files"
  kf="$(rg="$fw" step_body '"The first reading of the cloud keys, before the cutover (never echoed)"')"
  ( cd "$TOOLS" && export KP="$(printf x | base64)" RUN="$kd/run" ID="$KID" OWNCI_FLIGHT_STORE="$kd/store" OWNCI_FLIGHT_RUN=flight-1; bash --noprofile --norc -eo pipefail -c "$kf" ) >> "$kd/all" 2>&1 \
    && [ "$(jq '.readings | length' "$kd/store/cloud_key_list")" = 1 ] && [ ! -e "$kd/run/key/parent.yaml" ] || u="$u flight-step"
  cp "$kd/store/cloud_key_list" "$kd/list"; jq -c '.readings += [.readings[0]]' "$kd/list" > "$kd/run/parent-live/files/cloud-keys.json"
  kf="$(rg="$gw" step_body 'The list of the cloud keys keeps the readings of this run')"
  ( cd "$TOOLS" && export RUNNER_TEMP="$kd/run" STORE="$kd/store" FLIGHT_RUN=flight-1 STANDING_RUN=false GATE_ENV=envone; bash --noprofile --norc -eo pipefail -c "$kf" ) >> "$kd/all" 2>&1 \
    && [ "$(jq '.readings | length' "$kd/store/cloud_key_list")" = 2 ] && clean || u="$u keep-step"
  rg="$rw"; kf="$(rg="$rw" step_body 'Shred the mailbox file and end the flight store')"
  ends() { rm -rf "$kd/held"; mkdir -p "$kd/held"; cp "$kd/list" "$kd/store/cloud_key_list"; rm -f "$kd/store/.ended"
    ( export PART='' FLIGHT_RUN=flight-1 LABEL="$1" OWNCI_FLIGHT_STORE="$kd/store" KEYS="$kd/held" RUNNER_TEMP="$kd"; bash --noprofile --norc -eo pipefail -c "$kf" ) >> "$kd/all" 2>&1 && [ -e "$kd/store/.ended" ]; }
  ends envone && cmp -s "$kd/list" "$kd/held/standing/cloud-keys-envone.json" && [ "$(stat -c %a "$kd/held/standing" "$kd/held/standing/cloud-keys-envone.json" | paste -sd' ' -)" = '700 600' ] || u="$u end"
  # A region that names no cloud has the one of the request, as sovereign-lifecycle.sh reads the same record.
  keys_reset; echo '{"request": {"provider": "'"$PC"'", "regions": [{"provider": ""}]}}' > "$kd/record"; echo x > "$kd/parent.yaml"
  ( export GATE_PARENT_KUBECONFIG="$kd/parent.yaml"; cd "$TOOLS" && bash scripts/gate-parent-job.sh cloud-key-first --id "$KID" --store "$kd/store" --run flight-1 ) >> "$kd/all" 2>&1 \
    && [ "$(jq '.readings | length' "$kd/store/cloud_key_list" 2> /dev/null)" = 1 ] || u="$u empty-provider"
  # The job played again, when the store is gone: the kept list stays. An installation without a list leaves none of before.
  ( export PART='' FLIGHT_RUN=flight-1 LABEL=envone OWNCI_FLIGHT_STORE="$kd/gone" KEYS="$kd/held" RUNNER_TEMP="$kd"; bash --noprofile --norc -eo pipefail -c "$kf" ) >> "$kd/all" 2>&1
  cmp -s "$kd/list" "$kd/held/standing/cloud-keys-envone.json" || u="$u end-again"
  rm -f "$kd/store/cloud_key_list"
  ( export PART='' FLIGHT_RUN=flight-1 LABEL=envone OWNCI_FLIGHT_STORE="$kd/store" KEYS="$kd/held" RUNNER_TEMP="$kd"; bash --noprofile --norc -eo pipefail -c "$kf" ) >> "$kd/all" 2>&1
  [ ! -e "$kd/held/standing/cloud-keys-envone.json" ] || u="$u end-of-before"
  ends ../x && [ ! -e "$kd/held/standing" ] || u="$u label"
  [ -z "$u" ]; ok $? "cloud keys: a flight reads before the cutover begins, a run reads and keeps, and the end of the flight leaves the list to the gate of the standing installation under its own name$u"

  reset_stub
  o=0
  for cid in "|$CHECKS|71" "$BI||71" "$BI|ACC-G04;x|71" "$BI|$CHECKS|"; do
    IFS='|' read -r b1 b2 b3 <<< "$cid"
    ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=71 GATE_PULL_USER=bot GATE_PULL_TOKEN=pull-token-jkl \
        GATE_BROWSER_CHECKS="$b2" GATE_RUN="$b3" ENV_LABEL=envone
      TOOLS="$T/tools" cmd_run --mode browser --out "$T/r18" --targets "$TG" --job-image "$JI" --browser-image "$b1" ) > /dev/null 2>&1
    o2=$?; [ "$o2" = 2 ] || o=1
  done
  [ "$o" = 0 ] && [ "$(calls)" = 0 ]
  ok $? "browser: without the browser image, a list of check ids or the run id, the run ends with exit code 2 before anything is created"
  reset_stub
  { echo '{"id":"ACC-G04"}' > "$T/one.json"; emit_file results/ACC-G04.json "$T/one.json"; echo GATE-DONE; } > "$T/log.txt"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=72 GATE_PULL_USER=bot GATE_PULL_TOKEN=pull-token-jkl \
      GATE_BROWSER_CHECKS="$CHECKS" GATE_RUN=72 ENV_LABEL=envone
    TOOLS="$T/tools" cmd_run --mode browser --out "$T/r19" --targets "$TG" --job-image "$JI" --browser-image "$BI" ) > /dev/null 2>&1
  o=$?
  [ "$o" = 0 ] && cmp -s "$T/one.json" "$T/r19/files/results/ACC-G04.json" && grep -q 'delete job gate-72-1-browser-[0-9a-f]* ' "$T/calls" \
    && grep -q 'delete secret gate-72-1-browser-[0-9a-f]* ' "$T/calls" && grep -q 'delete networkpolicy gate-72-1-browser-[0-9a-f]* ' "$T/calls"
  ok $? "browser: a run hands back the result files and deletes the Job, its Secrets and its NetworkPolicy"
  reset_stub; echo "cut" > "$T/log.txt"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=73 GATE_PULL_USER=bot GATE_PULL_TOKEN=pull-token-jkl \
      GATE_BROWSER_CHECKS="$CHECKS" GATE_RUN=73 ENV_LABEL=envone
    TOOLS="$T/tools" cmd_run --mode browser --out "$T/r20" --targets "$TG" --job-image "$JI" --browser-image "$BI" ) > /dev/null 2>&1
  o=$?
  [ "$o" != 0 ] && [ ! -d "$T/r20/files/results" ] && grep -q 'delete job gate-73-1-browser-[0-9a-f]* ' "$T/calls"
  ok $? "browser: a Job that dies leaves no result file, ends the run with a failure and is deleted"

  # redact: the one filter of what the browser harness wrote; the values are dummies
  local DC=dummy-cookie-value-1 DB=dummy-bearer-value-2 DJ="ey""JhbGciOiJub25l.dummy-body-3.dummy-sign-4"
  LEAKS() { grep -rqE 'dummy-(cookie|bearer|body|sign)' "$@"; }
  mkdir -p "$T/rd"
  printf '%s\n' "    - cookie: catalyst_session=$DC; other=\"a b\"; third=$DC" "Set-Cookie: x=$DC; Path=/" "  AUTHORIZATION: Bearer $DB" \
    "{\"cookie\": \"catalyst_session=$DC\"}" "{ 'authorization': 'Basic $DB' }" "at /x?catalyst_session=$DC&a=1" "Bearer $DB" "value $DJ" \
    $'cookie: \xff'"$DC" > "$T/rd/in"
  redact < "$T/rd/in" > "$T/rd/out"
  [ "$(wc -l < "$T/rd/out")" = 9 ] && [ "$(grep -c '\[blanked\]' "$T/rd/out")" = 9 ] && LEAKS "$T/rd/in" && ! LEAKS "$T/rd/out" \
    && grep -qxF 'at /x?catalyst_session=[blanked]&a=1' "$T/rd/out"
  ok $? "redact: no value of cookie:, set-cookie:, authorization:, catalyst_session=, a bearer token or a JWT passes, in any spelling"
  printf '%s\n' "  1) ACC-G04 the cookie banner is shown" "Error: apiRequestContext.get: connect ECONNREFUSED 192.0.2.1:443" "431 passed (3.2m)" > "$T/rd/plain"
  redact < "$T/rd/plain" | cmp -s - "$T/rd/plain"
  ok $? "CONTROL: redact: a line without such a value stays as it is"
  jq -n --arg a "GET cookie: catalyst_session=$DC; q=\"$DC\"" --arg b "{\"authorization\": \"Bearer $DB\"} \\" --arg c "$DJ" \
    '{id: "ACC-G04", status: "FAIL", steps: [{error: $a, n: 1}, {error: $b, n: 2}, {error: $c, n: 3}], end: true}' > "$T/rd/in.json"
  redact json < "$T/rd/in.json" > "$T/rd/out.json"
  LEAKS "$T/rd/in.json" && ! LEAKS "$T/rd/out.json" \
    && [ "$(jq -r '[.id, .status, .end, (.steps | length), .steps[2].n] | join(" ")' "$T/rd/out.json")" = "ACC-G04 FAIL true 3 3" ]
  ok $? "redact: a result file loses the values only and stays valid JSON"
  bash "$SELF" redact < "$T/rd/in" | cmp -s - "$T/rd/out" && bash "$SELF" redact json < "$T/rd/in.json" | cmp -s - "$T/rd/out.json"
  ok $? "redact: the command that the workflow uses is the same filter"

  redact stream < "$T/rd/in" | cmp -s - "$T/rd/out"; ok $? "redact: the log that is followed goes through the same filter"
  reset_stub; { cat "$T/rd/in"; echo "431 passed"; echo GATE-DONE; } > "$T/log.txt"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=46
    TOOLS="$T/tools" cmd_run --mode live --out "$T/r22" --targets "$TG" --job-image "$JI" --probe-image "$PI" ) > "$T/r22.out" 2>&1
  grep -qx '431 passed' "$T/r22/gate.log" && [ -s "$T/r22/probe-container.log" ] && ! LEAKS "$T/r22.out" "$T/r22"
  ok $? "redact: no log of a run holds a cookie or a bearer value: not the one that is followed, not gate.log, not a container's"
  reset_stub; { cat "$T/rd/in"; echo "431 passed"; echo GATE-DONE; } > "$T/log.txt"
  ( export GATE_KUBECONFIG_A="$T/ka" GATE_KUBECONFIG_B="$T/kb" GITHUB_RUN_ID=74 GATE_BROWSER_CHECKS="$CHECKS" GATE_RUN=74 ENV_LABEL=envone
    TOOLS="$T/tools" cmd_run --mode browser --out "$T/r25" --targets "$TG" --job-image "$JI" --browser-image "$BI" ) > "$T/r25.out" 2>&1
  grep -qx '431 passed' "$T/r25/browser-container.log" && ! LEAKS "$T/r25.out" "$T/r25"
  ok $? "redact: the log of the container browser is filtered when it is fetched from the parent"
  # The Job prints the suite's log as a file; its bytes reach the runner as they are, so it is filtered in the Job.
  mkdir -p "$T/il/bin" "$T/il/shared" "$T/il/scratch"; echo session > "$T/il/session"
  printf '%s\n' '#!/usr/bin/env bash' 'cat "$SUITE_PRINTS"; echo "431 passed"' > "$T/il/bin/sovereign-acceptance"; chmod +x "$T/il/bin/sovereign-acceptance"
  ( export PATH="$T/il/bin:$PATH" SUITE_PRINTS="$T/rd/in" ENV_LABEL=envone; SHARED="$T/il/shared" SCRATCH="$T/il/scratch" SECRET_DIR="$T/il" CANDIDATE_ROOT="$T/il" KA=a KB=b CHAIN=complete
    live_wait() { :; }; chain_plan() { echo suite=true; }; sso_check() { :; }; sso_delete() { :; }
    inner_live; echo GATE-DONE ) > "$T/il/log" 2>&1
  parse_log "$T/il/log" "$T/il/run" 2> /dev/null && grep -qx '431 passed' "$T/il/run/files/acceptance.log" && ! LEAKS "$T/il/run/files"
  ok $? "redact: the suite's log, acceptance.log, leaves the Job filtered"

  # stale-users: who may be deleted
  STALE() { # $1 kind; the ids, in one line
    local now; now="$(date +%s)"
    jq -n --argjson n "$((now * 1000))" '($n - 3600000) as $young | ($n - 18000000) as $old | [
      {id: "own", username: "gate-74-run@envone.omani.works", createdTimestamp: $young}, {id: "own-sso", username: "gate-74@envone.omani.works", createdTimestamp: $young},
      {id: "young", username: "gate-6-run@envone.omani.works", createdTimestamp: $young}, {id: "young-sso", username: "gate-6@envone.omani.works", createdTimestamp: $young},
      {id: "old", username: "gate-5-viewer@envone.omani.works", createdTimestamp: $old}, {id: "old-sso", username: "gate-5@envone.omani.works", createdTimestamp: $old},
      {id: "ageless", username: "gate-5-second@envone.omani.works"}, {id: "person", username: "gate-keeper@envone.omani.works", createdTimestamp: $old},
      {id: "elsewhere", username: "gate-5-run@envtwo.omani.works", createdTimestamp: $old}]' | GATE_RUN=74 bash "$SELF" stale-users "$1" envone.omani.works | paste -sd' ' -
  }
  [ "$(STALE browser)" = "own old" ] && [ "$(STALE sso)" = "own-sso old-sso" ]
  ok $? "stale-users: a run deletes its own users and those older than 4 hours, never those of another run that is going on"

  # mode browser: the container gate, against a stand-in of the realm (a folder with one file a user)
  browser_case() { # $1 name, $2 a line run after the containers' files are laid; prints into $T/$1/out
    local B="$T/$1"
    mkdir -p "$B/shared" "$B/scratch/console/results" "$B/scratch/console/test-results/a b" "$B/users" "$B/log"
    echo "gate-5-run@envone.omani.works" > "$B/users/00000000-0000-0000-0000-000000000005"
    touch -d "5 hours ago" "$B/users/00000000-0000-0000-0000-000000000005"
    echo "gate-6-run@envone.omani.works" > "$B/users/00000000-0000-0000-0000-000000000007" # of a run that is going on
    echo "gatekeeper@envone.omani.works" > "$B/users/00000000-0000-0000-0000-000000000009"
    echo '{"id":"ACC-G04","status":"PASS","steps":[]}' > "$B/scratch/console/results/ACC-G04.json"
    echo png > "$B/scratch/console/test-results/a b/shot 1.png"
    echo cookie > "$B/scratch/console/test-results/a b/trace.zip"
    ( set +e
      SHARED="$B/shared" SCRATCH="$B/scratch" SECRET_DIR="$B" ENV_LABEL=envone GATE_RUN=74 GATE_BROWSER_CHECKS="$CHECKS"
      GATE_BROWSER_START_SECONDS=0
      mint() { echo "$1 $2 $3" >> "$B/log/mint"; echo "session of $1"; }
      kc() {
        local a="$*" id f
        echo "$a" >> "$B/log/kc"
        case "$a" in
          "get users "*createdTimestamp*) for f in "$B/users"/*; do
              jq -nc --arg i "$(basename "$f")" --arg u "$(cat "$f")" --argjson t "$(stat -c %Y "$f")000" '{id: $i, username: $u, createdTimestamp: $t}'; done | jq -s . ;;
          "get users "*) for f in "$B/users"/*; do echo "$(basename "$f"),$(cat "$f")"; done ;;
          "get groups "*) echo "10000000-0000-0000-0000-000000000001,sovereign-admins"; echo "10000000-0000-0000-0000-000000000002,sovereign-viewers" ;;
          "create users "*)
            id="$(printf '20000000-0000-0000-0000-%012d' "$(grep -c '^create' "$B/log/kc")")"
            f="${a#*username=}"; echo "${f%% *}" > "$B/users/$id"; echo "$id" ;;
          "update users/"*) id="${a#update users/}"; echo "${id#*/groups/}" >> "$B/log/groups-${id%%/*}" ;;
          "get users/"*) # the groups joined, and the realm's default group, which every new user has
            id="${a#get users/}"
            { echo sovereign-viewers; sed -e 's/ .*//' -e 's/^1.*1$/sovereign-admins/' -e 's/^1.*2$/sovereign-viewers/' "$B/log/groups-${id%%/*}"; } | sort -u ;;
          "delete users/"*) id="${a#delete users/}"; rm "$B/users/${id%% *}" ;;
          *) return 3 ;;
        esac
      }
      eval "$2"
      inner_browser ) > "$B/out" 2>&1
  }
  browser_left() { ls "$T/$1/users" | tr '\n' ' '; }
  local KEPT="00000000-0000-0000-0000-000000000007 00000000-0000-0000-0000-000000000009 "
  browser_case b1 'echo 1 > "$SHARED/browser.rc"; touch "$SHARED/browser.done"'
  grep -q '^GATE-FILE-BEGIN results/ACC-G04.json ' "$T/b1/out" && ! grep -q '^GATE-FILE-BEGIN results/INF-G12.json ' "$T/b1/out" && ! grep -q not_run= "$T/b1/out"
  ok $? "browser: the result files that the harness wrote are printed, and no file is made up for a check without one"
  grep -q '^GATE-FILE-BEGIN test-results/1-a_b/shot_1.png ' "$T/b1/out" && ! grep -q trace "$T/b1/out"
  ok $? "browser: a failed test's screenshot is printed, its trace with the session never is"
  [ "$(browser_left b1)" = "$KEPT" ] && [ "$(grep -c '^create users' "$T/b1/log/kc")" = 3 ] && [ ! -e "$T/b1/shared/sessions" ] && [ -e "$T/b1/shared/browser.go" ]
  ok $? "browser: the three users of the run and a left-over one are deleted, a user of another name is kept, no session file is left"
  [ "$(sed 's/^gate-74-//; s/@[^ ]*//' "$T/b1/log/mint" | tr '\n' ',')" = "run 160m owner,second 160m owner,viewer 160m viewer," ]
  ok $? "browser: each session lives ten minutes longer than the wait for the harness, and the viewer's has the tier viewer"
  browser_case b2 'rm "$SCRATCH/console/results/ACC-G04.json"'
  grep -qx 'GATE-OUTPUT not_run=the browser container did not start' "$T/b2/out" && ! grep -q 'GATE-FILE-BEGIN results/' "$T/b2/out" && [ "$(browser_left b2)" = "$KEPT" ]
  ok $? "browser: a browser container that does not start is said as the reason, no result is printed, the users are deleted"
  browser_case b3 'touch -d "10 minutes ago" "$SHARED/browser.beat"'
  grep -qx 'GATE-OUTPUT not_run=the browser container died before its harness ended' "$T/b3/out" && grep -q '^GATE-FILE-BEGIN results/ACC-G04.json ' "$T/b3/out" && [ "$(browser_left b3)" = "$KEPT" ]
  ok $? "browser: a browser container that dies is said as the reason, the results it had written are printed, the users are deleted"
  browser_case b4 'echo 124 > "$SHARED/browser.rc"; touch "$SHARED/browser.done"'
  grep -qx 'GATE-OUTPUT not_run=the browser harness was stopped by its time limit' "$T/b4/out" && grep -q '^GATE-FILE-BEGIN results/ACC-G04.json ' "$T/b4/out"
  ok $? "browser: a harness cut by its time limit gives the reason and the results it had written"
  browser_case b5 'mint() { [ "${1#gate-74-second}" = "$1" ] && echo x; }'
  grep -qx 'GATE-OUTPUT not_run=no session could be made for the user gate-74-second' "$T/b5/out" && [ ! -e "$T/b5/shared/browser.go" ] \
    && [ -e "$T/b5/shared/browser.skip" ] && [ "$(browser_left b5)" = "$KEPT" ]
  ok $? "browser: when a session cannot be made the harness is not started, and the users made so far are deleted"
  # shellcheck disable=SC2016  # browser_case expands it
  browser_case b7 'echo 1 > "$SHARED/browser.rc"; touch "$SHARED/browser.done"
    eval "realm_$(declare -f kc)"; kc() { case "$*" in "delete users/2"*) kill -TERM "$BASHPID" ;; esac; realm_kc "$@"; }'
  [ "$(browser_left b7)" = "$KEPT" ]
  ok $? "browser: a Job that is stopped while it deletes its users still deletes all of them"

  # What Playwright writes when a request with the session is refused, in every file of the harness.
  # shellcheck disable=SC2016  # browser_case expands it
  browser_case b6 'echo 1 > "$SHARED/browser.rc"; touch "$SHARED/browser.done"
    cp "$T/rd/in" "$SCRATCH/console/harness.log"; echo "431 passed" >> "$SCRATCH/console/harness.log"
    cp "$T/rd/in" "$SCRATCH/console/test-results/a b/error-context.md"; cp "$T/rd/in.json" "$SCRATCH/console/results/ACC-G04.json"'
  echo GATE-DONE >> "$T/b6/out"
  parse_log "$T/b6/out" "$T/b6/back" 2> /dev/null && ! LEAKS "$T/b6/out" "$T/b6/back" && [ -z "$(find "$T/b6/back" -name '*error-context*')" ] \
    && grep -qx '431 passed' "$T/b6/back/files/harness.log" && [ "$(jq -r .status "$T/b6/back/files/results/ACC-G04.json")" = FAIL ] \
    && [ -f "$T/b6/back/files/test-results/1-a_b/shot_1.png" ]
  ok $? "browser: harness.log, the result files and the screenshots come back without a cookie or a bearer value, error-context.md never does"

  # mode browser: the container browser, with a stand-in of the harness
  mkdir -p "$T/bc/shared/sessions" "$T/bc/scratch" "$T/bc/cand/$HARNESS_DIR/e2e/gate"
  # shellcheck disable=SC2016  # the stand-in expands them
  printf '%s\n' 'echo "$*|$GATE_FQDN|$(cat "$GATE_SESSION_VIEWER")"' 'echo "{}" > "$GATE_RESULTS/$1.json"' 'exit 1' > "$T/bc/cand/$HARNESS_DIR/e2e/gate/run.sh"
  echo v-session > "$T/bc/shared/sessions/viewer"; touch "$T/bc/shared/browser.go"
  ( SHARED="$T/bc/shared" SCRATCH="$T/bc/scratch" SECRET_DIR="$T/bc" CANDIDATE_ROOT="$T/bc/cand" ENV_LABEL=envone GATE_BROWSER_CHECKS="$CHECKS"
    cmd_browser ) > "$T/bc/out" 2>&1
  o=$?
  [ "$o" = 0 ] && [ "$(cat "$T/bc/shared/browser.rc")" = 1 ] && [ -e "$T/bc/shared/browser.done" ] && [ -e "$T/bc/shared/browser.beat" ] \
    && [ -e "$T/bc/scratch/console/results/ACC-G04.json" ] && grep -qx 'ACC-G04 INF-G12|envone.omani.works|v-session' "$T/bc/out"
  ok $? "browser: the container browser runs the commit's harness with the checks and the sessions, and leaves its exit code"
  # shellcheck disable=SC2016  # the stand-in expands it
  printf '%s\n' 'cat "$GATE_KUBECONFIG_A"' 'cat "$GATE_KUBECONFIG_A" >&2' 'echo "431 passed"' > "$T/bc/cand/$HARNESS_DIR/e2e/gate/run.sh"
  cp "$T/rd/in" "$T/bc/ka"
  ( SHARED="$T/bc/shared" SCRATCH="$T/bc/scratch" SECRET_DIR="$T/bc" CANDIDATE_ROOT="$T/bc/cand" ENV_LABEL=envone GATE_BROWSER_CHECKS="$CHECKS"
    cmd_browser ) > "$T/bc/out" 2>&1
  LEAKS "$T/bc/scratch/console/harness.log" && ! LEAKS "$T/bc/out" && grep -qx '431 passed' "$T/bc/out"
  ok $? "browser: the log of the container browser holds the harness's output without a cookie or a bearer value"
  mkdir -p "$T/bs/shared"; touch "$T/bs/shared/browser.skip"
  ( SHARED="$T/bs/shared" SCRATCH="$T/bs/scratch" SECRET_DIR="$T/bs" CANDIDATE_ROOT="$T/bc/cand" ENV_LABEL=envone GATE_BROWSER_CHECKS="$CHECKS"
    cmd_browser ) > "$T/bs/out" 2>&1
  o=$?
  [ "$o" = 0 ] && [ ! -e "$T/bs/shared/browser.done" ]
  ok $? "browser: the container browser ends without a harness run when the container gate stopped first"

  # a Pod that is stopped: the container browser ends at once, so the container gate has the time to delete the users
  mkdir -p "$T/bt/shared/sessions" "$T/bt/scratch"; echo s > "$T/bt/shared/sessions/viewer"; touch "$T/bt/shared/browser.go"
  printf '%s\n' 'touch "$GATE_RESULTS/started"' 'exec sleep 20' > "$T/bc/cand/$HARNESS_DIR/e2e/gate/run.sh"
  ( export SHARED="$T/bt/shared" SCRATCH="$T/bt/scratch" SECRET_DIR="$T/bt" CANDIDATE_ROOT="$T/bc/cand" ENV_LABEL=envone GATE_BROWSER_CHECKS="$CHECKS"
    cmd_browser ) > "$T/bt/out" 2>&1 &
  local bt=$! t0 i
  for i in $(seq 100); do [ ! -e "$T/bt/scratch/console/results/started" ] || break; sleep 0.1; done
  t0="$(date +%s)"; kill -TERM "$bt"; wait "$bt"; o=$?
  [ -e "$T/bt/scratch/console/results/started" ] && [ "$o" = 143 ] && [ $(($(date +%s) - t0)) -lt 10 ]
  ok $? "browser: the container browser ends at once when its Pod is stopped"

  echo "gate-parent-job self-test: $((n - fails)) of $n cases passed"
  [ "$fails" = 0 ]
}

case "${1:-}" in
  execution) shift; cmd_execution "$@" ;;
  preflight) shift; cmd_preflight "$@" ;;
  targets) shift; cmd_targets "$@" ;;
  region-addresses) shift; region_addresses "$@" ;;
  outside-addresses) shift; outside_addresses "$TOOLS/scripts/gate-outside-dial.py" "$@" ;;
  policy) shift; cmd_policy "$@" ;;
  image) shift; cmd_image "$@" ;;
  prune-images) shift; cmd_prune_images "$@" ;;
  run) shift; cmd_run "$@" ;;
  cleanup) shift; cmd_cleanup "$@" ;;
  not-run) shift; cmd_not_run "$@" ;;
  redact) shift; redact "$@" ;;
  stale-users) shift; stale_users "$@" ;;
  wait) shift; cmd_wait "$@" ;;
  plan) shift; cmd_plan "$@" ;;
  seal) shift; cmd_seal "$@" ;;
  unseal) shift; cmd_unseal "$@" ;;
  judge) shift; cmd_judge "$@" ;;
  complete) shift; cmd_complete "$@" ;;
  joined) shift; cmd_joined "$@" ;;
  blank) shift; cmd_blank "$@" ;;
  cloud-key-list) shift; cmd_cloud_key_list "$@" ;;
  cloud-key-first) shift; CANDIDATE_ROOT="$TOOLS"; cmd_cloud_key_first "$@" ;;
  cloud-key-run) shift; cmd_cloud_key_run "$@" ;;
  cloud-key-keep) shift; cmd_cloud_key_keep "$@" ;;
  recipe) shift; cmd_recipe "$@" ;;
  inner) shift; cmd_inner "$@" ;;
  probe) shift; cmd_probe ;;
  browser) shift; cmd_browser ;;
  --self-test) self_test ;;
  *) usage ;;
esac

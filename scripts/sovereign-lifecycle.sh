#!/usr/bin/env bash
# Canonical Sovereign prov lifecycle — MECHANICAL enforcement of the founder
# rules (2026-06-08). NEVER call POST /deployments or POST /wipe directly; go
# through this so the wrong order is impossible:
#   * fire  -> runs the MANDATORY scripts/prov-preflight.sh gate (fail-closed,
#             docs/PROTOCOL.md §5), then POST /deployments
#   * wipe  -> CAPTURES the cloud-init log of every node that sent one FIRST
#             (GET /cloudinit-log, #3132), then POST /wipe   <-- debug-before-wipe;
#             no POST when a log is neither kept nor answered as none
#   * decommissioned -> tells the parent that a released Sovereign is gone, which frees its cloud key; wipe does it itself
#   * sweep -> lists what a wiped deployment left (scripts/flight-sweep.sh) until
#             nothing is left, at most 30 min; fire refuses without a clean sweep
#   * for .github/workflows/release-flight.yaml, whose one rule is that everything that can refuse the fire is checked
#     before the wipe: standing, target, record, rules, request-body, nodes, certs, preflight, cloudinit-log and store
#     before it; wipe-result, sweep and fire after it (resume-check first on a resume); wait-ready, kubeconfig(-match)
#   * requested -> for .github/workflows/foundation-gate.yaml: nodes and providers from the record of an installation
# The capture relies on the control-plane self-uploading its log (#3132); on
# kom4dc the log cannot be pulled (no console-output API, no reachable sshd), so
# this is the only forensic for a Phase-1 failure. Refs #3132.
#
# Auth: mothership RS256 JWT from $CATALYST_MOTHERSHIP_KEY (default /tmp/hw-priv.pem).
set -uo pipefail

API="https://console.openova.io/sovereign/api/v1/deployments"
export KEY="${CATALYST_MOTHERSHIP_KEY:-/tmp/hw-priv.pem}"
# The issuer of the owner session: the console that serves the API.
export ISS="${API%%/sovereign/*}"
# SOVEREIGN_OWNER_EMAIL: the owner whose session every call here signs and whom the create request names (the API refuses a
# request whose owner is not its session's). Not set, it is the address below. release-flight.yaml sets it to the
# address of the gate's own mailbox (owner-env). Set and no address (empty too), it stops every command: a caller that
# means the gate's owner never goes on as the one below.
export SOVEREIGN_OWNER_EMAIL="${SOVEREIGN_OWNER_EMAIL-emrah.baysal@openova.io}"
OWNER_FORM='^[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+([.][A-Za-z0-9-]+)+$'
[[ "$SOVEREIGN_OWNER_EMAIL" =~ $OWNER_FORM ]] || { echo "SOVEREIGN_OWNER_EMAIL is set and is not one e-mail address: nothing is done" >&2; exit 2; }
REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
EVID_DIR="${REPO_ROOT}/docs/sessions/$(date +%F)/prov-diagnostics"
# Kept variables documents (they hold cloud credentials): outside the repository.
FLIGHT_DIR="${FLIGHT_DIR:-/tmp/flight}"

_tok() {
  python3 -c 'import jwt,time,os;k=open(os.environ["KEY"]).read();n=int(time.time());print(jwt.encode({"iss":os.environ["ISS"],"typ":"session","email":os.environ["SOVEREIGN_OWNER_EMAIL"],"sub":os.environ["SOVEREIGN_OWNER_EMAIL"],"realm_access":{"roles":["catalyst-owner"]},"tier":"owner","iat":n,"exp":n+900},k,algorithm="RS256"))'
}

# owner-env — reads the address of the gate's own mailbox from the standard input (the check machine takes it from the
# mailbox file and hands the flight nothing else of it) and makes it the owner for the steps after it: a line
# SOVEREIGN_OWNER_EMAIL=<address> in the file GITHUB_ENV, after the runner is told to blank the address in the log.
# A refusal says what is wrong and never prints what it read. Exit 2: no address, nothing written.
owner_env() {
  local a
  [ -n "${GITHUB_ENV:-}" ] || { echo "usage: GITHUB_ENV=<file> $0 owner-env < <the address>"; return 2; }
  a="$(tr -d '\0')"
  [[ "$a" =~ $OWNER_FORM ]] || { echo "OWNER REFUSED: no address of the gate's mailbox, or not one e-mail address; the gate's installation is owned by it. Nothing was wiped or created."; return 2; }
  echo "::add-mask::$a"
  echo "SOVEREIGN_OWNER_EMAIL=$a" >> "$GITHUB_ENV"
  echo "The owner of this flight is the address of the gate's mailbox."
}

# http <curl arguments...> — curl -sk with them; prints the HTTP code once (curl writes 000 when nothing answered).
http() { local c; c="$(curl -sk -w '%{http_code}' "$@" 2>/dev/null)"; printf '%s' "${c:-000}"; }

# get <path> <out file> — GET ${API}<path> as the owner; prints the HTTP code (000 when nothing answered).
get() { http -o "$2" -H "Authorization: Bearer $(_tok)" "${API}$1"; }

# cloudinit-log <id> [<dir> [<request body>]] — the self-uploaded cloud-init logs of <id> (GET /cloudinit-log, #3132): the
# debug of a failed install, read before any wipe of it. The API holds one log per deployment (of the node that sent last)
# and one per node that sent a log; the header X-Catalyst-Cloudinit-Nodes of its answer names these nodes (GetCloudInitLog,
# products/catalyst/bootstrap/api/internal/handler/cloudinit_log.go). Exit 0 when every log the API serves (HTTP 200, not
# empty) is kept: at docs/sessions/<date>/prov-diagnostics/<id>-cloudinit.log and, per node, <id>-cloudinit-<node>.log, or,
# with <dir>, only sealed as seal does it, at <dir>/<the same name>.sealed, with no clear copy left (a workflow artifact of a
# public repository can be downloaded by anyone signed in, and the log holds what the bootstrap printed); or when the API
# answers that it holds none for <id>: HTTP 404 with the error no-cloudinit-log, with the line "NO CLOUD-INIT LOG <id>".
# The record (printed, and beside the logs as <id>-cloudinit-nodes.txt when a node is known) names each node whose log is
# kept and each requested node without one (cloudinit_record). 2: usage. 3: not measured: no answer, any other answer (401,
# 403, 5xx, a 404 of another body), an empty log, a log that cannot be kept, or one of these for the log of a named node.
cloudinit_log() {
  local id="${1:-}" dir="${2:-}" out hdr code node nodes at
  case "$id" in ''|*[!A-Za-z0-9-]*) echo "usage: $0 cloudinit-log <deployment id> [<dir of the sealed logs> [<request body>]]"; return 2 ;; esac
  out="$(umask 077; mktemp)" && hdr="$(mktemp)" || { echo "CLOUD-INIT LOG NOT MEASURED ${id}: no file can be written"; return 3; }
  code=$(http -D "$hdr" -o "$out" -H "Authorization: Bearer $(_tok)" "${API}/${id}/cloudinit-log")
  nodes="$(tr -d '\r' < "$hdr" | awk 'tolower($1) == "x-catalyst-cloudinit-nodes:" { $1 = ""; gsub(/[ ,]+/, " "); print }')"; rm -f "$hdr"
  if [ "$code" = 404 ] && [ "$(jq -r '.error // ""' "$out" 2>/dev/null)" = no-cloudinit-log ]; then
    rm -f "$out"; echo "NO CLOUD-INIT LOG ${id}: the API answers that it holds none (HTTP 404 no-cloudinit-log; an install before #3132, or one that never uploaded)"
    cloudinit_record "$id" "$dir" "${3:-}" ""; return
  fi
  if [ "$code" != 200 ] || [ ! -s "$out" ]; then
    rm -f "$out"; echo "CLOUD-INIT LOG NOT MEASURED ${id}: HTTP ${code}$([ "$code" != 200 ] || echo ', an empty log'); nothing is kept, so nothing may wipe ${id}"; return 3
  fi
  at="$(keep_log "$out" "$dir" "${id}-cloudinit.log")" || { echo "CLOUD-INIT LOG NOT MEASURED ${id}: ${at}"; return 3; }
  echo "captured cloud-init log of ${id} -> ${at}"
  # A node name becomes a part of a file name and of a URL: only the characters the API folds every name to.
  case "$nodes" in *[!a-z0-9\ -]*) echo "CLOUD-INIT LOG NOT MEASURED ${id}: the API names a node with characters outside a-z, 0-9 and -"; return 3 ;; esac
  for node in $nodes; do
    out="$(umask 077; mktemp)" || { echo "CLOUD-INIT LOG NOT MEASURED ${id}: no file can be written"; return 3; }
    code=$(http -o "$out" -H "Authorization: Bearer $(_tok)" "${API}/${id}/cloudinit-log?node=${node}")
    if [ "$code" != 200 ] || [ ! -s "$out" ]; then
      rm -f "$out"; echo "CLOUD-INIT LOG NOT MEASURED ${id}: node ${node}: HTTP ${code}$([ "$code" != 200 ] || echo ', an empty log'), though the API names its log, so nothing may wipe ${id}"; return 3
    fi
    at="$(keep_log "$out" "$dir" "${id}-cloudinit-${node}.log")" || { echo "CLOUD-INIT LOG NOT MEASURED ${id}: node ${node}: ${at}"; return 3; }
    echo "captured cloud-init log of ${id}, node ${node} -> ${at}"
  done
  cloudinit_record "$id" "$dir" "${3:-}" "$nodes"
}

# keep_log <log> <dir> <name> — move <log> to EVID_DIR/<name>, or, with <dir>, seal it to <dir>/<name>.sealed; <log> is gone
# either way. Prints where it is kept; exit 1, with the reason, when it is not.
keep_log() {
  local in="$1" dir="$2" name="$3" n; n="$(( $(wc -l < "$1") ))"
  if [ -n "$dir" ]; then
    if mkdir -p "$dir" && seal "$in" "${dir}/${name}.sealed" > /dev/null; then rm -f "$in"; echo "${dir}/${name}.sealed (${n} lines, sealed)"; return 0; fi
    rm -f "$in" "${dir}/${name}.sealed"; echo "the log cannot be sealed into ${dir}"; return 1
  fi
  if mkdir -p "$EVID_DIR" && mv "$in" "${EVID_DIR}/${name}"; then echo "${EVID_DIR}/${name} (${n} lines)"; return 0; fi
  rm -f "$in"; echo "${EVID_DIR} cannot be written"; return 1
}

# log_nodes <provider> — what the module of one provider (in the tree of the product, as nodes: PREFLIGHT_PRODUCT_ROOT,
# else this tree) says about the nodes that cloudinit_record counts, as one JSON object: ha, the control planes of the
# first region with high availability; w, the workers of a region that asks for none; further, whether the node name of a
# further region holds <cloud region>-<index>. Read from the text, not from the program of nodes: that one gives a sum.
# What the module does not say is 1, 0 and false: one control plane, the workers that are asked for.
log_nodes() {
  local m="${PREFLIGHT_PRODUCT_ROOT:-$REPO_ROOT}/infra/providers/$1/main.tf" ha w further=false
  ha="$(sed -n -E 's/^[[:space:]]*control_plane_count[[:space:]]*=[[:space:]]*var[.]ha_enabled [?] ([1-9][0-9]*) : 1$/\1/p' "$m" 2>/dev/null | head -n 1)"
  w="$(sed -n -E 's/^.*for i in range\(r[.]worker_count > 0 [?] r[.]worker_count : ([0-9]+)\) :.*$/\1/p' "$m" 2>/dev/null | head -n 1)"
  if grep -qsF '"${r.cloud_region}-${i}" => r' "$m" && grep -qsE '^[[:space:]]*name[[:space:]]*=.*-[$][{]each[.]key[}]-cp1"$' "$m"; then further=true; fi
  echo "{\"ha\":${ha:-1},\"w\":${w:-0},\"further\":${further}}"
}

# cloudinit_record <id> <dir> <request body> <nodes whose log is kept> — the record of cloudinit-log, one line per node.
# The requested nodes are read from every kept variables document of <id> (kept_vars: one per provider group, each with the
# regions of its own provider), else from <request body> when it is given (never from FIRE_BODY by itself: before a wipe
# that is the body of the next install). Per region, as the module of its provider makes them (log_nodes): the control
# planes (more than 1 only in the first region of a document or body with high availability) and the workers. A log belongs to at most one region, by its node name, between dashes: the <cloud region>-<index> some modules
# put before the -cp<N> of a further region; else the region's code, first right before -cp<N>, then anywhere; else its cloud region, when no
# other region is in it. The longest match wins (ab-c before ab). A log that fits none counts for none, so a control plane
# is then named without a log, never passed over. A control plane without a log is named <region>-cp<N>, a worker, which sends
# none, <region>-w<N>. A node without a log stops no wipe: a machine that never started has none to wait for. Exit 3: the
# record cannot be written.
cloudinit_record() {
  local id="$1" at="${2:-$EVID_DIR}" rec p packs='{}' docs VARS
  kept_vars "$id"; docs=("${VARS[@]}"); [ -s "${docs[0]}" ] || docs=("$3")
  while IFS= read -r p; do
    [ -z "$p" ] || packs="$(jq -c --arg p "$p" --argjson m "$(log_nodes "$p")" '.[$p] = $m' <<<"$packs")"
  done <<<"$(jq -r '[.provider, .regions[]?.provider] | map(strings | select(test("^[a-z0-9-]+$"))) | unique | .[]' "${docs[@]}" 2>/dev/null)"
  rec="$(jq -rs --arg id "$id" --arg kept "$4" --argjson packs "$packs" '
    def key: ascii_downcase | gsub("[^a-z0-9-]+"; "-") | gsub("^-+|-+$"; "");
    def longest($tag; f): map(select(.[$tag] != "" and f)) | max_by(.[$tag] | length) | .i;
    def owner($r): ("-" + . + "-") as $k | $r
      | longest("secondary"; .secondary as $s | $k | contains("-" + $s + "-cp"))
        // longest("code"; .code as $c | $k | test("-" + $c + "-cp[0-9]+-"))
        // longest("code"; .code as $c | $k | contains("-" + $c + "-"))
        // longest("cloud"; .cloud as $c | ([$r[] | select(.cloud == $c)] | length) == 1 and ($k | contains("-" + $c + "-")));
    [.[] | . as $d | [.regions[]] | if length == 0 then error("no region") else . end
      | to_entries[] | .key as $i | .value
      | ($packs[.provider // $d.provider // ""] // {ha: 1, w: 0, further: false}) as $m
      | (.code // "" | key) as $code | (.cloud_region // .cloudRegion // "" | key) as $cloud | (.worker_count // .workerCount // 0) as $w
      | {code: $code, cloud: $cloud, secondary: (if $i > 0 and $m.further and $cloud != "" then "\($cloud)-\($i)" else "" end),
         name: (if $code != "" then $code elif $cloud != "" then $cloud else "region\($i + 1)" end),
         cp: (if $i == 0 and ($d.ha_enabled // $d.haEnabled // false) then $m.ha else 1 end),
         w: (if $w == 0 then $m.w else $w end)}] | [to_entries[] | .value + {i: .key}] as $r
    | ($kept | split(" ") | map(select(. != ""))) as $keys
    | ($keys | map({k: ., i: owner($r)})) as $owned
    | ($keys[] | "\(.): log kept, \($id)-cloudinit-\(.).log"),
      ($r[] | .name as $n | .i as $i | [$owned[] | select(.i == $i) | .k] as $got
        | [$got[] | capture("-cp(?<n>[0-9]+)(-|$)").n | tonumber] as $nums
        | (([range(1; .cp + 1)] - $nums)[(($got | length) - ($nums | length)):][] | "\($n)-cp\(.): NO LOG of its own: the API holds none of this control plane"),
          (range(1; .w + 1) | "\($n)-w\(.): no log of its own: a worker sends none"))' "${docs[@]}" 2>/dev/null)" || rec=""
  if [ -z "$rec" ]; then
    echo "the nodes requested for ${id} are not known (no variables document or request body with regions): the record names only the nodes that sent a log"
    [ -n "$4" ] || return 0
    rec="$(printf '%s\n' $4 | while read -r node; do echo "${node}: log kept, ${id}-cloudinit-${node}.log"; done)"
  fi
  printf '%s\n' "$rec"
  mkdir -p "$at" && printf '%s\n' "$rec" > "${at}/${id}-cloudinit-nodes.txt" || { echo "CLOUD-INIT LOG NOT MEASURED ${id}: the record cannot be written to ${at}"; return 3; }
}

# capture <id> — keep the variables document (keep_vars; it names the requested nodes), then cloudinit-log <id>, also when
# the document is not kept; exit 1 when it is not, else the exit of cloudinit-log (3: a log is not measured).
capture() {
  local rc=0 kept=0
  keep_vars "$1" || kept=1
  cloudinit_log "$1" || rc=$?
  [ "$kept" = 0 ] || return 1
  return "$rc"
}

# place_vars <JSON stream> <id> — the variables documents of the stream, one per provider group of <id>, to
# ${FLIGHT_DIR}/<id>-vars.json (the first group), <id>-vars.2.json, ...; the stream file goes. Exit 1 when it is no
# stream of JSON objects or has fewer than are kept (what was kept stays), or one cannot be written (then none is kept).
place_vars() {
  local n i out="${FLIGHT_DIR}/${2}-vars"
  n="$(jq -es 'if length > 0 and all(.[]; type == "object") then length else empty end' "$1" 2>/dev/null)" || return 1
  kept_vars "$2"; [ "$n" -ge "${#VARS[@]}" ] && rm -f "$out.json" "$out".[0-9]*.json || return 1
  for ((i = n; i > 1; i--)); do
    ( umask 077; jq -s ".[$((i - 1))]" "$1" > "$out.$i.json" ) || { rm -f "$out".[0-9]*.json; return 1; }
  done
  if [ "$n" = 1 ]; then mv "$1" "$out.json"; return; fi
  ( umask 077; jq -s '.[0]' "$1" > "$out.json" ) || { rm -f "$out.json" "$out".[0-9]*.json; return 1; }
  rm -f "$1"
}

# kept_vars <id> — VARS: every kept variables document of <id>, the first provider group's first.
kept_vars() {
  local f
  VARS=("${FLIGHT_DIR}/${1}-vars.json")
  for f in "${FLIGHT_DIR}/${1}-vars".[0-9]*.json; do [ ! -s "$f" ] || VARS+=("$f"); done
}

# keep_vars <id> — copy the deployment's tofu.auto.tfvars.json, one per provider group (the workdir <id>, then
# <id>~r<n>), out of the mothership catalyst-api Pod to ${FLIGHT_DIR} (place_vars). A wipe that converges deletes the
# tofu workdirs that hold them, and `sweep <id>` reads them. All or none: a group without a readable document, or fewer
# groups than are kept, fails the copy; a failed copy leaves an earlier one in place. Exit 1 when no document of <id> is kept.
keep_vars() {
  local id="$1" apod tmp out="${FLIGHT_DIR}/${1}-vars.json"
  case "$id" in ''|*[!A-Za-z0-9-]*) echo "WARN: '${id}' is not a deployment id; variables document not kept."; return 1 ;; esac
  mkdir -p "$FLIGHT_DIR" && chmod 700 "$FLIGHT_DIR" && tmp="$(mktemp "${FLIGHT_DIR}/.keep.XXXXXX")" || { echo "WARN: cannot write ${FLIGHT_DIR}; variables document not kept."; return 1; }
  apod=$(kubectl -n catalyst get pods -o name 2>/dev/null | grep -m1 catalyst-api | cut -d/ -f2)
  if [ -n "$apod" ] && kubectl -n catalyst exec "$apod" --request-timeout=25s -- sh -c "for r in /var/lib/catalyst/tofu /deps/tofu; do [ -s \$r/${id}/tofu.auto.tfvars.json ] || continue; for d in \$r/${id} \$r/${id}~r*; do [ ! -d \$d ] || cat \$d/tofu.auto.tfvars.json || exit 1; done; exit 0; done; exit 1" > "$tmp" 2>/dev/null \
     && place_vars "$tmp" "$id"; then
    kept_vars "$id"; echo "kept variables document -> ${VARS[*]}"
  else
    rm -f "$tmp"
    if [ -s "$out" ]; then echo "WARN: variables document of ${id} not read whole now; the earlier copy $out stays."
    else echo "WARN: variables document of ${id} not kept; 'sweep ${id}' will report NOT MEASURED and a fire with PREV_ID=${id} will refuse."; return 1; fi
  fi
}

# sweep <id> — FLIGHT CHECKLIST: run scripts/flight-sweep.sh on the kept documents
# (every cloud of the deployment) until it finds nothing in any; the cloud frees quota ~15 min after a wipe, so it lists
# again every SWEEP_INTERVAL s (60) for up to SWEEP_TIMEOUT s (1800). Exit 0: the
# line "SWEEP PASS <id> leftovers=0", the leftover count for the gate input.
# 1: leftovers at the deadline. 2: usage. 3: not measured (no document, no listing).
# The report of the last listing stays at ${FLIGHT_DIR}/<id>-sweep.json: fire reads it.
sweep() {
  local id="${1:-}" vars rc start=$SECONDS timeout="${SWEEP_TIMEOUT:-1800}" interval="${SWEEP_INTERVAL:-60}"
  case "$id" in ''|*[!A-Za-z0-9-]*) echo "usage: $0 sweep <deployment id>"; return 2 ;; esac
  vars="${FLIGHT_DIR}/${id}-vars.json"
  if [ ! -s "$vars" ]; then echo "SWEEP NOT MEASURED ${id}: no kept variables document ${vars} (capture <id> keeps it; wipe runs capture first)"; return 3; fi
  kept_vars "$id"
  while :; do
    bash "${REPO_ROOT}/scripts/flight-sweep.sh" "${VARS[@]}" | tee "${FLIGHT_DIR}/${id}-sweep.json"; rc=${PIPESTATUS[0]}
    case "$rc" in
      0) echo "SWEEP PASS ${id} leftovers=0"; return 0 ;;
      1) if [ $((SECONDS - start + interval)) -ge "$timeout" ]; then echo "SWEEP FAIL ${id}: leftovers remain after $((SECONDS - start))s"; return 1; fi
         echo "leftovers remain; listing again in ${interval}s"; sleep "$interval" ;;
      *) echo "SWEEP NOT MEASURED ${id}: scripts/flight-sweep.sh exit ${rc}"; return 3 ;;
    esac
  done
}

# decommissioned <id> <fqdn> — tells the parent that the released Sovereign <fqdn> is gone, so that its key is free for the
# next one (POST /decommissioned, ADR-0060). wipe calls it after a decommission that ended well; by hand it is for a
# Sovereign that was removed in another way, or whose report was not taken. Send it only when nothing of that Sovereign
# runs any more: the next Sovereign may replace and end the key, and a report cannot be taken back. <fqdn> is the Sovereign
# that is gone (header X-Confirm-Sovereign-FQDN): the parent frees nothing (412) when its record <id> is of another one. A
# repeat changes nothing. Exit 0: the parent counts the key as free. 1: it does not (its answer is printed). 2: usage.
decommissioned() {
  local id="${1:-}" fqdn="${2:-}" ans code
  case "$id" in ''|*[!A-Za-z0-9-]*) echo "usage: $0 decommissioned <deployment id> <fqdn of the Sovereign that is gone>"; return 2 ;; esac
  case "$fqdn" in ''|*[!A-Za-z0-9.-]*) echo "usage: $0 decommissioned <deployment id> <fqdn of the Sovereign that is gone>"; return 2 ;; esac
  ans="$(mktemp)"
  code=$(http -o "$ans" -X POST -H "Authorization: Bearer $(_tok)" -H "Content-Type: application/json" -H "X-Confirm-Sovereign-FQDN: ${fqdn}" -d '{}' "${API}/${id}/decommissioned")
  cat "$ans" 2>/dev/null; echo; rm -f "$ans"
  if [ "$code" = 200 ]; then echo "KEY FREED ${id}: the parent counts its cloud key as free"; return 0; fi
  echo "!! KEY NOT FREED ${id}: HTTP ${code}: the parent still counts its cloud key as taken"; return 1
}

# wipe <id> [fqdn] — DEBUG-BEFORE-WIPE: capture first, ALWAYS, then wipe.
# A Sovereign that has been handed over is wiped only with its FQDN as the
# second argument, sent as header X-Confirm-Sovereign-FQDN; without it the
# API answers 412 {"error":"confirm-fqdn-required"} and destroys nothing.
# Exit 0: the API took the wipe (HTTP 202); `wipe-result <id>` then waits for its end. 1: nothing was wiped: the
# cloud-init log of a node is neither kept nor answered as none (cloudinit-log; the POST is never sent), or the API did not answer
# 202 and the deployment, read as wipe-result reads it, stands as it was. 4: the API did not answer 202 (no answer, or
# a gateway's 502 or 504 after the API took it), yet the deployment is wiping or wiped: the wipe was taken. 3: not
# measured: no 202, and the state of the deployment cannot be read. 2: usage.
# A released Sovereign (409 {"error":"released"}: its parent holds no credential of it) is destroyed by its owner, here
# on the owner's machine: sovereign-ops decommission (SOVEREIGN_OPS, default on the PATH) with the flags after the fqdn
# (the offline key backup, the bucket, the module, the inputs; docs/RUNBOOKS.md) and --confirm-fqdn <fqdn> LAST, as the
# last value of a flag wins and a --confirm-fqdn among the flags must not name another Sovereign. It runs only when the
# parent's record <id> is of the Sovereign <fqdn>; of another one, or not to be read, is exit 1. 5: it destroyed
# every state of the bucket, and the parent took the report of it (decommissioned); wipe-result does not apply, the
# parent records no wipe of it. 6: it refused or stopped (above), and the parent is told nothing. 7: it destroyed every
# state, but the parent did not take the report: its cloud key stays taken until `decommissioned <id> <fqdn>` ends with 0.
# A wipe without a kept variables document still goes on (a teardown by hand), with the warning that its sweep
# and a fire after it will refuse; a flight keeps the document before the wipe (`preflight`) and stops without it.
wipe() {
  local id="${1:-}" fqdn="${2:-}" code c st out
  case "$id" in ''|*[!A-Za-z0-9-]*) echo "usage: $0 wipe <deployment id> [fqdn [decommission flags]]"; return 2 ;; esac
  echo "== capture-before-wipe (founder rule 2026-06-08) =="
  keep_vars "$id" || echo "WARN: no variables document of ${id} is kept: 'sweep ${id}' and a fire with PREV_ID=${id} will refuse."
  cloudinit_log "$id" || { echo "!! WIPE NOT SENT ${id}: a cloud-init log of it is neither kept nor answered as none (above): debug before wipe; nothing was wiped"; return 1; }
  echo "== wiping $id =="; mkdir -p "$FLIGHT_DIR"
  code=$(http -o "${FLIGHT_DIR}/${id}-wipe.json" -X POST -H "Authorization: Bearer $(_tok)" -H "Content-Type: application/json" -H "X-Confirm-Sovereign-FQDN: ${fqdn}" -d '{}' "${API}/${id}/wipe")
  cat "${FLIGHT_DIR}/${id}-wipe.json" 2>/dev/null; echo
  if [ "$code" = 202 ]; then echo "wipe submitted: $id"; return 0; fi
  if [ "$code" = 409 ] && [ "$(jq -r '.error // ""' "${FLIGHT_DIR}/${id}-wipe.json" 2>/dev/null)" = released ]; then
    # The parent answers `released` whatever FQDN the wipe names. The id and the FQDN must be of one Sovereign before
    # anything is destroyed: the flags alone say what the decommission destroys, and the report is about the id.
    out="$(mktemp)"; c=$(get "/${id}" "$out"); st=""
    [ "$c" = 200 ] && st="$(jq -r '.sovereignFQDN // ""' "$out" 2>/dev/null)"; rm -f "$out"
    if [ -z "$st" ]; then echo "!! DECOMMISSION NOT STARTED ${id}: the parent's record of it names no Sovereign (HTTP ${c}): nothing was destroyed"; return 1; fi
    if [ "${st,,}" != "${fqdn,,}" ]; then echo "!! DECOMMISSION NOT STARTED ${id}: it is the Sovereign ${st}, not '${fqdn}': nothing was destroyed"; return 1; fi
    echo "== ${id} is released: the owner's decommission =="
    if "${SOVEREIGN_OPS:-sovereign-ops}" decommission "${@:3}" --confirm-fqdn "$fqdn"; then
      echo "DECOMMISSIONED ${id}"; decommissioned "$id" "$fqdn" && return 5
      echo "!! ${id} is destroyed; repeat the report alone: $0 decommissioned ${id} ${fqdn}"; return 7
    fi
    echo "!! DECOMMISSION NOT DONE ${id}: sovereign-ops names where it stopped (above)"; return 6
  fi
  # No 202 is not "nothing wiped": the API may have taken the wipe behind a gateway that answered late. Read the state.
  out="$(mktemp)"; c=$(get "/${id}" "$out"); st=""
  [ "$c" = 200 ] && st="$(jq -r '.status // ""' "$out" 2>/dev/null)"; rm -f "$out"
  case "$c:$st" in
    200:wiping|200:wiped|410:*) echo "!! WIPE ANSWER LOST ${id}: HTTP ${code}, but ${id} is ${st:-gone (HTTP 410)}: the wipe was taken"; return 4 ;;
    200:?*) echo "!! WIPE REFUSED ${id}: HTTP ${code}, and ${id} is ${st} as before: nothing was wiped"; return 1 ;;
    *) echo "!! WIPE NOT MEASURED ${id}: HTTP ${code}, and the state of ${id} cannot be read (HTTP ${c}): it may be wiping"; return 3 ;;
  esac
}

# wipe-result <id> — waits for the end of the wipe of <id>, reading it every WIPE_INTERVAL s (30) for up to
# WIPE_TIMEOUT s (3600). Exit 0: status wiped, HTTP 410, or 404 once wiping was read. 1: another status once wiping
# was read, or for longer than WIPE_GRACE s (300) after the start before it (the API may answer 202 before it
# records wiping), or still wiping at the deadline. 2: usage. 3: not measured (no answer, no access, 404 before wiping).
wipe_result() {
  local id="${1:-}" start=$SECONDS seen="" code st out
  case "$id" in ''|*[!A-Za-z0-9-]*) echo "usage: $0 wipe-result <deployment id>"; return 2 ;; esac
  out="$(mktemp)"
  while :; do
    code=$(get "/${id}" "$out"); st=""
    [ "$code" = 200 ] && st="$(jq -r '.status // ""' "$out" 2>/dev/null)"
    case "$code:$st" in
      200:wiped) echo "WIPE DONE ${id}: $(jq -c '.lastWipeReport' "$out")"; rm -f "$out"; return 0 ;;
      410:*) echo "WIPE DONE ${id}: HTTP 410"; rm -f "$out"; return 0 ;;
      404:*) rm -f "$out"; if [ -n "$seen" ]; then echo "WIPE DONE ${id}: the record is gone"; return 0; fi
             echo "WIPE NOT MEASURED ${id}: HTTP 404 before the status wiping was read"; return 3 ;;
      200:wiping) seen=1 ;;
      401:*|403:*) rm -f "$out"; echo "WIPE NOT MEASURED ${id}: HTTP ${code}"; return 3 ;;
      200:*) if [ -n "$seen" ] || [ $((SECONDS - start)) -ge "${WIPE_GRACE:-300}" ]; then
               rm -f "$out"; echo "WIPE FAIL ${id}: status ${st:-none}, not wiping or wiped"; return 1; fi
             echo "status ${st:-none} after $((SECONDS - start))s: the wipe is not recorded yet" ;;
    esac
    if [ $((SECONDS - start)) -ge "${WIPE_TIMEOUT:-3600}" ]; then
      rm -f "$out"; if [ -z "$seen" ]; then echo "WIPE NOT MEASURED ${id}: HTTP ${code}"; return 3; fi
      echo "WIPE FAIL ${id}: still wiping after $((SECONDS - start))s"; return 1
    fi
    sleep "${WIPE_INTERVAL:-30}"
  done
}

# wait-ready <id> — every READY_INTERVAL s (60) for up to READY_TIMEOUT s (14400). Exit 0: status ready. 1: failed,
# partial-failure, wiping, wiped, 404, 410, or not ready at the deadline. 2: usage. 3: no access, never answered.
wait_ready() {
  local id="${1:-}" start=$SECONDS code st out last=""
  case "$id" in ''|*[!A-Za-z0-9-]*) echo "usage: $0 wait-ready <deployment id>"; return 2 ;; esac
  out="$(mktemp)"
  while :; do
    code=$(get "/${id}" "$out"); st=""
    [ "$code" = 200 ] && st="$(jq -r '.status // ""' "$out" 2>/dev/null)"
    case "$code:$st" in
      200:ready) rm -f "$out"; echo "READY ${id}"; return 0 ;;
      200:failed|200:partial-failure|200:wiping|200:wiped|404:*|410:*)
        echo "NOT READY ${id}: HTTP ${code} status ${st:-none} $(jq -c '.error // empty' "$out" 2>/dev/null)"; rm -f "$out"; return 1 ;;
      401:*|403:*) rm -f "$out"; echo "READY NOT MEASURED ${id}: HTTP ${code}"; return 3 ;;
      200:*) [ "$st" = "$last" ] || echo "status ${st} after $((SECONDS - start))s"; last="$st" ;;
    esac
    if [ $((SECONDS - start)) -ge "${READY_TIMEOUT:-14400}" ]; then
      rm -f "$out"; if [ -z "$last" ]; then echo "READY NOT MEASURED ${id}: HTTP ${code}"; return 3; fi
      echo "NOT READY ${id}: status ${last} after $((SECONDS - start))s"; return 1
    fi
    sleep "${READY_INTERVAL:-60}"
  done
}

# standing — the live deployments of the owner, one line each: <id> <status> <fqdn> <startedAt>. Live is
# every status but wiped, deleted, failed and gone, as check 2 of scripts/prov-preflight.sh counts them.
# Exit 3 when the list cannot be read.
standing() {
  local out code
  out="$(mktemp)"; code=$(get "" "$out")
  if [ "$code" != 200 ] || ! jq -r '(if type == "array" then . else (.deployments // .items // []) end)[]
      | select((.status // "") as $s | ["", "wiped", "deleted", "failed", "gone"] | index($s) | not)
      | "\(.id) \(.status) \(.sovereignFQDN // "-") \(.startedAt // "-")"' "$out"; then
    rm -f "$out"; echo "STANDING NOT MEASURED: HTTP ${code}" >&2; return 3
  fi
  rm -f "$out"
}

# target flight|resume <id> — the deployment a flight wipes, or the wiped one a resume continues from, checked on the
# owner's list; prints "<id> <fqdn> <startedAt>". flight: <id> is the one live deployment (live as `standing` counts
# them), or, when none is live, a failed deployment that is the newest of its FQDN (a failed install, which the next
# flight replaces). resume: no deployment but <id> is live, and <id> is wiping or wiped (a wipe that has not ended counts
# for no live deployment: the resume waits for its end) and the newest of its FQDN (nothing was fired after its wipe).
# Exit 1 when not, with the reason; 2: usage; 3 when the list cannot be read.
target() {
  local mode="${1:-}" id="${2:-}" out code v
  case "$mode:$id" in flight:*|resume:*) ;; *) echo "usage: $0 target flight|resume <deployment id>"; return 2 ;; esac
  case "$id" in ''|*[!A-Za-z0-9-]*) echo "usage: $0 target flight|resume <deployment id>"; return 2 ;; esac
  out="$(mktemp)"; code=$(get "" "$out")
  v="$(jq -er --arg id "$id" --arg mode "$mode" '
    (if type == "array" then . elif (.deployments | type) == "array" then .deployments else error("no list") end) as $all
    | [$all[] | select((.status // "") as $s | ["", "wiped", "deleted", "failed", "gone"] | index($s) | not)] as $live
    | ([$all[] | select(.id == $id)] | first) as $me
    | if $me == null then "no \($id) is not in the list of the mothership"
      else ([$all[] | select(.sovereignFQDN == $me.sovereignFQDN) | .startedAt // ""] | max) as $newest
      | "\($id) \($me.sovereignFQDN // "-") \($me.startedAt // "-")" as $line
      | if $mode == "flight" then
          if ($live | length) == 1 and $live[0].id == $id then "ok \($line)"
          elif ($live | length) == 0 and $me.status == "failed" and $me.startedAt == $newest then "ok \($line)"
          elif ($live | length) == 0 then "no \($id) is \($me.status // "of no status"), not live, and not the newest failed deployment of its FQDN"
          else "no the mothership lists \($live | length) live deployments: \([$live[].id] | join(" ")); \($id) must be the one live deployment" end
        elif ([$live[] | select(.id != $id)] | length) != 0 then "no a resume fires into no live deployment, and the mothership lists \([$live[] | select(.id != $id) | .id] | join(" "))"
        elif (["wiping", "wiped"] | index($me.status // "")) == null then "no \($id) is \($me.status // "of no status"), not wiping or wiped"
        elif $me.startedAt != $newest then "no a deployment of \($me.sovereignFQDN) was started after \($id): its flight is not the last"
        else "ok \($line)" end end' "$out" 2>/dev/null)"
  rm -f "$out"
  if [ "$code" != 200 ] || [ -z "$v" ]; then echo "TARGET NOT MEASURED ${id}: HTTP ${code}, or the list cannot be read"; return 3; fi
  case "$v" in ok\ *) echo "${v#ok }" ;; *) echo "TARGET REFUSED: ${v#no }"; return 1 ;; esac
}

# record [<deployment id>] — the fresh installation of <id> (default: the standing deployment, the one live deployment of
# the owner's list as `standing` prints it; the weekly run names none) in the records docs/ledger/acceptance/*.json;
# prints "<candidate id> <commit> <created> <installs>", where
# <installs> counts the deployments in a row, ordered by their first fresh record and ending with <id>, whose fresh
# record names that commit: the flights of one candidate in a row. A partial record (it has a part) is no record.
# "- - - 0" when no fresh record names <id>.
# Exit 3 when the records cannot be read, or, without an id, the list cannot be read or names not one live deployment.
record() {
  local dep="${1:-}" dir="${REPO_ROOT}/docs/ledger/acceptance" s n
  case "$dep" in *[!A-Za-z0-9-]*) echo "usage: $0 record [<deployment id>]" >&2; return 2 ;; esac
  if [ -z "$dep" ]; then
    s="$(standing)" || { echo "RECORDS NOT MEASURED: the standing deployment cannot be read on the owner's list" >&2; return 3; }
    n="$(grep -c . <<< "$s")"
    [ "$n" = 1 ] || { echo "RECORDS NOT MEASURED: the owner's list names ${n} live deployments, not the one standing deployment" >&2; return 3; }
    dep="${s%% *}"
  fi
  set -- "$dir"/*.json; [ -e "$1" ] || { echo "RECORDS NOT MEASURED: no record in ${dir}" >&2; return 3; }
  jq -ers --arg dep "$dep" '
    ([.[] | select(has("part") | not) | select((.deployment_id | strings) and (.started_at | strings))] | sort_by(.started_at)) as $all
    | [$all[] | select(.provision.fresh == true)] as $fresh
    | ([$fresh[] | select(.deployment_id == $dep)] | first) as $b
    | if $b == null then "- - - 0"
      else ($fresh | group_by(.deployment_id) | map(first) | sort_by(.started_at)) as $deps
      | ([$deps[].deployment_id] | index($dep)) as $i
      | (reduce ($deps[:($i + 1)] | reverse)[] as $x ({n: 0, stop: false};
          if .stop then . elif $x.candidate.commit == $b.candidate.commit then .n += 1 else .stop = true end)) as $run
      | "\($b.candidate.id // "-") \($b.candidate.commit // "-") \($b.provision.created_at // "-") \($run.n)" end' "$@" 2>/dev/null \
    || { echo "RECORDS NOT MEASURED: the records in ${dir} cannot be read" >&2; return 3; }
}

# kubeconfig <id> a|b — prints the kubeconfig of the region of <id> that starts as Primary (a, the first
# region of the request) or as Standby (b, the second). The request is the body file FIRE_BODY when it is set (the
# one the flight wrote and fired), else the body of FIRE_REQUEST. Exit 3 when the API serves none.
kubeconfig() {
  local id="${1:-}" which="${2:-}" q="" r out code
  case "$id:$which" in *[!A-Za-z0-9:-]*|:*|*:) echo "usage: $0 kubeconfig <deployment id> a|b" >&2; return 2 ;; esac
  case "$which" in a) ;;
    b) if [ -n "${FIRE_BODY:-}" ]; then r="$(jq -er '.regions[1].cloudRegion | strings' "$FIRE_BODY" 2>/dev/null)"
       else r="$(request_body x omani.works | jq -er '.regions[1].cloudRegion | strings' 2>/dev/null)"; fi
       [ -n "$r" ] || { echo "KUBECONFIG NOT MEASURED ${id} b: the request names no second region" >&2; return 3; }
       q="?region=${r}" ;;
    *) echo "usage: $0 kubeconfig <deployment id> a|b" >&2; return 2 ;; esac
  out="$(umask 077; mktemp)"; code=$(get "/${id}/kubeconfig${q}" "$out")
  if [ "$code" != 200 ] || ! grep -q 'server:' "$out"; then rm -f "$out"; echo "KUBECONFIG NOT MEASURED ${id} ${which}: HTTP ${code}" >&2; return 3; fi
  cat "$out"; rm -f "$out"
}

# kubeconfig-match <id> <file a> <file b> — exit 0 when both name the API server and certificate authority of
# the regions of <id> (the gate's ACCEPTANCE_KUBECONFIG_A and _B); 1 when one does not; 3 when unreadable.
kubeconfig_match() {
  local id="${1:-}" w f got want bad=0
  [ "$#" = 3 ] || { echo "usage: $0 kubeconfig-match <deployment id> <file a> <file b>"; return 2; }
  for w in a b; do
    if [ "$w" = a ]; then f="$2"; else f="$3"; fi
    want="$(kubeconfig "$id" "$w" | grep -E '^[[:space:]]*(server|certificate-authority-data):' | tr -d '[:space:]')"
    [ -n "$want" ] || { echo "KUBECONFIG NOT MEASURED ${id} ${w}"; return 3; }
    got="$(grep -E '^[[:space:]]*(server|certificate-authority-data):' "$f" 2>/dev/null | tr -d '[:space:]')"
    if [ "$got" = "$want" ]; then echo "KUBECONFIG ${w} names the region of ${id}"
    else echo "KUBECONFIG ${w} does NOT name the region of ${id}: set it to the output of '$0 kubeconfig ${id} ${w}'"; bad=1; fi
  done
  return "$bad"
}

# certs <body file> — the certificate budget of a fresh install of the body's FQDN: it issues one certificate per region
# of the body, for one name set, and the certificate authority allows 5 for one name set in 7 days. Every deployment of
# the owner's list with that FQDN started less than 7 days and 6 hours ago (the time an install takes to issue them) issued
# as many; one whose startedAt cannot be read counts. Exit 0 when the issued ones and this install's fit in 5; 1 when not;
# 2: usage; 3: the list cannot be read. A deployment whose record was deleted from the mothership is not counted.
certs() {
  local f="${1:-}" fqdn per out code n now="${RULES_NOW:-$(date -u +%s)}"
  fqdn="$(jq -er '.sovereignFQDN | strings | select(test("^[a-z0-9][a-z0-9.-]+$"))' "$f" 2>/dev/null)" \
    && per="$(jq -er '.regions | length | select(. > 0)' "$f" 2>/dev/null)" || { echo "usage: $0 certs <body file with sovereignFQDN and regions>"; return 2; }
  out="$(mktemp)"; code=$(get "" "$out")
  n="$(jq -er --arg f "$fqdn" --argjson now "$now" '
    (if type == "array" then . elif (.deployments | type) == "array" then .deployments else error("no list") end)
    | [.[] | select((.sovereignFQDN // "" | ascii_downcase) == $f)
        | ((.startedAt // "") | sub("[.][0-9]+"; "") | try fromdateiso8601 catch null) as $t
        | select($t == null or $t > $now - 626400)] | length' "$out" 2>/dev/null)"
  rm -f "$out"
  if [ "$code" != 200 ] || ! [[ "$n" =~ ^[0-9]+$ ]]; then echo "CERTIFICATES NOT MEASURED ${fqdn}: HTTP ${code}, or the list cannot be read"; return 3; fi
  if [ $((per * (n + 1))) -le 5 ]; then
    echo "certificates of ${fqdn}: ${n} installs in the last 7 days issued $((per * n)); this one issues ${per}, $((per * (n + 1))) of 5"
  else echo "CERTIFICATES ${fqdn}: ${n} installs in the last 7 days issued $((per * n)) of 5; this one needs ${per} more: no flight"; return 1; fi
}

# fire <subdomain> [pool] — a clean sweep of PREV_ID, the pre-flight gate, then the create
# call.
# QATEST / FIRECUT env vars parameterize qaTestEnabled / fireCutoverOnHandover
# (defaults false/true = the North-Star combo). #5119: these MUST reach the
# POST body — the script used to echo them in the preflight banner while the
# body omitted both, so the server default (fireCutoverOnHandover=false)
# silently disarmed the zero-touch cutover on every fire (hw256: chain sat
# dormant, child logged 'operator-gated Sovereign', fired via RT-10 instead).
# GITOPS_BRANCH (default empty) names the Git ref the new Sovereign follows:
# "main", or a release-candidate ref rc/<id>. When it is set, the POST body
# carries it as gitopsBranch; when it is empty, the body has no such key.
# FIRE_REQUEST (default empty), a JSON object, replaces or adds keys of the body (release-flight.yaml passes its
# TRAIN_PROVISION_REQUEST); the pre-flight gets qaTestEnabled and fireCutoverOnHandover from the final body.
# FIRE_BODY (default empty), a body file, is fired as it is in place of a body built here (body_of): the body a
# flight built, checked and stored before its wipe.
# Prints PREFLIGHT=<value>, LEFTOVERS=<count of the last sweep> and, on HTTP 201, DEPLOYMENT_ID=<id>.
fire() {
  local sub="$1" pool="${2:-omani.works}" body qatest firecut log pf left out code id
  # FLIGHT CHECKLIST: PREV_ID names the deployment the last wipe removed; its
  # sweep must be clean. One listing, no waiting; fail-closed.
  if ! SWEEP_TIMEOUT=0 sweep "${PREV_ID:-}"; then
    echo "!! NO CLEAN SWEEP — fire ABORTED: set PREV_ID to the last wiped deployment and run '$0 sweep <that id>' until it prints SWEEP PASS"; return 1
  fi
  body="$(body_of "$sub" "$pool")" || { echo "!! the request body is refused (above) — fire ABORTED"; return 1; }
  qatest="$(jq -r '.qaTestEnabled' <<<"$body")"; firecut="$(jq -r '.fireCutoverOnHandover' <<<"$body")"
  # MANDATORY pre-flight gate (docs/PROTOCOL.md §5; founder mandate 2026-06-30:
  # never fire blind). Fail-closed, no bypass.
  log="${FLIGHT_DIR}/${PREV_ID}-preflight.log"
  if ! preflight_run "$sub" "$pool" "$body" "$log"; then
    echo "!! PRE-FLIGHT FAIL — fire ABORTED (fix the ❌ items; never fire blind. ONE environment at a time: completely wipe the existing env FIRST — #5111)"; return 1
  fi
  pf="$(bash "${REPO_ROOT}/scripts/flight-sweep.sh" -value "${FLIGHT_DIR}/${PREV_ID}-sweep.json" -log "$log" -at "$(date -u +%Y-%m-%dT%H:%M:%SZ)")" \
    && left="$(jq -er '([.clouds[].leftoverCount] | add) + (.dns_records.leftovers | length) | numbers' "${FLIGHT_DIR}/${PREV_ID}-sweep.json")" \
    || { echo "!! the pre-flight numbers or the leftover count cannot be read from the last sweep report — fire ABORTED"; return 1; }
  echo "PREFLIGHT=${pf}"
  echo "LEFTOVERS=${left}"
  echo "== firing ${sub}.${pool} ($(jq -r '[.regions[] | "\(.cloudRegion) CP=\(.controlPlaneSize) worker=\(.workerSize)x\(.workerCount // 0)"] | join("; ")' <<<"$body") sharedPG=$(jq -r '.enableSharedPostgres' <<<"$body") qaTest=${qatest} fireCutover=${firecut} gitopsBranch=$(jq -r '.gitopsBranch // "server default"' <<<"$body")) =="
  out="$(mktemp)"
  code=$(http -o "$out" -X POST -H "Authorization: Bearer $(_tok)" -H "Content-Type: application/json" -d "$body" "${API}")
  cat "$out"; echo
  id="$(jq -r '.id // empty' "$out" 2>/dev/null)"; rm -f "$out"
  if [ "$code" != 201 ] || [ -z "$id" ]; then echo "!! FIRE REFUSED: HTTP ${code}"; return 1; fi
  echo "DEPLOYMENT_ID=${id}"
}

# request_body <subdomain> <pool> — the POST body of a fire, one line of JSON; the
# keys of FIRE_REQUEST replace or add keys, each of its regions those of the region of the same place.
# Exit 1 when FIRE_REQUEST is no JSON object, or names a region that is no object.
request_body() {
  local sub="$1" pool="$2" pub base extra="${FIRE_REQUEST:-}"
  # The node key: sshPublicKey of FIRE_REQUEST, else TRAIN_SSH_PUBLIC_KEY, else a key of the bastion user (a run there).
  pub="${TRAIN_SSH_PUBLIC_KEY:-}"; [ -n "$pub" ] || pub=$(cat /home/openova/.ssh/*.pub 2>/dev/null | grep -E "^ssh-" | head -1)
  # SHARED_PG drives the ADR-0010 reusable shared-Postgres model (#3188 ->
  # SOVEREIGN_ENABLE_SHARED_PG, fire-body wired in #3275). Default TRUE (#5099):
  # the platform canon is default-true everywhere else — provisioner Request
  # (deployments.go CreateDeployment pre-decode default, Refs #3370) and tofu
  # var enable_shared_pg (variables.tf default "true") — because the shared
  # trio (slots 16a/16c/16d) is founder North-Star-2 AND the only path that
  # self-registers the 3 shared-pg Application CRs on a fresh prov. This script
  # used to default SHARED_PG=false and stamp an EXPLICIT
  # `"enableSharedPostgres": false` into the POST body, which (by the
  # pointer-bool-emulation contract) OVERRIDES the server's default-true — on
  # hw255 that cascaded to SOVEREIGN_ENABLE_SHARED_PG="false" -> the slot-16a/
  # 16c/16d master gate off -> 3 HRs Ready over ZERO rendered resources (no
  # shared-pg Cluster, no Application CRs, ns shared-data empty; 5 Application
  # CRs where prior envs had 8). Set SHARED_PG=false explicitly for the
  # dedicated-per-consumer-cluster path.
  #
  # Node sizing is overridable per-fire (#3952 capacity verdict, 2026-06-20): the
  # default m7n.xlarge.8 x3 worker tier runs ~99% CPU once the full #3642 vc-mgmt
  # stack + 4 catalyst controllers + marketplace/billing/org-pg schedule, chronically
  # blocking pods on 'Insufficient cpu' (no Huawei autoscaler). For a real convergence
  # re-prov pass WORKER_COUNT=5 (stays on the PROVEN m7n.xlarge.8 flavor -> 20 vCPU/
  # region, absorbs the blocked worker-scheduled pods). Do NOT raise WORKER_SIZE to an
  # unverified flavor (e.g. m7n.2xlarge.8): me-east-215a flavor pools are finicky (hw30
  # RCA 2026-05-27 — s7n.large.4 exhausted -> Ecs.0219 No-valid-host, 11 wasted debug
  # waves). Only m7n.large.8 (CP) and m7n.xlarge.8 (worker) are verified-ACTIVE; verify
  # any other flavor via direct HCS API (sub_jobs[0].error_code) BEFORE firing.
  base=$(SUB="$sub" POOL="$pool" PUB="$pub" SHARED_PG="${SHARED_PG:-true}" QATEST="${QATEST:-false}" FIRECUT="${FIRECUT:-true}" \
    CP_SIZE="${CP_SIZE:-m7n.large.8}" WORKER_SIZE="${WORKER_SIZE:-m7n.xlarge.8}" WORKER_COUNT="${WORKER_COUNT:-3}" \
    python3 -c 'import json,os;s=os.environ["SUB"];p=os.environ["POOL"];c=os.environ["CP_SIZE"];w=os.environ["WORKER_SIZE"];wc=int(os.environ["WORKER_COUNT"]);print(json.dumps({"orgName":"Omantel","orgEmail":os.environ["SOVEREIGN_OWNER_EMAIL"],"provider":"huawei","sovereignDomainMode":"pool","sovereignPoolDomain":p,"sovereignSubdomain":s,"sovereignFQDN":s+"."+p,"sshPublicKey":os.environ["PUB"],"enableSharedPostgres":os.environ.get("SHARED_PG")=="true","qaTestEnabled":os.environ.get("QATEST")=="true","fireCutoverOnHandover":os.environ.get("FIRECUT")=="true","cloudCredentialShared":True,"regions":[{"provider":"huawei","cloudRegion":"me-east-215-a","controlPlaneSize":c,"workerSize":w,"workerCount":wc},{"provider":"huawei","cloudRegion":"me-east-215-b","controlPlaneSize":c,"workerSize":w,"workerCount":wc}],**({"gitopsBranch":os.environ["GITOPS_BRANCH"]} if os.environ.get("GITOPS_BRANCH") else {})}))')
  [ -n "$extra" ] || extra='{}'
  # The regions of FIRE_REQUEST, when it names them, are the list of the body, and each replaces or adds keys of the region
  # of the same place in the body built here: {"regions":[{"workerCount":5},{"workerCount":5}]} sets the workers only.
  jq -cn --argjson a "$base" --argjson b "$extra" 'if ($b | type) != "object" then error("not an object")
    elif ($b | has("regions")) and ($b.regions | type) == "array" then $a + $b + {regions: [$b.regions | to_entries[] | ($a.regions[.key] // {}) + .value]}
    else $a + $b end' 2>/dev/null || return 1
}

# request-body <subdomain> [pool] — the body of the fire, checked: prints it, or exit 1 naming each field that
# Request.Validate (products/catalyst/bootstrap/api/internal/provisioner/provisioner.go) refuses when empty.
body_checked() {
  local body
  body="$(request_body "$1" "${2:-omani.works}")" || { echo "REQUEST BODY REFUSED: FIRE_REQUEST is no JSON object" >&2; return 1; }
  body_valid "$body"
}

# body_of <subdomain> <pool> — the body of a fire: the file FIRE_BODY when it is set (it must name <subdomain>.<pool>),
# else the body built here (request_body); prints it when body_valid passes, else exit 1.
body_of() {
  local body
  [ -n "${FIRE_BODY:-}" ] || { body_checked "$1" "$2"; return; }
  body="$(jq -ce 'select(type == "object")' "$FIRE_BODY" 2>/dev/null)" || { echo "REQUEST BODY REFUSED: ${FIRE_BODY} is no JSON object" >&2; return 1; }
  [ "$(jq -r '.sovereignFQDN // ""' <<<"$body")" = "${1}.${2}" ] || { echo "REQUEST BODY REFUSED: ${FIRE_BODY} does not name ${1}.${2}" >&2; return 1; }
  body_valid "$body"
}

# body_valid <body> — prints <body> when no field that Request.Validate refuses when empty is empty; else exit 1 naming each.
body_valid() {
  local body="$1" miss
  miss="$(jq -r 'def blank: (. // "" | tostring | test("^\\s*$")); (.regions // []) as $rs
    | (["orgName", "orgEmail", "sshPublicKey", "sovereignFQDN"][] as $k | select(.[$k] | blank) | $k),
      (if $rs == [] then "regions" else empty end),
      ($rs[] as $r | ["provider", "cloudRegion", "controlPlaneSize"][] as $k | select($r[$k] | blank) | "regions[].\($k)"),
      ($rs[] | select((.workerCount // 0) > 0 and (.workerSize | blank)) | "regions[].workerSize"),
      ($rs[] | select((.workerCount // 0) < 0) | "regions[].workerCount")' <<<"$body" | sort -u | paste -sd, -)" \
    || { echo "REQUEST BODY REFUSED: the body cannot be read" >&2; return 1; }
  [ -z "$miss" ] || { echo "REQUEST BODY REFUSED: empty ${miss} (the API answers HTTP 400)" >&2; return 1; }
  printf '%s\n' "$body"
}

# preflight_run <subdomain> <pool> <body> <log> — scripts/prov-preflight.sh with the flags of <body>, its output kept
# in <log>. Its HW_TFVARS is exactly the variables document kept of PREV_ID, never another deployment's: exit 1,
# with no check run, when that document is not kept.
preflight_run() {
  local vars="${FLIGHT_DIR}/${PREV_ID:-}-vars.json"
  case "${PREV_ID:-}" in ''|*[!A-Za-z0-9-]*) vars="" ;; esac
  if [ -z "$vars" ] || [ ! -s "$vars" ]; then echo "!! PRE-FLIGHT NOT RUN: no variables document of PREV_ID=${PREV_ID:-} is kept (${vars:-no id}); no other document is used"; return 1; fi
  echo "== MANDATORY prov-preflight gate (docs/PROTOCOL.md §5) =="
  # The banner MUST echo the SAME values the body carries (#5119: echo-vs-body drift hid the disarmed cutover).
  HW_TFVARS="$vars" BEARER="$(_tok)" bash "${REPO_ROOT}/scripts/prov-preflight.sh" "${1}.${2}" "auto-${1}" "$(jq -r '.qaTestEnabled' <<<"$3")" "$(jq -r '.fireCutoverOnHandover' <<<"$3")" | tee "$4"
  return "${PIPESTATUS[0]}"
}

# tools <command...> — exit 1, naming each, when a command the later steps call is not on the PATH, or when no owner
# token can be signed (python3 with jwt, and the key CATALYST_MOTHERSHIP_KEY).
tools() {
  local t miss=""
  for t in "$@"; do command -v "$t" > /dev/null 2>&1 || miss="${miss} ${t}"; done
  [ -z "$miss" ] || { echo "TOOLS MISSING:${miss}"; return 1; }
  [ -n "$(_tok 2>/dev/null)" ] || { echo "TOOLS: no owner token can be signed with ${KEY}"; return 1; }
}

# preflight <subdomain> [pool] — before the wipe of PREV_ID, every check of the fire that needs no wiped state, in this
# order, each refusing before anything is wiped: the tools the later steps call (tools); the body (body_of: in a flight
# the file FIRE_BODY it stores before the wipe and fires after it); the variables documents of PREV_ID kept (keep_vars:
# the sweep and the fire need them); one listing of scripts/flight-sweep.sh with them, which must list the live deployment
# (exit 1: the cloud API and the document's credentials answer; exit 0 lists nothing of a live deployment, so a sweep
# after the wipe would prove nothing); that report read as the fire reads it, and the headroom of each cloud after the
# wipe (scripts/flight-sweep.sh -headroom); the checks of scripts/prov-preflight.sh that need no wiped state (PREFLIGHT_BEFORE_WIPE=1) on that
# document. Exit 0: the flight may wipe; 1: refused; 2: usage; 3: not measured.
preflight() {
  local body vars rep rc
  case "${PREV_ID:-}" in ''|*[!A-Za-z0-9-]*) echo "usage: PREV_ID=<the id to wipe> $0 preflight <subdomain> [pool]"; return 2 ;; esac
  tools jq curl kubectl gh go git openssl sha256sum python3 || { echo "!! PRE-FLIGHT (before the wipe) FAIL — nothing wiped, no flight"; return 1; }
  body="$(body_of "${1:-}" "${2:-omani.works}")" || return 1
  vars="${FLIGHT_DIR}/${PREV_ID}-vars.json"; rep="${FLIGHT_DIR}/${PREV_ID}-sweep-before-wipe.json"
  keep_vars "$PREV_ID" || { echo "!! PRE-FLIGHT (before the wipe) NOT MEASURED: the variables document of ${PREV_ID} is not kept (${vars}) — nothing wiped, no flight"; return 3; }
  kept_vars "$PREV_ID"
  bash "${REPO_ROOT}/scripts/flight-sweep.sh" "${VARS[@]}" > "$rep"; rc=$?
  case "$rc" in
    1) echo "the cloud listing with the kept document lists the live deployment ${PREV_ID}" ;;
    0) echo "!! PRE-FLIGHT (before the wipe) NOT MEASURED: the cloud listing lists nothing of the live deployment ${PREV_ID}, so a sweep after the wipe would prove nothing — nothing wiped, no flight"; return 3 ;;
    *) echo "!! PRE-FLIGHT (before the wipe) NOT MEASURED: scripts/flight-sweep.sh exit ${rc} on ${vars} — nothing wiped, no flight"; return 3 ;;
  esac
  bash "${REPO_ROOT}/scripts/flight-sweep.sh" -headroom "$rep"; rc=$?
  case "$rc" in
    0) ;;
    1) echo "!! PRE-FLIGHT (before the wipe) FAIL: the cloud's headroom after the wipe (above) — nothing wiped, no flight"; return 1 ;;
    *) echo "!! PRE-FLIGHT (before the wipe) NOT MEASURED: the report ${rep} cannot be read as the fire reads it — nothing wiped, no flight"; return 3 ;;
  esac
  PREFLIGHT_BEFORE_WIPE=1 preflight_run "$1" "${2:-omani.works}" "$body" "${FLIGHT_DIR}/${PREV_ID}-preflight-before-wipe.log" \
    || { echo "!! PRE-FLIGHT (before the wipe) FAIL — nothing wiped, no flight"; return 1; }
}

# seal <in> <out> | unseal_file <in> <out> | unseal <in> <out> — encrypt a file of a flight for its artifacts (the kept
# variables document, which holds cloud credentials; the cloud-init log, which holds what the bootstrap printed), or
# decrypt one, with AES-256 under a key derived from the mothership key CATALYST_MOTHERSHIP_KEY, a secret of the
# environment gate only. unseal_file (the command `unseal`, with which the operator opens the artifact cloudinit-log-<id>)
# exits 1 when the file cannot be opened with this key; unseal, on a resume, also unless the result is a JSON object.
seal_key() { [ -s "$KEY" ] || return 1; { printf 'release-train flight\n'; cat "$KEY"; } | sha256sum | cut -d' ' -f1; }
seal() {
  local k; k="$(seal_key)" || { echo "SEAL: no key ${KEY}"; return 1; }
  [ -s "${1:-}" ] || { echo "SEAL: no document ${1:-}"; return 1; }
  SEAL_KEY="$k" openssl enc -aes-256-cbc -pbkdf2 -iter 200000 -md sha256 -salt -pass env:SEAL_KEY -in "$1" -out "$2"
}
unseal_file() {
  local k; [ "$#" = 2 ] || { echo "usage: CATALYST_MOTHERSHIP_KEY=<key> $0 unseal <sealed file> <out file>"; return 2; }
  k="$(seal_key)" || { echo "UNSEAL: no key ${KEY}"; return 1; }
  ( umask 077; SEAL_KEY="$k" openssl enc -d -aes-256-cbc -pbkdf2 -iter 200000 -md sha256 -pass env:SEAL_KEY -in "$1" -out "$2" ) 2>/dev/null \
    || { rm -f "$2"; echo "UNSEAL: ${1} cannot be opened with this key"; return 1; }
}
unseal() {
  unseal_file "$1" "$2" > /dev/null && jq -e 'type == "object"' "$2" > /dev/null 2>&1 || { rm -f "$2"; echo "UNSEAL: ${1} cannot be opened with this key"; return 1; }
}

# flight_sign <dir> | flight_verify <dir> — the signature flight.sig in <dir>, made with the mothership key
# CATALYST_MOTHERSHIP_KEY over the id PREV_ID and the digests of body.json and vars.sealed; flight_verify checks it with the
# public half of the key. The artifact of a public repository can be downloaded by anyone and a run of another workflow
# can upload one of the same name: a resume fires only the body that the flight which wiped PREV_ID stored, unchanged.
flight_digest() { printf 'release-train flight %s\n' "$PREV_ID"; sha256sum < "$1/body.json"; sha256sum < "$1/vars.sealed"; }
flight_sign() { [ -s "$KEY" ] && flight_digest "$1" | openssl dgst -sha256 -sign "$KEY" -out "$1/flight.sig" 2>/dev/null; }
flight_verify() {
  local pub rc
  pub="$(mktemp)" || return 1
  openssl pkey -in "$KEY" -pubout -out "$pub" 2>/dev/null \
    && flight_digest "$1" | openssl dgst -sha256 -verify "$pub" -signature "$1/flight.sig" > /dev/null 2>&1; rc=$?
  rm -f "$pub"; return "$rc"
}

# store <dir> — before the wipe, the artifact of a flight in <dir>: the body it fires (FIRE_BODY, as body.json), the
# kept variables documents of PREV_ID, one after another, sealed (vars.sealed), and the signature of both (flight.sig, flight_sign). A
# resume fires that body after its own sweep.
store() {
  local dir="${1:-}" f docs="" ok=0
  case "${PREV_ID:-}" in ''|*[!A-Za-z0-9-]*) echo "usage: PREV_ID=<the id to wipe> FIRE_BODY=<body file> $0 store <dir>"; return 2 ;; esac
  [ -n "$dir" ] && [ -s "${FIRE_BODY:-}" ] || { echo "usage: PREV_ID=<the id to wipe> FIRE_BODY=<body file> $0 store <dir>"; return 2; }
  kept_vars "$PREV_ID"
  mkdir -p "$dir" "$FLIGHT_DIR" && cp "$FIRE_BODY" "$dir/body.json" && docs="$(mktemp "${FLIGHT_DIR}/.store.XXXXXX")" && cat "${VARS[@]}" > "$docs" \
    && seal "$docs" "$dir/vars.sealed" && flight_sign "$dir" && ok=1
  [ -z "$docs" ] || rm -f "$docs"
  [ "$ok" = 1 ] \
    || { echo "STORE FAIL: the artifact of the flight that wipes ${PREV_ID} is not written — nothing wiped"; return 1; }
  # OWNCI_FLIGHT_STORE: the three files go into the runner's local flight store too (ownci flight, in /dev/shm), which this
  # run (OWNCI_FLIGHT_RUN) begins: a store that a run which did not finish left is refused, never reused nor removed.
  [ -z "${OWNCI_FLIGHT_STORE:-}" ] || ownci flight begin -store "$OWNCI_FLIGHT_STORE" -run "${OWNCI_FLIGHT_RUN:-}" > /dev/null \
    || { echo "STORE FAIL: run '${OWNCI_FLIGHT_RUN:-}' cannot begin the flight store ${OWNCI_FLIGHT_STORE} — nothing wiped"; return 1; }
  for f in body.json vars.sealed flight.sig; do [ -z "${OWNCI_FLIGHT_STORE:-}" ] \
    || ownci flight put -store "$OWNCI_FLIGHT_STORE" -run "${OWNCI_FLIGHT_RUN:-}" -name "flight-${PREV_ID}.$f" -from "$dir/$f" > /dev/null \
    || { echo "STORE FAIL: ${f} of the flight that wipes ${PREV_ID} is not in the flight store — nothing wiped"; return 1; }; done
  echo "stored the fire body and the sealed variables document of ${PREV_ID}, signed, in ${dir}"
}

# stored <id> <dir> — on a resume, download into <dir> the artifact flight-<id> of the newest run that stored it (the
# flight that wiped <id>), with gh (GH_TOKEN; GITHUB_REPOSITORY). Only an artifact of a run on main of this repository
# (not of a fork's pull request, not of another branch) is taken, and only from a dispatch of release-flight.yaml.
# Exit 3 when none is found, its run cannot be read or it cannot be downloaded; 1 when its run is another workflow's.
# With OWNCI_FLIGHT_STORE, the three files come from the runner's local flight store instead (store put them there),
# only when the run this one follows (OWNCI_FLIGHT_RUN, the id it was handed) began it; another run's store refuses (1).
stored() {
  local id="${1:-}" dir="${2:-}" repo="${GITHUB_REPOSITORY:-openova-io/openova}" wf=".github/workflows/release-flight.yaml" run r f
  case "$id" in ''|*[!A-Za-z0-9-]*) echo "usage: $0 stored <wiped deployment id> <dir>"; return 2 ;; esac
  [ -n "$dir" ] || { echo "usage: $0 stored <wiped deployment id> <dir>"; return 2; }
  if [ -n "${OWNCI_FLIGHT_STORE:-}" ]; then # the runner's local flight store in place of the artifacts API
    mkdir -p "$dir" || return 1
    for f in body.json vars.sealed flight.sig; do
      ownci flight get -store "$OWNCI_FLIGHT_STORE" -run "${OWNCI_FLIGHT_RUN:-}" -name "flight-${id}.$f" -to "$dir/$f"; r=$?
      [ "$r" = 3 ] && { echo "STORED NOT FOUND: ${f} of flight-${id} is not in the flight store"; return 3; }
      [ "$r" = 0 ] || { echo "STORED REFUSED: the flight store does not give ${f} of flight-${id}"; return 1; }
    done
    echo "took flight-${id} from the flight store"; return 0
  fi
  run="$(gh api "repos/${repo}/actions/artifacts?name=flight-${id}&per_page=100" 2>/dev/null \
    | jq -er '[.artifacts[] | select(.expired == false and .workflow_run.head_branch == "main"
        and (.workflow_run.repository_id | type) == "number" and .workflow_run.head_repository_id == .workflow_run.repository_id)]
      | sort_by(.created_at) | last | .workflow_run.id | numbers')" \
    || { echo "STORED NOT FOUND: no artifact flight-${id} that has not expired and that a run on main of ${repo} stored"; return 3; }
  r="$(gh api "repos/${repo}/actions/runs/${run}" 2>/dev/null | jq -er '"\(.path) \(.event)"')" \
    || { echo "STORED NOT FOUND: run ${run} that stored flight-${id} cannot be read"; return 3; }
  [ "$r" = "${wf} workflow_dispatch" ] || { echo "STORED REFUSED: flight-${id} of run ${run} was stored by '${r}', not by a dispatch of ${wf}"; return 1; }
  gh run download "$run" -R "$repo" -n "flight-${id}" -D "$dir" > /dev/null 2>&1 \
    || { echo "STORED NOT FOUND: the artifact flight-${id} of run ${run} cannot be downloaded"; return 3; }
  echo "downloaded the artifact flight-${id} of run ${run}"
}

# resume-check <dir> <candidate id> — on a resume, the stored artifact in <dir> is the flight of <candidate id> that wiped
# PREV_ID: flight.sig verifies body.json and vars.sealed as the flight that wiped PREV_ID signed them (flight_verify), its
# body.json passes body_valid and follows rc/<candidate id>, and vars.sealed opens to the variables documents of PREV_ID,
# written to the place the sweep and the fire read them (place_vars). Exit 1 when not; 3 when a file is missing.
resume_check() {
  local dir="${1:-}" cand="${2:-}" vars="${FLIGHT_DIR}/${PREV_ID:-}-vars.json"
  case "${PREV_ID:-}:${cand}" in *[!A-Za-z0-9:-]*|:*|*:) echo "usage: PREV_ID=<wiped id> $0 resume-check <dir> <candidate id>"; return 2 ;; esac
  [ -s "$dir/body.json" ] && [ -s "$dir/vars.sealed" ] && [ -s "$dir/flight.sig" ] || { echo "RESUME NOT MEASURED: ${dir} holds no body.json, vars.sealed and flight.sig"; return 3; }
  flight_verify "$dir" || { echo "RESUME REFUSED: the stored body and variables document are not the ones the flight that wiped ${PREV_ID} signed with this key"; return 1; }
  body_valid "$(cat "$dir/body.json")" > /dev/null || { echo "RESUME REFUSED: the stored body is not complete"; return 1; }
  [ "$(jq -r '.gitopsBranch // ""' "$dir/body.json")" = "rc/${cand}" ] \
    || { echo "RESUME REFUSED: the stored body follows '$(jq -r '.gitopsBranch // ""' "$dir/body.json")', not rc/${cand}"; return 1; }
  mkdir -p "$FLIGHT_DIR" && chmod 700 "$FLIGHT_DIR" && unseal "$dir/vars.sealed" "${vars}.new" || { echo "RESUME REFUSED: the stored variables document cannot be opened"; return 1; }
  [ "$(jq -sr 'map(.deployment_id // "") | unique | join(",")' "${vars}.new")" = "$PREV_ID" ] && place_vars "${vars}.new" "$PREV_ID" \
    || { rm -f "${vars}.new"; echo "RESUME REFUSED: the stored variables document is not the one of ${PREV_ID}"; return 1; }
  echo "the stored flight of rc/${cand} that wiped ${PREV_ID}: its body and its variables document are back"
}

# rules week <started> <stage_exit> <commit> <standing commit> <installs> | kept <stage_exit> <commit> <variables document>
#   <standing commit> <installs> | due <standing commit> <created> | window
# The rules of a flight (docs/RUNBOOKS.md section 0.8). Exit 0: the flight may go on (due: none is due); 1: not, with
# the reason; 2: usage. A time, a commit, a document or a list of files that cannot be read refuses; nothing missing is
# read as a pass. A candidate is its commit. <standing commit> is the candidate of the standing deployment's fresh record
# and <installs> the flights of it in a row, as `record` prints them (- and 0 when no record names it). stage_exit lifts
# the seven days for exactly one further flight: the candidate is the standing one, and the records hold exactly one
# flight of it in a row. kept is the rule of the same candidate, read before the wipe from the standing deployment's
# own variables document, which every deployment has (its gitops_branch: main, or rc/<id> whose last 7 hex begin the
# commit): a second flight of the candidate it follows needs stage_exit (and then the records above), and stage_exit
# needs it to follow this candidate. window: the standing environment may be down from now for the 5 hours a wipe and a
# fresh install take, by the maintenance window (Muscat time, UTC+4: every night 22:00 to 06:00, and the weekend from
# Friday 00:00 to Sunday 06:00).
rules() {
  local now="${RULES_NOW:-$(date -u +%s)}" t files b h i x dow hh
  epoch() { case "$1" in [12][0-9][0-9][0-9]-[01][0-9]-[0-3][0-9]T*) date -u -d "$1" +%s 2>/dev/null ;; *) return 1 ;; esac; }
  stage() { # stage <commit> <standing commit> <installs>: the one further flight that stage_exit allows
    [[ "$1" =~ ^[0-9a-f]{40}$ ]] || { echo "the candidate commit '$1' cannot be read: refused"; return 1; }
    [ "$1" = "$2" ] || { echo "stage_exit installs the standing candidate (${2}) again, not ${1}."; return 1; }
    [ "$3" = 1 ] || { echo "stage_exit makes the second flight of ${2} in a row, never a third: the records hold ${3} flights of it in a row, not 1."; return 1; }
  }
  case "${1:-}:$#" in
    week:6) if [ "$3" = true ]; then stage "$4" "$5" "$6" || return 1; echo "stage_exit: the second flight of ${4} in a row is not held to the seven days"; return 0; fi
      t="$(epoch "$2")" || { echo "the start '$2' of the standing deployment cannot be read: refused"; return 1; }
      [ $((now - t)) -ge 604800 ] || { echo "The standing deployment is $(((now - t) / 86400)) days old: a flight is at most one a week (stage_exit only for the second flight of the standing candidate)."; return 1; } ;;
    kept:6) b="$(jq -er '.gitops_branch | strings' "$4" 2>/dev/null)" && [[ "$3" =~ ^[0-9a-f]{40}$ ]] \
        || { echo "the gitops_branch of the variables document '$4', or the candidate commit '$3', cannot be read: refused"; return 1; }
      case "$b" in
        rc/*) h="${b##*-}"; [[ "$h" =~ ^[0-9a-f]{7}$ ]] || { echo "the standing deployment follows '${b}', which names no commit: refused"; return 1; }
          if [ "${3#"$h"}" != "$3" ]; then
            [ "$2" = true ] || { echo "The standing deployment follows ${b}, the commit of this candidate: a second flight of it in a row needs stage_exit."; return 1; }
            stage "$3" "$5" "$6" || return 1
          elif [ "$2" = true ]; then echo "stage_exit installs the standing candidate again, but the standing deployment follows ${b}, not ${3}."; return 1; fi ;;
        main) [ "$2" != true ] || { echo "stage_exit installs the standing candidate again, but the standing deployment follows main, no candidate."; return 1; } ;;
        *) echo "the standing deployment follows '${b}', neither main nor a candidate: refused"; return 1 ;;
      esac
      echo "The standing deployment follows ${b}: the rule of the same candidate holds." ;;
    due:3) [ "$2" != - ] || { echo "A flight is due: no record on main names the fresh installation of the standing deployment."; return 1; }
      files="$(git -C "$REPO_ROOT" diff --name-only "$2" "${RULES_HEAD:-origin/main}" -- infra/providers clusters/_template/bootstrap-kit scripts/expected-bootstrap-deps.yaml)" \
        && t="$(epoch "$3")" || { echo "the first-boot files since $2, or the time '$3', cannot be read: refused"; return 1; }
      if [ -z "$files" ] || [ $((now - t)) -lt 604800 ]; then echo "No flight due: $(grep -c . <<<"$files") first-boot files changed since $2; the standing deployment is $(((now - t) / 86400)) days old."; return 0; fi
      printf 'A flight is due: these first-boot files changed since %s; start release-flight.yaml by hand (docs/RUNBOOKS.md section 0.8):\n%s\n' "$2" "$files"; return 1 ;;
    window:1) for ((i = 0; i <= 20; i++)); do # every quarter of an hour from now to 5 hours on, on the clock of Muscat
        x=$((now + 14400 + i * 900)); read -r dow hh <<< "$(date -u -d "@${x}" '+%u %H')" || return 1
        case "$dow" in 5|6) continue ;; esac
        [ $((10#$hh)) -ge 22 ] || [ $((10#$hh)) -lt 6 ] || { echo "Outside the maintenance window: the environment may be down only 22:00 to 06:00 Muscat time (UTC+4), and from Friday 00:00 to Sunday 06:00; a wipe now ($(date -u -d "@$((now + 14400))" '+%a %H:%M') Muscat) would leave it down at $(date -u -d "@${x}" '+%a %H:%M'), inside the 5 hours a wipe and an install take."; return 1; }
      done
      echo "Inside the maintenance window for the next 5 hours ($(date -u -d "@$((now + 14400))" '+%a %H:%M') Muscat time)." ;;
    *) echo "usage: $0 rules week <started> <stage_exit> <commit> <standing commit> <installs> | kept <stage_exit> <commit> <variables document> <standing commit> <installs> | due <standing commit> <created> | window"; return 2 ;;
  esac
}

# nodes <body file> — the gate input nodes_requested (check FND-G03) of the body a flight fires: per region of the
# body "<region id>=<nodes>", in the order of the body, as the provider of the region makes them: the adapter of each
# provider says it (scripts/flight-sweep.sh -nodes, of the tree of the product: PREFLIGHT_PRODUCT_ROOT, else this
# tree). A Sovereign may have its regions on two providers. Exit 2: usage; 3: not measured (no program, a body it
# cannot read, a provider that does not say it, a region without the control-plane size its module needs).
nodes() {
  [ "$#" = 1 ] && [ -s "$1" ] || { echo "usage: $0 nodes <body file>" >&2; return 2; }
  bash "${PREFLIGHT_PRODUCT_ROOT:-$REPO_ROOT}/scripts/flight-sweep.sh" -nodes "$1" \
    || { echo "NODES NOT MEASURED: scripts/flight-sweep.sh -nodes does not say the regions and machines of the body" >&2; return 3; }
}

# providers <body file> — the gate input providers_requested (check D0.11) of the same body: per region
# "<region id>=<provider>", the id that nodes gives the region (nodes keeps the order of the body) and the provider the
# body names for it. Exits as nodes does.
providers() {
  local ids
  ids="$(nodes "$@")" || return
  jq -er --arg ids "$ids" '[($ids | split(",")), .regions] | transpose | map("\(.[0] | split("=")[0])=\(.[1].provider)") | join(",")' "$1"
}

# requested <deployment id> — the gate inputs of nodes and providers from the installation's own record, for a gate run at
# which nobody gives them: the request the deployment was created from (.request of the record catalyst-api on the parent
# keeps; every credential in it is redacted before it is stored), read with the kubeconfig GATE_PARENT_KUBECONFIG as
# scripts/check-zero-change-plan.sh reads it. A region that names no provider has the one of the request. Prints
# "nodes=<value>" and "providers=<value>". A value given by hand (NODES_REQUESTED, PROVIDERS_REQUESTED) wins, each on its
# own; with both given the parent is not read. Exit 2: usage; 3: a value that was not given is not measured: it is
# printed empty, never as zero, and the reason is on standard error.
requested() {
  local id="${1:-}" n="${NODES_REQUESTED:-}" p="${PROVIDERS_REQUESTED:-}" t why=""
  [ "$#" -le 1 ] || { echo "usage: $0 requested <deployment id>" >&2; return 2; }
  if [ -z "$n" ] || [ -z "$p" ]; then
    t="$(umask 077; mktemp)" || return 3
    # shellcheck disable=SC2016 # the Pod expands its own variable and the argument
    if [ -z "$id" ]; then why="no deployment id is given"
    elif ! [[ "$id" =~ ^[A-Za-z0-9][A-Za-z0-9-]{0,62}$ ]]; then why="the deployment id is not of the form letters, digits and hyphens"
    elif [ ! -s "${GATE_PARENT_KUBECONFIG:-}" ]; then why="no kubeconfig of the parent is given (GATE_PARENT_KUBECONFIG)"
    elif ! kubectl --kubeconfig "$GATE_PARENT_KUBECONFIG" --request-timeout=60s -n catalyst exec deploy/catalyst-api -- \
      sh -c 'cat "${CATALYST_DEPLOYMENTS_DIR:-/var/lib/catalyst/deployments}/$1.json"' sh "$id" 2>/dev/null \
      | jq -ce '.request | (.provider // "") as $p | {regions: [.regions[] | if (.provider // "") == "" then .provider = $p else . end]}' > "$t" 2>/dev/null; then
      why="the parent gives no record with a request and its regions for deployment ${id}"
    elif [ -z "$n" ] && ! n="$(nodes "$t")"; then why="the request of deployment ${id} does not say its nodes"
    elif [ -z "$p" ] && ! p="$(providers "$t")"; then why="the request of deployment ${id} does not say its regions"
    fi
    rm -f "$t"
  fi
  printf 'nodes=%s\nproviders=%s\n' "$n" "$p"
  [ -z "$why" ] || { echo "REQUEST NOT MEASURED: ${why}" >&2; return 3; }
}

# writes <file> [canon] — every line of <file> that makes a write call, in any form: a method POST, PUT, PATCH or DELETE
# given with -X, --request or --method; curl or http with a body (-d, --data..., -T, --upload-file, -F, --form...); gh api
# with a field or an input; kubectl with a verb that changes an object; tofu with apply or destroy. With canon, the three
# canonical calls of this script are the allow-list, each there exactly once with its one method, POST: the wipe, the
# create and the report of a decommission, the lines that start `  code=$(http -o <file>` and end `"${API}/${id}/wipe")`,
# `"${API}")` and `"${API}/${id}/decommissioned")`. Prints
# "<line number>: <line>" of every other; exit 1 when there is one, or a canonical call is not there once; 2 when
# <file> cannot be read. (The patterns below are written so that no line of this function matches them.)
writes() {
  local f="${1:-}" canon="${2:-}" no=0 bad=0 nw=0 nc=0 nd=0 line m='(POST|PUT|PATCH|DELETE)' q="[\"']?"
  local r1="(-X|--request|--method)[[:space:]=]*${q}${m}" pre='(^|[[:space:]$(`;&|{])'
  local r2="${pre}(curl|http)[[:space:]]([^|;&]*[[:space:]])?(-d|--data[a-z-]*|-T|--upload-file|-F|--form[a-z-]*)([[:space:]=]|$)"
  local r3="${pre}gh[[:space:]]+api[[:space:]]([^|;&]*[[:space:]])?(-f|-F|--field|--raw-field|--input)([[:space:]=]|$)"
  local r4="${pre}kubectl[[:space:]]([^|;&]*[[:space:]])?(delete|apply|patch|create|replace|scale|set|edit|label|annotate|cordon|drain|taint|rollout)([[:space:]]|$)"
  local r5="${pre}tofu[[:space:]]+(apply|destroy)" aw ac ad
  aw='^  code=\$\(http -o [^ ]+ -X[ ]POST .*"\$\{API\}/\$\{id\}/wipe"\)$'; ac='^  code=\$\(http -o [^ ]+ -X[ ]POST .*"\$\{API\}"\)$'
  ad='^  code=\$\(http -o [^ ]+ -X[ ]POST .*"\$\{API\}/\$\{id\}/decommissioned"\)$'
  [ -r "$f" ] || { echo "WRITES NOT MEASURED: ${f} cannot be read"; return 2; }
  while IFS= read -r line || [ -n "$line" ]; do
    no=$((no + 1))
    [[ $line =~ $r1 || $line =~ $r2 || $line =~ $r3 || $line =~ $r4 || $line =~ $r5 ]] || continue
    if [ -n "$canon" ] && ! [[ ${line/-X[ ]POST/} =~ $r1 ]]; then
      if [[ $line =~ $aw ]]; then nw=$((nw + 1)); continue; fi
      if [[ $line =~ $ac ]]; then nc=$((nc + 1)); continue; fi
      if [[ $line =~ $ad ]]; then nd=$((nd + 1)); continue; fi
    fi
    echo "${no}: ${line}"; bad=1
  done < "$f"
  if [ -n "$canon" ] && [ "$nw:$nc:$nd" != 1:1:1 ]; then echo "the canonical wipe is there ${nw} times, the create ${nc} times and the report of a decommission ${nd} times, not once each"; bad=1; fi
  return "$bad"
}

# --self-test — no network: a stand-in curl answers each call with the next "<HTTP code> <body file>" of a plan
# (code 000: it prints 000 and exits 7, as curl does when nothing answers; <body file>.hdr, when there, is the header) and records each URL; a stand-in kubectl
# serves the file STUB_KUBECTL_DOC (a folder: runs the command on it as the tofu workdirs), and fails when it is not set.
self_test() {
  local d failed=0 got
  d="$(mktemp -d)" || return 1
  mkdir -p "$d/bin"
  printf '%s\n' '#!/bin/sh' 'o=""; h=""; while [ $# -gt 0 ]; do [ "$1" = -o ] && { o="$2"; shift; }; [ "$1" = -D ] && { h="$2"; shift; }; [ "$1" = -d ] && { printf "%s" "$2" > "$STUB_PLAN.data"; shift; }; case "$1" in X-Confirm-*) echo "${1#*: }" >> "$STUB_PLAN.fqdn" ;; esac; u="$1"; shift; done; echo "$u" >> "$STUB_PLAN.urls"' \
    'n=$(( $(cat "$STUB_PLAN.n" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$STUB_PLAN.n"' \
    'l=$(sed -n "${n}p" "$STUB_PLAN"); [ -n "$l" ] || l=$(tail -n 1 "$STUB_PLAN")' \
    '[ -z "$h" ] || cat "${l#* }.hdr" > "$h" 2>/dev/null; [ -n "$o" ] && cat "${l#* }" > "$o" 2>/dev/null; printf "%s" "${l%% *}"; [ "${l%% *}" != 000 ] || exit 7' > "$d/bin/curl"
  printf '%s\n' '#!/bin/sh' '[ -n "${STUB_KUBECTL_DOC:-}" ] || exit 1' \
    'case "$*" in *"get pods"*) echo pod/catalyst-api-0 ;; *exec*) [ -d "$STUB_KUBECTL_DOC" ] || exec cat "$STUB_KUBECTL_DOC"; for c; do :; done; sh -c "$(printf %s "$c" | sed "s#/var/lib/catalyst/tofu#$STUB_KUBECTL_DOC#")" ;; *) exit 1 ;; esac' > "$d/bin/kubectl"
  # gh: "api" prints the file STUB_GH (for a run, .../actions/runs/<id>, the file STUB_GH_RUN); "run download ... -D <dir>"
  # copies the files of STUB_GH_DIR into <dir>, and fails when it is not set; each call is recorded. go: only on the PATH
  # (the before-the-wipe tools); the sweep is a stand-in.
  printf '%s\n' '#!/bin/sh' 'echo "$*" >> "$STUB_GH.args"; case "$1:${2:-}" in api:*/actions/runs/*) cat "${STUB_GH_RUN:-/no-run}" ;; api:*) cat "$STUB_GH" ;;' \
    'run:*) [ -n "${STUB_GH_DIR:-}" ] || exit 1; while [ "$1" != -D ]; do shift; done; mkdir -p "$2"; cp "$STUB_GH_DIR"/* "$2"/ ;; *) exit 1 ;; esac' > "$d/bin/gh"
  printf '%s\n' '#!/bin/sh' 'exit 1' > "$d/bin/go"
  printf '%s\n' '#!/bin/sh' 'echo "$*" > "$STUB_PLAN.ops"; exit "${STUB_OPS:-0}"' > "$d/bin/sovereign-ops"
  # ownci: "flight begin -store <s> -run <r>" makes <s> for run <r> and refuses (2) one already there; "put|get -store <s>
  # -run <r> -name <n> -from|-to <f>" copies into or out of the store of run <r> (another run's: 2); an absent fact exits 3.
  printf '%s\n' '#!/bin/sh' 'v="$2"; shift 2; while [ $# -gt 1 ]; do case "$1" in -store) s="$2" ;; -run) r="$2" ;; -name) n="$2" ;; *) f="$2" ;; esac; shift 2; done' \
    'case "$v" in begin) [ ! -e "$s" ] && [ -n "$r" ] && mkdir -p "$s" && echo "$r" > "$s/.run" || exit 2 ;;' \
    'put) [ -n "$r" ] && [ "$(cat "$s/.run" 2>/dev/null)" = "$r" ] || exit 2; cp "$f" "$s/$n" ;;' \
    'get) [ -d "$s" ] || exit 3; [ "$(cat "$s/.run")" = "$r" ] || exit 2; [ -f "$s/$n" ] || exit 3; cp "$s/$n" "$f" ;; *) exit 2 ;; esac' > "$d/bin/ownci"
  chmod +x "$d/bin/curl" "$d/bin/kubectl" "$d/bin/gh" "$d/bin/go" "$d/bin/sovereign-ops" "$d/bin/ownci"
  # The owner, before the stand-in for _tok: the whole script in a process of its own, its token made by a stand-in jwt (the
  # claims as JSON, their times left out) and read from the header curl was given. The two digests are those of the claims
  # and of the request body before the variable existed: without it neither may change by a byte.
  local own="$d/own" me="${BASH_SOURCE[0]}" k0='ssh-ed25519 AAAAstand-in t' m
  mkdir -p "$own/bin" "$own/py"; printf 'stand-in' > "$own/key"
  printf '%s\n' 'import json' 'def encode(c, k, algorithm): return json.dumps([{x: c[x] for x in c if x not in ("iat", "exp")}, c["exp"] - c["iat"], k, algorithm])' > "$own/py/jwt.py"
  printf '%s\n' '#!/bin/sh' 'o=""; while [ $# -gt 0 ]; do case "$1" in -o) o="$2"; shift ;; "Authorization: Bearer "*) printf "%s\n" "${1#Authorization: Bearer }" > "$OWN/token" ;; esac; shift; done' \
    'echo "[]" > "$o"; printf 200' > "$own/bin/curl"; chmod +x "$own/bin/curl"
  owner_run() { # owner_run <NAME=value or -u NAME...> -- <command...>: the script, with a clean request environment
    local v=(); while [ "$1" != -- ]; do v+=("$1"); shift; done; shift; rm -f "$own/token"
    env -u FIRE_REQUEST -u FIRE_BODY -u GITOPS_BRANCH -u SHARED_PG -u QATEST -u FIRECUT -u CP_SIZE -u WORKER_SIZE -u WORKER_COUNT "${v[@]}" OWN="$own" PATH="$own/bin:$PATH" \
      PYTHONPATH="$own/py" PYTHONDONTWRITEBYTECODE=1 CATALYST_MOTHERSHIP_KEY="$own/key" TRAIN_SSH_PUBLIC_KEY="$k0" bash "$me" "$@"
  }
  is() { if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1: $2, want $3"; failed=1; fi; }
  owner_run -u SOVEREIGN_OWNER_EMAIL -- standing > /dev/null 2>&1
  is "owner: without the variable the claims of the session are today's, byte for byte" "$(sha256sum < "$own/token" 2>/dev/null)" "565c4ce13a645a51202d6949d77f2f77656e1c0f294470697cd7cb4d901e1768  -"
  is "owner: without the variable the request body is today's, byte for byte" "$(owner_run -u SOVEREIGN_OWNER_EMAIL -- request-body t1 omani.works | sha256sum)" "55e52b431e209071e80418f4e0c5eb863f5dd2e7d6a0544915defa05ba94b343  -"
  owner_run SOVEREIGN_OWNER_EMAIL=gate@mail.test -- standing > /dev/null 2>&1
  is "owner: with the variable the session is that owner's, and only its address changes" \
    "$(jq -c '[.[0].email, .[0].sub, (.[0] | del(.email, .sub))]' "$own/token" 2>/dev/null)" '["gate@mail.test","gate@mail.test",{"iss":"'"$ISS"'","typ":"session","realm_access":{"roles":["catalyst-owner"]},"tier":"owner"}]'
  is "owner: with the variable the request names that owner, and nothing else in it changes" \
    "$(owner_run SOVEREIGN_OWNER_EMAIL=gate@mail.test -- request-body t1 omani.works)" "$(owner_run -u SOVEREIGN_OWNER_EMAIL -- request-body t1 omani.works | jq -c '.orgEmail = "gate@mail.test"')"
  for m in '' gate 'gate@mail.test other@mail.test' 'gate@mail.test"' $'gate@mail.test\nx'; do
    owner_run SOVEREIGN_OWNER_EMAIL="$m" -- standing > "$own/out" 2>&1; got=$?
    is "owner: the variable set to ${m@Q} stops the command before any call, as no other owner" "$got $([ -e "$own/token" ] && echo called) $(cat "$own/out")" "2  SOVEREIGN_OWNER_EMAIL is set and is not one e-mail address: nothing is done"
  done
  mailbox_case() { # mailbox_case <name> <wanted exit> <text>: owner-env, and that a refusal prints nothing of the text
    : > "$own/env"; printf '%s' "$3" | owner_run -u SOVEREIGN_OWNER_EMAIL GITHUB_ENV="$own/env" -- owner-env > "$own/out" 2>&1; got=$?
    if [ "$got" = "$2" ] && { [ "$2" = 0 ] || { [ ! -s "$own/env" ] && grep -q '^OWNER REFUSED: ' "$own/out" && ! grep -q -e s3cret -e mail.test "$own/out"; }; }; then echo "ok   $1"
    else echo "FAIL $1: exit $got: $(tr '\n' ' ' < "$own/out")"; failed=1; fi
  }
  mailbox_case "owner-env: the address is the owner of the steps after it" 0 gate@mail.test
  is "owner-env: the address goes into the environment file, and the log blanks it first" "$(cat "$own/env") $(head -n 1 "$own/out") $(sed 1d "$own/out" | grep -c mail.test)" "SOVEREIGN_OWNER_EMAIL=gate@mail.test ::add-mask::gate@mail.test 0"
  mailbox_case "owner-env: no address is refused" 2 ""
  mailbox_case "owner-env: an address of two lines is refused" 2 $'gate@mail.test\nX=1'
  mailbox_case "owner-env: a whole mailbox document is refused" 2 '{"address":"gate@mail.test","password":"s3cret"}'
  mailbox_case "owner-env: something else is refused" 2 s3cret
  _tok() { echo stand-in; }
  for s in wiping wiped ready provisioning failed; do printf '{"status":"%s","lastWipeReport":{"tofuDestroyed":true}}\n' "$s" > "$d/$s"; done
  printf '{"deployments":[{"id":"aa11","status":"ready","sovereignFQDN":"t1.omani.works","startedAt":"2026-11-20T10:00:00Z"},{"id":"bb22","status":"wiped"},{"id":"cc33","status":"failed"}]}\n' > "$d/list"
  printf 'clusters:\n- cluster:\n    certificate-authority-data: QUFB\n    server: https://192.0.2.1:6443\n' > "$d/ka"
  sed 's/QUFB/QkJC/; s/192.0.2.1/192.0.2.2/' "$d/ka" > "$d/kb"
  case_() { # case_ <name> <wanted exit> <plan lines, ';' between> <command...>
    local name="$1" want="$2"; printf '%s\n' "$3" | tr ';' '\n' | sed "s|@|$d/|" > "$d/plan"; rm -f "$d/plan.n" "$d/plan.urls" "$d/plan.fqdn"; shift 3
    PATH="$d/bin:$PATH" STUB_PLAN="$d/plan" WIPE_INTERVAL=0 READY_INTERVAL=0 "$@" > "$d/out" 2>&1; got=$?
    if [ "$got" = "$want" ]; then echo "ok   $name"; else echo "FAIL $name: exit $got, want $want: $(tr '\n' ' ' < "$d/out")"; failed=1; fi
  }
  case_ "wipe-result: wiping then wiped" 0 "200 @wiping;200 @wiped" wipe_result aa11
  case_ "wipe-result: wiping then the record is gone" 0 "200 @wiping;404 @none" wipe_result aa11
  case_ "wipe-result: 404 before wiping was read is not measured" 3 "404 @none" wipe_result aa11
  case_ "wipe-result: a status other than wiping fails" 1 "200 @wiping;200 @ready" wipe_result aa11
  WIPE_TIMEOUT=0 case_ "wipe-result: still wiping at the deadline fails" 1 "200 @wiping" wipe_result aa11
  case_ "wipe-result: the status before the wipe, then wiping, then wiped passes" 0 "200 @ready;200 @wiping;200 @wiped" wipe_result aa11
  WIPE_GRACE=0 WIPE_TIMEOUT=1 case_ "wipe-result: a status other than wiping, past the grace and before wiping was read, fails" 1 "200 @ready" wipe_result aa11
  case_ "wait-ready: provisioning then ready" 0 "200 @provisioning;200 @ready" wait_ready aa11
  case_ "wait-ready: failed fails" 1 "200 @provisioning;200 @failed" wait_ready aa11
  READY_TIMEOUT=0 case_ "wait-ready: not ready at the deadline fails" 1 "200 @provisioning" wait_ready aa11
  case_ "wait-ready: no access is not measured" 3 "403 @none" wait_ready aa11
  case_ "wait-ready: no login is not measured" 3 "401 @none" wait_ready aa11
  case_ "kubeconfig: none served is not measured" 3 "404 @none" kubeconfig aa11 a
  FIRE_REQUEST='{"regions":[{"cloudRegion":"ra"},{"cloudRegion":"rb"}]}' case_ "kubeconfig b: served" 0 "200 @kb" kubeconfig aa11 b
  grep -q -x -F "${API}/aa11/kubeconfig?region=rb" "$d/plan.urls" && echo "ok   kubeconfig b: the URL names the second region" || { echo "FAIL kubeconfig b: $(cat "$d/plan.urls")"; failed=1; }
  printf '{"regions":[{"cloudRegion":"ra"},{"cloudRegion":"rf"}]}\n' > "$d/fired.json"
  FIRE_REQUEST='{"regions":[{"cloudRegion":"ra"},{"cloudRegion":"rb"}]}' FIRE_BODY="$d/fired.json" case_ "kubeconfig b: served for the body the flight fired" 0 "200 @kb" kubeconfig aa11 b
  grep -q -x -F "${API}/aa11/kubeconfig?region=rf" "$d/plan.urls" && echo "ok   kubeconfig b: the URL names the second region of the body file FIRE_BODY" || { echo "FAIL kubeconfig b FIRE_BODY: $(cat "$d/plan.urls")"; failed=1; }
  printf '{"regions":[{"cloudRegion":"ra"}]}\n' > "$d/one.json"
  FIRE_BODY="$d/one.json" case_ "kubeconfig b: a body with one region is not measured" 3 "200 @kb" kubeconfig aa11 b
  get_is() { [ "$(get /x "$d/x")" = "$1" ]; }
  case_ "get: an API that does not answer is HTTP 000, once" 0 "000 @none" get_is 000
  case_ "kubeconfig-match: both files name the regions" 0 "200 @ka;200 @kb" kubeconfig_match aa11 "$d/ka" "$d/kb"
  case_ "kubeconfig-match: file b names region a" 1 "200 @ka;200 @kb" kubeconfig_match aa11 "$d/ka" "$d/ka"
  case_ "kubeconfig-match: a region the API serves no kubeconfig for is not measured" 3 "404 @none" kubeconfig_match aa11 "$d/ka" "$d/kb"
  case_ "standing: a list that cannot be read is not measured" 3 "500 @none" standing
  # The wipe: the answer the API gives when it holds no cloud-init log of a deployment (cloudinit_log), the POST, and,
  # when the POST was not answered 202, the state of the deployment read once.
  printf '{"error":"no-cloudinit-log","detail":"no cloud-init log has been uploaded for this deployment yet"}\n' > "$d/nolog"
  EVID_DIR="$d" FLIGHT_DIR="$d" case_ "wipe: an answer other than HTTP 202, the deployment standing as it was, is refused" 1 "404 @nolog;412 @none;200 @ready" wipe aa11 t1.omani.works
  EVID_DIR="$d" FLIGHT_DIR="$d" case_ "wipe: no answer (HTTP 000) and a state that cannot be read is not measured" 3 "404 @nolog;000 @none;000 @none" wipe aa11 t1.omani.works
  EVID_DIR="$d" FLIGHT_DIR="$d" case_ "wipe: a 502 of the gateway while the deployment is wiping: the wipe was taken" 4 "404 @nolog;502 @none;200 @wiping" wipe aa11 t1.omani.works
  EVID_DIR="$d" FLIGHT_DIR="$d" case_ "wipe: a 502 of the gateway while the deployment stands as it was: nothing was wiped" 1 "404 @nolog;502 @none;200 @ready" wipe aa11 t1.omani.works
  EVID_DIR="$d" FLIGHT_DIR="$d" case_ "wipe: a cloud-init log that is not measured sends no wipe" 1 "502 @none;202 @none" wipe aa11 t1.omani.works
  if grep -q -F "${API}/aa11/wipe" "$d/plan.urls"; then echo "FAIL wipe: the POST was sent without the cloud-init log"; failed=1; else echo "ok   wipe: no POST is sent without the cloud-init log"; fi
  printf '{"error":"released"}\n' > "$d/released"; printf '{"error":"other"}\n' > "$d/other409"; printf '{"credentialFreedAt":"2026-12-31T00:00:00Z"}\n' > "$d/freed"
  printf '{"status":"released","sovereignFQDN":"T1.omani.works"}\n' > "$d/record"
  SOVEREIGN_OPS="$d/bin/sovereign-ops" EVID_DIR="$d" FLIGHT_DIR="$d" case_ "wipe: a released Sovereign is destroyed by the owner's decommission" 5 "404 @nolog;409 @released;200 @record;200 @freed" wipe aa11 t1.omani.works --key-backup /k
  is "wipe: after the decommission the parent is told, once and last" "$(grep -c '/decommissioned$' "$d/plan.urls") $(tail -n 1 "$d/plan.urls")" "1 ${API}/aa11/decommissioned"
  is "wipe: the report names the Sovereign that was destroyed" "$(tr '\n' ' ' < "$d/plan.fqdn")" "t1.omani.works t1.omani.works "
  [ "$(cat "$d/plan.ops")" = "decommission --key-backup /k --confirm-fqdn t1.omani.works" ] && echo "ok   wipe: decommission gets the fqdn and the flags after it" || { echo "FAIL wipe: decommission got: $(cat "$d/plan.ops")"; failed=1; }
  SOVEREIGN_OPS="$d/bin/sovereign-ops" EVID_DIR="$d" FLIGHT_DIR="$d" case_ "wipe: a --confirm-fqdn among the flags runs the decommission" 5 "404 @nolog;409 @released;200 @record;200 @freed" wipe aa11 t1.omani.works --confirm-fqdn t2.omani.works
  [ "$(cat "$d/plan.ops")" = "decommission --confirm-fqdn t2.omani.works --confirm-fqdn t1.omani.works" ] && echo "ok   wipe: the fqdn of the wipe comes after a --confirm-fqdn among the flags" || { echo "FAIL wipe: decommission got: $(cat "$d/plan.ops")"; failed=1; }
  SOVEREIGN_OPS="$d/bin/sovereign-ops" STUB_OPS=1 EVID_DIR="$d" FLIGHT_DIR="$d" case_ "wipe: a decommission that stops is not done" 6 "404 @nolog;409 @released;200 @record;200 @freed" wipe aa11 t1.omani.works
  is "wipe: a decommission that stops tells the parent nothing" "$(grep -c '/decommissioned$' "$d/plan.urls")" 0
  SOVEREIGN_OPS="$d/bin/sovereign-ops" EVID_DIR="$d" FLIGHT_DIR="$d" case_ "wipe: a report the parent does not take is not hidden" 7 "404 @nolog;409 @released;200 @record;500 @none" wipe aa11 t1.omani.works
  is "wipe: it says that the Sovereign is destroyed and how to repeat the report" "$(grep -c -e '^DECOMMISSIONED aa11$' -e 'KEY NOT FREED aa11: HTTP 500' -e 'decommissioned aa11 t1.omani.works$' "$d/out")" 3
  for c in "of another Sovereign|t2.omani.works|200 @record" "that cannot be read|t1.omani.works|000 @none" "without an FQDN|t1.omani.works|200 @released" "and a wipe without an FQDN||200 @record"; do
    rm -f "$d/plan.ops"; f="${c#*|}"
    SOVEREIGN_OPS="$d/bin/sovereign-ops" EVID_DIR="$d" FLIGHT_DIR="$d" case_ "wipe: a released record ${c%%|*} is refused" 1 "404 @nolog;409 @released;${c##*|};200 @freed" wipe aa11 "${f%%|*}" --inputs /other
    is "wipe: a released record ${c%%|*}: nothing is destroyed and nothing is reported" "$([ -e "$d/plan.ops" ] && echo destroyed) $(grep -c '/decommissioned$' "$d/plan.urls")" " 0"
  done
  case_ "decommissioned: a report by hand that the parent takes" 0 "200 @freed" decommissioned aa11 t1.omani.works
  is "decommissioned: by hand it calls the parent's route and nothing else, with the FQDN" "$(cat "$d/plan.urls" "$d/plan.fqdn" | tr '\n' ' ')" "${API}/aa11/decommissioned t1.omani.works "
  case_ "decommissioned: a refusal frees nothing" 1 "409 @other409" decommissioned aa11 t1.omani.works
  case_ "decommissioned: no answer frees nothing" 1 "000 @none" decommissioned aa11 t1.omani.works
  case_ "decommissioned: no id is a usage error" 2 "200 @freed" decommissioned
  case_ "decommissioned: no FQDN is a usage error" 2 "200 @freed" decommissioned aa11
  is "decommissioned: without an FQDN the parent is not called" "$([ -e "$d/plan.urls" ] && echo called)" ""
  rm -f "$d/plan.ops"; SOVEREIGN_OPS="$d/bin/sovereign-ops" EVID_DIR="$d" FLIGHT_DIR="$d" case_ "wipe: a 409 other than released runs no decommission" 1 "404 @nolog;409 @other409;200 @ready" wipe aa11 t1.omani.works
  [ ! -e "$d/plan.ops" ] && echo "ok   wipe: no decommission for a 409 other than released" || { echo "FAIL wipe: decommission ran for another 409"; failed=1; }
  FIRE_REQUEST='[1]' case_ "request body: a FIRE_REQUEST that is no JSON object is refused" 1 "200 @none" request_body t1 omani.works
  FIRE_REQUEST=null case_ "request body: a FIRE_REQUEST of null is refused" 1 "200 @none" request_body t1 omani.works
  local k='ssh-ed25519 AAAAstand-in t' f now old new r c1
  FIRE_REQUEST="{\"sshPublicKey\":\"$k\"}" case_ "request-body: a complete body passes" 0 "" body_checked t1 omani.works
  FIRE_REQUEST='{"sshPublicKey":""}' case_ "request-body: an empty sshPublicKey fails" 1 "" body_checked t1 omani.works
  for f in orgName orgEmail sovereignFQDN; do FIRE_REQUEST="{\"sshPublicKey\":\"$k\",\"$f\":\" \"}" case_ "request-body: an empty $f fails" 1 "" body_checked t1 omani.works; done
  for f in provider cloudRegion controlPlaneSize workerSize regions; do
    FIRE_REQUEST="$(jq -cn --arg k "$k" --arg f "$f" '{sshPublicKey: $k, regions: (if $f == "regions" then [] else [{provider: "p", cloudRegion: "r", controlPlaneSize: "c", workerSize: "w", workerCount: 1} | .[$f] = ""] end)}')" \
      case_ "request-body: an empty $f fails" 1 "" body_checked t1 omani.works
  done
  [ "$(TRAIN_SSH_PUBLIC_KEY="$k" request_body t1 omani.works | jq -r .sshPublicKey)" = "$k" ] && echo "ok   request body: the key of TRAIN_SSH_PUBLIC_KEY" || { echo "FAIL request body: TRAIN_SSH_PUBLIC_KEY"; failed=1; }
  # Before the wipe: stand-ins for scripts/flight-sweep.sh (a listing prints the file STUB_REPORT and exits STUB_SWEEP,
  # and its documents are recorded; -headroom exits STUB_HEADROOM; -value prints one kind; -nodes knows a
  # body by its providers) and
  # scripts/prov-preflight.sh (exit STUB_PF; prints what it was given). head_of_flight is the order of the flight job
  # before the wipe: certs, preflight, the rule of the same candidate, the cloud-init log, the stored artifact, the window, and
  # only after all of them the wipe, whose POST the curl stand-in records; a case reads that record as the wipe's marker.
  mkdir -p "$d/root/scripts" "$d/fl" "$d/ev"
  printf '%s\n' 'case "$1" in -headroom) exit "${STUB_HEADROOM:-0}" ;; -value) echo "${@: -1};servers=1/-/0"; exit 0 ;;' \
    '-nodes) case "$(jq -r "[.regions[].provider] | join(\" \")" "$2")" in "p1 p1") echo px-ra-rtz-prod=7,px-cb-rtz-prod=5; exit 0 ;;' \
    '"p1 p3 p3") echo px-ra-rtz-prod=7,py-rb-rtz-prod=4,py-rc-rtz-prod=1; exit 0 ;; *) echo "unknown provider \"p2\"" >&2; exit 3 ;; esac ;; esac' \
    'echo "${*##*/}" > "${STUB_DOCS:-/dev/null}"; [ -z "${STUB_REPORT:-}" ] || cat "$STUB_REPORT"; exit "${STUB_SWEEP:-0}"' > "$d/root/scripts/flight-sweep.sh"
  printf '%s\n' 'echo "before=${PREFLIGHT_BEFORE_WIPE:-} vars=${HW_TFVARS:-}"; exit "${STUB_PF:-0}"' > "$d/root/scripts/prov-preflight.sh"
  echo '{"deployment_id":"aa11","gitops_branch":"rc/20261121T141543Z-1111111"}' > "$d/doc.json"; echo '{"deployment_id":"zz99"}' > "$d/other.json"
  local x1=1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa x2=2222222bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb tin tout late
  tin="$(date -u -d 2026-11-24T18:30:00Z +%s)"; tout="$(date -u -d 2026-11-24T10:00:00Z +%s)"
  late="$(date -u -d "@$((tin - 3 * 86400))" +%FT%TZ)"; old="$(date -u -d "@$((tin - 8 * 86400))" +%FT%TZ)"
  # Reports of one listing: the live deployment's resources, and the clean one after a wipe.
  printf '%s\n' '{"clouds":[{"provider":"p1","namePrefix":"catalyst-t1","leftoverCount":11,"kinds":[{"kind":"servers","used":7,"leftovers":["s1","s2"]},' \
    '{"kind":"networks","used":3,"leftovers":["n1","n2"]},{"kind":"volumes","used":20,"leftovers":[]},{"kind":"addresses","used":7,"leftovers":["e1","e2","e3","e4","e5","e6"]},' \
    '{"kind":"buckets","used":50,"leftovers":["b1"]}]}],"dns_records":{"kind":"dns_records","asked":3,"leftovers":["a","b"]}}' > "$d/live.json"
  jq -c '.clouds[] |= (.leftoverCount = 0 | .kinds |= map(.leftovers = [])) | .dns_records.leftovers = []' "$d/live.json" > "$d/clean.json"
  # The owner's list for certs: the standing deployment 8 days old (outside the budget), or two installs inside it.
  printf '{"deployments":[{"id":"aa11","status":"ready","sovereignFQDN":"t1.omani.works","startedAt":"%s"}]}\n' "$old" > "$d/certs-ok"
  printf '{"deployments":[{"id":"aa11","status":"ready","sovereignFQDN":"t1.omani.works","startedAt":"%s"},{"id":"bb22","status":"wiped","sovereignFQDN":"t1.omani.works","startedAt":"%s"}]}\n' "$late" "$late" > "$d/certs-spent"
  FIRE_REQUEST="{\"sshPublicKey\":\"$k\"}" GITOPS_BRANCH=rc/20261124T100000Z-2222222 request_body t1 omani.works > "$d/body.json"
  # Two mothership keys (RSA, PEM, as CATALYST_MOTHERSHIP_KEY is): the seal derives its key from one, the signature is made with it.
  openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$d/key1" 2>/dev/null; openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$d/key2" 2>/dev/null
  head_of_flight() { # head_of_flight <commit>
    certs "$FIRE_BODY" && preflight t1 omani.works && rules kept false "$1" "$FLIGHT_DIR/aa11-vars.json" - 0 && cloudinit_log aa11 "$d/cil" \
      && store "$d/st" && rules window && wipe aa11 t1.omani.works
  }
  # The answers in order: the owner's list (certs), the cloud-init log (BW_CILOG, by default the answer that the API holds
  # none) to the step before the wipe and again to the wipe's own capture, then the wipe's 202.
  bw_case() { # bw_case <name> <wanted exit> <wipe calls wanted: 0 or 1> [commit]: head_of_flight on a fresh FLIGHT_DIR
    local name="$1" want="$2" seen="$3" n
    rm -rf "$d/fl" "$d/st" "$d/cil"; mkdir -p "$d/fl"; rm -f "$d/plan.n" "$d/plan.urls"
    printf '%s\n' "200 ${BW_LIST:-$d/certs-ok}" "${BW_CILOG:-404 $d/nolog}" "${BW_CILOG:-404 $d/nolog}" "202 $d/none" > "$d/plan"
    PATH="$d/bin:$PATH" STUB_PLAN="$d/plan" PREV_ID=aa11 FLIGHT_DIR="$d/fl" REPO_ROOT="$d/root" EVID_DIR="$d/ev" HW_TFVARS="$d/other.json" \
      FIRE_BODY="$d/body.json" KEY="${BW_KEY:-$d/key1}" RULES_NOW="${BW_NOW:-$tin}" STUB_REPORT="${STUB_REPORT:-$d/live.json}" head_of_flight "${4:-$x2}" > "$d/out" 2>&1; got=$?
    n="$(grep -c -x -F "${API}/aa11/wipe" "$d/plan.urls" 2>/dev/null)"
    if [ "$got" = "$want" ] && [ "${n:-0}" = "$seen" ]; then echo "ok   $name"
    else echo "FAIL $name: exit $got, want $want; wipe calls ${n:-0}, want $seen: $(tr '\n' ' ' < "$d/out")"; failed=1; fi
  }
  bw_case "before the wipe: a variables document that cannot be kept refuses and the wipe is never reached" 3 0
  STUB_KUBECTL_DOC="$d/doc.json" STUB_SWEEP=3 bw_case "before the wipe: a cloud listing that is not measured refuses and the wipe is never reached" 3 0
  STUB_KUBECTL_DOC="$d/doc.json" STUB_SWEEP=2 bw_case "before the wipe: a kept document the cloud listing cannot read refuses and the wipe is never reached" 3 0
  STUB_KUBECTL_DOC="$d/doc.json" STUB_SWEEP=0 bw_case "before the wipe: a cloud listing that lists nothing of the live deployment refuses and the wipe is never reached" 3 0
  STUB_KUBECTL_DOC="$d/doc.json" STUB_SWEEP=1 STUB_HEADROOM=3 bw_case "before the wipe: a cloud listing whose report cannot be read refuses and the wipe is never reached" 3 0
  STUB_KUBECTL_DOC="$d/doc.json" STUB_SWEEP=1 STUB_HEADROOM=1 bw_case "before the wipe: a cloud whose headroom after the wipe is short refuses and the wipe is never reached" 1 0
  STUB_KUBECTL_DOC="$d/doc.json" STUB_SWEEP=1 STUB_PF=1 bw_case "before the wipe: a pre-flight check that fails refuses and the wipe is never reached" 1 0
  STUB_KUBECTL_DOC="$d/doc.json" STUB_SWEEP=1 BW_LIST="$d/certs-spent" bw_case "before the wipe: a certificate budget that is spent refuses and the wipe is never reached" 1 0
  STUB_KUBECTL_DOC="$d/doc.json" STUB_SWEEP=1 bw_case "before the wipe: the standing deployment follows this candidate, without stage_exit, refuses and the wipe is never reached" 1 0 "$x1"
  STUB_KUBECTL_DOC="$d/doc.json" STUB_SWEEP=1 BW_KEY="$d/absent" bw_case "before the wipe: an artifact that cannot be stored refuses and the wipe is never reached" 1 0
  STUB_KUBECTL_DOC="$d/doc.json" STUB_SWEEP=1 BW_NOW="$tout" bw_case "before the wipe: outside the maintenance window refuses and the wipe is never reached" 1 0
  STUB_KUBECTL_DOC="$d/doc.json" STUB_SWEEP=1 bw_case "before the wipe: a kept document and a cloud listing that lists the standing resources reach the wipe" 0 1
  [ "$(cat "$d/fl/aa11-preflight-before-wipe.log")" = "before=1 vars=$d/fl/aa11-vars.json" ] \
    && echo "ok   before the wipe: the pre-flight runs on the kept document of PREV_ID, not on HW_TFVARS" || { echo "FAIL preflight: $(cat "$d/fl/aa11-preflight-before-wipe.log")"; failed=1; }
  [ -s "$d/st/vars.sealed" ] && cmp -s "$d/st/body.json" "$d/body.json" && ! grep -q -F aa11 "$d/st/vars.sealed" \
    && echo "ok   before the wipe: the artifact holds the fire body and the variables document sealed" || { echo "FAIL store: $(ls "$d/st" 2>&1)"; failed=1; }
  # Debug before wipe: a cloud-init log that is not measured refuses; the log the API serves is stored sealed first.
  echo "cloud-init line: bootstrap printed s3cret-of-the-boot" > "$d/cilog"
  for c in "000 no answer" "401 no login" "403 no access" "502 a gateway error" "404 a 404 that is not the answer of no log"; do
    STUB_KUBECTL_DOC="$d/doc.json" STUB_SWEEP=1 BW_CILOG="${c%% *} $d/none" \
      bw_case "before the wipe: a cloud-init log not measured (${c#* }) refuses and the wipe is never reached" 3 0
  done
  STUB_KUBECTL_DOC="$d/doc.json" STUB_SWEEP=1 BW_CILOG="200 $d/cilog" bw_case "before the wipe: the cloud-init log the API serves is stored sealed and the wipe is reached" 0 1
  [ -s "$d/cil/aa11-cloudinit.log.sealed" ] && [ "$(ls "$d/cil")" = aa11-cloudinit.log.sealed ] && ! grep -q -F s3cret-of-the-boot "$d/cil/aa11-cloudinit.log.sealed" \
    && echo "ok   before the wipe: the stored cloud-init log is sealed, not the clear text" || { echo "FAIL cloud-init log stored: $(ls "$d/cil" 2>&1)"; failed=1; }
  STUB_KUBECTL_DOC="$d/doc.json" STUB_SWEEP=1 BW_CILOG="404 $d/nolog" bw_case "before the wipe: the answer that the deployment holds no cloud-init log reaches the wipe" 0 1
  case_ "tools: a command the later steps call that is not on the PATH fails" 1 "" tools jq no-such-command-of-a-flight
  case_ "tools: the commands on the PATH pass" 0 "" tools jq sh
  rm -rf "$d/fl"; mkdir -p "$d/fl"
  FLIGHT_DIR="$d/fl" case_ "keep_vars: a document that cannot be read and was never kept fails" 1 "" keep_vars aa11
  STUB_KUBECTL_DOC="$d/doc.json" FLIGHT_DIR="$d/fl" case_ "keep_vars: a document read now is kept" 0 "" keep_vars aa11
  FLIGHT_DIR="$d/fl" case_ "keep_vars: a document not read now keeps the earlier copy" 0 "" keep_vars aa11
  PREV_ID=zz99 FLIGHT_DIR="$d/fl" REPO_ROOT="$d/root" HW_TFVARS="$d/other.json" case_ "preflight_run: no kept document of PREV_ID runs no check, on no other document" 1 "" preflight_run t1 omani.works '{}' "$d/pf.log"
  [ ! -e "$d/pf.log" ] && echo "ok   preflight_run: the pre-flight was not called" || { echo "FAIL preflight_run: $(cat "$d/pf.log")"; failed=1; }
  # A deployment on two clouds: one document per provider group, kept, listed, stored and brought back together.
  { cat "$d/doc.json"; echo '{"deployment_id":"aa11","group":2}'; } > "$d/two.json"
  rm -rf "$d/fl"; mkdir -p "$d/fl"
  STUB_KUBECTL_DOC="$d/two.json" FLIGHT_DIR="$d/fl" case_ "keep_vars: the documents of two provider groups are kept" 0 "" keep_vars aa11
  FLIGHT_DIR="$d/fl" REPO_ROOT="$d/root" STUB_REPORT="$d/clean.json" STUB_DOCS="$d/docs" case_ "sweep: the listing of two provider groups passes" 0 "" sweep aa11
  [ "$(cat "$d/docs" 2>/dev/null)" = "aa11-vars.json aa11-vars.2.json" ] && echo "ok   sweep: the listing reads the document of every provider group" \
    || { echo "FAIL sweep documents: $(cat "$d/docs" 2>&1)"; failed=1; }
  PREV_ID=aa11 FLIGHT_DIR="$d/fl" FIRE_BODY="$d/body.json" KEY="$d/key1" case_ "store: the documents of two provider groups are sealed" 0 "" store "$d/st-two"
  rm -rf "$d/fl"; mkdir -p "$d/fl"
  PREV_ID=aa11 FLIGHT_DIR="$d/fl" KEY="$d/key1" case_ "resume-check: the stored flight of two provider groups passes" 0 "" resume_check "$d/st-two" 20261124T100000Z-2222222
  [ "$(cat "$d/fl/aa11-vars.json" "$d/fl/aa11-vars.2.json" 2>/dev/null | jq -cs '[.[] | [.deployment_id, .group]]')" = '[["aa11",null],["aa11",2]]' ] \
    && echo "ok   resume-check: the documents of both provider groups are back" || { echo "FAIL resume-check documents: $(ls "$d/fl")"; failed=1; }
  mkdir -p "$d/tofu/aa11" "$d/tofu/aa11~r2"; cp "$d/doc.json" "$d/tofu/aa11/tofu.auto.tfvars.json"
  echo '{"deployment_id":"aa11","group":3}' > "$d/tofu/aa11~r2/tofu.auto.tfvars.json"
  STUB_KUBECTL_DOC="$d/tofu" FLIGHT_DIR="$d/fl" case_ "keep_vars: the documents of every provider group read now replace the earlier copies" 0 "" keep_vars aa11
  rm -rf "$d/tofu/aa11~r2"
  STUB_KUBECTL_DOC="$d/tofu" FLIGHT_DIR="$d/fl" case_ "keep_vars: a wipe took the workdir of one provider group" 0 "" keep_vars aa11
  [ "$(cat "$d/fl/aa11-vars.json" "$d/fl/aa11-vars.2.json" 2>/dev/null | jq -cs '[.[] | [.deployment_id, .group]]')" = '[["aa11",null],["aa11",3]]' ] \
    && echo "ok   keep_vars: fewer documents never replace the kept ones" || { echo "FAIL keep_vars earlier copies: $(ls "$d/fl")"; failed=1; }
  # The certificate budget of the body's FQDN (two regions, two certificates; five for one name set in seven days).
  RULES_NOW="$tin" case_ "certs: the standing deployment 8 days old leaves the budget passes" 0 "200 @certs-ok" certs "$d/body.json"
  RULES_NOW="$tin" case_ "certs: two installs inside the 7 days leave no room for two more certificates fails" 1 "200 @certs-spent" certs "$d/body.json"
  printf '{"deployments":[{"id":"aa11","sovereignFQDN":"t1.omani.works","startedAt":"%s"},{"id":"bb22","sovereignFQDN":"t1.omani.works","startedAt":"%s"}]}\n' \
    "$late" "$(date -u -d "@$((tin - 7 * 86400 - 3 * 3600))" +%FT%TZ)" > "$d/certs-edge"
  RULES_NOW="$tin" case_ "certs: an install 7 days and 3 hours old still counts and fails" 1 "200 @certs-edge" certs "$d/body.json"
  printf '{"deployments":[{"id":"aa11","sovereignFQDN":"t1.omani.works","startedAt":"%s"},{"id":"bb22","sovereignFQDN":"t1.omani.works"}]}\n' "$late" > "$d/certs-unread"
  RULES_NOW="$tin" case_ "certs: an install whose start cannot be read counts and fails" 1 "200 @certs-unread" certs "$d/body.json"
  printf '{"items":[]}\n' > "$d/certs-shape"
  RULES_NOW="$tin" case_ "certs: a list of another shape is not measured" 3 "200 @certs-shape" certs "$d/body.json"
  RULES_NOW="$tin" case_ "certs: a list that cannot be read is not measured" 3 "500 @none" certs "$d/body.json"
  # The deployment a flight wipes, and the one a resume continues from.
  printf '%s\n' "{\"deployments\":[{\"id\":\"aa11\",\"status\":\"ready\",\"sovereignFQDN\":\"t1.omani.works\",\"startedAt\":\"$late\"}," \
    "{\"id\":\"bb22\",\"status\":\"wiped\",\"sovereignFQDN\":\"t1.omani.works\",\"startedAt\":\"$old\"},{\"id\":\"cc33\",\"status\":\"failed\",\"sovereignFQDN\":\"t9.omani.works\",\"startedAt\":\"$late\"}]}" > "$d/t-live"
  jq -c '.deployments[0].status = "failed"' "$d/t-live" > "$d/t-failed"; jq -c '.deployments[0].status = "wiped"' "$d/t-live" > "$d/t-wiped"
  jq -c '.deployments += [{"id":"dd44","status":"provisioning","sovereignFQDN":"t2.omani.works","startedAt":"2026-11-20T10:00:00Z"}]' "$d/t-live" > "$d/t-two"
  case_ "target flight: the one live deployment passes" 0 "200 @t-live" target flight aa11
  [ "$(cat "$d/out")" = "aa11 t1.omani.works $late" ] && echo "ok   target flight: prints the id, the FQDN and the start" || { echo "FAIL target flight: $(cat "$d/out")"; failed=1; }
  case_ "target flight: a deployment that is not the one live deployment fails" 1 "200 @t-live" target flight bb22
  case_ "target flight: two live deployments fail" 1 "200 @t-two" target flight aa11
  case_ "target flight: none live and the newest failed deployment of its FQDN passes" 0 "200 @t-failed" target flight aa11
  case_ "target flight: none live and an older deployment of the FQDN fails" 1 "200 @t-failed" target flight bb22
  case_ "target resume: none live and the newest deployment of its FQDN wiped passes" 0 "200 @t-wiped" target resume aa11
  case_ "target resume: a live deployment fails" 1 "200 @t-live" target resume bb22
  jq -c '.deployments += [{"id":"dd44","status":"provisioning","sovereignFQDN":"t2.omani.works","startedAt":"2026-11-20T10:00:00Z"}]' "$d/t-wiped" > "$d/t-wiped-other"
  case_ "target resume: a live deployment of another FQDN fails" 1 "200 @t-wiped-other" target resume aa11
  case_ "target resume: a deployment fired after the wiped one fails" 1 "200 @t-failed" target resume bb22
  jq -c '.deployments[0].status = "wiping"' "$d/t-live" > "$d/t-wiping"
  case_ "target resume: none but the deployment still wiping is live, and it is the newest of its FQDN, passes" 0 "200 @t-wiping" target resume aa11
  case_ "target resume: the deployment itself live, not wiping or wiped, fails" 1 "200 @t-live" target resume aa11
  case_ "target: a list that cannot be read is not measured" 3 "500 @none" target flight aa11
  # The records: the fresh installation of a deployment and the flights of its candidate in a row.
  mkdir -p "$d/rec/docs/ledger/acceptance"
  rec() { printf '{"deployment_id":"%s","started_at":"%s","provision":{"fresh":%s,"created_at":"%s"},"candidate":{"id":"%s","commit":"%s"}}\n' "$@"; }
  rec D1 2026-11-01T10:00:00Z true 2026-11-01T08:00:00Z c1 "$x1" > "$d/rec/docs/ledger/acceptance/1.json"
  rec D2 2026-11-08T10:00:00Z true 2026-11-08T08:00:00Z c2 "$x2" > "$d/rec/docs/ledger/acceptance/2.json"
  rec D2 2026-11-08T12:00:00Z true 2026-11-08T08:00:00Z c2 "$x2" > "$d/rec/docs/ledger/acceptance/3.json"
  rec D3 2026-11-15T10:00:00Z true 2026-11-15T08:00:00Z c1 "$x1" > "$d/rec/docs/ledger/acceptance/4.json"
  rec D4 2026-11-22T10:00:00Z true 2026-11-22T08:00:00Z c1 "$x1" > "$d/rec/docs/ledger/acceptance/5.json"
  rec D4 2026-11-23T10:00:00Z false 2026-11-22T08:00:00Z c9 "$x2" > "$d/rec/docs/ledger/acceptance/6.json"
  rec D4 2026-11-22T09:00:00Z true 2026-11-22T08:00:00Z c2 "$x2" | jq -c '.part = "one"' > "$d/rec/docs/ledger/acceptance/7.partial.json"
  rec D5 2026-11-24T09:00:00Z true 2026-11-24T08:00:00Z c1 "$x1" | jq -c '.part = "one"' > "$d/rec/docs/ledger/acceptance/8.partial.json"
  rq() { [ "$(REPO_ROOT="$d/rec" record "$1")" = "$2" ]; }
  case_ "record: a partial record of the gate names no installation" 0 "" rq D5 "- - - 0"
  case_ "record: the second flight in a row of a candidate counts 2" 0 "" rq D4 "c1 $x1 2026-11-22T08:00:00Z 2"
  case_ "record: a flight of the candidate after another candidate counts 1, not every install of it" 0 "" rq D3 "c1 $x1 2026-11-15T08:00:00Z 1"
  # Without an id (the weekly run): the standing deployment of the owner's list, D3, not D4 of the newest record.
  printf '{"deployments":[{"id":"D3","status":"ready","sovereignFQDN":"t1.omani.works"},{"id":"D4","status":"wiped","sovereignFQDN":"t1.omani.works"}]}\n' > "$d/rec-list"
  jq -c '.deployments[1].status = "ready"' "$d/rec-list" > "$d/rec-two"
  case_ "record: without an id, the record of the standing deployment, not of the newest record" 0 "200 @rec-list" rq "" "c1 $x1 2026-11-15T08:00:00Z 1"
  REPO_ROOT="$d/rec" case_ "record: without an id, a list that cannot be read is not measured" 3 "502 @none" record
  REPO_ROOT="$d/rec" case_ "record: without an id, two live deployments are not measured" 3 "200 @rec-two" record
  case_ "record: a deployment no fresh record names is - - - 0" 0 "" rq DX "- - - 0"
  REPO_ROOT="$d/root" case_ "record: no records are not measured" 3 "" record D1
  # The stored artifact of a flight and its resume.
  echo '{"deployment_id":"aa11","gitops_branch":"main","k":"s3cret"}' > "$d/v.json"
  KEY="$d/key1" seal "$d/v.json" "$d/v.sealed" > /dev/null 2>&1; rm -f "$d/v.out"
  KEY="$d/key1" unseal "$d/v.sealed" "$d/v.out" > /dev/null 2>&1 && cmp -s "$d/v.json" "$d/v.out" && ! grep -q -F s3cret "$d/v.sealed" \
    && echo "ok   seal: the sealed document opens to the same document with the same key, and does not show it" || { echo "FAIL seal"; failed=1; }
  KEY="$d/key2" case_ "unseal: another key fails" 1 "" unseal "$d/v.sealed" "$d/v.other"
  rm -rf "$d/fl" "$d/st"; mkdir -p "$d/fl"; cp "$d/doc.json" "$d/fl/aa11-vars.json"
  PREV_ID=aa11 FLIGHT_DIR="$d/fl" FIRE_BODY="$d/body.json" KEY="$d/key1" case_ "store: the body and the sealed document are written" 0 "" store "$d/st"
  rm -f "$d/fl/aa11-vars.json"
  PREV_ID=aa11 FLIGHT_DIR="$d/fl" FIRE_BODY="$d/body.json" KEY="$d/key1" case_ "store: a variables document that is not kept fails" 1 "" store "$d/st3"
  rm -rf "$d/fl"; mkdir -p "$d/fl"
  PREV_ID=aa11 FLIGHT_DIR="$d/fl" KEY="$d/key1" case_ "resume-check: the stored flight of the candidate that wiped PREV_ID passes" 0 "" resume_check "$d/st" 20261124T100000Z-2222222
  cmp -s "$d/fl/aa11-vars.json" "$d/doc.json" && echo "ok   resume-check: the variables document of PREV_ID is back where the sweep reads it" || { echo "FAIL resume-check document"; failed=1; }
  PREV_ID=aa11 FLIGHT_DIR="$d/fl" KEY="$d/key1" case_ "resume-check: the stored flight of another candidate fails" 1 "" resume_check "$d/st" 20261124T100000Z-3333333
  PREV_ID=aa11 FLIGHT_DIR="$d/fl" KEY="$d/key2" case_ "resume-check: a document sealed with another key fails" 1 "" resume_check "$d/st" 20261124T100000Z-2222222
  PREV_ID=zz99 FLIGHT_DIR="$d/fl" KEY="$d/key1" case_ "resume-check: the stored document of another deployment fails" 1 "" resume_check "$d/st" 20261124T100000Z-2222222
  PREV_ID=aa11 FLIGHT_DIR="$d/fl" KEY="$d/key1" case_ "resume-check: no stored files are not measured" 3 "" resume_check "$d/none-dir" 20261124T100000Z-2222222
  # A planted artifact: the genuine vars.sealed and flight.sig with another body (an outsider's node key), or without the signature.
  rm -rf "$d/st-changed" "$d/st-nosig"; cp -r "$d/st" "$d/st-changed"; cp -r "$d/st" "$d/st-nosig"; rm -f "$d/st-nosig/flight.sig"
  jq -c '.sshPublicKey = "ssh-ed25519 AAAAoutsider o"' "$d/body.json" > "$d/st-changed/body.json"
  PREV_ID=aa11 FLIGHT_DIR="$d/fl" KEY="$d/key1" case_ "resume-check: a stored body.json that is not the one the flight signed fails" 1 "" resume_check "$d/st-changed" 20261124T100000Z-2222222
  PREV_ID=aa11 FLIGHT_DIR="$d/fl" KEY="$d/key1" case_ "resume-check: a stored flight without its signature is not measured" 3 "" resume_check "$d/st-nosig" 20261124T100000Z-2222222
  printf '{"artifacts":[{"expired":false,"created_at":"2026-11-20T10:00:00Z","workflow_run":{"id":11,"repository_id":7,"head_repository_id":7,"head_branch":"main"}},{"expired":false,"created_at":"2026-11-21T10:00:00Z","workflow_run":{"id":22,"repository_id":7,"head_repository_id":7,"head_branch":"main"}},{"expired":true,"created_at":"2026-11-22T10:00:00Z","workflow_run":{"id":33,"repository_id":7,"head_repository_id":7,"head_branch":"main"}}]}\n' > "$d/arts"
  printf '{"id":22,"path":".github/workflows/release-flight.yaml","event":"workflow_dispatch"}\n' > "$d/run-ok"
  jq -c '.path = ".github/workflows/other.yaml"' "$d/run-ok" > "$d/run-wf"; jq -c '.event = "pull_request"' "$d/run-ok" > "$d/run-ev"
  rm -f "$d/arts.args"; STUB_GH="$d/arts" STUB_GH_RUN="$d/run-ok" STUB_GH_DIR="$d/st" case_ "stored: the newest artifact that has not expired is downloaded" 0 "" stored aa11 "$d/dl"
  grep -q -F -x "run download 22 -R openova-io/openova -n flight-aa11 -D $d/dl" "$d/arts.args" && cmp -s "$d/dl/body.json" "$d/body.json" \
    && echo "ok   stored: run 22, the newest that has not expired, and its files" || { echo "FAIL stored: $(cat "$d/arts.args")"; failed=1; }
  jq -c '.artifacts |= map(.expired = true)' "$d/arts" > "$d/arts-old"
  STUB_GH="$d/arts-old" STUB_GH_DIR="$d/st" case_ "stored: only expired artifacts are not found" 3 "" stored aa11 "$d/dl2"
  STUB_GH="$d/arts" STUB_GH_RUN="$d/run-ok" case_ "stored: a download that fails is not found" 3 "" stored aa11 "$d/dl3"
  # Newer artifacts of the same name that a fork's pull request or a run on another branch uploaded are not taken.
  jq -c '.artifacts += [{"expired":false,"created_at":"2026-11-23T10:00:00Z","workflow_run":{"id":44,"repository_id":7,"head_repository_id":99,"head_branch":"main"}}]' "$d/arts" > "$d/arts-fork"
  jq -c '.artifacts += [{"expired":false,"created_at":"2026-11-23T10:00:00Z","workflow_run":{"id":55,"repository_id":7,"head_repository_id":7,"head_branch":"wp/x"}}]' "$d/arts" > "$d/arts-branch"
  st22() { rm -f "$1.args"; STUB_GH="$1" stored aa11 "$2" && grep -q -F -x "run download 22 -R openova-io/openova -n flight-aa11 -D $2" "$1.args"; }
  STUB_GH_RUN="$d/run-ok" STUB_GH_DIR="$d/st" case_ "stored: a newer artifact that the pull request of a fork uploaded is not taken" 0 "" st22 "$d/arts-fork" "$d/dl4"
  STUB_GH_RUN="$d/run-ok" STUB_GH_DIR="$d/st" case_ "stored: a newer artifact that a run on another branch uploaded is not taken" 0 "" st22 "$d/arts-branch" "$d/dl5"
  STUB_GH="$d/arts" STUB_GH_RUN="$d/run-wf" STUB_GH_DIR="$d/st" case_ "stored: an artifact that another workflow stored is refused" 1 "" stored aa11 "$d/dl6"
  STUB_GH="$d/arts" STUB_GH_RUN="$d/run-ev" STUB_GH_DIR="$d/st" case_ "stored: an artifact of a run that is no dispatch is refused" 1 "" stored aa11 "$d/dl7"
  # The runner's local flight store in place of the artifacts API: store puts the three files there, stored takes them back without gh.
  rm -rf "$d/fl" "$d/fs" "$d/arts.args"; mkdir -p "$d/fl"; cp "$d/doc.json" "$d/fl/aa11-vars.json"; : > "$d/fs-file"
  OWNCI_FLIGHT_RUN=run1 OWNCI_FLIGHT_STORE="$d/fs" PREV_ID=aa11 FLIGHT_DIR="$d/fl" FIRE_BODY="$d/body.json" KEY="$d/key1" case_ "store: with a flight store, the three files are put in it" 0 "" store "$d/st4"
  OWNCI_FLIGHT_RUN=run1 OWNCI_FLIGHT_STORE="$d/fs-file" PREV_ID=aa11 FLIGHT_DIR="$d/fl" FIRE_BODY="$d/body.json" KEY="$d/key1" case_ "store: a flight store that cannot keep them fails" 1 "" store "$d/st5"
  OWNCI_FLIGHT_STORE="$d/fs2" PREV_ID=aa11 FLIGHT_DIR="$d/fl" FIRE_BODY="$d/body.json" KEY="$d/key1" case_ "store: a flight store without the run it belongs to fails" 1 "" store "$d/st6"
  for fr in run2 run1; do OWNCI_FLIGHT_RUN=$fr OWNCI_FLIGHT_STORE="$d/fs" PREV_ID=aa11 FLIGHT_DIR="$d/fl" FIRE_BODY="$d/body.json" KEY="$d/key1" \
    case_ "store: a flight store a run that did not finish left is refused ($fr)" 1 "" store "$d/st7"; done
  OWNCI_FLIGHT_RUN=run2 OWNCI_FLIGHT_STORE="$d/fs" case_ "stored: the flight store of another run is refused" 1 "" stored aa11 "$d/dl10"
  OWNCI_FLIGHT_RUN=run1 OWNCI_FLIGHT_STORE="$d/fs" STUB_GH="$d/arts" STUB_GH_RUN="$d/run-ok" STUB_GH_DIR="$d/st" case_ "stored: with a flight store, the flight is taken from it" 0 "" stored aa11 "$d/dl8"
  OWNCI_FLIGHT_RUN=run1 OWNCI_FLIGHT_STORE="$d/fs-none" STUB_GH="$d/arts" STUB_GH_RUN="$d/run-ok" STUB_GH_DIR="$d/st" case_ "stored: a flight store without the flight is not found" 3 "" stored aa11 "$d/dl9"
  [ ! -e "$d/arts.args" ] && cmp -s "$d/dl8/body.json" "$d/body.json" && cmp -s "$d/dl8/vars.sealed" "$d/st4/vars.sealed" && cmp -s "$d/dl8/flight.sig" "$d/st4/flight.sig" \
    && echo "ok   stored: the flight store's files, and no call of the artifacts API" || { echo "FAIL stored from the flight store"; failed=1; }
  rm -rf "$d/fl"; mkdir -p "$d/fl"
  PREV_ID=aa11 FLIGHT_DIR="$d/fl" KEY="$d/key1" case_ "resume-check: the flight taken from the flight store passes" 0 "" resume_check "$d/dl8" 20261124T100000Z-2222222
  # The fire after the wipe: the clean sweep of PREV_ID, the pre-flight on its document, and the POST of the stored body.
  rm -rf "$d/fl"; mkdir -p "$d/fl"; cp "$d/doc.json" "$d/fl/aa11-vars.json"
  printf '{"id":"ff66"}\n' > "$d/created"
  PREV_ID=aa11 FLIGHT_DIR="$d/fl" REPO_ROOT="$d/root" FIRE_BODY="$d/body.json" STUB_REPORT="$d/clean.json" STUB_SWEEP=0 \
    case_ "fire: the stored body after a clean sweep is created" 0 "201 @created" fire t1 omani.works
  [ "$(jq -cS . "$d/plan.data" 2>/dev/null)" = "$(jq -cS . "$d/body.json")" ] && grep -q -x DEPLOYMENT_ID=ff66 "$d/out" \
    && echo "ok   fire: the POST carries the stored body as it is" || { echo "FAIL fire body: $(cat "$d/plan.data" 2>&1)"; failed=1; }
  PREV_ID=aa11 FLIGHT_DIR="$d/fl" REPO_ROOT="$d/root" FIRE_BODY="$d/body.json" STUB_REPORT="$d/live.json" STUB_SWEEP=1 \
    case_ "fire: leftovers in the sweep refuse the fire" 1 "201 @created" fire t1 omani.works
  PREV_ID=aa11 FLIGHT_DIR="$d/fl" REPO_ROOT="$d/root" FIRE_BODY="$d/body.json" STUB_REPORT="$d/clean.json" STUB_SWEEP=0 \
    case_ "fire: a stored body that names another FQDN refuses the fire" 1 "201 @created" fire t2 omani.works
  # The cloud-init log of a failed install, read before any wipe of it: kept, or sealed; the answer that the API holds
  # none passes and keeps nothing; every other answer is not measured.
  EVID_DIR="$d/ev2" case_ "cloudinit-log: the log the API serves is kept" 0 "200 @cilog" cloudinit_log ff66
  cmp -s "$d/ev2/ff66-cloudinit.log" "$d/cilog" && echo "ok   cloudinit-log: kept as <id>-cloudinit.log" || { echo "FAIL cloudinit-log"; failed=1; }
  rm -rf "$d/cs"; EVID_DIR="$d/ev3" KEY="$d/key1" case_ "cloudinit-log: with a folder, the log the API serves is stored sealed" 0 "200 @cilog" cloudinit_log ff66 "$d/cs"
  if [ "$(ls "$d/cs" 2>&1)" = ff66-cloudinit.log.sealed ] && [ ! -e "$d/ev3" ] && ! grep -q -F s3cret-of-the-boot "$d/cs/ff66-cloudinit.log.sealed" \
      && KEY="$d/key1" unseal_file "$d/cs/ff66-cloudinit.log.sealed" "$d/cs.out" > /dev/null && cmp -s "$d/cs.out" "$d/cilog"; then
    echo "ok   cloudinit-log: the stored file is sealed, not the clear text, no clear copy is left, and the key opens it"
  else echo "FAIL cloudinit-log sealed: $(ls "$d/cs" "$d/ev3" 2>&1 | tr '\n' ' ')"; failed=1; fi
  # Another key: about one in 256 wrong keys decrypts to a last block that looks padded, so openssl then ends 0 over noise.
  # What must hold with every key is that the log does not come out.
  rm -f "$d/cs.other"; KEY="$d/key2" unseal_file "$d/cs/ff66-cloudinit.log.sealed" "$d/cs.other" > /dev/null || [ ! -e "$d/cs.other" ] || { echo "FAIL unseal: a refusal left a file"; failed=1; }
  if [ -s "$d/cilog" ] && ! cmp -s "$d/cs.other" "$d/cilog" && ! grep -q -a -F s3cret-of-the-boot "$d/cs.other" 2>/dev/null; then echo "ok   unseal: the sealed cloud-init log does not open with another key"
  else echo "FAIL unseal: the sealed cloud-init log opens with another key"; failed=1; fi
  EVID_DIR="$d/ev4" KEY="$d/absent" case_ "cloudinit-log: a log that cannot be sealed is not measured" 3 "200 @cilog" cloudinit_log ff66 "$d/cs4"
  EVID_DIR="$d/ev4" case_ "cloudinit-log: the answer that the deployment holds none passes" 0 "404 @nolog" cloudinit_log ff66
  [ ! -e "$d/ev4" ] && grep -q -x -F "NO CLOUD-INIT LOG ff66: the API answers that it holds none (HTTP 404 no-cloudinit-log; an install before #3132, or one that never uploaded)" "$d/out" \
    && echo "ok   cloudinit-log: the answer that it holds none keeps nothing and says so" || { echo "FAIL cloudinit-log none: $(cat "$d/out")"; failed=1; }
  printf '' > "$d/empty"
  for c in "000 no answer" "401 no login" "403 no access" "500 a server error" "502 a gateway error" "404 a 404 that is not the answer of no log" "200 an empty log"; do
    f="$d/none"; [ "${c%% *}" != 200 ] || f="$d/empty"
    EVID_DIR="$d/ev5" case_ "cloudinit-log: ${c#* } is not measured" 3 "${c%% *} $f" cloudinit_log ff66
  done
  [ ! -e "$d/ev5" ] && echo "ok   cloudinit-log: an answer that is not measured keeps no file" || { echo "FAIL cloudinit-log kept a file: $(ls "$d/ev5")"; failed=1; }
  # One log per node: the API names the nodes that sent a log in the header of its answer, and each log is kept under the
  # name of its node; a node without a log is named in the record. Two regions of one install, each with one control plane.
  local na=one-a-catalyst-t1-omani-works-cp1 nb=catalyst-t1-omani-works-two-b-cp1 two="$d/fl2"
  printf 'first boot of region a\n' > "$d/logA"; printf 'first boot of region b\n' > "$d/logB"; cp "$d/logB" "$d/both"
  printf 'HTTP/2 200\r\nx-catalyst-cloudinit-nodes: %s,%s\r\n\r\n' "$nb" "$na" > "$d/both.hdr"
  cp "$d/logB" "$d/onlyb"; printf 'HTTP/2 200\r\nX-Catalyst-Cloudinit-Nodes: %s\r\n\r\n' "$nb" > "$d/onlyb.hdr"
  cp "$d/logB" "$d/badname"; printf 'HTTP/2 200\r\nX-Catalyst-Cloudinit-Nodes: ../%s\r\n\r\n' "$nb" > "$d/badname.hdr"
  rm -rf "$two"; mkdir -p "$two" "$d/logroot/infra/providers/ph" "$d/logroot/infra/providers/pw"
  printf '%s\n' '  control_plane_count = var.ha_enabled ? 3 : 1' '    "${r.cloud_region}-${i}" => r' '  name         = "catalyst-x-${each.key}-cp1"' '        for i in range(r.worker_count) : {' > "$d/logroot/infra/providers/ph/main.tf"
  printf '%s\n' '      for i in range(r.worker_count > 0 ? r.worker_count : 3) : {' > "$d/logroot/infra/providers/pw/main.tf"
  local PREFLIGHT_PRODUCT_ROOT="$d/logroot"
  echo '{"provider":"ph","ha_enabled":false,"regions":[{"code":"one-a","cloud_region":"one","worker_count":1},{"code":"two-b","cloud_region":"two","worker_count":0}]}' > "$two/cc33-vars.json"
  has_line() { # has_line <name> <line> <file>
    if grep -q -x -F -- "$2" "$3" 2>/dev/null; then echo "ok   $1"; else echo "FAIL $1: no line '$2' in: $(tr '\n' '|' < "$3" 2>&1)"; failed=1; fi
  }
  EVID_DIR="$d/n1" FLIGHT_DIR="$two" case_ "wipe: an install of two regions is wiped once the log of each node is kept" 0 "200 @both;200 @logB;200 @logA;202 @none" wipe cc33 t1.omani.works
  if cmp -s "$d/n1/cc33-cloudinit-$na.log" "$d/logA" && cmp -s "$d/n1/cc33-cloudinit-$nb.log" "$d/logB" && [ -s "$d/n1/cc33-cloudinit.log" ] \
      && grep -q -x -F "${API}/cc33/cloudinit-log?node=$na" "$d/plan.urls" && [ "$(tail -n 1 "$d/plan.urls")" = "${API}/cc33/wipe" ]; then
    echo "ok   wipe: one file per node that sent a log, with the node's name, before the wipe is sent"
  else echo "FAIL wipe per node: $(ls "$d/n1" 2>&1 | tr '\n' ' ')"; failed=1; fi
  has_line "wipe: the record names the node whose log is kept" "$na: log kept, cc33-cloudinit-$na.log" "$d/n1/cc33-cloudinit-nodes.txt"
  has_line "wipe: the record names the worker, which sends no log" "one-a-w1: no log of its own: a worker sends none" "$d/n1/cc33-cloudinit-nodes.txt"
  [ "$(wc -l < "$d/n1/cc33-cloudinit-nodes.txt")" -eq 3 ] && echo "ok   wipe: the record names no control plane that sent its log as one without" || { echo "FAIL record: $(cat "$d/n1/cc33-cloudinit-nodes.txt")"; failed=1; }
  for c in "502 none a gateway error" "404 none no log under its name" "200 empty an empty log"; do
    f="${c#* }"; EVID_DIR="$d/n2" FLIGHT_DIR="$two" case_ "wipe: the log of a named node that is not measured (${f#* }) refuses" 1 "200 @both;200 @logB;${c%% *} @${f%% *};202 @none" wipe cc33 t1.omani.works
    ! grep -q '/wipe$' "$d/plan.urls" && grep -q -F "node $na" "$d/out" && echo "ok   wipe: not sent, and the node is named" || { echo "FAIL wipe sent without a node's log: $(tr '\n' ' ' < "$d/out")"; failed=1; }
  done
  EVID_DIR="$d/n3" FLIGHT_DIR="$two" case_ "cloudinit-log: a region whose node sent no log does not stop it" 0 "200 @onlyb;200 @logB" cloudinit_log cc33
  has_line "cloudinit-log: the record names the control plane without a log" "one-a-cp1: NO LOG of its own: the API holds none of this control plane" "$d/n3/cc33-cloudinit-nodes.txt"
  EVID_DIR="$d/n4" FLIGHT_DIR="$two" case_ "cloudinit-log: the answer that the API holds none, with a variables document, passes" 0 "404 @nolog" cloudinit_log cc33
  has_line "cloudinit-log: the record then names every requested control plane" "two-b-cp1: NO LOG of its own: the API holds none of this control plane" "$d/n4/cc33-cloudinit-nodes.txt"
  EVID_DIR="$d/n5" case_ "cloudinit-log: a node name that is no file name is not measured" 3 "200 @badname;200 @logB" cloudinit_log cc33
  if grep -q -x -F "CLOUD-INIT LOG NOT MEASURED cc33: the API names a node with characters outside a-z, 0-9 and -" "$d/out" && ! grep -q -F '?node=' "$d/plan.urls"; then
    echo "ok   cloudinit-log: the bad node name is the reason given, and no log is asked for under it"
  else echo "FAIL cloudinit-log bad node name: $(tr '\n' ' ' < "$d/out") $(tr '\n' ' ' < "$d/plan.urls")"; failed=1; fi
  # A deployment on two clouds keeps one variables document per provider group: the record names the nodes of both.
  mkdir -p "$d/fl3"; echo '{"provider":"ph","ha_enabled":false,"regions":[{"code":"one-a","cloud_region":"one","worker_count":1}]}' > "$d/fl3/cc33-vars.json"
  echo '{"provider":"pw","ha_enabled":false,"regions":[{"code":"two-b","cloud_region":"two","worker_count":0}]}' > "$d/fl3/cc33-vars.2.json"
  EVID_DIR="$d/n8" FLIGHT_DIR="$d/fl3" case_ "wipe: a deployment on two clouds is wiped once the logs are kept" 0 "404 @nolog;202 @none" wipe cc33 t1.omani.works
  [ "$(grep -o '^[^:]*' "$d/n8/cc33-cloudinit-nodes.txt" | tr '\n' ' ')" = "one-a-cp1 one-a-w1 two-b-cp1 two-b-w1 two-b-w2 two-b-w3 " ] \
    && echo "ok   wipe: the record names the nodes of the document of every provider group" || { echo "FAIL record of two provider groups: $(cat "$d/n8/cc33-cloudinit-nodes.txt")"; failed=1; }
  EVID_DIR="$d/n9" FLIGHT_DIR="$d/fl3" case_ "cloudinit-log: a log of the second cloud counts for its own region" 0 "200 @onlyb;200 @logB" cloudinit_log cc33
  [ "$(sed -n 's/: NO LOG of its own.*//p' "$d/n9/cc33-cloudinit-nodes.txt" | tr '\n' ' ')" = "one-a-cp1 " ] \
    && echo "ok   cloudinit-log: only the control plane of the first cloud is named without a log" || { echo "FAIL record of the second cloud: $(cat "$d/n9/cc33-cloudinit-nodes.txt")"; failed=1; }
  # High availability holds for the first region of each document, also when it is not the first document.
  mkdir -p "$d/fl4"; echo '{"provider":"pw","ha_enabled":true,"regions":[{"code":"two-b","cloud_region":"two","worker_count":1}]}' > "$d/fl4/cc33-vars.json"
  echo '{"provider":"ph","ha_enabled":true,"regions":[{"code":"one-a","cloud_region":"one","worker_count":1}]}' > "$d/fl4/cc33-vars.2.json"
  EVID_DIR="$d/n10" FLIGHT_DIR="$d/fl4" case_ "cloudinit-log: two clouds with high availability pass" 0 "404 @nolog" cloudinit_log cc33
  [ "$(grep -o '^[^:]*' "$d/n10/cc33-cloudinit-nodes.txt" | tr '\n' ' ')" = "two-b-cp1 two-b-w1 one-a-cp1 one-a-cp2 one-a-cp3 one-a-w1 " ] \
    && echo "ok   cloudinit-log: the control planes of the second cloud are named, each by its number" || { echo "FAIL high availability of the second cloud: $(cat "$d/n10/cc33-cloudinit-nodes.txt")"; failed=1; }
  # Which control plane has no log: a log counts for one region only, so it never hides the missing log of another.
  lost_() { # lost_ <name> <control planes without a log> <regions> <provider> <ha> <nodes whose log is kept>
    local lost; printf '{"provider":"%s","ha_enabled":%s,"regions":[%s]}\n' "$4" "$5" "$3" > "$d/lost.json"
    lost="$(FLIGHT_DIR="$d/absent" cloudinit_record cc33 "$d/lost" "$d/lost.json" "$6" | sed -n 's/: NO LOG of its own.*//p' | tr '\n' ' ')"
    if [ "$lost" = "$2" ]; then echo "ok   record: $1"; else echo "FAIL record: $1: without a log '$lost', want '$2'"; failed=1; fi
  }
  local ra='{"code":"one-a","cloud_region":"one"}' rb='{"code":"one-b","cloud_region":"one"}' fa='{"code":"ab","cloud_region":"ab1"}' fb='{"code":"ab-b","cloud_region":"ab1"}'
  lost_ "two logs of region b do not hide region a in the same cloud region" "one-a-cp1 " "$ra,$rb" pw false "catalyst-t1-0a-one-b-cp1-aaa111 catalyst-t1-0a-one-b-cp1-bbb222"
  lost_ "the log of ab-b is not one of ab" "ab-cp1 " "$fa,$fb" pw false "catalyst-t1-0a-ab-b-cp1-aaa111"
  lost_ "the log of ab is not one of ab-b" "ab-b-cp1 " "$fa,$fb" pw false "catalyst-t1-0a-ab-cp1-aaa111"
  lost_ "a name with only a cloud region that two regions share counts for none" "one-a-cp1 one-b-cp1 " "$ra,$rb" pw false "catalyst-t1-one-cp1"
  lost_ "a name with only the cloud region of one region counts for it" "one-a-cp1 " "$ra,{\"code\":\"b\",\"cloud_region\":\"two\"}" pw false "catalyst-t1-two-cp1"
  lost_ "a region code in the name of the install does not take the log" "two-b-cp1 " "$ra,{\"code\":\"two-b\",\"cloud_region\":\"two\"}" pw false "catalyst-two-b-0a-one-a-cp1-aaa111"
  lost_ "the further region in the same cloud region does not hide the first" "ab1-cp1 " '{"code":"ab1","cloud_region":"ab1"},{"code":"ab1-dataplane","cloud_region":"ab1"}' ph false "catalyst-t1-ab1-1-cp1"
  lost_ "a control plane made again does not hide another one of its region" "one-a-cp3 " "$ra" ph true "one-a-cp1-aaa111 one-a-cp1-bbb222 one-a-cp2-ccc333"
  EVID_DIR="$d/n6" FLIGHT_DIR="$d/absent" FIRE_BODY="$two/cc33-vars.json" case_ "cloudinit-log: without a document of the deployment the logs are kept" 0 "200 @onlyb;200 @logB" cloudinit_log cc33
  if grep -q -F "the nodes requested for cc33 are not known" "$d/out" && [ "$(cat "$d/n6/cc33-cloudinit-nodes.txt")" = "$nb: log kept, cc33-cloudinit-$nb.log" ]; then
    echo "ok   cloudinit-log: it says that the requested nodes are not known, and never reads the body of the next install"
  else echo "FAIL cloudinit-log unknown nodes: $(tr '\n' ' ' < "$d/out")"; failed=1; fi
  # The install just fired: its request body names the nodes. High availability: three control planes in the first region.
  echo '{"haEnabled":true,"regions":[{"provider":"ph","code":"one-a","cloudRegion":"one","workerCount":0},{"provider":"pw","code":"x","cloudRegion":"two-b","workerCount":0}]}' > "$d/body2.json"
  EVID_DIR="$d/n7" FLIGHT_DIR="$d/absent" KEY="$d/key1" case_ "cloudinit-log: with a folder and the request body, the log of each node is stored sealed" 0 "200 @both;200 @logB;200 @logA" cloudinit_log cc33 "$d/n7s" "$d/body2.json"
  if [ "$(ls "$d/n7s" | tr '\n' ' ')" = "$(printf '%s\n' cc33-cloudinit.log.sealed "cc33-cloudinit-$na.log.sealed" "cc33-cloudinit-$nb.log.sealed" cc33-cloudinit-nodes.txt | sort | tr '\n' ' ')" ] \
      && [ ! -e "$d/n7" ] && KEY="$d/key1" unseal_file "$d/n7s/cc33-cloudinit-$na.log.sealed" "$d/n7.out" > /dev/null && cmp -s "$d/n7.out" "$d/logA"; then
    echo "ok   cloudinit-log: one sealed file per node and the record, no clear copy, and the key opens the file of a node"
  else echo "FAIL cloudinit-log sealed per node: $(ls "$d/n7s" "$d/n7" 2>&1 | tr '\n' ' ')"; failed=1; fi
  [ "$(grep -o '^[^:]*' "$d/n7s/cc33-cloudinit-nodes.txt" | tr '\n' ' ')" = "$nb $na one-a-cp2 one-a-cp3 x-w1 x-w2 x-w3 " ] \
    && echo "ok   cloudinit-log: the record names the two control planes of a region of three that sent no log, and the workers" || { echo "FAIL record of the request body: $(cat "$d/n7s/cc33-cloudinit-nodes.txt")"; failed=1; }
  unset PREFLIGHT_PRODUCT_ROOT
  # The modules of this tree say it in the words log_nodes reads: one of them makes three control planes with high
  # availability and names its further regions by the cloud region, and one makes three workers when none is asked.
  got="$(for f in "$REPO_ROOT"/infra/providers/*/main.tf; do f="${f%/main.tf}"; log_nodes "${f##*/}"; done | sort | uniq -c | awk '{print $2 "x" $1}' | tr '\n' ' ')"
  case "$got" in *'{"ha":1,"w":3,"further":false}x1 '*'{"ha":3,"w":0,"further":true}x1 '*) echo "ok   record: the modules of this tree say the nodes the record counts" ;;
    *) echo "FAIL record: the modules of this tree say $got"; failed=1 ;; esac
  # The canonical endpoints: every line of this script is read, and its only write calls are the canonical wipe and
  # create and the report of a decommission; the flight workflow makes no write call at all (its wipe and fire go
  # through this script). One added call of each form, in the middle of a copy of the script, turns the check red (the calls are put together here so that no
  # line of this test is itself a write call).
  local wf="${REPO_ROOT}/.github/workflows/release-flight.yaml" X=-X D=-d K='kube'ctl mid mu nm pair
  if writes "${BASH_SOURCE[0]}" canon > "$d/writes" && [ -s "$wf" ] && writes "$wf" > "$d/writes-wf" && ! grep -q -E 'nodePort|NodePort' "$wf"; then
    echo "ok   canon: the only write calls are the canonical wipe and create and the report of a decommission, and the workflow makes none of its own"
  else echo "FAIL canon: $(cat "$d/writes" "$d/writes-wf" 2>&1 | tr '\n' ' ')"; failed=1; fi
  # The two jobs that store cloud-init logs share the run directory: each uploads the folder of its own deployment only.
  awk '/^          name: cloudinit-log-/ { sub(/.*cloudinit-log-/, ""); id = $0; getline; print ($0 == "          path: ${{ env.RUN }}/cilog/" id "/") ? "own" : "shared:" $0 }' "$wf" > "$d/wf-paths"
  if [ "$(tr '\n' ' ' < "$d/wf-paths")" = "own own " ] && [ "$(grep -c 'sovereign-lifecycle.sh cloudinit-log ' "$wf")" = 2 ] \
      && [ "$(grep -c -E 'sovereign-lifecycle.sh cloudinit-log "\$(PREV_ID|ID)" "\$RUN/cilog/\$\1"' "$wf")" = 2 ]; then
    echo "ok   workflow: the artifact of a deployment holds the cloud-init logs of that deployment only"
  else echo "FAIL workflow: a cloud-init artifact takes more than the folder of its deployment: $(tr '\n' ' ' < "$d/wf-paths")"; failed=1; fi
  mid=$(( $(wc -l < "${BASH_SOURCE[0]}") / 2 ))
  for pair in "a POST given with $X|curl -sk $X POST \"\${API}/x\"" "a PUT given with $X|  curl -s $X PUT \"\${API}/x\"" \
      "a PATCH given with $X|  code=\$(http -o /dev/null $X PATCH \"\${API}/x\")" "a DELETE given with $X|http -o /dev/null $X DELETE \"\${API}/\${id}\"" \
      "a request with a body|  http -o /dev/null $D '{}' \"\${API}/x\"" "a delete of a cluster object|  $K -n catalyst delete pod x" "an apply to a cluster|$K apply -f x.yaml" \
      "a patch of a cluster object|  $K -n catalyst patch deploy x -p '{}'"; do
    nm="${pair%%|*}"; mu="${pair#*|}"
    awk -v n="$mid" -v l="$mu" '{print} NR == n {print l}' "${BASH_SOURCE[0]}" > "$d/mutant.sh"
    if ! writes "$d/mutant.sh" canon > "$d/writes" && grep -q -x -F "$((mid + 1)): ${mu}" "$d/writes"; then echo "ok   canon: one added write call, ${nm}, in the middle of the script, fails"
    else echo "FAIL canon: the added call '${mu}' passed: $(tr '\n' ' ' < "$d/writes")"; failed=1; fi
  done
  grep -E '^  code=\$\(http -o ' "${BASH_SOURCE[0]}" | grep -F '"${API}")' > "$d/create-line"
  awk -v n="$mid" -v f="$d/create-line" 'BEGIN {getline l < f} {print} NR == n {print l}' "${BASH_SOURCE[0]}" > "$d/mutant.sh"
  if [ "$(grep -c . "$d/create-line")" = 1 ] && ! writes "$d/mutant.sh" canon > "$d/writes"; then echo "ok   canon: a second canonical create fails"
  else echo "FAIL canon: a second canonical create passed"; failed=1; fi
  awk '{print} /^  code=.*\/decommissioned"\)$/' "${BASH_SOURCE[0]}" > "$d/mutant.sh"
  if ! cmp -s "$d/mutant.sh" "${BASH_SOURCE[0]}" && ! writes "$d/mutant.sh" canon > "$d/writes"; then echo "ok   canon: a second report of a decommission fails"
  else echo "FAIL canon: a second report of a decommission passed"; failed=1; fi
  awk -v x="$X" '/^  code=\$\(http -o "\$out" / { sub(" " x " POST ", " " x " POST " x " DELETE ") } {print}' "${BASH_SOURCE[0]}" > "$d/mutant.sh"
  if ! cmp -s "$d/mutant.sh" "${BASH_SOURCE[0]}" && ! writes "$d/mutant.sh" canon > "$d/writes"; then echo "ok   canon: the canonical create with a second method fails"
  else echo "FAIL canon: the canonical create with a second method passed"; failed=1; fi
  now="$(date -u +%s)"; new="$(date -u -d "@$((now - 3 * 86400))" +%FT%TZ)"; old="$(date -u -d "@$((now - 8 * 86400))" +%FT%TZ)"
  case_ "rules week: 8 days old passes" 0 "" rules week "$old" false "$x2" "$x1" 1
  case_ "rules week: 3 days old fails" 1 "" rules week "$new" false "$x2" "$x1" 1
  case_ "rules week: stage_exit, the second flight of the standing candidate, 3 days old, passes" 0 "" rules week "$new" true "$x1" "$x1" 1
  case_ "rules week: stage_exit with another candidate inside the week fails" 1 "" rules week "$new" true "$x2" "$x1" 1
  case_ "rules week: stage_exit, a third flight of the standing candidate, fails" 1 "" rules week "$new" true "$x1" "$x1" 2
  case_ "rules week: stage_exit when no record names the standing installation fails" 1 "" rules week "$new" true "$x1" - 0
  case_ "rules week: three arguments are a usage error" 2 "" rules week "$new" true
  printf '{"gitops_branch":"rc/20261121T141543Z-1111111"}\n' > "$d/k1.json"; printf '{"gitops_branch":"main"}\n' > "$d/km.json"; printf '{"deployment_id":"aa11"}\n' > "$d/kn.json"
  case_ "rules kept: the standing deployment follows another candidate passes" 0 "" rules kept false "$x2" "$d/k1.json" "$x1" 1
  case_ "rules kept: the standing deployment follows the commit of the candidate, without stage_exit, fails" 1 "" rules kept false "$x1" "$d/k1.json" "$x1" 1
  case_ "rules kept: the standing deployment follows the candidate that no record names, without stage_exit, fails" 1 "" rules kept false "$x1" "$d/k1.json" - 0
  case_ "rules kept: stage_exit, the second flight in a row of the candidate the standing deployment follows, passes" 0 "" rules kept true "$x1" "$d/k1.json" "$x1" 1
  case_ "rules kept: stage_exit, a third flight in a row of the candidate the standing deployment follows, fails" 1 "" rules kept true "$x1" "$d/k1.json" "$x1" 2
  case_ "rules kept: stage_exit when no record names the standing installation fails" 1 "" rules kept true "$x1" "$d/k1.json" - 0
  case_ "rules kept: stage_exit, the standing deployment follows another candidate, fails" 1 "" rules kept true "$x2" "$d/k1.json" "$x2" 1
  case_ "rules kept: the standing deployment follows main passes" 0 "" rules kept false "$x1" "$d/km.json" - 0
  case_ "rules kept: stage_exit, the standing deployment follows main, fails" 1 "" rules kept true "$x1" "$d/km.json" "$x1" 1
  case_ "rules kept: a document without gitops_branch fails" 1 "" rules kept false "$x2" "$d/kn.json" - 0
  case_ "rules kept: a document that cannot be read fails" 1 "" rules kept false "$x1" "$d/absent.json" - 0
  case_ "rules kept: four arguments are a usage error" 2 "" rules kept false "$x1" "$d/k1.json"
  local w wt ww wn
  for w in "2026-11-24T18:30:00Z|0|a Tuesday 22:30 Muscat time, down until 03:30," "2026-11-26T20:00:00Z|0|Friday 00:00 Muscat time, the weekend," \
      "2026-11-28T12:00:00Z|0|a Saturday 16:00 Muscat time, the weekend," "2026-11-24T21:30:00Z|1|Wednesday 01:30 Muscat time, down past 06:00," \
      "2026-11-24T10:00:00Z|1|a Tuesday 14:00 Muscat time," "2026-11-26T17:00:00Z|1|a Thursday 21:00 Muscat time," \
      "2026-11-28T22:30:00Z|1|Sunday 02:30 Muscat time, down past 06:00,"; do
    IFS='|' read -r wt ww wn <<< "$w"
    RULES_NOW="$(date -u -d "$wt" +%s)" case_ "rules window: $wn $([ "$ww" = 0 ] && echo passes || echo fails)" "$ww" "" rules window
  done
  r="$d/repo"; mkdir -p "$r/infra/providers"; git init -q "$r" 2>/dev/null; echo a > "$r/a"
  g() { git -C "$r" -c user.name=t -c user.email=t@t -c commit.gpgsign=false -c core.hooksPath=/dev/null "$@" > /dev/null 2>&1; }
  g add -A; g commit -qm 1; c1="$(git -C "$r" rev-parse HEAD)"; echo b > "$r/infra/providers/x"; g add -A; g commit -qm 2
  REPO_ROOT="$r" RULES_HEAD=HEAD case_ "rules due: no first-boot file changed passes" 0 "" rules due HEAD "$old"
  REPO_ROOT="$r" RULES_HEAD=HEAD case_ "rules due: a first-boot file changed, 8 days old, fails" 1 "" rules due "$c1" "$old"
  REPO_ROOT="$r" RULES_HEAD=HEAD case_ "rules due: a first-boot file changed, 3 days old, passes" 0 "" rules due "$c1" "$new"
  REPO_ROOT="$r" RULES_HEAD=HEAD case_ "rules due: an installation time that cannot be read fails" 1 "" rules due "$c1" -
  case_ "rules due: no record of the standing installation fails" 1 "" rules due - -
  echo "200 $d/list" > "$d/plan"; rm -f "$d/plan.n"; PATH="$d/bin:$PATH" STUB_PLAN="$d/plan" standing > "$d/out" 2>&1
  [ "$(cat "$d/out")" = "aa11 ready t1.omani.works 2026-11-20T10:00:00Z" ] && echo "ok   standing: only the live deployment, as one line" \
    || { echo "FAIL standing: $(cat "$d/out")"; failed=1; }
  [ "$(FIRE_REQUEST='{"qaTestEnabled":true,"x":"y"}' request_body t1 omani.works | jq -c '[.qaTestEnabled, .x, .sovereignFQDN]')" = '[true,"y","t1.omani.works"]' ] \
    && echo "ok   request body: the keys of FIRE_REQUEST replace and add keys" || { echo "FAIL request body"; failed=1; }
  printf '{"regions":[{"provider":"p1","cloudRegion":"ra","workerCount":5},{"provider":"p1","cloudRegion":"rb","code":"cb","workerCount":0}]}\n' > "$d/nb.json"
  got="$(PREFLIGHT_PRODUCT_ROOT="$d/root" nodes "$d/nb.json" 2>&1)"
  [ "$got" = "px-ra-rtz-prod=7,px-cb-rtz-prod=5" ] && echo "ok   nodes: the region ids and the counts flight-sweep.sh reads from the body" || { echo "FAIL nodes: $got"; failed=1; }
  got="$(PREFLIGHT_PRODUCT_ROOT="$d/root" providers "$d/nb.json" 2>&1)"
  [ "$got" = "px-ra-rtz-prod=p1,px-cb-rtz-prod=p1" ] && echo "ok   providers: the provider the body names, per region id of nodes" || { echo "FAIL providers: $got"; failed=1; }
  printf '{"regions":[{"provider":"p2","cloudRegion":"ra"}]}\n' > "$d/n2.json"
  PREFLIGHT_PRODUCT_ROOT="$d/root" case_ "nodes: a body the program cannot measure is not measured" 3 "" nodes "$d/n2.json"
  printf '{"regions":[{"provider":"p1","cloudRegion":"ra"},{"provider":"p2","cloudRegion":"rb"}]}\n' > "$d/n3.json"
  PREFLIGHT_PRODUCT_ROOT="$d/root" case_ "nodes: a body with one region of a provider the program does not know is not measured" 3 "" nodes "$d/n3.json"
  PREFLIGHT_PRODUCT_ROOT="$d/root" case_ "providers: a body whose region ids are not measured gives none" 3 "" providers "$d/n3.json"
  printf '{"regions":[{"provider":"p1","cloudRegion":"ra","workerCount":5},{"provider":"p3","cloudRegion":"rb","controlPlaneSize":"c","workerCount":3},{"provider":"p3","cloudRegion":"rc","controlPlaneSize":"c"}]}\n' > "$d/n4.json"
  got="$(PREFLIGHT_PRODUCT_ROOT="$d/root" nodes "$d/n4.json" 2>&1) $(PREFLIGHT_PRODUCT_ROOT="$d/root" providers "$d/n4.json" 2>&1)"
  [ "$got" = "px-ra-rtz-prod=7,py-rb-rtz-prod=4,py-rc-rtz-prod=1 px-ra-rtz-prod=p1,py-rb-rtz-prod=p3,py-rc-rtz-prod=p3" ] \
    && echo "ok   nodes: the regions of a body on two providers have the ids and the counts of their own provider" || { echo "FAIL nodes on two providers: $got"; failed=1; }
  # requested: the same values from the record of the deployment. The stand-in for kubectl gives STUB_KUBECTL_DOC.
  req_() { # req_ <name> <wanted exit> <wanted standard output, the two lines joined by a space> <wanted words on standard error>
    got="$(PATH="$d/bin:$PATH" PREFLIGHT_PRODUCT_ROOT="$d/root" STUB_KUBECTL_DOC="$d/rec.json" GATE_PARENT_KUBECONFIG="${PK-$d/ka}" requested "${ID-aa11}" 2> "$d/err")"; r=$?
    if [ "$r" = "$2" ] && [ "${got//$'\n'/ }" = "$3" ] && if [ "$2" = 0 ]; then [ ! -s "$d/err" ]; else grep -q -F -- "$4" "$d/err"; fi; then echo "ok   requested: $1"
    else echo "FAIL requested: $1: exit $r, $got, $(cat "$d/err")"; failed=1; fi
  }
  : > "$d/err"; local r
  local n1="nodes=px-ra-rtz-prod=7,px-cb-rtz-prod=5" p1="providers=px-ra-rtz-prod=p1,px-cb-rtz-prod=p1"
  local n4="nodes=px-ra-rtz-prod=7,py-rb-rtz-prod=4,py-rc-rtz-prod=1" p4="providers=px-ra-rtz-prod=p1,py-rb-rtz-prod=p3,py-rc-rtz-prod=p3"
  jq -c '{id: "aa11", request: .}' "$d/nb.json" > "$d/rec.json"; req_ "the record of an installation on one provider" 0 "$n1 $p1" ""
  jq -c '{id: "aa11", request: {provider: "p1", regions: [.regions[] | del(.provider)]}}' "$d/nb.json" > "$d/rec.json"
  req_ "a region that names no provider has the one of the request" 0 "$n1 $p1" ""
  jq -c '{id: "aa11", request: .}' "$d/n4.json" > "$d/rec.json"; req_ "the record of an installation on two providers, another count per region" 0 "$n4 $p4" ""
  NODES_REQUESTED="x=9" req_ "the nodes given by hand win, the providers come from the record" 0 "nodes=x=9 $p4" ""
  PROVIDERS_REQUESTED="x=p9" req_ "the providers given by hand win, the nodes come from the record" 0 "$n4 providers=x=p9" ""
  PK="" ID="" NODES_REQUESTED="x=9" PROVIDERS_REQUESTED="x=p9" req_ "with both given by hand nothing is read" 0 "nodes=x=9 providers=x=p9" ""
  ID="" req_ "no deployment id is not measured" 3 "nodes= providers=" "no deployment id is given"
  ID="../aa11" req_ "an id with a path in it is refused" 3 "nodes= providers=" "not of the form"
  PK="" NODES_REQUESTED="x=9" req_ "without access to the parent the value given by hand stays" 3 "nodes=x=9 providers=" "no kubeconfig of the parent"
  jq -c '{id: "aa11", request: .}' "$d/n3.json" > "$d/rec.json"
  req_ "a provider the tooling does not know is named and gives no number" 3 "nodes= providers=" 'unknown provider "p2"'
  echo '{"id":"aa11"}' > "$d/rec.json"; req_ "a record without a request is not measured" 3 "nodes= providers=" "no record with a request"
  rm -f "$d/rec.json"; req_ "a record that cannot be read is not measured" 3 "nodes= providers=" "no record with a request"
  # The gate workflow hands the suite what requested printed, and a value given at dispatch before it.
  local gate="$REPO_ROOT/.github/workflows/foundation-gate.yaml"
  if grep -q -F 'bash scripts/sovereign-lifecycle.sh requested "$DEPLOYMENT_ID"' "$gate" \
    && grep -q -F 'ACCEPT_NODES_REQUESTED: ${{ inputs.nodes_requested || steps.requested.outputs.nodes }}' "$gate" \
    && grep -q -F 'ACCEPT_PROVIDERS_REQUESTED: ${{ inputs.providers_requested || steps.requested.outputs.providers }}' "$gate"; then
    echo "ok   requested: the gate workflow hands its values to the suite"; else echo "FAIL requested: the gate workflow does not hand its values to the suite"; failed=1; fi
  [ "$(FIRE_REQUEST='{"regions":[{"workerCount":7},{"cloudRegion":"rx"}]}' request_body t1 omani.works | jq -c '[.regions[] | [.workerCount, .cloudRegion == "rx", (.provider | length > 0)]]')" = '[[7,false,true],[3,true,true]]' ] \
    && echo "ok   request body: each region of FIRE_REQUEST replaces or adds keys of the region at its place and keeps the others" || { echo "FAIL request body regions"; failed=1; }
  FIRE_REQUEST='{"regions":[5]}' case_ "request body: a region of FIRE_REQUEST that is no object is refused" 1 "" request_body t1 omani.works
  # Pre-flight check 4b with the scoped parent access, which cannot read a Flux object: the suspend of the delivery is
  # read through the catalyst-api Pod. The real scripts/prov-preflight.sh, stand-ins for kubectl, git, curl and gh.
  mkdir -p "$d/pf"
  printf '%s\n' '#!/bin/sh' 'case "$*" in' '  *"get deploy catalyst-api -o jsonpath={.spec.template"*) echo ghcr.io/o/catalyst-api:aff5232 ;;' \
    '  *"get deploy catalyst-api -o json") echo "{\"metadata\":{\"labels\":{\"kustomize.toolkit.fluxcd.io/name\":\"catalyst-platform\",\"kustomize.toolkit.fluxcd.io/namespace\":\"flux-system\"}}}" ;;' \
    '  *"get pods -l app.kubernetes.io/name=catalyst-api "*) echo catalyst-api-0 ;;' \
    '  "-n catalyst exec catalyst-api-0 --request-timeout=25s -- sh -c "*" /apis/kustomize.toolkit.fluxcd.io") echo "{\"preferredVersion\":{\"groupVersion\":\"kustomize.toolkit.fluxcd.io/v1\"}}" ;;' \
    '  "-n catalyst exec catalyst-api-0 --request-timeout=25s -- sh -c "*" /apis/kustomize.toolkit.fluxcd.io/v1/namespaces/flux-system/kustomizations/catalyst-platform") echo "{\"spec\":{\"suspend\":$(cat "$STUB_SUSPEND")}}" ;;' \
    '  *) exit 1 ;;' 'esac' > "$d/pf/kubectl"
  printf '%s\n' '#!/bin/sh' 'case "$1" in fetch) exit 0 ;; show) t=aff5232; case "$2" in origin/main:*) t=2019d4f ;; esac; printf "images:\n  catalystApi:\n    tag: \"%s\"\n" "$t" ;; *) exit 1 ;; esac' > "$d/pf/git"
  printf '%s\n' '#!/bin/sh' "echo '{\"deployments\":[]}'" > "$d/pf/curl"; printf '%s\n' '#!/bin/sh' 'exit 1' > "$d/pf/gh"; chmod +x "$d/pf/"*
  pf4b() { # pf4b <suspend the Pod reads>: the 4b line for a candidate the parent runs, main pinning another tag
    printf '%s' "$1" > "$d/pf/suspend"
    PATH="$d/pf:$PATH" STUB_SUSPEND="$d/pf/suspend" KUBECONFIG=/dev/null HW_TFVARS= BEARER= COOK= PREFLIGHT_ROLLOUT_WAIT=0 GITOPS_BRANCH=rc/20261118T120000Z-aff5232 \
      bash "$REPO_ROOT/scripts/prov-preflight.sh" hw999.omani.works auto-hw999 2>&1 | grep -F ' 4b. '
  }
  got="$(pf4b true)"
  grep -q -F '✅ 4b. catalyst-api on the pin of rc/20261118T120000Z-aff5232 (aff5232) and its delivery Kustomization flux-system/catalyst-platform is suspended' <<<"$got" \
    && echo "ok   pre-flight 4b: the scoped access reads the suspend of the delivery through the catalyst-api Pod, suspended passes" || { echo "FAIL pre-flight 4b through the Pod, suspended: $got"; failed=1; }
  got="$(pf4b false)"
  grep -q -F "❌ 4b. catalyst-api on the pin of rc/20261118T120000Z-aff5232 (aff5232) but main pins '2019d4f' and its delivery Kustomization flux-system/catalyst-platform is NOT suspended (suspend='false')" <<<"$got" \
    && echo "ok   pre-flight 4b: read through the catalyst-api Pod, a delivery that is not suspended fails" || { echo "FAIL pre-flight 4b through the Pod, not suspended: $got"; failed=1; }
  rm -rf "$d"
  if [ "$failed" = 0 ]; then echo "self-test: every case passed"; else echo "self-test: a case failed"; fi
  return "$failed"
}

case "${1:-}" in
  fire)      shift; fire "$@" ;;
  wipe)      shift; wipe "$@" ;;
  decommissioned) shift; decommissioned "$@" ;;
  capture)   shift; capture "$@" ;;
  sweep)     shift; sweep "$@" ;;
  standing)  shift; standing "$@" ;;
  wipe-result) shift; wipe_result "$@" ;;
  wait-ready)  shift; wait_ready "$@" ;;
  kubeconfig)  shift; kubeconfig "$@" ;;
  kubeconfig-match) shift; kubeconfig_match "$@" ;;
  rules)        shift; rules "$@" ;;
  request-body) shift; body_checked "$@" ;;
  preflight)    shift; preflight "$@" ;;
  nodes)        shift; nodes "$@" ;;
  providers)    shift; providers "$@" ;;
  requested)    shift; requested "$@" ;;
  target)       shift; target "$@" ;;
  record)       shift; record "$@" ;;
  certs)        shift; certs "$@" ;;
  cloudinit-log) shift; cloudinit_log "$@" ;;
  store)        shift; store "$@" ;;
  stored)       shift; stored "$@" ;;
  resume-check) shift; resume_check "$@" ;;
  unseal)       shift; unseal_file "$@" ;;
  owner-env)    owner_env ;;
  --self-test) self_test ;;
  *) echo "usage: $0 {fire <subdomain> [pool] | wipe <id> [fqdn [decommission flags]] | decommissioned <id> <fqdn> | capture <id> | sweep <id>"
     echo "          | standing | wipe-result <id> | wait-ready <id> | kubeconfig <id> a|b | kubeconfig-match <id> <a> <b> | --self-test"
     echo "          | rules week|kept|due|window ... | request-body <subdomain> [pool] | preflight <subdomain> [pool] | nodes <body file> | providers <body file> | requested <id>"
     echo "          | target flight|resume <id> | record [<id>] | certs <body file> | cloudinit-log <id> [<dir> [<body file>]] | store <dir> | stored <id> <dir>"
     echo "          | resume-check <dir> <candidate id> | unseal <sealed file> <out file>
          | owner-env < <address>}"
     echo "  fire needs PREV_ID=<last wiped id> with a clean sweep; wipe ALWAYS captures first."; exit 2 ;;
esac

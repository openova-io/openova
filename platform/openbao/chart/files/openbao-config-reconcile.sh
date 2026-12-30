#!/bin/sh
# openbao-config reconciler (bp-openbao, ADR-0015, Refs #7067).
#
# Applies the chart-rendered desired state ($CONFIG_DIR/manifest + one JSON
# payload per op) to OpenBao, forever, idempotently:
#
#   write <api-path> [probe]   POST $CONFIG_DIR/<api-path with / -> .>.json
#   mount <sys/auth/x> [probe] enable auth mount x unless sys/auth lists it
#   secrets-mount <sys/mounts/x> [probe]
#                              enable secrets mount x unless sys/mounts lists it
#
# - Before a payload is posted, every AUTH_ACCESSOR_KUBERNETES in it is
#   replaced by the accessor of the auth mount $BAO_K8S_AUTH_PATH (read once
#   per tick from the sys/auth listing); the result is posted from $PAYLOAD.
#   Every AUTH_ACCESSOR_OF(<mount>) is replaced by the accessor of auth mount
#   <mount> (SEC-259: a policy templated on a jwt-peer mount's alias); the
#   listing is read again after this tick enables an auth mount.
#   No accessor while a payload needs one ends the tick.
# - Ops run top to bottom; a failed POLICY write ends the tick before any
#   role that names it is written (#5829 ordering lesson).
# - An op with a probe URL is skipped (and retried next tick) while the probe
#   does not answer — a peer region not reachable yet never blocks the rest.
# - The login token is reused while auth/token/lookup-self accepts it and at
#   least LOGIN_MARGIN_SECONDS of its life are left. That life is checked again
#   before every op: a tick that outlasts its token logs in anew on its way.
#   An op refused because the store ended the login itself (a revoked token) is
#   sent once more with a new one; every other refusal is reported as it is.
# POSIX sh + curl (the curl image; the tests too); every call to the store
# checks its listener against BAO_CACERT (SEC-330). A probe checks an in-cluster
# name against BAO_CACERT too, and every other name against the system roots:
# the gateway serves bao-<region>.<domain> with a public certificate, which the
# private CA of the listener never signed.
set -u
: "${BAO_ADDR:?}" "${BAO_K8S_AUTH_PATH:?}" "${BAO_ROLE:?}" "${INTERVAL_SECONDS:?}" "${BAO_CACERT:?}"
D="${CONFIG_DIR:-/etc/openbao-config/desired}"
SA_TOKEN_FILE="${SA_TOKEN_FILE:-/var/run/secrets/kubernetes.io/serviceaccount/token}"
HEARTBEAT="${HEARTBEAT_FILE:-/tmp/openbao-config-heartbeat}"
PAYLOAD="${PAYLOAD_FILE:-/tmp/openbao-config-payload.json}"
WHY="${WHY_FILE:-${PAYLOAD}.why}"
CALL_SECONDS="${CALL_SECONDS:-20}"
MAX_TICKS="${MAX_TICKS:-0}"
BAO_TOKEN=""
# Longer than one op takes: its calls after the check end within CALL_SECONDS each.
LOGIN_MARGIN_SECONDS=120
token_end=0  # when the token ends (seconds since 1970); 0 = the login named no end

log() { printf '%s | %s\n' "$(date -u +%FT%TZ)" "$*"; }
# request <curl arguments>: one call to OpenBao, at most CALL_SECONDS long. The
# body of a 2xx answer goes to stdout. Any other end leaves its cause in one
# line in WHY: the HTTP code with OpenBao's own errors, or curl's exit code and
# message when no answer came. A token, a payload or a 2xx body (a login's holds
# the token) is never written there.
request() {
  rc=0
  answer="$(curl -sS --max-time "${CALL_SECONDS}" --cacert "${BAO_CACERT}" -w '\n%{http_code}' "$@" 2>"${WHY}")" || rc=$?
  if [ "${rc}" -ne 0 ]; then
    cause="no answer, curl exit ${rc}: $(cat "${WHY}")"
  else
    code="${answer##*
}"
    answer="${answer%
*}"
    case "${code}" in 2??) printf '%s' "${answer}"; return 0 ;; esac
    cause="HTTP ${code}: $(printf '%s' "${answer}" | tr '\n' ' ' | sed -n 's/.*"errors"[[:space:]]*:[[:space:]]*\[\(.*\)\].*/\1/p')"
  fi
  printf '%s' "${cause}" | tr '\n\t' '  ' | cut -c1-400 > "${WHY}"
  return 1
}
why() { cat "${WHY}" 2>/dev/null; }
# The token and the login body reach curl on its standard input, never as an
# argument: the arguments of a process are readable outside the container.
token_header() { printf 'header = "X-Vault-Token: %s"\n' "${BAO_TOKEN}"; }
get() { token_header | request -K - "${BAO_ADDR%/}/v1/$1"; }
post() {
  token_header | request -K - -H 'Content-Type: application/json' \
    --data-binary @"$2" "${BAO_ADDR%/}/v1/$1" >/dev/null
}
# probe_rc: 60 only for a public name whose certificate the system roots refuse
# (the exit code of curl); a peer inside the mesh is only ever "not yet". The
# ops of one peer stand together and name one URL: it is asked once for them, so
# a peer that lets the call hang costs a tick one time limit, not one per op.
probe_answers() {
  if [ "$1" = "${probed}" ]; then [ "${probe_rc}" -eq 0 ]; return; fi
  probed="$1"
  h="${1#*://}"; h="${h%%[/:]*}"; probe_rc=0
  case "${h}" in
    *.svc|*.svc.cluster.local) curl -sf --max-time "${CALL_SECONDS}" --cacert "${BAO_CACERT}" "$1" >/dev/null 2>&1 || probe_rc=1 ;;
    *) curl -sf --max-time "${CALL_SECONDS}" "$1" >/dev/null 2>&1 || probe_rc=$? ;;
  esac
  [ "${probe_rc}" -eq 0 ]
}
token_lasts() {
  [ -n "${BAO_TOKEN}" ] || return 1
  [ "${token_end}" -eq 0 ] || [ $((token_end - $(date +%s))) -ge "${LOGIN_MARGIN_SECONDS}" ]
}
login() {
  sa="$(cat "${SA_TOKEN_FILE}" 2>/dev/null)"
  asked="$(date +%s)"
  granted="$(printf '{"role":"%s","jwt":"%s"}' "${BAO_ROLE}" "${sa}" \
    | request -H 'Content-Type: application/json' --data @- \
    "${BAO_ADDR%/}/v1/auth/${BAO_K8S_AUTH_PATH}/login" | tr -d '\n')"
  BAO_TOKEN="$(printf '%s' "${granted}" | sed -n 's/.*"client_token"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')"
  life="$(printf '%s' "${granted}" | sed -n 's/.*"auth"[[:space:]]*:.*"lease_duration"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p')"
  granted=""
  token_end=0
  if [ "${life:-0}" -gt 0 ]; then token_end=$((asked + life)); fi
  [ -n "${BAO_TOKEN}" ] && return 0
  log "WARN: login as role ${BAO_ROLE} on auth/${BAO_K8S_AUTH_PATH} failed (auth-bootstrap has not bound it yet?): $(why)"
  return 1
}

# apply <api-path> <payload file>: one op. HTTP 403 has two causes: the login has
# ended (lookup-self refuses it too: log in and send the op once more), or the
# role may not do this (lookup-self answers: the refusal stands, WHY keeps it).
apply() {
  post "$1" "$2" && return 0
  refusal="$(why)"
  case "${refusal}" in "HTTP 403:"*) ;; *) return 1 ;; esac
  if get auth/token/lookup-self >/dev/null; then printf '%s' "${refusal}" > "${WHY}"; return 1; fi
  login && post "$1" "$2"
}

# tick — one pass over the manifest. 0 = fully converged, 1 = something left.
tick() {
  if ! token_lasts || ! get auth/token/lookup-self >/dev/null; then login || return 1; fi
  if ! mounts="$(get sys/auth)"; then
    log "WARN: cannot list auth mounts: $(why)"; BAO_TOKEN=""; return 1
  fi
  if ! smounts="$(get sys/mounts)"; then
    log "WARN: cannot list secrets mounts: $(why)"; BAO_TOKEN=""; return 1
  fi
  acc="$(printf '%s' "${mounts}" | tr -d '\n' | sed -n "s/.*\"${BAO_K8S_AUTH_PATH}\/\":{\"accessor\":\"\([^\"]*\)\".*/\1/p")"
  pending=0
  n=0
  probed=""
  while read -r kind path probe; do
    case "${kind}" in ''|'#'*) continue ;; esac
    touch "${HEARTBEAT}"
    key="${D}/$(printf '%s' "${path}" | tr / .).json"
    if [ -n "${probe:-}" ] && ! probe_answers "${probe}"; then
      if [ "${probe_rc}" -eq 60 ]; then
        log "pending ${path}: ${probe} answers with a certificate no public authority signed (a staging issuer?); this login is never made while it does"
      else
        log "pending ${path}: ${probe} does not answer yet"
      fi
      pending=1; continue
    fi
    token_lasts || login || return 1
    if grep -q AUTH_ACCESSOR_ "${key}" 2>/dev/null; then
      cp "${key}" "${PAYLOAD}" || return 1
      if grep -q AUTH_ACCESSOR_KUBERNETES "${PAYLOAD}"; then
        if [ -z "${acc}" ]; then log "WARN: no accessor for ${BAO_K8S_AUTH_PATH}"; return 1; fi
        sed -i "s/AUTH_ACCESSOR_KUBERNETES/${acc}/g" "${PAYLOAD}"
      fi
      for am in $(grep -o 'AUTH_ACCESSOR_OF([a-z0-9-]*)' "${PAYLOAD}" | sort -u | sed 's/^AUTH_ACCESSOR_OF(\(.*\))$/\1/'); do
        aa="$(printf '%s' "${mounts}" | tr -d '\n' | sed -n "s/.*\"${am}\/\":{\"accessor\":\"\([^\"]*\)\".*/\1/p")"
        if [ -z "${aa}" ]; then log "WARN: no accessor for ${am}"; return 1; fi
        sed -i "s/AUTH_ACCESSOR_OF(${am})/${aa}/g" "${PAYLOAD}"
      done
      key="${PAYLOAD}"
    fi
    case "${kind}" in
      mount)
        m="${path#sys/auth/}"
        case "${mounts}" in *"\"${m}/\""*) continue ;; esac
        if apply "${path}" "${key}"; then
          log "enabled auth mount ${m}/"; n=$((n+1))
          if relisted="$(get sys/auth)"; then mounts="${relisted}"; fi
        else log "WARN: enable ${m}/ failed: $(why)"; pending=1; fi
        ;;
      secrets-mount)
        m="${path#sys/mounts/}"
        case "${smounts}" in *"\"${m}/\""*) continue ;; esac
        if apply "${path}" "${key}"; then log "enabled secrets mount ${m}/"; n=$((n+1)); else log "WARN: enable secrets mount ${m}/ failed: $(why)"; pending=1; fi
        ;;
      write)
        if apply "${path}" "${key}"; then
          n=$((n+1))
        else
          log "WARN: write ${path} failed: $(why)"; pending=1
          case "${path}" in sys/policies/*) log "a policy write failed — ending the tick before its roles"; return 1 ;; esac
        fi
        ;;
      *) log "WARN: unknown op '${kind}' for ${path}"; pending=1 ;;
    esac
  done < "${D}/manifest"
  [ "${pending}" = 0 ] && log "converged (${n} op(s) applied)"
  return "${pending}"
}

log "openbao-config starting; addr=${BAO_ADDR} mount=${BAO_K8S_AUTH_PATH} role=${BAO_ROLE}"
ticks=0
rc=0
while true; do
  touch "${HEARTBEAT}"
  tick; rc=$?
  ticks=$((ticks+1))
  if [ "${MAX_TICKS}" -gt 0 ] && [ "${ticks}" -ge "${MAX_TICKS}" ]; then exit "${rc}"; fi
  sleep "${INTERVAL_SECONDS}"
done

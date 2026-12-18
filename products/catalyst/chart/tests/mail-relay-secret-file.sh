#!/usr/bin/env bash
# SEC-224 — catalyst-api reads the mail relay credential as files, never from
# the environment.
#
# A Sovereign in MAIL_MODE relay sends its sign-in mail through the relay
# whose user and password sit in Secret sovereign-mail-relay. Before SEC-224
# internal/signinmail read that Secret through the Kubernetes API (a Secret
# get), never from the environment, so check 2 guards a regression the base
# did not have and cannot fail on it; check 1 does. Now api-deployment.yaml
# mounts the Secret and
# internal/signinmail reads the files smtp-user and smtp-pass from RelayDir
# (through internal/secretfile) on every send.
#
# Asserts:
#   1. catalyst-api mounts Secret sovereign-mail-relay, keys smtp-user and
#      smtp-pass, read-only at the directory signinmail.RelayDir reads;
#   2. no container of the chart takes a value of Secret sovereign-mail-relay
#      from the environment.
#
# Since SOV-270 the two values live in the shared package mailsettings
# (core/controllers/pkg/mailsettings): RelayObject is the Secret name and
# RelayMount the directory. signinmail binds RelayDir to mailsettings.RelayMount;
# this test follows that binding, so it reads the directory the catalyst-api
# reads whichever file holds the literal.
#
# Runs with helm and yq.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL $*" >&2; exit 1; }
MAILSETTINGS="$REPO/core/controllers/pkg/mailsettings/mailsettings.go"
SIGNINMAIL="$REPO/products/catalyst/bootstrap/api/internal/signinmail/signinmail.go"
# go_string <file> <name>: the string literal <name> is bound to in <file>
# (`const X = "..."`, `var X = "..."` or `X = "..."` in a const block); a
# binding to mailsettings.<Y> is followed into mailsettings.go. Prints nothing
# when there is no such binding.
go_string() {
  local rhs ref
  rhs="$(grep -m1 -E "^[[:space:]]*((const|var)[[:space:]]+)?$2[[:space:]]*=[^=]" "$1" | sed -E 's/^[^=]*=[[:space:]]*//' || true)"
  case "$rhs" in
    \"*) rhs="${rhs#\"}"; printf '%s' "${rhs%%\"*}" ;;
    mailsettings.*)
      ref="${rhs#mailsettings.}"; ref="${ref%%[!A-Za-z0-9_]*}"
      [ "$1" = "$MAILSETTINGS" ] || go_string "$MAILSETTINGS" "$ref" ;;
  esac
  return 0
}
# The Secret the chart mounts is the one mailsettings.RelayObject names: the
# provisioner writes that name, and the catalyst-api refuses any other
# (mailsettings.RelayName).
NAME="$(go_string "$MAILSETTINGS" RelayObject)"
[ -n "$NAME" ] || fail "1: mailsettings.go binds no string to RelayObject"

echo "=== SEC-224 mail relay credential read as files ==="
bash "$REPO/scripts/helm-dep.sh" build "$CHART_DIR" >/dev/null 2>"$TMP/d.err" || fail "0: the dependency build failed: $(cat "$TMP/d.err")"
helm template catalyst "$CHART_DIR" --namespace catalyst-system --set global.sovereignFQDN=hw00.omani.works >"$TMP/s.yaml" 2>"$TMP/s.err" \
  || fail "0: the render failed: $(cat "$TMP/s.err")"

# 1. mounted at signinmail.RelayDir (bound to mailsettings.RelayMount)
dir="$(go_string "$SIGNINMAIL" RelayDir)"
[ -n "$dir" ] || fail "1: signinmail.RelayDir is bound neither to a string nor to a mailsettings string"
API='select(.kind == "Deployment" and .metadata.name == "catalyst-api") | .spec.template.spec'
vol="$(yq -r "$API | .volumes[] | select(.secret.secretName == \"$NAME\") | .name" "$TMP/s.yaml")"
[ -n "$vol" ] || fail "1: catalyst-api has no volume of Secret $NAME"
keys="$(V="$vol" yq -r "$API | .volumes[] | select(.name == strenv(V)) | .secret.items[] | .key + \"=\" + .path" "$TMP/s.yaml" | sort | paste -s -d ' ' -)"
[ "$keys" = "smtp-pass=smtp-pass smtp-user=smtp-user" ] || fail "1: volume $vol projects '$keys', not 'smtp-pass=smtp-pass smtp-user=smtp-user'"
mnt="$(V="$vol" yq -r "$API | .containers[] | select(.name == \"catalyst-api\") | .volumeMounts[] | select(.name == strenv(V)) | .mountPath + \" \" + (.readOnly | tostring)" "$TMP/s.yaml")"
[ "$mnt" = "$dir true" ] || fail "1: Secret $NAME is mounted as '$mnt' (volume '$vol'); signinmail.RelayDir reads '$dir' read-only"
echo "PASS 1: catalyst-api mounts Secret $NAME (smtp-user, smtp-pass) read-only at $dir (signinmail.RelayDir)"

# 2. never an environment variable
env="$(S="$NAME" yq -r '.spec.template.spec | ((.containers // []) + (.initContainers // [])) | .[] | (.env // []) | .[] | select(.valueFrom.secretKeyRef.name == strenv(S)) | .name' "$TMP/s.yaml" | grep -v -x -E 'null|---' || true)"
envs="$(yq -r '.spec.template.spec | ((.containers // []) + (.initContainers // [])) | .[] | (.env // []) | .[] | .name' "$TMP/s.yaml" | grep -c -x -F CATALYST_SMTP_HOST || true)"
[ "$envs" -gt 0 ] || fail "2: the env walk read no environment variable of catalyst-api; this check needs it"
[ -z "$env" ] || fail "2: a container takes Secret $NAME from the environment: $(printf '%s ' $env)"
echo "PASS 2: no container takes Secret $NAME from the environment"
echo "=== ALL TESTS PASS ==="

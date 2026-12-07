#!/usr/bin/env bash
# bp-conformance chart test: bash platform/conformance/chart/tests/render.sh <chart dir>
#
# C  The render (helm template, yq). The chart's defaults render nothing. A Sovereign's values
#    render one Job and nothing else (no account, no ClusterRole, no binding): its name is
#    conformance-<10 hex>, it runs as catalyst-conformance with the image by tag and digest, and
#    every input reaches the suite as an environment variable with the value given. A new release,
#    image or region renders a Job of another name, each at the same release; the same values
#    render the same name.
# R  The values the chart refuses, each with its message.
# F  The rendered command, run with a stub in place of sovereign-acceptance: it prints the record
#    between its two marker lines and exits with the suite's exit code.
set -euo pipefail
CHART=${1:?usage: render.sh <chart dir>}
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
FAIL=0
check() { if "${@:2}"; then echo "  PASS  $1"; else echo "  FAIL  $1"; FAIL=1; fi; }
D=sha256:1111111111111111111111111111111111111111111111111111111111111111
render() {  # render <out> [helm flags]: a Sovereign's values, then the flags
  local out=$1
  shift
  helm template conformance "$CHART" --namespace catalyst-system --set sovereignFQDN=t1.example.test \
    --set region=region-x --set image.tag=abc1234 --set image.digest=$D --set release=1.4.0 "$@" >"$out"
}
refused() {  # refused <message> [helm flags]
  local msg=$1
  shift
  ! helm template conformance "$CHART" --namespace catalyst-system --set sovereignFQDN=t1.example.test \
    --set region=region-x --set image.tag=abc1234 --set image.digest=$D "$@" >/dev/null 2>"$TMP/err" &&
    grep -q -F -- "$msg" "$TMP/err"
}
job() { yq ea "select(.kind == \"Job\") | $1" "$2"; }
envv() { job ".spec.template.spec.containers[0].env[] | select(.name == \"$1\") | .value" "$2"; }

echo "C  render"
helm template conformance "$CHART" --namespace catalyst-system >"$TMP/default.yaml"
check "C1 the defaults render no document" test "$(yq ea '[select(. != null)] | length' "$TMP/default.yaml")" = 0
render "$TMP/job.yaml"
check "C2 a Sovereign's values render one Job and no other kind" \
  test "$(yq ea '[select(. != null) | .kind] | join(",")' "$TMP/job.yaml")" = Job
check "C3 the Job is conformance-<10 hex> in catalyst-system" \
  grep -q -x -E 'conformance-[0-9a-f]{10} catalyst-system' <<<"$(job '.metadata.name + " " + .metadata.namespace' "$TMP/job.yaml")"
check "C4 it runs once, as catalyst-conformance, within 7200 seconds" \
  test "$(job '[.spec.backoffLimit, .spec.activeDeadlineSeconds, .spec.template.spec.restartPolicy, .spec.template.spec.serviceAccountName] | join(" ")' "$TMP/job.yaml")" = "0 7200 Never catalyst-conformance"
check "C5 the image is named by tag and digest, pulled with ghcr-pull" \
  test "$(job '.spec.template.spec.containers[0].image + " " + .spec.template.spec.imagePullSecrets[0].name' "$TMP/job.yaml")" = "ghcr.io/openova-io/openova/conformance:abc1234@$D ghcr-pull"
check "C6 the command runs the suite in self with the manifest of the image and records" \
  grep -q -F -- 'sovereign-acceptance run --run-in self --report-name conformance --manifest /opt/conformance/gates.json --repo-root /opt/conformance --record --record-dir /tmp/record; rc=$?;' \
  <<<"$(job '.spec.template.spec.containers[0].command[2]' "$TMP/job.yaml")"
check "C7 ACCEPT_ENV is the Sovereign's domain" test "$(envv ACCEPT_ENV "$TMP/job.yaml")" = t1.example.test
check "C8 ACCEPT_CONSOLE is its console" test "$(envv ACCEPT_CONSOLE "$TMP/job.yaml")" = https://console.t1.example.test
check "C9 ACCEPT_REGION_A is the region" test "$(envv ACCEPT_REGION_A "$TMP/job.yaml")" = region-x
check "C10 ACCEPT_SUITE_IMAGE_DIGEST is the image's digest" test "$(envv ACCEPT_SUITE_IMAGE_DIGEST "$TMP/job.yaml")" = "$D"
check "C11 ACCEPT_WAIT_FOR_RELEASE is 90 minutes" test "$(envv ACCEPT_WAIT_FOR_RELEASE "$TMP/job.yaml")" = 90
check "C12 ACCEPT_RELEASE is the release" test "$(envv ACCEPT_RELEASE "$TMP/job.yaml")" = 1.4.0
check "C13 the Job's own namespace, name and uid come from the downward API" \
  test "$(job '[.spec.template.spec.containers[0].env[] | select(.valueFrom) | .name + "=" + .valueFrom.fieldRef.fieldPath] | join(" ")' "$TMP/job.yaml")" \
  = "ACCEPT_JOB_NAMESPACE=metadata.namespace ACCEPT_JOB_NAME=metadata.labels['batch.kubernetes.io/job-name'] ACCEPT_JOB_UID=metadata.labels['batch.kubernetes.io/controller-uid']"
check "C14 it runs as 65534, non-root, read-only, no escalation, every capability dropped" \
  test "$(job '[.spec.template.spec.securityContext.runAsNonRoot, .spec.template.spec.securityContext.runAsUser, .spec.template.spec.containers[0].securityContext.readOnlyRootFilesystem, .spec.template.spec.containers[0].securityContext.allowPrivilegeEscalation, .spec.template.spec.containers[0].securityContext.capabilities.drop[0]] | join(" ")' "$TMP/job.yaml")" \
  = "true 65534 true false ALL"
render "$TMP/again.yaml"
render "$TMP/next.yaml" --set release=1.5.0
render "$TMP/none.yaml" --set release=
render "$TMP/image.yaml" --set image.digest=sha256:2222222222222222222222222222222222222222222222222222222222222222
render "$TMP/region.yaml" --set region=region-y
name() { job '.metadata.name' "$1"; }
check "C15 the same values render the same Job" test "$(name "$TMP/job.yaml")" = "$(name "$TMP/again.yaml")"
check "C16 a new release renders a Job of another name" test "$(name "$TMP/job.yaml")" != "$(name "$TMP/next.yaml")"
check "C17 a new image at the same release renders a Job of another name" test "$(name "$TMP/job.yaml")" != "$(name "$TMP/image.yaml")"
check "C18 a new region at the same release renders a Job of another name" test "$(name "$TMP/job.yaml")" != "$(name "$TMP/region.yaml")"
check "C19 without a release the Job runs and ACCEPT_RELEASE is empty" \
  test "$(job '.kind + " [" + (.spec.template.spec.containers[0].env[] | select(.name == "ACCEPT_RELEASE") | .value) + "]"' "$TMP/none.yaml")" = "Job []"
helm template conformance "$CHART" --namespace catalyst-system -f "$CHART/ci/nodeport-render-values.yaml" >"$TMP/ci.yaml"
check "C20 the values of the NodePort sweep render the Job and no Service" \
  test "$(yq ea '[select(. != null) | .kind] | join(",")' "$TMP/ci.yaml")" = Job

echo "R  refusals"
check "R1 a Sovereign without a region" refused "region is required" --set region=
check "R2 an image without a tag" refused "image.tag is required" --set image.tag=
check "R3 a digest that is not sha256:<64 hex>" refused 'image.digest must be sha256:<64 hex>, not "sha256:abc"' --set image.digest=sha256:abc
check "R4 a wait that is no whole number" refused "waitForReleaseMinutes must be a whole number of minutes" --set waitForReleaseMinutes=ninety
check "R5 a deadline that does not exceed the wait" refused "activeDeadlineSeconds 5400 must exceed the wait of 90 minutes" --set activeDeadlineSeconds=5400

echo "F  the command"
mkdir -p "$TMP/bin"
cat >"$TMP/bin/sovereign-acceptance" <<'EOF'
#!/bin/sh
mkdir -p "$STUB_RECORD_DIR"
printf '{"run_id":"r1"}\n' >"$STUB_RECORD_DIR/t1-r1.json"
exit "$STUB_EXIT"
EOF
chmod +x "$TMP/bin/sovereign-acceptance"
job '.spec.template.spec.containers[0].command[2]' "$TMP/job.yaml" | sed "s#/tmp/record#$TMP/record#g" >"$TMP/cmd.sh"
run() { PATH="$TMP/bin:$PATH" STUB_RECORD_DIR="$TMP/record" STUB_EXIT=$1 sh "$TMP/cmd.sh" >"$TMP/out" 2>&1; }
code=0
run 0 || code=$?
check "F1 the record is printed between its marker lines" \
  test "$(cat "$TMP/out")" = "--- record $TMP/record/t1-r1.json"$'\n''{"run_id":"r1"}'$'\n'"--- end of record"
check "F2 a suite that ran exits 0" test "$code" = 0
code=0
run 3 || code=$?
check "F3 a suite that could not run exits 3, after the record" test "$code $(tail -n 1 "$TMP/out")" = "3 --- end of record"

if [ "$FAIL" != 0 ]; then
  echo "bp-conformance chart test: FAIL"
  exit 1
fi
echo "bp-conformance chart test: PASS"

#!/usr/bin/env bash
# bp-conformance chart test: bash platform/conformance/chart/tests/render.sh <chart dir>
#
# C  The render (helm template, yq). The chart's defaults render nothing. A Sovereign's values
#    render one Job and the hourly firewall proof (W) and nothing else: the Job's name is
#    conformance-<10 hex>, it runs as catalyst-conformance with the image by tag and digest, and
#    every input reaches the suite as an environment variable with the value given. A new release,
#    image or region renders a Job of another name, each at the same release; the same values
#    render the same name.
# W  The hourly proof of the firewalls: a CronJob that runs every hour on the hour and never
#    twice at once, the subcommand waf-proof as its command without a shell, as its own account,
#    whose ClusterRole admits a patch of a firewall's status subresource and refuses any write of
#    the firewall itself, each verb checked the way RBAC matches a rule. The Job each run creates
#    carries managed-by flux, as the Kyverno policy flux-managed requires of every Job. Its start
#    and run deadlines, its security context and its writable HOME (an emptyDir at /tmp) are pinned.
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
KINDS=ClusterRole,ClusterRoleBinding,CronJob,Job,ServiceAccount
check "C2 a Sovereign's values render one Job, the proof's CronJob and account, and no other kind" \
  test "$(yq ea '[select(. != null) | .kind] | sort | join(",")' "$TMP/job.yaml")" = "$KINDS"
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
check "C20 the values of the NodePort sweep render the Job, the proof and no Service" \
  test "$(yq ea '[select(. != null) | .kind] | sort | join(",")' "$TMP/ci.yaml")" = "$KINDS"

echo "W  the hourly proof of the firewalls"
cron() { yq ea "select(.kind == \"CronJob\") | $1" "$2"; }
cpod=.spec.jobTemplate.spec.template.spec
# admits <group> <resource> <verb>: the ClusterRole has a rule matching all three, as RBAC
# matches them (a listed value or "*"). The matching is done here rather than in yq: yq 4.44
# evaluates `. == "a" or . == "b"` inside any_c and select as true for every element.
yq ea 'select(.kind == "ClusterRole") | .rules[] | [(.apiGroups | join(",")), (.resources | join(",")), (.verbs | join(","))] | join(";")' \
  "$TMP/job.yaml" >"$TMP/rules.txt"
listed() { case ",$2," in *",$1,"* | *",*,"*) return 0 ;; esac; return 1; }
admits() {
  local g r v
  while IFS=';' read -r g r v; do
    if listed "$1" "$g" && listed "$2" "$r" && listed "$3" "$v"; then return 0; fi
  done <"$TMP/rules.txt"
  return 1
}
role() { yq ea "select(.kind == \"ClusterRole\") | .rules[] | $1" "$TMP/job.yaml"; }
check "W1 the proof runs every hour on the hour and never twice at once" \
  test "$(cron '.metadata.name + " " + .metadata.namespace + " " + .spec.schedule + " " + .spec.concurrencyPolicy' "$TMP/job.yaml")" = "conformance-waf-proof catalyst-system 0 * * * * Forbid"
check "W2 each run starts within 600 s of the hour or not at all, is tried once, as catalyst-waf-proof, and stops after 3000 s" \
  test "$(cron "[.spec.startingDeadlineSeconds, .spec.jobTemplate.spec.backoffLimit, .spec.jobTemplate.spec.activeDeadlineSeconds, $cpod.restartPolicy, $cpod.serviceAccountName] | join(\" \")" "$TMP/job.yaml")" = "600 0 3000 Never catalyst-waf-proof"
check "W3 its command is the subcommand waf-proof itself, with no shell and no argument" \
  test "$(cron "($cpod.containers[0].command | join(\" \")) + \" [\" + (($cpod.containers[0].args // []) | join(\" \")) + \"]\"" "$TMP/job.yaml")" = "/usr/local/bin/sovereign-acceptance waf-proof []"
check "W4 it runs the Job's image by tag and digest, pulled with ghcr-pull" \
  test "$(cron "$cpod.containers[0].image + \" \" + $cpod.imagePullSecrets[0].name" "$TMP/job.yaml")" = "ghcr.io/openova-io/openova/conformance:abc1234@$D ghcr-pull"
check "W5 ACCEPT_REGION_A is the region, and the region moves with the values" \
  test "$(cron "$cpod.containers[0].env[] | select(.name == \"ACCEPT_REGION_A\") | .value" "$TMP/job.yaml") $(cron "$cpod.containers[0].env[] | select(.name == \"ACCEPT_REGION_A\") | .value" "$TMP/region.yaml")" = "region-x region-y"
check "W6 it runs as 65534:65534, non-root, seccomp RuntimeDefault, read-only, no escalation, every capability dropped" \
  test "$(cron "[$cpod.securityContext.runAsNonRoot, $cpod.securityContext.runAsUser, $cpod.securityContext.runAsGroup, $cpod.securityContext.seccompProfile.type, $cpod.containers[0].securityContext.readOnlyRootFilesystem, $cpod.containers[0].securityContext.allowPrivilegeEscalation, $cpod.containers[0].securityContext.capabilities.drop[0]] | join(\" \")" "$TMP/job.yaml")" \
  = "true 65534 65534 RuntimeDefault true false ALL"
check "W7 the account is in the release's namespace and the binding gives it the ClusterRole" \
  test "$(yq ea 'select(.kind == "ServiceAccount") | [.metadata.name, .metadata.namespace] | join(" ")' "$TMP/job.yaml") | $(yq ea 'select(.kind == "ClusterRoleBinding") | [.roleRef.kind, .roleRef.name, (.subjects | length), .subjects[0].kind, .subjects[0].namespace, .subjects[0].name] | join(" ")' "$TMP/job.yaml")" \
  = "catalyst-waf-proof catalyst-system | ClusterRole catalyst-waf-proof 1 ServiceAccount catalyst-system catalyst-waf-proof"
check "W8 the ClusterRole admits a patch of a firewall's status subresource" admits compose.openova.io webapplicationfirewalls/status patch
check "W9 it admits get and list of the firewalls, Gateways and HTTPRoutes, and a list of the Nodes" \
  eval 'admits compose.openova.io webapplicationfirewalls get && admits compose.openova.io webapplicationfirewalls list &&
    admits gateway.networking.k8s.io gateways list && admits gateway.networking.k8s.io httproutes list &&
    admits "" nodes list'
for verb in patch update create delete deletecollection; do
  check "W10 it refuses $verb of a firewall itself (its spec)" eval "! admits compose.openova.io webapplicationfirewalls $verb"
done
for verb in update get create; do
  check "W11 it refuses $verb of a firewall's status subresource" eval "! admits compose.openova.io webapplicationfirewalls/status $verb"
done
check "W12 it refuses a patch of a Gateway, an HTTPRoute, a Node, and any read of a Secret or a Pod's log" \
  eval '! admits gateway.networking.k8s.io gateways patch && ! admits gateway.networking.k8s.io httproutes patch && ! admits "" nodes patch && ! admits "" nodes/proxy get &&
    ! admits "" secrets get && ! admits "" pods/log get'
check "W13 the ClusterRole names only the verbs get, list and patch, three groups, five resources, and no *" \
  test "$(role '.verbs[]' | LC_ALL=C sort -u | tr '\n' ' ')| $(role '(.apiGroups[], .resources[])' | LC_ALL=C sort -u | tr '\n' ' ')" \
  = "get list patch |  compose.openova.io gateway.networking.k8s.io gateways httproutes nodes webapplicationfirewalls webapplicationfirewalls/status "
check "W14 the Job each run creates is labelled managed-by flux, which the policy flux-managed requires of it" \
  test "$(cron '.spec.jobTemplate.metadata.labels["app.kubernetes.io/managed-by"]' "$TMP/job.yaml")" = "flux"
check "W15 HOME is /tmp, an emptyDir, the one place it can write" \
  test "$(cron "[($cpod.containers[0].env[] | select(.name == \"HOME\") | .value), $cpod.containers[0].volumeMounts[0].name, $cpod.containers[0].volumeMounts[0].mountPath, $cpod.volumes[0].name, ($cpod.volumes[0].emptyDir | tag)] | join(\" \")" "$TMP/job.yaml")" \
  = "/tmp tmp /tmp tmp !!map"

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

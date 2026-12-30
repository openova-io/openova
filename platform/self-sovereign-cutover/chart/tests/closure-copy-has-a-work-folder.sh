#!/usr/bin/env bash
# closure-copy-has-a-work-folder.sh: every container that runs `sovereign-ops closure-copy` can write to /tmp.
#
# The program makes its work folder under the temporary folder of the system before its first
# registry call, with --verify-only too. In a container whose root is read-only and that mounts
# no volume at /tmp it ends with "mkdir /tmp/closure-copy-...: read-only file system": so ended
# the closure check of step 08 (egress-block-test).
#
# The test renders the chart, takes every Pod of the render (also those a ConfigMap carries as
# text) and finds each container that runs the program: by its own text, or by the script of a
# ConfigMap its command names. Such a container has a writable root, or an emptyDir, not
# read-only, at /tmp. The containers known to run it must be among those found, so a render the
# test cannot read is no pass.
#
# Usage: bash tests/closure-copy-has-a-work-folder.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="${1:-$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/.." && pwd)}"
CHART_DIR="$(cd "${CHART_DIR}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT

helm template ssc "${CHART_DIR}" --namespace catalyst --set sovereign.fqdn=sov.example.test --set closureCopy.version=1.2.3 \
  --set secondaryRegions.replicaRegion=region-b >"${TMP}/all.yaml" 2>"${TMP}/err" \
  || { echo "helm template failed:"; cat "${TMP}/err"; exit 1; }
yq -o=json -I=0 '.' "${TMP}/all.yaml" >"${TMP}/all.json"

# Each script a ConfigMap of the render holds, and whether it runs the program.
jq -c 'select(.kind? == "ConfigMap") | .metadata.name as $n | (.data // {}) | to_entries[] | select(.key | endswith(".sh"))
  | {name: $n, key, runs: (.value | contains("sovereign-ops closure-copy"))}' "${TMP}/all.json" >"${TMP}/scripts.json"

# One line {where, doc} per object: the objects of the render, then the YAML texts of its ConfigMaps.
jq -c 'select(. != null and .kind? != "ConfigMap") | {where: "\(.kind)/\(.metadata.name)", doc: .}' "${TMP}/all.json" >"${TMP}/docs.json"
jq -r 'select(.kind? == "ConfigMap") | .metadata.name as $n | (.data // {}) | to_entries[]
  | select((.key | endswith(".sh") | not) and (.value | contains("containers:"))) | "\($n) \(.key)"' "${TMP}/all.json" >"${TMP}/texts"
while read -r name key; do
  jq -r --arg n "${name}" --arg k "${key}" 'select(.kind? == "ConfigMap" and .metadata.name == $n) | .data[$k]' "${TMP}/all.json" >"${TMP}/text.yaml"
  yq -o=json -I=0 '.' "${TMP}/text.yaml" >"${TMP}/text.json" || { echo "  FAIL — ${name} (${key}) is not YAML"; exit 1; }
  jq -c --arg w "${name} (${key})" '{where: $w, doc: .}' "${TMP}/text.json" >>"${TMP}/docs.json"
done <"${TMP}/texts"

# <ok or FAIL> <container> <what was found>, one line per container that runs the program.
jq -r --slurpfile scripts "${TMP}/scripts.json" '
  ([$scripts[].name] | unique) as $known
  | .where as $where
  | .doc | .. | objects | select((.containers? | type) == "array") | . as $pod
  | [$pod.volumes[]? | .configMap.name? // empty] as $mounted
  | (($mounted - $known) | length > 0) as $stepMade   # a ConfigMap a step makes, from a script of the same file name
  | (($pod.initContainers // []) + $pod.containers)[] | . as $c
  | select(($c | tojson | contains("sovereign-ops closure-copy"))
      or any((($c.command // []) + ($c.args // []))[] | strings | select(startswith("/")) | split("/") | last; . as $file
        | any($scripts[]; . as $s | $s.runs and $s.key == $file and ($stepMade or ($mounted | index($s.name) != null)))))
  | [$c.volumeMounts[]? | select(.mountPath | rtrimstr("/") == "/tmp")] as $tmp
  | [$pod.volumes[]? | select(has("emptyDir")) | .name] as $empty
  | (if ($tmp | length) > 0
      then (if any($tmp[]; . as $m | $m.readOnly != true and ($empty | index($m.name) != null))
        then ["ok", "an emptyDir at /tmp"] else ["FAIL", "no writable emptyDir at /tmp"] end)
      elif $c.securityContext.readOnlyRootFilesystem == true then ["FAIL", "a read-only root and no writable /tmp"]
      else ["ok", "a writable root"] end) as [$verdict, $why]
  | "\($verdict) \($c.name) \($where): \($why)"' "${TMP}/docs.json" >"${TMP}/found"

FAILURES=0
while read -r verdict container rest; do
  echo "  ${verdict} — container ${container} of ${rest}"
  [ "${verdict}" = ok ] || FAILURES=$((FAILURES + 1))
done <"${TMP}/found"
for want in harbor-prewarm secondary-harbor-prewarm release egress-block-test; do
  grep -qE "^(ok|FAIL) ${want} " "${TMP}/found" && continue
  echo "  FAIL — the container ${want} is not among those that run closure-copy"
  FAILURES=$((FAILURES + 1))
done
if [ "${FAILURES}" -gt 0 ]; then echo "[closure-copy-work-folder] ${FAILURES} check(s) FAILED"; exit 1; fi
echo "[closure-copy-work-folder] all checks passed"

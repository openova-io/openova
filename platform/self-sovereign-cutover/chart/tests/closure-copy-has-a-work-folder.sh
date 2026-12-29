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
set -uo pipefail

CHART_DIR="${1:-$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/.." && pwd)}"
CHART_DIR="$(cd "${CHART_DIR}" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT

helm template ssc "${CHART_DIR}" --namespace catalyst --set sovereign.fqdn=sov.example.test --set closureCopy.version=1.2.3 \
  --set secondaryRegions.replicaRegion=region-b >"${TMP}/all.yaml" 2>"${TMP}/err" \
  || { echo "helm template failed:"; cat "${TMP}/err"; exit 1; }

cat >"${TMP}/judge.py" <<'PY'
import json
import os
import sys

import yaml

docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
maps = [d for d in docs if d.get("kind") == "ConfigMap"]
# file name -> True when a ConfigMap's script of that name runs the program
scripts = {}
for m in maps:
    for key, text in (m.get("data") or {}).items():
        if key.endswith(".sh"):
            scripts.setdefault((m["metadata"]["name"], key), "sovereign-ops closure-copy" in text)


def pods(node):
    """every mapping with a list of containers, below node"""
    if isinstance(node, dict):
        if isinstance(node.get("containers"), list):
            yield node
        for v in node.values():
            yield from pods(v)
    elif isinstance(node, list):
        for v in node:
            yield from pods(v)


def runs(pod, c):
    if "sovereign-ops closure-copy" in json.dumps(c):
        return True
    mounted = {v["configMap"].get("name") for v in pod.get("volumes") or [] if "configMap" in v}
    known = {name for name, _ in scripts}
    for word in (c.get("command") or []) + (c.get("args") or []):
        key = os.path.basename(word) if word.startswith("/") else ""
        for (name, k), yes in scripts.items():
            # a ConfigMap the render does not hold is made by a step from a script of the same file name
            if yes and k == key and (name in mounted or mounted - known):
                return True
    return False


found, bad = [], 0
sources = [(f"{d['kind']}/{d['metadata']['name']}", d) for d in docs if d.get("kind") != "ConfigMap"]
for m in maps:
    for key, text in (m.get("data") or {}).items():
        if "containers:" not in text or key.endswith(".sh"):
            continue
        sources += [(f"{m['metadata']['name']} ({key})", d) for d in yaml.safe_load_all(text)]
for where, doc in sources:
    for pod in pods(doc):
        volumes = {v["name"]: v for v in pod.get("volumes") or []}
        for c in (pod.get("initContainers") or []) + pod["containers"]:
            if not runs(pod, c):
                continue
            found.append(c["name"])
            root = not (c.get("securityContext") or {}).get("readOnlyRootFilesystem", False)
            tmp = [m for m in c.get("volumeMounts") or [] if m["mountPath"].rstrip("/") == "/tmp"]
            ok = any(not m.get("readOnly") and "emptyDir" in volumes.get(m["name"], {}) for m in tmp) if tmp else root
            why = "an emptyDir at /tmp" if tmp and ok else "a writable root" if ok else "a read-only root and no writable /tmp"
            print(f"  {'ok   —' if ok else 'FAIL —'} {where}, container {c['name']}: {why}")
            bad += not ok
for want in ("harbor-prewarm", "secondary-harbor-prewarm", "release", "egress-block-test"):
    if want not in found:
        print(f"  FAIL — the container {want} is not among those that run closure-copy: {found}")
        bad += 1
sys.exit(1 if bad else 0)
PY
if ! python3 "${TMP}/judge.py" "${TMP}/all.yaml"; then echo "[closure-copy-work-folder] FAILED"; exit 1; fi
echo "[closure-copy-work-folder] all checks passed"

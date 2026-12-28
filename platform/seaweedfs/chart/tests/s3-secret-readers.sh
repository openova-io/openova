#!/usr/bin/env bash
# bp-seaweedfs: who may copy the object store's login (SEC-643).
#
# The reflector fills a Secret that asks for a copy (`reflects`) only when the
# source allows the namespace of that Secret. This test renders the source and
# the Secret of every chart of the repository that asks for it, and judges each
# pair as the reflector does: the list is split at each comma, an entry must
# match the whole name, and a list without an entry admits every name.
#
#   R1  the source allows copies and names the namespaces that may ask
#   R2  each chart that asks finds the login from the namespace it runs in
#       (an Organization's namespace is its slug)
#   R3  a namespace of the platform that does not ask is refused
#   R4  a chart that asks for the login and has no case here fails
#   R5  the judgement can fail: with another list each reader is refused
#
# Usage: bash tests/s3-secret-readers.sh [CHART_DIR]
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
REPO="$(cd "$CHART_DIR/../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# A reader's own template, helpers and values, in a chart without dependencies:
# nothing is downloaded, and nothing else of that chart is judged here.
reader() { # <blueprint folder> <template> <release namespace> [helm args]
  local from="$REPO/$1/chart" template="$2" ns="$3" to="$TMP/$1"
  shift 3
  mkdir -p "$to/templates"
  printf 'apiVersion: v2\nname: reader\nversion: 0.0.0\n' > "$to/Chart.yaml"
  cp "$from/values.yaml" "$to/values.yaml"
  find "$from/templates" "$REPO/platform/topology-lib/chart/templates" -maxdepth 1 -name '_*.tpl' -exec cp {} "$to/templates/" \;
  cp "$from/templates/$template" "$to/templates/"
  helm template reader "$to" --namespace "$ns" "$@"
}

cat > "$TMP/closed-values.yaml" <<'EOF'
seaweedfs:
  s3:
    secretAnnotations:
      reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces: nobody
EOF
helm template seaweedfs "$CHART_DIR" --namespace seaweedfs > "$TMP/source.yaml"
helm template seaweedfs "$CHART_DIR" --namespace seaweedfs -f "$TMP/closed-values.yaml" > "$TMP/closed.yaml"

mkdir "$TMP/readers"
reader platform/gitea objectstorage-secret.yaml gitea --set objectStorage.enabled=true > "$TMP/readers/gitea.yaml"
for slug in acme a1-b2 org-0a1b2c3d-4e5f-6789-abcd-ef0123456789 gitea-team; do
  reader platform/wordpress-tenant media-s3-secret.yaml "$slug" > "$TMP/readers/$slug.yaml"
done

# The Blueprints whose chart asks the reflector for a copy and names the login.
(cd "$REPO" && for chart in platform/*/chart products/*/chart; do
  if grep -rqE '^[^#]*emberstack\.com/reflects' "$chart/templates" 2>/dev/null &&
     grep -rqE '^[^#]*seaweedfs-s3-secret' "$chart/templates" "$chart/values.yaml" 2>/dev/null; then
    dirname "$chart"
  fi
done) > "$TMP/asking.txt"

cat > "$TMP/judge.py" <<'EOF'
import glob, os, re, sys, yaml

tmp, repo = sys.argv[1:]
MARK = "reflector.v1.k8s.emberstack.com/"
CASES = ["platform/gitea", "platform/wordpress-tenant"]
fails = []


def say(ok, text):
    print("  %s  %s" % ("PASS" if ok else "FAIL", text))
    if not ok:
        fails.append(text)


def secrets(path):
    with open(path) as f:
        return [d for d in yaml.safe_load_all(f) if d and d["kind"] == "Secret"]


def source(name):
    found = [s for s in secrets(os.path.join(tmp, name)) if s["metadata"]["name"] == "seaweedfs-s3-secret"]
    if len(found) != 1:
        sys.exit("FAIL %s: %d Secrets seaweedfs-s3-secret, want 1" % (name, len(found)))
    return found[0]["metadata"]["annotations"]


def allows(marks, ns):
    entries = [e.strip() for e in marks.get(MARK + "reflection-allowed-namespaces", "").split(",") if e.strip()]
    hits = [re.search(e, ns) for e in entries]
    return marks.get(MARK + "reflection-allowed") == "true" and (
        not entries or any(h and len(h.group()) == len(ns) for h in hits))


now, closed = source("source.yaml"), source("closed.yaml")
say(now.get(MARK + "reflection-allowed") == "true" and now.get(MARK + "reflection-allowed-namespaces", "").strip() != "",
    "R1 the source allows copies and names who may ask")

files = sorted(glob.glob(os.path.join(tmp, "readers", "*.yaml")))
for path in files:
    ns = os.path.basename(path)[:-len(".yaml")]
    asks = [s for s in secrets(path)
            if s["metadata"].get("annotations", {}).get(MARK + "reflects") == "seaweedfs/seaweedfs-s3-secret"]
    say(len(asks) == 1 and allows(now, ns), "R2 a reader in the namespace %s finds the login" % ns)
    say(not allows(closed, ns), "R5 with another list the reader in %s is refused" % ns)
say(len(files) == 5, "R2 every reader was rendered")

with open(os.path.join(repo, "clusters/_template/bootstrap-kit/placement.yaml")) as f:
    kit = {s["namespace"] for s in yaml.safe_load(f)["spec"]["slots"]} - {"gitea"}
open_to = sorted(n for n in kit | {"default", "kube-public", "kube-node-lease"} if allows(now, n))
say(len(kit) > 20 and not open_to, "R3 no other namespace of the platform may ask: %s" % (open_to or "none"))

with open(os.path.join(tmp, "asking.txt")) as f:
    asking = f.read().split()
say(asking == CASES, "R4 the charts that ask are the ones judged here: %s" % " ".join(asking))
sys.exit(1 if fails else 0)
EOF
python3 "$TMP/judge.py" "$TMP" "$REPO"
echo "s3-secret-readers: all cases passed"

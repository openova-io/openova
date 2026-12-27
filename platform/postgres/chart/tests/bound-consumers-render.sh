#!/usr/bin/env bash
# SEC-621: an instance answers on 5432 to the applications bound to it, and to
# no other Pod. This test does not look for lines: it renders the chart, reads
# the network policies the way the network does (a union of allows, a deny wins,
# a Kubernetes NetworkPolicy sees Pods of its own cluster only) and asks of one
# Pod after the other whether it gets a connection.
#
#   1. one region: an instance in an Organization's namespace
#   2. the same instance as a pair of two regions, both halves
#   3. the three platform databases (slots 16a, 16c, 16d of the bootstrap kit),
#      with their own values, in one region and in a pair, and every slot that
#      dials one of them
#   4. the names of an Application's releases, the long and hashed ones too
#
# CI runs every chart/tests/*.sh as `bash <script> <chart dir>`. Needs helm and
# python3 with PyYAML.
export KUBECONFIG=/dev/null LC_ALL=C
set -euo pipefail

CHART_DIR="$(cd "${1:-$(dirname "$0")/..}" && pwd)"
KIT="$(cd "$CHART_DIR/../../.." && pwd)/clusters/_template/bootstrap-kit"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

cd "$CHART_DIR"
if [ ! -d charts ] || [ -z "$(ls -A charts 2>/dev/null)" ]; then
  helm dependency build >/dev/null
fi

python3 - "$CHART_DIR" "$KIT" "$TMP" <<'PY'
import hashlib, pathlib, re, subprocess, sys
import yaml

chart, kit, tmp = sys.argv[1], pathlib.Path(sys.argv[2]), pathlib.Path(sys.argv[3])
fails, checks = [], 0
SQL, STATUS, METRICS = 5432, 8000, 9187
HERE, PEER = "region-a", "region-b"


def render(release, ns, values, cilium=True):
    f = tmp / "values.yaml"
    f.write_text(yaml.safe_dump(values))
    cmd = ["helm", "template", release, chart, "--namespace", ns, "-f", str(f),
           "--api-versions", "postgresql.cnpg.io/v1"]
    if cilium:
        cmd += ["--api-versions", "cilium.io/v2"]
    r = subprocess.run(cmd, capture_output=True, text=True)
    if r.returncode:
        sys.exit(f"FAIL: the render of {release} ended {r.returncode}: {r.stderr[-1500:]}")
    return [d for d in yaml.safe_load_all(r.stdout)
            if isinstance(d, dict) and d.get("kind") in ("NetworkPolicy", "CiliumNetworkPolicy")]


# ── the reader of the policies ───────────────────────────────────────────────
def pod(ns, labels=None, sa="default", cluster=HERE):
    return {"ns": ns, "labels": labels or {}, "sa": sa, "cluster": cluster}


def match(sel, labels):
    for k, v in (sel.get("matchLabels") or {}).items():
        if labels.get(re.sub("^(k8s|any):", "", k)) != v:
            return False
    for e in sel.get("matchExpressions") or []:
        has, vals = re.sub("^(k8s|any):", "", e["key"]), e.get("values") or []
        ok = {"In": labels.get(has) in vals, "NotIn": labels.get(has) not in vals,
              "Exists": has in labels, "DoesNotExist": has not in labels}[e["operator"]]
        if not ok:
            return False
    return True


def identity(p):
    return dict(p["labels"], **{"io.kubernetes.pod.namespace": p["ns"],
                                "io.cilium.k8s.policy.cluster": p["cluster"],
                                "io.cilium.k8s.policy.serviceaccount": p["sa"]})


def endpoint(sel, p, own):
    keys = list(sel.get("matchLabels") or {}) + [e["key"] for e in sel.get("matchExpressions") or []]
    if not any("io.kubernetes.pod.namespace" in k for k in keys) and p["ns"] != own:
        return False
    return match(sel, identity(p))


def np_peer(f, p, own):
    if "ipBlock" in f or p["cluster"] != HERE:
        return False
    if "namespaceSelector" in f:
        if not match(f["namespaceSelector"], {"kubernetes.io/metadata.name": p["ns"]}):
            return False
    elif p["ns"] != own:
        return False
    return match(f.get("podSelector") or {}, p["labels"])


def cilium_rule(rules, p, own, port):
    for r in rules or []:
        ports = [x["port"] for tp in r.get("toPorts") or [] for x in tp["ports"]]
        if (not ports or str(port) in ports) and any(endpoint(s, p, own) for s in r.get("fromEndpoints") or []):
            return True
    return False


def connects(policies, target, p, port):
    held = allowed = False
    for d in policies:
        s, own = d["spec"], d["metadata"]["namespace"]
        if own != target["ns"]:
            continue
        if d["kind"] == "NetworkPolicy":
            if not match(s["podSelector"], target["labels"]):
                continue
            held = True
            for r in s.get("ingress") or []:
                ports = [x["port"] for x in r.get("ports") or []]
                if (not ports or port in ports) and (not r.get("from") or any(np_peer(f, p, own) for f in r["from"])):
                    allowed = True
        else:
            if not match(s["endpointSelector"], identity(target)):
                continue
            if cilium_rule(s.get("ingressDeny"), p, own, port):
                return False
            held = held or (s.get("enableDefaultDeny") or {}).get("ingress", True)
            allowed = allowed or cilium_rule(s.get("ingress"), p, own, port)
    return allowed or not held


def want(shape, policies, cluster, yes, who, p, port=SQL):
    global checks
    checks += 1
    ns = next(d["metadata"]["namespace"] for d in policies)
    if connects(policies, pod(ns, {"cnpg.io/cluster": cluster}), p, port) != yes:
        fails.append(f"{shape}: {who} {'does NOT reach' if yes else 'REACHES'} {cluster}:{port}")


def app(name):
    return {"app.kubernetes.io/instance": name}


OPERATOR = pod("cnpg-system", {"app.kubernetes.io/name": "cloudnative-pg"})
METER = pod("opentelemetry", {"app.kubernetes.io/name": "opentelemetry-collector"})
STORE = pod("openbao", {"app.kubernetes.io/name": "openbao", "component": "server"}, "openbao")


# ── 1 and 2: an instance of an Organization ──────────────────────────────────
VALUES = {
    "instance": {"name": "my-db", "namespace": "acme"},
    "databases": [
        {"name": "pay", "capability": "postgres", "contract": "v1", "alias": "database",
         "consumer": {"blueprint": "bp-fingate", "application": "pay-app", "namespace": "acme", "mode": "shared"},
         "binding": {"path": "mounted/data/acme/shared/binding-database/e1"}},
        {"name": "wiki", "owner": "wiki", "reflect": {"secretName": "wiki-db", "namespaces": ["wiki-ns"]}},
    ],
    "databaseCredentials": {"static": [
        {"serviceAccount": "reports", "namespace": "acme", "database": "pay", "role": "pay_ro"}]},
}
# The Organization's own rule: every Pod of its namespace to every other.
SAME_ORG = {"kind": "NetworkPolicy", "metadata": {"name": "allow-same-org", "namespace": "acme"},
            "spec": {"podSelector": {}, "ingress": [{"from": [{"podSelector": {}}]}]}}


def pair(side, peers):
    return {"mode": "active-hot-standby", "side": side, "instances": 3,
            "primary": {"region": "region-one"}, "replica": {"region": "region-two"},
            "replication": {"mode": "sync", "sync": {"commit": "remote_apply", "numSync": 1}},
            "networkPolicy": {"crossRegionPeerClusters": peers}}


def organization(shape, topology, cluster, regions):
    v = dict(VALUES, topology=topology)
    if "side" in topology:
        v["secretRegions"] = {"selfRegion": "ra" if topology["side"] == "primary" else "rb", "regions": '["ra","rb"]'}
    pol = render("my-db", "acme", v) + [SAME_ORG]
    for where in regions:
        tag = f"{shape}, from {where}"

        def w(yes, who, ns, labels=None, sa="default", port=SQL):
            want(tag, pol, cluster, yes, who, pod(ns, labels, sa, where), port)
        w(True, "the bound application", "acme", app("pay-app"))
        w(True, "the bound application's release in region A", "acme", app("pay-app-rtz-a"))
        w(True, "the bound application's release in region B", "acme", app("pay-app-rtz-b"))
        w(True, "the namespace a credential is reflected to", "wiki-ns", app("anything"))
        w(True, "the service account with a login of its own", "acme", app("jobs"), "reports")
        w(True, "an instance of the database", "acme", {"cnpg.io/cluster": cluster})
        w(True, "an access session", "acme", {"access.openova.io/session": "true"})
        w(False, "an unbound Pod of the namespace", "acme")
        w(False, "an unbound application of the namespace", "acme", app("other-app"))
        w(False, "another database of the namespace", "acme", {"cnpg.io/cluster": "other-db", **app("other-db")})
        w(False, "the bound application's name in another namespace", "elsewhere", app("pay-app"))
        w(False, "that service account's name in another namespace", "elsewhere", {}, "reports")
        w(False, "a Pod of another namespace", "elsewhere")
    want(shape, pol, cluster, True, "the function test", pod("acme", app("my-db")))
    want(shape, pol, cluster, True, "the secret store", STORE)
    for port in (STATUS, METRICS):
        want(shape, pol, cluster, True, "the database operator", OPERATOR, port)
    want(shape, pol, cluster, True, "the metrics collector", METER, METRICS)
    for who, p in (("the database operator", OPERATOR), ("the metrics collector", METER)):
        want(shape, pol, cluster, False, who, p)
    return pol


organization("one region", {"mode": "singleton", "instances": 1}, "my-db", [HERE])
three = organization("one region, three instances", {"mode": "singleton", "instances": 3}, "my-db", [HERE])
want("one region, three instances", three, "my-db", True, "an instance of the database",
     pod("acme", {"cnpg.io/cluster": "my-db"}), STATUS)
one = organization("a pair, primary half", pair("primary", [PEER]), "my-db", [HERE, PEER])
two = organization("a pair, replica half", pair("secondary", [PEER]), "my-db-replica", [HERE, PEER])
want("a pair, primary half", one, "my-db", True, "the standby of the other region",
     pod("acme", {"cnpg.io/cluster": "my-db-replica"}, cluster=PEER))
want("a pair, replica half", two, "my-db-replica", True, "the returning primary of the other region",
     pod("acme", {"cnpg.io/cluster": "my-db"}, cluster=PEER))
want("a pair", one, "my-db", False, "a region that is no peer", pod("acme", app("pay-app"), cluster="region-z"))

# Without Cilium the Kubernetes rule stands alone and names the same consumers.
plain = render("my-db", "acme", dict(VALUES, topology={"mode": "singleton", "instances": 1}), cilium=False)
want("without Cilium", plain, "my-db", True, "the bound application", pod("acme", app("pay-app")))
want("without Cilium", plain, "my-db", False, "an unbound Pod", pod("acme", app("other-app")))
if any(d["kind"] != "NetworkPolicy" for d in plain):
    fails.append("without Cilium: a CiliumNetworkPolicy renders")


# ── 3: the platform databases, with the values of their slots ────────────────
def slot(name, **env):
    text = re.sub(r"\$\{(\w+)(?::[-=]([^}]*))?\}",
                  lambda m: env.get(m[1], m[2] or ""), (kit / name).read_text())
    return [d for d in yaml.safe_load_all(text) if isinstance(d, dict) and d.get("kind") == "HelmRelease"]


CONSUMERS = {   # every Pod that opens a connection to the database, by hand from the charts
    "16a-bp-postgres-shared.yaml": [
        ("Keycloak", pod("keycloak", app("keycloak"), "keycloak")),
        ("Harbor core", pod("harbor", {"app": "harbor", "component": "core"}, "harbor-core"))],
    "16c-bp-postgres-shared-b.yaml": [
        ("Grafana", pod("grafana", app("grafana"), "grafana")),
        ("PowerDNS", pod("powerdns", app("powerdns"), "powerdns")),
        ("PowerDNS-Admin", pod("powerdns-admin", app("powerdns-admin"), "powerdns-admin"))],
    "16d-bp-postgres-shared-c.yaml": [
        ("the services of the Organizations", pod("org-services", {"app": "billing"})),
        ("FerretDB", pod("org-services", {"app": "ferretdb"})),
        ("OpenOva Flow", pod("catalyst-system", {"app.kubernetes.io/name": "openova-flow-server"}))],
}
SHAPES = {
    "one region": {},
    "a pair, primary region": {"SOVEREIGN_ENABLE_CNPG_PAIR": "true", "SOVEREIGN_REGION_ROLE": "primary",
                               "SOVEREIGN_REGION_CANONICAL_LABEL": "ra"},
    "a pair, second region": {"SOVEREIGN_ENABLE_CNPG_PAIR": "true", "SOVEREIGN_REGION_ROLE": "secondary",
                              "SOVEREIGN_REGION_CANONICAL_LABEL": "rb"},
}
PAIR = {"SOVEREIGN_PRIMARY_REGION": "region-one", "SOVEREIGN_REPLICA_REGION": "region-two",
        "SOVEREIGN_REGIONS_JSON": '["ra","rb"]', "SOVEREIGN_PEER_CLUSTERMESH_NAMES": f'["{PEER}"]'}

# instance -> the namespaces of the releases that name its host or wait for it
dialled, slots = {}, {"bp-postgres-shared": "shared-pg", "bp-postgres-shared-b": "shared-pg-b", "bp-postgres-shared-c": "shared-pg-c"}
for f in sorted(kit.glob("*.yaml")):
    for doc in re.split(r"(?m)^---\s*$", re.sub(r"(?m)(^|\s)#.*$", "", f.read_text())):
        ns = re.search(r"(?m)^  targetNamespace:\s*(\S+)", doc)
        for inst in (set(re.findall(r"\b(shared-pg(?:-[a-z])?)-(?:mesh-)?rw\b", doc))
                     | {slots[d] for d in re.findall(r"(?m)^    - name:\s*(\S+)", doc)
                        # Gitea waits for the slot and has a database of its own (ADR-0027)
                        if d in slots and f.name != "10-gitea.yaml"}):
            if not ns:
                fails.append(f"{f.name} names {inst} in a document without a target namespace")
                continue
            dialled.setdefault(inst, {})[ns[1]] = f.name

for name, consumers in CONSUMERS.items():
    for shape, env in SHAPES.items():
        on = {k: "true" for k in ("SOVEREIGN_ENABLE_SHARED_PG",)}
        hr = next(h for h in slot(name, **on, **env, **(PAIR if env else {}))
                  if h["spec"]["values"].get("databases"))
        v = hr["spec"]["values"]
        v["enabled"] = True
        inst, ns = v["instance"]["name"], v["instance"]["namespace"]
        rel = hr["spec"].get("releaseName") or hr["metadata"]["name"]
        pol = render(rel, hr["spec"].get("targetNamespace") or ns, v)
        clusters = {match_["cnpg.io/cluster"] for d in pol if d["kind"] == "NetworkPolicy"
                    for match_ in [d["spec"]["podSelector"].get("matchLabels") or {}] if "cnpg.io/cluster" in match_}
        tag = f"{inst}, {shape}"
        if len(clusters) != 1:
            fails.append(f"{tag}: the policies select {sorted(clusters)}, want one Cluster")
            continue
        cluster = clusters.pop()
        for region in [HERE] + ([PEER] if env else []):
            for who, p in consumers:
                want(tag, pol, cluster, True, f"{who} of {region}", dict(p, cluster=region))
            for n, by in dialled.get(inst, {}).items():
                if n != ns:
                    want(tag, pol, cluster, True, f"the release of {by} ({n}) of {region}", pod(n, cluster=region))
            want(tag, pol, cluster, False, f"an unbound namespace of {region}", pod("acme", cluster=region))
            want(tag, pol, cluster, False, f"an unbound Pod beside it of {region}", pod(ns, app("other"), cluster=region))
        want(tag, pol, cluster, True, "the secret store", STORE)
        want(tag, pol, cluster, True, "the function test", pod(ns, app(rel)))
        want(tag, pol, cluster, True, "the database operator", OPERATOR, STATUS)
        want(tag, pol, cluster, True, "the metrics collector", METER, METRICS)
if len(dialled) != len(slots):
    fails.append(f"the kit's slots name only {sorted(dialled)}: the search for the hosts is blind")


# ── 4: the release names ─────────────────────────────────────────────────────
def release(name, token):   # HRNameFor, then shortReleaseName, of the application controller
    n = f"{name}-{token}".lower()
    if len(n) > 63:
        n = n[:57].rstrip("-") + "-" + hashlib.sha256(f"{name}\0{token}".encode()).hexdigest()[:5]
    return n if len(n) <= 53 else n[:40] + "-" + hashlib.sha256(n.encode()).hexdigest()[:12]


for size in (7, 47, 48, 57, 58, 63):
    name = ("payments-" * 8)[:size - 1] + "x"
    v = dict(VALUES, topology={"mode": "singleton", "instances": 1})
    v["databases"] = [dict(VALUES["databases"][0], consumer=dict(VALUES["databases"][0]["consumer"], application=name))]
    pol = render("my-db", "acme", v) + [SAME_ORG]
    for token in ("rtz-A", "rtz-B", "mgmt-A", "mgmt-B", "dmz-A", "dmz-B"):
        want(f"a name of {size} characters", pol, "my-db", True, f"the release of {token}", pod("acme", app(release(name, token))))
    want(f"a name of {size} characters", pol, "my-db", True, "the bare name", pod("acme", app(name)))
    want(f"a name of {size} characters", pol, "my-db", False, "a neighbour's release", pod("acme", app(release(name + "y", "rtz-A"))))

for f in fails:
    print("FAIL:", f, file=sys.stderr)
print(f"[bound-consumers] {checks} connections judged, {len(fails)} wrong; slots that dial a platform database: "
      + ", ".join(sorted({by for d in dialled.values() for by in d.values()})))
sys.exit(1 if fails else 0)
PY

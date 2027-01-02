#!/usr/bin/env python3
"""Generate the Blueprint catalogue from every platform/<name>/blueprint.yaml and products/<name>/blueprint.yaml, and from
each entry of platform/_catalog/external.yaml, the register of the charts that another repository builds.

Outputs (all three committed; the pull request that changes an input commits them):
  1. products/catalyst/bootstrap/api/internal/catalog/blueprints.json   (embedded by the catalyst-api)
  2. products/catalyst/bootstrap/ui/src/shared/constants/catalog.generated.ts   (the console)
  3. products/catalyst/chart/templates/catalog-seed/blueprints.yaml   (the seed: the Blueprint objects of every Sovereign,
     a template of the chart products/catalyst/chart)

The seed holds one object for every Blueprint that no seed-exclusions.yaml names. Its spec is the file's spec without the keys
no reader reads from the object (NOT_SEEDED), with spec.source derived (HelmRepository, oci, oci://ghcr.io/openova-io, or the
chart's value for URL_FROM_VALUE and the register; chart: spec.manifests.chart, or the Blueprint's name where that is a path).
The version is the file's spec.version, and the entry's for the register, except: a Blueprint whose chart folder (beside its
file, or the one platform/_catalog/chart-locations.yaml maps it to) is the chart that holds the seed takes the template
{{ .Chart.Version }} (Helm renders it there); one mapped to another chart folder takes that chart's version; one without a
chart folder takes the version that scripts/expected-unpublished-catalog-seed-pins.yaml registers for it. The labels are
SEED_LABELS, the file's labels and the two of the Helm release. Every literal {{ and }} of a value is escaped. The exclusions
are the shared file under platform/_catalog/ and, for a provider's Blueprint (its folder is listed in spec.charts of
infra/providers/<provider>/pack.yaml), that provider's own: a Blueprint is named only in the file of its owner.

Every Blueprint says its class and its lifecycle (contract C1; scripts/codemod-blueprint-c1.py wrote them). A platform-component
and a deprecated Blueprint are unlisted. A Blueprint may say lifecycle supported only when the gate record
(docs/ledger/acceptance/<env>-<run>.json) shows functionTest pass for its chart, at the major and minor version of the Blueprint,
in every region of the record: the one --gate-record names, else the one whose run id platform/_catalog/gate-record.yaml names.
Whoever raises the major or minor version of a supported chart sets its card back to experimental in the same change.

Modes: python3 scripts/generate-catalog.py                 write the outputs in place
       python3 scripts/generate-catalog.py --check         write nothing; exit 1 when a committed output differs
       python3 scripts/generate-catalog.py --dry-run DIR   write the outputs under DIR at their repository paths
       python3 scripts/generate-catalog.py --self-test     prove every failure rule can fail; it prints them, one case each
Exit codes: 0 done or in sync; 1 --check found a stale output; 2 an input is wrong (one line per error, naming the file): also a
missing input folder (platform/, products/ or the kit folder), which would write an empty catalogue or kit, and a run id in
platform/_catalog/gate-record.yaml that is that of no record file, or of more than one.

Each kit slot of outputs 1 and 2 carries ring: the label catalyst.openova.io/ring of the slot's release (its HelmRelease, or the
Flux Kustomization of a slot that applies a folder), null when it has none. The outputs are a function of the inputs alone: no time
is written, so two runs on one tree give the same bytes and a change of one Blueprint changes only its own lines.
"""
import argparse
import difflib
import json
import os
import re
import shutil
import sys
import tempfile

import yaml

OUT_JSON = "products/catalyst/bootstrap/api/internal/catalog/blueprints.json"
OUT_TS = "products/catalyst/bootstrap/ui/src/shared/constants/catalog.generated.ts"
OUT_SEED = "products/catalyst/chart/templates/catalog-seed/blueprints.yaml"
SEED_CHART = "products/catalyst/chart"
KIT = "clusters/_template/bootstrap-kit"
CATALOG = "platform/_catalog"
PROVIDERS = "infra/providers"
EXCLUSIONS = "seed-exclusions.yaml"
CHART_LOCATIONS = CATALOG + "/chart-locations.yaml"
EXTERNAL = CATALOG + "/external.yaml"
EXTERNAL_SCHEMA = "openova.io/catalog-external/v1"
GATE_NAME = CATALOG + "/gate-record.yaml"
GATE_NAME_SCHEMA = "openova.io/catalog-gate-record/v1"
RUN_ID = re.compile(r"\d{8}T\d{6}Z-[0-9a-f]{4}")
RECORDS = "docs/ledger/acceptance"
UNPUBLISHED = "scripts/expected-unpublished-catalog-seed-pins.yaml"
SOURCE = (("kind", "HelmRepository"), ("type", "oci"), ("url", "oci://ghcr.io/openova-io"))
# Blueprints whose spec.source.url is the chart's value catalog.helmRepository.url instead of the address above (the
# same text by default). A new Blueprint joins: scripts/check-upstream-literals.sh refuses one more written address. So has
# every Blueprint of EXTERNAL, without a name here.
URL_FROM_VALUE = ("bp-agenity-hub", "bp-arsvp", "bp-gitea-runner", "bp-project-stage", "bp-vm-migration-kinds")
# Keys of a Blueprint file that neither the application controller nor the console reads from the object; the
# seed does not carry them (catalyst-catalog reads upgrades from Git, core/services/catalyst-catalog/internal/source).
NOT_SEEDED = ("upgrades", "owner", "observability", "outputs", "dependsOn", "storefront")
SEED_LABELS = (("catalyst.openova.io/managed-by", "catalog-seed"), ("catalyst.openova.io/origin", "openova-public"),
               ("catalyst.openova.io/curation", "openova-public"))
# Values written in place of a Helm template, then replaced by it once the objects are escaped.
HELM = {"seed-chart-version-0f3a": "{{ .Chart.Version | quote }}", "release-service-0f3a": "{{ $managedBy }}",
        "release-name-0f3a": "{{ $instance }}", "catalog-address-0f3a": "{{ $.Values.catalog.helmRepository.url }}"}
# Output 1 is JSON, which has no comment: its first key names the generator, as the first lines of output 2 do, so
# that scripts/generator_registry.py lists it.
CLAIM = "Generated by python3 scripts/generate-catalog.py from every blueprint.yaml and bootstrap-kit slot. Do not edit."
SOURCES = ("platform", "products")
IMAGE_STATE, NOT_BUILT = "catalyst.openova.io/image-state", "not-built"
COMMAND = "python3 scripts/generate-catalog.py"
CLASSES = ("application", "data-service", "network-security-service", "ai-service", "infrastructure", "platform-component")
LIFECYCLES = ("experimental", "supported", "deprecated")
ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


class Loader(yaml.SafeLoader):
    """YAML without the timestamp type: a date in a blueprint.yaml stays the string it is written as."""


Loader.yaml_implicit_resolvers = {k: [(t, r) for t, r in v if t != "tag:yaml.org,2002:timestamp"]
                                  for k, v in yaml.SafeLoader.yaml_implicit_resolvers.items()}


def is_num(v):
    return isinstance(v, (int, float)) and not isinstance(v, bool)


def js_str(v):
    """String(v) of JavaScript for the scalar types YAML gives."""
    return json.dumps(v) if v is None or isinstance(v, bool) else str(int(v) if isinstance(v, float) and v.is_integer() else v)


def js_json(v):
    """JSON.stringify(v, null, 2): integral floats print without a fraction."""
    def norm(x):
        if isinstance(x, float) and x.is_integer() and abs(x) < 1e21:
            return int(x)
        if isinstance(x, dict):
            return {str(k): norm(y) for k, y in x.items()}
        if isinstance(x, list):
            return [norm(y) for y in x]
        return x
    return json.dumps(norm(v), indent=2, ensure_ascii=False)


def mapping(v):
    return v if isinstance(v, dict) else None


def strings(v):
    return [x for x in v if isinstance(x, str)] if isinstance(v, list) else []


def inline_list(v):
    return [x for x in (v if isinstance(v, list) else [v]) if x is not None and x != ""]


def topology(raw):
    raw = mapping(raw)
    if raw is None:
        return None
    defaults = mapping(raw.get("defaults")) or {}
    per = {}
    for variant, v in (mapping(raw.get("perTopology")) or {}).items():
        v = mapping(v)
        if v is None:
            continue
        repl, sw, pl = mapping(v.get("replication")), mapping(v.get("switchover")), mapping(v.get("placement"))
        per[js_str(variant)] = {
            "replication": None if repl is None else {
                **{k: repl.get(k) if isinstance(repl.get(k), str) else None for k in ("backend", "mode")},
                "lagSloSeconds": repl.get("lagSloSeconds") if is_num(repl.get("lagSloSeconds")) else None},
            "switchover": None if sw is None else {
                "mechanism": sw.get("mechanism") if isinstance(sw.get("mechanism"), str) else None,
                **{k: sw.get(k) if is_num(sw.get(k)) else None for k in ("rtoSeconds", "rpoSeconds")}},
            "placement": None if pl is None else {
                "tier": pl.get("tier") if isinstance(pl.get("tier"), str) else None,
                "clusters": [js_str(c) for c in inline_list(pl.get("clusters"))],
                "roles": {js_str(k): js_str(r) for k, r in (mapping(pl.get("roles")) or {}).items()}}}
    supported = [js_str(s) for s in inline_list(raw.get("supported"))]
    if not supported and not per:
        return None
    mr, sr = defaults.get("multi-region"), defaults.get("single-region")
    return {"supported": supported, "multiRegion": mr if isinstance(mr, str) else None,
            "singleRegion": sr if isinstance(sr, str) else None, "perTopology": per}


def has_user_ui(endpoints):
    """The backend's blueprintHasUserUIEndpoint: ssoEnabled, launchDefault or the name ui."""
    return any(isinstance(ep, dict) and (ep.get("ssoEnabled") is True or ep.get("launchDefault") is True or str(ep.get("name")).lower() == "ui")
               for ep in (endpoints if isinstance(endpoints, list) else []))


def not_built(doc):
    """Whether the card says that no build publishes its images yet (the annotation IMAGE_STATE)."""
    return (mapping((mapping(doc.get("metadata")) or {}).get("annotations")) or {}).get(IMAGE_STATE) == NOT_BUILT


def entry(rel, doc, errors):
    """One catalogue entry, or None with the reason added to errors."""
    if not isinstance(doc, dict) or doc.get("kind") != "Blueprint":
        errors.append("%s: not a Blueprint object (kind must be Blueprint)" % rel)
        return None
    spec, raw = mapping(doc.get("spec")) or {}, (mapping(doc.get("metadata")) or {}).get("name")
    card = mapping(spec.get("card")) or {}
    folder = re.sub(r"^bp-", "", os.path.basename(os.path.dirname(rel)))
    if isinstance(raw, str) and raw.startswith("bp-"):
        name = raw
    elif isinstance(raw, str) and raw.strip() and re.sub(r"^bp-", "", raw) == folder:
        name = "bp-" + folder
    else:
        errors.append("%s: metadata.name must be bp-<name> or the folder name, got %r" % (rel, raw))
        return None
    slug, ctx, deps = name[3:], mapping(spec.get("contextSchema")), spec.get("depends")
    for key, values in (("class", CLASSES), ("lifecycle", LIFECYCLES)):
        if spec.get(key) not in values:
            errors.append("%s: spec.%s must be one of %s, got %r" % (rel, key, ", ".join(values), spec.get(key)))
            return None
    for key, value in (("class", "platform-component"), ("lifecycle", "deprecated")):
        if spec.get(key) == value and spec.get("visibility") != "unlisted":
            errors.append("%s: a %s Blueprint must be unlisted, got visibility %r" % (rel, value, spec.get("visibility")))
            return None
    return {
        "id": name, "slug": slug,
        "title": card.get("title") if card.get("title") is not None else slug,
        "summary": card.get("summary") if card.get("summary") is not None else "",
        "icon": card.get("icon"), "tagline": card.get("tagline"),
        "tags": card.get("tags") if isinstance(card.get("tags"), list) else [],
        "visibility": spec.get("visibility") if spec.get("visibility") is not None else "unlisted",
        "class": spec.get("class"), "lifecycle": spec.get("lifecycle"), **({"imageState": NOT_BUILT} if not_built(doc) else {}), "version": spec.get("version"),
        "depends": [d for d in ((x if isinstance(x, str) else (mapping(x) or {}).get("blueprint"))
                                for x in (deps if isinstance(deps, list) else [])) if d],
        "shareable": spec.get("shareable") is True,
        "contextSchema": None if ctx is None else {
            **{k: ctx.get(k) if isinstance(ctx.get(k), str) else "" for k in ("kind", "valuesKey")},
            "needs": strings(ctx.get("needs")), "produces": strings(ctx.get("produces"))},
        "topology": topology(spec.get("topology")),
        "hasUserUIEndpoint": spec["hasUserUIEndpoint"] if isinstance(spec.get("hasUserUIEndpoint"), bool)
        else has_user_ui(spec.get("endpoints"))}


def registered(root, errors):
    """[(EXTERNAL, Blueprint document)], one for each entry of the register, whose version and chart the document takes."""
    reg, out = read_yaml(root, EXTERNAL, errors), []
    if reg is None or not os.path.isfile(os.path.join(root, EXTERNAL)):
        return out
    if list(reg)[:1] != ["schema"] or reg["schema"] != EXTERNAL_SCHEMA or not isinstance(reg.get("entries"), list):
        errors.append("%s: needs schema: %s, then the list entries" % (EXTERNAL, EXTERNAL_SCHEMA))
        return out
    for n, x in enumerate(reg["entries"], 1):
        x = mapping(x) or {}
        doc, version, wrong = mapping(x.get("blueprint")) or {}, js_str(x.get("version") or ""), []
        spec = mapping(doc.get("spec")) or {}
        for a in [x] + [mapping(i) or {} for i in (x.get("images") if isinstance(x.get("images"), list) else [])]:
            repo = js_str(a.get("repository") or "")
            if not re.fullmatch(r"ghcr\.io/openova-io(?:/[a-z0-9]+(?:[._-]+[a-z0-9]+)*)+", repo):
                wrong.append('names the repository "%s", want ghcr.io/openova-io/<path> without a tag or a digest' % repo)
            if not re.fullmatch(r"sha256:[0-9a-f]{64}", js_str(a.get("digest"))):
                wrong.append("has no digest of the form sha256: and 64 hex digits for %s" % repo)
        if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", version):
            wrong.append('has the version "%s", want three numbers' % version)
        chart = "" if wrong[:1] and wrong[0].startswith("names") else x["repository"].split("/")[-1]
        names = [(mapping(doc.get("metadata")) or {}).get("name"), (mapping(spec.get("manifests")) or {}).get("chart") or chart]
        wrong += ['holds the Blueprint "%s", and its chart is %s' % (b or "", chart) for b in names if chart and b != chart][:1]
        wrong += ["sets spec.%s, which the register's own fields give" % k for k in ("version", "source") if k in spec]
        wrong += ["lacks apiVersion"] * (doc.get("apiVersion") != "catalyst.openova.io/v1")
        wrong += ["lacks spec.%s" % k for k in ("visibility", "topology") if not spec.get(k)]
        errors += ["%s: entry %d %s" % (EXTERNAL, n, w) for w in wrong]
        out.append((EXTERNAL, dict(doc, spec=dict({"version": version}, **{k: v for k, v in spec.items() if k != "source"}))))
    return out


def blueprints(root, errors, docs=None):
    """The catalogue entries, sorted by id. docs, when given, receives {id: (path, document)}."""
    out, where, found = [], {}, []
    for rel in ["%s/%s/blueprint.yaml" % (top, d) for top in SOURCES for d in sorted(os.listdir(os.path.join(root, top)))]:
        if not os.path.isfile(os.path.join(root, rel)):
            continue
        try:
            with open(os.path.join(root, rel), encoding="utf-8") as f:
                found.append((rel, yaml.load(f, Loader=Loader)))
        except yaml.YAMLError as e:
            errors.append("%s: not YAML: %s" % (rel, str(e).replace("\n", " ")))
    for rel, doc in found + registered(root, errors):
        e = entry(rel, doc, errors)
        if e is None:
            continue
        if e["id"] in where:
            errors.append("%s: Blueprint %s is also declared by %s" % (rel, e["id"], where[e["id"]]))
            continue
        where[e["id"]] = rel
        out.append(e)
        if docs is not None:
            docs[e["id"]] = (rel, doc)
    for e in out:
        for d in e["depends"]:
            if d not in where:
                errors.append("%s: depends names %s, which no blueprint.yaml declares" % (where[e["id"]], d))
    return sorted(out, key=lambda e: e["id"])


def kit(root):
    """The kit slots NN-<name>.yaml in install order, not the source part NN-<name>-source.yaml of a split slot; the id comes from the file name."""
    base, out = os.path.join(root, KIT), []
    for name in sorted(os.listdir(base)):
        m = re.match(r"^(\d+)-(.+)\.yaml$", name)
        if not m or name == "kustomization.yaml" or name.endswith("-source.yaml"):
            continue
        slug = re.sub(r"^bp-", "", m.group(2))
        with open(os.path.join(base, name), encoding="utf-8") as f:
            labels = [(mapping((mapping(d.get("metadata")) or {}).get("labels")) or {}).get("catalyst.openova.io/ring")
                      for d in yaml.load_all(f, Loader=Loader) if mapping(d) and d.get("kind") in ("HelmRelease", "Kustomization")]
        out.append({"id": "bp-" + slug, "slug": slug, "label": slug, "file": name, "order": int(m.group(1)),
                    "ring": next((r for r in labels if r), None)})
    return sorted(out, key=lambda k: k["order"])


def chart_version(root, name, spec, locations):
    """The version of the chart of a Blueprint: its chart location's Chart.yaml, else the file's spec.version."""
    if isinstance(locations.get(name), str):
        return js_str((read_yaml(root, "%s/Chart.yaml" % locations[name], []) or {}).get("version"))
    return js_str(spec.get("version"))


def named_record(root, errors):
    """The path of the one gate record whose run id GATE_NAME names; None without that file, or with an error."""
    doc = read_yaml(root, GATE_NAME, errors)
    if not doc:
        return None
    run, folder = js_str(doc.get("gateRecord")), os.path.join(root, RECORDS)
    found = sorted(f for f in (os.listdir(folder) if os.path.isdir(folder) else []) if f.endswith("-%s.json" % run))
    if doc.get("schema") == GATE_NAME_SCHEMA and RUN_ID.fullmatch(run) and len(found) == 1:
        return os.path.join(folder, found[0])
    errors.append("%s: needs schema %s and gateRecord, the run id of one record in %s; %s is that of %s" % (GATE_NAME, GATE_NAME_SCHEMA, RECORDS, run, ", ".join(found) or "no record"))
    return None


def proof(root, docs, gate, errors):
    """The supported rule: each Blueprint that says lifecycle supported needs functionTest pass for its chart, at its
    major and minor version, in every region of the gate record: the given one, else the one GATE_NAME names."""
    supported = sorted(n for n, (rel, doc) in docs.items() if (mapping(doc.get("spec")) or {}).get("lifecycle") == "supported")
    if not supported:
        return
    gate = named_record(root, errors) if gate is None else gate
    if gate is None:
        for n in supported:
            errors.append("%s: lifecycle supported needs a gate record: --gate-record, or its run id in %s" % (docs[n][0], GATE_NAME))
        return
    try:
        with open(gate, encoding="utf-8") as f:
            rec = json.load(f)
        charts = rec["artifacts"]["charts"]
        regions = sorted({c["region"] for c in charts})
    except (OSError, ValueError, KeyError, TypeError) as e:
        errors.append("%s: not a gate record with artifacts.charts[].region: %s" % (gate, e))
        return
    locations = mapping((read_yaml(root, CHART_LOCATIONS, []) or {}).get("charts")) or {}
    for n in supported:
        rel, doc = docs[n]
        want = ".".join(chart_version(root, n, mapping(doc.get("spec")) or {}, locations).split(".")[:2])
        missing = [r for r in regions if not any(
            isinstance(c, dict) and c.get("region") == r and n in (c.get("blueprint"), c.get("chart"))
            and c.get("functionTest") == "pass" and ".".join(str(c.get("version", "")).split(".")[:2]) == want
            for c in charts)]
        if not regions or missing:
            errors.append("%s: lifecycle supported, but %s shows no functionTest pass for %s %s.x in region %s" % (rel, os.path.basename(gate), n, want, ", ".join(missing) or "(the record lists no region)"))


def render(root, gate=None):
    """(errors, {path: text})."""
    errors = ["%s/: input folder is missing; run from a checkout that has it" % d
              for d in SOURCES + (KIT,) if not os.path.isdir(os.path.join(root, d))]
    if errors:
        return errors, {}
    docs = {}
    entries = blueprints(root, errors, docs)
    if errors:
        return errors, {}
    excluded = data_files(root, docs, errors)
    proof(root, docs, gate, errors)
    seed = seed_text(root, docs, excluded, errors)
    if errors:
        return errors, {}
    payload = {"comment": CLAIM, "blueprints": entries, "bootstrapKit": kit(root)}
    files = sorted({EXTERNAL if docs[e["id"]][0] == EXTERNAL else "platform/%s/blueprint.yaml" % e["slug"] for e in entries})
    parts = {"ENTRIES": js_json(entries), "FILES": js_json(files), "KIT": js_json(payload["bootstrapKit"])}
    ts = re.sub(r"@(ENTRIES|FILES|KIT)@", lambda m: parts[m.group(1)], TS)
    return [], {OUT_JSON: js_json(payload) + "\n", OUT_TS: ts, OUT_SEED: seed}


def read_yaml(root, rel, errors):
    """The one document of a data file as a mapping, {} when the file is absent, None (with an error) when unreadable."""
    p = os.path.join(root, rel)
    if not os.path.isfile(p):
        return {}
    try:
        with open(p, encoding="utf-8") as f:
            doc = yaml.load(f, Loader=Loader)
    except yaml.YAMLError as e:
        errors.append("%s: not YAML: %s" % (rel, str(e).replace("\n", " ")))
        return None
    if doc is None:
        return {}
    if not isinstance(doc, dict):
        errors.append("%s: not a mapping" % rel)
        return None
    return doc


def data_files(root, docs, errors):
    """{name: reason} from the shared exclusions file under platform/_catalog/ and each provider's own.

    The owner of a Blueprint whose folder a provider's pack.yaml lists in spec.charts is that provider's data file;
    the owner of every other Blueprint is the shared one. An entry outside its owner's file is an error."""
    base = os.path.join(root, PROVIDERS)
    packs = sorted(p for p in os.listdir(base) if os.path.isfile(os.path.join(base, p, "pack.yaml"))) if os.path.isdir(base) else []
    owner = {}
    for p in packs:
        pack = read_yaml(root, "%s/%s/pack.yaml" % (PROVIDERS, p), errors) or {}
        for c in (mapping(pack.get("spec")) or {}).get("charts") or []:
            owner["platform/%s/blueprint.yaml" % c] = "%s/%s" % (PROVIDERS, p)
    excluded = {}
    for home in [CATALOG] + ["%s/%s" % (PROVIDERS, p) for p in packs]:
        rel = "%s/%s" % (home, EXCLUSIONS)
        listed = (read_yaml(root, rel, errors) or {}).get("exclusions")
        if listed is not None and not isinstance(listed, list):
            errors.append("%s: exclusions must be a list" % rel)
            continue
        for x in listed or []:
            name, reason = (x.get("blueprint"), x.get("reason")) if isinstance(x, dict) else (None, None)
            if not isinstance(name, str) or not isinstance(reason, str) or not reason.strip():
                errors.append("%s: an entry of exclusions needs a blueprint and a reason, got %r" % (rel, x))
            elif name not in docs:
                errors.append("%s: exclusions names %s, which no blueprint.yaml declares" % (rel, name))
            elif owner.get(docs[name][0], CATALOG) != home:
                errors.append("%s: exclusions names %s; it is declared in %s/%s" % (rel, name, owner.get(docs[name][0], CATALOG), EXCLUSIONS))
            elif name in excluded:
                errors.append("%s: exclusions names %s twice" % (rel, name))
            else:
                excluded[name] = reason
    return excluded


class SeedDumper(yaml.SafeDumper):
    """Block YAML whose quoted scalars are double-quoted and whose lists of scalars are written [a, b]: the line
    readers of the seed strip only double quotes, and some read a list of modes in that form."""

    def choose_scalar_style(self):
        style = super().choose_scalar_style()
        return '"' if style == "'" else style


SeedDumper.add_representer(list, lambda d, v: d.represent_sequence(
    "tag:yaml.org,2002:seq", v, flow_style=all(not isinstance(x, (dict, list)) for x in v)))


def seed_text(root, docs, excluded, errors):
    """Output 3: the seed template. Errors are appended to errors."""
    locations = mapping((read_yaml(root, CHART_LOCATIONS, errors) or {}).get("charts")) or {}
    for name, folder in sorted(locations.items()):
        chart = read_yaml(root, "%s/Chart.yaml" % folder, errors) if isinstance(folder, str) else None
        if name not in docs:
            errors.append("%s: charts names %s, which no blueprint.yaml declares" % (CHART_LOCATIONS, name))
        elif not chart or chart.get("name") != name:
            errors.append("%s: %s maps to %s, whose Chart.yaml is missing or names another chart" % (CHART_LOCATIONS, name, folder))
    registered = {}
    for x in (read_yaml(root, UNPUBLISHED, errors) or {}).get("unpublished") or []:
        if isinstance(x, dict) and x.get("chart"):
            registered[x["chart"]] = js_str(x.get("version"))
    objects = []
    for name in sorted(n for n in docs if n not in excluded):
        rel, doc = docs[name]
        spec = mapping(doc.get("spec")) or {}
        if "source" in spec:
            errors.append("%s: spec.source is derived from the name and the version; delete it" % rel)
            continue
        version = chart_version(root, name, spec, locations)
        if locations.get(name, os.path.dirname(rel) + "/chart") == SEED_CHART:
            version = "seed-chart-version-0f3a"
        elif rel != EXTERNAL and name not in locations and not os.path.isfile(os.path.join(root, os.path.dirname(rel), "chart", "Chart.yaml")):
            if name not in registered:
                errors.append("%s: %s is seeded and has no chart folder, no entry in %s and no pin in %s; add its chart or exclude it in %s" % (rel, name, CHART_LOCATIONS, UNPUBLISHED, EXCLUSIONS))
                continue
            version = registered[name]
        chart = str((mapping(spec.get("manifests")) or {}).get("chart") or name)
        source = dict(SOURCE + (("chart", name if "/" in chart else chart), ("version", version)))
        if name in URL_FROM_VALUE or rel == EXTERNAL:
            source["url"] = "catalog-address-0f3a"
        out = {}
        for k, v in ((k, v) for k, v in spec.items() if k not in NOT_SEEDED):
            out[k] = version if k == "version" else v
            if k == "manifests":
                out["source"] = source
        out.setdefault("source", source)
        labels = dict(SEED_LABELS)
        for k, v in (mapping((mapping(doc.get("metadata")) or {}).get("labels")) or {}).items():
            labels.setdefault(k, v)
        labels.update({"app.kubernetes.io/managed-by": "release-service-0f3a", "app.kubernetes.io/instance": "release-name-0f3a"})
        objects.append({"apiVersion": "catalyst.openova.io/v1", "kind": "Blueprint",
                        "metadata": {"name": name, "labels": labels, **({"annotations": {IMAGE_STATE: NOT_BUILT}} if not_built(doc) else {})}, "spec": out})
    body = "".join("---\n" + yaml.dump(o, Dumper=SeedDumper, sort_keys=False, default_flow_style=False,
                                        width=1 << 20, allow_unicode=True) for o in objects)
    body = re.sub(r"\{\{|\}\}", lambda m: '{{ "%s" }}' % m.group(0), body)
    body = re.sub("|".join(HELM), lambda m: HELM[m.group(0)], body)
    return SEED_HEAD + body + "{{- end }}\n"


def write(base, outputs):
    for rel, text in outputs.items():
        p = os.path.join(base, rel)
        os.makedirs(os.path.dirname(p), exist_ok=True)
        with open(p, "w", encoding="utf-8") as f:
            f.write(text)


def main(argv=None):
    ap = argparse.ArgumentParser(description="Generate the embedded and console Blueprint catalogue.")
    mode = ap.add_mutually_exclusive_group()
    mode.add_argument("--check", action="store_true", help="exit 1 when a committed output differs; write nothing")
    mode.add_argument("--dry-run", metavar="DIR", help="write the outputs under DIR instead of in place")
    mode.add_argument("--self-test", action="store_true", help="prove every rule can fail")
    ap.add_argument("--gate-record", metavar="FILE", help="the gate record that proves lifecycle supported (default: the one %s names)" % GATE_NAME)
    ap.add_argument("--root", default=ROOT, help=argparse.SUPPRESS)
    a = ap.parse_args(argv)
    if a.self_test:
        return self_test()
    errors, outputs = render(a.root, a.gate_record)
    if errors:
        for e in errors:
            print("generate-catalog: " + e, file=sys.stderr)
        return 2
    if a.check:
        stale = 0
        for rel, text in outputs.items():
            try:
                with open(os.path.join(a.root, rel), encoding="utf-8") as f:
                    old = f.read()
            except OSError:
                old = ""
            if old != text:
                stale = 1
                print("generate-catalog: %s is stale; run %s and commit the result" % (rel, COMMAND), file=sys.stderr)
                sys.stderr.writelines(list(difflib.unified_diff(old.splitlines(True), text.splitlines(True), rel, rel + " (generated)"))[:60])
        if not stale:
            print("generate-catalog: %s are in sync" % ", ".join(sorted(outputs)))
        return stale
    write(a.dry_run or a.root, outputs)
    print("generate-catalog: wrote %d Blueprints, %d kit slots and %d seed objects to %s" % (
        len(json.loads(outputs[OUT_JSON])["blueprints"]), len(json.loads(outputs[OUT_JSON])["bootstrapKit"]),
        outputs[OUT_SEED].count("\nkind: Blueprint\n"), a.dry_run or "the repository"))
    return 0


def self_test():
    """One failing case per rule, in a scratch tree; each must give its exit code."""
    good = ("kind: Blueprint\nmetadata:\n  name: bp-%s\nspec:\n  version: 1.0.0\n  class: application\n  lifecycle: experimental\n"
            "  card:\n    summary: |\n      Two\n      lines\n")
    supported = good.replace("experimental", "supported") % "b"
    record = lambda tests: json.dumps({"artifacts": {"charts": [
        {"region": r, "release": "bp-b", "chart": "bp-b", "version": v, "blueprint": "bp-b", "functionTest": ft} for r, v, ft in tests]}})
    pack = PROVIDERS + "/p/pack.yaml"
    run = "20260101T000000Z-0a1b"
    name = {"platform/b/blueprint.yaml": supported, GATE_NAME: 'schema: %s\ngateRecord: "%s"\n' % (GATE_NAME_SCHEMA, run)}
    named = lambda tests: dict(name, **{"%s/env-%s.json" % (RECORDS, run): record(tests)})
    artifact = "repository: ghcr.io/openova-io/x/%s\n%s  digest: sha256:" + "1" * 64 + "\n"
    external = ("schema: " + EXTERNAL_SCHEMA + "\nentries:\n- " + artifact % ("bp-x", "  version: 1.4.2\n") + "  images:\n  - " + artifact % ("server", "  ")
                + "  blueprint:\n    apiVersion: catalyst.openova.io/v1\n" + re.sub("(?m)^", "    ", good % "x").rstrip()
                + "\n      visibility: listed\n      topology: {supported: [singleton]}\n").replace("      version: 1.0.0\n", "")
    cases = [
        ("a registered chart is in the catalogue", {EXTERNAL: external}, ["registered"], 0),
        ("a registered chart without a digest exits 2", {EXTERNAL: re.sub("\n  digest: .*", "", external)}, [], 2),
        ("a registered image without a digest exits 2", {EXTERNAL: re.sub("\n    digest: .*", "", external)}, [], 2),
        ("a clean tree generates", {}, [], 0),
        ("a file that is not YAML exits 2", {"platform/b/blueprint.yaml": "kind: [\n"}, [], 2),
        ("a file that is not a Blueprint exits 2", {"platform/b/blueprint.yaml": "kind: Chart\nmetadata:\n  name: bp-b\n"}, [], 2),
        ("a name that is neither bp-<name> nor the folder exits 2", {"platform/b/blueprint.yaml": good.replace("bp-%s", "other")}, [], 2),
        ("two Blueprints with one name exit 2", {"products/a/blueprint.yaml": good % "a"}, [], 2),
        ("a depends entry that names no Blueprint exits 2", {"platform/b/blueprint.yaml": good % "b" + "  depends:\n  - blueprint: bp-none\n"}, [], 2),
        ("--check after a hand edit exits 1", {}, ["edit"], 1),
        ("--check on a fresh generation exits 0", {}, ["check"], 0),
        ("two runs give the same bytes", {}, ["twice"], 0),
        ("a missing kit folder exits 2", {}, ["nokit"], 2),
        ("--check after a hand edit of the seed exits 1", {}, ["seed"], 1),
        ("a Blueprint file that carries spec.source exits 2", {"platform/b/blueprint.yaml": good % "b" + "  source:\n    kind: x\n"}, [], 2),
        ("an exclusion that names no Blueprint file exits 2", {CATALOG + "/" + EXCLUSIONS: "exclusions:\n- {blueprint: bp-z, reason: r}\n"}, [], 2),
        ("an exclusion without a reason exits 2", {CATALOG + "/" + EXCLUSIONS: "exclusions:\n- {blueprint: bp-b}\n"}, [], 2),
        ("a Blueprint excluded twice exits 2", {CATALOG + "/" + EXCLUSIONS: "exclusions:\n- {blueprint: bp-b, reason: r}\n- {blueprint: bp-b, reason: r}\n"}, [], 2),
        ("a provider's Blueprint excluded in the shared file exits 2", {pack: "spec:\n  charts: [b]\n", CATALOG + "/" + EXCLUSIONS: "exclusions:\n- {blueprint: bp-b, reason: r}\n"}, [], 2),
        ("a provider's file naming a Blueprint its pack does not list exits 2", {pack: "spec:\n  charts: [a]\n", PROVIDERS + "/p/" + EXCLUSIONS: "exclusions:\n- {blueprint: bp-b, reason: r}\n"}, [], 2),
        ("a Blueprint without spec.class exits 2", {"platform/b/blueprint.yaml": (good % "b").replace("  class: application\n", "")}, [], 2),
        ("a spec.lifecycle that is not one of its values exits 2", {"platform/b/blueprint.yaml": (good % "b").replace("experimental", "beta")}, [], 2),
        ("a listed platform-component exits 2", {"platform/b/blueprint.yaml": (good % "b").replace("application", "platform-component") + "  visibility: listed\n"}, [], 2),
        ("a deprecated Blueprint that is not unlisted exits 2", {"platform/b/blueprint.yaml": (good % "b").replace("experimental", "deprecated")}, [], 2),
        ("lifecycle supported without --gate-record exits 2", {"platform/b/blueprint.yaml": supported}, [], 2),
        ("lifecycle supported with a region whose function test did not pass exits 2", {"platform/b/blueprint.yaml": supported, "rec.json": record([("a", "1.0.3", "pass"), ("b", "1.0.3", "none")])}, ["gate"], 2),
        ("lifecycle supported with a pass at another minor version exits 2", {"platform/b/blueprint.yaml": supported, "rec.json": record([("a", "1.1.0", "pass"), ("b", "1.1.0", "pass")])}, ["gate"], 2),
        ("lifecycle supported with a pass in every region of the record exits 0", {"platform/b/blueprint.yaml": supported, "rec.json": record([("a", "1.0.3", "pass"), ("b", "1.0.7", "pass")])}, ["gate"], 0),
        ("supported with the committed record name exits 0", named([("a", "1.0.3", "pass"), ("b", "1.0.7", "pass")]), [], 0),
        ("supported with neither --gate-record nor the committed name exits 2", {"platform/b/blueprint.yaml": supported, "%s/env-%s.json" % (RECORDS, run): record([("a", "1.0.3", "pass")])}, [], 2),
        ("committed name without a record file exits 2", name, [], 2),
        ("supported with a failed test exits 2", named([("a", "1.0.3", "pass"), ("b", "1.0.7", "fail")]), [], 2),
        ("a chart location whose chart has another name exits 2", {CHART_LOCATIONS: "charts:\n  bp-b: platform/a/chart\n"}, [], 2),
        ("a seeded Blueprint without a chart, a chart location or a registered pin exits 2", {"platform/d/blueprint.yaml": good % "d"}, [], 2),
    ]
    failed = 0
    for title, extra, how, want in cases:
        d = tempfile.mkdtemp()
        try:
            files = {"platform/a/blueprint.yaml": good % "a", "platform/b/blueprint.yaml": good % "b",
                     "products/c/blueprint.yaml": good % "c", KIT + "/01-a.yaml": "kind: HelmRelease\n"}
            for n, top in (("a", "platform"), ("b", "platform"), ("c", "products")):
                files["%s/%s/chart/Chart.yaml" % (top, n)] = "name: bp-%s\nversion: 1.0.0\n" % n
            files.update(extra)
            for rel, text in files.items():
                os.makedirs(os.path.dirname(os.path.join(d, rel)), exist_ok=True)
                with open(os.path.join(d, rel), "w") as f:
                    f.write(text)
            if "nokit" in how:
                shutil.rmtree(os.path.join(d, KIT))
            got = _quiet(["--root", d] + (["--gate-record", os.path.join(d, "rec.json")] if "gate" in how else []))
            if how and how != ["gate"] and got == 0:
                for word, rel in (("edit", OUT_TS), ("seed", OUT_SEED)):
                    if word in how:
                        with open(os.path.join(d, rel), "a") as f:
                            f.write("# hand edit\n")
                if "registered" in how:
                    made, want_seed = _read(d), 'url: %s\n    chart: bp-x\n    version: 1.4.2\n' % HELM["catalog-address-0f3a"]
                    versions = {b["id"]: b["version"] for b in json.loads(made[OUT_JSON])["blueprints"]}
                    got = 0 if versions.get("bp-x") == "1.4.2" and want_seed in made[OUT_SEED] and '"%s"' % EXTERNAL in made[OUT_TS] else 1
                elif "twice" in how:
                    first = _read(d)
                    _quiet(["--root", d])
                    got = 0 if _read(d) == first and json.loads(first[OUT_JSON])["blueprints"][0]["summary"] == "Two\nlines\n" else 1
                else:
                    got = _quiet(["--root", d, "--check"])
        finally:
            shutil.rmtree(d)
        ok = got == want
        failed += not ok
        print("%s %s (exit %s)" % ("ok  " if ok else "FAIL", title, got))
    print("self-test: %d of %d cases fail" % (failed, len(cases)) if failed else "self-test: all %d cases pass" % len(cases))
    return 1 if failed else 0


def _quiet(argv):
    out, err = sys.stdout, sys.stderr
    sys.stdout = sys.stderr = open(os.devnull, "w")
    try:
        return main(argv)
    finally:
        sys.stdout.close()
        sys.stdout, sys.stderr = out, err


def _read(d):
    out = {}
    for rel in (OUT_JSON, OUT_TS, OUT_SEED):
        with open(os.path.join(d, rel)) as f:
            out[rel] = f.read()
    return out


SEED_HEAD = """{{- /* Generated by python3 scripts/generate-catalog.py from every blueprint.yaml. Do not edit: change the Blueprint file and run the generator. */ -}}
{{- /*
The Blueprint objects every Sovereign holds from its first install, so /api/v1/catalog lists the catalogue from
handover on: one object for each platform/<name>/blueprint.yaml and products/<name>/blueprint.yaml that no
seed-exclusions.yaml names. The whole set is gated on .Values.catalogSeed.enabled, and every object carries the
label catalyst.openova.io/managed-by: catalog-seed. See _README.txt beside this file.
*/ -}}
{{- if .Values.catalogSeed.enabled }}
{{- $managedBy := .Release.Service -}}
{{- $instance := .Release.Name -}}
"""

TS = """// AUTO-GENERATED — do not edit by hand.
//
// Generated by python3 scripts/generate-catalog.py from every
// platform/<name>/blueprint.yaml + products/<name>/blueprint.yaml in the
// monorepo. Re-run it from the repository root after adding or modifying a
// blueprint.yaml or a bootstrap-kit slot, and commit the result.
//
// Per docs/INVIOLABLE-PRINCIPLES.md #4 ("never hardcode") this is the ONLY
// place the Catalyst component catalog lives. Both StepComponents (wizard
// app selection) and StepProvisioning (progress timeline) read from here.
//
// Source-of-truth files: see PLATFORM_BLUEPRINT_FILES in this file.

export type BlueprintVisibility = 'listed' | 'unlisted' | 'private'

/** What kind of thing a Blueprint installs (spec.class). */
export type BlueprintClass =
  | 'application'
  | 'data-service'
  | 'network-security-service'
  | 'ai-service'
  | 'infrastructure'
  | 'platform-component'

/** Support stage of a Blueprint (spec.lifecycle). */
export type BlueprintLifecycle = 'experimental' | 'supported' | 'deprecated'

export interface BlueprintCardEntry {
  /** Full Blueprint id, e.g. "bp-cilium". */
  id: string
  /** Slug = id without the "bp-" prefix. */
  slug: string
  /** Display title (card.title). Falls back to slug. */
  title: string
  /** One-paragraph summary (card.summary). */
  summary: string
  /** Optional icon path (card.icon). Relative to the Blueprint folder. */
  icon: string | null
  /** Optional one-line tagline (card.tagline). */
  tagline: string | null
  /** Tags (card.tags). */
  tags: string[]
  /** listed = appears in marketplace, unlisted = mandatory infra, private = org-only. */
  visibility: BlueprintVisibility
  /** What kind of thing this Blueprint installs (spec.class). */
  class: BlueprintClass
  /** Support stage (spec.lifecycle). */
  lifecycle: BlueprintLifecycle
  /** Only on a card whose images no build publishes yet: nobody can install it. */
  imageState?: 'not-built'
  /** Blueprint semver. */
  version: string | null
  /** Other Blueprint ids this Blueprint depends on. */
  depends: string[]
  /** #3370 — instances support multi-application reuse (Contexts). */
  shareable: boolean
  /** #3370 — the Context declaration (null when not shareable). */
  contextSchema: BlueprintContextSchema | null
  /**
   * #3375 — declared topology + DR contract, lifted verbatim from the
   * Blueprint's `spec.topology` (the same source docs/topology-matrix.md
   * promotes). Read back by the AppDetail Topology tab for every app so
   * the operator sees the app's real declared class + DR mechanism +
   * per-cluster placement — not a blank editor. null when the Blueprint
   * ships no topology block.
   */
  topology: BlueprintTopology | null
  /**
   * #3656 (founder #6) — whether this Blueprint declares a user-facing UI
   * endpoint (ssoEnabled / launchDefault / name="ui" in spec.endpoints[]),
   * mirroring the BE's blueprintHasUserUIEndpoint. The AppCard reads this
   * to show a confident disabled "Open…" placeholder for a front-door app
   * while its live externalURL resolves (no late pop-in), and to suppress
   * any placeholder for a headless app (no transient chip).
   */
  hasUserUIEndpoint: boolean
}

/**
 * #3370 — what a Context is for a shareable Blueprint. The kind label
 * (db | topic | bucket | keyspace) prefixes every Context in the
 * console; valuesKey names the array in the instance's IaC values where
 * Context entries live; needs/produces describe the provisioning form
 * inputs and the consumer-visible outputs.
 */
export interface BlueprintContextSchema {
  kind: string
  valuesKey: string
  needs: string[]
  produces: string[]
}

/**
 * #3375 — the per-Blueprint topology declaration the console reads back.
 *
 *   supported       — declared topology variants (e.g. [active-hot-standby, singleton])
 *   multiRegion     — defaults.multi-region (the class a 2-region Sovereign picks)
 *   singleRegion    — defaults.single-region (the class a 1-region Sovereign picks)
 *   perTopology     — DR contract per variant (replication + switchover + placement roles)
 */
export interface BlueprintTopology {
  supported: string[]
  multiRegion: string | null
  singleRegion: string | null
  perTopology: Record<string, BlueprintTopologyVariant>
}

export interface BlueprintTopologyVariant {
  replication: {
    backend: string | null
    mode: string | null
    lagSloSeconds: number | null
  } | null
  switchover: {
    mechanism: string | null
    rtoSeconds: number | null
    rpoSeconds: number | null
  } | null
  placement: {
    tier: string | null
    clusters: string[]
    roles: Record<string, string>
  } | null
}

/**
 * Every Blueprint discovered at build time. Order is stable (sorted by id).
 *
 * StepComponents filters this with `visibility === 'listed'` to render the
 * marketplace card grid; StepProvisioning uses the same source to label
 * bootstrap-kit phases when the SSE backend emits Flux Kustomization events.
 */
export const ALL_BLUEPRINTS: readonly BlueprintCardEntry[] = @ENTRIES@ as const

/** Subset of ALL_BLUEPRINTS whose visibility is 'listed' — what shows in the wizard's StepComponents card grid. */
export const LISTED_BLUEPRINTS: readonly BlueprintCardEntry[] = ALL_BLUEPRINTS.filter(b => b.visibility === 'listed')

/** Lookup: id → entry. */
export const BLUEPRINT_BY_ID: Readonly<Record<string, BlueprintCardEntry>> = Object.fromEntries(
  ALL_BLUEPRINTS.map(b => [b.id, b])
)

/**
 * #3375 — Lookup: blueprint id → declared topology (null when the
 * Blueprint ships no topology block). The AppDetail Topology tab resolves
 * an app's matrix-declared class + DR mechanism + per-cluster roles from
 * here, keyed on either the `bp-<name>` id or the bare slug.
 */
export const TOPOLOGY_BY_ID: Readonly<Record<string, BlueprintTopology>> = Object.fromEntries(
  ALL_BLUEPRINTS.filter(b => b.topology != null).flatMap(b => {
    const t = b.topology as BlueprintTopology
    return [[b.id, t], [b.slug, t]]
  })
)

/** Source files this catalog was built from (for diagnostics / CI logs). */
export const PLATFORM_BLUEPRINT_FILES: readonly string[] = @FILES@ as const

/**
 * Bootstrap-kit Blueprints reconciled by Flux on every freshly-provisioned
 * Sovereign cluster, in numerical install order (the NN- prefix on each
 * file under clusters/_template/bootstrap-kit/). The provision page reads
 * this to render the always-installed bubbles in dependency / install
 * order alongside the user's selected components.
 */
export interface BootstrapKitEntry {
  /** Full Blueprint id, e.g. "bp-cilium". */
  id: string
  /** Slug = id without the "bp-" prefix. */
  slug: string
  /** Display label = slug. */
  label: string
  /** Source filename under clusters/_template/bootstrap-kit/. */
  file: string
  /** Numerical prefix on the filename — defines install order. */
  order: number
  /** Ring of the slot: the label catalyst.openova.io/ring of its release (null when it has none). */
  ring: string | null
}

export const BOOTSTRAP_KIT: readonly BootstrapKitEntry[] = @KIT@ as const
"""

if __name__ == "__main__":
    sys.exit(main())

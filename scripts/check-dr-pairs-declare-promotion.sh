#!/usr/bin/env bash
# ─────────────────────────────────────────────────────────────────────────────
# #5623 CLASS GATE — every CNPG DR pair in this catalog must DECLARE, and
# actually RENDER, the mechanism that promotes its standby on a region kill.
# ─────────────────────────────────────────────────────────────────────────────
#
# THE DEFECT THIS EXISTS TO PREVENT
# ---------------------------------
# hw292 G12 region-kill, 2026-08-03, T0 = 20:01:27Z, hard os-stop of all four
# region-A ECS. `bp-cnpg-pair`'s region-B dr-promoter did exactly what it was
# built to do: primary loss at 20:01:45Z, 120s hold, PROMOTING at 20:03:43Z,
# RPO=0, post-kill write accepted, zero operator action.
#
# The three `bp-postgres` shared-pg pairs did nothing. They render the IDENTICAL
# split-side standby shape — same `replica.enabled: true`, same
# `bootstrap.pg_basebackup`, same WAL stream over the same ClusterMesh `-mesh`
# Service — but shipped no region-local promoter, so `shared-pg-replica`,
# `shared-pg-b-replica` and `shared-pg-c-replica` each stayed
# `pg_is_in_recovery() = t` for the WHOLE outage. keycloak is a shared-pg
# consumer, so the auth path could not recover in region-B even in principle.
#
# Enumerating region-B Deployments during the outage returned exactly ONE DR
# actor for FOUR pairs. Nothing in the source distinguished the pair that
# promotes from the three that cannot: all four rendered valid YAML, all four
# reported Ready, and the difference only became observable by killing a region.
#
# WHY A CATALOG-WIDE GATE AND NOT A PER-CHART TEST
# ------------------------------------------------
# bp-cnpg-pair's own render test asserted its promoter was present, and passed,
# for every one of the months bp-postgres had none. A property proven in ONE
# place and assumed fleet-wide is the exact shape of #5591 and of this issue.
# So the gate ENUMERATES the catalog: any template that renders a CNPG standby
# half is in scope, whether or not its author thought about failover.
#
# WHY THE ASSERTIONS LOOK LIKE THIS
# ---------------------------------
#   1. NEVER assert on a KEY. `grep -q dr-promoter` passes on a comment, and
#      `grep -q 'name: PRIMARY_LIVENESS_ENABLED'` passes on an EMPTY value —
#      that is #5639, where a guard read the key and missed a broken value for
#      two months. Every positive case below pins the rendered VALUE.
#   2. NEVER accept a chart-side actor. #5178: a region-local promoter
#      false-promoted a healthy replica (hw266, TL2→TL25); #5220: one cemented
#      a convergence-time transient; #6149: promoters without failbacks left
#      two writable primaries. ADR-0027 R5 moved every group to the Continuum
#      as desired state and CTL-810 deleted the dr-promoter / dr-failback
#      Deployments, so every case asserts NO such actor renders, under the
#      exact input that rendered one before.
#   3. Every "renders no actor" case also requires the render to carry its
#      CNPG Cluster, so an empty or failed render can never read as a pass.
#
# WHAT IT CHECKS
# --------------
#   Phase 1 (registry)  — enumerate every chart template in the repo that emits
#                         a CNPG `bootstrap.pg_basebackup` stanza (the
#                         structural signature of a standby half: a Cluster CR
#                         that seeds itself from another Cluster). Each must be
#                         registered below with its promotion mechanism. A NEW
#                         unregistered one FAILS, so adding a DR pair forces the
#                         author to state what promotes it. A registered file
#                         that no longer emits one also FAILS, so the registry
#                         cannot rot. A registered chart with no Phase-2 case
#                         FAILS, so registering cannot become a rubber stamp.
#   Phase 2 (behavior)  — render each registered chart and prove the declared
#                         mechanism is the one it actually ships, both
#                         directions. See each case for its specific claim.
#
# Usage: bash scripts/check-dr-pairs-declare-promotion.sh
# Refs #5623 #5178 #5220 #5133 #5157 #5125 #5639 #6149, ADR-0027

set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

A="hz-fsn-rtz-prod"
B="hz-hel-rtz-prod"

fails=0
pass() { printf '  PASS  %s\n' "$1"; }
fail() {
  printf '  FAIL  %s\n' "$1"
  fails=$((fails + 1))
}

# Chart deps must be vendored before `helm template` (bp-wordpress-tenant pulls
# `common`). Same pattern the per-chart tests use.
ensure_deps() {
  local dir="$1"
  if [ -f "$dir/Chart.yaml" ] && grep -q '^dependencies:' "$dir/Chart.yaml" 2>/dev/null; then
    if [ ! -d "$dir/charts" ] || [ -z "$(ls -A "$dir/charts" 2>/dev/null)" ]; then
      # SHOW the error: a silent failure here turns every render below into
      # "missing in charts/ directory", which hides whether the cause is the
      # chart or the dependency's download host. scripts/helm-dep.sh retries a
      # failed download itself; no second loop around it.
      local log; log="$(mktemp)"
      if ! (cd "$dir" && "$REPO_ROOT/scripts/helm-dep.sh" build >"$log" 2>&1); then
        fail "helm dependency build failed for $dir (every render of it below is invalid):
        $(tail -3 "$log")"
      fi
      rm -f "$log"
    fi
  fi
}

# dr_actors <file> — first line `__CLUSTERS__ <n>` (CNPG Cluster CRs rendered),
# then the name of every rendered object, of ANY kind, that is a chart-side DR
# actor: its name or its catalyst.openova.io/role label says dr-promoter or
# dr-failback. Not only Deployments: the deleted actors also rendered their
# ServiceAccount, Role, RoleBinding, egress policy and write-guard ConfigMap,
# and an actor re-added as a StatefulSet, Job or CronJob must be seen too.
# Parsed as YAML, not grepped, so a comment can never satisfy the assertion.
dr_actors() {
  python3 - "$1" <<'PYEOF'
import sys, yaml
try:
    docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
except Exception as e:
    print(f"__PARSE_ERROR__ {e}")
    sys.exit(0)
print("__CLUSTERS__", sum(1 for d in docs if d.get('kind') == 'Cluster' and str(d.get('apiVersion', '')).startswith('postgresql.cnpg.io/')))
for d in docs:
    md = d.get('metadata') or {}
    tag = md.get('name', '') + ' ' + str((md.get('labels') or {}).get('catalyst.openova.io/role', ''))
    if 'dr-promoter' in tag or 'dr-failback' in tag:
        print(md.get('name', ''))
PYEOF
}

# ─────────────────────────────────────────────────────────────────────────────
# REGISTRY — every chart template that renders a CNPG standby half, and the
# mechanism that promotes that standby when its source region dies.
#
# Format: <template path>|<chart dir>|<mechanism>
#
# Mechanisms (the registry accepts ONLY `continuum`; Phase 1 fails any other):
#   dr-promoter — RETIRED (ADR-0027 R5, deleted by CTL-810): a region-local
#                 Deployment that promoted on its own. No chart may declare it;
#                 an auto-promoter races the Continuum's desired state.
#   manual     — not a registry value: ADR-0027 R5 gives every group to the
#                 Continuum. It survives only as a per-release value of
#                 bp-wordpress-tenant's database.topology.promotion.mechanism
#                 (the sovereign-admin commits the move, RUNBOOKS §6.1), which
#                 the chart stamps on the live object; the registry row of that
#                 chart still declares continuum.
#   continuum   — ADR-0015 D8. The Continuum delivered from Git in EVERY
#                 region's file of the Application (bp-continuum, slot 62,
#                 `region-role: every-region`, never suspended in a follower)
#                 commits the move as ordered per-region Git commits of
#                 `openova.topology.primary` (+ the CNPG promotionToken), and
#                 detects region loss from the survivor. The CHART therefore
#                 must render no actor of its own — its render must be a pure
#                 function of the committed fields, or it would fight
#                 Continuum's commits.
#
# History: before D8, `continuum` was refused here because continuum-controller
# was a single region-A Deployment (hw292 2026-08-06: region-B carried neither
# the controller nor the CRD) that died with the region it was meant to fail
# away from (#5137). The `continuum` case below therefore also asserts the
# slot-62 HelmRelease is the every-region shape, so that regression re-opens
# this gate rather than silently making the declaration a lie again.
# ─────────────────────────────────────────────────────────────────────────────
REGISTRY="
platform/cnpg-pair/chart/templates/replica-cluster.yaml|platform/cnpg-pair/chart|continuum
platform/cnpg-pair/chart/templates/primary-cluster.yaml|platform/cnpg-pair/chart|continuum
platform/postgres/chart/templates/replica-cluster.yaml|platform/postgres/chart|continuum
platform/postgres/chart/templates/cluster.yaml|platform/postgres/chart|continuum
platform/wordpress-tenant/chart/templates/cnpg-cluster.yaml|platform/wordpress-tenant/chart|continuum
"
# platform/postgres/chart/templates/cluster.yaml joined the registry with #6149:
# in the DEMOTED (rejoin) shape the primary half renders as a pg_basebackup
# replica of region-B, so it is a standby-half renderer by the same structural
# signature the detector uses — exactly as bp-cnpg-pair's primary-cluster.yaml
# has been since #5245.

echo "══ Phase 1 — registry completeness ══"

# Structural signature of a standby half: the CNPG `pg_basebackup` bootstrap
# stanza. A Cluster CR that seeds itself from ANOTHER Cluster is one half of a
# pair, and the other half is somewhere it can be lost.
mapfile -t FOUND < <(
  grep -rlE '^[[:space:]]*pg_basebackup:' --include='*.yaml' --include='*.tpl' \
    platform products 2>/dev/null | sort
)

registered_paths="$(echo "$REGISTRY" | awk -F'|' 'NF{print $1}' | sort)"

if [ "${#FOUND[@]}" -eq 0 ]; then
  fail "detector matched ZERO templates — the pg_basebackup signature changed and
        this gate is now vacuous. Fix the detector before trusting a green run."
fi

for f in "${FOUND[@]}"; do
  if grep -qxF "$f" <<<"$registered_paths"; then
    continue
  fi
  fail "UNREGISTERED DR pair: $f
        This template renders a CNPG standby half (bootstrap.pg_basebackup).
        Something must promote that standby when its source region dies, or the
        database is read-only for the whole outage (#5623, hw292 G12). Add it to
        REGISTRY in this script with its mechanism and add a Phase-2 case that
        PROVES the mechanism renders."
done

for line in $REGISTRY; do
  [ -z "$line" ] && continue
  path="${line%%|*}"
  mech="${line##*|}"
  if [ "$mech" != "continuum" ]; then
    fail "REGISTERED mechanism of $path is '$mech', want 'continuum'.
        ADR-0027 R5: the Continuum moves every group as desired state; the
        dr-promoter is deleted (CTL-810) and nothing else may promote a standby."
  fi
  if [ ! -f "$path" ]; then
    fail "REGISTERED path does not exist: $path (registry rot — remove or fix it)"
  elif ! grep -qE '^[[:space:]]*pg_basebackup:' "$path"; then
    fail "REGISTERED path no longer renders a standby half: $path
        It is registered as a DR pair but emits no bootstrap.pg_basebackup. If
        the pair was removed, drop the registry line; if the shape changed, the
        Phase-1 detector needs updating — do not leave a stale rubber stamp."
  fi
done

# Every registered CHART must have a Phase-2 case. Registering without proving
# is the rubber stamp this gate exists to prevent.
registered_charts="$(echo "$REGISTRY" | awk -F'|' 'NF{print $2}' | sort -u)"
CASED_CHARTS="platform/cnpg-pair/chart platform/postgres/chart platform/wordpress-tenant/chart"
for c in $registered_charts; do
  case " $CASED_CHARTS " in
    *" $c "*) ;;
    *) fail "REGISTERED chart has no Phase-2 behavior case: $c
        A registry entry with nothing rendering it is a claim, not a proof. Add
        a case below and list the chart in CASED_CHARTS." ;;
  esac
done

[ "$fails" -eq 0 ] && pass "registry covers every standby-half renderer (${#FOUND[@]} template(s)), and every registered chart has a behavior case"

# ─────────────────────────────────────────────────────────────────────────────
echo
echo "══ Phase 2 — behavior ══"

# assert_no_actor <label> <render file> <why> — the render carries its CNPG
# Cluster (an empty or failed render must not pass) and NO chart-side DR actor.
assert_no_actor() {
  local label="$1" f="$2" why="$3"
  local out clusters actors
  out="$(dr_actors "$f")"
  case "$out" in
    __PARSE_ERROR__*) fail "$label: render did not parse as YAML — $out"; return ;;
  esac
  clusters="$(echo "$out" | sed -n 's/^__CLUSTERS__ //p')"
  actors="$(echo "$out" | grep -v '^__CLUSTERS__')"
  if [ "${clusters:-0}" -eq 0 ]; then
    fail "$label: the render carries NO CNPG Cluster — the absence of an actor proves nothing"
  elif [ -z "$actors" ]; then
    pass "$label: CNPG Cluster rendered, no chart-side DR actor ($why)"
  else
    fail "$label: chart-side DR actor rendered where it MUST NOT be ($why) — got: $(echo "$actors" | tr '\n' ' ')"
  fi
}

# ── bp-cnpg-pair + bp-postgres — mechanism: continuum (ADR-0027 R5) ──────────
# The dr-promoter (region-B) and dr-failback (region-A) Deployments these two
# charts once shipped are deleted (CTL-810). Both halves are rendered under the
# FULL DR shape the deleted actors needed (synchronous replication, ClusterMesh
# peer names wired) — the exact input that rendered both actors before CTL-810.
ensure_deps platform/cnpg-pair/chart
for side in primary replica; do
  if helm template dr platform/cnpg-pair/chart \
    --set cnpgPair.enabled=true \
    --set cnpgPair.side="$side" \
    --set cnpgPair.primary.region="$A" \
    --set cnpgPair.replica.region="$B" \
    --set cnpgPair.image.tag=16.3-23 \
    --set 'cnpgPair.networkPolicy.crossRegionPeerClusters={peer-mesh}' \
    --api-versions postgresql.cnpg.io/v1 > "$TMP/cnpg-pair-$side.yaml" 2>"$TMP/cnpg-pair-$side.err"; then
    assert_no_actor "bp-cnpg-pair side=$side" "$TMP/cnpg-pair-$side.yaml" \
      "ADR-0027 R5: the Continuum moves the group as desired state"
  else
    fail "bp-cnpg-pair side=$side render errored: $(tail -2 "$TMP/cnpg-pair-$side.err")"
  fi
done
# The production shape: slots 16a-16d merge the region file's openova.topology
# contract (ADR-0015 D8) through valuesFrom; each region renders its own half.
for self in "$A" "$B"; do
  peer="$A"; [ "$self" = "$A" ] && peer="$B"
  if helm template dr platform/cnpg-pair/chart \
    --set cnpgPair.enabled=true \
    --set cnpgPair.primary.region="$A" \
    --set cnpgPair.replica.region="$B" \
    --set cnpgPair.image.tag=16.3-23 \
    --set 'cnpgPair.networkPolicy.crossRegionPeerClusters={peer-mesh}' \
    --set openova.topology.mode=active-hot-standby \
    --set openova.topology.self="$self" \
    --set openova.topology.primary="$A" \
    --set "openova.topology.peers={$peer}" \
    --api-versions postgresql.cnpg.io/v1 > "$TMP/cnpg-pair-c-$self.yaml" 2>"$TMP/cnpg-pair-c-$self.err"; then
    assert_no_actor "bp-cnpg-pair openova.topology self=$self" "$TMP/cnpg-pair-c-$self.yaml" \
      "ADR-0027 R5: the Continuum moves the group as desired state"
  else
    fail "bp-cnpg-pair openova.topology self=$self render errored: $(tail -2 "$TMP/cnpg-pair-c-$self.err")"
  fi
done

# The three shared-pg pairs; shared-pg carries keycloak.
ensure_deps platform/postgres/chart
cat > "$TMP/pg.values.yaml" <<YAML
enabled: true
instance: { name: shared-pg, namespace: shared-data }
topology:
  mode: active-hot-standby
  side: replica
  instances: 3
  primary: { region: $A }
  replica: { region: $B }
  networkPolicy:
    crossRegionPeerClusters: [peer-mesh]
databases:
  - name: keycloak
    owner: keycloak
    reflect: { secretName: keycloak-database-secret, namespaces: [keycloak] }
YAML
for side in primary replica; do
  if helm template shared-pg platform/postgres/chart -f "$TMP/pg.values.yaml" \
    --set topology.side="$side" \
    --namespace shared-data --api-versions postgresql.cnpg.io/v1 \
    > "$TMP/pg-$side.yaml" 2>"$TMP/pg-$side.err"; then
    assert_no_actor "bp-postgres side=$side (shared-pg)" "$TMP/pg-$side.yaml" \
      "ADR-0027 R5: the Continuum moves the group as desired state"
  else
    fail "bp-postgres side=$side render errored: $(tail -2 "$TMP/pg-$side.err")"
  fi
done
for self in "$A" "$B"; do
  peer="$A"; [ "$self" = "$A" ] && peer="$B"
  if helm template shared-pg platform/postgres/chart -f "$TMP/pg.values.yaml" \
    --set openova.topology.mode=active-hot-standby \
    --set openova.topology.self="$self" \
    --set openova.topology.primary="$A" \
    --set "openova.topology.peers={$peer}" \
    --namespace shared-data --api-versions postgresql.cnpg.io/v1 \
    > "$TMP/pg-c-$self.yaml" 2>"$TMP/pg-c-$self.err"; then
    assert_no_actor "bp-postgres openova.topology self=$self (shared-pg)" "$TMP/pg-c-$self.yaml" \
      "ADR-0027 R5: the Continuum moves the group as desired state"
  else
    fail "bp-postgres openova.topology self=$self render errored: $(tail -2 "$TMP/pg-c-$self.err")"
  fi
done

# ── bp-wordpress-tenant — mechanism: continuum (ADR-0015 D8) ─────────────────
# This chart renders a cross-region standby (the non-primary region's release)
# and ships no promoter: promotion is a Git commit of openova.topology.primary
# (+ database.topology.promotionToken) made by the every-region Continuum
# (`continuum`) or by the sovereign-admin (`manual`). SILENCE is not allowed.
# The gate requires the declaration to be (a) mandatory, (b) visible on the
# standby object, (c) FREE OF ANY CHART-SIDE ACTOR — declaring continuum must
# change nothing but the stamp, so nothing in the render fights Continuum's
# commits — and (d) the render must FOLLOW the committed fields, phase by
# phase, which is the only lever Continuum has.
ensure_deps platform/wordpress-tenant/chart
WP_COMMON=(
  --namespace acme
  --set smeDomain=t99.omani.works
  --set keycloak.realmURL=https://kc.example/realms/x
  --set keycloak.clientSecretName=wp-oidc
  --set adminUser.email=admin@example.org
  --set openova.topology.mode=active-passive
)
# ADR-0015 D2 (0.5.0): the standby is the PEER region's own release —
# rendered with self=B, primary=A from the shared openova.topology contract.
WP_BASE=(
  "${WP_COMMON[@]}"
  --set openova.topology.self="$B"
  --set openova.topology.primary="$A"
  --set "openova.topology.peers={$A}"
)

# wp_cluster <file> <field> — one field of the rendered CNPG Cluster, parsed as
# YAML (never grepped): role|self|primary|token|mechanism|instance|ns|wp_replicas
wp_field() {
  python3 - "$1" "$2" <<'PYEOF'
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
f = sys.argv[2]
for d in docs:
    md = d.get('metadata') or {}
    if d.get('kind') == 'Cluster':
        ann = md.get('annotations') or {}
        rep = (d.get('spec') or {}).get('replica') or {}
        v = {
            'role': ann.get('catalyst.openova.io/cnpg-pair-role', ''),
            'self': rep.get('self', ''),
            'name': md.get('name', ''),
            'primary': rep.get('primary', ''),
            'token': rep.get('promotionToken', ''),
            'mechanism': ann.get('catalyst.openova.io/dr-promotion-mechanism', ''),
            'instance': (md.get('labels') or {}).get('app.kubernetes.io/instance', ''),
            'ns': md.get('namespace', ''),
        }.get(f)
        if v is not None:
            print(v)
    if f == 'wp_replicas' and d.get('kind') == 'Deployment' and 'wordpress' in md.get('name', ''):
        print((d.get('spec') or {}).get('replicas', ''))
PYEOF
}

# Negative FIRST — an undeclared pair must FAIL CLOSED. Before #5623 this
# rendered happily and shipped a standby nothing would ever promote.
if helm template wp platform/wordpress-tenant/chart "${WP_BASE[@]}" \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/wp-undeclared.yaml" 2>"$TMP/wp-undeclared.err"; then
  fail "bp-wordpress-tenant: active-passive rendered with NO promotion mechanism declared.
        This is the #5623 defect on the customer-facing Blueprint: a paying
        Organization gets an \"HA\" database whose standby nothing promotes, and
        the render says nothing about it. The chart must fail closed."
elif grep -q 'database.topology.promotion.mechanism' "$TMP/wp-undeclared.err"; then
  pass "bp-wordpress-tenant: undeclared multi-region pair FAILS CLOSED naming database.topology.promotion.mechanism"
else
  fail "bp-wordpress-tenant: undeclared render failed, but not with the promotion-mechanism error —
        got: $(tail -2 "$TMP/wp-undeclared.err")"
fi

# Positive — both declarations render, each stamped on the STANDBY object so an
# operator can answer "who promotes this?" from the live cluster, not from git.
for mech in continuum manual; do
  if helm template wp platform/wordpress-tenant/chart "${WP_BASE[@]}" \
    --set database.topology.promotion.mechanism="$mech" \
    --api-versions postgresql.cnpg.io/v1 > "$TMP/wp-$mech.yaml" 2>"$TMP/wp-$mech.err"; then
    stamped="$(wp_field "$TMP/wp-$mech.yaml" mechanism)"
    if [ "$stamped" = "$mech" ] && [ "$(wp_field "$TMP/wp-$mech.yaml" role)" = "replica" ]; then
      pass "bp-wordpress-tenant: standby Cluster CR stamped catalyst.openova.io/dr-promotion-mechanism=$mech"
    else
      fail "bp-wordpress-tenant: standby not stamped with the declared mechanism — got '${stamped:-<absent>}', want '$mech'.
        The declaration must be answerable from the live object; a values-file-only
        claim is invisible to the operator during an outage."
    fi
    assert_no_actor "bp-wordpress-tenant mechanism=$mech" "$TMP/wp-$mech.yaml" \
      "the commit is made by $mech, never by a chart-side promoter"
  else
    fail "bp-wordpress-tenant mechanism=$mech render errored: $(tail -2 "$TMP/wp-$mech.err")"
  fi
done

# (c) NOTHING FIGHTS CONTINUUM — the continuum render must equal the manual
# render once the one stamp is normalised. Any extra object (a promoter, a
# Continuum or Lease of the chart's own, a Job that patches a Cluster) shows up
# as a diff here, whatever it is named.
if [ -s "$TMP/wp-continuum.yaml" ] && [ -s "$TMP/wp-manual.yaml" ]; then
  # (client-secret is randAlphaNum-per-render in sso-secret.yaml's lookup-or-
  # generate fallback — normalised too, it differs between ANY two renders.)
  sed -e 's/dr-promotion-mechanism: "continuum"/dr-promotion-mechanism: "X"/' \
    -e 's/^\(  client-secret: \).*/\1RANDOM/' "$TMP/wp-continuum.yaml" > "$TMP/wp-c.norm"
  sed -e 's/dr-promotion-mechanism: "manual"/dr-promotion-mechanism: "X"/' \
    -e 's/^\(  client-secret: \).*/\1RANDOM/' "$TMP/wp-manual.yaml" > "$TMP/wp-m.norm"
  if cmp -s "$TMP/wp-c.norm" "$TMP/wp-m.norm"; then
    pass "bp-wordpress-tenant: mechanism=continuum renders nothing but the stamp (no chart-side actor fights Continuum's commits)"
  else
    fail "bp-wordpress-tenant: mechanism=continuum renders MORE than the stamp — a chart-side actor would race Continuum's Git commits:
        $(diff "$TMP/wp-m.norm" "$TMP/wp-c.norm" | head -6)"
  fi
  # Continuum observes the Cluster by app.kubernetes.io/instance=<release> in
  # the HelmRelease's namespace and reads spec.replica.self == its own name
  # (core/controllers/continuum/internal/observe). Pin those VALUES.
  if [ "$(wp_field "$TMP/wp-continuum.yaml" instance)" = "wp" ] && [ "$(wp_field "$TMP/wp-continuum.yaml" ns)" = "acme" ] \
    && [ "$(wp_field "$TMP/wp-continuum.yaml" self)" = "$(wp_field "$TMP/wp-continuum.yaml" name)" ]; then
    pass "bp-wordpress-tenant: the standby Cluster is where Continuum observes it (instance=wp, ns=acme, replica.self=its name)"
  else
    fail "bp-wordpress-tenant: Continuum could not observe this Cluster (instance='$(wp_field "$TMP/wp-continuum.yaml" instance)' ns='$(wp_field "$TMP/wp-continuum.yaml" ns)' self='$(wp_field "$TMP/wp-continuum.yaml" self)' name='$(wp_field "$TMP/wp-continuum.yaml" name)')"
  fi
fi
# ...and a Cluster moved out of Continuum's sight must fail closed.
if helm template wp platform/wordpress-tenant/chart "${WP_BASE[@]}" \
  --set database.topology.promotion.mechanism=continuum --set database.cluster.namespace=elsewhere \
  --api-versions postgresql.cnpg.io/v1 > /dev/null 2>"$TMP/wp-ns.err"; then
  fail "bp-wordpress-tenant: mechanism=continuum accepted a CNPG Cluster outside the release namespace — Continuum would wait forever on a Cluster it cannot see"
elif grep -q 'needs the CNPG Cluster in the release namespace' "$TMP/wp-ns.err"; then
  pass "bp-wordpress-tenant: mechanism=continuum with the Cluster outside the release namespace fails closed"
else
  # Any OTHER render error (a missing dependency, a typo) must not count.
  fail "bp-wordpress-tenant: out-of-namespace render failed, but not with the Continuum-visibility error — got: $(tail -2 "$TMP/wp-ns.err")"
fi

# (d) THE RENDER FOLLOWS CONTINUUM'S COMMITS, phase by phase (the token value
# is arbitrary; CNPG compares it to the one the old primary published).
wp_phase() { # <out> <self> <primary> [token]
  helm template wp platform/wordpress-tenant/chart "${WP_COMMON[@]}" \
    --set openova.topology.self="$2" --set openova.topology.primary="$3" \
    --set "openova.topology.peers={$([ "$2" = "$A" ] && echo "$B" || echo "$A")}" \
    --set database.topology.promotion.mechanism=continuum \
    ${4:+--set database.topology.promotionToken="$4"} \
    --api-versions postgresql.cnpg.io/v1 > "$1" 2>"$1.err"
}
TOK="tok-from-A-demotion"
# traffic-off: A's file gets primary=B → A demotes (not primary), WordPress 0,
# and A never renders a promotion token even if one is present in its values.
if wp_phase "$TMP/wp-p1.yaml" "$A" "$B" "$TOK"; then
  if [ "$(wp_field "$TMP/wp-p1.yaml" role)" = "replica" ] && [ "$(wp_field "$TMP/wp-p1.yaml" wp_replicas)" = "0" ] \
    && [ -z "$(wp_field "$TMP/wp-p1.yaml" token)" ]; then
    pass "bp-wordpress-tenant: traffic-off commit (A: primary=B) demotes A, scales WordPress to 0, renders no token on A"
  else
    fail "bp-wordpress-tenant: traffic-off commit not followed on A (role='$(wp_field "$TMP/wp-p1.yaml" role)' replicas='$(wp_field "$TMP/wp-p1.yaml" wp_replicas)' token='$(wp_field "$TMP/wp-p1.yaml" token)')"
  fi
else
  fail "bp-wordpress-tenant: traffic-off render errored: $(tail -2 "$TMP/wp-p1.yaml.err")"
fi
# data-primary: B's file gets primary=B + promotionToken → B is the primary
# member carrying exactly that token, WordPress scaled up.
if wp_phase "$TMP/wp-p2.yaml" "$B" "$B" "$TOK"; then
  if [ "$(wp_field "$TMP/wp-p2.yaml" role)" = "primary" ] && [ "$(wp_field "$TMP/wp-p2.yaml" token)" = "$TOK" ] \
    && [ "$(wp_field "$TMP/wp-p2.yaml" self)" = "$(wp_field "$TMP/wp-p2.yaml" primary)" ] \
    && [ "$(wp_field "$TMP/wp-p2.yaml" wp_replicas)" != "0" ]; then
    pass "bp-wordpress-tenant: data-primary commit (B: primary=B + token) promotes B with exactly that token, WordPress up"
  else
    fail "bp-wordpress-tenant: data-primary commit not followed on B (role='$(wp_field "$TMP/wp-p2.yaml" role)' token='$(wp_field "$TMP/wp-p2.yaml" token)' replicas='$(wp_field "$TMP/wp-p2.yaml" wp_replicas)')"
  fi
else
  fail "bp-wordpress-tenant: data-primary render errored: $(tail -2 "$TMP/wp-p2.yaml.err")"
fi

# The actor must EXIST in every region, or declaring it is the pre-D8 lie
# (#5137): slot 62 is the every-region shape and never suspended.
SLOT62=clusters/_template/bootstrap-kit/62-bp-continuum.yaml
slot62="$(python3 - "$SLOT62" <<'PYEOF'
import sys, yaml
for d in yaml.safe_load_all(open(sys.argv[1])):
    if d and d.get('kind') == 'HelmRelease':
        lab = (d.get('metadata') or {}).get('labels') or {}
        spec = d.get('spec') or {}
        print(lab.get('catalyst.openova.io/region-role', ''), str(spec.get('suspend', False)).lower(), len(spec.get('dependsOn') or []))
PYEOF
)"
if [ "$slot62" = "every-region false 0" ]; then
  pass "slot 62 bp-continuum is the every-region shape (region-role=every-region, not suspended, no dependsOn) — continuum is a real actor in every region"
else
  fail "slot 62 bp-continuum is NOT the every-region shape (got '$slot62', want 'every-region false 0').
        bp-wordpress-tenant declares mechanism=continuum; a Continuum that is absent
        or suspended in a region dies with the region it should fail away from (#5137)."
fi

# A mechanism this chart cannot deliver must fail closed rather than assert a
# failover that will not happen.
for bogus in dr-promoter not-a-mechanism; do
  if helm template wp platform/wordpress-tenant/chart "${WP_BASE[@]}" \
    --set database.topology.promotion.mechanism="$bogus" \
    --api-versions postgresql.cnpg.io/v1 > /dev/null 2>"$TMP/wp-$bogus.err"; then
    fail "bp-wordpress-tenant: accepted mechanism=$bogus, which it does not ship.
        Declaring an undelivered mechanism is worse than declaring none — it
        reads as a failover guarantee in every audit that follows."
  elif grep -q "promotion.mechanism=.*$bogus" "$TMP/wp-$bogus.err"; then
    pass "bp-wordpress-tenant: mechanism=$bogus fails closed (chart ships no such actor)"
  else
    # Any OTHER render error (a missing dependency, a typo) must not count.
    fail "bp-wordpress-tenant: mechanism=$bogus render failed, but not with the mechanism error — got: $(tail -2 "$TMP/wp-$bogus.err")"
  fi
done

# ── singleton non-regression — the gate must not penalise non-DR installs ────
if helm template wp platform/wordpress-tenant/chart \
  --set smeDomain=t99.omani.works \
  --set keycloak.realmURL=https://kc.example/realms/x \
  --set keycloak.clientSecretName=wp-oidc \
  --set adminUser.email=admin@example.org \
  --api-versions postgresql.cnpg.io/v1 > "$TMP/wp-singleton.yaml" 2>/dev/null; then
  if grep -q 'dr-promotion-mechanism' "$TMP/wp-singleton.yaml"; then
    fail "bp-wordpress-tenant singleton leaked the DR promotion annotation (single-region installs must be byte-identical)"
  else
    pass "bp-wordpress-tenant singleton renders unchanged (no DR pair, no declaration required)"
  fi
else
  fail "bp-wordpress-tenant singleton render errored — the #5623 declaration must not affect non-DR installs"
fi

echo
if [ "$fails" -ne 0 ]; then
  echo "══ $fails failure(s) — a DR pair in this catalog has no declared promotion mechanism, or renders an actor of its own ══"
  exit 1
fi
echo "══ OK — every DR pair declares a promotion mechanism, and no chart renders an actor that races it ══"

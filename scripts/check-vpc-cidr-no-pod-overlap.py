#!/usr/bin/env python3
"""check-vpc-cidr-no-pod-overlap.py — the hashed Huawei node-VPC CIDR must never
land on the k3s pod / service overlay, for EVERY hash value and region count.

Refs #6786 / #6778 (hw306, deployment e68e79721ecbde62, 2026-09-02):
infra/providers/huawei/main.tf derives each region's node-VPC second octet
from sha256(deployment_id) — `base = 32 + (byte % (216 - (T-1)*10))`, the
region at position p at `base + p*10` — while the k3s pod CIDRs are FIXED at
10.(42+p)/16 and the service CIDRs at 10.(96+p)/16. e68e79721ecbde62 hashed
to base 42, so region-a's node VPC was 10.42.0.0/16 == region-a's pod CIDR;
the peering route for the VPC CIDR then duplicated the pod-CIDR route on the
same route table and `tofu apply` died with VPC.2812. 8 of 206 two-region
buckets (3.9 %) had this shape and nothing measured it — `tofu validate`,
`tofu test` and the render harness all passed, because the defect only exists
for specific hash values.

The fix keeps the raw bucket and shifts the base UP by T when any position
octet lands in a band (proof in the main.tf comment). N is the number of
regions of the Huawei group (length(var.regions)); T is the number of regions
of the whole Sovereign (local.region_total), equal to N on one cloud and
larger in a pair of groups on two clouds, where every region of the Sovereign
takes the pod range 10.(42+position) and the service range 10.(96+position).
A region of the group sits at its position in the Sovereign
(regions_by_position), so the base is chosen for EVERY position 0..T-1: the
hash modulus, the band test and the free shifts all count T, never N. The
base therefore depends on the hash byte and T only, and a group of any size
at any positions places a subset of the T position octets this guard
enumerates. On one cloud T == N and the ranges are exactly the old ones.
NET-100 keeps the +T rule for a Sovereign of one or two regions. From three
regions on (at most six) the pod supernet is 10.40.0.0/13, so the pod band is
the whole supernet, octets 40 to 47. The base keeps the +T placement when it
puts no position octet in [40, 47] or in the service band; otherwise it moves
up by the smallest such shift in range(16) (cidr_base_free_shifts). This
guard is the enumeration behind both rules:

  (a) it PARSES the literals (32, 216, 10, 42, 96, the +T shift, and the
      40, 47 and 16 of cidr_base_free_shifts) out of main.tf instead of
      hard-coding them, and requires the modulus and both position loops to
      count local.region_total, so a change to either formula that is not
      mirrored here fails as PARSE DRIFT (exit 2) rather than passing on a
      stale model;
  (b) it evaluates the corrected logic for all 256 first-byte values,
      T in 1..6 (variables.tf allows at most six regions) and every position
      0..T-1, and checks that the supernet band [40, 47] holds the pod octets
      of six regions;
  (c) it asserts zero band collisions, no overflow past the OVERFLOW-FIX
      ceiling (last position <= 247), no underflow below 32, and that a
      non-colliding hash is left EXACTLY where it was (existing Sovereigns
      keep their CIDRs), and from three regions on that a +T placement free
      of both bands is kept;
  (d) it pins e68e79721ecbde62 as a named regression (raw 42 -> 44/54) plus
      hw305 b2b00ce4c833badf (66, untouched) and the tftest id
      deadbeefcafef00d (127, untouched) as controls, the three-region
      tftest id 0123456789ef59d0 (raw 45 -> 48/58/68), and the one-region
      Huawei group of a pair (tests/pair_group.tftest.hcl and
      tests/vpc_range_pair.tftest.hcl) at position 0 and at position 1;
  (e) it checks one region of this pack at every position of a Sovereign of
      2..6 regions, for all 256 bytes, against the parent's merge check
      (group_outputs.go checkMergedRegistry): no node range on the pod or
      service range of any region, none inside the pod supernet it parses
      from pod_supernet.

The other cloud's node range can never meet this one: the AWS pack refuses a
node range in 10.0.0.0/8.

--self-test proves the detector is not vacuous: the PRE-fix formula (shift
disabled) must report the known colliding set, a base chosen for the group's
own positions only must be refused in a pair on exactly the documented bytes,
and a mutated main.tf whose shift was removed, whose band literal or pod
supernet drifted, or whose modulus or position loops went back to counting
the group's own regions must be REJECTED.

Run:  scripts/check-vpc-cidr-no-pod-overlap.py [--self-test]
Exit: 0 clean · 1 collision / overflow / regression · 2 parse drift or setup
"""

import contextlib
import hashlib
import io
import os
import pathlib
import re
import sys
from dataclasses import dataclass

ROOT = pathlib.Path(os.environ.get("ROOT", "."))
MAIN_TF = ROOT / "infra" / "providers" / "huawei" / "main.tf"

# variables.tf allows at most six regions. A Sovereign of one or two regions
# uses the +T shift (its proof in the main.tf comment holds for 1 <= T <= 5);
# three to six use the smallest free shift of cidr_base_free_shifts.
N_MAX = 6
# Below this Sovereign region count T the +T rule applies; from it on the free
# shift.
N_FREE = 3

# Named regression + controls: (deployment_id, T, positions of the group,
# expected raw, expected octets of those positions). Values come from the
# incident and from the tftest runs, not from this model.
NAMED_CASES = [
    ("e68e79721ecbde62", 2, (0, 1), 42, [44, 54]),  # hw306 — the VPC.2812 failure
    ("b2b00ce4c833badf", 2, (0, 1), 66, [66, 76]),  # hw305 — worked, must not move
    ("deadbeefcafef00d", 2, (0, 1), 127, [127, 137]),  # tests/multi_region.tftest.hcl
    ("0123456789ef59d0", 3, (0, 1, 2), 45, [48, 58, 68]),  # tftest network_registry_three_regions
    # A pair: one region in this pack, the other in another cloud's pack.
    ("a1b2c3d400000009", 2, (0,), 43, [45]),  # tests/pair_group.tftest.hcl — pod band of position 1
    ("a1b2c3d40000015a", 2, (0,), 97, [99]),  # tests/pair_group.tftest.hcl — service band of position 1
    ("a1b2c3d40000009e", 2, (0,), 53, [53]),  # tests/pair_group.tftest.hcl — byte 227, modulus over both positions
    ("pair-0252", 2, (0,), 43, [45]),  # audit of 22 December: was 10.43, the other region's pods
    ("pair-0004", 2, (1,), 41, [51]),  # at position 1 a base for position 0 only gave 10.257.0.0/16
    ("a1b2c3d400000009", 1, (0,), 43, [43]),  # one_region_sovereign_keeps_its_network
    ("a1b2c3d40000015a", 1, (0,), 97, [97]),  # one_region_sovereign_keeps_its_network_byte_65
]
# The colliding raw bases for T=2 as stated in the incident (#6786).
EXPECTED_COLLIDING_N2 = [32, 33, 42, 43, 86, 87, 96, 97]
# The first hash bytes for which a base chosen for the one region of this
# pack only (modulus 216, band test at position 0) hands a pair a node range
# the merge refuses, by (width of the bands in regions, position):
#   - bands one region wide (the group's own count): position 0 lands on the
#     other region's pods 10.43 (10, 11, 226, 227) or services 10.97 (64, 65),
#     as the audit of 22 December counted;
#   - bands two regions wide (the Sovereign's count) but the base still for
#     position 0 only: position 0 is clean, position 1 lands on 10.42/10.43
#     (0, 1, 216, 217), on 10.96/10.97 (54, 55) or past the ceiling
#     (206..215).
# tests/vpc_range_pair.tftest.hcl plans bytes 10, 11, 64, 65, 226, 227 at
# position 0 and 1, 54, 215 at position 1.
EXPECTED_OWN_COUNT_REFUSED = {
    (1, 0): [10, 11, 64, 65, 226, 227],
    (2, 0): [],
    (2, 1): [0, 1, 54, 55] + list(range(206, 218)),
}

# ── (a) parse the formula out of main.tf ────────────────────────────────
RAW_RE = re.compile(
    r"^\s*cidr_base_raw\s*=\s*(?P<lo>\d+)\s*\+\s*\(parseint\(substr\(sha256\(var\.deployment_id\),"
    r"\s*(?P<sub_off>\d+),\s*(?P<sub_len>\d+)\),\s*16\)\s*%\s*\((?P<span>\d+)\s*-\s*"
    r"\(local\.region_total\s*-\s*1\)\s*\*\s*(?P<step>\d+)\)\)\s*$",
    re.M,
)
VPC_RE = re.compile(r'format\("10\.%d\.0\.0/16",\s*local\.cidr_base\s*\+\s*idx\s*\*\s*(\d+)\)')
SUBNET_RE = re.compile(r'format\("10\.%d\.1\.0/24",\s*local\.cidr_base\s*\+\s*idx\s*\*\s*(\d+)\)')
POD_RE = re.compile(r'region_cluster_cidr\s*=\s*\{[^}]*?format\("10\.%d\.0\.0/16",\s*(\d+)\s*\+\s*idx\)', re.S)
SVC_RE = re.compile(r'region_service_cidr\s*=\s*\{[^}]*?format\("10\.%d\.0\.0/16",\s*(\d+)\s*\+\s*idx\)', re.S)
HIT_RE = re.compile(r"cidr_base_hits_overlay\s*=\s*anytrue\(\[(?P<body>.*?)\]\)", re.S)
BAND_RE = re.compile(
    r"local\.cidr_base_raw\s*\+\s*idx\s*\*\s*(?P<step1>\d+)\s*>=\s*(?P<lo>\d+)\s*&&\s*"
    r"local\.cidr_base_raw\s*\+\s*idx\s*\*\s*(?P<step2>\d+)\s*<=\s*(?P<lo2>\d+)\s*\+\s*local\.region_total\s*-\s*1"
)
# The hit test and the free shifts place every position octet of the
# Sovereign (idx in 0..T-1): a region of the group sits at its position.
HIT_IDX_RE = re.compile(r"^\s*for\s+idx\s+in\s+range\(local\.region_total\)\s*:\s*$", re.M)
REGION_TOTAL_RE = re.compile(
    r"^\s*region_total\s*=\s*max\(var\.region_count_total,\s*length\(var\.regions\),", re.M
)
OLD_SHIFT_RE = re.compile(
    r"^\s*cidr_base_old_shift\s*=\s*local\.cidr_base_hits_overlay\s*\?\s*local\.region_total\s*:\s*0\s*$",
    re.M,
)
SHIFT_RE = re.compile(
    r"^\s*cidr_base\s*=\s*local\.cidr_base_raw\s*\+\s*\(local\.region_total\s*<=\s*(?P<n_old>\d+)\s*\|\|\s*"
    r"contains\(local\.cidr_base_free_shifts,\s*local\.cidr_base_old_shift\)\s*\?\s*local\.cidr_base_old_shift\s*:\s*"
    r"local\.cidr_base_free_shifts\[0\]\)\s*$",
    re.M,
)
FREE_RE = re.compile(
    r"cidr_base_free_shifts\s*=\s*\[\s*for\s+s\s+in\s+range\((?P<range>\d+)\)\s*:\s*s\s+if\s+!anytrue\(\[(?P<body>.*?)\]\)\s*\]",
    re.S,
)
FREE_SUP_RE = re.compile(
    r"\(local\.cidr_base_raw\s*\+\s*s\s*\+\s*idx\s*\*\s*(?P<step1>\d+)\s*>=\s*(?P<lo>\d+)\s*&&\s*"
    r"local\.cidr_base_raw\s*\+\s*s\s*\+\s*idx\s*\*\s*(?P<step2>\d+)\s*<=\s*(?P<hi>\d+)\)"
)
FREE_SVC_RE = re.compile(
    r"\(local\.cidr_base_raw\s*\+\s*s\s*\+\s*idx\s*\*\s*(?P<step1>\d+)\s*>=\s*(?P<lo>\d+)\s*&&\s*"
    r"local\.cidr_base_raw\s*\+\s*s\s*\+\s*idx\s*\*\s*(?P<step2>\d+)\s*<=\s*(?P<lo2>\d+)\s*\+\s*local\.region_total\s*-\s*1\)"
)
# The pod supernet the registry publishes and the parent's merge check
# (group_outputs.go checkMergedRegistry) refuses any node range in.
SUPERNET_RE = re.compile(
    r'^\s*pod_supernet\s*=\s*local\.region_total\s*<=\s*(?P<n_small>\d+)\s*\?\s*'
    r'"10\.(?P<small>\d+)\.0\.0/(?P<small_bits>\d+)"\s*:\s*"10\.(?P<big>\d+)\.0\.0/(?P<big_bits>\d+)"\s*$',
    re.M,
)


@dataclass(frozen=True)
class Formula:
    lo: int  # 32
    span: int  # 216
    step: int  # 10 (per-position offset)
    pod: int  # 42
    svc: int  # 96
    ceiling: int  # lo + span - 1 == 247
    sup_lo: int  # 40, first octet of the pod supernet 10.40.0.0/13
    sup_hi: int  # 47, last octet of the pod supernet
    shifts: int  # 16, the free shifts tried are range(shifts)
    small_lo: int  # 42, first octet of the pod supernet 10.42.0.0/15 of one or two regions
    small_hi: int  # 43, its last octet


class ParseDrift(Exception):
    pass


def parse_formula(text: str) -> Formula:
    m = RAW_RE.search(text)
    if not m:
        raise ParseDrift(
            "cidr_base_raw line not found or its shape changed (the modulus must count local.region_total)"
            " — update the model in this guard"
        )
    if (int(m["sub_off"]), int(m["sub_len"])) != (0, 2):
        raise ParseDrift("cidr_base_raw no longer hashes exactly the first byte (substr 0,2)")
    lo, span, step = int(m["lo"]), int(m["span"]), int(m["step"])

    if not VPC_RE.search(text) or not SUBNET_RE.search(text):
        raise ParseDrift("region_vpc_cidr / region_subnet_cidr no longer use local.cidr_base + idx * <step>")
    steps = {int(x) for x in VPC_RE.findall(text)} | {int(x) for x in SUBNET_RE.findall(text)}
    if steps != {step}:
        raise ParseDrift(f"per-region step differs between cidr_base_raw ({step}) and region_vpc/subnet ({sorted(steps)})")

    pod_m, svc_m = POD_RE.search(text), SVC_RE.search(text)
    if not pod_m or not svc_m:
        raise ParseDrift('region_cluster_cidr / region_service_cidr no longer read as format("10.%d.0.0/16", <base> + idx)')
    pod, svc = int(pod_m.group(1)), int(svc_m.group(1))

    hit_m = HIT_RE.search(text)
    if not hit_m:
        raise ParseDrift("cidr_base_hits_overlay anytrue([...]) block not found")
    bands = []
    for b in BAND_RE.finditer(hit_m["body"]):
        if b["lo"] != b["lo2"] or b["step1"] != b["step2"] or int(b["step1"]) != step:
            raise ParseDrift(f"band clause is not [<lo>, <lo>+T-1] with step {step}: {b.group(0)!r}")
        bands.append(int(b["lo"]))
    if sorted(bands) != sorted([pod, svc]):
        raise ParseDrift(
            f"band literals in cidr_base_hits_overlay {sorted(bands)} != pod/service bases "
            f"{[pod, svc]} in region_cluster_cidr/region_service_cidr — the two sites drifted"
        )
    if not HIT_IDX_RE.search(hit_m["body"]):
        raise ParseDrift("cidr_base_hits_overlay no longer places every position octet `for idx in range(local.region_total)`")
    if not REGION_TOTAL_RE.search(text):
        raise ParseDrift(
            "region_total is no longer `max(var.region_count_total, length(var.regions), ...)` — the model needs T >= N"
        )
    if not OLD_SHIFT_RE.search(text):
        raise ParseDrift(
            "cidr_base_old_shift is no longer `hits_overlay ? local.region_total : 0` — update the model AND the proof"
        )
    shift_m = SHIFT_RE.search(text)
    if not shift_m:
        raise ParseDrift(
            "cidr_base is no longer `cidr_base_raw + (local.region_total <= 2 || contains(free_shifts, old_shift)"
            " ? old_shift : free_shifts[0])` — update the model AND the proof"
        )
    if int(shift_m["n_old"]) != N_FREE - 1:
        raise ParseDrift(f"cidr_base switches to the free shift above {shift_m['n_old']} regions, the model above {N_FREE - 1}")
    free_m = FREE_RE.search(text)
    if not free_m:
        raise ParseDrift("cidr_base_free_shifts [for s in range(<n>) : s if !anytrue([...])] block not found")
    sup_m = FREE_SUP_RE.search(free_m["body"])
    svc2_m = FREE_SVC_RE.search(free_m["body"])
    if not sup_m or not svc2_m:
        raise ParseDrift("cidr_base_free_shifts no longer tests [<lo>, <hi>] and the service band [<svc>, <svc>+T-1]")
    if not HIT_IDX_RE.search(free_m["body"]):
        raise ParseDrift("cidr_base_free_shifts no longer places every position octet `for idx in range(local.region_total)`")
    for m in (sup_m, svc2_m):
        if int(m["step1"]) != step or int(m["step2"]) != step:
            raise ParseDrift(f"cidr_base_free_shifts uses a step other than {step}: {m.group(0)!r}")
    if int(svc2_m["lo"]) != svc or int(svc2_m["lo2"]) != svc:
        raise ParseDrift(f"cidr_base_free_shifts service band {svc2_m['lo']} != service base {svc} in region_service_cidr")
    net_m = SUPERNET_RE.search(text)
    if not net_m:
        raise ParseDrift('pod_supernet is no longer `local.region_total <= <n> ? "10.<a>.0.0/<m>" : "10.<b>.0.0/<k>"`')
    if int(net_m["n_small"]) != N_FREE - 1:
        raise ParseDrift(f"pod_supernet widens above {net_m['n_small']} regions, the model above {N_FREE - 1}")
    small_lo, small_hi = supernet_octets(int(net_m["small"]), int(net_m["small_bits"]))
    big_lo, big_hi = supernet_octets(int(net_m["big"]), int(net_m["big_bits"]))
    if (big_lo, big_hi) != (int(sup_m["lo"]), int(sup_m["hi"])):
        raise ParseDrift(
            f"cidr_base_free_shifts band [{sup_m['lo']}, {sup_m['hi']}] != octets [{big_lo}, {big_hi}] of the "
            f"pod_supernet of three or more regions — the two sites drifted"
        )
    return Formula(
        lo=lo, span=span, step=step, pod=pod, svc=svc, ceiling=lo + span - 1,
        sup_lo=int(sup_m["lo"]), sup_hi=int(sup_m["hi"]), shifts=int(free_m["range"]),
        small_lo=small_lo, small_hi=small_hi,
    )


def supernet_octets(second: int, bits: int):
    """The first and last second octet of 10.<second>.0.0/<bits>, 8 <= bits <= 16."""
    if not 8 <= bits <= 16 or second % (1 << (16 - bits)):
        raise ParseDrift(f"pod_supernet 10.{second}.0.0/{bits} is not an aligned range of whole /16s")
    return second, second + (1 << (16 - bits)) - 1


# ── (b) the model — one function, mirrors the HCL line for line ──────────
def evaluate(byte: int, t: int, f: Formula, shift: bool = True, counted: int = 0):
    """Return (raw, hit, octets) for one hash byte in a Sovereign of T regions.

    octets[p] is the node octet of the region at position p, p in 0..T-1,
    whichever group builds it; a group places the octets of its positions.
    counted is the number of positions the base is chosen for (the modulus,
    the band test and the free shifts); main.tf counts all T (0 means T). A
    smaller count models a base chosen for the group's own positions only.

    octets is None when T >= N_FREE and no shift of range(f.shifts) is free."""
    c = counted or t
    raw = f.lo + (byte % (f.span - (c - 1) * f.step))
    hit = any(in_band(raw + idx * f.step, t, f) for idx in range(c))
    # cidr_base_old_shift: +T when an octet hits [pod, pod+T-1] or [svc, svc+T-1].
    old_hit = any(band <= raw + idx * f.step <= band + t - 1 for band in (f.pod, f.svc) for idx in range(c))
    old_shift = t if (shift and old_hit) else 0
    if t < N_FREE or not shift:
        base = raw + old_shift
    else:
        free = [s for s in range(f.shifts) if not any(in_band(raw + s + idx * f.step, t, f) for idx in range(c))]
        if not free:
            return raw, hit, None
        base = raw + (old_shift if old_shift in free else free[0])
    return raw, hit, [base + idx * f.step for idx in range(t)]


def in_band(octet: int, t: int, f: Formula) -> bool:
    """TRUE when the octet lies in a band of a Sovereign of T regions."""
    if t < N_FREE:
        return f.pod <= octet <= f.pod + t - 1 or f.svc <= octet <= f.svc + t - 1
    return f.sup_lo <= octet <= f.sup_hi or f.svc <= octet <= f.svc + t - 1


def first_byte(deployment_id: str) -> int:
    return int(hashlib.sha256(deployment_id.encode()).hexdigest()[:2], 16)


def merge_refused(octet: int, total: int, f: Formula) -> str:
    """Why the parent's merge check (group_outputs.go checkMergedRegistry)
    refuses the node range 10.<octet>.1.0/24 in a Sovereign of `total` regions,
    whichever cloud builds each of them; "" when it accepts it. It refuses a
    node range on the pod or service range of ANY region and one inside the
    published pod supernet."""
    if f.pod <= octet <= f.pod + total - 1:
        return f"on the pod range 10.{octet}.0.0/16 of the region at position {octet - f.pod}"
    if f.svc <= octet <= f.svc + total - 1:
        return f"on the service range 10.{octet}.0.0/16 of the region at position {octet - f.svc}"
    lo, hi = (f.small_lo, f.small_hi) if total < N_FREE else (f.sup_lo, f.sup_hi)
    if lo <= octet <= hi:
        return f"inside the pod supernet, octets {lo} to {hi}"
    return ""


def own_count_octet(byte: int, position: int, bands_total: int, f: Formula) -> int:
    """The node octet a base chosen for the one region of this pack only
    (modulus and band test over position 0) gives the region at `position`;
    its bands are bands_total regions wide (1: the group's own count; 2: the
    Sovereign's count of a pair)."""
    return evaluate(byte, bands_total, f, counted=1)[2][0] + position * f.step


# ── (c)+(d)+(e) the assertions ───────────────────────────────────────────
def run(f: Formula) -> int:
    fails = 0

    def fail(msg):
        nonlocal fails
        fails += 1
        print(f"FAIL: {msg}", file=sys.stderr)

    print(
        f"parsed: lo={f.lo} span={f.span} step={f.step} pod={f.pod} svc={f.svc} ceiling={f.ceiling} "
        f"shift=+T for T<{N_FREE}, free shift in range({f.shifts}) over [{f.sup_lo}, {f.sup_hi}] for T>={N_FREE}"
    )
    if not (f.sup_lo <= f.pod and f.pod + N_MAX - 1 <= f.sup_hi):
        fail(f"the supernet band [{f.sup_lo}, {f.sup_hi}] does not hold the pod octets {f.pod}..{f.pod + N_MAX - 1} of {N_MAX} regions")
    for t in range(1, N_MAX + 1):
        fails += run_one(f, t)

    # (e) one region of this pack at each position of a Sovereign of 2..6
    #     regions, the others built by another cloud's pack: the octet at
    #     that position must pass the parent's merge check against the pod
    #     and service range of every region and against the pod supernet, and
    #     stay within [lo, ceiling].
    for total in range(2, N_MAX + 1):
        checked = 0
        for pos in range(total):
            for byte in range(256):
                octets = evaluate(byte, total, f)[2]
                if octets is None:
                    continue  # already reported by the T enumeration above
                checked += 1
                why = merge_refused(octets[pos], total, f)
                if why:
                    fail(f"T={total} position {pos} byte={byte}: node range 10.{octets[pos]}.1.0/24 is {why}")
                if not f.lo <= octets[pos] <= f.ceiling:
                    fail(f"T={total} position {pos} byte={byte}: node octet {octets[pos]} outside [{f.lo}, {f.ceiling}]")
        print(f"T={total}: one region of this pack at each position 0..{total - 1}, {checked} (byte, position) cases pass the merge check")

    for dep, t, positions, want_raw, want_octets in NAMED_CASES:
        raw, hit, octets = evaluate(first_byte(dep), t, f)
        got = None if octets is None else [octets[p] for p in positions]
        tag = "shifted" if hit else "untouched"
        print(f"{dep} T={t} positions {list(positions)}: byte={first_byte(dep)} raw={raw} -> {got} ({tag})")
        if raw != want_raw or got != want_octets:
            fail(f"{dep} T={t} positions {list(positions)}: expected raw {want_raw} -> {want_octets}, got raw {raw} -> {got}")

    return 1 if fails else 0


def run_one(f: Formula, t: int) -> int:
    """Every hash byte for every position of a Sovereign of T regions."""
    fails = 0

    def fail(msg):
        nonlocal fails
        fails += 1
        print(f"FAIL: {msg}", file=sys.stderr)

    tag = f"T={t}"
    shifted = []
    left_plus_t = set()
    for byte in range(256):
        raw, hit, octets = evaluate(byte, t, f)
        if octets is None:
            fail(f"{tag} byte={byte} raw={raw}: no shift in range({f.shifts}) is free")
            continue
        for idx, o in enumerate(octets):
            if in_band(o, t, f):
                fail(f"{tag} byte={byte} raw={raw}: position {idx} octet 10.{o}.0.0/16 is inside the pod/service band")
        if max(octets) > f.ceiling:
            fail(f"{tag} byte={byte} raw={raw}: last position octet {max(octets)} > ceiling {f.ceiling}")
        if min(octets) < f.lo:
            fail(f"{tag} byte={byte} raw={raw}: first position octet {min(octets)} < floor {f.lo}")
        if len(set(octets)) != t:
            fail(f"{tag} byte={byte} raw={raw}: position octets not distinct {octets}")
        if not hit and octets[0] != raw:
            fail(f"{tag} byte={byte}: non-colliding raw {raw} was moved to {octets[0]} — existing Sovereigns would re-CIDR")
        if hit:
            shifted.append(raw)
        if t >= N_FREE:
            # The +T placement of the one- and two-region rule is kept
            # whenever it is free of both bands: only a Sovereign whose node
            # VPC lies in the supernet band (or the service band) moves.
            old_hit = any(band <= raw + i * f.step <= band + t - 1 for band in (f.pod, f.svc) for i in range(t))
            old_octets = [raw + (t if old_hit else 0) + i * f.step for i in range(t)]
            if not any(in_band(o, t, f) for o in old_octets):
                if octets != old_octets:
                    fail(f"{tag} byte={byte} raw={raw}: the free +T placement {old_octets} was moved to {octets}")
            else:
                left_plus_t.add(raw)
    buckets = f.span - (t - 1) * f.step
    moved = sorted(set(shifted))
    if t < N_FREE:
        print(f"{tag}: {buckets} raw buckets, {len(moved)} colliding raw bases shifted by +{t}: {moved}")
    else:
        print(
            f"{tag}: {buckets} raw buckets, {len(moved)} colliding raw bases; "
            f"{len(left_plus_t)} leave their +{t} placement for the smallest free shift: {sorted(left_plus_t)}"
        )
    if t == 2 and moved != EXPECTED_COLLIDING_N2:
        fail(f"T=2 colliding set {moved} != the incident's {EXPECTED_COLLIDING_N2}")
    return fails


# ── --self-test: the detector must SEE the defect, and the parser must
#    REJECT a drifted main.tf. A guard that cannot fail is theater.
def rejected(mutated: str) -> bool:
    try:
        parse_formula(mutated)
    except ParseDrift:
        return True
    return False


def self_test(text: str) -> int:
    f = parse_formula(text)
    bad = 0

    # 1. pre-fix formula (shift disabled) must collide — on the incident id
    #    and on exactly the documented T=2 set.
    raw, hit, octets = evaluate(first_byte("e68e79721ecbde62"), 2, f, shift=False)
    if not (raw == 42 and hit and in_band(octets[0], 2, f)):
        print(f"SELF-TEST FAIL: pre-fix e68e79721ecbde62 did not collide (raw={raw} octets={octets})", file=sys.stderr)
        bad += 1
    pre = sorted({evaluate(b, 2, f, shift=False)[0] for b in range(256) if evaluate(b, 2, f, shift=False)[1]})
    if pre != EXPECTED_COLLIDING_N2:
        print(f"SELF-TEST FAIL: pre-fix T=2 colliding set {pre} != {EXPECTED_COLLIDING_N2}", file=sys.stderr)
        bad += 1

    # 2. a main.tf whose shift was removed must be rejected as drift.
    mutated = text.replace(
        "cidr_base_old_shift = local.cidr_base_hits_overlay ? local.region_total : 0", "cidr_base_old_shift = 0"
    )
    if mutated == text:
        print("SELF-TEST FAIL: could not synthesise the shift-removed mutation", file=sys.stderr)
        bad += 1
    elif not rejected(mutated):
        print("SELF-TEST FAIL: shift removed from cidr_base but the parser accepted it", file=sys.stderr)
        bad += 1

    # 3. a pod base changed in region_cluster_cidr but NOT in the hit clause
    #    must be rejected (the two sites drifted).
    mutated = text.replace('format("10.%d.0.0/16", 42 + idx)', 'format("10.%d.0.0/16", 44 + idx)')
    if mutated == text:
        print("SELF-TEST FAIL: could not synthesise the pod-base drift mutation", file=sys.stderr)
        bad += 1
    elif not rejected(mutated):
        print("SELF-TEST FAIL: pod base drifted between the two sites but the parser accepted it", file=sys.stderr)
        bad += 1

    # 5. a three-region main.tf whose free shift was removed must be rejected.
    mutated = text.replace("local.cidr_base_free_shifts[0])", "0)")
    if mutated == text:
        print("SELF-TEST FAIL: could not synthesise the free-shift-removed mutation", file=sys.stderr)
        bad += 1
    elif not rejected(mutated):
        print("SELF-TEST FAIL: free shift removed from cidr_base but the parser accepted it", file=sys.stderr)
        bad += 1

    # 6. a supernet band that no longer holds six pod octets must FAIL the run,
    #    and the pre-NET-100 three-region rule (+N, pod band [42, 41+N]) must
    #    leave a node octet inside the supernet band [40, 47].
    #    The band no longer matches pod_supernet either, so the parser may
    #    reject it as drift before the run; both count as caught.
    mutated = text.replace("local.cidr_base_raw + s + idx * 10 <= 47)", "local.cidr_base_raw + s + idx * 10 <= 45)")
    if mutated == text:
        print("SELF-TEST FAIL: could not synthesise the supernet-band mutation", file=sys.stderr)
        bad += 1
    else:
        quiet = io.StringIO()
        with contextlib.redirect_stdout(quiet), contextlib.redirect_stderr(quiet):
            try:
                mutant_rc = run(parse_formula(mutated))
            except ParseDrift:
                mutant_rc = 2
        if mutant_rc == 0:
            print("SELF-TEST FAIL: a supernet band [40, 45] passed the run", file=sys.stderr)
            bad += 1
    old3 = 0
    for b in range(256):
        raw = f.lo + (b % (f.span - 2 * f.step))
        hit = any(f.pod <= raw + i * f.step <= f.pod + 2 or f.svc <= raw + i * f.step <= f.svc + 2 for i in range(3))
        base = raw + (3 if hit else 0)
        old3 += any(f.sup_lo <= base + i * f.step <= f.sup_hi for i in range(3))
    if old3 == 0:
        print("SELF-TEST FAIL: the old three-region rule never lands in the supernet band", file=sys.stderr)
        bad += 1

    # 7. bands sized by the group's own region count (length(var.regions))
    #    instead of the Sovereign's (local.region_total) must be rejected as
    #    drift, and that model must put the one-region Huawei group of a pair
    #    on the pod or service range of position 1 (10.43 / 10.97).
    mutated = text.replace("<= 42 + local.region_total - 1)", "<= 42 + length(var.regions) - 1)")
    if mutated == text:
        print("SELF-TEST FAIL: could not synthesise the own-count band mutation", file=sys.stderr)
        bad += 1
    elif not rejected(mutated):
        print("SELF-TEST FAIL: bands sized by length(var.regions) but the parser accepted it", file=sys.stderr)
        bad += 1
    own = []
    for dep in ("a1b2c3d400000009", "a1b2c3d40000015a"):
        _, _, octets = evaluate(first_byte(dep), 1, f)
        if not in_band(octets[0], 2, f):
            print(f"SELF-TEST FAIL: own-count bands keep {dep} out of the pair's bands ({octets})", file=sys.stderr)
            bad += 1
        own.append(octets[0])

    # 8. a base chosen for the one region of this pack only must hand a pair
    #    a refused or overflowing node range on exactly the documented bytes
    #    at each position, and the base chosen for every position on none. A
    #    main.tf whose modulus or either position loop went back to counting
    #    the group's own regions must be rejected as drift.
    for (bands_total, pos), want in EXPECTED_OWN_COUNT_REFUSED.items():
        got = [
            b for b in range(256)
            if merge_refused(own_count_octet(b, pos, bands_total, f), 2, f) or own_count_octet(b, pos, bands_total, f) > f.ceiling
        ]
        if got != want:
            print(
                f"SELF-TEST FAIL: base for position 0 only, bands {bands_total} wide, position {pos} of a pair "
                f"refused on {got} != {want}",
                file=sys.stderr,
            )
            bad += 1
    for pos in range(2):
        now = [b for b in range(256) if merge_refused(evaluate(b, 2, f)[2][pos], 2, f) or evaluate(b, 2, f)[2][pos] > f.ceiling]
        if now:
            print(f"SELF-TEST FAIL: base for every position, position {pos} of a pair still refused on {now}", file=sys.stderr)
            bad += 1
    own_count_mutations = {
        "modulus": (
            "% (216 - (local.region_total - 1) * 10))",
            "% (216 - (length(var.regions) - 1) * 10))",
        ),
        "position loops": ("for idx in range(local.region_total) :", "for idx in range(length(var.regions)) :"),
    }
    for name, (old, new) in own_count_mutations.items():
        mutated = text.replace(old, new)
        if mutated == text:
            print(f"SELF-TEST FAIL: could not synthesise the own-count {name} mutation", file=sys.stderr)
            bad += 1
        elif not rejected(mutated):
            print(f"SELF-TEST FAIL: the {name} count the group's own regions but the parser accepted it", file=sys.stderr)
            bad += 1
    # Each loop alone must be caught too: the hit test and the free shifts.
    for nth in (1, 2):
        parts = text.split("for idx in range(local.region_total) :")
        if len(parts) < 3:
            print("SELF-TEST FAIL: main.tf no longer has the two position loops", file=sys.stderr)
            bad += 1
            break
        mutated = "for idx in range(local.region_total) :".join(parts[:nth]) + "for idx in range(length(var.regions)) :" + "for idx in range(local.region_total) :".join(parts[nth:])
        if not rejected(mutated):
            print(f"SELF-TEST FAIL: position loop {nth} counts the group's own regions but the parser accepted it", file=sys.stderr)
            bad += 1

    # 9. a pod supernet of two regions that no longer covers 10.43 must FAIL
    #    the run (the merge check would refuse what the pack picks).
    mutated = text.replace('local.region_total <= 2 ? "10.42.0.0/15"', 'local.region_total <= 2 ? "10.44.0.0/15"')
    if mutated == text:
        print("SELF-TEST FAIL: could not synthesise the pod-supernet mutation", file=sys.stderr)
        bad += 1
    else:
        quiet = io.StringIO()
        with contextlib.redirect_stdout(quiet), contextlib.redirect_stderr(quiet):
            mutant_rc = run(parse_formula(mutated))
        if mutant_rc == 0:
            print("SELF-TEST FAIL: a two-region pod supernet 10.44.0.0/15 passed the run", file=sys.stderr)
            bad += 1

    # 4. the band detector must fire on the pre-fix formula across every T
    #    (in_band() is the assertion the real run relies on).
    saw = 0
    for t in range(1, N_MAX + 1):
        for b in range(256):
            _, _, octets = evaluate(b, t, f, shift=False)
            saw += any(in_band(o, t, f) for o in octets)
    if saw == 0:
        print("SELF-TEST FAIL: in_band() never fires on the pre-fix formula", file=sys.stderr)
        bad += 1

    if bad:
        return 2
    print(
        f"SELF-TEST OK: pre-fix formula collides on {pre} (T=2), drifted main.tf rejected, "
        f"detector live ({saw} pre-fix hits over T=1..{N_MAX}), free shift and supernet band mutations caught, "
        f"old three-region rule lands in the supernet for {old3} hash bytes, "
        f"own-count bands put the pair's Huawei group on 10.{own[0]} and 10.{own[1]}, "
        f"a base for position 0 only refused in a pair on {EXPECTED_OWN_COUNT_REFUSED[(1, 0)]} (own-count bands, position 0) "
        f"and {len(EXPECTED_OWN_COUNT_REFUSED[(2, 1)])} bytes (Sovereign bands, position 1), "
        f"the base for every position on none, own-count modulus and position loops rejected"
    )
    return 0


def main(argv) -> int:
    if not MAIN_TF.is_file():
        print(f"ERROR: {MAIN_TF} not found (run from the repo root or set ROOT)", file=sys.stderr)
        return 2
    text = MAIN_TF.read_text(encoding="utf-8")
    if "--self-test" in argv:
        return self_test(text)
    try:
        f = parse_formula(text)
    except ParseDrift as e:
        print(f"PARSE DRIFT: {e}", file=sys.stderr)
        return 2
    rc = run(f)
    if rc == 0:
        print(
            f"OK: no node-VPC octet can land on the pod/service overlay for any hash byte, T=1..{N_MAX}, "
            f"every position 0..T-1, and one region of this pack passes the merge check at every position "
            f"of a Sovereign of 2..{N_MAX} regions"
        )
    else:
        print("FAILED")
    return rc


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

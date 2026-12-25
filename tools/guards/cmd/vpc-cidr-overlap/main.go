// Command vpc-cidr-overlap holds that the node network range a cloud pack
// derives from the deployment id never lands on the pod or service range of
// any region, for every hash value and every region count.
//
// Refs #6786 / #6778 (deployment e68e79721ecbde62, 2 September 2026): the pack's
// main.tf derives each region's node-VPC second octet from
// sha256(deployment_id), `base = 32 + (byte % (216 - (T-1)*10))`, the region at
// position p at `base + p*10`, while the pod ranges are fixed at 10.(42+p)/16
// and the service ranges at 10.(96+p)/16. That id hashed to base 42, so the
// first region's node network was its own pod range; the peering route of the
// one duplicated the route of the other and `tofu apply` died with VPC.2812.
// `tofu validate`, `tofu test` and the render harness all pass, because the
// defect exists only for specific hash values.
//
// The fix keeps the raw bucket and shifts the base UP by T when any position
// octet lands in a band (proof in the main.tf comment). T is the number of
// regions of the whole Sovereign (local.region_total): the pack's own regions
// on one cloud, more in a pair of groups on two clouds. A region sits at its
// position in the Sovereign, so the modulus, the band test and the free shifts
// all count T, never the group's own regions; the base depends on the hash byte
// and T only, and a group of any size places a subset of the T octets this
// guard enumerates. NET-100 keeps the +T rule for a Sovereign of one or two
// regions. From three on (at most six) the pod supernet is 10.40.0.0/13, so the
// pod band is octets 40 to 47: the base keeps the +T placement when no position
// octet lands in a band and otherwise moves up by the smallest such shift
// (cidr_base_free_shifts).
//
//	(a) It PARSES the literals out of main.tf instead of holding its own, and
//	    requires the modulus and both position loops to count
//	    local.region_total: a change to the formula that is not mirrored here
//	    fails as PARSE DRIFT (exit 2).
//	(b) It evaluates the formula for all 256 first bytes, T in 1..6 and every
//	    position 0..T-1, and holds that the supernet band covers the pod octets
//	    of six regions.
//	(c) Zero band collisions, no octet above the ceiling (247) or below 32, and
//	    a hash that does not collide stays EXACTLY where it was (existing
//	    Sovereigns keep their ranges); from three regions on a +T placement
//	    free of both bands is kept.
//	(d) Named ids are pinned: the incident, controls, and the ids of the pack's
//	    tofu tests, among them the one-region group of a pair at each position.
//	(e) One region of the pack at every position of a Sovereign of 2..6 regions
//	    passes the parent's merge check (group_outputs.go checkMergedRegistry).
//
// The other cloud's node range can never meet this one: the other pack refuses
// a node range in 10.0.0.0/8.
//
// main_test.go proves the detector is not vacuous: the formula before the fix
// must report the known colliding set, a base chosen for the group's own
// positions only must be refused in a pair on exactly the documented bytes, and
// a mutated main.tf must be rejected.
//
// Usage (from tools/guards): go run ./cmd/vpc-cidr-overlap -main-tf <the pack's main.tf>
// Exit: 0 clean, 1 collision, overflow or regression, 2 parse drift or setup.
package main

import (
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// nMax is the most regions variables.tf allows.
	nMax = 6
	// nFree is the region count from which the free shift applies; below it
	// the +T rule does.
	nFree = 3
)

// namedCase is a deployment id with the octets it must give. The values come
// from the incident and from the tofu tests, not from this model.
type namedCase struct {
	id        string
	t         int
	positions []int
	raw       int
	octets    []int
}

var namedCases = []namedCase{
	{"e68e79721ecbde62", 2, []int{0, 1}, 42, []int{44, 54}},        // the VPC.2812 failure
	{"b2b00ce4c833badf", 2, []int{0, 1}, 66, []int{66, 76}},        // worked, must not move
	{"deadbeefcafef00d", 2, []int{0, 1}, 127, []int{127, 137}},     // tests/multi_region.tftest.hcl
	{"0123456789ef59d0", 3, []int{0, 1, 2}, 45, []int{48, 58, 68}}, // tftest network_registry_three_regions
	// A pair: one region in this pack, the other in another cloud's pack.
	{"a1b2c3d400000009", 2, []int{0}, 43, []int{45}}, // tests/pair_group.tftest.hcl: pod band of position 1
	{"a1b2c3d40000015a", 2, []int{0}, 97, []int{99}}, // tests/pair_group.tftest.hcl: service band of position 1
	{"a1b2c3d40000009e", 2, []int{0}, 53, []int{53}}, // tests/pair_group.tftest.hcl: byte 227, modulus over both positions
	{"pair-0252", 2, []int{0}, 43, []int{45}},        // was 10.43, the other region's pods
	{"pair-0004", 2, []int{1}, 41, []int{51}},        // at position 1 a base for position 0 only gave 10.257.0.0/16
	{"a1b2c3d400000009", 1, []int{0}, 43, []int{43}}, // one_region_sovereign_keeps_its_network
	{"a1b2c3d40000015a", 1, []int{0}, 97, []int{97}}, // one_region_sovereign_keeps_its_network_byte_65
}

// expectedCollidingN2 are the colliding raw bases for T=2 as the incident
// (#6786) states them.
var expectedCollidingN2 = []int{32, 33, 42, 43, 86, 87, 96, 97}

// The formula of main.tf.
var (
	rawRE = regexp.MustCompile(`(?m)^\s*cidr_base_raw\s*=\s*(\d+)\s*\+\s*\(parseint\(substr\(sha256\(var\.deployment_id\),` +
		`\s*(\d+),\s*(\d+)\),\s*16\)\s*%\s*\((\d+)\s*-\s*\(local\.region_total\s*-\s*1\)\s*\*\s*(\d+)\)\)\s*$`)
	vpcRE    = regexp.MustCompile(`format\("10\.%d\.0\.0/16",\s*local\.cidr_base\s*\+\s*idx\s*\*\s*(\d+)\)`)
	subnetRE = regexp.MustCompile(`format\("10\.%d\.1\.0/24",\s*local\.cidr_base\s*\+\s*idx\s*\*\s*(\d+)\)`)
	podRE    = regexp.MustCompile(`(?s)region_cluster_cidr\s*=\s*\{[^}]*?format\("10\.%d\.0\.0/16",\s*(\d+)\s*\+\s*idx\)`)
	svcRE    = regexp.MustCompile(`(?s)region_service_cidr\s*=\s*\{[^}]*?format\("10\.%d\.0\.0/16",\s*(\d+)\s*\+\s*idx\)`)
	hitRE    = regexp.MustCompile(`(?s)cidr_base_hits_overlay\s*=\s*anytrue\(\[(.*?)\]\)`)
	bandRE   = regexp.MustCompile(`local\.cidr_base_raw\s*\+\s*idx\s*\*\s*(\d+)\s*>=\s*(\d+)\s*&&\s*` +
		`local\.cidr_base_raw\s*\+\s*idx\s*\*\s*(\d+)\s*<=\s*(\d+)\s*\+\s*local\.region_total\s*-\s*1`)
	// The hit test and the free shifts place every position octet of the
	// Sovereign (idx in 0..T-1).
	loopRE        = regexp.MustCompile(`(?m)^\s*for\s+idx\s+in\s+range\(local\.region_total\)\s*:\s*$`)
	regionTotalRE = regexp.MustCompile(`(?m)^\s*region_total\s*=\s*max\(var\.region_count_total,\s*length\(var\.regions\),`)
	oldShiftRE    = regexp.MustCompile(`(?m)^\s*cidr_base_old_shift\s*=\s*local\.cidr_base_hits_overlay\s*\?\s*local\.region_total\s*:\s*0\s*$`)
	shiftRE       = regexp.MustCompile(`(?m)^\s*cidr_base\s*=\s*local\.cidr_base_raw\s*\+\s*\(local\.region_total\s*<=\s*(\d+)\s*\|\|\s*` +
		`contains\(local\.cidr_base_free_shifts,\s*local\.cidr_base_old_shift\)\s*\?\s*local\.cidr_base_old_shift\s*:\s*` +
		`local\.cidr_base_free_shifts\[0\]\)\s*$`)
	freeRE    = regexp.MustCompile(`(?s)cidr_base_free_shifts\s*=\s*\[\s*for\s+s\s+in\s+range\((\d+)\)\s*:\s*s\s+if\s+!anytrue\(\[(.*?)\]\)\s*\]`)
	freeSupRE = regexp.MustCompile(`\(local\.cidr_base_raw\s*\+\s*s\s*\+\s*idx\s*\*\s*(\d+)\s*>=\s*(\d+)\s*&&\s*` +
		`local\.cidr_base_raw\s*\+\s*s\s*\+\s*idx\s*\*\s*(\d+)\s*<=\s*(\d+)\)`)
	freeSvcRE = regexp.MustCompile(`\(local\.cidr_base_raw\s*\+\s*s\s*\+\s*idx\s*\*\s*(\d+)\s*>=\s*(\d+)\s*&&\s*` +
		`local\.cidr_base_raw\s*\+\s*s\s*\+\s*idx\s*\*\s*(\d+)\s*<=\s*(\d+)\s*\+\s*local\.region_total\s*-\s*1\)`)
	// The pod supernet the registry publishes, in which the parent's merge
	// check refuses any node range.
	supernetRE = regexp.MustCompile(`(?m)^\s*pod_supernet\s*=\s*local\.region_total\s*<=\s*(\d+)\s*\?\s*` +
		`"10\.(\d+)\.0\.0/(\d+)"\s*:\s*"10\.(\d+)\.0\.0/(\d+)"\s*$`)
)

// formula holds the literals of main.tf.
type formula struct {
	lo, span, step   int // 32, 216, 10 (per-position offset)
	pod, svc         int // 42, 96
	ceiling          int // lo + span - 1 == 247
	supLo, supHi     int // 40, 47: the pod supernet of three or more regions
	shifts           int // 16: the free shifts tried are 0..shifts-1
	smallLo, smallHi int // 42, 43: the pod supernet of one or two regions
}

// num reads a group of digits a pattern matched.
func num(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return -1 // more digits than an int holds: no literal of the model
	}
	return n
}

// parseFormula reads the formula out of main.tf. An error is parse drift: the
// file no longer has the shape this model mirrors.
func parseFormula(text string) (formula, error) {
	var none formula
	drift := func(format string, args ...any) (formula, error) { return none, fmt.Errorf(format, args...) }
	m := rawRE.FindStringSubmatch(text)
	if m == nil {
		return drift("cidr_base_raw line not found or its shape changed (the modulus must count local.region_total): update the model in this guard")
	}
	if num(m[2]) != 0 || num(m[3]) != 2 {
		return drift("cidr_base_raw no longer hashes exactly the first byte (substr 0,2)")
	}
	f := formula{lo: num(m[1]), span: num(m[4]), step: num(m[5])}
	f.ceiling = f.lo + f.span - 1

	vpcs, subnets := vpcRE.FindAllStringSubmatch(text, -1), subnetRE.FindAllStringSubmatch(text, -1)
	if vpcs == nil || subnets == nil {
		return drift("region_vpc_cidr / region_subnet_cidr no longer use local.cidr_base + idx * <step>")
	}
	for _, s := range append(vpcs, subnets...) {
		if num(s[1]) != f.step {
			return drift("per-region step differs between cidr_base_raw (%d) and region_vpc/subnet (%s)", f.step, s[1])
		}
	}

	podM, svcM := podRE.FindStringSubmatch(text), svcRE.FindStringSubmatch(text)
	if podM == nil || svcM == nil {
		return drift(`region_cluster_cidr / region_service_cidr no longer read as format("10.%%d.0.0/16", <base> + idx)`)
	}
	f.pod, f.svc = num(podM[1]), num(svcM[1])

	hit := hitRE.FindStringSubmatch(text)
	if hit == nil {
		return drift("cidr_base_hits_overlay anytrue([...]) block not found")
	}
	var bands []int
	for _, b := range bandRE.FindAllStringSubmatch(hit[1], -1) {
		if b[2] != b[4] || b[1] != b[3] || num(b[1]) != f.step {
			return drift("band clause is not [<lo>, <lo>+T-1] with step %d: %q", f.step, b[0])
		}
		bands = append(bands, num(b[2]))
	}
	slices.Sort(bands)
	want := []int{f.pod, f.svc}
	slices.Sort(want)
	if !slices.Equal(bands, want) {
		return drift("band literals in cidr_base_hits_overlay %s != pod/service bases %s in region_cluster_cidr/region_service_cidr: the two sites drifted",
			list(bands), list(want))
	}
	if !loopRE.MatchString(hit[1]) {
		return drift("cidr_base_hits_overlay no longer places every position octet `for idx in range(local.region_total)`")
	}
	if !regionTotalRE.MatchString(text) {
		return drift("region_total is no longer `max(var.region_count_total, length(var.regions), ...)`: the model needs T >= N")
	}
	if !oldShiftRE.MatchString(text) {
		return drift("cidr_base_old_shift is no longer `hits_overlay ? local.region_total : 0`: update the model AND the proof")
	}
	shift := shiftRE.FindStringSubmatch(text)
	if shift == nil {
		return drift("cidr_base is no longer `cidr_base_raw + (local.region_total <= 2 || contains(free_shifts, old_shift) ? old_shift : free_shifts[0])`: update the model AND the proof")
	}
	if num(shift[1]) != nFree-1 {
		return drift("cidr_base switches to the free shift above %s regions, the model above %d", shift[1], nFree-1)
	}
	free := freeRE.FindStringSubmatch(text)
	if free == nil {
		return drift("cidr_base_free_shifts [for s in range(<n>) : s if !anytrue([...])] block not found")
	}
	f.shifts = num(free[1])
	sup, svc2 := freeSupRE.FindStringSubmatch(free[2]), freeSvcRE.FindStringSubmatch(free[2])
	if sup == nil || svc2 == nil {
		return drift("cidr_base_free_shifts no longer tests [<lo>, <hi>] and the service band [<svc>, <svc>+T-1]")
	}
	if !loopRE.MatchString(free[2]) {
		return drift("cidr_base_free_shifts no longer places every position octet `for idx in range(local.region_total)`")
	}
	for _, c := range [][]string{sup, svc2} {
		if num(c[1]) != f.step || num(c[3]) != f.step {
			return drift("cidr_base_free_shifts uses a step other than %d: %q", f.step, c[0])
		}
	}
	if num(svc2[2]) != f.svc || num(svc2[4]) != f.svc {
		return drift("cidr_base_free_shifts service band %s != service base %d in region_service_cidr", svc2[2], f.svc)
	}
	f.supLo, f.supHi = num(sup[2]), num(sup[4])
	net := supernetRE.FindStringSubmatch(text)
	if net == nil {
		return drift("pod_supernet is no longer `local.region_total <= <n> ? \"10.<a>.0.0/<m>\" : \"10.<b>.0.0/<k>\"`")
	}
	if num(net[1]) != nFree-1 {
		return drift("pod_supernet widens above %s regions, the model above %d", net[1], nFree-1)
	}
	var err error
	if f.smallLo, f.smallHi, err = supernetOctets(num(net[2]), num(net[3])); err != nil {
		return none, err
	}
	bigLo, bigHi, err := supernetOctets(num(net[4]), num(net[5]))
	if err != nil {
		return none, err
	}
	if bigLo != f.supLo || bigHi != f.supHi {
		return drift("cidr_base_free_shifts band [%d, %d] != octets [%d, %d] of the pod_supernet of three or more regions: the two sites drifted",
			f.supLo, f.supHi, bigLo, bigHi)
	}
	return f, nil
}

// supernetOctets are the first and last second octet of 10.<second>.0.0/<bits>.
func supernetOctets(second, bits int) (int, int, error) {
	if bits < 8 || bits > 16 || second%(1<<(16-bits)) != 0 {
		return 0, 0, fmt.Errorf("pod_supernet 10.%d.0.0/%d is not an aligned range of whole /16s", second, bits)
	}
	return second, second + 1<<(16-bits) - 1, nil
}

// evaluate is the model, main.tf line for line: the raw base, whether a
// position octet hits a band, and the node octet of the region at each
// position 0..t-1 of a Sovereign of t regions, whichever group builds it.
//
// counted is the number of positions the base is chosen for; main.tf counts
// all t (0 means t), a smaller count models a base chosen for the group's own
// positions only. shift false models the formula before the fix. octets is nil
// when t >= nFree and no shift is free.
func evaluate(b, t int, f formula, shift bool, counted int) (raw int, hit bool, octets []int) {
	c := counted
	if c == 0 {
		c = t
	}
	raw = f.lo + b%(f.span-(c-1)*f.step)
	placed := func(s int) bool { // a position octet of base raw+s lies in a band
		for idx := range c {
			if inBand(raw+s+idx*f.step, t, f) {
				return true
			}
		}
		return false
	}
	hit = placed(0)
	base := raw
	if shift {
		base += oldShift(raw, t, c, f)
		if t >= nFree && (base-raw >= f.shifts || placed(base-raw)) { // the old shift is not in the list
			s := 0
			for s < f.shifts && placed(s) {
				s++
			}
			if s == f.shifts {
				return raw, hit, nil
			}
			base = raw + s
		}
	}
	for idx := range t {
		octets = append(octets, base+idx*f.step)
	}
	return raw, hit, octets
}

// oldShift is cidr_base_old_shift: t when an octet of the counted positions
// hits [pod, pod+t-1] or [svc, svc+t-1], else 0.
func oldShift(raw, t, counted int, f formula) int {
	for idx := range counted {
		if o := raw + idx*f.step; (f.pod <= o && o <= f.pod+t-1) || (f.svc <= o && o <= f.svc+t-1) {
			return t
		}
	}
	return 0
}

// inBand reports whether the octet lies in a band of a Sovereign of t regions.
func inBand(o, t int, f formula) bool {
	if f.svc <= o && o <= f.svc+t-1 {
		return true
	}
	if t < nFree {
		return f.pod <= o && o <= f.pod+t-1
	}
	return f.supLo <= o && o <= f.supHi
}

func firstByte(id string) int { return int(sha256.Sum256([]byte(id))[0]) }

// mergeRefused is why the parent's merge check (group_outputs.go
// checkMergedRegistry) refuses the node range 10.<octet>.1.0/24 in a Sovereign
// of total regions, whichever cloud builds each of them; "" when it accepts it.
func mergeRefused(o, total int, f formula) string {
	if f.pod <= o && o <= f.pod+total-1 {
		return fmt.Sprintf("on the pod range 10.%d.0.0/16 of the region at position %d", o, o-f.pod)
	}
	if f.svc <= o && o <= f.svc+total-1 {
		return fmt.Sprintf("on the service range 10.%d.0.0/16 of the region at position %d", o, o-f.svc)
	}
	lo, hi := f.supLo, f.supHi
	if total < nFree {
		lo, hi = f.smallLo, f.smallHi
	}
	if lo <= o && o <= hi {
		return fmt.Sprintf("inside the pod supernet, octets %d to %d", lo, hi)
	}
	return ""
}

// list writes numbers as "[1, 2, 3]".
func list(n []int) string {
	s := make([]string, len(n))
	for i, v := range n {
		s[i] = strconv.Itoa(v)
	}
	return "[" + strings.Join(s, ", ") + "]"
}

// report writes the lines of a run and counts its failures.
type report struct {
	out, errs io.Writer
	fails     int
}

func (r *report) say(format string, args ...any) { _, _ = fmt.Fprintf(r.out, format+"\n", args...) }

func (r *report) fail(format string, args ...any) {
	r.fails++
	_, _ = fmt.Fprintf(r.errs, "FAIL: "+format+"\n", args...)
}

// check makes every assertion on f and returns the number that failed.
func check(f formula, out, errs io.Writer) int {
	r := &report{out: out, errs: errs}
	r.say("parsed: lo=%d span=%d step=%d pod=%d svc=%d ceiling=%d shift=+T for T<%d, free shift in range(%d) over [%d, %d] for T>=%d",
		f.lo, f.span, f.step, f.pod, f.svc, f.ceiling, nFree, f.shifts, f.supLo, f.supHi, nFree)
	if f.supLo > f.pod || f.pod+nMax-1 > f.supHi {
		r.fail("the supernet band [%d, %d] does not hold the pod octets %d..%d of %d regions", f.supLo, f.supHi, f.pod, f.pod+nMax-1, nMax)
	}
	for t := 1; t <= nMax; t++ {
		r.checkRegions(f, t)
	}
	r.checkMerge(f)
	for _, c := range namedCases {
		raw, hit, octets := evaluate(firstByte(c.id), c.t, f, true, 0)
		var got []int
		if octets != nil {
			for _, p := range c.positions {
				got = append(got, octets[p])
			}
		}
		tag := "untouched"
		if hit {
			tag = "shifted"
		}
		r.say("%s T=%d positions %s: byte=%d raw=%d -> %s (%s)", c.id, c.t, list(c.positions), firstByte(c.id), raw, list(got), tag)
		if raw != c.raw || !slices.Equal(got, c.octets) {
			r.fail("%s T=%d positions %s: expected raw %d -> %s, got raw %d -> %s", c.id, c.t, list(c.positions), c.raw, list(c.octets), raw, list(got))
		}
	}
	return r.fails
}

// checkMerge holds one region of the pack at each position of a Sovereign of
// 2..nMax regions, the others built by another cloud's pack, against the
// parent's merge check.
func (r *report) checkMerge(f formula) {
	for total := 2; total <= nMax; total++ {
		checked := 0
		for pos := range total {
			for b := range 256 {
				_, _, octets := evaluate(b, total, f, true, 0)
				if octets == nil {
					continue // already reported by checkRegions
				}
				checked++
				if why := mergeRefused(octets[pos], total, f); why != "" {
					r.fail("T=%d position %d byte=%d: node range 10.%d.1.0/24 is %s", total, pos, b, octets[pos], why)
				}
				if octets[pos] < f.lo || octets[pos] > f.ceiling {
					r.fail("T=%d position %d byte=%d: node octet %d outside [%d, %d]", total, pos, b, octets[pos], f.lo, f.ceiling)
				}
			}
		}
		r.say("T=%d: one region of this pack at each position 0..%d, %d (byte, position) cases pass the merge check", total, total-1, checked)
	}
}

// checkRegions holds every hash byte for every position of a Sovereign of t
// regions.
func (r *report) checkRegions(f formula, t int) {
	shifted, leftPlusT := map[int]bool{}, map[int]bool{}
	for b := range 256 {
		raw, hit, octets := evaluate(b, t, f, true, 0)
		at := fmt.Sprintf("T=%d byte=%d raw=%d", t, b, raw)
		if octets == nil {
			r.fail("%s: no shift in range(%d) is free", at, f.shifts)
			continue
		}
		distinct := map[int]bool{}
		for idx, o := range octets {
			distinct[o] = true
			if inBand(o, t, f) {
				r.fail("%s: position %d octet 10.%d.0.0/16 is inside the pod/service band", at, idx, o)
			}
		}
		if m := slices.Max(octets); m > f.ceiling {
			r.fail("%s: last position octet %d > ceiling %d", at, m, f.ceiling)
		}
		if m := slices.Min(octets); m < f.lo {
			r.fail("%s: first position octet %d < floor %d", at, m, f.lo)
		}
		if len(distinct) != t {
			r.fail("%s: position octets not distinct %s", at, list(octets))
		}
		if !hit && octets[0] != raw {
			r.fail("%s: a raw base that does not collide was moved to %d: existing Sovereigns would change their ranges", at, octets[0])
		}
		if hit {
			shifted[raw] = true
		}
		if t < nFree {
			continue
		}
		// The +T placement is kept whenever it is free of both bands: only a
		// Sovereign whose node network lies in a band moves.
		old, free := make([]int, t), true
		for i := range t {
			old[i] = raw + oldShift(raw, t, t, f) + i*f.step
			free = free && !inBand(old[i], t, f)
		}
		if !free {
			leftPlusT[raw] = true
		} else if !slices.Equal(octets, old) {
			r.fail("%s: the free +T placement %s was moved to %s", at, list(old), list(octets))
		}
	}
	buckets, moved := f.span-(t-1)*f.step, sorted(shifted)
	if t < nFree {
		r.say("T=%d: %d raw buckets, %d colliding raw bases shifted by +%d: %s", t, buckets, len(moved), t, list(moved))
	} else {
		r.say("T=%d: %d raw buckets, %d colliding raw bases; %d leave their +%d placement for the smallest free shift: %s",
			t, buckets, len(moved), len(leftPlusT), t, list(sorted(leftPlusT)))
	}
	if t == 2 && !slices.Equal(moved, expectedCollidingN2) {
		r.fail("T=2 colliding set %s != the incident's %s", list(moved), list(expectedCollidingN2))
	}
}

func sorted(set map[int]bool) []int {
	out := make([]int, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

func run(args []string, out, errs io.Writer) int {
	fs := flag.NewFlagSet("vpc-cidr-overlap", flag.ContinueOnError)
	fs.SetOutput(errs)
	path := fs.String("main-tf", "", "the main.tf of the pack that derives the node ranges")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *path == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(errs, "ERROR: -main-tf <file> is required, and nothing else")
		return 2
	}
	text, err := os.ReadFile(filepath.Clean(*path))
	if err != nil {
		_, _ = fmt.Fprintln(errs, "ERROR:", err)
		return 2
	}
	f, err := parseFormula(string(text))
	if err != nil {
		_, _ = fmt.Fprintln(errs, "PARSE DRIFT:", err)
		return 2
	}
	if check(f, out, errs) != 0 {
		_, _ = fmt.Fprintln(out, "FAILED")
		return 1
	}
	_, _ = fmt.Fprintf(out, "OK: no node-VPC octet can land on the pod/service overlay for any hash byte, T=1..%d, every position 0..T-1, "+
		"and one region of this pack passes the merge check at every position of a Sovereign of 2..%d regions\n", nMax, nMax)
	return 0
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

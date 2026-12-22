package main

import (
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

// packMainTF is the main.tf the guard judges in infra-huawei-tofu.yaml.
const packMainTF = "../../../../infra/providers/huawei/main.tf"

func source(t *testing.T) (string, formula) {
	t.Helper()
	b, err := os.ReadFile(packMainTF)
	if err != nil {
		t.Fatal(err)
	}
	f, err := parseFormula(string(b))
	if err != nil {
		t.Fatalf("the repository's main.tf: %v", err)
	}
	return string(b), f
}

// mutate replaces old in text and fails when there is nothing to replace.
func mutate(t *testing.T, text, old, now string) string {
	t.Helper()
	out := strings.ReplaceAll(text, old, now)
	if out == text {
		t.Fatalf("could not make the mutation of %q", old)
	}
	return out
}

func TestTheRepositorysFormulaPasses(t *testing.T) {
	var errs strings.Builder
	if rc := run([]string{"-main-tf", packMainTF}, io.Discard, &errs); rc != 0 {
		t.Fatalf("exit %d: %s", rc, errs.String())
	}
}

func TestExitCodes(t *testing.T) {
	text, _ := source(t)
	drifted, failing := t.TempDir()+"/main.tf", t.TempDir()+"/main.tf"
	for path, mutated := range map[string]string{
		drifted: mutate(t, text, "local.cidr_base_free_shifts[0])", "0)"),
		failing: mutate(t, text, `local.region_total <= 2 ? "10.42.0.0/15"`, `local.region_total <= 2 ? "10.44.0.0/15"`),
	} {
		if err := os.WriteFile(path, []byte(mutated), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name string
		args []string
		want int
	}{
		{"no file named", nil, 2},
		{"a file that is not there", []string{"-main-tf", t.TempDir() + "/none.tf"}, 2},
		{"a drifted file", []string{"-main-tf", drifted}, 2},
		{"a formula that parses and fails", []string{"-main-tf", failing}, 1},
	} {
		if rc := run(c.args, io.Discard, io.Discard); rc != c.want {
			t.Errorf("%s: exit %d, want %d", c.name, rc, c.want)
		}
	}
}

// The formula before the fix must collide: on the incident's id and on exactly
// the documented set of raw bases, and in every region count.
func TestTheDetectorSeesTheDefect(t *testing.T) {
	_, f := source(t)
	raw, hit, octets := evaluate(firstByte("e68e79721ecbde62"), 2, f, false, 0)
	if raw != 42 || !hit || !inBand(octets[0], 2, f) {
		t.Errorf("e68e79721ecbde62 before the fix did not collide (raw=%d octets=%v)", raw, octets)
	}
	pre := map[int]bool{}
	for b := range 256 {
		if raw, hit, _ := evaluate(b, 2, f, false, 0); hit {
			pre[raw] = true
		}
	}
	if got := sorted(pre); !slices.Equal(got, expectedCollidingN2) {
		t.Errorf("colliding set for T=2 before the fix %v != %v", got, expectedCollidingN2)
	}
	saw := 0
	for n := 1; n <= nMax; n++ {
		for b := range 256 {
			_, _, octets := evaluate(b, n, f, false, 0)
			if slices.ContainsFunc(octets, func(o int) bool { return inBand(o, n, f) }) {
				saw++
			}
		}
	}
	if saw != 292 {
		t.Errorf("the formula before the fix lands in a band for %d (byte, T) cases, want 292", saw)
	}
	// The three-region rule before NET-100 (+T, pod band [42, 44]) leaves a
	// node octet inside the supernet.
	old := 0
	for b := range 256 {
		raw := f.lo + b%(f.span-2*f.step)
		base := raw + oldShift(raw, 3, 3, f)
		if slices.ContainsFunc([]int{0, 1, 2}, func(i int) bool { o := base + i*f.step; return f.supLo <= o && o <= f.supHi }) {
			old++
		}
	}
	if old == 0 {
		t.Error("the old three-region rule never lands in the supernet band")
	}
}

// A main.tf that drifted from the model is rejected, never judged on a stale
// model.
func TestDriftIsRejected(t *testing.T) {
	text, _ := source(t)
	const loop, ownLoop = "for idx in range(local.region_total) :", "for idx in range(length(var.regions)) :"
	parts := strings.Split(text, loop)
	if len(parts) != 3 {
		t.Fatalf("main.tf has %d position loops, want 2", len(parts)-1)
	}
	for name, mutated := range map[string]string{
		"the shift removed":                      mutate(t, text, "cidr_base_old_shift = local.cidr_base_hits_overlay ? local.region_total : 0", "cidr_base_old_shift = 0"),
		"a pod base changed at one site":         mutate(t, text, `format("10.%d.0.0/16", 42 + idx)`, `format("10.%d.0.0/16", 44 + idx)`),
		"the free shift removed":                 mutate(t, text, "local.cidr_base_free_shifts[0])", "0)"),
		"a supernet band of [40, 45]":            mutate(t, text, "local.cidr_base_raw + s + idx * 10 <= 47)", "local.cidr_base_raw + s + idx * 10 <= 45)"),
		"bands sized by the group's own count":   mutate(t, text, "<= 42 + local.region_total - 1)", "<= 42 + length(var.regions) - 1)"),
		"a modulus of the group's own count":     mutate(t, text, "% (216 - (local.region_total - 1) * 10))", "% (216 - (length(var.regions) - 1) * 10))"),
		"both position loops on the own count":   mutate(t, text, loop, ownLoop),
		"the loop of the hit test on the own":    parts[0] + ownLoop + parts[1] + loop + parts[2],
		"the loop of the free shifts on the own": parts[0] + loop + parts[1] + ownLoop + parts[2],
	} {
		if _, err := parseFormula(mutated); err == nil {
			t.Errorf("%s: the parser accepted it", name)
		}
	}
}

// A pod supernet of two regions that no longer covers 10.43 fails the run: the
// merge check would refuse what the pack picks.
func TestASupernetThatMissesAPodRangeFails(t *testing.T) {
	text, _ := source(t)
	f, err := parseFormula(mutate(t, text, `local.region_total <= 2 ? "10.42.0.0/15"`, `local.region_total <= 2 ? "10.44.0.0/15"`))
	if err != nil {
		t.Fatal(err)
	}
	if check(f, io.Discard, io.Discard) == 0 {
		t.Error("a two-region pod supernet 10.44.0.0/15 passed the run")
	}
}

// A base chosen for the one region of this pack only hands a pair a refused or
// overflowing node range on exactly these bytes, by the width of its bands in
// regions and the position; the base chosen for every position on none.
//   - bands one region wide (the group's own count): position 0 lands on the
//     other region's pods 10.43 (10, 11, 226, 227) or services 10.97 (64, 65);
//   - bands two regions wide but the base still for position 0 only: position 0
//     is clean, position 1 lands on 10.42/10.43 (0, 1, 216, 217), on
//     10.96/10.97 (54, 55) or past the ceiling (206..215).
//
// tests/vpc_range_pair.tftest.hcl plans bytes 10, 11, 64, 65, 226, 227 at
// position 0 and 1, 54, 215 at position 1.
func TestABaseForTheOwnRegionsOnlyIsRefusedInAPair(t *testing.T) {
	_, f := source(t)
	refused := func(octet func(b int) int) []int {
		got := []int{}
		for b := range 256 {
			if o := octet(b); mergeRefused(o, 2, f) != "" || o > f.ceiling {
				got = append(got, b)
			}
		}
		return got
	}
	for _, c := range []struct {
		bands, pos int
		want       []int
	}{
		{1, 0, []int{10, 11, 64, 65, 226, 227}},
		{2, 0, []int{}},
		{2, 1, []int{0, 1, 54, 55, 206, 207, 208, 209, 210, 211, 212, 213, 214, 215, 216, 217}},
	} {
		got := refused(func(b int) int {
			_, _, octets := evaluate(b, c.bands, f, true, 1)
			return octets[0] + c.pos*f.step
		})
		if !slices.Equal(got, c.want) {
			t.Errorf("a base for position 0 only, bands %d wide, position %d of a pair: refused on %v, want %v", c.bands, c.pos, got, c.want)
		}
	}
	for pos := range 2 {
		if got := refused(func(b int) int { _, _, octets := evaluate(b, 2, f, true, 0); return octets[pos] }); len(got) != 0 {
			t.Errorf("a base for every position, position %d of a pair: still refused on %v", pos, got)
		}
	}
	for id, want := range map[string]int{"a1b2c3d400000009": 43, "a1b2c3d40000015a": 97} {
		if _, _, octets := evaluate(firstByte(id), 1, f, true, 0); octets[0] != want || !inBand(octets[0], 2, f) {
			t.Errorf("own-count bands put %s on 10.%d, want 10.%d inside the pair's bands", id, octets[0], want)
		}
	}
}

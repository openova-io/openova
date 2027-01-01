package providergroup

import (
	"slices"
	"testing"
)

// TestFold_IsVerifiedOnlyWhenEveryCloudIs: one cloud that was not verified, or
// whose verification did not run, leaves the whole wipe not verified, wherever
// it stands in the order, and what is left there is named.
func TestFold_IsVerifiedOnlyWhenEveryCloudIs(t *testing.T) {
	clean := Report{Provider: "first", TofuDestroyed: true, VerifiedZeroOrphans: true}
	notRun := Report{Provider: "second", TofuDestroyed: true, Errors: []string{"verification not run: no region"}}
	left := Report{Provider: "second", TofuDestroyed: true, ResidualOrphans: map[string][]string{"volumes": {"disk-1"}}}
	for name, tc := range map[string]struct {
		groups []Report
		want   bool
	}{
		"both verified":          {[]Report{clean, clean}, true},
		"the second did not run": {[]Report{clean, notRun}, false},
		"the first did not run":  {[]Report{notRun, clean}, false},
		"the second holds one":   {[]Report{clean, left}, false},
		"the first holds one":    {[]Report{left, clean}, false},
		"one cloud, not run":     {[]Report{notRun}, false},
		"no cloud at all":        {nil, false},
	} {
		f := Fold(tc.groups)
		if f.VerifiedZeroOrphans != tc.want {
			t.Errorf("%s: verified %t, want %t", name, f.VerifiedZeroOrphans, tc.want)
		}
		for _, g := range tc.groups {
			if !slices.Equal(f.ResidualOrphans["volumes"], g.ResidualOrphans["volumes"]) && g.ResidualOrphans != nil {
				t.Errorf("%s: left %v, want what %s names", name, f.ResidualOrphans, g.Provider)
			}
			if len(g.Errors) > 0 && !slices.Equal(f.Errors, g.Errors) {
				t.Errorf("%s: errors %v, want %v", name, f.Errors, g.Errors)
			}
		}
	}
}

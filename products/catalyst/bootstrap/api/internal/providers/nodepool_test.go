package providers

import (
	"regexp"
	"strings"
	"testing"
)

func TestNodePoolLimitsAcceptsFlavor(t *testing.T) {
	dotted := regexp.MustCompile(`^[a-z]+\.[a-z]+$`)
	for _, c := range []struct {
		name   string
		limits NodePoolLimits
		flavor string
		want   bool
	}{
		{"listed", NodePoolLimits{Flavors: []string{"small", "medium"}}, "medium", true},
		{"not listed", NodePoolLimits{Flavors: []string{"small", "medium"}}, "large", false},
		// The list, when set, is the whole offer: the pattern is not asked.
		{"list wins over the pattern", NodePoolLimits{Flavors: []string{"small"}, FlavorPattern: dotted}, "a.b", false},
		{"matches the pattern", NodePoolLimits{FlavorPattern: dotted}, "a.b", true},
		{"misses the pattern", NodePoolLimits{FlavorPattern: dotted}, "ab", false},
		{"as long as the definition admits", NodePoolLimits{FlavorPattern: dotted}, "a." + strings.Repeat("b", MaxNodePoolFlavorLength-2), true},
		{"longer than the definition admits", NodePoolLimits{FlavorPattern: dotted}, "a." + strings.Repeat("b", MaxNodePoolFlavorLength-1), false},
		{"neither list nor pattern", NodePoolLimits{}, "small", false},
	} {
		if got := c.limits.AcceptsFlavor(c.flavor); got != c.want {
			t.Errorf("%s: AcceptsFlavor(%q) = %v, want %v", c.name, c.flavor, got, c.want)
		}
	}
}

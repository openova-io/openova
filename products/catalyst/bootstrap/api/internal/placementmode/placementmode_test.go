package placementmode

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestAmong(t *testing.T) {
	all := []string{Singleton, ActiveHotStandby, ActiveActive}
	standby := Choice{Supported: all, MultiRegion: ActiveHotStandby, SingleRegion: Singleton}
	multi := func(c Choice) Choice { c.Multi = true; return c }
	asked := func(c Choice, mode string) Choice { c.Requested = mode; return c }
	cases := []struct {
		name    string
		choice  Choice
		allowed []string
		want    string
		code    string
	}{
		{"several regions take their default", multi(standby), all, ActiveHotStandby, ""},
		{"one region takes its default", standby, all, Singleton, ""},
		{"a default that is not allowed gives way to singleton", multi(standby), []string{Singleton}, Singleton, ""},
		{"no default, no singleton: an allowed mode in several regions", multi(Choice{}), []string{ActiveActive}, ActiveActive, ""},
		{"an allowed mode that is not supported is not taken", multi(Choice{Supported: []string{ActivePassive}}), []string{ActiveActive}, "", CodeNotAllowed},
		{"no mode fits one region", Choice{SingleRegion: Singleton}, []string{ActiveActive}, "", CodeNotAllowed},
		{"no declaration is a singleton", multi(Choice{}), []string{Singleton}, Singleton, ""},
		{"a requested mode is kept", asked(standby, ActiveActive), all, ActiveActive, ""},
		{"the console's spelling is understood", asked(standby, "active-hotstandby"), all, ActiveHotStandby, ""},
		{"the console's single-region is singleton", asked(multi(standby), "single-region"), all, Singleton, ""},
		{"a requested mode that is not supported is refused", asked(Choice{Supported: []string{Singleton}}, ActiveActive), all, "", CodeInvalidTopology},
		{"a requested mode that is no mode is refused", asked(Choice{}, "everywhere"), all, "", CodeInvalidTopology},
		{"a requested mode that is not allowed is refused, not replaced", asked(multi(standby), ActiveActive), []string{Singleton}, "", CodeNotAllowed},
	}
	for _, c := range cases {
		got, rej := c.choice.Among("bp-example", c.allowed)
		if c.code != "" {
			if rej == nil || rej.Code != c.code {
				t.Errorf("%s: got %q, refusal %+v, want refusal %s", c.name, got, rej, c.code)
			}
			continue
		}
		if rej != nil || got != c.want {
			t.Errorf("%s: got %q, refusal %+v, want %q", c.name, got, rej, c.want)
		}
	}
}

func TestCheckNamesTheBlueprintAndItsModes(t *testing.T) {
	rej := Check("bp-example", ActivePassive, []string{Singleton})
	if rej == nil || rej.Status != http.StatusUnprocessableEntity || rej.Code != CodeNotAllowed ||
		!strings.Contains(rej.Message, "bp-example") || !strings.Contains(rej.Message, "placementSchema.modes: singleton") {
		t.Fatalf("refusal %+v", rej)
	}
	if rej := Check("bp-example", "", []string{Singleton}); rej != nil {
		t.Fatalf("an empty mode was checked: %+v", rej)
	}
}

func TestAllowed(t *testing.T) {
	declared := map[string]any{"spec": map[string]any{"placementSchema": map[string]any{
		"modes": []any{"single-region", "singleton", "active-hotstandby"}}}}
	if got := Allowed(declared); !reflect.DeepEqual(got, []string{Singleton, ActiveHotStandby}) {
		t.Errorf("declared modes: %v", got)
	}
	if got := Allowed(map[string]any{}); !reflect.DeepEqual(got, []string{Singleton}) {
		t.Errorf("no declaration: %v, want singleton only", got)
	}
}

// Only a refusal of the Blueprint itself is for good; what may resolve later
// (an Environment that is not there yet) is sent again.
func TestFinal(t *testing.T) {
	for code, want := range map[string]bool{CodeNotAllowed: true, CodeInvalidTopology: true, "unknown-environment": false, "": false} {
		if Final(code) != want {
			t.Errorf("Final(%q) = %v, want %v", code, !want, want)
		}
	}
}

// A backing singleton runs in the first of its consumer's regions; regions the
// caller named himself are never cut (Refs #7067).
func TestRegions(t *testing.T) {
	two := []string{"r-a", "r-b"}
	if got := (Choice{Follows: true}).Regions(Singleton, two); !reflect.DeepEqual(got, two[:1]) {
		t.Errorf("backing singleton: %v", got)
	}
	if got := (Choice{Follows: true}).Regions(ActiveHotStandby, two); len(got) != 2 {
		t.Errorf("backing standby: %v", got)
	}
	if got := (Choice{}).Regions(Singleton, two); len(got) != 2 {
		t.Errorf("named regions: %v", got)
	}
}

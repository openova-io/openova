package release

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/holdkeys"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// The step itself refuses while the hold stands, whoever made its Job: nothing
// is written, no cloud is asked and the parent is not called.
func TestReleaseRefusesWhileTheHoldStands(t *testing.T) {
	now := *newFixture(t, "minted").own.clock
	at := func(h int) string { return now.Add(time.Duration(h) * time.Hour).Format(time.RFC3339) }
	hold := func(start, until, hours string) map[string]string {
		return map[string]string{holdkeys.Started: start, holdkeys.Until: until, holdkeys.Hours: hours}
	}
	for _, c := range []struct {
		name      string
		asked     string
		status    map[string]string
		refused   string // "" = the step runs
		transient bool
	}{
		{name: "no hours and no record"},
		{name: "0 hours and no record", asked: "0"},
		{name: "the hold stands", asked: "6", status: hold(at(-1), at(5), "6"), refused: "stands until " + at(5), transient: true},
		{name: "the hold stands and the hours are gone from the variables", status: hold(at(-1), at(5), "6"), refused: "stands until", transient: true},
		{name: "the hold is over", asked: "6", status: hold(at(-6), at(0), "6")},
		{name: "hours asked for and no record", asked: "6", refused: "records no hold"},
		{name: "hours nobody can read and no record", asked: "soon", refused: "records no hold"},
		{name: "a record nobody can read", asked: "6", status: hold("x", at(-1), "6"), refused: "cannot be read"},
		{name: "a start ahead of the clock and no pivot's end", asked: "6", status: hold(at(3), at(9), "6"), refused: "cannot be read"},
		{name: "a lost start counts from the pivot", asked: "6", status: map[string]string{holdkeys.Started: "x", holdkeys.Until: "x", holdkeys.Hours: "6", holdkeys.PivotEnded: at(-1)}, refused: "stands until " + at(5), transient: true},
		{name: "a damaged end of the pivot does not end a healthy hold", asked: "6", status: map[string]string{holdkeys.Started: at(-1), holdkeys.Until: at(5), holdkeys.Hours: "6", holdkeys.PivotEnded: "2020-01-01T00:00:00Z"}, refused: "stands until", transient: true},
		{name: "a start damaged into the far past does not end the hold", asked: "6", status: map[string]string{holdkeys.Started: "2020-01-01T00:00:00Z", holdkeys.Until: at(5), holdkeys.Hours: "6", holdkeys.PivotEnded: at(-1)}, refused: "stands until " + at(5), transient: true},
		{name: "a lost end without hours is the longest", asked: "6", status: hold(at(-23), "x", "x"), refused: "stands until " + at(1), transient: true},
		{name: "an end beyond the longest hold is cut, as the engine cuts it", asked: "6", status: hold(at(-24), at(900), "6")},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, "minted")
			if c.asked != "" {
				f.own.cms["flux-system/sovereign-variables"][upstream.ParentReleaseAfterHoursKey] = c.asked
			}
			maps.Copy(f.status(), c.status)
			before := maps.Clone(f.status())
			_, err := run(context.Background(), f.cfg, f.d)
			if c.refused == "" {
				if err != nil || f.calls != 1 {
					t.Fatalf("err %v, parent calls %d; want a whole run", err, f.calls)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.refused) || strings.Contains(err.Error(), "\n") || errors.Is(err, ops.ErrTransient) != c.transient {
				t.Fatalf("err %v, want one line with %q, transient %v", err, c.refused, c.transient)
			}
			if !maps.Equal(f.status(), before) || f.calls != 0 || len(f.identity.calls) != 0 || len(*f.log) != 0 {
				t.Fatalf("a refused step did something: parent calls %d, cloud calls %v, writes %v, status %v", f.calls, f.identity.calls, *f.log, f.status())
			}
		})
	}
}

// Variables that are absent do not mean that no hours were asked for.
func TestReleaseRefusesWithoutTheVariables(t *testing.T) {
	f := newFixture(t, "minted")
	delete(f.own.cms, "flux-system/sovereign-variables")
	before := maps.Clone(f.status())
	if _, err := run(context.Background(), f.cfg, f.d); err == nil || !strings.Contains(err.Error(), "the hours before the parent lets go cannot be read") {
		t.Fatalf("err %v", err)
	}
	if !maps.Equal(f.status(), before) || f.calls != 0 {
		t.Fatalf("a refused step did something: parent calls %d, status %v", f.calls, f.status())
	}
}

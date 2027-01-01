package transition

import (
	"reflect"
	"testing"
)

func TestCarry(t *testing.T) {
	const m, n = "acme/wp", "acme/other"
	old := StandbyGap{Member: m, Writer: "a", Peer: "b", ReleasedAt: "2026-12-01T00:00:00Z"}
	late := StandbyGap{Member: m, Writer: "a", Peer: "b", ReleasedAt: "2026-12-01T09:00:00Z"}
	prom := StandbyGap{Member: m, Writer: "a", Peer: "b", PromotedIn: "b", PromotedAt: "2026-11-01T00:00:00Z"}
	other := StandbyGap{Member: n, Writer: "a", Peer: "b", ReleasedAt: "2026-10-01T00:00:00Z"}
	for name, c := range map[string]struct {
		own, former, want LeaseFile
		changed           bool
	}{
		"nothing on either": {},
		"the gap goes along, not the one of another member": {
			former:  LeaseFile{Gaps: map[string]StandbyGap{m: old, n: other}},
			want:    LeaseFile{Gaps: map[string]StandbyGap{m: old}, Moves: map[string]int{m: 1}},
			changed: true,
		},
		"a later beginning gives way, and what others have stays": {
			own:     LeaseFile{Gaps: map[string]StandbyGap{m: late, n: other}},
			former:  LeaseFile{Gaps: map[string]StandbyGap{m: old}},
			want:    LeaseFile{Gaps: map[string]StandbyGap{m: old, n: other}, Moves: map[string]int{m: 1}},
			changed: true,
		},
		"a gap closed there is closed here": {
			own:     LeaseFile{Gaps: map[string]StandbyGap{m: old}},
			former:  LeaseFile{Moves: map[string]int{m: 1}},
			want:    LeaseFile{Gaps: map[string]StandbyGap{}, Moves: map[string]int{m: 2}},
			changed: true,
		},
		"a promotion goes along once": {
			own:     LeaseFile{Promotions: []StandbyGap{prom}},
			former:  LeaseFile{Promotions: []StandbyGap{prom}, Moves: map[string]int{m: 1}},
			want:    LeaseFile{Promotions: []StandbyGap{prom}, Moves: map[string]int{m: 2}},
			changed: true,
		},
		"a promotion comes along": {
			former:  LeaseFile{Promotions: []StandbyGap{other, prom}},
			want:    LeaseFile{Promotions: []StandbyGap{prom}, Moves: map[string]int{m: 1}},
			changed: true,
		},
		"this file is the later one": {
			own:    LeaseFile{Gaps: map[string]StandbyGap{m: late}, Moves: map[string]int{m: 1}},
			former: LeaseFile{Gaps: map[string]StandbyGap{m: old}},
			want:   LeaseFile{Gaps: map[string]StandbyGap{m: late}, Moves: map[string]int{m: 1}},
		},
		"the former file never held anything": {
			own:  LeaseFile{Gaps: map[string]StandbyGap{m: late}},
			want: LeaseFile{Gaps: map[string]StandbyGap{m: late}},
		},
	} {
		before, _ := c.own.Marshal()
		got, changed := c.own.Carry(m, c.former)
		if changed != c.changed || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v changed=%t, want %+v changed=%t", name, got, changed, c.want, c.changed)
		}
		if after, _ := c.own.Marshal(); string(after) != string(before) {
			t.Errorf("%s: the lease as read was changed", name)
		}
		if again, changed := got.Carry(m, c.former); changed || !reflect.DeepEqual(again, got) {
			t.Errorf("%s: carried a second time", name)
		}
	}
}

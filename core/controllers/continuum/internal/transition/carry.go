package transition

import (
	"maps"
	"slices"
)

// A group's lease file is named after its members, so a group that gets or
// loses one has another file. What is said there of one member (its open gap,
// its promotions) is true of that member and not of the group: it goes along,
// or a gap would seem to begin when the group changed.
//
// The files of former groups stay where they are, and a group can become again
// what it was. LeaseFile.Moves tells which of two files is the later one for a
// member: each time its records go along, its number there is one higher.

// records reports whether the file says anything of member that has to go along
// with it. A file its records once went to does, also when nothing is left of
// them: that a gap is closed goes along too.
func (l LeaseFile) records(member string) bool {
	if _, open := l.Gaps[member]; open || l.Moves[member] > 0 {
		return true
	}
	return slices.ContainsFunc(l.Promotions, func(p StandbyGap) bool { return p.Member == member })
}

// Carry is l with what former, the lease file of the group member was in
// before, says of member. changed is false when former says nothing, or when l
// is already the later one of the two. Otherwise the former file wins whole for
// the open gap: one that was closed there does not come back out of l. A
// promotion is never dropped.
func (l LeaseFile) Carry(member string, former LeaseFile) (next LeaseFile, changed bool) {
	if !former.records(member) || l.Moves[member] > former.Moves[member] {
		return l, false
	}
	l.Gaps, l.Moves, l.Promotions = maps.Clone(l.Gaps), maps.Clone(l.Moves), slices.Clone(l.Promotions)
	delete(l.Gaps, member)
	if gap, open := former.Gaps[member]; open {
		if l.Gaps == nil {
			l.Gaps = map[string]StandbyGap{}
		}
		l.Gaps[member] = gap
	}
	for _, p := range former.Promotions {
		if p.Member == member && !slices.Contains(l.Promotions, p) {
			l.Promotions = append(l.Promotions, p)
		}
	}
	if l.Moves == nil {
		l.Moves = map[string]int{}
	}
	l.Moves[member] = former.Moves[member] + 1
	return l, true
}

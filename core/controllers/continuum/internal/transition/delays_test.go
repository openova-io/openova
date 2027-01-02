package transition

import (
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// delays is how much later than world.apply the world follows Git, in ticks of
// 10 seconds, each a random number up to the value given.
type delays struct {
	name string
	// flux: a region applies the files of so long ago, also those of a commit
	// that Git has superseded by then. promotion: the replay before a promotion
	// with a token ends. unknown: a region that answers again does not show yet
	// whether its databases run a primary.
	flux, promotion, unknown int
	// replay: a region whose Flux stood still applies every file it missed, one
	// after the other. Flux itself goes to the newest one, so the random orders do
	// without it: a region that applies a file, an older one and the first again
	// looks up to date in between, and no state tells that it is not.
	replay bool
	// restart: the controller starts anew. noCommit, noRecord: the commit, or the
	// whole outcome, of an evaluation does not reach Git. Each is the part of the
	// ticks in which it happens.
	restart, noCommit, noRecord float64
	// noToken: the part of the demotions that is interrupted, as world.interrupt,
	// fewer in a row than Continuum issues again: after that many it stops and
	// says so. Only a primary that was seen to run is interrupted: one that ran
	// and was demoted without a token while nobody saw it leaves no trace.
	noToken float64
	// fenced: there is a writer lease, and with it the register of the right to
	// confirm alone (right.go).
	fenced bool
	// inside: a region answers again inside a tick, after the look at the regions
	// and before the commit, which is then asked for once more (Silent).
	inside bool
}

var everyDelay = []delays{
	{name: "none"},
	{name: "flux", flux: 4},
	{name: "promotion", promotion: 6},
	{name: "unknown", unknown: 3},
	{name: "restarts", restart: .1, noCommit: .15, noRecord: .1},
	{name: "interrupted", flux: 4, noToken: .2},
	{name: "all", flux: 3, promotion: 4, unknown: 3, restart: .03, noCommit: .03, noRecord: .03, noToken: .05},
	{name: "right", fenced: true},
	{name: "right, flux", fenced: true, flux: 4},
	{name: "right, all", fenced: true, flux: 3, promotion: 4, unknown: 3, restart: .03, noCommit: .03, noRecord: .03, noToken: .05},
	{name: "inside", inside: true},
	{name: "right, all, inside", inside: true, fenced: true, flux: 3, promotion: 4, unknown: 3, restart: .03, noCommit: .03, noRecord: .03, noToken: .05},
}

// written is one writer's time and the rows it has acknowledged in it, a history
// the rows of a database in the order of its writers.
type (
	written struct{ writer, rows int }
	history []written
)

// follows reports that h is a beginning of o: only then a standby can stream.
// PostgreSQL refuses a primary that lacks rows the standby has.
func (h history) follows(o history) bool {
	n := len(h) - 1
	return n < 0 || len(o) > n && slices.Equal(h[:n], o[:n]) && h[n].writer == o[n].writer && h[n].rows <= o[n].rows
}

// delayed is the world with delays. It differs from world.apply also in what a
// database shows: Primary is what the spec says, RunningPrimary what runs.
type delayed struct {
	*world
	delays
	rnd      *rand.Rand
	git      map[string][]map[string]FileView // region → member → file, of each tick
	at, lag  map[string]int                   // region → the tick its Flux applied, and how late it is
	frozen   map[string]bool                  // region → its Flux applies nothing new
	apart    map[string]bool                  // region → it runs on while it does not answer
	coming   map[string]bool                  // region → it answers again inside the next tick
	returned map[string]bool                  // the regions that did so in this tick
	hidden   map[string]int                   // region → ticks in which RunningPrimary is Unknown
	pending  map[string]int                   // member@region → ticks until its promotion with a token ends
	rows     map[string]map[string]history    // member → region → its rows
	missed   map[string]int                   // member → its demotions in a row without a token
	shown    map[string]bool                  // member@region → the last view showed that it runs
	demoted  map[string]history               // token → the rows it stands for
	writers  int
	total    map[string]map[int]int // member → writer → the rows it acknowledged
	regionOf map[int]string         // writer → its region
	given    map[int]bool           // writers whose rows the policy gave up: their region was lost
	right    map[string]string      // member → the regions its register names
	taken    map[string]time.Time   // member → when that was written
	covered  map[string]time.Time   // member → both regions have had every write since
	bad      []string
}

// rights does with res what the controller does with it where there is a writer
// lease: nothing is written whose right cannot be had.
func (x *delayed) rights(g Group, rec *Record, v View, p Policy, res Result) Result {
	stop := func(why string) Result { return PlanBlocked(g, rec, v, p, why) }
	for _, m := range g.Members {
		if cm := Adopt(m, v, x.right[m.Key()], ""); cm != nil && Ruled(m, v) && !rec.InFlight() {
			out := stop(cm.Reason)
			out.Commit = cm
			return out
		}
	}
	for _, m := range g.Members {
		k := m.Key()
		writer, standby, ok := Covered(m, v)
		switch {
		case !ok || rec.InFlight() || res.Record.InFlight() || res.Commit != nil:
			delete(x.covered, k)
		case x.covered[k].IsZero():
			x.covered[k] = v.Now
		case Lasted(x.covered[k], v.Now) && v.Now.Sub(x.taken[k]) >= p.RegionLoss:
			x.right[k] = writer + "+" + standby
		}
	}
	take := func(res Result) string {
		needs := RightNeeds(g, rec, v, res)
		for _, n := range needs {
			holds := x.right[n.Member.Key()]
			if why := n.Refused(holds); why != "" && (holds != "" || Ruled(n.Member, v)) {
				return why
			}
			if n.Returns(holds) && v.Now.Sub(x.taken[n.Member.Key()]) < p.RegionLoss {
				return "the right was taken a moment ago"
			}
		}
		for _, n := range needs {
			if k := n.Member.Key(); !n.Has(x.right[k]) && (x.right[k] != "" || Ruled(n.Member, v)) {
				x.right[k], x.taken[k] = n.Region, v.Now
			}
		}
		return ""
	}
	why := take(res)
	if why == "" {
		return res
	}
	out := stop(why)
	if take(out) != "" {
		out.Commit = nil
	}
	return out
}

func (x *delayed) flux() {
	for _, r := range x.regions {
		now := map[string]FileView{}
		for k := range x.files {
			now[k] = x.files[k][r]
		}
		x.git[r] = append(x.git[r], now)
		if !x.down[r].IsZero() && !x.apart[r] || x.frozen[r] {
			continue
		}
		if x.delays.flux > 0 && x.rnd.Intn(4) == 0 {
			x.lag[r] = x.rnd.Intn(x.delays.flux + 1)
		}
		for to := len(x.git[r]) - 1 - x.lag[r]; x.at[r] < to; {
			x.at[r]++
			if x.replay && !maps.Equal(x.git[r][x.at[r]], x.git[r][x.at[r]-1]) {
				break
			}
		}
	}
}

// databases is one tick of CloudNativePG in every region that runs.
func (x *delayed) databases() {
	for _, k := range slices.Sorted(maps.Keys(x.live)) {
		before := maps.Clone(x.rows[k])
		for _, r := range x.regions {
			if x.down[r].IsZero() || x.apart[r] {
				x.database(k, r)
			}
		}
		for _, r := range x.regions {
			ms := x.live[k][r]
			if !x.down[r].IsZero() && !x.apart[r] {
				continue
			}
			if h := x.rows[k][r]; ms.DB.RunningPrimary == True {
				h = slices.Clone(h)
				h[len(h)-1].rows++
				x.rows[k][r], x.total[k][h[len(h)-1].writer] = h, h[len(h)-1].rows
				continue
			}
			p := ms.AppliedPrimary // the standby has the rows of the tick before
			if p != r && x.down[r].IsZero() && x.down[p].IsZero() && x.rows[k][r].follows(before[p]) {
				x.rows[k][r] = before[p]
			}
		}
	}
}

func (x *delayed) database(k, r string) {
	ms, f, id := x.live[k][r], x.git[r][x.at[r]][k].Fields, k+"@"+r
	runs := ms.DB.RunningPrimary == True
	ms.AppliedPrimary, ms.DB.Primary = f.Primary, f.Primary == r
	switch {
	case f.Primary != r && runs:
		ms.DB.RunningPrimary = False
		tok := ""
		if x.missed[k]++; x.rnd.Float64() >= x.noToken || !x.shown[id] || x.missed[k] >= ReissueAttempts {
			x.missed[k] = 0
			x.demotions++
			tok = fmt.Sprintf("tok-%s-%d", r, x.demotions)
			ms.DB.DemotionToken, x.demoted[tok] = tok, x.rows[k][r]
		}
		if x.writer[k] == r {
			x.newest[k] = tok
		}
	case f.Primary != r:
		delete(x.pending, id)
	case runs:
		if f.PromotionToken != "" {
			ms.DB.LastPromotionToken = f.PromotionToken
		}
	default:
		if tok := f.PromotionToken; tok != "" {
			if tok != x.newest[k] {
				return // older than the newest demotion: refused for good
			}
			if _, ok := x.pending[id]; !ok {
				x.pending[id] = x.rnd.Intn(x.promotion + 1)
			}
			if x.pending[id] > 0 {
				x.pending[id]--
				return
			}
			x.rows[k][r] = x.demoted[tok]
		}
		delete(x.pending, id)
		ms.DB.RunningPrimary, ms.DB.LastPromotionToken, ms.DB.DemotionToken = True, f.PromotionToken, ""
		// A region that applies an older file beside the new primary, which runs,
		// writes for a moment and is not the last writer by that: the token that
		// counts is still the one of the new primary.
		if !slices.ContainsFunc(x.regions, func(q string) bool {
			return q != r && x.down[q].IsZero() && x.files[k][q].Fields.Primary == q && x.live[k][q].DB.RunningPrimary == True
		}) {
			x.writer[k], x.newest[k] = r, ""
		}
		x.begins(k, r)
	}
}

func (x *delayed) begins(k, r string) {
	x.writers++
	x.rows[k][r] = append(slices.Clone(x.rows[k][r]), written{writer: x.writers})
	x.regionOf[x.writers] = r
	// A region that answers again and applies an older file writes until its Flux
	// has the newest one. Where another region was promoted as after a loss by
	// then, or runs, these rows are given up: that is the documented limit.
	for q, f := range x.files[k] {
		if q != r && f.Fields.Primary == q && (f.Fields.PromotionToken == "" || x.live[k][q].DB.RunningPrimary == True) {
			x.given[x.writers] = true
		}
	}
}

func (x *delayed) see(born time.Time) View {
	v := x.view()
	for r, rv := range v.Regions {
		if !rv.Reachable && rv.LastSeen.Before(born) {
			rv.LastSeen = born // a controller that started anew counts from its start
			v.Regions[r] = rv
		}
		if rv.Reachable && x.hidden[r] > 0 {
			for k, ms := range rv.Members {
				ms.DB.RunningPrimary = Unknown
				rv.Members[k] = ms
			}
		}
		for k, ms := range rv.Members {
			x.shown[k+"@"+r] = rv.Reachable && ms.DB.RunningPrimary == True
		}
	}
	return v
}

// put commits c and judges it: a promotion carries no token that is older than
// the newest demotion, and the primary in the file of a region that answers is
// changed only when the change before has been applied there.
// It carries the newest token that rec holds, and no two files of a member name
// each its own region.
// answers ends the silence of region r.
func (x *delayed) answers(r string) {
	delete(x.down, r)
	delete(x.coming, r)
	x.apart[r] = false
	if x.unknown > 0 {
		x.hidden[r] = x.rnd.Intn(x.unknown + 1)
	}
}

func (x *delayed) put(tick int, rec *Record, c Commit) {
	k, r := c.Member, c.Region
	f, ms := x.files[k][r].Fields, x.live[k][r]
	number := func(tok string) int {
		n, err := strconv.Atoi(tok[strings.LastIndex(tok, "-")+1:])
		if err != nil {
			x.t.Fatal(tok, err)
		}
		return n
	}
	// This commit was decided while a region that returned in this tick was silent.
	if x.down[r].IsZero() && !x.returned[r] && c.Fields.Primary != f.Primary && ms.AppliedPrimary != f.Primary {
		x.bad = append(x.bad, fmt.Sprintf("tick %d: %s in %s is to name %s while Flux there has not applied %s", tick, c.App, r, c.Fields.Primary, f.Primary))
	}
	if c.Fields.Primary == r && rec.InFlight() {
		for q, other := range x.files[k] {
			if q != r && other.Fields.Primary == q {
				x.bad = append(x.bad, fmt.Sprintf("%stick %d: the files of %s name %s and %s, each in its own", oneWriter, tick, c.App, q, r))
			}
		}
		for _, tok := range []string{rec.Tokens[k], rec.HandOver[k], rec.LastWriters[k].Token} {
			if had := c.Fields.PromotionToken; tok != "" && (had == "" || number(tok) > number(had)) {
				x.bad = append(x.bad, fmt.Sprintf("%stick %d: %s is named in %s with %q, and the record has %s", newestToken, tick, c.App, r, had, tok))
			}
		}
	}
	if c.Fields.Primary == r && f.Primary != r {
		tok, newest := c.Fields.PromotionToken, x.newest[k]
		if tok != "" && newest != "" && number(tok) < number(newest) && x.down[x.writer[k]].IsZero() {
			x.bad = append(x.bad, fmt.Sprintf("tick %d: %s is named in %s with %s, and %s is newer", tick, c.App, r, tok, newest))
		}
		for lost, since := range x.down {
			if tok != "" || x.now.Sub(since) <= policy.RegionLoss {
				continue
			}
			for w := range x.total[k] {
				if x.regionOf[w] == lost {
					x.given[w] = true
				}
			}
		}
	}
	x.commit(c)
}

// runDelayed plays the order as order.run does, with delays, until the group has
// rested. It says what order.run says and, for two regions, which rows are gone
// that no lost region had alone. With three regions the one that is promoted
// after a loss can lack rows that another one has: that choice is not this test's.
func (o order) runDelayed(t *testing.T, d delays, seed int64) []string {
	begin := "a"
	if o.moved {
		begin = "b"
	}
	members := []Member{wp(o.regions...), db(o.regions...)}
	if o.three {
		members = append(members, Member{Name: "dr-crm", Namespace: "acme", App: "crm", Stateful: true, Regions: o.regions, DependsOn: []string{"dr-wp"}})
	}
	w, g := groupWith(t, o.plain, begin, members, o.regions...)
	w.collect = true
	x := &delayed{world: w, delays: d, rnd: rand.New(rand.NewSource(seed)), //nolint:gosec // a fixed list of test cases, no secret
		git: map[string][]map[string]FileView{}, at: map[string]int{}, lag: map[string]int{}, frozen: map[string]bool{}, apart: map[string]bool{},
		coming: map[string]bool{}, hidden: map[string]int{}, pending: map[string]int{}, rows: map[string]map[string]history{}, missed: map[string]int{}, shown: map[string]bool{}, demoted: map[string]history{},
		total: map[string]map[int]int{}, regionOf: map[int]string{}, given: map[int]bool{},
		right: map[string]string{}, taken: map[string]time.Time{}, covered: map[string]time.Time{}}
	for k := range w.files {
		x.rows[k], x.total[k] = map[string]history{}, map[int]int{}
		x.begins(k, begin)
	}
	p := policy
	p.AutoPromoteOnRegionLoss, p.Fenced = true, d.fenced
	s := &gapRun{}
	w.setDesired("a")
	quiet, n, rest := false, 0, 0
	var born time.Time
	calm := !slices.ContainsFunc(o.evs, func(e event) bool { return e.kind == "down" })
	tick := func() {
		n++
		if !quiet && x.rnd.Float64() < d.restart {
			s.restart(w)
			born = w.now
		}
		v := x.see(born)
		res := Plan(g, s.rec, v, p)
		if d.fenced {
			res = x.rights(g, s.rec, v, p, res)
		}
		if quiet || x.rnd.Float64() >= d.noRecord {
			if res.Record != nil {
				s.rec = res.Record
			}
			for _, r := range o.regions {
				if o.reboot && w.down[r].IsZero() {
					w.reboot[r] = &RebootStatus{Agent: true, Holdable: true}
					if h := HoldOf(res.Outcome, s.rec, r, DefaultRebootWait, w.now); h != nil && h.Held {
						w.reboot[r] = held("continuum-" + r)
					}
				}
			}
			s.gaps, s.promotions, _ = NextGaps(s.gaps, s.promotions, g, s.rec, v, res.Commit)
			x.returned = maps.Clone(x.coming)
			for _, r := range o.regions {
				if x.coming[r] {
					x.answers(r)
				}
			}
			answers := func(r string) bool { return x.returned[r] }
			if slices.ContainsFunc(Silent(g, res.Commit, v), answers) {
				res.Commit = nil
			}
			if res.Commit != nil && (x.rnd.Float64() >= d.noCommit || quiet) {
				x.put(n, res.Record, *res.Commit)
			}
		}
		x.flux()
		x.databases()
		for _, m := range g.Members {
			runs := 0
			for _, r := range o.regions {
				if w.live[m.Key()][r].DB.RunningPrimary == True {
					runs++
				}
			}
			if calm && runs > 1 {
				x.bad = append(x.bad, fmt.Sprintf("%stick %d: %s runs a primary in %d regions, and none was ever silent", oneWriter, n, m.App, runs))
			}
		}
		for r := range x.hidden {
			x.hidden[r]--
		}
		w.now = w.now.Add(10 * time.Second)
		if rest++; res.Commit != nil || res.Outcome != OutcomeConverged {
			rest = 0
		}
	}
	if o.moved {
		for range 60 {
			tick()
		}
	}
	desired, at := "a", 0
	for _, e := range o.evs {
		for ; at < e.at; at++ {
			tick()
		}
		switch e.kind {
		case "desire":
			desired = e.region
			w.setDesired(e.region)
		case "down":
			w.down[e.region] = w.now.Add(-10 * time.Second)
			x.apart[e.region] = x.rnd.Intn(2) == 0
			delete(x.coming, e.region)
		case "up":
			if x.coming[e.region] = d.inside; !d.inside {
				x.answers(e.region)
			}
		case "late":
			x.frozen[e.region] = true
		case "ontime":
			delete(x.frozen, e.region)
		default:
			t.Fatalf("runDelayed knows no %q", e.kind)
		}
	}
	quiet, rest = true, 0
	// Longer than every delay: nothing is on its way any more.
	for i := 0; i < 400 && rest < 15; i++ {
		tick()
	}
	bad := append(x.bad, w.unsafe...)
	for _, m := range g.Members {
		k := m.Key()
		var in []string
		for _, r := range o.regions {
			if w.live[k][r].DB.RunningPrimary == True {
				in = append(in, r)
			}
		}
		if len(in) != 1 || in[0] != desired {
			bad = append(bad, fmt.Sprintf("%s%s runs a primary in %v, not in %s", aWriter, m.App, in, desired))
			continue
		}
		for wr, rows := range x.total[k] {
			i := slices.IndexFunc(x.rows[k][desired], func(h written) bool { return h.writer == wr })
			if len(o.regions) == 2 && !x.given[wr] && (i < 0 || x.rows[k][desired][i].rows != rows) {
				bad = append(bad, fmt.Sprintf("%s in %s lacks rows that %s acknowledged", m.App, desired, x.regionOf[wr]))
			}
		}
	}
	if len(bad) > 0 {
		res := Plan(g, s.rec, x.see(born), p)
		bad = append(bad, fmt.Sprintf("%s: %s", res.Outcome, res.Message), commitsString(w.commits))
	}
	return bad
}

// calmOrder changes the Primary two to seven times; every region answers.
func calmOrder(rnd *rand.Rand, regions []string) order {
	o := order{regions: regions, plain: rnd.Intn(2) == 0, moved: rnd.Intn(2) == 0, three: rnd.Intn(3) == 0, reboot: rnd.Intn(2) == 0}
	at := 1
	for range 2 + rnd.Intn(6) {
		o.evs = append(o.evs, event{at, "desire", regions[rnd.Intn(len(regions))]})
		at += 1 + rnd.Intn(18)
	}
	return o
}

// delayedOrders plays n orders from seed on.
func delayedOrders(t *testing.T, next func(*rand.Rand, []string) order, regions []string, d delays, seed int64, n int) {
	t.Helper()
	rnd := rand.New(rand.NewSource(seed)) //nolint:gosec // a fixed list of test cases, no secret
	failed, first := 0, ""
	for i := range n {
		o := next(rnd, regions)
		if bad := o.runDelayed(t, d, seed+int64(i)); len(bad) > 0 {
			if failed++; first == "" {
				first = fmt.Sprintf("order %d: %s\n%s", i, o, strings.Join(bad, "\n"))
			}
		}
	}
	if failed > 0 {
		t.Errorf("%d of %d orders fail; %s", failed, n, first)
	}
}

// In every order, with every delay: one region writes in the end, no promotion
// beside a primary that answers or without the token of a region that answers,
// none with an older token than the newest, and no row is lost with two regions.
func TestDelays_RandomOrders(t *testing.T) {
	for _, regions := range [][]string{{"a", "b"}, {"a", "b", "c"}} {
		for _, d := range everyDelay {
			t.Run(strings.Join(regions, "")+" "+d.name, func(t *testing.T) {
				t.Parallel()
				delayedOrders(t, randomOrder, regions, d, delaySeed, delayOrders*(len(regions)-1))
			})
		}
	}
}

// Orders that failed once, each of them for a reason of its own.
func TestDelays_KeptOrders(t *testing.T) {
	for _, tc := range []struct {
		why   string
		delay delays
		seed  int64
		order string // regions|plain moved three|tick:kind-region ...
	}{
		{"the right of the second database stayed with a region that answered again", delays{fenced: true}, 50285,
			"a b|moved|1:desire-b 18:desire-b 29:down-b 42:up-b 52:down-b 69:up-b 70:down-a 86:up-a"},
		{"the same after many losses", delayNamed(t, "right, all"), 50649,
			"a b|three|1:down-b 2:up-b 19:down-a 37:up-a 38:down-a 41:up-a 48:desire-a 53:desire-a 54:down-a 68:up-a 74:down-b 92:up-b 102:down-b 104:up-b 112:down-b 113:up-b"},
		{"a loss move took the right and was called off before its first commit arrived", delayNamed(t, "right, all"), 110076,
			"a b c|moved three|1:down-a 14:up-a 17:desire-c 21:down-b 28:up-b 43:desire-a 49:desire-c 56:desire-b"},
		{"a region that was seen to run without a token was not kept as the last writer", delayNamed(t, "interrupted"), 52020,
			"a b|plain three|1:down-a 11:late-a 17:up-a 18:down-a 20:up-a 31:down-b 47:up-b 49:down-b 50:up-b 51:ontime-a 61:desire-b 62:down-b 72:desire-a 79:up-b"},
		{"a third region applied an older file after the token was read", delays{flux: 4, replay: true}, 6,
			"a b c|plain|1:desire-c 37:desire-a 43:desire-c 46:down-c 60:desire-b 85:desire-c 88:up-c"},
		{"a third region did, while Flux there stood still", delays{flux: 4, replay: true}, 51205,
			"a b c|plain reboot|1:desire-a 12:desire-c 19:desire-b 21:desire-a 26:late-a 30:desire-c 31:desire-c 49:down-a 52:desire-c 68:desire-a 73:up-a 76:ontime-a"},
		{"both regions were lost, and one applied late the file that named it without a token", delayNamed(t, "all"), 727,
			"a b|plain moved|17:down-a 36:down-b 51:up-a 51:up-b"},
		{"the same with three databases", delayNamed(t, "all"), 296,
			"a b|plain moved three|17:down-a 35:down-b 51:up-a 51:up-b"},
		{"the new primary used its token and was demoted again", delays{flux: 4, replay: true}, 50052,
			"a b c||1:desire-b 17:desire-c 28:down-c 32:down-b 38:desire-b 47:up-b 47:up-c"},
		{"a third region came back inside the tick of a promotion with a token, and ran its old primary", delayNamed(t, "inside"), 597,
			"a b c|plain moved three reboot|1:desire-c 13:down-c 26:down-b 36:up-b 42:desire-b 46:up-c 52:down-c 54:up-c 67:down-b 82:up-b 92:down-b 94:up-b 106:desire-b 111:desire-b"},
		{"the same with the right to confirm alone", delayNamed(t, "right, all, inside"), 1396,
			"a b c|plain|1:down-a 18:late-b 30:down-b 33:up-a 38:down-a 41:up-a 53:desire-c 61:up-b 64:ontime-b"},
	} {
		t.Run(tc.why, func(t *testing.T) {
			o := orderOf(t, tc.order)
			if bad := o.runDelayed(t, tc.delay, tc.seed); len(bad) > 0 {
				t.Errorf("%s\n%s", o, strings.Join(bad, "\n"))
			}
		})
	}
}

func delayNamed(t *testing.T, name string) delays {
	i := slices.IndexFunc(everyDelay, func(d delays) bool { return d.name == name })
	if i < 0 {
		t.Fatal(name)
	}
	return everyDelay[i]
}

func orderOf(t *testing.T, s string) order {
	t.Helper()
	p := strings.Split(s, "|")
	o := order{regions: strings.Fields(p[0]), plain: strings.Contains(p[1], "plain"), moved: strings.Contains(p[1], "moved"),
		three: strings.Contains(p[1], "three"), reboot: strings.Contains(p[1], "reboot")}
	for _, e := range strings.Fields(p[2]) {
		at, rest, _ := strings.Cut(e, ":")
		kind, r, _ := strings.Cut(rest, "-")
		n, err := strconv.Atoi(at)
		if err != nil {
			t.Fatal(err)
		}
		o.evs = append(o.evs, event{n, kind, r})
	}
	return o
}

// No region is ever silent, only the Primary is changed again and again while
// Flux is late: never two writers, and one in the end.
func TestDelays_OnlyThePrimaryIsChanged(t *testing.T) {
	for _, regions := range [][]string{{"a", "b"}, {"a", "b", "c"}} {
		for _, late := range []int{1, 2, 4} {
			t.Run(fmt.Sprintf("%v, Flux up to %d ticks late", regions, late), func(t *testing.T) {
				t.Parallel()
				delayedOrders(t, calmOrder, regions, delays{flux: late}, delaySeed, delayOrders*(len(regions)-1))
			})
		}
	}
}

// The Primary is changed three times, the last two 10 seconds apart, and Flux in
// the old region applies each change up to 40 seconds late: its database runs,
// is demoted, runs again and is demoted again, and only the last token counts.
func TestDelays_ThreeChangesWithinTheDelayOfFlux(t *testing.T) {
	for _, plain := range []bool{true, false} {
		for _, second := range []int{10, 11, 12, 13} {
			for seed := range int64(25) {
				o := order{regions: []string{"a", "b"}, plain: plain, three: true, evs: []event{{1, "desire", "b"}, {second, "desire", "a"}, {second + 1, "desire", "b"}}}
				if bad := o.runDelayed(t, delays{flux: 4}, seed); len(bad) > 0 {
					t.Fatalf("seed %d: %s\n%s", seed, o, strings.Join(bad, "\n"))
				}
			}
		}
	}
}

// A region is called back, falls silent before its Flux applied that, and is left
// again: its file goes from b to a and back to b while nobody sees it. It answers
// again and shows the state after the first b; only then its Flux applies a, and b
// after it. Its database is promoted and demoted once more, unseen by the move.
func TestDelays_ARegionReturnsWithAnOlderFile(t *testing.T) {
	var all []order
	for _, regions := range [][]string{{"a", "b"}, {"a", "b", "c"}} {
		for back := 4; back <= 16; back++ {
			for down := back + 1; down <= back+4; down++ {
				for up := down + 2; up <= down+19; up++ {
					for _, left := range []int{down + 1, up - 1} {
						o := order{regions: regions, plain: up%2 == 0, evs: []event{{1, "desire", "b"}, {back, "desire", "a"},
							{down, "down", "a"}, {left, "desire", "b"}, {up, "up", "a"}}}
						if len(regions) == 3 && down%2 == 0 {
							o.evs[3].region = "c"
						}
						all = append(all, o)
						// Then the Primary is changed once more, or twice.
						for _, more := range [][]event{{{up + 2, "desire", "a"}}, {{up + 2, "desire", "a"}, {up + 9, "desire", "b"}}} {
							o.evs = append(slices.Clone(o.evs), more...)
							all = append(all, o)
						}
					}
				}
			}
		}
	}
	for _, d := range []delays{{flux: 4}, {flux: 4, promotion: 6}, {flux: 4, noToken: .3}} {
		t.Run(fmt.Sprintf("%+v", d), func(t *testing.T) {
			t.Parallel()
			failed, first := 0, ""
			for i, o := range some(all, 11) {
				if bad := o.runDelayed(t, d, int64(i)); len(bad) > 0 {
					if failed++; first == "" {
						first = fmt.Sprintf("order %d: %s\n%s", i, o, strings.Join(bad, "\n"))
					}
				}
			}
			if failed > 0 {
				t.Errorf("%d orders fail; %s", failed, first)
			}
		})
	}
}

// The third region answers and does not show whether its database runs a
// primary: no database is demoted or promoted beside it. It is waited for until
// it shows that, or is silent.
func TestAThirdRegionThatDoesNotShowItsPrimaryIsWaitedFor(t *testing.T) {
	m := db("a", "b", "c")
	for name, hide := range map[string]func(*DBStatus){
		"no instance is reported": func(d *DBStatus) { d.RunningPrimary = Unknown },
		"it could not be read":    func(d *DBStatus) { *d = DBStatus{Unread: true} },
	} {
		for _, loss := range []bool{true, false} {
			for _, silent := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s, a is lost %t, c is silent in the end %t", name, loss, silent), func(t *testing.T) {
					w, g := groupWith(t, true, "a", []Member{m}, m.Regions...)
					was := w.live[m.Key()]["c"].DB
					hide(&w.live[m.Key()]["c"].DB)
					w.setDesired("b")
					if loss {
						w.down["a"] = w.now.Add(-time.Hour)
					}
					p := policy
					p.AutoPromoteOnRegionLoss = true
					s := &gapRun{}
					s.ticks(w, g, p, 10)
					if promoted := w.files[m.Key()]["b"].Fields.Primary == "b"; promoted || w.live[m.Key()]["a"].DB.RunningPrimary != True {
						t.Fatalf("b was promoted (%t), or a demoted, beside c: %s", promoted, commitsString(w.commits))
					}
					if silent {
						w.down["c"] = w.now
					} else {
						w.live[m.Key()]["c"].DB = was
					}
					s.ticks(w, g, p, 10)
					if w.live[m.Key()]["b"].DB.RunningPrimary != True {
						t.Fatalf("b was not promoted after that: %s", commitsString(w.commits))
					}
				})
			}
		}
	}
}
